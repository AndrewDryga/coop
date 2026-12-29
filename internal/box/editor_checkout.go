package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"golang.org/x/sys/unix"
)

// EditorCheckout owns one draft across active and parked providers. Only
// the supervisor watches the working files and publishes after teardown.
// A child inherits the locked directory, never a path from a provider.
type EditorCheckout struct {
	mu        sync.Mutex
	g         *GateCheckout
	rt        runtime.Runtime
	stop      func() error
	cancel    context.CancelFunc
	key       string
	reported  int
	lastSaves []error
}

// OpenEditorCheckout restores the prior assignment on supervisor re-exec.
// Only after verifying the old generation is idle may its owner change.
func OpenEditorCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, key string) (owner *EditorCheckout, result error) {
	if !editorKind(spec.ActivityKind) || spec.ActivitySession == "" || spec.Ctx == nil {
		return nil, errNoEditorSession
	}
	active := spec.ActivitySession
	var checkpoint SessionCheckpoint
	if key != "" {
		saved, prior, err := readSavedSession(spec.Repo, key)
		if err != nil || prior.Kind != spec.ActivityKind {
			return nil, causeOr(err, errOtherSession)
		}
		checkpoint, spec.ActivitySession = saved, prior.Session
	}
	// A cold controller can verify its programs during the first copy.
	// The child must still acquire its own lease and admit every mount.
	if capture := spec.CapturedEgress; key == "" && capture != nil && capture.Store != nil && rt.IsDocker() {
		ctx, cancel := context.WithTimeout(spec.Ctx, 10*time.Second)
		var warm sync.WaitGroup
		warm.Go(func() { warmFilesystemController(ctx, rt, spec.Repo, capture) })
		defer func() {
			if owner == nil {
				cancel()
			}
			warm.Wait()
			cancel()
		}()
		spec.CapturedEgress = nil
	}
	g, _, saved, err := OpenSessionCheckout(cfg, rt, spec, checkpoint)
	// Approval removes the invitation before releasing the checkout.
	// Wait for the answering process to finish signing and close it.
	for until := time.Now().Add(time.Minute); key != "" && errors.Is(err, unix.EWOULDBLOCK) && time.Now().Before(until); {
		select {
		case <-spec.Ctx.Done():
			return nil, spec.Ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
		g, _, saved, err = OpenSessionCheckout(cfg, rt, spec, checkpoint)
	}
	if err != nil {
		return nil, err
	}
	d := g.draft
	if key != "" {
		if err := g.ContinueSession(spec.Ctx); err != nil {
			return nil, errors.Join(err, g.Close())
		}
		// No approval remains and we still own the stage exclusively.
		// Future adapters must see the stable digest in common.json too.
		if e := d.edits; e.Policy != e.openPolicy {
			e.Policy = e.openPolicy
			if err := e.save(); err != nil {
				return nil, errors.Join(err, g.Close())
			}
		}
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
	d.edits.editor = true
	stop, err := d.edits.watch(watch)
	if err != nil {
		cancel()
		return nil, errors.Join(err, g.Close())
	}
	return &EditorCheckout{g: g, rt: bound, stop: stop, cancel: cancel, key: saved.Key}, nil
}

func editorKind(kind forkspace.ExecutionKind) bool {
	return kind == forkspace.ExecutionACP || kind == forkspace.ExecutionForkACP
}

func (e *EditorCheckout) Key() string              { return e.key }
func (e *EditorCheckout) Workspace() string        { return e.g.dir }
func (e *EditorCheckout) Runtime() runtime.Runtime { return e.rt }

// Service discovery uses the same files as the adapters. Approval and
// activity observations stay anchored in the project the user opened.
func (e *EditorCheckout) ServiceSpec(spec RunSpec) RunSpec {
	spec.Repo, spec.PolicyRepo, spec.ActivityRepo = e.g.dir, e.g.parent, e.g.parent
	s := e.g.worker.session
	spec.ActivityKind, spec.ActivitySession, spec.ActivitySource = s.Kind, s.Session, spec.SupervisorID
	if fork := s.Fork; fork.Project != "" {
		spec.ActivityRepo, spec.ForkName, spec.ForkOwner, spec.ForkGeneration = fork.Project, fork.ID.Name, fork.Owner, string(fork.ID.Generation)
	}
	spec.gateCheckout = e.g
	return spec
}

func (e *EditorCheckout) Lend() (*os.File, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return nil, errCheckoutStopped
	}
	if s := e.g.worker.session; s.Fork.Project != "" {
		release, err := s.lockWorkspace(e.g.parent)
		if err != nil {
			return nil, err
		}
		defer release()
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
		return nil, errCheckoutStopped
	}
	g := e.g
	stopCancel := context.AfterFunc(ctx, e.cancel)
	err := errors.Join(cleanup, e.stop())
	stopCancel()
	e.cancel()
	e.stop = nil
	e.lastSaves = g.draft.edits.held.recovered[e.reported:]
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
	if !editorKind(spec.ActivityKind) || spec.ActivitySession == "" || spec.PolicyRepo != "" || lease == nil || spec.Ctx == nil {
		return nil, RunSpec{}, errNoEditorSession
	}
	saved, s, err := readSavedSession(spec.Repo, key)
	if err != nil || s.Kind != spec.ActivityKind || s.Session != spec.ActivitySession {
		return nil, RunSpec{}, causeOr(err, errOtherSession)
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

// CheckpointDue is a scheduling hint. Publication still stops all writers,
// verifies both checkouts and computes the entire change again. Plain
// source saves never need to restart an editor adapter. A moved project
// branch does: stopping the writers lets the session follow the new
// commit, so its agent keeps working on what the project has now.
func (e *EditorCheckout) CheckpointDue(ctx context.Context) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return false
	}
	edits := e.g.draft.edits
	checked := (localPublication{Base: edits.Host}).checked(ctx, edits)
	moved := errors.Is(checked, errHostBranchMoved)
	pending, err := edits.sessionTasks()
	held := e.g.draft.record.EditorHold
	if err != nil || len(pending) == 0 || held != "" {
		version, changed := edits.editorVersion(ctx)
		if !moved && len(pending) == 0 && (!changed || version == e.g.draft.record.Declined) {
			return false
		}
		if held != "" && err == nil && held == edits.holdVersion(ctx, version, pending, e.g.draft.record.HeldFile) {
			return false
		}
	}
	return checked == nil || moved
}

// A held commit cannot land just because the editor saved another file.
// Only suppress automatic retries. Stop always verifies publication again.
func (edits *sourceEdits) holdVersion(ctx context.Context, version string, requests []json.RawMessage, held string) string {
	host, err := forkspace.ObserveSourceBase(ctx, edits.roots[0].Name())
	// An unreadable session, on another branch or in a rebase, still has a
	// version: it changes as soon as the session can be read again.
	if err != nil {
		return ""
	}
	parts := []any{version, host, requests}
	if held != "" {
		// Only this ordinary file can resolve a dirty-file hold. Never
		// consult the live watcher's mutable name or ignore caches here.
		for _, root := range edits.roots {
			file, ok := readWorkingSource(root, held, false)
			parts = append(parts, ok, workingVersion(file))
		}
	}
	body, _ := json.Marshal(parts)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// An unchanged declined proposal stays private across later turns and
// reloads. A new commit, index or protected working file can ask again.
// This fingerprint can only suppress a request, never authorize one.
func (edits *sourceEdits) editorVersion(ctx context.Context) (string, bool) {
	work := edits.roots[1].Name()
	current, index := edits.Host, ""
	var err error
	if !edits.Host.Folder {
		current, err = observeLocalBase(ctx, work)
		if err != nil || current.Branch != edits.Host.Branch || forkspace.CheckGitPublication(work) != nil {
			return "", false
		}
		index, err = forkspace.ObserveSourceBase(ctx, work)
		if err != nil {
			return "", false
		}
	}
	changes := map[string]sourceVersion{}
	files, err := edits.census(ctx)
	if err != nil {
		return "", false
	}
	for name := range edits.Original {
		if _, found := files[name]; !found {
			files[name] = [2]sourceStamp{}
		}
	}
	// Don't share a mutable ignore cache with the live watcher.
	policy := edits.authority
	policy.excludes = shadowpath.NewDecider(edits.roots[0].Name())
	for name := range files {
		if !policy.eligible(name, true) || edits.skipped.covers(name) || edits.isStranded(name) {
			continue
		}
		start := edits.Original[name]
		state, ok := readSource(edits.roots[1], name)
		if ok && !state.matches(start.Sum, start.Mode) {
			changes[name] = sourceVersion{state.sha256, state.mode}
		}
	}
	body, _ := json.Marshal([]any{current.Head, index, changes})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), current.Head != edits.Host.Head || index != edits.Git[1] || len(changes) > 0
}

// The request ID is only a wakeup hint for the editor. ContinueSession
// must observe the actual installed or declined journal before relaunch.
func (g *GateCheckout) EditorReviewID() (string, error) {
	p, err := g.draft.edits.readPublication()
	if err != nil || p.Request == "" {
		return "", causeOr(err, errNoReview)
	}
	return p.Request, nil
}

func EditorReviewPending(repo, id string) bool {
	if id == "" {
		return false
	}
	if !randid.IsHex(id, 32) {
		return true
	}
	home, err := hostFilesHome(repo)
	if err != nil {
		return true
	}
	_, err = os.Lstat(sessionReviewPath(home, id))
	return !errors.Is(err, os.ErrNotExist)
}

// A spare has already seen the old files. Recheck the host policy before
// giving it a new conversation, even if its private mounts haven't changed.
func (e *EditorCheckout) PolicyChanged(ctx context.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return false, errCheckoutStopped
	}
	edits := e.g.draft.edits
	snap, err := captureSourceSnapshot(ctx, e.g.parent, edits.authority.profile, edits.views...)
	if err != nil {
		return false, err
	}
	policy, err := sourceRules(snap, edits.private)
	if err != nil {
		return false, err
	}
	return sourceAuthority(snap, policy) != edits.Policy, nil
}
