package loop

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// A worker that commits its task's work and exits without confirming the close stops the loop:
// Coop cannot tell whether the work is finished. The stop goes to the task's log.md too, with its
// cause, the open checklist and the next command, so whoever resumes the task finds why.
func TestUnconfirmedCompletionStopIsLogged(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	id := "say-hi"
	dir := filepath.Join(repo, tasksRoot, stateTodo, id)
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Say hi\n- [x] Write the greeting\n- [ ] Run the gate\n")
	writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log — Say hi\n")
	// A work command gets no terminal correction, so its exit reaches the stop.
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "work:\n  command: [say-hi]\n")
	cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
	c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
	c.boxRun = func(spec box.RunSpec) (int, error) {
		if spec.Repo == repo || spec.PolicyRepo != repo {
			t.Fatal("expected a private worker checkout")
		}
		writeTaskFile(t, filepath.Join(spec.Repo, "hi.txt"), "hi\n")
		runWorkerGit(git, spec.Repo, "add", "hi.txt")
		runWorkerGit(git, spec.Repo, "commit", "-m", "Say hi\n\nCoop-Task: "+id)
		return 0, nil
	}
	var code int
	var err error
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1,
			Continue: "coop loop claude", Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if code != 1 || err == nil || !strings.Contains(output, "Task completion was not confirmed") {
		t.Fatalf("unconfirmed completion = %d, %v\n%s", code, err, output)
	}
	log, readErr := os.ReadFile(filepath.Join(repo, tasksRoot, stateInProgress, id, "log.md"))
	for _, want := range []string{
		"\n- loop stopped: the task has a commit, but its completion was not confirmed. ",
		`open: "Run the gate"`,
		" Inspect it with coop tasks path say-hi, then run coop loop claude.\n",
	} {
		if readErr != nil || !strings.Contains(string(log), want) {
			t.Fatalf("log.md does not record the stop, want %q:\n%s (%v)", want, log, readErr)
		}
	}
}
