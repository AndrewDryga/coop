package tasks

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestNoChangeCompletionDoesNotRefreshIndex(t *testing.T) {
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	repo := initRepo(t)
	file := filepath.Join(repo, "stale.txt")
	writeTaskFile(t, file, "unchanged bytes\n")
	git(t, repo, "add", "stale.txt")
	git(t, repo, "commit", "-q", "-m", "fixture")
	readIndex := func() []byte {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	stale := func(seconds int64) {
		t.Helper()
		old := time.Unix(seconds, 0)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Prove this fixture actually exposes status's optional stat-cache write, with plain git: Coop's
	// own status reads run with optional locks off.
	stale(1)
	before := readIndex()
	git(t, repo, "status", "--porcelain")
	if bytes.Equal(before, readIndex()) {
		t.Fatal("ordinary status did not refresh the stale fixture index")
	}
	stale(2)
	before = readIndex()
	baseline, err := CaptureCheckoutSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readIndex()) {
		t.Fatal("snapshot capture refreshed the Git index")
	}
	if err := NoChangeCompletionAllowed(repo, baseline.head, baseline.head, "waiting", baseline, NoChangeCompletionAuthority{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readIndex()) {
		t.Fatal("no-change proof refreshed the Git index")
	}
}

func TestNoChangeCompletionAfterAcceptedDependency(t *testing.T) {
	tests := []struct {
		name    string
		allowed bool
	}{
		{"host accepted dependency", true},
		{"box receipt alone", false},
		{"no receipt", false},
		{"loop accepted box work", true},
		{"inherited unrelated staged dirt", true},
		{"inherited unrelated unstaged dirt", true},
		{"inherited unrelated untracked dirt", true},
		{"inherited dependency dirt consumed", true},
		{"residual edit on consumed dependency path", false},
		{"fresh staged changes", false},
		{"fresh unstaged changes", false},
		{"fresh untracked changes", false},
		{"new file with extra write permissions", false},
		{"hidden assume-unchanged content", false},
		{"hidden skip-worktree content", false},
		{"new assume-unchanged flag", false},
		{"new skip-worktree flag", false},
		{"ordinary non-executable permission change", false},
		{"special setuid change", false},
		{"special setgid change", false},
		{"special sticky change", false},
		{"cleared inherited assume-unchanged flag", false},
		{"cleared inherited skip-worktree flag", false},
		{"staged rollback after dependency", false},
		{"staged deletion plus untracked path", false},
		{"malformed intervening binding", false},
		{"multiple intervening bindings", false},
		{"extra unbound commit", false},
		{"waiting task own bound commit", false},
		{"extra dependency binding", false},
		{"rewritten accepted commit", false},
		{"duplicate task ids across roots", false},
		{"accepted deletion of tracked ignored file with leftover bytes", false},
		{"introduced gitignore", false},
		{"introduced uppercase gitignore", false},
		{"introduced mixed-case gitignore", false},
		{"changed gitignore", false},
		{"clean committed regular-file edit", true},
		{"clean committed add", true},
		{"clean committed deletion", true},
		{"clean committed rename", true},
		{"clean committed symlink", true},
		{"clean committed executable-bit change", true},
		{"physical deletion", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
			repo := initRepo(t)
			root := filepath.Join(repo, TasksRoot)
			ignoreTaskFolders(t, repo)
			dependency := taskWithCompletedChecklist(t, root, StateInProgress, "dependency")
			waiting := taskWithCompletedChecklist(t, root, StateInProgress, "waiting")
			roots := []string{root}
			if tc.name == "duplicate task ids across roots" {
				otherRoot := t.TempDir()
				taskWithCompletedChecklist(t, otherRoot, StateInProgress, dependency.ID)
				roots = append(roots, otherRoot)
			}
			assertDependencyTasksIgnored(t, repo, dependency, waiting)

			writeDependencyFixture(t, repo, tc.name)
			git(t, repo, "add", "source.go", "remove.go", "rename.go", "exec.sh")
			if tc.name == "changed gitignore" || (tc.name == "accepted deletion of tracked ignored file with leftover bytes" || tc.name == "physical deletion") {
				git(t, repo, "add", ".gitignore")
			}
			if tc.name == "accepted deletion of tracked ignored file with leftover bytes" || tc.name == "physical deletion" {
				git(t, repo, "add", "-f", "cached-output.dat")
			}
			git(t, repo, "commit", "-q", "-m", "fixture baseline")
			prepareInheritedDependencyDirt(t, repo, tc.name)
			baseline, err := CaptureCheckoutSnapshot(repo)
			if err != nil {
				t.Fatalf("capture first-attempt checkout: %v", err)
			}
			baselineCopy := cloneDependencySnapshot(baseline)

			makeDependencyCommit(t, repo, tc.name, dependency.ID)
			authority := NoChangeCompletionAuthority{QueueRoots: roots, LoopCommits: map[string]string{}}
			dependencyHead := dependencyCommitHead(t, repo)
			switch tc.name {
			case "box receipt alone", "loop accepted box work":
				if _, err := CompleteBoxTask(repo, root, dependency, ClaimActor{}); err != nil {
					t.Fatalf("complete dependency through box task tool: %v", err)
				}
				receipt, ok := taskCompletionReceipt(root, mustCurrentTaskValue(t, root, dependency.ID))
				if !ok || receipt.HostCommit != "" {
					t.Fatalf("box dependency receipt = %+v, ok %v; want a receipt without host proof", receipt, ok)
				}
				if tc.name == "loop accepted box work" {
					if err := authority.RecordLoopCommit(repo, dependencyHead, dependency.ID); err != nil {
						t.Fatalf("record independently accepted loop commit: %v", err)
					}
				}
			case "no receipt":
				if err := MoveTaskDir(root, dependency, StateDone); err != nil {
					t.Fatalf("move dependency without a receipt: %v", err)
				}
				done := mustCurrentTaskValue(t, root, dependency.ID)
				if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: done}); err != nil {
					t.Fatalf("finalize dependency without a receipt: %v", err)
				}
				if HasCompletionReceipt(root, mustCurrentTaskValue(t, root, dependency.ID)) {
					t.Fatal("manual dependency completion unexpectedly has a receipt")
				}
			default:
				if err := CompleteTrustedTask(repo, root, dependency); err != nil {
					t.Fatalf("complete host dependency: %v", err)
				}
			}

			finishDependencyScenario(t, repo, tc.name, waiting.ID, dependency.ID)
			head := dependencyCommitHead(t, repo)
			for attempt := 1; attempt <= 2; attempt++ {
				assertNoChangeDependencyCall(t, repo, baseline, baselineCopy, func() error {
					return NoChangeCompletionAllowed(repo, baseline.head, head, "waiting", baseline, authority)
				}, tc.allowed, attempt, "NoChangeCompletionAllowed")
				assertRetryDependencyCall(t, repo, baseline, baselineCopy, func() bool {
					return UncommittedCompletionCanRetry(repo, baseline.head, head, "waiting", baseline, authority)
				}, tc.allowed, attempt)
			}
		})
	}
}

