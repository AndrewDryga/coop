package box

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

// EditorCheckout owns one draft across active and parked providers. Only
// the supervisor watches the working files and publishes after teardown.
// A child inherits the locked directory, never a path from a provider.
type EditorCheckout struct {
	mu     sync.Mutex
	g      *GateCheckout
	rt     runtime.Runtime
	stop   func() error
	cancel context.CancelFunc
	key    string
}

// OpenEditorCheckout restores the prior assignment on supervisor re-exec.
// Only after verifying the old generation is idle may its owner change.
func OpenEditorCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, key string) (*EditorCheckout, error) {
	if spec.ActivityKind != forkspace.ExecutionACP || spec.ActivitySession == "" || spec.Ctx == nil {
		return nil, ErrHostFilesChanged
	}
	active := spec.ActivitySession
	var checkpoint SessionCheckpoint
	if key != "" {
		saved, prior, err := readSavedSession(spec.Repo, key)
		if err != nil || prior.Kind != spec.ActivityKind {
			return nil, errors.Join(err, ErrHostFilesChanged)
		}
		checkpoint, spec.ActivitySession = saved, prior.Session
	}
	g, _, saved, err := OpenSessionCheckout(cfg, rt, spec, checkpoint)
	if err != nil {
		return nil, err
	}
	d := g.draft
	if _, err := d.edits.readPublication(); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(err, ErrPendingSession, g.Close())
	}
	g.worker.session.Session = active
	d.record.Session.Session = active
	bound, err := d.startWriter(spec.Ctx, rt)
	if err != nil {
		return nil, errors.Join(err, g.Close())
	}
	// A provider switch or editor disconnect may cancel the launching
	// context. Retain the watcher through the bounded final scan in Stop.
	watch, cancel := context.WithCancel(context.WithoutCancel(spec.Ctx))
	stop, err := d.edits.watch(watch)
	if err != nil {
		cancel()
		return nil, errors.Join(err, g.Close())
	}
	return &EditorCheckout{g: g, rt: bound, stop: stop, cancel: cancel, key: saved.Key}, nil
}

func (e *EditorCheckout) Key() string              { return e.key }
func (e *EditorCheckout) Workspace() string        { return e.g.dir }
func (e *EditorCheckout) Runtime() runtime.Runtime { return e.rt }

// Service discovery uses the same files as the adapters. Approval and
// activity observations stay anchored in the project the user opened.
func (e *EditorCheckout) ServiceSpec(spec RunSpec) RunSpec {
	spec.Repo, spec.PolicyRepo, spec.ActivityRepo = e.g.dir, e.g.parent, e.g.parent
	spec.ActivityKind, spec.ActivitySource = forkspace.ExecutionACP, spec.SupervisorID
	spec.gateCheckout = e.g
	return spec
}

func (e *EditorCheckout) Lend() (*os.File, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return nil, ErrHostFilesChanged
	}
	lease := e.g.draft.lock
	fd, err := unix.FcntlInt(lease.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), lease.Name()), nil
}

// Stop runs once after stopping every adapter, including warm spares.
// A child still preparing a launch holds the stage shared. Even after it
// exits, check the pinned daemon for surviving containers before clearing
// the durable writer marker. A failed sweep leaves that marker in place.
func (e *EditorCheckout) Stop(ctx context.Context, cleanup error) (*GateCheckout, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return nil, ErrHostFilesChanged
	}
	g := e.g
	stopCancel := context.AfterFunc(ctx, e.cancel)
	err := errors.Join(cleanup, e.stop())
	stopCancel()
	e.cancel()
	e.stop = nil
	if err == nil {
		err = unix.Flock(int(g.draft.edits.stage.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	}
	if err == nil {
		err = g.draft.recoverWriters(ctx, e.rt, g.dir)
	}
	if err != nil {
		g.retain = true
		return nil, errors.Join(err, g.Close())
	}
	return g, nil
}

// AttachEditorCheckout does not take ownership of lease. The adapter must
// keep it open until after closing its child checkout.
func AttachEditorCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, key string, lease *os.File) (*GateCheckout, RunSpec, error) {
	if spec.ActivityKind != forkspace.ExecutionACP || spec.ActivitySession == "" || spec.ActivityRepo != spec.Repo || spec.PolicyRepo != "" || lease == nil || spec.Ctx == nil {
		return nil, RunSpec{}, ErrHostFilesChanged
	}
	saved, s, err := readSavedSession(spec.Repo, key)
	if err != nil || s.Kind != spec.ActivityKind || s.Session != spec.ActivitySession {
		return nil, RunSpec{}, errors.Join(err, ErrHostFilesChanged)
	}
	worker := workerAssignment{session: s, localQueues: s.Queues, editorLease: lease}
	g, run, err := newWorkerCheckout(cfg, spec, saved.Base, "", &workerRequest{worker, rt, saved.Name}, forkspace.Identity{}, false)
	if err != nil {
		return nil, RunSpec{}, err
	}
	if spec.Workdir != "" {
		run.Workdir = spec.Workdir
	}
	return g, run, nil
}

// Both checks are necessary. A second independent descriptor cannot
// acquire the lock. The inherited descriptor already owns that very lock.
func ownsEditorLease(lock, lease *os.File, conflict error) bool {
	expected, err := lock.Stat()
	if err != nil || !expected.IsDir() {
		return false
	}
	actual, err := lease.Stat()
	return err == nil && os.SameFile(expected, actual) && errors.Is(conflict, unix.EWOULDBLOCK) &&
		unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}
