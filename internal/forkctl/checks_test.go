package forkctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// namedChecksGate is the parent's gate in these tests: three named checks.
const namedChecksGate = "gate:\n  lint: make lint\n  test: go test ./...\n  docs: make docs\n"

// setupNamedChecksFork is a parent whose committed project.yaml names three checks, and a fork
// "perf" that commits work of its own and a project.yaml that would run only one check that always
// passes. The parent then moves on, so the fork's work is rebased before it is checked.
func setupNamedChecksFork(t *testing.T) (repo, ws string) {
	t.Helper()
	repo = initRepo(t)
	writeTaskFile(t, filepath.Join(repo, project.File), namedChecksGate)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "name the checks")
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(ws, "fork.txt"), "fork\n")
	writeTaskFile(t, filepath.Join(ws, project.File), "gate:\n  lint: \"true\"\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "fork work")
	writeTaskFile(t, filepath.Join(repo, "parent.txt"), "parent\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "parent moves")
	return repo, ws
}

// checkBoxes stands in for each check's box: the test check fails with exit code 2 (or code when
// set), every check prints its own line, and ran keeps the commands in the order they ran.
type checkBoxes struct {
	ran  []string
	code map[string]int
}

func (b *checkBoxes) exit(_ string, check gateCheck, output io.Writer) (int, error) {
	b.ran = append(b.ran, ui.ShellLine(check.command))
	if output != nil {
		fmt.Fprintf(output, "output of %s\n", check.name)
	}
	if code, ok := b.code[check.name]; ok {
		return code, nil
	}
	return 0, nil
}

func namedChecksControl(repo string, boxes *checkBoxes) *Control {
	return &Control{
		cfg:       &config.Config{RepoOverride: repo, BaseImage: "gate-image", ConfigDir: filepath.Join(filepath.Dir(repo), "conf")},
		rt:        runtime.Runtime{Name: "true"},
		checkExit: boxes.exit,
	}
}

// Each named check runs in the parent's order, a failed one does not stop the rest, and the review
// reports each one: --json with its state, exit code, duration and its own output; the dossier and
// the live progress with one line each. The run is kept as the fork's last check run, which
// coop fork ls --json shows. The fork's own project.yaml, which names another check, changes nothing.
func TestNamedChecksEachReportInTheReview(t *testing.T) {
	repo, ws := setupNamedChecksFork(t)
	t.Setenv("TMPDIR", t.TempDir())
	boxes := &checkBoxes{code: map[string]int{"test": 2}}
	c := namedChecksControl(repo, boxes)
	var code int
	var err error
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { code, err = c.ForkReview([]string{"perf", "--json", "--gate", "--stat"}) })
	})
	if code != 1 || err != nil {
		t.Fatalf("review --json --gate = (%d, %v), want (1, nil)\n%s", code, err, stderr)
	}
	want := []string{"make lint", "go test ./...", "make docs"}
	if !reflect.DeepEqual(boxes.ran, want) {
		t.Fatalf("checks ran %q, want the parent's %q in order", boxes.ran, want)
	}
	var got reviewJSONForTest
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out)
	}
	if got.Checks.State != "failed" || !got.Checks.Configured || len(got.Checks.List) != 3 {
		t.Fatalf("checks = %+v", got.Checks)
	}
	for i, wantCheck := range []struct{ name, command, state string }{
		{"lint", "make lint", "passed"}, {"test", "go test ./...", "failed"}, {"docs", "make docs", "passed"},
	} {
		check := got.Checks.List[i]
		wantCode := map[string]int{"passed": 0, "failed": 2}[wantCheck.state]
		if check.Name == nil || *check.Name != wantCheck.name || check.Command != wantCheck.command || check.State != wantCheck.state ||
			check.ExitCode == nil || *check.ExitCode != wantCode || check.DurationMS == nil {
			t.Errorf("check %d = %+v, want %+v", i, check, wantCheck)
		}
		// Each check's output is its own.
		if check.Output != "output of "+wantCheck.name+"\n" || check.OutputTruncated {
			t.Errorf("check %s output = %q", wantCheck.name, check.Output)
		}
	}
	for _, line := range []string{"  Running lint: make lint\n", "✓ lint passed in 0s\n", "  Running test: go test ./...\n",
		"✗ test failed in 0s, exit code 2\n", "✓ docs passed in 0s\n"} {
		if !strings.Contains(stderr, line) {
			t.Errorf("progress lacks %q:\n%s", line, stderr)
		}
	}

	parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	last, err := readLastChecks(repo, "perf")
	if err != nil || last == nil {
		t.Fatalf("last check run = %+v, %v", last, err)
	}
	if last.Kind != "review" || last.State != "failed" || last.Commit != forkspace.GitOut(ws, "rev-parse", "HEAD") || last.Base != parentHead ||
		last.At.IsZero() || len(last.List) != 3 || last.List[1].Name != "test" || last.List[1].State != "failed" || last.List[1].Output != "" {
		t.Errorf("last check run = %+v", last)
	}
	statuses, err := c.ForkStatuses(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(statuses)
	var doc struct {
		Workspaces []struct {
			Name   string
			Status *struct {
				LastChecks *lastChecks `json:"last_checks"`
			}
		}
	}
	if err := json.Unmarshal(listed, &doc); err != nil || len(doc.Workspaces) != 2 || doc.Workspaces[1].Status.LastChecks == nil ||
		!reflect.DeepEqual(*doc.Workspaces[1].Status.LastChecks, *last) {
		t.Errorf("coop fork ls --json does not show the last check run:\n%s", listed)
	}

	// The text review lists each named check under its verdict.
	boxes.ran = nil
	out = captureStdout(t, func() {
		captureStderr(t, func() { code, err = c.ForkReview([]string{"perf", "--gate", "--stat"}) })
	})
	if code != 1 || err != nil || !strings.Contains(out, "✗ Project checks failed for fork perf") ||
		!strings.Contains(out, "      ✓ lint passed in 0s\n      ✗ test failed in 0s, exit code 2\n      ✓ docs passed in 0s\n") {
		t.Errorf("text review = (%d, %v):\n%s", code, err, out)
	}
}

