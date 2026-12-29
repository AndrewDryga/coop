package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// A commit is signed when its header carries a signature, as coop sign decides; a message line
// that looks like one does not count.
func TestParseRawLog(t *testing.T) {
	raw := "commit 1111111111111111111111111111111111111111\ntree t\nauthor A <a@a> 1765300000 +0000\ncommitter A <a@a> 1765300000 +0000\ngpgsig -----BEGIN SSH SIGNATURE-----\n AAAA\n -----END SSH SIGNATURE-----\n\n    Signed one\n\n    body\n" +
		"commit 2222222222222222222222222222222222222222\ntree t\nauthor A <a@a> 1765300100 +0000\ncommitter A <a@a> 1765300100 +0000\n\n    Not signed\n    gpgsig in the message\n"
	got := parseRawLog(raw)
	if len(got) != 2 || !got[0].Signed || got[0].Subject != "Signed one" || got[1].Signed || got[1].Subject != "Not signed" ||
		got[1].CommittedAt != time.Unix(1765300100, 0).UTC() {
		t.Fatalf("parsed = %+v", got)
	}
}

// coop status --json reads the whole project in one document: tasks, forks, the branch with what
// its upstream lacks, the network, the checks and the accounts.
func TestStatusJSON(t *testing.T) {
	repo := initRepo(t)
	upstream := filepath.Join(t.TempDir(), "up.git")
	git(t, repo, "init", "-q", "--bare", upstream)
	git(t, repo, "remote", "add", "origin", upstream)
	git(t, repo, "push", "-q", "-u", "origin", "main")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "b.txt")
	git(t, repo, "commit", "-qm", "Add b")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("gate:\n  lint: make lint\n  test: make check\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	a.cfg.RepoOverride = repo
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdStatus([]string{"--json"}) })
	var got struct {
		Version int    `json:"version"`
		Project string `json:"project"`
		Forks   []any  `json:"forks"`
		Runs    []any  `json:"runs"`
		Branch  struct {
			Name, Upstream string
			Ahead          []struct {
				Subject string `json:"subject"`
				Signed  bool   `json:"signed"`
			} `json:"ahead"`
		} `json:"branch"`
		Network *struct {
			Mode string `json:"mode"`
		} `json:"network"`
		Checks struct {
			Configured bool                             `json:"configured"`
			List       []struct{ Name, Command string } `json:"list"`
		} `json:"checks"`
		Accounts struct {
			Agents []any `json:"agents"`
		} `json:"accounts"`
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("status --json = (%d, %v)\n%s", code, err, out)
	}
	if resolved, _ := filepath.EvalSymlinks(repo); got.Version != 2 || got.Project != resolved || len(got.Forks) != 1 || got.Runs == nil {
		t.Errorf("header = %+v", got)
	}
	if got.Branch.Name != "main" || got.Branch.Upstream != "origin/main" || len(got.Branch.Ahead) != 1 || got.Branch.Ahead[0].Subject != "Add b" || got.Branch.Ahead[0].Signed {
		t.Errorf("branch = %+v", got.Branch)
	}
	// The fixture's upstream has nothing the branch lacks; the field is always present.
	if !strings.Contains(out, `"behind":0`) && !strings.Contains(out, `"behind": 0`) {
		t.Errorf("branch has no behind count:\n%s", out)
	}
	if got.Network == nil || got.Network.Mode == "" || !got.Checks.Configured || len(got.Checks.List) != 2 || got.Checks.List[1].Name != "test" || got.Checks.List[1].Command != "make check" || len(got.Accounts.Agents) == 0 {
		t.Errorf("network %+v, checks %+v, accounts %d", got.Network, got.Checks, len(got.Accounts.Agents))
	}
	if code, err := a.cmdStatus(nil); code != 2 || err == nil || !strings.Contains(err.Error(), "--json") {
		t.Errorf("status without --json = (%d, %v), want a usage error naming --json", code, err)
	}
}

func TestStatusDigestIgnoresOnlyTheReadTime(t *testing.T) {
	doc := statusJSON{Project: "repo", GeneratedAt: time.Now()}
	digest := func() string {
		t.Helper()
		key, err := statusDigest(doc)
		if err != nil {
			t.Fatal(err)
		}
		return string(key)
	}
	first := digest()
	doc.GeneratedAt = doc.GeneratedAt.Add(time.Minute)
	if first != digest() || doc.GeneratedAt.IsZero() {
		t.Fatal("read time affected the digest or was lost from the document")
	}
	doc.Problems = []string{"listing failed"}
	if first == digest() {
		t.Fatal("a new problem must trigger another line")
	}
}

// --watch prints the document once, then only when it changes.
func TestDesktopWatchActiveThenArchive(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("COOP_DESKTOP_PROGRESSIVE", "1")
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true, desktopStatus: true}
	a.cfg.RepoOverride = repo
	put := func(state, id string) {
		t.Helper()
		folder := filepath.Join(repo, ".agent", "tasks", state, id)
		if err := os.MkdirAll(folder, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "task.md"), []byte("# Title "+id+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	put("00_todo", "active")
	for i := range 128 {
		put("99_done", fmt.Sprintf("done-%03d", i))
	}
	watch := startStatusWatch(t, a, func() []string { return []string{repo} })
	var preview, full statusJSON
	for _, doc := range []*statusJSON{&preview, &full} {
		if err := json.Unmarshal([]byte(watch.next()), doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Queues) != 1 || doc.Queues[0].Counts.Done != 128 || doc.Queues[0].Counts.Todo != 1 || doc.Network == nil {
			t.Fatalf("bad project status: %+v, %v", doc.Queues, doc.Problems)
		}
	}
	if len(preview.LoadingArchive) != 128 || len(preview.Tasks) != 1 || preview.Tasks[0].ID != "active" || len(full.LoadingArchive) != 0 || len(full.Tasks) != 129 {
		t.Fatalf("preview %d + %d, complete %d + %d", len(preview.Tasks), len(preview.LoadingArchive), len(full.Tasks), len(full.LoadingArchive))
	}
	watch.quiet()
	watch.stop()
}

// The desktop app can tell a quiet watch from one that hangs: beats come while the watch works, and
// stop when no read of a project ends. A watch that was not asked prints none.
func TestDesktopWatchBeatsWhileItWorks(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("COOP_DESKTOP_BEAT", "1")
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true, desktopStatus: true}
	a.cfg.RepoOverride = repo
	watch := startStatusWatch(t, a, func() []string { return []string{repo} })
	beats, docs := 0, 0
	for beats < 3 || docs < 1 {
		if watch.next() == statusBeat {
			beats++
		} else {
			docs++
		}
	}
	if docs != 1 {
		t.Errorf("%d documents with nothing changed, want 1", docs)
	}
	watch.cancel()
	if err := <-watch.watched; err != nil {
		t.Fatal(err)
	}
	watch.restore()

	// Every read waits for a Git that never answers.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	hung := startStatusWatchEvery(t, a, func() []string { return []string{repo} }, 5*time.Millisecond)
	for beats = 0; ; beats++ {
		select {
		case line := <-hung.lines:
			if line != statusBeat {
				t.Fatalf("a watch whose Git hangs printed %s", line)
			}
			continue
		case <-time.After(2 * time.Second):
		}
		break
	}
	if want := statusJamTicks / statusBeatTicks; beats < 1 || beats > want+1 {
		t.Errorf("%d beats before a jam was told, want at most %d", beats, want+1)
	}
	hung.cancel()
}