func ignoreTaskFolders(t *testing.T, repo string) {
	t.Helper()
	path := filepath.Join(repo, ".git", "info", "exclude")
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, []byte("\n/.agent/tasks/\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertDependencyTasksIgnored(t *testing.T, repo string, items ...Item) {
	t.Helper()
	for _, item := range items {
		rel, err := filepath.Rel(repo, filepath.Join(item.Dir, "task.md"))
		if err != nil {
			t.Fatal(err)
		}
		git(t, repo, "check-ignore", "-q", filepath.ToSlash(rel))
	}
}

func writeDependencyFixture(t *testing.T, repo, scenario string) {
	t.Helper()
	for name, body := range map[string]string{
		"source.go": "package sample\n\nconst value = \"base\"\n",
		"remove.go": "package sample\n\nconst removed = true\n",
		"rename.go": "package sample\n\nconst renamed = true\n",
		"exec.sh":   "#!/bin/sh\necho base\n",
	} {
		writeTaskFile(t, filepath.Join(repo, name), body)
		// The box may run with umask 077; test actual mode changes, not its creation mask.
		if err := os.Chmod(filepath.Join(repo, name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	switch scenario {
	case "changed gitignore":
		writeTaskFile(t, filepath.Join(repo, ".gitignore"), "*.old\n")
	case "accepted deletion of tracked ignored file with leftover bytes", "physical deletion":
		writeTaskFile(t, filepath.Join(repo, ".gitignore"), "cached-output.dat\n")
		writeTaskFile(t, filepath.Join(repo, "cached-output.dat"), "tracked but ignored\n")
	}
}

func prepareInheritedDependencyDirt(t *testing.T, repo, scenario string) {
	t.Helper()
	switch scenario {
	case "staged rollback after dependency":
		writeTaskFile(t, filepath.Join(repo, "source.go"), "inherited staged bytes\n")
		git(t, repo, "add", "source.go")
	case "staged deletion plus untracked path":
		writeTaskFile(t, filepath.Join(repo, "inherited.txt"), "inherited untracked bytes\n")
	case "cleared inherited assume-unchanged flag":
		git(t, repo, "update-index", "--assume-unchanged", "source.go")
	case "cleared inherited skip-worktree flag":
		git(t, repo, "update-index", "--skip-worktree", "source.go")
	case "inherited unrelated staged dirt":
		writeTaskFile(t, filepath.Join(repo, "README.md"), "inherited staged README\n")
		git(t, repo, "add", "README.md")
	case "inherited unrelated unstaged dirt":
		writeTaskFile(t, filepath.Join(repo, "README.md"), "inherited unstaged README\n")
	case "inherited unrelated untracked dirt":
		writeTaskFile(t, filepath.Join(repo, "inherited.txt"), "inherited untracked file\n")
	case "inherited dependency dirt consumed", "residual edit on consumed dependency path":
		writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"inherited\"\n")
	}
}

func makeDependencyCommit(t *testing.T, repo, scenario, dependencyID string) {
	t.Helper()
	if scenario == "cleared inherited assume-unchanged flag" {
		git(t, repo, "update-index", "--no-assume-unchanged", "source.go")
	}
	if scenario == "cleared inherited skip-worktree flag" {
		git(t, repo, "update-index", "--no-skip-worktree", "source.go")
	}
	paths := []string{}
	changeSource := func() {
		writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"dependency\"\n")
		paths = append(paths, "source.go")
	}
	switch scenario {
	case "inherited dependency dirt consumed", "residual edit on consumed dependency path":
		paths = append(paths, "source.go")
	case "accepted deletion of tracked ignored file with leftover bytes":
		changeSource()
		git(t, repo, "rm", "--cached", "cached-output.dat")
		paths = append(paths, "cached-output.dat")
	case "introduced gitignore", "introduced uppercase gitignore", "introduced mixed-case gitignore":
		changeSource()
		name := map[string]string{"introduced gitignore": ".gitignore", "introduced uppercase gitignore": ".GITIGNORE", "introduced mixed-case gitignore": ".GitIgnore"}[scenario]
		writeTaskFile(t, filepath.Join(repo, name), "ignored.tmp\n")
		paths = append(paths, name)
	case "changed gitignore":
		changeSource()
		writeTaskFile(t, filepath.Join(repo, ".gitignore"), "*.new\n")
		paths = append(paths, ".gitignore")
	case "clean committed add", "new file with extra write permissions":
		changeSource()
		writeTaskFile(t, filepath.Join(repo, "new.go"), "package sample\n\nconst added = true\n")
		if err := os.Chmod(filepath.Join(repo, "new.go"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "new.go")
	case "physical deletion":
		changeSource()
		git(t, repo, "rm", "cached-output.dat")
		paths = append(paths, "cached-output.dat")
	case "staged deletion plus untracked path":
		paths = append(paths, "inherited.txt")
	case "clean committed deletion":
		git(t, repo, "rm", "remove.go")
		paths = append(paths, "remove.go")
	case "clean committed rename":
		git(t, repo, "mv", "rename.go", "moved.go")
		paths = append(paths, "rename.go", "moved.go")
	case "clean committed symlink":
		changeSource()
		if err := os.Symlink("source.go", filepath.Join(repo, "source-link")); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "source-link")
	case "clean committed executable-bit change":
		if err := os.Chmod(filepath.Join(repo, "exec.sh"), 0o755); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "exec.sh")
	case "ordinary non-executable permission change":
		changeSource()
		if err := os.Chmod(filepath.Join(repo, "source.go"), 0o600); err != nil {
			t.Fatal(err)
		}
	default:
		changeSource()
	}

	for _, path := range paths {
		if path == "remove.go" || path == "cached-output.dat" || path == "rename.go" || path == "moved.go" {
			continue
		}
		git(t, repo, "add", path)
	}
	args := []string{"commit", "-q"}
	if scenario == "inherited unrelated staged dirt" {
		args = append(args, "--only")
	}
	args = append(args, "-m", "Dependency work\n\nCoop-Task: "+dependencyID)
	if scenario == "inherited unrelated staged dirt" {
		args = append(args, "--")
		args = append(args, paths...)
	}
	git(t, repo, args...)
	switch scenario {
	case "ordinary non-executable permission change":
		assertDependencyFixtureMode(t, repo, "source.go", 0o600, "100644")
	case "clean committed executable-bit change":
		assertDependencyFixtureMode(t, repo, "exec.sh", 0o755, "100755")
	}
}

func assertDependencyFixtureMode(t *testing.T, repo, path string, worktreeMode os.FileMode, treeMode string) {
	t.Helper()
	info, err := os.Stat(filepath.Join(repo, path))
	if err != nil || info.Mode().Perm() != worktreeMode {
		t.Fatalf("fixture worktree mode for %s = %v, %v; want %#o", path, info, err, worktreeMode)
	}
	entry, err := forkspace.GitOutput(repo, "ls-tree", "HEAD", "--", path)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(entry)
	if len(fields) != 4 || fields[0] != treeMode {
		t.Fatalf("fixture tree mode for %s = %q; want %s", path, entry, treeMode)
	}
}

func finishDependencyScenario(t *testing.T, repo, scenario, waitingID, dependencyID string) {
	t.Helper()
	switch scenario {
	case "new file with extra write permissions":
		if err := os.Chmod(filepath.Join(repo, "new.go"), 0o666); err != nil {
			t.Fatal(err)
		}
	case "special setuid change", "special setgid change", "special sticky change":
		bit := map[string]os.FileMode{"special setuid change": os.ModeSetuid, "special setgid change": os.ModeSetgid, "special sticky change": os.ModeSticky}[scenario]
		if err := os.Chmod(filepath.Join(repo, "source.go"), 0o644|bit); err != nil {
			t.Fatal(err)
		}
	case "staged rollback after dependency":
		writeTaskFile(t, filepath.Join(repo, "source.go"), "inherited staged bytes\n")
		git(t, repo, "add", "source.go")
	case "staged deletion plus untracked path":
		git(t, repo, "rm", "--cached", "inherited.txt")
	case "malformed intervening binding":
		git(t, repo, "commit", "--allow-empty", "-m", "Malformed work\n\nCoop-Task: invalid extra")
	case "multiple intervening bindings":
		git(t, repo, "commit", "--allow-empty", "-m", "Ambiguous work\n\nCoop-Task: other\nCoop-Task: another")
	case "residual edit on consumed dependency path":
		writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"residual\"\n")
	case "fresh staged changes":
		writeTaskFile(t, filepath.Join(repo, "fresh.go"), "package sample\n\nconst fresh = true\n")
		git(t, repo, "add", "fresh.go")
	case "fresh unstaged changes":
		writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"fresh unstaged\"\n")
	case "fresh untracked changes":
		writeTaskFile(t, filepath.Join(repo, "fresh.go"), "package sample\n\nconst fresh = true\n")
	case "hidden assume-unchanged content", "new assume-unchanged flag":
		git(t, repo, "update-index", "--assume-unchanged", "source.go")
		if scenario == "hidden assume-unchanged content" {
			writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"hidden assume\"\n")
		}
	case "hidden skip-worktree content", "new skip-worktree flag":
		git(t, repo, "update-index", "--skip-worktree", "source.go")
		if scenario == "hidden skip-worktree content" {
			writeTaskFile(t, filepath.Join(repo, "source.go"), "package sample\n\nconst value = \"hidden skip\"\n")
		}
	case "extra unbound commit":
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Unbound follow-up")
	case "waiting task own bound commit":
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Waiting follow-up\n\nCoop-Task: "+waitingID)
	case "extra dependency binding":
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Extra dependency binding\n\nCoop-Task: "+dependencyID)
	case "rewritten accepted commit":
		git(t, repo, "commit", "-q", "--amend", "-m", "Rewritten dependency\n\nCoop-Task: "+dependencyID)
	}
}