// A merge runs the parent's named checks on the rebased fork, refuses when one fails and names it,
// and keeps the run as the fork's last check run, on the rebased commit it would have merged.
// --force accepts the fork's edit to project.yaml as a file to merge, never as the checks to run.
// A fork starts its dev server from its own project file, so the list says for each workspace
// whether that file sets serve.command.
func TestForkStatusesSayWhetherEachWorkspaceHasADevServer(t *testing.T) {
	repo, ws := setupNamedChecksFork(t)
	c := namedChecksControl(repo, &checkBoxes{})
	serves := func() map[string]bool {
		t.Helper()
		statuses, err := c.ForkStatuses(repo, false)
		if err != nil {
			t.Fatal(err)
		}
		listed, _ := json.Marshal(statuses)
		var doc struct {
			Workspaces []struct {
				Name      string
				DevServer bool `json:"dev_server"`
			}
		}
		if err := json.Unmarshal(listed, &doc); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, w := range doc.Workspaces {
			got[w.Name] = w.DevServer
		}
		return got
	}
	add := func(dir string) {
		t.Helper()
		file := filepath.Join(dir, ".agent", "project.yaml")
		old, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, append(old, []byte("\nserve:\n  command: /bin/true\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := serves(); got["root"] || got["perf"] {
		t.Fatalf("no workspace sets serve.command, got %v", got)
	}
	add(repo) // the project gets a dev server after the fork was made
	if got := serves(); !got["root"] || got["perf"] {
		t.Fatalf("only the project sets serve.command, got %v", got)
	}
	add(ws)
	if got := serves(); !got["root"] || !got["perf"] {
		t.Fatalf("both set serve.command, got %v", got)
	}
}

func TestNamedChecksMergeNamesTheFailedChecks(t *testing.T) {
	repo, ws := setupNamedChecksFork(t)
	parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	boxes := &checkBoxes{code: map[string]int{"test": 1, "docs": 1}}
	c := namedChecksControl(repo, boxes)
	var landed bool
	var err error
	captureStderr(t, func() { landed, err = mergeOneForTest(t, c, repo, "gate-image", "perf", true) })
	if landed || err == nil || !strings.Contains(err.Error(), "perf: gate failed on the rebased fork (test and docs) — parent untouched") {
		t.Fatalf("merge with failing checks = (%v, %v)", landed, err)
	}
	if want := []string{"make lint", "go test ./...", "make docs"}; !reflect.DeepEqual(boxes.ran, want) {
		t.Errorf("checks ran %q, want the parent's %q", boxes.ran, want)
	}
	if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != parentHead {
		t.Fatalf("the parent moved on failing checks: %s -> %s", parentHead, got)
	}
	last, err := readLastChecks(repo, "perf")
	if err != nil || last == nil || last.Kind != "merge" || last.State != "failed" || last.Commit != forkspace.GitOut(ws, "rev-parse", "HEAD") ||
		last.Base != parentHead || len(last.List) != 3 || last.List[2].State != "failed" {
		t.Errorf("last check run = %+v, %v", last, err)
	}

	// Once they pass, the merge lands, and the record says so.
	boxes.code, boxes.ran = nil, nil
	captureStderr(t, func() { landed, err = mergeOneForTest(t, c, repo, "gate-image", "perf", true) })
	if !landed || err != nil {
		t.Fatalf("merge with passing checks = (%v, %v)", landed, err)
	}
	if last, err := readLastChecks(repo, "perf"); err != nil || last == nil || last.State != "passed" || len(last.List) != 3 {
		t.Errorf("last check run after the merge = %+v, %v", last, err)
	}
}

// A check that SIGHUP, Ctrl-C or SIGTERM ended stops the run, so the checks after it do not start
// and read as not run. Any other failure lets the run go on.
func TestACheckStoppedBySignalEndsTheRun(t *testing.T) {
	for _, exit := range []int{129, 130, 143, 1} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			repo, _ := setupNamedChecksFork(t)
			t.Setenv("TMPDIR", t.TempDir())
			boxes := &checkBoxes{code: map[string]int{"lint": exit}}
			c := namedChecksControl(repo, boxes)
			var code int
			var err error
			var out string
			captureStderr(t, func() {
				out = captureStdout(t, func() { code, err = c.ForkReview([]string{"perf", "--json", "--gate", "--stat"}) })
			})
			want, wantStates := []string{"make lint"}, []string{"failed", "not_run", "not_run"}
			if exit == 1 {
				want, wantStates = []string{"make lint", "go test ./...", "make docs"}, []string{"failed", "passed", "passed"}
			}
			if code != 1 || err != nil || !reflect.DeepEqual(boxes.ran, want) {
				t.Fatalf("review = (%d, %v), checks ran %q, want %q", code, err, boxes.ran, want)
			}
			var got reviewJSONForTest
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			var states []string
			for _, check := range got.Checks.List {
				states = append(states, check.State)
			}
			if !reflect.DeepEqual(states, wantStates) || exit != 1 && got.Checks.List[1].ExitCode != nil {
				t.Errorf("check states = %q (%+v), want %q", states, got.Checks.List, wantStates)
			}
		})
	}
}

