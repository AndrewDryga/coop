package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

// A person's reopen outlasts another co:op process holding the checkout's ref authority for a
// moment, refuses with its own exit code when the holder stays, and refuses when the task changed
// while it waited. None of the refusals saves feedback or moves the task.
func TestReopenWaitsOutABusyCheckout(t *testing.T) {
	saved := reopenLockWait
	t.Cleanup(func() { reopenLockWait = saved })
	reopenLockWait = 2 * time.Second

	setup := func(t *testing.T) (*config.Config, string, string) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "Fix login retries\n\nCoop-Task: fix")
		root := filepath.Join(repo, TasksRoot)
		doneTask(t, repo, root, "fix")
		cfg := &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), TasksFiles: []string{TasksRoot}}
		return cfg, repo, root
	}
	reopen := func(cfg *config.Config) (int, string, error) {
		var code int
		var err error
		out := captureStderr(t, func() { code, err = CmdTasks(Host{}, cfg, []string{"reopen", "fix", "Stop after a 401.", "--json"}) })
		return code, out, err
	}
	untouched := func(t *testing.T, root string) {
		t.Helper()
		if current, _ := mustCurrentTask(t, root, "fix"); current.State != StateDone {
			t.Errorf("a refused reopen moved the task to %s", current.State)
		}
		if rounds, _ := TaskFeedback(root, "fix"); len(rounds) != 0 {
			t.Errorf("a refused reopen saved feedback: %#v", rounds)
		}
	}

	t.Run("released while waiting", func(t *testing.T) {
		cfg, repo, root := setup(t)
		release, err := LockRefAuthority(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(300*time.Millisecond, release)
		code, said, err := reopen(cfg)
		if code != 0 || err != nil {
			t.Fatalf("reopen after the holder let go = %d, %v", code, err)
		}
		if !strings.Contains(said, "Waiting for another co:op process") {
			t.Errorf("the wait was not told: %q", said)
		}
		if rounds, _ := TaskFeedback(root, "fix"); len(rounds) != 1 {
			t.Errorf("feedback rounds = %#v, want exactly one", rounds)
		}
		if current, _ := mustCurrentTask(t, root, "fix"); current.State != StateTodo {
			t.Errorf("task is %s after the reopen", current.State)
		}
		// A second press of the same reopen finds the task back in todo and changes nothing.
		if code, _, err := reopen(cfg); code != 1 || err == nil {
			t.Errorf("a second reopen = %d, %v", code, err)
		}
		if rounds, _ := TaskFeedback(root, "fix"); len(rounds) != 1 {
			t.Errorf("a second reopen added feedback: %#v", rounds)
		}
	})

	t.Run("held the whole wait", func(t *testing.T) {
		cfg, repo, root := setup(t)
		reopenLockWait = 600 * time.Millisecond
		t.Cleanup(func() { reopenLockWait = 2 * time.Second })
		release, err := LockRefAuthority(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		started := time.Now()
		code, _, err := reopen(cfg)
		if code != ReopenExitBusy || !isUsage(err) {
			t.Fatalf("reopen of a busy checkout = %d, %v", code, err)
		}
		if waited := time.Since(started); waited < reopenLockWait || waited > reopenLockWait+2*time.Second {
			t.Errorf("waited %v, want about %v", waited, reopenLockWait)
		}
		// The sentence a person reads names neither the folder nor the process.
		if msg := err.Error(); strings.Contains(msg, repo) || strings.Contains(msg, "acquire ref authority") {
			t.Errorf("refusal leaks internals: %q", msg)
		}
		untouched(t, root)
	})

	t.Run("task changed while waiting", func(t *testing.T) {
		cfg, repo, root := setup(t)
		release, err := LockRefAuthority(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		done, _ := mustCurrentTask(t, root, "fix")
		time.AfterFunc(300*time.Millisecond, func() {
			// Another completion of the task lands while this reopen waits.
			_ = AppendTaskLogStrict(done.Dir, "Closed again by a person")
			release()
		})
		code, _, err := reopen(cfg)
		if code != 1 || !isUsage(err) || !strings.Contains(err.Error(), "changed while co:op waited") {
			t.Fatalf("reopen of a task that changed = %d, %v", code, err)
		}
		untouched(t, root)
	})

	t.Run("other lock failures are not waited out", func(t *testing.T) {
		cfg, _, root := setup(t)
		blocker := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.ConfigDir = blocker // no lock folder can be made under a file
		started := time.Now()
		if code, _, err := reopen(cfg); code != -1 || err == nil || isUsage(err) {
			t.Fatalf("reopen with an unusable lock folder = %d, %v", code, err)
		}
		if waited := time.Since(started); waited >= reopenLockPoll {
			t.Errorf("an unrelated failure waited %v", waited)
		}
		untouched(t, root)
	})
}
