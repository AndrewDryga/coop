package forkctl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/starttoken"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// An unreported cost is omitted, never rendered as a free run.
func TestCostLine(t *testing.T) {
	if got := (forkStatus{}).costLine(); got != "" {
		t.Errorf("a fork with no reported cost = %q, want it omitted", got)
	}
	if got := (forkStatus{Cost: 12.3}).costLine(); got != "$12.30" {
		t.Errorf("costLine(12.3) = %q, want $12.30", got)
	}
}

// The listing ends with the fork count and the forks that wait on a person, each group naming its
// first three forks and counting the rest, so a long listing does not hide a failed fork.
func TestForkSummaryNamesForksThatNeedAttention(t *testing.T) {
	var statuses []forkStatus
	for i := range 25 {
		s := forkStatus{Name: fmt.Sprintf("f%02d", i)}
		switch {
		case i < 5:
			s.LoopError = "exit 1"
		case i == 5:
			s.StartError = "the box image is not built"
		case i == 6:
			s.Ready, s.Drift = true, driftConflicts
		case i < 9:
			s.Ready = true
		}
		statuses = append(statuses, s)
	}
	want := "25 forks · 6 failed: f00, f01, f02 +3 · 1 conflicting: f06 · 2 ready to merge: f07, f08"
	if got := forkSummary(statuses); got != want {
		t.Errorf("forkSummary = %q, want %q", got, want)
	}
	if got := forkSummary(statuses[9:]); got != "16 forks" {
		t.Errorf("forkSummary with no fork waiting = %q, want the count alone", got)
	}
}

// The listing renders the assignment PHASES, so a fork with reviewed-but-unmerged work is never
// described as done. gatherForkStatus folds reviewing and ready into Counts.Done for the machine
// projection; the human line must not reuse that number.
func TestTasksLineRendersEachPhase(t *testing.T) {
	s := forkStatus{Doing: 1, Reviewing: 1, Blocked: 1}
	if got, want := s.tasksLine(), "1 in progress · 1 being reviewed · 1 blocked"; got != want {
		t.Errorf("tasksLine = %q, want %q", got, want)
	}
	if got, want := (forkStatus{ReadyTasks: 1}).tasksLine(), "1 ready to merge"; got != want {
		t.Errorf("ready tasksLine = %q, want %q", got, want)
	}
	if got := (forkStatus{}).tasksLine(); got != "" {
		t.Errorf("a fork with no tracked task = %q, want it omitted", got)
	}
}

// An uncommitted tree is stated in words; the glyph it replaced meant nothing on its own.
func TestChangesLine(t *testing.T) {
	if got, want := (forkStatus{Ins: 18, Del: 4}).changesLine(), "+18 −4"; got != want {
		t.Errorf("changesLine = %q, want %q", got, want)
	}
	if got, want := (forkStatus{Ins: 18, Del: 4, Dirty: true}).changesLine(), "+18 −4 · uncommitted changes"; got != want {
		t.Errorf("dirty changesLine = %q, want %q", got, want)
	}
}