// A merge of a fork's ready tasks names the checks that failed too, and the record keeps the commit
// the checks ran on. A new commit made during the gate stays in the fork for recovery.
func TestNamedChecksTaskMergeNamesTheFailedChecks(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	repo, ws, _, identity, c := prepareForkTaskCandidate(t, "task-named-red")
	original := forkspace.GitOut(ws, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, project.File), namedChecksGate)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "name the checks")
	parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	var checked, later, kept string
	boxes := &checkBoxes{code: map[string]int{"test": 1}}
	c.checkExit = func(treeDir string, check gateCheck, output io.Writer) (int, error) {
		if check.name == "lint" {
			checked = forkspace.GitOut(treeDir, "rev-parse", "HEAD")
			if treeDir == ws {
				t.Fatal("merge checks reached the fork")
			}
			git(t, treeDir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-q", "--allow-empty", "-m", "a check commits")
			kept = treeDir
			later = forkspace.GitOut(treeDir, "rev-parse", "HEAD")
		}
		return boxes.exit(treeDir, check, output)
	}
	var landed bool
	var err error
	captureStderr(t, func() { landed, err = mergeOneForTest(t, c, repo, "gate-image", identity.Name, false) })
	if landed || err == nil || !strings.Contains(err.Error(), "private checkout (test)") || !strings.Contains(err.Error(), kept) {
		t.Fatalf("task merge with a failing check = (%v, %v)", landed, err)
	}
	last, err := readLastChecks(repo, identity.Name)
	if err != nil || last == nil || last.Kind != "merge" || last.State != "failed" || last.Commit != checked || last.Base != parentHead {
		t.Fatalf("last check run = %+v, %v; want the commit %s the checks ran on", last, err, checked)
	}
	if forkspace.GitRun(ws, "merge-base", "--is-ancestor", parentHead, checked) != nil {
		t.Error("the recorded commit is not the fork rebased onto the parent")
	}
	if later == checked || forkspace.GitOut(kept, "rev-parse", "HEAD") != later || forkspace.GitOut(ws, "rev-parse", "HEAD") != original || forkspace.GitOut(repo, "rev-parse", "HEAD") != parentHead {
		t.Error("the failed gate moved the parent or lost the new commit")
	}
	if _, pending, err := readLandIntent(repo, identity); err != nil || pending {
		t.Fatalf("private edit left landing pending: %v", err)
	}
}