func dependencyCommitHead(t *testing.T, repo string) string {
	t.Helper()
	head, err := forkspace.GitOutput(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(head)
}

func cloneDependencySnapshot(snapshot *CheckoutSnapshot) *CheckoutSnapshot {
	clone := *snapshot
	clone.paths = make(map[string]checkoutSnapshotPath, len(snapshot.paths))
	for name, path := range snapshot.paths {
		clone.paths[name] = path
	}
	clone.tree = make(map[string]checkoutTreeEntry, len(snapshot.tree))
	for name, entry := range snapshot.tree {
		clone.tree[name] = entry
	}
	return &clone
}

func assertNoChangeDependencyCall(t *testing.T, repo string, baseline, baselineCopy *CheckoutSnapshot, call func() error, allowed bool, attempt int, name string) {
	t.Helper()
	before := dependencyReadOnlyState(t, repo)
	err := call()
	if (err == nil) != allowed {
		t.Fatalf("attempt %d %s error = %v, allowed %v", attempt, name, err, allowed)
	}
	assertDependencyReadOnlyState(t, repo, before)
	if !reflect.DeepEqual(baseline, baselineCopy) {
		t.Fatalf("attempt %d %s changed the first-attempt baseline", attempt, name)
	}
}

func assertRetryDependencyCall(t *testing.T, repo string, baseline, baselineCopy *CheckoutSnapshot, call func() bool, allowed bool, attempt int) {
	t.Helper()
	before := dependencyReadOnlyState(t, repo)
	got := call()
	if got != allowed {
		t.Fatalf("attempt %d UncommittedCompletionCanRetry = %v, want %v", attempt, got, allowed)
	}
	assertDependencyReadOnlyState(t, repo, before)
	if !reflect.DeepEqual(baseline, baselineCopy) {
		t.Fatalf("attempt %d UncommittedCompletionCanRetry changed the first-attempt baseline", attempt)
	}
}

type dependencyReadOnlySnapshot struct {
	worktree []byte
	index    []byte
}

func dependencyReadOnlyState(t *testing.T, repo string) dependencyReadOnlySnapshot {
	t.Helper()
	var worktree bytes.Buffer
	err := filepath.WalkDir(repo, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == repo {
			return nil
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		if rel == ".git" {
			return filepath.SkipDir
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(&worktree, "%q:%#x:", filepath.ToSlash(rel), uint32(info.Mode()))
		switch {
		case info.Mode().IsRegular():
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&worktree, "%q", body)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&worktree, "%q", target)
		}
		worktree.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return dependencyReadOnlySnapshot{worktree: worktree.Bytes(), index: index}
}

func assertDependencyReadOnlyState(t *testing.T, repo string, want dependencyReadOnlySnapshot) {
	t.Helper()
	got := dependencyReadOnlyState(t, repo)
	if !bytes.Equal(got.worktree, want.worktree) {
		t.Fatal("read-only completion check changed source or task-file bytes")
	}
	if !bytes.Equal(got.index, want.index) {
		t.Fatal("read-only completion check changed the Git index")
	}
}