func TestStatusWatchPrintsOnChange(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	a.cfg.RepoOverride = repo
	watch := startStatusWatch(t, a, func() []string { return []string{repo} })
	first := watch.next()
	watch.quiet()
	// The project's checks are part of the document.
	_ = os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("gate: make check\n"), 0o644)
	changed := watch.next()
	watch.quiet()
	watch.stop()
	for _, line := range []string{first, changed} {
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil || doc["version"] != float64(2) {
			t.Errorf("a line is not one status document: %v\n%s", err, line)
		}
	}
	if strings.Contains(first, `"make check"`) || !strings.Contains(changed, `"make check"`) {
		t.Errorf("the line after the change does not carry it:\n%s\n%s", first, changed)
	}
}

// A project with an idle box is read less often while nothing changes, and a failed Git lookup is
// never waited on for longer.
func TestStatusWatchReadsAnIdleBoxLessOften(t *testing.T) {
	for _, c := range []struct {
		w    statusWatched
		want time.Duration
	}{
		{statusWatched{gitDir: "/g"}, statusRefreshQuiet},
		{statusWatched{gitDir: "/g", same: 2}, statusRefreshQuiet},
		{statusWatched{gitDir: "/g", busy: true}, 30 * time.Second},
		{statusWatched{gitDir: "/g", busy: true, same: 1}, time.Minute},
		{statusWatched{gitDir: "/g", busy: true, same: statusRefreshSteps}, 2 * time.Minute},
		{statusWatched{busy: true, same: statusRefreshSteps}, 30 * time.Second},
	} {
		if got := c.w.reread(); got != c.want {
			t.Errorf("%+v is read again after %v, want %v", c.w, got, c.want)
		}
	}
}

// statusWatch is a running watchStatus whose output the test reads one line at a time, so each
// step waits for the line it needs and a slow machine changes only how long the test takes. A
// line must come within a minute, well inside the watch's timed reread, so a change the stamps
// miss still fails.
type statusWatch struct {
	t       *testing.T
	lines   chan string
	listed  chan struct{}
	watched chan error
	cancel  context.CancelFunc
	restore func()
}

func startStatusWatch(t *testing.T, a *app, projects func() []string) *statusWatch {
	t.Helper()
	return startStatusWatchEvery(t, a, projects, 50*time.Millisecond)
}

