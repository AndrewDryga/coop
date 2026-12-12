package forkctl

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func mustCurrentTask(t testing.TB, root, id string) (tasks.Item, bool) {
	t.Helper()
	item, ok, err := tasks.CurrentTask(root, id)
	if err != nil {
		t.Fatalf("CurrentTask(%q, %q): %v", root, id, err)
	}
	return item, ok
}

// git runs a git command in dir with a fixed committer identity, failing the test on a non-zero
// exit. It takes an explicit dir (unlike gitrepo.New's bound runner) because these tests drive the
// parent repo AND its forks' worktrees. It inherits the process environment on purpose: initRepo
// pins the config doors there, so a test's `git config --global` write lands in the same file the
// fork helpers under test read back.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	// Fixture commits must not leave detached maintenance mutating metadata
	// during the quiescent publication checks that follow.
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestGitFixtureDisablesAutomaticMaintenance(t *testing.T) {
	repo := initRepo(t)
	git(t, repo, "config", "gc.auto", "1")
	git(t, repo, "config", "maintenance.auto", "true")
	trace := filepath.Join(t.TempDir(), "git-trace.json")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	writeTaskFile(t, filepath.Join(repo, "change.txt"), "fixture commit\n")
	git(t, repo, "add", "change.txt")
	git(t, repo, "commit", "-qm", "fixture change")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event struct {
			Event string   `json:"event"`
			Argv  []string `json:"argv"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal("invalid Git trace", err)
		}
		if event.Event == "child_start" {
			for _, arg := range event.Argv {
				if arg == "maintenance" || arg == "gc" {
					t.Fatalf("fixture launched automatic maintenance: %s", line)
				}
			}
		}
	}
}

// initRepo is a parent repo on `main` with one commit — the thing a fork is cut from. It lives in a
// NAMED subdirectory of the temp dir because forkspace puts a fork's workspace in the sibling
// <repo>-forks/, which must not collide with the temp root itself.
// mustPolicyScan is PolicyScan for a fork git can read: a read failure fails the test.
func mustPolicyScan(t *testing.T, repo, ref string) []string {
	t.Helper()
	warns, err := PolicyScan(repo, ref)
	if err != nil {
		t.Fatalf("PolicyScan(%s): %v", ref, err)
	}
	return warns
}

func initRepo(t *testing.T) string {
	t.Helper()
	// Both config doors shut in the PROCESS environment, so they reach the fork helpers under test
	// too — they shell out to git themselves, inheriting this environment
	// (.agent/kb/rules/hermetic-git-tests.md) — and so a test that plants a `--global` setting
	// writes into the same isolated file those helpers then read.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	// By its real path, as Coop names a repository, even one COOP_REPO reaches through a link:
	// macOS keeps temp folders under /var, a link to /private/var.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(tmp, "myrepo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	git(t, repo, "checkout", "-q", "-b", "main")
	git(t, repo, "config", "user.email", "t@t") // so merge-commits work without ambient identity
	git(t, repo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "init")
	return repo
}

// forkFolder makes fork name's folder with a file in it, the least a listing counts as a fork: one
// that holds only empty folders counts as gone (forkspace.WorkspaceShell).
func forkFolder(t *testing.T, repo, name string) {
	t.Helper()
	writeTaskFile(t, filepath.Join(forkspace.Workspace(repo, name), "README.md"), "fork\n")
}

// writeTaskFile creates path (making its parent dirs) with content, to seed a task folder as a
// fixture without going through the real `coop tasks` dispatcher.
func writeTaskFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// captureStdout returns whatever fn writes to os.Stdout (the ls/dossier tables print there; ui.Info
// goes to stderr — see captureStderr). Colors are off under `go test` (no tty), so output is plain.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	out, err := procharness.CaptureOutput(fn, &os.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// captureStderr returns whatever fn writes to os.Stderr, where ui.Note and ui.Warning print.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	out, err := procharness.CaptureOutput(fn, &os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type forkCommandResult struct {
	code int
	err  error
}

func allGoroutineStacks() []byte {
	for size := 64 << 10; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < len(buf) {
			return buf[:n]
		}
	}
}

// The command has finished its unlocked preflight once it enters LockStateContext. Observing that
// frame keeps the race test deterministic without adding a production-only synchronization hook.
func waitForLockWaiter(t *testing.T, result <-chan forkCommandResult) {
	t.Helper()
	deadline := time.NewTimer(wait.Deadline) // a fixture guard, not the behavior under test
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if bytes.Contains(allGoroutineStacks(), []byte("internal/forkspace.LockStateContext")) {
			return
		}

		select {
		case got := <-result:
			t.Fatalf("fork command bypassed lifecycle lock: (%d, %v)", got.code, got.err)
		case <-deadline.C:
			t.Fatal("fork command never entered the held lifecycle lock")
		case <-ticker.C:
		}
	}
}

// runForkCommandAcrossLockedMutation proves a fork command re-checks lifecycle state under the
// forkspace lock: it starts command while the lock is held (so the command must block), applies
// mutate, then releases and returns what the command decided about the changed world.
func runForkCommandAcrossLockedMutation(t *testing.T, repo, name string, command func() (int, error), mutate func()) forkCommandResult {
	t.Helper()
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	result := make(chan forkCommandResult, 1)
	go func() {
		code, err := command()
		result <- forkCommandResult{code: code, err: err}
	}()
	waitForLockWaiter(t, result)
	mutate()
	unlock()
	locked = false
	select {
	case got := <-result:
		return got
	case <-time.After(wait.Deadline): // a fixture guard, not the behavior under test
		t.Fatal("fork command remained blocked after lifecycle unlock")
		return forkCommandResult{}
	}
}

func mustHostSurfaces(t *testing.T, repo, ref string) []hostsurface.Finding {
	t.Helper()
	changes, err := readForkChanges(repo, ref)
	if err != nil {
		t.Fatal(err)
	}
	return hostsurface.Configured{}.Findings(changes)
}
