package cli

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestTakeDetachOptions(t *testing.T) {
	rest, detach, worker := takeDetachOptions([]string{"claude", "-d", "--task", "x", "--detach"})
	if !detach || worker || !slices.Equal(rest, []string{"claude", "--task", "x"}) {
		t.Fatalf("takeDetachOptions = %v %v %v", rest, detach, worker)
	}
	rest, detach, worker = takeDetachOptions([]string{"claude", workerOption})
	if detach || !worker || !slices.Equal(rest, []string{"claude"}) {
		t.Fatalf("worker args = %v %v %v", rest, detach, worker)
	}
}

// A background loop's record is what status shows and what keeps a second start out; once the
// worker ends, its note says how, and a new start is free again.
func TestBackgroundLoopStatusAndRefusal(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if got, err := statusLoopOf(repo); err != nil || got != nil {
		t.Fatalf("status before any background loop = %+v, %v; want none", got, err)
	}
	record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionLocalLoop, Role: forkspace.ExecutionRoleDetachedWorker, Workspace: repo, SourceID: "background-loop",
	})
	if err != nil {
		t.Fatal(err)
	}
	// A foreground loop's own box record is not a background loop.
	box, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, box) })
	got, err := statusLoopOf(repo)
	if err != nil || got == nil || !got.Running || got.PID != os.Getpid() || got.ExitCode != nil || got.Log != forkspace.LoopLogPath(repo) {
		t.Fatalf("status while running = %+v, %v", got, err)
	}
	if err := refuseBackgroundLoop(repo); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second start = %v; want the already-running refusal", err)
	}

	if err := forkspace.WriteLoopExit(repo, forkspace.LoopExit{
		PID: record.PID, StartedAt: record.StartedAt, EndedAt: time.Now(), ExitCode: 1,
		Error: loopExitReason(errors.New("network access needs approval: coop net approve\nmore detail")),
	}); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.EndExecution(repo, record); err != nil {
		t.Fatal(err)
	}
	got, err = statusLoopOf(repo)
	if err != nil || got == nil || got.Running || got.ExitCode == nil || *got.ExitCode != 1 || got.EndedAt == nil ||
		got.Error != "network access needs approval: coop net approve" {
		t.Fatalf("status after the loop ended = %+v, %v", got, err)
	}
	if err := refuseBackgroundLoop(repo); err != nil {
		t.Fatalf("start after the loop ended = %v; want none", err)
	}
	if err := forkspace.RemoveLoopExit(repo); err != nil {
		t.Fatal(err)
	}
	if got, err := statusLoopOf(repo); err != nil || got != nil {
		t.Fatalf("status after the note was removed = %+v, %v; want none", got, err)
	}
}

func TestLoopExitReason(t *testing.T) {
	if got := loopExitReason(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
	usage := ui.CommandFailed("Network access needs approval", "Run: coop net approve")
	if got := loopExitReason(usage); got != "Network access needs approval. Run: coop net approve" {
		t.Fatalf("usage error = %q", got)
	}
	if got := loopExitReason(errors.New(strings.Repeat("x", 400))); len([]rune(got)) != 300 {
		t.Fatalf("long error kept %d runes", len([]rune(got)))
	}
}

// coop loop stop with nothing running says so and succeeds, as coop fork stop does.
func TestLoopStopWithNothingRunning(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t)}
	a.cfg.RepoOverride = repo
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdLoop([]string{"stop"}) })
	if code != 0 || err != nil || !strings.Contains(out, "No background loop is running") {
		t.Fatalf("stop = (%d, %v)\n%s", code, err, out)
	}
	out = captureStderr(t, func() { code, err = a.cmdLoop([]string{"logs"}) })
	if code != 0 || err != nil || !strings.Contains(out, "No background loop has run") {
		t.Fatalf("logs = (%d, %v)\n%s", code, err, out)
	}
}
