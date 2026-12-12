package box

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/AndrewDryga/coop/internal/runtime"
)

// Lock order for service starts, everywhere: the workspace's launch lock first, then a Compose
// project's start lock (forkspace.LockServiceStart), then the project lock (lockApprovalTransition).
//
//   - Every start of a project takes its start lock, on every host, so two starts of one stack never
//     overlap, whatever each decided about the barrier.
//   - A start that needs the barrier (serviceStartsNeedBarrier, decided once when it begins, or a
//     fallback it finds later) takes the workspace lock exclusively first. One that finds out later lets
//     go of its start lock, waits for the workspace lock, then takes its start lock again
//     (serviceStartLocks.escalate): nobody waits for the workspace lock while holding a start lock, so
//     the session's own joins and other starts of the project are not kept waiting meanwhile.
//   - A box holds the workspace lock shared for its life, and takes it only after its services started:
//     it never asks for a start lock while holding it. A join takes only a start lock, shared.
//
// So no two holders can wait for each other.

// serviceStartLocks is one service start's hold on its locks, carried in its context: what it decided
// when it began, and what it holds now. It belongs to that start alone, never to its process.
type serviceStartLocks struct {
	repo, project string
	spec          RunSpec // the box that waits, if one does (lockServiceLaunch says so for it)
	sections      *launchSections
	barrier       bool // decided once: this start waits for the boxes in its workspace
	workspace     bool // holds the workspace's launch lock exclusively, its own or from an outer scope
	started       bool // holds the project's start lock
	unlockStart   func()
	owned         []func() // workspace holds this start took, released last
}

type serviceStartKey struct{}

func serviceStartFrom(ctx context.Context) *serviceStartLocks {
	if ctx == nil {
		return nil
	}
	locks, _ := ctx.Value(serviceStartKey{}).(*serviceStartLocks)
	return locks
}

// holdsWorkspace is whether the start running under ctx holds its workspace's launch lock exclusively.
func holdsWorkspace(ctx context.Context) bool {
	locks := serviceStartFrom(ctx)
	return locks != nil && locks.workspace
}

// errServiceStartNeedsBarrier is a start on a host with kernel filesystem protection that cannot use it
// after all (prepareServiceFilesystemStart falls back to mount-based protection, which a link that stays
// in the workspace gets past), and does not hold the barrier. It has opened no mount yet; the start
// escalates and runs again from the beginning, validation included.
var errServiceStartNeedsBarrier = errors.New("this service start has to wait for the boxes in its workspace")

// beginServiceStart takes what a start of project in repo needs and returns the context the start runs
// under, carrying that hold, and its release. Inside a start already begun for project it takes nothing.
// A scope that took the workspace lock for it (`coop up` across its review, LockComposeStart) passes its
// decision and hold on. A supervisor stops a box that waits as the ordinary way to stop waiting, so that
// reads as a cancelled setup, not a failure.
func beginServiceStart(ctx context.Context, rt runtime.Runtime, repo, project string, spec RunSpec, sections *launchSections) (context.Context, func(), error) {
	outer := serviceStartFrom(ctx)
	if outer != nil && outer.started && outer.project == project {
		return ctx, func() {}, nil
	}
	locks := &serviceStartLocks{repo: repo, project: project, spec: spec, sections: sections}
	if outer != nil && SameFolder(outer.repo, repo) {
		locks.barrier, locks.workspace = outer.barrier, outer.workspace
		if locks.spec.activityID == "" && locks.sections == nil {
			locks.spec, locks.sections = outer.spec, outer.sections
		}
	} else {
		locks.barrier = serviceStartsNeedBarrier(rt, repo)
	}
	if locks.barrier && !locks.workspace {
		if err := locks.takeWorkspace(ctx); err != nil {
			return nil, nil, err
		}
	}
	if err := locks.takeStart(ctx); err != nil {
		locks.release()
		return nil, nil, err
	}
	return context.WithValue(ctx, serviceStartKey{}, locks), locks.release, nil
}

func (l *serviceStartLocks) takeWorkspace(ctx context.Context) error {
	unlock, err := lockServiceLaunch(ctx, l.repo, true, l.spec, l.sections)
	if err != nil {
		return serviceStartLockError(err)
	}
	l.owned = append(l.owned, l.spec.noteLaunchHeld(l.repo, unlock))
	l.workspace = true
	return nil
}