// An isolated fork's merge names the checks that failed, and the record keeps its saved commit.
func TestNamedChecksIsolatedMergeNamesTheFailedChecks(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, project.File), namedChecksGate)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "name the checks")
	repo, ws, _, c := isolatedTestForkFromRepo(t, repo)
	source := isolatedTestCommit(t, ws, "new.txt", "candidate\n")
	boxes := &checkBoxes{code: map[string]int{"lint": 1, "docs": 1}}
	c.checkExit = boxes.exit
	var err error
	captureStderr(t, func() { _, err = c.mergeOne(repo, fixtureGate(t, c, repo, "gate-image"), "isolated", false) })
	if !errors.Is(err, errIsolatedGateRed) || !strings.Contains(err.Error(), "isolated candidate gate failed (lint and docs); parent and model source unchanged") {
		t.Fatalf("isolated merge with failing checks = %v", err)
	}
	if last, err := readLastChecks(repo, "isolated"); err != nil || last == nil || last.Kind != "merge" || last.State != "failed" || last.Commit != source {
		t.Errorf("last check run = %+v, %v; want the saved commit %s", last, err, source)
	}
}

// The one-command form prints what it always has: one Running line, and only the verdict after it.
func TestOneCommandGateKeepsItsOutput(t *testing.T) {
	repo, _ := setupReviewGateFork(t, false)
	t.Setenv("TMPDIR", t.TempDir())
	boxes := &checkBoxes{}
	c := namedChecksControl(repo, boxes)
	c.cfg.Gate = []string{"make", "check"}
	var code int
	var err error
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { code, err = c.ForkReview([]string{"perf", "--gate", "--stat"}) })
	})
	if code != 0 || err != nil || !reflect.DeepEqual(boxes.ran, []string{"make check"}) {
		t.Fatalf("review = (%d, %v), checks ran %q", code, err, boxes.ran)
	}
	if !strings.Contains(stderr, "Checking the changes after rebasing onto main\n  Running: make check\n") || strings.Contains(stderr, "passed in") {
		t.Errorf("progress:\n%s", stderr)
	}
	if !strings.Contains(out, "  ✓ Project checks passed\n") || strings.Contains(out, "passed in") {
		t.Errorf("dossier:\n%s", out)
	}
	if last, err := readLastChecks(repo, "perf"); err != nil || last == nil || last.State != "passed" ||
		len(last.List) != 1 || last.List[0].Name != "" || last.List[0].Command != "make check" {
		t.Errorf("last check run = %+v, %v", last, err)
	}
}