func startStatusWatchEvery(t *testing.T, a *app, projects func() []string, every time.Duration) *statusWatch {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = writer
	w := &statusWatch{t: t, lines: make(chan string, 16), listed: make(chan struct{}, 1), watched: make(chan error, 1)}
	w.restore = sync.OnceFunc(func() { os.Stdout = stdout; _ = writer.Close() })
	go func() {
		defer close(w.lines)
		scan := bufio.NewScanner(reader)
		scan.Buffer(nil, 1<<20)
		for scan.Scan() {
			w.lines <- scan.Text()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	t.Cleanup(func() { cancel(); w.restore() })
	go func() {
		code, err := a.watchStatus(ctx, func() []string {
			select {
			case w.listed <- struct{}{}:
			default:
			}
			return projects()
		}, every)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		w.watched <- err
	}()
	return w
}

// next is the watch's next line.
func (w *statusWatch) next() string {
	w.t.Helper()
	select {
	case line := <-w.lines:
		return line
	case err := <-w.watched:
		w.t.Fatalf("watch ended before its next line: %v", err)
	case <-time.After(time.Minute):
		w.t.Fatal("watch printed nothing for a minute")
	}
	return ""
}

// quiet fails if the watch prints a line before it has read the project list twice more, which
// is at least statusRelist ticks with nothing changed.
func (w *statusWatch) quiet() {
	w.t.Helper()
	select {
	case <-w.listed:
	default:
	}
	for range 2 {
		select {
		case <-w.listed:
		case line := <-w.lines:
			w.t.Fatalf("watch printed a line with nothing changed:\n%s", line)
		case err := <-w.watched:
			w.t.Fatalf("watch ended: %v", err)
		case <-time.After(time.Minute):
			w.t.Fatal("watch read no project list for a minute")
		}
	}
}

// stop ends the watch and fails the test on an error or on a line the test did not read.
func (w *statusWatch) stop() {
	w.t.Helper()
	w.cancel()
	if err := <-w.watched; err != nil {
		w.t.Errorf("watch = %v", err)
	}
	w.restore()
	for line := range w.lines {
		w.t.Errorf("watch printed a line the test did not wait for:\n%s", line)
	}
}

func TestDesktopForkApprovals(t *testing.T) {
	repo := initRepo(t)
	writeForkNetworkPreflightProject(t, repo)
	commitForkNetworkPreflightFixture(t, repo)
	a := forkNetworkPreflightApp(t, repo)
	store := openForkApprovalSnapshotStore(t)
	approveForkApprovalSnapshotProject(t, store, repo)
	dir := createForkApprovalSnapshotBoundary(t, repo, "topic", false)
	if got := a.statusForkApprovals(repo); len(got) != 0 {
		t.Fatalf("approved checkout: %v", got)
	}
	before := statusStamp(repo, nil, "", true)
	writeForkApprovalSnapshotRule(t, dir, "changed.example")
	if statusStamp(repo, nil, "", true) == before {
		t.Fatal("desktop watch missed fork config change")
	}
	if got := a.statusForkApprovals(repo); len(got) != 1 || got[dir].Reason == "" || got[dir].Refused {
		t.Fatalf("expected one pending fork at %s: %v", dir, got)
	}
	before = statusStamp(repo, nil, "", true)
	approveForkApprovalSnapshotProject(t, store, dir)
	if statusStamp(repo, nil, "", true) == before {
		t.Fatal("desktop watch missed fork approval")
	}
	if got := a.statusForkApprovals(repo); len(got) != 0 {
		t.Fatalf("stale fork approval: %v", got)
	}
	file := filepath.Join(dir, ".agent", "project.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, dir, strings.Replace(string(data), "box:\n", "box:\n  private: [build]\n", 1))
	folders, err := box.ReviewPrivateFolders(dir, []string{"build"})
	if err != nil {
		t.Fatal(err)
	}
	if err := folders.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, dir, string(data))
	if got := a.statusForkApprovals(repo); len(got) != 1 || got[dir].Reason != "Private folder access" || !got[dir].RunsOnApproval {
		t.Fatalf("pending sharing should leave preview available: %v", got)
	}
	before = statusStamp(repo, nil, "", true)
	folders, err = box.ReviewPrivateFolders(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := folders.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := a.statusForkApprovals(repo); len(got) != 0 || statusStamp(repo, nil, "", true) == before {
		t.Fatalf("stale private folder review: %v", got)
	}
}

func TestDesktopCheckoutStatus(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(forkspace.TestExecutionRegistryRootEnv, t.TempDir())
	check := func(want int) {
		t.Helper()
		doc, err := checkoutStatus(repo)
		if err != nil || doc.Project != repo || doc.Version != 2 || len(doc.Runs) != want ||
			(want > 0 && doc.Runs[0].Kind != "local-loop") {
			t.Fatalf("checkout status for %s: runs %v, err %v", doc.Project, doc.Runs, err)
		}
	}
	check(0)
	var path string
	for _, role := range []forkspace.ExecutionRole{forkspace.ExecutionRoleSandbox, forkspace.ExecutionRoleDetachedWorker} {
		r, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Role: role, Workspace: repo})
		if err != nil {
			t.Fatal(err)
		}
		check(1)
		observations, problems := forkspace.Executions(repo)
		if len(problems) > 0 || len(observations) != 1 {
			t.Fatalf("loop registry: %v, %v", observations, problems)
		}
		path = observations[0].Path()
		if err := forkspace.EndExecution(repo, r); err != nil {
			t.Fatal(err)
		}
		check(0)
	}
	// EndExecution removes the empty registry directory as well.
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := checkoutStatus(repo); err == nil {
		t.Fatal("unreadable registry allowed checkout write")
	}
}

// A running loop box reports the run's tokens and cost from its facts, and a box with none shows
// none rather than zero.
func TestStatusRunsReportUsage(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(forkspace.TestExecutionRegistryRootEnv, t.TempDir())
	used, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Role: forkspace.ExecutionRoleSandbox, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, used) })
	fresh, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Role: forkspace.ExecutionRoleSandbox, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, fresh) })
	in, out, cost := 1200, 300, 0.42
	if err := forkspace.WriteExecutionFacts(repo, forkspace.ExecutionFacts{ID: used.ID, Agent: "claude", TokensIn: &in, TokensOut: &out, ReportedCostUSD: &cost}); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.WriteExecutionFacts(repo, forkspace.ExecutionFacts{ID: fresh.ID, Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: freshConfig(t), rt: fakeStatusRuntime(t, repo, used.ID), rtSet: true}
	statusContainerCache.Lock()
	statusContainerCache.at = time.Time{} // another test's listing must not serve this one
	statusContainerCache.Unlock()
	// Desktop obtains resources from its dedicated metrics reader. A status
	// refresh only needs the names to associate containers with executions.
	a.desktopStatus = true
	desktop := a.statusDocument(repo)
	found := false
	for _, run := range desktop.Runs {
		if run.ID == used.ID {
			found = len(run.Containers) == 1 && run.Containers[0].Name == "name-boxid" && run.Containers[0].CPUPercent == nil
		}
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(a.rt.Name), "calls"))
	commands := strings.Fields(string(calls))
	if !found || err != nil || !slices.Contains(commands, "ps") || slices.Contains(commands, "stats") {
		t.Errorf("desktop needs container names without stats, matched %t, calls %q, err %v", found, calls, err)
	}
	a.desktopStatus = false
	doc := a.statusDocument(repo)
	for _, run := range doc.Runs {
		switch {
		case run.ID == used.ID && (len(run.Containers) != 1 || run.Containers[0].Role != "box" || run.Containers[0].CPUPercent == nil ||
			*run.Containers[0].CPUPercent != 2.5 || !slices.Equal(run.Containers[0].PublishedPorts, []string{"127.0.0.1:4000->4000/tcp"})):
			t.Errorf("the running box's containers = %+v", run.Containers)
		case run.ID == fresh.ID && (run.Containers == nil || len(run.Containers) != 0):
			t.Errorf("a box with no containers listed = %#v", run.Containers)
		}
	}
	if len(doc.StrayContainers) != 1 || doc.StrayContainers[0].ID != "stray" || doc.StrayContainers[0].Labels["coop.execution"] != "gone" {
		t.Errorf("strays = %+v", doc.StrayContainers)
	}
	byID := map[string]string{}
	for _, run := range doc.Runs {
		body, _ := json.Marshal(run)
		byID[run.ID] = string(body)
	}
	if got := byID[used.ID]; !strings.Contains(got, `"tokens_in":1200,"tokens_out":300,"reported_cost_usd":0.42`) {
		t.Errorf("a box after a finished stage = %s", got)
	}
	if got := byID[fresh.ID]; got == "" || strings.Contains(got, "tokens_") || strings.Contains(got, "cost") {
		t.Errorf("a box before any finished stage = %q", got)
	}
}

// fakeStatusRuntime answers docker ps with a box of execution run and a box of an ended one, both
// supervised by this process, and docker stats with the running box's use.
func fakeStatusRuntime(t *testing.T, repo, run string) runtime.Runtime {
	t.Helper()
	return fakeStatusRuntimePublishing(t, repo, run, "127.0.0.1:4000->4000/tcp")
}

func fakeStatusRuntimePublishing(t *testing.T, repo, run, ports string) runtime.Runtime {
	t.Helper()
	host := box.WorkspaceSupervisorLabel(repo)
	if host == "" {
		t.Skip("this host has no stable process identity, so no box can be labeled")
	}
	row := func(id, ports, execution string) string {
		values := []string{id, "name-" + id, ports}
		for _, name := range box.ContainerLabelNames {
			switch name {
			case "coop":
				values = append(values, "box")
			case "coop.execution":
				values = append(values, execution)
			case "coop.host":
				values = append(values, host)
			default:
				values = append(values, "")
			}
		}
		line, _ := json.Marshal(values)
		return string(line) + "\n"
	}
	return runtime.Runtime{Name: fakeRuntimeScript(t, row("boxid", ports, run)+row("stray", "", "gone"),
		`["boxid","2.50%","10MiB / 1GiB"]`+"\n")}
}