func (l *serviceStartLocks) takeStart(ctx context.Context) error {
	unlock, err := lockComposeProject(ctx, l.repo, l.project, true, l.sections)
	if err != nil {
		return serviceStartLockError(err)
	}
	l.unlockStart, l.started = unlock, true
	return nil
}

// escalate gives this start the barrier it turned out to need, in lock order: it lets go of its start
// lock, waits for the workspace lock exactly as a start on a host without kernel protection does (an
// editor session hears of it, and drains its own parked boxes, through l.spec), then takes its start
// lock again.
func (l *serviceStartLocks) escalate(ctx context.Context) error {
	if l.workspace {
		return errors.New("a service start that holds its workspace's barrier asked for it again")
	}
	l.unlockStart()
	l.unlockStart, l.started = nil, false
	if err := l.takeWorkspace(ctx); err != nil {
		return err
	}
	return l.takeStart(ctx)
}

func (l *serviceStartLocks) release() {
	if l.unlockStart != nil {
		l.unlockStart()
		l.unlockStart, l.started = nil, false
	}
	for i := len(l.owned) - 1; i >= 0; i-- {
		l.owned[i]()
	}
	l.owned, l.workspace = nil, false
}

func serviceStartLockError(err error) error {
	if errors.Is(err, context.Canceled) {
		return setupCanceled{step: "starting services", cause: err}
	}
	return fmt.Errorf("wait for a safe service launch: %w", err)
}

// runServiceStart runs one attempt of a start under its locks, and once more after escalate if the
// attempt found it needs the barrier.
func runServiceStart(ctx context.Context, rt runtime.Runtime, repo, project string, attempt func(context.Context) error) error {
	ctx, release, err := beginServiceStart(ctx, rt, repo, project, RunSpec{}, nil)
	if err != nil {
		return err
	}
	defer release()
	err = attempt(ctx)
	if !errors.Is(err, errServiceStartNeedsBarrier) {
		return err
	}
	if err := serviceStartFrom(ctx).escalate(ctx); err != nil {
		return err
	}
	return attempt(ctx)
}

// lockServiceJoin is what a box takes to read whether its session's services already run: the shared
// side of the start lock every start of that project holds, so a start is never half seen.
func lockServiceJoin(ctx context.Context, repo, project string, sections *launchSections) (func(), error) {
	return lockComposeProject(ctx, repo, project, false, sections)
}

// ComposeStart is `coop up`'s start of the checkout's own Compose project. Where a start waits for the
// boxes it holds that barrier from before its review to the end of the start, so a box cannot change
// what the review saw; elsewhere it holds nothing until Up, and the start reads the reviewed bytes again.
type ComposeStart struct {
	ctx  context.Context
	rt   runtime.Runtime
	repo string
	held *serviceStartLocks
}

// LockComposeStart begins `coop up`'s start: it decides whether it needs the barrier and, if so, takes it.
func LockComposeStart(ctx context.Context, rt runtime.Runtime, repo string) (*ComposeStart, error) {
	locks := &serviceStartLocks{repo: repo, project: ComposeProject(repo), barrier: serviceStartsNeedBarrier(rt, repo)}
	if locks.barrier {
		if err := locks.takeWorkspace(ctx); err != nil {
			return nil, err
		}
	}
	return &ComposeStart{ctx: context.WithValue(ctx, serviceStartKey{}, locks), rt: rt, repo: repo, held: locks}, nil
}

// Release lets go of whatever the start holds.
func (s *ComposeStart) Release() { s.held.release() }

// Review is ReviewServiceStart for this start: an approval it saves knows whether this start holds the
// workspace's barrier already (lockFirstServiceAnchor).
func (s *ComposeStart) Review(file string, terminal bool) (*ServiceStartReview, error) {
	review, err := ReviewServiceStart(s.repo, file, s.rt, terminal)
	if review != nil {
		review.holdsWorkspace = s.held.workspace
		if review.Secrets != nil {
			review.Secrets.holdsWorkspace = s.held.workspace
		}
	}
	return review, err
}

// Up is the terminal-only start under this start's locks. Its review came from one validated file
// snapshot and is checked again before Compose runs.
func (s *ComposeStart) Up(file string, review *ServiceStartReview, stdout, stderr io.Writer, exposedRoots ...string) (ServiceStart, error) {
	started, err := startServicesFileContext(s.ctx, s.rt, s.repo, file, "", "", nil, stdout, stderr, false, false, review, nil, exposedRoots...)
	return ServiceStart{Names: started.names, Ports: started.ports}, err
}