// A record Coop cannot read is a problem of that fork in coop fork ls --json, and the listing goes on.
func TestUnreadableLastCheckRunIsAForkProblem(t *testing.T) {
	repo, _ := setupNamedChecksFork(t)
	if err := forkspace.WriteCheckRun(repo, "perf", []byte(`{"version": 9}`+"\n")); err != nil {
		t.Fatal(err)
	}
	c := namedChecksControl(repo, &checkBoxes{})
	statuses, err := c.ForkStatuses(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	problems, _ := statuses["problems"].([]string)
	if len(problems) != 1 || !strings.Contains(problems[0], "fork perf: read its last check run: record version 9 is not 1") {
		t.Errorf("problems = %q", problems)
	}
	if err := forkspace.RemoveCheckRun(repo, "perf"); err != nil {
		t.Fatal(err)
	}
	if _, err := forkspace.ReadCheckRun(repo, "perf"); !os.IsNotExist(err) {
		t.Errorf("record after RemoveCheckRun: %v", err)
	}
	if err := forkspace.RemoveCheckRun(repo, "perf"); err != nil {
		t.Errorf("removing a record that is not there = %v", err)
	}
}

// Image preparation may take minutes. A concurrent edit to the parent
// belongs to the next review, including when it removes the gate entirely.
func TestForkReviewKeepsTheChecksSelectedBeforeImagePreparation(t *testing.T) {
	repo, _ := setupNamedChecksFork(t)
	boxes := &checkBoxes{code: map[string]int{"test": 2}}
	c := namedChecksControl(repo, boxes)
	c.cfg = openConfig(c.cfg) // prepare the ordinary image even on a filtered host
	prepared := 0
	c.host.EnsureBaseImage = func(io.Writer) error {
		prepared++
		writeTaskFile(t, filepath.Join(repo, project.File), "serve: {}\n")
		return nil
	}
	review := func(wantCode int) reviewJSONForTest {
		t.Helper()
		var out string
		var code int
		var err error
		captureStderr(t, func() {
			out = captureStdout(t, func() { code, err = c.ForkReview([]string{"perf", "--json", "--stat", "--gate"}) })
		})
		if err != nil || code != wantCode {
			t.Fatalf("review = %d, %v, want %d", code, err, wantCode)
		}
		var got reviewJSONForTest
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := review(1)
	want := []string{"make lint", "go test ./...", "make docs"}
	if prepared != 1 || !reflect.DeepEqual(boxes.ran, want) || len(first.Checks.List) != len(want) || first.Checks.State != "failed" {
		t.Fatalf("prepared %d, ran %q, reported %+v", prepared, boxes.ran, first.Checks)
	}
	for i, cmd := range want {
		if got := first.Checks.List[i].Command; got != cmd {
			t.Errorf("reported %q, ran %q", got, cmd)
		}
	}
	boxes.ran = nil
	second := review(0)
	if second.Checks.Configured || len(boxes.ran) > 0 || prepared != 1 {
		t.Errorf("next review: prepared %d, ran %q, reported %+v", prepared, boxes.ran, second.Checks)
	}
}

func TestMergeKeepsTheSelectedChecksAndTheirOrder(t *testing.T) {
	repo, ws := setupNamedChecksFork(t)
	boxes := &checkBoxes{code: map[string]int{"test": 2}}
	c := namedChecksControl(repo, boxes)
	plan, err := c.mergeGate(repo)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, project.File), "gate: make small\n")
	run, err := c.mergeChecks(repo, "perf", ws, forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD"), plan)
	if err != nil || run.green || !reflect.DeepEqual(boxes.ran, []string{"make lint", "go test ./...", "make docs"}) {
		t.Fatalf("merge checks = %q, green %v, %v", boxes.ran, run.green, err)
	}
	next, err := c.mergeGate(repo)
	if err != nil || checksLine(next.checks) != "make small" {
		t.Fatalf("next merge checks = %q, %v", checksLine(next.checks), err)
	}
}

// One confirmation covers the entire batch. The checks selected for the
// first fork stay in effect when the next one uses a different kind of clone.
func TestForkMergeAllKeepsTheSameChecksAcrossKindsOfFork(t *testing.T) {
	repo, ws, _, _ := isolatedTestFork(t)
	isolatedTestCommit(t, ws, "isolated.txt", "isolated work\n")
	for _, name := range []string{"a-first", "z-last"} {
		ordinary, err := forkspace.Setup(repo, name)
		if err != nil {
			t.Fatal(err)
		}
		isolatedTestCommit(t, ordinary, name+".txt", name+"\n")
	}
	boxes := &checkBoxes{}
	c := namedChecksControl(repo, boxes)
	c.cfg.Gate = []string{"make", "check"}
	c.checkExit = func(tree string, check gateCheck, out io.Writer) (int, error) {
		code, err := boxes.exit(tree, check, out)
		c.cfg.Gate[1] = "later"
		return code, err
	}
	code, err := c.ForkMerge([]string{"--all", "--yes"})
	if err != nil || code != 0 || !reflect.DeepEqual(boxes.ran, []string{"make check", "make check", "make check"}) {
		t.Fatalf("merge --all = %d, %v, ran %q", code, err, boxes.ran)
	}
}

func TestMergeChecksKeepTheRebasedTree(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, change := range []string{"staged", "hidden", "branch", "output"} {
		t.Run(change, func(t *testing.T) {
			repo, ws := setupNamedChecksFork(t)
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git(t, ws, "update-ref", "refs/coop/session-parent", "HEAD")
			boxes := &checkBoxes{}
			c := namedChecksControl(repo, boxes)
			var checked, private string
			c.checkExit = func(dir string, check gateCheck, output io.Writer) (int, error) {
				if dir == ws || dir == repo {
					t.Fatal("merged in a live folder")
				}
				if check.name != "lint" && (dir != private || change == "output" && !pathExists(filepath.Join(dir, "from-check"))) {
					t.Fatal("lost the prior check output")
				}
				if check.name == "lint" {
					private = dir
					checked = forkspace.GitOut(dir, "rev-parse", "HEAD")
					switch change {
					case "staged":
						writeTaskFile(t, filepath.Join(dir, "fork.txt"), "staged\n")
						git(t, dir, "add", "fork.txt")
					case "hidden":
						git(t, dir, "update-index", "--assume-unchanged", "fork.txt")
						writeTaskFile(t, filepath.Join(dir, "fork.txt"), "hidden\n")
					case "branch":
						git(t, dir, "switch", "-qc", "other")
					case "output":
						writeTaskFile(t, filepath.Join(dir, "from-check"), "cached\n")
					}
				}
				return boxes.exit(dir, check, output)
			}
			landed, err := mergeOneForTest(t, c, repo, "gate-image", "perf", true)
			want := "failed"
			if change == "output" {
				want = "passed"
				if err != nil || !landed || forkspace.GitOut(repo, "rev-parse", "HEAD") != checked {
					t.Fatalf("untracked output prevented merge: %v %v", landed, err)
				}
			} else if err == nil || landed || forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
				t.Fatalf("accepted a different tree: %v %v", landed, err)
			}
			last, readErr := readLastChecks(repo, "perf")
			if readErr != nil || last == nil || last.State != want || last.Commit != checked || last.Base != base || len(last.List) != 3 || last.List[0].State != "passed" {
				t.Fatalf("check record = %+v, %v, want %s at %s on %s", last, readErr, want, checked, base)
			}
			if change == "hidden" || change == "staged" {
				if err == nil || !strings.Contains(err.Error(), private) {
					t.Fatalf("missing recovery location %v", err)
				}
				if got, err := os.ReadFile(filepath.Join(ws, "fork.txt")); err != nil || string(got) == change+"\n" {
					t.Fatal("check edited the fork")
				}
				if got, err := os.ReadFile(filepath.Join(private, "fork.txt")); err != nil || string(got) != change+"\n" {
					t.Fatalf("lost edits: %q %v", got, err)
				}
			}
		})
	}
}