// Every machine state has a human translation; the machine value itself is the JSON contract and
// is never rewritten (see forkLsJSON).
func TestStateWordsCoversEveryState(t *testing.T) {
	for state, want := range map[string]string{
		"running":        "background loop running",
		"launch-wait":    "waiting to start services",
		"elsewhere":      "background loop started on Linux",
		"active":         "agent running",
		"session":        "reserved for a session",
		"parked":         "waiting",
		"landing":        "merging",
		"ready":          "ready to merge",
		"failed":         "stopped",
		"partly-removed": "partly removed",
		"cleanup":        "cleanup needed",
		"unknown":        "status unavailable",
		"idle":           "idle",
	} {
		if got := stateWords(state, "Linux"); got != want {
			t.Errorf("stateWords(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestForkStatusDoesNotHideCorruptGeneration(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(forkspace.Workspace(repo, "broken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forkspace.StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forkspace.GenerationPath(repo, "broken"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := (&Control{}).gatherForkStatus(repo, "broken", tasks.ReadProjectSnapshot(repo, nil))
	if status.stateCell() != "unknown" || len(status.Problems) == 0 {
		t.Fatalf("corrupt generation status = %+v, cell=%q", status, status.stateCell())
	}
}

// Forks read side by side keep the order of their names, each with the status a read of that fork
// alone gives.
func TestForkStatusesKeepTheOrderOfTheirNames(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	names := []string{"a-broken", "b-plain", "c-broken", "d-missing"}
	for _, name := range names[:3] {
		if err := os.MkdirAll(forkspace.Workspace(repo, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(forkspace.StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a-broken", "c-broken"} {
		if err := os.WriteFile(forkspace.GenerationPath(repo, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := tasks.ReadProjectSnapshot(repo, nil)
	c := &Control{}
	got := c.gatherForkStatuses(repo, names, snapshot)
	if len(got) != len(names) {
		t.Fatalf("%d statuses for %d forks", len(got), len(names))
	}
	for i, name := range names {
		if want := c.gatherForkStatus(repo, name, snapshot); !reflect.DeepEqual(got[i], want) {
			t.Errorf("status %d = %+v, want %+v", i, got[i], want)
		}
	}
}

// The listing reads a fork's branch and whether it has uncommitted work in one Git call. In every
// state a fork's folder can be in, the answer is the one the two separate reads give.
func TestForkWorkTreeMatchesTheSeparateReads(t *testing.T) {
	ws := initRepo(t)
	git(t, ws, "checkout", "-qb", "feature/ünï")
	check := func(state, wantBranch string, wantDirty bool) {
		t.Helper()
		branch, dirty := forkWorkTree(ws)
		if branch != wantBranch || dirty != wantDirty {
			t.Errorf("%s: branch %q dirty %v, want %q %v", state, branch, dirty, wantBranch, wantDirty)
		}
		if one, two := gitBranch(ws), gitDirty(ws); branch != one || dirty != two {
			t.Errorf("%s: branch %q dirty %v, but the separate reads say %q %v", state, branch, dirty, one, two)
		}
	}
	check("clean", "feature/ünï", false)
	note := filepath.Join(ws, "# a new file")
	if err := os.WriteFile(note, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("untracked file", "feature/ünï", true)
	git(t, ws, "add", "-A")
	check("staged file", "feature/ünï", true)
	git(t, ws, "commit", "-qm", "note")
	git(t, ws, "checkout", "-q", "--detach")
	check("detached", "HEAD", false)
	if err := os.WriteFile(filepath.Join(ws, ".git", "index"), []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("damaged index", "HEAD", false)
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	check("folder gone", "", false)
}

// A background loop that a coop on another operating system started, as one in a Linux container
// sharing this folder with macOS, is recorded with a pid this kernel cannot check, whether that pid
// is missing here or belongs to a process here. The listing called such a record a cleanup, pointing
// at a stop that refuses it, or "status unavailable" once the loop's own sandbox record, unverifiable
// for the same reason, was there too. It now says which system started the loop, in words and in the
// JSON, and calls it neither cleanup nor running.
func TestForkLsNamesTheSystemThatStartedALoop(t *testing.T) {
	system := forkspace.ProcTokenSystem(starttoken.Foreign())
	wantText := "Forks\n\n  perf · background loop started on " + system + " · updated 7 days ago\n\n1 fork\nReview a fork: coop fork review <name>\n"
	const wantStatus = `{"state":"elsewhere","tasks":{"todo":0,"in_progress":0,"done":0,"blocked":0},` +
		`"active_sandboxes":0,"parked_sandboxes":0,"cleanup_sandboxes":0,"unverified_sandboxes":%d,` +
		`"detached_running":false,"detached_system":%q,"workspace_reserved":false,"candidate":false,` +
		`"landing":false,"cleanup_pending":false,"isolated":false%s,` +
		`"insertions":0,"deletions":0,"uncommitted":false,"updated_at":%s,` +
		`"phases":{"in_progress":0,"reviewing":0,"ready":0,"blocked":0}}`
	for _, tc := range []struct {
		name string
		pid  int
	}{{"pid missing here", 2147483645}, {"pid alive here", os.Getpid()}} {
		pid := tc.pid
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			workspace := forkspace.Workspace(repo, "perf")
			if err := os.MkdirAll(workspace, 0o755); err != nil {
				t.Fatal(err)
			}
			unlock, err := forkspace.LockState(repo, "perf")
			if err != nil {
				t.Fatal(err)
			}
			identity, err := forkspace.EnsureGenerationLocked(repo, "perf")
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			worker := forkspace.WorkerState{Pid: pid, Token: starttoken.Foreign(), Generation: identity.Generation}
			if err := forkspace.WriteWorkerState(repo, "perf", worker); err != nil {
				t.Fatal(err)
			}
			// A fixed age keeps the heading's "updated" part out of the test's timing.
			lastWeek := time.Now().Add(-7*24*time.Hour - time.Hour)
			if err := os.Chtimes(workspace, lastWeek, lastWeek); err != nil {
				t.Fatal(err)
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo}}
			updatedAt, err := json.Marshal(lastWeek.UTC())
			if err != nil {
				t.Fatal(err)
			}

			text, stderr, status := listForkStatus(t, c, "perf")
			if text != wantText {
				t.Errorf("fork ls printed:\n%s\nwant:\n%s", text, wantText)
			}
			if stderr != "" {
				t.Errorf("fork ls reported a problem:\n%s", stderr)
			}
			if want := fmt.Sprintf(wantStatus, 0, system, "", updatedAt); status != want {
				t.Errorf("fork ls --json status =\n%s\nwant\n%s", status, want)
			}

			sandbox := forkspace.ExecutionRecord{
				Version: 1, ID: strings.Repeat("c", 32), Kind: forkspace.ExecutionForkLoop,
				Role: forkspace.ExecutionRoleDetachedWorker, Workspace: workspace, Fork: &identity,
				SourceID: "fork-loop-perf-" + string(identity.Generation), PID: pid, Token: starttoken.Foreign(),
				StartedAt: time.Now().UTC(),
			}
			body, err := json.Marshal(sandbox)
			if err != nil {
				t.Fatal(err)
			}
			executionDir := filepath.Join(forkspace.StateDir(repo), "executions")
			if err := os.MkdirAll(executionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(executionDir, sandbox.ID+".json"), append(body, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			cause := "sandbox " + sandbox.ID + " was started on " + system + "; check it there"
			text, stderr, status = listForkStatus(t, c, "perf")
			if text != wantText {
				t.Errorf("fork ls beside the loop's sandbox printed:\n%s\nwant:\n%s", text, wantText)
			}
			if !strings.Contains(stderr, cause) {
				t.Errorf("fork ls did not report %q:\n%s", cause, stderr)
			}
			if want := fmt.Sprintf(wantStatus, 1, system, `,"problems":[`+strconv.Quote(cause)+`]`, updatedAt); status != want {
				t.Errorf("fork ls --json status beside the loop's sandbox =\n%s\nwant\n%s", status, want)
			}
		})
	}
}

// A fork whose first agent start stopped short (an image to build, an account that could not be
// used) has done nothing yet, so coop fork ls says it never started and why, instead of "idle". The
// JSON state keeps its contract, and the reason is text in a folder the agent can write, so it is
// escaped. Any other state still speaks for itself.
func TestForkLsShowsAForkThatNeverStarted(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := forkspace.Workspace(repo, "perf")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	_, err = forkspace.EnsureGenerationLocked(repo, "perf")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	NoteForkStart(workspace, true, false, fmt.Errorf("the box image is not built\x1b[2J\nsecond line"))
	lastWeek := time.Now().Add(-7*24*time.Hour - time.Hour)
	if err := os.Chtimes(workspace, lastWeek, lastWeek); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	text, stderr, status := listForkStatus(t, c, "perf")
	want := "Forks\n\n  perf · never started · updated 7 days ago\n    Start failed: the box image is not built\\u001B[2J\n\n1 fork · 1 failed: perf\nReview a fork: coop fork review <name>\n"
	if text != want || stderr != "" {
		t.Errorf("fork ls printed:\n%s\n%s\nwant:\n%s", text, stderr, want)
	}
	if !strings.Contains(status, `"state":"idle"`) {
		t.Errorf("fork ls --json changed the machine state: %s", status)
	}
	if !(forkStatus{StartError: "x"}).neverStarted() || (forkStatus{StartError: "x", Running: true}).neverStarted() ||
		(forkStatus{}).neverStarted() {
		t.Error("only an otherwise idle fork with a start note reads as never started")
	}
	// A start that reaches the agent removes the note; a later failure of a fork that has run before
	// does not bring it back.
	NoteForkStart(workspace, false, true, nil)
	NoteForkStart(workspace, false, false, fmt.Errorf("account refused"))
	if note := ReadForkStartError(workspace); note != "" {
		t.Errorf("a fork whose agent ran still has the start note %q", note)
	}
}

// A fork whose box waits to start its services reads as waiting, naming what it waits for as the wait
// does in the fork's log, and as running again once the wait ends. Shown only in the log, the wait left
// the fork reading "background loop running" for as long as it lasted (2026-11-05).
func TestForkLsShowsAForkWaitingToStartItsServices(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := forkspace.Workspace(repo, "perf")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "perf")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	worker := forkspace.WorkerState{Pid: os.Getpid(), Token: forkspace.ProcStartToken(os.Getpid()), Generation: identity.Generation}
	if err := forkspace.WriteWorkerState(repo, "perf", worker); err != nil {
		t.Fatal(err)
	}
	lastWeek := time.Now().Add(-7*24*time.Hour - time.Hour)
	if err := os.Chtimes(workspace, lastWeek, lastWeek); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	const running = "Forks\n\n  perf · background loop running · updated 7 days ago\n\n1 fork\nReview a fork: coop fork review <name>\n"
	if text, stderr, _ := listForkStatus(t, c, "perf"); text != running || stderr != "" {
		t.Fatalf("fork ls before the wait printed:\n%s\n%s\nwant:\n%s", text, stderr, running)
	}

	forget := forkspace.NoteLaunchWait(repo, "perf", []string{"a loop in fork perf"})
	text, stderr, status := listForkStatus(t, c, "perf")
	want := "Forks\n\n  perf · waiting to start services · updated 7 days ago\n" +
		"    Waiting for another box in this project. Running now: a loop in fork perf.\n\n1 fork\nReview a fork: coop fork review <name>\n"
	if text != want || stderr != "" {
		t.Errorf("fork ls while its box waits printed:\n%s\n%s\nwant:\n%s", text, stderr, want)
	}
	if !strings.Contains(status, `"state":"launch-wait"`) || !strings.Contains(status, `"launch_wait":["a loop in fork perf"]`) {
		t.Errorf("fork ls --json while its box waits: %s", status)
	}

	forget()
	text, _, status = listForkStatus(t, c, "perf")
	if text != running || !strings.Contains(status, `"state":"running"`) || strings.Contains(status, "launch_wait") {
		t.Errorf("fork ls once the wait ended printed:\n%s\n%s", text, status)
	}
}

// listForkStatus runs coop fork ls and coop fork ls --json, and returns the listing, what the listing
// printed to stderr, and the named fork's JSON status, compacted.
func listForkStatus(t *testing.T, c *Control, name string) (text, stderr, status string) {
	t.Helper()
	var code int
	var err error
	text = captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, err = c.ForkLs(nil) })
	})
	if code != 0 || err != nil {
		t.Fatalf("fork ls = (%d, %v)", code, err)
	}
	out := captureStdout(t, func() { code, err = c.ForkLs([]string{"--json"}) })
	if code != 0 || err != nil {
		t.Fatalf("fork ls --json = (%d, %v)", code, err)
	}
	var got struct {
		Workspaces []struct {
			Name   string          `json:"name"`
			Status json.RawMessage `json:"status"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	for _, workspace := range got.Workspaces {
		if workspace.Name == name {
			var compact bytes.Buffer
			if err := json.Compact(&compact, workspace.Status); err != nil {
				t.Fatal(err)
			}
			return text, stderr, compact.String()
		}
	}
	t.Fatalf("fork ls --json did not list fork %s:\n%s", name, out)
	return "", "", ""
}

// A folder that holds only empty folders, such as the lone .git a box's bind mount makes again at a
// removed fork's path, is no fork: coop fork rm and coop fork <name> take it for one that is gone, so
// coop fork ls, coop fork ls --json and coop status --json leave it out. A folder that holds a file
// is still listed. A shell a worker record names is listed for that record, as cleanup.
func TestForkListingsLeaveOutAFolderOfEmptyFolders(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	for _, name := range []string{"shell", "recorded"} {
		if err := os.MkdirAll(filepath.Join(forkspace.Workspace(repo, name), ".git", "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	head := filepath.Join(forkspace.Workspace(repo, "old"), ".git", "HEAD")
	if err := os.MkdirAll(filepath.Dir(head), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(head, []byte("ref: refs/heads/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forkspace.StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forkspace.PidPath(repo, "recorded"), []byte("unreadable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}

	text, _, status := listForkStatus(t, c, "old")
	if strings.Contains(text, "shell") || !strings.Contains(text, "  old · idle") {
		t.Errorf("fork ls printed:\n%s", text)
	}
	if !strings.Contains(status, `"state":"idle"`) {
		t.Errorf("fork ls --json status of the folder with a file: %s", status)
	}
	if _, _, status = listForkStatus(t, c, "recorded"); !strings.Contains(status, `"state":"cleanup"`) {
		t.Errorf("fork ls --json status of the shell with a worker record: %s", status)
	}
	// coop status --json lists ForkStatuses' workspaces.
	payload, err := c.ForkStatuses(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(payload["workspaces"])
	if err != nil {
		t.Fatal(err)
	}
	var workspaces []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &workspaces); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, workspace := range workspaces {
		names = append(names, workspace.Name)
	}
	if want := []string{"root", "old", "recorded"}; !slices.Equal(names, want) {
		t.Errorf("coop status --json lists workspaces %q, want %q", names, want)
	}
	for _, fork := range tasks.ReadProjectSnapshot(repo, nil).Forks {
		if fork.Name == "shell" {
			t.Error("the project snapshot lists the shell as a fork")
		}
	}
}

// A fork whose folder is gone, or holds only empty folders, while its generation record stays, as a
// removal that stopped partway leaves it, is listed as partly removed with the command that finishes
// the removal, and with no problem: it was "status unavailable" with two warnings. That command
// removes it.
func TestForkListingsNameThePartlyRemovedForkAndItsRm(t *testing.T) {
	for _, shell := range []bool{true, false} {
		t.Run(map[bool]string{true: "shell", false: "missing"}[shell], func(t *testing.T) {
			repo := initRepo(t)
			ws, _ := boundForkWithNotes(t, repo, "partway")
			if err := os.RemoveAll(ws); err != nil {
				t.Fatal(err)
			}
			if shell {
				if err := os.MkdirAll(filepath.Join(ws, ".git", "objects"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			text, stderr, status := listForkStatus(t, c, "partway")
			if !strings.Contains(text, "\n  partway · partly removed") || !strings.Contains(text, "\n    Finish removing it: coop fork rm partway\n") || stderr != "" {
				t.Errorf("fork ls printed:\n%s\nand to stderr:\n%s", text, stderr)
			}
			if !strings.Contains(status, `"state":"partly-removed"`) || strings.Contains(status, "problems") {
				t.Errorf("fork ls --json status: %s", status)
			}
			if payload, err := c.ForkStatuses(repo, false); err != nil || payload["problems"] != nil {
				t.Errorf("coop status --json problems = %v, %v", payload["problems"], err)
			}
			if !forkspace.PartlyRemoved(repo, "partway") || !slices.Equal(forkspace.PartlyRemovedNames(repo), []string{"partway"}) {
				t.Error("the fork coop fork ls shows as partly removed is not PartlyRemoved")
			}

			var code int
			var err error
			captureStderr(t, func() { code, err = c.ForkRm([]string{"partway", "--yes"}) })
			if code != 0 || err != nil {
				t.Fatalf("coop fork rm partway = (%d, %v)", code, err)
			}
			if left := forkRemains(t, repo, "partway"); len(left) > 0 {
				t.Fatalf("coop fork rm exited 0 and left: %q", left)
			}
		})
	}
}

// A fork that only another record names, here a task assignment, with its folder and generation
// record gone, is not partly removed: coop fork rm may find nothing of it to remove, so the listing
// gives no rm advice for it, and rm completion does not offer it.
func TestForkListingsGiveNoRmAdviceWithoutAGenerationRecord(t *testing.T) {
	for _, shell := range []bool{true, false} {
		t.Run(map[bool]string{true: "shell", false: "missing"}[shell], func(t *testing.T) {
			repo, _, ws := forkAssignedFixLogin(t)
			if err := os.RemoveAll(ws); err != nil {
				t.Fatal(err)
			}
			if shell {
				if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(forkspace.GenerationPath(repo, "f2")); err != nil {
				t.Fatal(err)
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			text, _, status := listForkStatus(t, c, "f2")
			if strings.Contains(text, "partly removed") || strings.Contains(text, "coop fork rm f2") || strings.Contains(status, "partly-removed") {
				t.Errorf("fork ls gives rm advice for a fork with no generation record:\n%s\n%s", text, status)
			}
			if forkspace.PartlyRemoved(repo, "f2") || slices.Contains(forkspace.PartlyRemovedNames(repo), "f2") {
				t.Error("a fork with no generation record counts as partly removed")
			}
		})
	}
}

// A partly removed fork ranks below every state of a fork that still runs, has a box or is being
// merged, since coop fork rm refuses those or must stop them first, and above the states of its work.
func TestPartlyRemovedRanksBelowTheStatesRmWaitsFor(t *testing.T) {
	for _, tc := range []struct {
		status forkStatus
		want   string
	}{
		{forkStatus{}, "partly-removed"},
		{forkStatus{Elsewhere: "Linux"}, "elsewhere"},
		{forkStatus{UnverifiedSandboxes: 1}, "unknown"},
		{forkStatus{Cleanup: true}, "cleanup"},
		{forkStatus{Problems: []string{"generation: unreadable"}}, "unknown"},
		{forkStatus{LaunchWaiting: true}, "launch-wait"},
		{forkStatus{Running: true}, "running"},
		{forkStatus{Active: 1}, "active"},
		{forkStatus{Reserved: true}, "session"},
		{forkStatus{Parked: 1}, "parked"},
		{forkStatus{Landing: true}, "landing"},
		{forkStatus{Ready: true, Drift: driftConflicts}, "partly-removed"},
		{forkStatus{Ready: true}, "partly-removed"},
		{forkStatus{LoopError: "the loop stopped"}, "partly-removed"},
	} {
		tc.status.PartlyRemoved = true
		if got := tc.status.stateCell(); got != tc.want {
			t.Errorf("stateCell(%+v) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestForkStatusKeepsExactCleanupActionVisibleBesideProblems(t *testing.T) {
	status := forkStatus{Cleanup: true, Problems: []string{"workspace is missing"}}
	if got := status.stateCell(); got != "cleanup" {
		t.Fatalf("cleanup-pending damaged fork state = %q, want cleanup", got)
	}
}

func TestSummarizeForkExecutionsKeepsEveryLivenessClassVisible(t *testing.T) {
	observations := []forkspace.ExecutionObservation{
		{Record: forkspace.ExecutionRecord{ID: "active"}, Running: true, Active: true},
		{Record: forkspace.ExecutionRecord{ID: "parked"}, Running: true},
		{Record: forkspace.ExecutionRecord{ID: "stale"}, Stale: true},
		{Record: forkspace.ExecutionRecord{ID: "unknown"}},
	}
	active, parked, cleanup, unverified, problems := summarizeForkExecutions(observations)
	if active != 1 || parked != 1 || cleanup != 1 || unverified != 1 || len(problems) != 1 {
		t.Fatalf("execution summary = active %d parked %d cleanup %d unverified %d problems %v",
			active, parked, cleanup, unverified, problems)
	}
	if got := (forkStatus{Parked: parked}).stateCell(); got != "parked" {
		t.Fatalf("parked execution state = %q", got)
	}
	if got := (forkStatus{Active: active}).stateCell(); got != "active" {
		t.Fatalf("active execution state = %q", got)
	}
	if got := (forkStatus{UnverifiedSandboxes: unverified}).stateCell(); got != "unknown" {
		t.Fatalf("unverified execution state = %q", got)
	}
}

// A sandbox record another operating system wrote names that system; one this host wrote but
// cannot check keeps the plain warning.
func TestSandboxWarningNamesTheSystemThatStartedIt(t *testing.T) {
	foreign := forkspace.ExecutionObservation{Record: forkspace.ExecutionRecord{ID: "f", Token: starttoken.Foreign()}, Foreign: true}
	local := forkspace.ExecutionObservation{Record: forkspace.ExecutionRecord{ID: "l", Token: starttoken.Stale()}}
	_, _, _, unverified, problems := summarizeForkExecutions([]forkspace.ExecutionObservation{foreign, local})
	want := []string{"sandbox f was started on " + forkspace.ProcTokenSystem(starttoken.Foreign()) + "; check it there", "sandbox l liveness is unverifiable"}
	if unverified != 2 || !slices.Equal(problems, want) {
		t.Errorf("summarizeForkExecutions = %d, %q; want 2, %q", unverified, problems, want)
	}
}

func TestForkListsTaskGenerationForIdleWork(t *testing.T) {
	repo, _, identity, c := forkLoopFixture(t)
	_, _, status := listForkStatus(t, c, identity.Name)
	if !strings.Contains(status, fmt.Sprintf(`"task_generation":%q`, identity.Generation)) {
		t.Fatalf("missing idle fork identity in %s", status)
	}
	snapshot := tasks.ReadProjectSnapshot(repo, nil)
	snapshot.Problems = []string{"other fork unreadable"}
	if s := c.gatherForkStatus(repo, identity.Name, snapshot); s.TaskGeneration != identity.Generation {
		t.Fatal("another fork should not block this checkout")
	}
	snapshot.Forks[0].CandidateUnknown = true
	if s := c.gatherForkStatus(repo, identity.Name, snapshot); s.TaskGeneration != "" {
		t.Fatal("unknown review state must keep assignments closed")
	}
	snapshot.Forks[0].CandidateUnknown = false
	snapshot.Forks[0].CandidatePhase = "reworking"
	if s := c.gatherForkStatus(repo, identity.Name, snapshot); s.TaskGeneration != "" {
		t.Fatal("a candidate in rework cannot take more tasks")
	}
}
