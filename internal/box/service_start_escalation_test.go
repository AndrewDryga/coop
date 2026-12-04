package box

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
)

// A start on a host with kernel filesystem protection that cannot use it for its services (here: a
// runtime that is not Docker, so the mount-based backend) waits for the boxes in its workspace before
// Compose runs, exactly as on a host without protection, and then starts. A link that stays in the
// workspace is covered only by kernel protection.
func TestAStartThatFallsBackFromKernelProtectionWaitsForTheBoxes(t *testing.T) {
	kernelGuardedHost(t)
	noticeLaunchWaitAfter(t, 10*time.Millisecond)
	repo := testComposeRepo(t)
	recorder := filepath.Join(t.TempDir(), "calls")
	release := holdLaunchLock(t, repo)
	// Preflight can hold the project lock for a while. Probe the join only
	// after fallback has released it and is waiting on the workspace.
	waiting := make(chan struct{})
	spec := RunSpec{OnServiceLaunchWait: func(active bool) {
		if active {
			close(waiting)
		}
	}}
	rt := recorderRuntime(t, recorder)
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ctx, unlock, err := beginServiceStart(t.Context(), rt, repo, ComposeProject(repo), spec, nil)
		if err == nil {
			defer unlock()
			_, err = startServicesFileContext(ctx, rt, repo, filepath.Join(repo, ".agent", "compose.yml"),
				"", "", nil, io.Discard, io.Discard, false, true, nil, nil)
		}
		done <- err
	}()
	t.Cleanup(func() {
		release()
		<-finished
	})
	select {
	case err := <-done:
		t.Fatalf("a start that fell back went ahead beside a running box: %v", err)
	case <-waiting:
	case <-time.After(15 * time.Second):
		t.Fatal("service start never reported waiting for the workspace")
	}
	if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), " up ") {
		t.Fatalf("Compose ran before the box stopped:\n%s", calls)
	}
	// While it waits for the boxes it holds no start lock, so a box of the session can still read
	// whether the services run (the order: workspace lock, then start lock).
	if join, err := lockServiceJoin(briefly(t), repo, ComposeProject(repo), nil); err != nil {
		t.Fatalf("a join waited behind an escalating start: %v", err)
	} else {
		join()
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("the start after the box stopped: %v", err)
	}
	if calls, _ := os.ReadFile(recorder); strings.Count(string(calls), " up -d ") != 1 {
		t.Fatalf("want one start once the box stopped:\n%s", calls)
	}
}

// Every start of a project takes its start lock, whatever it decided about the barrier, so a start that
// waits for the boxes and one that does not never run one project at once.
func TestStartsThatDecideDifferentlyStillTakeTurns(t *testing.T) {
	repo := t.TempDir()
	project := ComposeProject(repo)
	unlock, err := lockServiceStart(t.Context(), runtime.Runtime{}, repo, project, RunSpec{}, nil) // the barrier (TestMain)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	kernelGuardedHost(t)
	if _, err := lockServiceStart(briefly(t), runtime.Runtime{}, repo, project, RunSpec{}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a start without the barrier beside one with it = %v, want it to wait", err)
	}
}

// A start that keeps kernel protection for every service does not wait for the running box.
func TestAStartThatKeepsKernelProtectionDoesNotWaitForTheBoxes(t *testing.T) {
	kernelGuardedHost(t)
	previous := serviceFilesystemPrepare
	t.Cleanup(func() { serviceFilesystemPrepare = previous })
	serviceFilesystemPrepare = func(_ context.Context, _ runtime.Runtime, _, _ string, _ []byte, args, _ []string, _, _ bool) (*serviceFilesystemStart, error) {
		return &serviceFilesystemStart{args: args}, nil // as a start whose services all run under the guard
	}
	repo := testComposeRepo(t)
	recorder := filepath.Join(t.TempDir(), "calls")
	holdLaunchLock(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := startServicesFileContext(ctx, recorderRuntime(t, recorder), repo, filepath.Join(repo, ".agent", "compose.yml"), "", "", nil, io.Discard, io.Discard, false, true, nil, nil); err != nil {
		t.Fatalf("a protected start beside a running box: %v", err)
	}
	if calls, _ := os.ReadFile(recorder); strings.Count(string(calls), " up -d ") != 1 {
		t.Fatalf("want one start:\n%s", calls)
	}
}