func TestTaskMergeChecksKeepUncommittedEditsForRetry(t *testing.T) {
	repo, ws, _, identity, c := prepareForkTaskCandidate(t, "task-gate-edit")
	path := filepath.Join(ws, "pending.txt")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	c.gateOK = func(_, dir, _ string) bool {
		writeTaskFile(t, path, "pending\n")
		// An outside editor stages into the real fork while the gate runs.
		if dir == ws {
			t.Fatal("gate still shares the real fork")
		}
		git(t, ws, "add", "pending.txt")
		return true
	}
	landed, err := mergeOneForTest(t, c, repo, "gate-image", identity.Name, false)
	if landed || err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != base || forkspace.GitOut(ws, "show", ":pending.txt") != "pending" {
		t.Fatalf("lost staged work: %v %v", landed, err)
	}
	if intent, pending, err := readLandIntent(repo, identity); err != nil || !pending || intent.Phase != landRebased {
		t.Fatalf("expected retryable intent: %v %s %v", pending, intent.Phase, err)
	}
	if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); landed || err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
		t.Fatalf("retry without checks accepted a different tree: %v %v", landed, err)
	}
	git(t, ws, "restore", "--staged", "pending.txt")
	c.gateOK = func(_, _, _ string) bool { return true }
	if landed, err := mergeOneForTest(t, c, repo, "gate-image", identity.Name, true); !landed || err != nil {
		t.Fatalf("retry: %v %v", landed, err)
	}
}

func TestMergeChecksKeepPartialResults(t *testing.T) {
	repo, ws := setupNamedChecksFork(t)
	c := namedChecksControl(repo, &checkBoxes{})
	plan, err := c.mergeGate(repo)
	if err != nil {
		t.Fatal(err)
	}
	base, head := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	if run, err := c.mergeChecks(repo, "perf", ws, base, head, plan); err != nil || !run.green {
		t.Fatalf("initial checks: %v %v", run.green, err)
	}
	stopped := errors.New("could not start second box")
	c.checkExit = func(_ string, check gateCheck, _ io.Writer) (int, error) {
		if check.name == "test" {
			return -1, stopped
		}
		return 0, nil
	}
	if run, err := c.mergeChecks(repo, "perf", ws, base, head, plan); !errors.Is(err, stopped) || run.green {
		t.Fatalf("partial checks: %v %v", run.green, err)
	}
	last, err := readLastChecks(repo, "perf")
	if err != nil || last == nil || last.State != "failed" || len(last.List) != 3 || last.List[0].State != "passed" || last.List[1].State != "not_run" || last.List[2].State != "not_run" {
		t.Fatalf("partial run = %+v, %v", last, err)
	}
}
