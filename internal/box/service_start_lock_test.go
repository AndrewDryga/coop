package box

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// kernelGuardedHost makes this test's host one with kernel filesystem protection, where a start waits
// only for another start of its own Compose project.
func kernelGuardedHost(t *testing.T) {
	t.Helper()
	previous := serviceStartsNeedBarrier
	serviceStartsNeedBarrier = func(runtime.Runtime, string) bool { return false }
	t.Cleanup(func() { serviceStartsNeedBarrier = previous })
}

// lockServiceStart begins a start of project and returns only its release, as a test that holds a start
// without running one needs.
func lockServiceStart(ctx context.Context, rt runtime.Runtime, repo, project string, spec RunSpec, sections *launchSections) (func(), error) {
	_, release, err := beginServiceStart(ctx, rt, repo, project, spec, sections)
	return release, err
}

func briefly(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

// A running box holds its workspace's lock shared for its whole life. On a host with kernel filesystem
// protection a service start, a box's or `coop up`'s, takes its own project's start lock instead and
// goes on at once beside it, and an editor session is told there is nothing to wait for.
func TestAServiceStartDoesNotWaitForARunningBox(t *testing.T) {
	kernelGuardedHost(t)
	noticeLaunchWaitAfter(t, 10*time.Millisecond)
	repo := t.TempDir()
	recordHolder(t, repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, SourceID: "a loop run"})
	holdLaunchLock(t, repo)
	said := captureStderr(t, func() {
		unlock, err := lockServiceStart(briefly(t), runtime.Runtime{}, repo, ComposeProjectFor(repo, "session"), RunSpec{}, nil)
		if err != nil {
			t.Fatalf("a box's start waited for a running box: %v", err)
		}
		unlock()
		start, err := LockComposeStart(briefly(t), runtime.Runtime{}, repo)
		if err != nil {
			t.Fatalf("coop up waited for a running box: %v", err)
		}
		start.Release()
	})
	if strings.Contains(said, "Waiting") {
		t.Fatalf("a start that did not wait said %q", said)
	}
	if err := EditorServiceLaunchBusy(runtime.Runtime{}, RunSpec{Repo: repo, SupervisorID: "session"}); err != nil {
		t.Fatalf("an editor session was told to wait: %v", err)
	}
	if stamp := (RunSpec{}).serviceLaunchStamp(runtime.Runtime{}, repo, "session"); stamp != "free" {
		t.Fatalf("the wait stamp = %q, want free", stamp)
	}
}

// Two starts of one Compose project would recreate each other's containers, so the second waits for
// the first, and says once that it waits; a start of another project, a session's own, does not wait.
// A box reading whether its session's services run takes the shared side, which a start keeps out.
func TestStartsOfOneComposeProjectTakeTurns(t *testing.T) {
	kernelGuardedHost(t)
	noticeLaunchWaitAfter(t, 10*time.Millisecond)
	repo := t.TempDir()
	project := ComposeProjectFor(repo, "session-a")
	unlock, err := lockServiceStart(t.Context(), runtime.Runtime{}, repo, project, RunSpec{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	said := captureStderr(t, func() {
		if _, err := lockServiceStart(briefly(t), runtime.Runtime{}, repo, project, RunSpec{}, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a second start of the same project = %v, want it to wait", err)
		}
	})
	if !strings.Contains(said, "Waiting for another co:op command in this project") {
		t.Fatalf("the waiting start said %q", said)
	}
	if _, err := lockServiceJoin(briefly(t), repo, project, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a join read a start in progress: %v", err)
	}
	other, err := lockServiceStart(briefly(t), runtime.Runtime{}, repo, ComposeProjectFor(repo, "session-b"), RunSpec{}, nil)
	if err != nil {
		t.Fatalf("another session's start waited for this one: %v", err)
	}
	other()
	unlock()
	join, err := lockServiceJoin(briefly(t), repo, project, nil)
	if err != nil {
		t.Fatalf("a join waited with no start running: %v", err)
	}
	second, err := lockServiceJoin(briefly(t), repo, project, nil)
	if err != nil {
		t.Fatalf("two joins kept each other out: %v", err)
	}
	second()
	join()
}

// A host without kernel filesystem protection keeps the old wait: the start takes the workspace lock
// exclusively, so it waits for the running box. No real runtime here, so the real check says so too.
func TestAServiceStartWaitsForBoxesWithoutKernelProtection(t *testing.T) {
	previous := serviceStartsNeedBarrier
	t.Cleanup(func() { serviceStartsNeedBarrier = previous })
	serviceStartsNeedBarrier = realServiceStartsNeedBarrier
	if !serviceStartsNeedBarrier(runtime.Runtime{}, t.TempDir()) {
		t.Fatal("a runtime that is not Docker read as one with kernel filesystem protection")
	}
	noticeLaunchWaitAfter(t, 10*time.Millisecond)
	repo := t.TempDir()
	holdLaunchLock(t, repo)
	captureStderr(t, func() {
		if _, err := lockServiceStart(briefly(t), runtime.Runtime{}, repo, ComposeProject(repo), RunSpec{}, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a start beside a running box = %v, want the wait", err)
		}
		if _, err := LockComposeStart(briefly(t), runtime.Runtime{}, repo); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("coop up beside a running box = %v, want the wait", err)
		}
	})
}

// Without the wait a running sidecar is no worse than a box (Docker refuses a subpath a link sends
// out of the workspace), so the inventory of its writable binds is not taken at all: refusing there
// would refuse every second session of a project with a writable bind.
func TestRunningServiceWritersAreLeftToTheSubpathWhereStartsDoNotWait(t *testing.T) {
	kernelGuardedHost(t)
	if err := refuseRunningServiceWriters(t.Context(), runtime.Runtime{Name: "/nonexistent/docker"}, t.TempDir()); err != nil {
		t.Fatalf("refuseRunningServiceWriters = %v, want nothing asked", err)
	}
}