// A box can still have a removed fork's folder mounted, where its bind mount made a folder of empty
// folders again. No listing counts that folder as a fork, but the containers its box left are the
// project's, so coop status --json lists them.
func TestStatusContainersPlaceAFolderOfEmptyFolders(t *testing.T) {
	repo := t.TempDir()
	shell := forkspace.Workspace(repo, "shell")
	if err := os.MkdirAll(filepath.Join(shell, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	host := box.WorkspaceSupervisorLabel(shell)
	if host == "" {
		t.Skip("this host has no stable process identity, so no box can be labeled")
	}
	left := runtime.ListedContainer{ID: "left", Name: "left", Labels: map[string]string{
		box.LabelKey: box.LabelBox, box.LabelExecution: "gone", box.LabelHost: host,
	}}
	if _, strays := statusContainers(repo, nil, []runtime.ListedContainer{left}, nil); len(strays) != 1 || strays[0].ID != "left" {
		t.Errorf("strays = %+v, want the container the folder's box left", strays)
	}
}

// fakeRuntimeScript is a runtime that prints ps for docker ps and stats for docker stats. It names
// no context, so resource use is read with docker stats, not from a socket.
func fakeRuntimeScript(t *testing.T, ps, stats string) string {
	t.Helper()
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	dir := t.TempDir()
	for name, body := range map[string]string{"ps": ps, "stats": stats} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "docker")
	body := "#!/bin/sh\necho \"$1\" >> '" + filepath.Join(dir, "calls") + "'\ncase \"$1\" in\nps) cat '" + filepath.Join(dir, "ps") + "' ;;\nstats) cat '" + filepath.Join(dir, "stats") + "' ;;\nesac\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// Every project of a pass shares one container listing, and resource use is read once and only
// for a reader that has a run: with real containers that call alone takes seconds.
func TestStatusContainersAreReadOncePerPass(t *testing.T) {
	script := fakeRuntimeScript(t, `["boxid","name","","box"`+strings.Repeat(`,""`, len(box.ContainerLabelNames)-1)+"]\n", `["boxid","2.50%","10MiB / 1GiB"]`+"\n")
	rt := runtime.Runtime{Name: script}
	calls := func() string {
		data, _ := os.ReadFile(filepath.Join(filepath.Dir(script), "calls"))
		return strings.Join(strings.Fields(string(data)), " ")
	}
	reset := func() {
		statusContainerCache.Lock()
		statusContainerCache.at = time.Time{}
		statusContainerCache.Unlock()
		_ = os.Remove(filepath.Join(filepath.Dir(script), "calls"))
	}
	reset()
	for range 3 { // three projects with no run
		if _, use, err := statusContainersRead(rt, false); err != nil || use != nil {
			t.Fatalf("a read with no run = (%v, %v)", use, err)
		}
	}
	if got := calls(); got != "ps" {
		t.Errorf("three projects with no run made the calls %q, want one ps", got)
	}
	// A project with a run comes after one without, then two more with runs.
	for range 3 {
		if _, use, err := statusContainersRead(rt, true); err != nil || use["boxid"].CPUPercent != 2.5 {
			t.Fatalf("a read with a run = (%v, %v)", use, err)
		}
	}
	// context is the look for Docker's socket, which this runtime does not name.
	if got := calls(); got != "ps context stats" {
		t.Errorf("the pass made the calls %q, want one ps and one reading of use", got)
	}
	other := runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}
	if listed, _, err := statusContainersRead(other, false); err != nil || len(listed) != 0 {
		t.Fatalf("another engine inherited the listing: %v, %v", listed, err)
	}
}

func TestStatusRefreshesRuntimeAfterStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	a := &app{cfg: &config.Config{}}
	if _, err := a.statusRuntime(); err == nil {
		t.Fatal("a missing runtime succeeded")
	}
	for _, name := range []string{"docker", "container"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.statusRuntime(); err == nil {
		t.Fatal("second project repeated the failed probe")
	}
	a.statusProbe.at = time.Time{}
	if rt, err := a.statusRuntime(); err != nil || !rt.IsDocker() {
		t.Fatalf("expected Docker, got %v, %v", rt, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	a.statusProbe.at = time.Time{}
	if rt, err := a.statusRuntime(); err != nil || !rt.IsApple() {
		t.Fatalf("stale engine: %v, %v", rt, err)
	}
}

// Only a done task lists commits, so a project with none does not search its history for them: that
// search walks every commit of a repository that has few trailers.
func TestStatusSearchesTheHistoryOnlyForDoneTasks(t *testing.T) {
	repo := initRepo(t)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "Close it\n\nCoop-Task: the-task")
	todo := filepath.Join(repo, ".agent", "tasks", "00_todo", "the-task")
	if err := os.MkdirAll(todo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(todo, "task.md"), []byte("# The task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	queues := []string{filepath.Join(repo, ".agent", "tasks")}
	searched := func() bool {
		statusGitCache.Lock()
		defer statusGitCache.Unlock()
		_, ok := statusGitCache.closing[repo]
		return ok
	}
	if doc := a.readStatus(repo, queues, nil); len(doc.Tasks) != 1 || searched() {
		t.Fatalf("one open task: %d tasks read, history searched %v; want 1 and false", len(doc.Tasks), searched())
	}
	done := filepath.Join(repo, ".agent", "tasks", "99_done")
	if err := os.MkdirAll(done, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(todo, filepath.Join(done, "the-task")); err != nil {
		t.Fatal(err)
	}
	doc := a.readStatus(repo, queues, nil)
	if len(doc.Tasks) != 1 || len(doc.Tasks[0].ClosingCommits) != 1 || doc.Tasks[0].ClosingCommits[0].Subject != "Close it" {
		t.Fatalf("the done task's commits are missing: %+v", doc.Tasks)
	}
}

// A done task lists the commits that name it in their Coop-Task trailer, with their line counts,
// even when it was marked done after the HEAD the log was first read at. A linked worktree says
// whose it is, whether it has changes, and what its upstream lacks.
func TestStatusClosingCommitsAndWorktree(t *testing.T) {
	repo := initRepo(t)
	upstream := filepath.Join(t.TempDir(), "up.git")
	git(t, repo, "init", "-q", "--bare", upstream)
	git(t, repo, "remote", "add", "origin", upstream)
	git(t, repo, "push", "-q", "-u", "origin", "main")
	if err := os.WriteFile(filepath.Join(repo, "c.txt"), []byte("1\n2\n3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "c.txt")
	git(t, repo, "commit", "-qm", "Add c\n\nCoop-Task: the-task")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	snapshot := func(state string) []tasks.ProjectTaskSnapshot {
		return []tasks.ProjectTaskSnapshot{{ID: "the-task", State: state}, {ID: "other", State: "done"}}
	}
	list := snapshot("in_progress")
	statusClosingCommits(repo, statusClosingLog(repo), list)
	if list[0].ClosingCommits != nil {
		t.Errorf("a task in progress lists closing commits %v", list[0].ClosingCommits)
	}
	list = snapshot("done") // the same HEAD, the task now done
	statusClosingCommits(repo, statusClosingLog(repo), list)
	want := []tasks.ClosingCommit{{SHA: head, Subject: "Add c", Added: 3}}
	if !slices.Equal(list[0].ClosingCommits, want) || list[1].ClosingCommits != nil {
		t.Errorf("closing commits = %+v / %+v, want %+v", list[0].ClosingCommits, list[1].ClosingCommits, want)
	}
	// A done task whose commits the log's read did not count, behind closingTasks newer ids, is
	// counted when it is picked.
	statusGitCache.Lock()
	delete(statusGitCache.stats, head)
	statusGitCache.Unlock()
	list = snapshot("done")
	statusClosingCommits(repo, closingAt{head: head, byTask: map[string][]tasks.ClosingCommit{"the-task": {{SHA: head, Subject: "Add c"}}}, order: []string{"the-task"}}, list)
	if !slices.Equal(list[0].ClosingCommits, want) {
		t.Errorf("closing commits counted at pick time = %+v, want %+v", list[0].ClosingCommits, want)
	}

	if statusWorktreeOf(repo) != nil {
		t.Error("the main checkout reads as a linked worktree")
	}
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, repo, "worktree", "add", "-q", "-b", "side", linked, "origin/main")
	git(t, linked, "branch", "-q", "--set-upstream-to=origin/main")
	if err := os.WriteFile(filepath.Join(linked, "d.txt"), []byte("d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, linked, "add", "d.txt")
	git(t, linked, "commit", "-qm", "Add d")
	wt := statusWorktreeOf(linked)
	if wt == nil {
		t.Fatal("a linked worktree has no worktree facts")
	}
	if real, _ := filepath.EvalSymlinks(repo); wt.WorktreeOf != repo && wt.WorktreeOf != real {
		t.Errorf("worktree_of = %q, want %q", wt.WorktreeOf, repo)
	}
	if wt.Dirty || len(wt.Unpushed) != 1 || wt.Unpushed[0].Subject != "Add d" {
		t.Errorf("worktree = %+v", wt)
	}
	if err := os.WriteFile(filepath.Join(linked, "e.txt"), []byte("e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !statusWorktreeOf(linked).Dirty {
		t.Error("an untracked file does not make the worktree dirty")
	}
}

// A new HEAD reads only the commits it adds to the log already read, with a merged branch's commits
// in their place by commit time, and gives what a search of the whole history gives. A HEAD that
// does not descend from the last one is searched whole.
func TestStatusClosingLogContinuesFromTheLastHead(t *testing.T) {
	repo := initRepo(t)
	commit := func(minute int, id string) {
		t.Helper()
		at := fmt.Sprintf("2026-12-20T10:%02d:00Z", minute)
		t.Setenv("GIT_AUTHOR_DATE", at)
		t.Setenv("GIT_COMMITTER_DATE", at)
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Close "+id+"\n\nCoop-Task: "+id)
	}
	whole := func() closingAt {
		t.Helper()
		log, err := readClosingLog(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), closingAt{})
		if err != nil {
			t.Fatal(err)
		}
		return log
	}
	commit(1, "first")
	git(t, repo, "checkout", "-q", "-b", "side")
	commit(2, "side")
	git(t, repo, "checkout", "-q", "main")
	commit(3, "second")
	before := statusClosingLog(repo)
	if !slices.Equal(before.order, []string{"second", "first"}) {
		t.Fatalf("the first read = %v", before.order)
	}
	t.Setenv("GIT_COMMITTER_DATE", "2026-12-20T10:04:00Z")
	git(t, repo, "merge", "-q", "--no-ff", "-m", "Merge side", "side")
	commit(5, "third")
	if got, want := statusClosingLog(repo), whole(); !slices.Equal(got.order, []string{"third", "second", "side", "first"}) || !reflect.DeepEqual(got, want) {
		t.Errorf("continued = %+v, the whole history = %+v", got, want)
	}

	// Only the read log knows this name, so a search of the older commits would lose it.
	statusGitCache.Lock()
	statusGitCache.closing[repo].records[3].Commit.Subject = "from the last read"
	statusGitCache.Unlock()
	commit(6, "fourth")
	if got := statusClosingLog(repo).byTask["first"]; len(got) != 1 || got[0].Subject != "from the last read" {
		t.Errorf("the older commits were searched again: %+v", got)
	}

	git(t, repo, "reset", "-q", "--hard", "HEAD~2")
	commit(7, "fifth")
	if got, want := statusClosingLog(repo), whole(); !slices.Equal(got.order, []string{"fifth", "second", "side", "first"}) || !reflect.DeepEqual(got, want) {
		t.Errorf("after a reset = %+v, the whole history = %+v", got, want)
	}
	commit(6, "skewed")
	if got, want := statusClosingLog(repo), whole(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a clock change = %v, fresh = %v", got.order, want.order)
	}
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "No task")
	if got, want := statusClosingLog(repo), whole(); !reflect.DeepEqual(got, want) {
		t.Errorf("after an unrelated commit = %v, fresh = %v", got.order, want.order)
	}
}

// A slow search of the history is kept on disk, so the next process reads only the commits since.
// A log git can no longer place in the history, or of a shallow clone, is not used.
func TestStatusClosingLogContinuesInTheNextProcess(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	slow := closingLogSlow
	t.Cleanup(func() { closingLogSlow = slow })
	repo := initRepo(t)
	commit := func(repo, id string) {
		t.Helper()
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Close "+id+"\n\nCoop-Task: "+id)
	}
	nextProcess := func(repo string) {
		statusGitCache.Lock()
		delete(statusGitCache.closing, repo)
		delete(statusGitCache.saved, repo)
		statusGitCache.Unlock()
	}
	saved := func(repo string) string {
		dir, err := closingLogDir()
		if err != nil {
			t.Fatal(err)
		}
		return box.KnownProjectFile(dir, repo)
	}
	commit(repo, "first")
	closingLogSlow = time.Hour
	if statusClosingLog(repo); fileExists(saved(repo)) {
		t.Fatal("a quick search was kept on disk")
	}
	closingLogSlow = 0
	nextProcess(repo)
	statusClosingLog(repo)
	// Only the file knows this name, so a search of the older commits would lose it.
	data, err := os.ReadFile(saved(repo))
	if err != nil || !strings.Contains(string(data), "Close first") {
		t.Fatalf("a slow search was not kept: %v\n%s", err, data)
	}
	if err := os.WriteFile(saved(repo), []byte(strings.Replace(string(data), "Close first", "from the last process", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	closingLogSlow = time.Hour
	nextProcess(repo)
	if got := statusClosingLog(repo).byTask["first"]; len(got) != 1 || got[0].Subject != "from the last process" {
		t.Errorf("at the same head = %+v", got)
	}
	nextProcess(repo)
	commit(repo, "second")
	if got := statusClosingLog(repo); !slices.Equal(got.order, []string{"second", "first"}) || got.byTask["first"][0].Subject != "from the last process" {
		t.Errorf("after a new commit = %+v", got)
	}
	// Both this process's first new HEAD and a later one refresh the file, however quick the read.
	for _, id := range []string{"second", "third"} {
		if id == "third" {
			commit(repo, id)
			statusClosingLog(repo)
		}
		if data, _ := os.ReadFile(saved(repo)); !strings.Contains(string(data), "Close "+id) || !strings.Contains(string(data), forkspace.GitOut(repo, "rev-parse", "HEAD")) {
			t.Errorf("the file was not refreshed at %s:\n%s", id, data)
		}
	}
	// Records become git arguments, so a file with anything but full commit ids is not used.
	kept, err := os.ReadFile(saved(repo))
	if err != nil {
		t.Fatal(err)
	}
	var file savedClosingLog
	if err := json.Unmarshal(kept, &file); err != nil {
		t.Fatal(err)
	}
	if loadClosingLog(repo).head == "" {
		t.Fatal("the untouched file was refused")
	}
	many := slices.Repeat(file.Records[:1], closingCommitScan+1)
	for name, change := range map[string]func(*savedClosingLog){
		"an option":        func(f *savedClosingLog) { f.Records[0].Commit.SHA = "--output=/tmp/x" },
		"a short id":       func(f *savedClosingLog) { f.Records[0].Commit.SHA = f.Head[:12] },
		"upper case":       func(f *savedClosingLog) { f.Records[0].Commit.SHA = strings.Repeat("A", len(f.Head)) },
		"no id":            func(f *savedClosingLog) { f.Records[0].Commit.SHA = "" },
		"too many records": func(f *savedClosingLog) { f.Records = many },
		"a bad head":       func(f *savedClosingLog) { f.Head = "--output=/tmp/x" + strings.Repeat("0", 40) },
	} {
		bad := file
		bad.Records = slices.Clone(file.Records)
		change(&bad)
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(saved(repo), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := loadClosingLog(repo); got.head != "" || len(got.records) != 0 {
			t.Errorf("%s: the file was used: %+v", name, got)
		}
	}
	if err := os.WriteFile(saved(repo), kept, 0o600); err != nil {
		t.Fatal(err)
	}
	huge := newClosingLog(file.Head, []closingRecord{{Commit: tasks.ClosingCommit{SHA: file.Head, Subject: strings.Repeat("x", maxSavedClosing)}}})
	if saveClosingLog(repo, huge) {
		t.Error("a log too large to load was written")
	}
	if data, _ := os.ReadFile(saved(repo)); string(data) != string(kept) {
		t.Error("the too large log replaced the file")
	}
	nextProcess(repo)
	git(t, repo, "commit", "-q", "--amend", "--allow-empty", "-m", "Rewritten\n\nCoop-Task: other")
	git(t, repo, "checkout", "-q", "--orphan", "fresh")
	commit(repo, "alone")
	if got := statusClosingLog(repo); !slices.Equal(got.order, []string{"alone"}) {
		t.Errorf("a history the kept log is not part of = %v", got.order)
	}

	closingLogSlow = 0
	shallow := filepath.Join(t.TempDir(), "shallow")
	git(t, repo, "clone", "-q", "--depth", "1", "--branch", "main", "file://"+repo, shallow)
	if got := statusClosingLog(shallow); len(got.order) != 1 || fileExists(saved(shallow)) {
		t.Errorf("a shallow clone lists %v, kept %v; want one task and no file", got.order, fileExists(saved(shallow)))
	}
}

// Counting closing commits over several git calls gives every commit the counts one call gives.
func TestReadNumstatsMatchesOneCall(t *testing.T) {
	repo := initRepo(t)
	var shas []string
	for i := range 2*numstatCalls + 3 {
		lines := strings.Repeat(fmt.Sprintf("line %d\n", i), i+1)
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("f%d.txt", i%3)), []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-qm", fmt.Sprintf("Change %d", i))
		shas = append(shas, forkspace.GitOut(repo, "rev-parse", "HEAD"))
	}
	one := parseNumstatLog(forkspace.GitOut(repo, append([]string{"log", "--no-walk=unsorted", "--numstat", "--format=%x1e%H"}, shas...)...))
	if got := readNumstats(repo, shas); len(one) != len(shas) || !maps.Equal(got, one) {
		t.Errorf("counts over several calls = %v, one call = %v", got, one)
	}
}

// A count git could not make is asked for again at the next read, not kept as no lines.
func TestStatusCountsClosingLinesAgainAfterAFailure(t *testing.T) {
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "retry.txt"), []byte("1\n2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "retry.txt")
	git(t, repo, "commit", "-qm", "Add retry\n\nCoop-Task: the-task")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	log := closingAt{head: head, byTask: map[string][]tasks.ClosingCommit{"the-task": {{SHA: head, Subject: "Add retry"}}}, order: []string{"the-task"}}
	added := func(repo string) int {
		list := []tasks.ProjectTaskSnapshot{{ID: "the-task", State: "done"}}
		statusClosingCommits(repo, log, list)
		return list[0].ClosingCommits[0].Added
	}
	if got := added(t.TempDir()); got != 0 { // git fails here
		t.Fatalf("lines counted outside the repository: %d", got)
	}
	if got := added(repo); got != 2 {
		t.Errorf("lines after a failed count = %d, want 2", got)
	}
}

// A repository before its first commit is on a branch, marked unborn. A detached HEAD keeps its
// name HEAD.
func TestStatusNamesTheBranchBeforeTheFirstCommit(t *testing.T) {
	repo := initRepo(t)
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	// The desktop app follows Head: with no upstream, nothing else here changes with a commit.
	if got := statusBranchOf(repo); got == nil || got.Name != "main" || got.Head != head || got.Unborn {
		t.Errorf("after a commit the branch = %+v", got)
	}
	git(t, repo, "checkout", "-q", "--orphan", "feature/é")
	if got := statusBranchOf(repo); got == nil || got.Name != "feature/é" || got.Head != "" || !got.Unborn || got.Upstream != "" || got.Ahead == nil || len(got.Ahead) != 0 {
		t.Errorf("before the first commit the branch = %+v", got)
	}
	git(t, repo, "checkout", "-q", "main")
	git(t, repo, "checkout", "-q", "--detach")
	if got := statusBranchOf(repo); got == nil || got.Name != "HEAD" || got.Head != head || got.Unborn {
		t.Errorf("a detached HEAD = %+v", got)
	}
	if got := statusBranchOf(t.TempDir()); got != nil {
		t.Errorf("a folder outside Git has the branch %+v", got)
	}
}

// The network part names the services a filtered box of the project would be refused for, as
// coop approve finds them, from the one reading of the project's network access.
func TestStatusNetworkNamesServicesThatNeedRules(t *testing.T) {
	want := servicesRefusal(t, servicesCompose, "").Headline()
	a, repo := servicesProject(t, "", servicesCompose)
	a.rt, a.rtSet = runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, true
	if network := a.statusDocument(repo).Network; network == nil || network.ServicesNeedRules != want {
		t.Errorf("network = %+v, want services_need_rules %q", network, want)
	}
}

// The parts read beside the task read report their problems in the order the document lists them,
// as when they were read one after another: tasks, forks, network, checks, then containers.
func TestStatusProblemsKeepTheDocumentOrder(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("box: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failing := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: failing}, rtSet: true}
	forget := func() {
		statusContainerCache.Lock()
		statusContainerCache.at = time.Time{}
		statusContainerCache.Unlock()
	}
	forget()          // another test's listing must not serve this one
	t.Cleanup(forget) // nor this failed listing the next test
	var parts []string
	for _, problem := range a.statusDocument(repo).Problems {
		part, _, _ := strings.Cut(problem, ":")
		parts = append(parts, part)
	}
	if want := []string{"tasks", "forks", "network", "checks", "containers"}; !slices.Equal(parts, want) {
		t.Errorf("problems come from %q, want %q", parts, want)
	}
}

// An approval changes no file in the project but its marker, and a program waiting on the network
// review must see it at the next tick, not at the next timed reread.
func TestStatusWatchPrintsOnApproval(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: example.com}\n      protocol: tls\n      ports: [443]\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	store := openForkApprovalSnapshotStore(t)
	// The review marks the checkout and changes the pending reason, so it comes before the watch:
	// the watch then sees the approval alone.
	approve := reviewForkApprovalSnapshotProject(t, store, repo)
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	a.cfg.RepoOverride = repo
	watch := startStatusWatch(t, a, func() []string { return []string{repo} })
	pending := watch.next()
	watch.quiet()
	approve()
	approved := watch.next()
	watch.quiet()
	watch.stop()
	if !strings.Contains(pending, `"pending"`) || strings.Contains(approved, `"pending"`) {
		t.Errorf("the approval did not clear the pending review:\n%s\n%s", pending, approved)
	}
}

func TestStatusStampSeesPreservedTimes(t *testing.T) {
	repo := t.TempDir()
	stamp := func() string { return statusStampForBuild(repo, nil, "", true, "images/custom.Dockerfile") }
	for _, name := range []string{".agent/project.yaml", "images/custom.Dockerfile"} {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		save := func(data string) {
			next := path + ".next"
			if err := os.WriteFile(next, []byte(data), 0644); err != nil {
				t.Fatal(err)
			}
			when := time.Unix(1234567890, 0)
			if err := os.Chtimes(next, when, when); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, path); err != nil {
				t.Fatal(err)
			}
		}
		save("before")
		first := stamp()
		if stamp() != first {
			t.Fatal("unchanged status kept waking")
		}
		save("second")
		if stamp() == first {
			t.Errorf("missed a replacement of %s", name)
		}
	}
}

// A failed lookup must not send every subsequent tick back through Git on the
// dispatching goroutine. The next full read will try again.
func TestStatusStampUsesOnlyTheReadersGitDir(t *testing.T) {
	repo := initRepo(t)
	before := statusStamp(repo, nil, "", false)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(repo, ".git", "refs", "heads"), later, later); err != nil {
		t.Fatal(err)
	}
	if statusStamp(repo, nil, "", false) != before {
		t.Fatal("tick resolved the Git directory after a failed lookup")
	}
}

// A push replaces refs/remotes/<remote>/<branch>. The watch must see it, also for a branch
// whose name has a slash.
func TestStatusStampSeesAPushedBranch(t *testing.T) {
	repo, gitDir := t.TempDir(), t.TempDir()
	for _, ref := range []string{"refs/remotes/origin/main", "refs/remotes/origin/chore/bump"} {
		path := filepath.Join(gitDir, ref)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range []string{"refs/remotes/origin/main", "refs/remotes/origin/chore/bump"} {
		before := statusStamp(repo, nil, gitDir, false)
		// git writes <ref>.lock and renames it over the ref, which moves the folder's time.
		dir := filepath.Dir(filepath.Join(gitDir, ref))
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(dir, later, later); err != nil {
			t.Fatal(err)
		}
		if statusStamp(repo, nil, gitDir, false) == before {
			t.Errorf("the stamp did not change when %s was replaced", ref)
		}
	}
}

// box_build is the launch's own refusal of a box Dockerfile nobody built, with the command that
// builds it. A project with no box Dockerfile, and one whose boxes are not network-restricted, has
// none. The question only reads: it makes no network state.
func TestStatusBoxBuild(t *testing.T) {
	project := func(t *testing.T, yaml string, dockerfile bool) (*app, string) {
		t.Helper()
		repo := initRepo(t)
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		t.Cleanup(func() {
			if entries, _ := os.ReadDir(state); len(entries) != 0 {
				t.Errorf("the status read wrote state: %v", entries)
			}
		})
		if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		if dockerfile {
			if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte("ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
		a.cfg.RepoOverride = repo
		return a, repo
	}
	t.Run("a Dockerfile nobody built", func(t *testing.T) {
		a, repo := project(t, "box:\n  egress: filtered\n", true)
		stamp := statusStamp(repo, nil, "", false)
		var code int
		var err error
		out := captureStdout(t, func() { code, err = a.cmdStatus([]string{"--json"}) })
		var got struct {
			BoxBuild *struct {
				Reason  string   `json:"reason"`
				Command []string `json:"command"`
				Refused bool     `json:"refused"`
			} `json:"box_build"`
		}
		if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("status --json = (%d, %v)\n%s", code, err, out)
		}
		if got.BoxBuild == nil || got.BoxBuild.Reason != "No explicit project build is recorded for this client image." ||
			!slices.Equal(got.BoxBuild.Command, []string{"coop", "build", "--egress", "filtered"}) || got.BoxBuild.Refused {
			t.Fatalf("box_build = %+v\n%s", got.BoxBuild, out)
		}
		// A stale desktop launch cannot turn into an explicit approval.
		if code, err := a.cmdBuild([]string{approvedOnly}); code == 0 || err == nil || !strings.Contains(err.Error(), "no explicit project build") {
			t.Fatalf("unapproved background build = (%d, %v)", code, err)
		}
		// A watch reads the project again when the Dockerfile changes.
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(filepath.Join(repo, ".agent", "Dockerfile"), later, later); err != nil {
			t.Fatal(err)
		}
		if statusStamp(repo, nil, "", false) == stamp {
			t.Error("the stamp did not move with the box Dockerfile")
		}
	})
	for name, tc := range map[string]struct {
		yaml       string
		dockerfile bool
	}{
		"no box Dockerfile":        {"box:\n  egress: filtered\n", false},
		"open networking":          {"box:\n  egress: open\n", true},
		"a project file is broken": {"box: [\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := project(t, tc.yaml, tc.dockerfile)
			doc := a.statusDocument(repo)
			if doc.BoxBuild != nil {
				t.Fatalf("box_build = %+v, want none", doc.BoxBuild)
			}
			if body, err := json.Marshal(doc); err != nil || strings.Contains(string(body), "box_build") {
				t.Fatalf("the document names box_build: %v\n%s", err, body)
			}
		})
	}
}

// The watch's stamp check lists a project's queues again only when project.yaml changed.
func TestTickQueuesListsAgainOnlyWhenProjectFileChanged(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, ".agent", "project.yaml")
	if err := os.MkdirAll(filepath.Join(repo, ".agent", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: &config.Config{}}
	w := &statusWatched{}
	write("subprojects: [one]\n", time.Minute)
	first := a.tickQueues(repo, w)
	if len(first) != 2 || w.queuesStamp == "" {
		t.Fatalf("first listing = %v under %q, want the root and one member, kept", first, w.queuesStamp)
	}
	// Kept: the list is the same slice while the file is unchanged.
	w.queues = append(w.queues[:0:0], "kept")
	if got := a.tickQueues(repo, w); len(got) != 1 || got[0] != "kept" {
		t.Fatalf("an unchanged file listed again: %v", got)
	}
	write("subprojects: [one, two]\nbox:\n  dockerfile: images/custom.Dockerfile\n", time.Minute+time.Second)
	if got := a.tickQueues(repo, w); len(got) != 3 {
		t.Fatalf("a changed file gave %v, want three queues", got)
	}
	if w.dockerfile != "images/custom.Dockerfile" {
		t.Fatalf("still watching %q after a project change", w.dockerfile)
	}
	stamp := func() string {
		queues := a.tickQueues(repo, w)
		return statusStampForBuild(repo, queues, "", true, w.dockerfile)
	}
	before := stamp()
	if err := os.MkdirAll(filepath.Join(repo, "images"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, w.dockerfile), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if stamp() == before {
		t.Fatal("missed a new Dockerfile under an unchanged project configuration")
	}
	// A sync can preserve both the length and the modification time.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	next := path + ".tmp"
	if err := os.WriteFile(next, []byte("subprojects: [one, two]\nbox:\n  dockerfile: images/second.Dockerfile\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(next, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if a.tickQueues(repo, w); w.dockerfile != "images/second.Dockerfile" {
		t.Fatal("missed a same-size configuration replacement")
	}
	// A file written just now is not kept: a coarse clock gives two quick writes one time.
	write("subprojects: [one]\n", 0)
	if got := a.tickQueues(repo, w); len(got) != 2 || w.queuesStamp != "" {
		t.Fatalf("a fresh file gave %v kept under %q, want two queues and nothing kept", got, w.queuesStamp)
	}
	// A file that does not parse keeps nothing, so the error is found again by the read.
	write("subprojects: [\n", time.Minute)
	if a.tickQueues(repo, w); w.queuesStamp != "" {
		t.Fatalf("a broken file was kept under %q", w.queuesStamp)
	}
}

// One task id can be done in two queues of a project, and a trailer holds only the id. Each
// commit goes to the task that was done first at or after it; neither task shows the other's.
func TestClosingCommitsOfOneIDInTwoQueuesGoToTheTaskDoneAfterThem(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 20, 10, minute, 0, 0, time.UTC) }
	done := func(queue string, minute int) tasks.ProjectTaskSnapshot {
		return tasks.ProjectTaskSnapshot{
			ID: "same", State: "done", Queue: queue, UpdatedAt: at(59),
			StatePeriods: []tasks.StatePeriod{{State: "in_progress", Since: at(0)}, {State: "done", Since: at(minute)}},
		}
	}
	list := []tasks.ProjectTaskSnapshot{done("root", 30), done("portal", 10), {ID: "same", State: "todo"}}
	log := closingAt{
		head:  "h",
		order: []string{"same"},
		byTask: map[string][]tasks.ClosingCommit{"same": {
			{SHA: "late", Subject: "after both"}, {SHA: "second", Subject: "root's"}, {SHA: "first", Subject: "portal's"},
		}},
		written: map[string]time.Time{"first": at(9), "second": at(29), "late": at(45)},
	}
	statusGitCache.Lock()
	for _, sha := range []string{"first", "second", "late"} {
		statusGitCache.stats[sha] = [2]int{1, 0}
	}
	statusGitCache.Unlock()
	statusClosingCommits(t.TempDir(), log, list)
	shas := func(task tasks.ProjectTaskSnapshot) (out []string) {
		for _, c := range task.ClosingCommits {
			out = append(out, c.SHA)
		}
		return out
	}
	if got := shas(list[0]); !slices.Equal(got, []string{"late", "second"}) {
		t.Errorf("root's task has %v, want its own commit and the one written after both", got)
	}
	if got := shas(list[1]); !slices.Equal(got, []string{"first"}) {
		t.Errorf("portal's task has %v, want only its own commit", got)
	}
	if list[2].ClosingCommits != nil {
		t.Errorf("a todo task of the id lists %v", list[2].ClosingCommits)
	}
	// With no done note in the log, the task's last change is its done time.
	if got := taskClosedAt(tasks.ProjectTaskSnapshot{UpdatedAt: at(7)}); !got.Equal(at(7)) {
		t.Errorf("done time without a note = %v", got)
	}
}

// A program finds a dev server's address without reading its output: each serve port has its host port,
// and says whether a running box publishes it.
func TestStatusSaysWhichServePortsArePublished(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(forkspace.TestExecutionRegistryRootEnv, t.TempDir())
	writeProjectYAML(t, repo, "serve:\n  command: npm run dev\n  ports: [3000, 4000]\n")
	server, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionInteractive, Role: forkspace.ExecutionRoleSandbox, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, server) })
	host := project.HostPort(repo, 4000)
	a := &app{cfg: freshConfig(t), rt: fakeStatusRuntimePublishing(t, repo, server.ID, fmt.Sprintf("127.0.0.1:%d->4000/tcp", host)), rtSet: true}
	statusContainerCache.Lock()
	statusContainerCache.at = time.Time{}
	statusContainerCache.Unlock()
	want := fmt.Sprintf(`[{"host":%d,"port":3000,"scheme":"http","published":false},{"host":%d,"port":4000,"scheme":"http","published":true}]`, project.HostPort(repo, 3000), host)
	doc := a.statusDocument(repo)
	if got, _ := json.Marshal(doc.ServePorts); string(got) != want {
		t.Fatalf("serve_ports = %s, want %s (problems %v)", got, want, doc.Problems)
	}
	// A runtime that does not answer says nothing about the port, which is not the same as unpublished.
	a.rt = runtime.Runtime{Name: filepath.Join(t.TempDir(), "gone")}
	want = strings.NewReplacer(`,"published":false`, "", `,"published":true`, "").Replace(want)
	doc = a.statusDocument(repo)
	if got, _ := json.Marshal(doc.ServePorts); string(got) != want || !slices.ContainsFunc(doc.Problems, func(p string) bool { return strings.HasPrefix(p, "containers: ") }) {
		t.Fatalf("with no runtime, serve_ports = %s, want %s (problems %v)", got, want, doc.Problems)
	}
	for entry, published := range map[string]bool{
		"127.0.0.1:4000->4000/tcp": true, "[::1]:4000->80/tcp": true, "127.0.0.1:3999-4001->3999-4001/tcp": true,
		"127.0.0.1:40000->4000/tcp": false, "4000/tcp": false, "": false,
	} {
		if publishesHostPort(entry, 4000) != published {
			t.Errorf("publishesHostPort(%q, 4000) = %v", entry, !published)
		}
	}
}
