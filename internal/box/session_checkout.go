package box

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// SessionCheckpoint belongs to the host controller. Provider session IDs,
// repository paths and task IDs are never keys for a writable checkout.
type SessionCheckpoint struct{ Key, Name, Base string }

// SavedSessionCheckpoint resolves a host-issued handle in the current
// project. Opening it still takes the exclusive lease and checks the
// entire assignment, including the two pinned directory identities.
func SavedSessionCheckpoint(repo, key string) (SessionCheckpoint, error) {
	checkpoint, _, err := readSavedSession(repo, key)
	return checkpoint, err
}

func readSavedSession(repo, key string) (SessionCheckpoint, *sessionBinding, error) {
	var empty SessionCheckpoint
	if !randid.IsHex(key, 32) {
		return empty, nil, errors.New("invalid session checkout key")
	}
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), false)
	if err != nil {
		return empty, nil, err
	}
	defer state.Close()
	r, err := readSessionRecord(state, repo, key)
	if err != nil {
		return empty, nil, err
	}
	return SessionCheckpoint{Key: key, Name: r.Name, Base: r.Base}, r.Session, nil
}

func readSessionRecord(state *os.Root, repo, key string) (workerDraftRecord, error) {
	data, err := forkspace.ReadRecordIn(state, workerDraftFile, "session checkpoint", workerDraftLimit)
	var r workerDraftRecord
	if err != nil || json.Unmarshal(data, &r) != nil || r.Session == nil || r.Session.Key != key || r.Version != 1 || !r.Session.validRevision(r.Base) || !validCheckoutName(r.Name) {
		return r, errors.Join(errors.New("no matching session checkout in this project"), err)
	}
	return r, r.Session.checkWorkspace(repo)
}

type sessionBinding struct {
	Fork     sessionFork `json:",omitzero"`
	Folder   bool        `json:",omitempty"`
	Key      string
	Kind     forkspace.ExecutionKind
	Session  string
	Queues   []string
	recovery bool // host-only, applies to one explicitly selected raw command
}

func (s *sessionBinding) matches(other *sessionBinding) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.Fork == other.Fork && s.Folder == other.Folder && s.Key == other.Key && s.Kind == other.Kind && s.Session == other.Session && slices.Equal(s.Queues, other.Queues)
}

func sessionQueues(spec RunSpec) ([]string, error) {
	if spec.TaskTools == nil {
		return []string{}, nil
	}
	server, ok := spec.TaskTools.(sessionTaskServer)
	worker, assigned := spec.TaskTools.(workerTaskServer)
	if !ok || !assigned {
		return nil, errors.New("missing interactive task server")
	}
	if roots, root, id, outbox := worker.WorkerQueues(); len(roots) > 0 || root != "" || id != "" || outbox != "" {
		return nil, errors.New("assigned task tools cannot run in a session")
	}
	roots, err := server.SessionQueues()
	if err != nil || len(roots) == 0 {
		return nil, errors.Join(errors.New("session task queues are unavailable"), err)
	}
	queues := slices.Clone(roots)
	slices.Sort(queues)
	return slices.Compact(queues), nil
}

func (s *sessionBinding) accepts(parent string, spec RunSpec) bool {
	queues, err := sessionQueues(spec)
	if s.recovery {
		if !rawRecovery(spec) {
			return false
		}
		spec.ActivitySession, spec.ActivityKind = s.Session, s.Kind
		queues = s.Queues
	}
	authority := parent
	if s.Fork.Project != "" {
		authority = s.Fork.Project
	}
	return err == nil && slices.Equal(s.Queues, queues) && !spec.Review && !spec.ControllerJob && !spec.HandshakeOnly && spec.PolicyRepo == parent &&
		spec.ActivityRepo == authority && spec.ActivitySession == s.Session && spec.ActivityKind == s.Kind &&
		spec.ActivityTask == nil && spec.AssignedTask == "" && spec.ForkName == s.Fork.ID.Name && spec.ForkGeneration == string(s.Fork.ID.Generation) && spec.ForkOwner == s.Fork.Owner &&
		spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == "" &&
		len(spec.LoopQueues) == 0 && len(spec.RepoReadOnlyPaths) == 0
}

func rawRecovery(spec RunSpec) bool {
	return (spec.ActivityKind == forkspace.ExecutionInteractive || spec.ActivityKind == forkspace.ExecutionForkInteractive) && spec.ActivitySession == "" && spec.TaskTools == nil && !spec.AgentCommand && spec.Agent == "" && !spec.Login
}

// OpenSessionCheckout creates a private writable checkout or reacquires
// exactly one stopped generation. The caller keeps the checkpoint outside
// the checkout, retires all writers before publishing, and parks it on error.
func OpenSessionCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, checkpoint SessionCheckpoint) (*GateCheckout, RunSpec, SessionCheckpoint, error) {
	invalid := errors.New("invalid session checkout")
	if spec.Ctx == nil {
		spec.Ctx = context.Background()
	}
	if spec.Repo == "" || spec.PolicyRepo != "" {
		return nil, RunSpec{}, checkpoint, invalid
	}
	fork, err := resolveSessionFork(spec)
	if err != nil {
		return nil, RunSpec{}, checkpoint, errors.Join(invalid, err)
	}
	queues, err := sessionQueues(spec)
	if err != nil {
		return nil, RunSpec{}, checkpoint, err
	}
	var base localGitBase
	if checkpoint == (SessionCheckpoint{}) {
		base, err = sessionBase(spec.Ctx, spec.Repo)
		if err != nil {
			return nil, RunSpec{}, checkpoint, err
		}
		checkpoint.Key, checkpoint.Base = randid.Hex(16), base.Head
	} else if !randid.IsHex(checkpoint.Key, 32) || checkpoint.Name == "" || checkpoint.Base != "" && !forkspace.ValidObjectID(checkpoint.Base) {
		return nil, RunSpec{}, checkpoint, invalid
	}
	binding := &sessionBinding{Fork: fork, Folder: checkpoint.Base == "", Key: checkpoint.Key, Kind: spec.ActivityKind, Session: spec.ActivitySession, Queues: queues}
	// A shell can finish an agent's rebase without being issued task tools.
	// Keep the original queue exclusions. Never infer them from the draft.
	if checkpoint.Name != "" && rawRecovery(spec) {
		saved, original, err := readSavedSession(spec.Repo, checkpoint.Key)
		if err != nil || saved != checkpoint || original.Fork != fork || !editorKind(original.Kind) && (original.Kind != binding.Kind || original.Session != binding.Session) {
			return nil, RunSpec{}, checkpoint, errors.Join(err, invalid)
		}
		binding.Kind, binding.Session = original.Kind, original.Session
		queues = slices.Clone(original.Queues)
		binding.Queues, binding.recovery = queues, true
	}
	return openSessionDraft(cfg, rt, spec, checkpoint, binding, base)
}

func openSessionDraft(cfg *config.Config, rt runtime.Runtime, spec RunSpec, checkpoint SessionCheckpoint, binding *sessionBinding, base localGitBase) (*GateCheckout, RunSpec, SessionCheckpoint, error) {
	worker := workerAssignment{session: binding, localQueues: binding.Queues}
	if checkpoint.Name == "" && spec.ActivityKind == forkspace.ExecutionACP && !base.Folder {
		worker.editorBase = &base
	}
	open := func() (*GateCheckout, RunSpec, error) {
		return newWorkerCheckout(cfg, spec, checkpoint.Base, "", &workerRequest{worker, rt, checkpoint.Name}, forkspace.Identity{}, false)
	}
	g, run, err := openDraftWithRetry(spec, &checkpoint, worker.editorBase, open)
	if err != nil {
		return nil, RunSpec{}, checkpoint, err
	}
	if spec.Workdir != "" {
		run.Workdir = spec.Workdir
	}
	if checkpoint.Name == "" && (rawRecovery(spec) || spec.ActivityKind == forkspace.ExecutionACP) && spec.ForkName == "" && !g.draft.resumed && !g.draft.borrowed {
		// Include empty mount points in the baseline. The normal mount pass
		// still reviews the current policy before launching the box.
		if spec.ActivityKind == forkspace.ExecutionACP && len(g.private) > 0 {
			hidden := NewShadowDecider(run.Repo)
			for _, folder := range g.private {
				if err := preparePrivateFolder(run.Repo, folder, hidden); err != nil {
					return nil, RunSpec{}, checkpoint, errors.Join(err, g.Close())
				}
			}
		}
		g.draft.initial = inventoryCommand(spec.Ctx, g.root)
	}
	checkpoint.Name = g.draft.record.Name
	return g, run, checkpoint, nil
}

// A fresh editor gets one clean attempt after a desktop refresh, protection
// change or concurrent commit. Never retry a saved checkout or a cleanup failure.
func openDraftWithRetry(spec RunSpec, checkpoint *SessionCheckpoint, base *localGitBase, open func() (*GateCheckout, RunSpec, error)) (*GateCheckout, RunSpec, error) {
	g, run, err := open()
	if err == nil || checkpoint.Name != "" || !editorKind(spec.ActivityKind) || spec.Ctx.Err() != nil {
		return g, run, err
	}
	cause := soleCheckoutError(err)
	if _, changed := cause.(admissionChange); changed || cause == ErrDesktopBriefChanged {
		g, run, err = open()
		return g, run, soleCheckoutError(err)
	}
	if base != nil {
		if tip := movedEditorTip(spec, *base, cause); tip != "" {
			checkpoint.Base, base.Head = tip, tip
			return open()
		}
	}
	return nil, RunSpec{}, cause
}

func soleCheckoutError(err error) error {
	// errors.Join also wraps a single error. Never retry through an
	// additional file copy, lease release or cleanup failure.
	for {
		group, ok := err.(interface{ Unwrap() []error })
		if !ok || len(group.Unwrap()) != 1 {
			return err
		}
		err = group.Unwrap()[0]
	}
}

func movedEditorTip(spec RunSpec, base localGitBase, err error) string {
	moved, ok := err.(forkspace.CheckoutMoved)
	if !ok || base.Folder || base.Unborn || base.Branch == "HEAD" || moved.Head == base.Head || spec.Ctx.Err() != nil {
		return ""
	}
	base.Head = moved.Head
	now, err := sessionBase(spec.Ctx, spec.Repo)
	if err != nil || now != base || forkspace.CheckGitPublication(spec.Repo) != nil {
		return ""
	}
	return now.Head
}

var ErrDeclinedSession = errors.New("the declined changes remain in the private checkout")

var ErrPrivateOperation = errors.New("unfinished Git operation in the private session")

// SessionCommits identifies the precise range eligible for automatic
// signing. Never infer it from the working directory after releasing
// the publication lock.
type SessionCommits struct {
	Branch, Base, Tip string
	stage             string
}

func (p localPublication) sessionCommits(e *sourceEdits) SessionCommits {
	base := p.Base.Head
	if p.Base.Unborn {
		base = ""
	}
	return SessionCommits{Branch: p.Base.Branch, Base: base, Tip: p.Tip, stage: e.stage.Name()}
}

func (g *GateCheckout) PublishedSession() (SessionCommits, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.record.Session == nil || g.draft.edits == nil {
		return SessionCommits{}, errNoSavedSession
	}
	p, err := g.draft.edits.readPublication()
	if err != nil || p.Phase != "installed" || p.Staging == nil || !p.tasksFinished() {
		return SessionCommits{}, causeOr(err, errSavedUpdate)
	}
	return p.sessionCommits(g.draft.edits), nil
}

// SessionNeedsReplay distinguishes a rejected plan from an interrupted
// installation, without changing the baseline or consuming a decision.
func (g *GateCheckout) SessionNeedsReplay() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.draft.edits.readPublication()
	return !errors.Is(err, os.ErrNotExist)
}

// PublishSession must run under the host ref authority window. A stopped
// generation can only resume its original publication, never replace it.
func (g *GateCheckout) PublishSession(ctx context.Context) error {
	return g.finishStoppedSession(ctx, false)
}

// RetrySessionTasks runs under the same locks as publication, but can only
// finish tasks whose work is already installed. A later turn may be parked.
func (g *GateCheckout) RetrySessionTasks(ctx context.Context) error {
	return g.finishStoppedSession(ctx, true)
}

func (g *GateCheckout) finishStoppedSession(ctx context.Context, tasksOnly bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.worker == nil || g.worker.session == nil || g.draft.edits == nil {
		return errors.New("missing local session checkout")
	}
	if err := g.retireServices(); err != nil {
		return err
	}
	if g.retain || g.draft.record.Owner != [2]string{} {
		return errors.New("session writers have not stopped")
	}
	release, err := g.worker.session.lockWorkspace(g.parent)
	if err != nil {
		return err
	}
	defer release()
	if err := g.validateLocked(); err != nil {
		return err
	}
	retried := g.draft.retryTasks(ctx)
	if tasksOnly {
		d := g.draft
		p, err := d.edits.readPublication()
		if errors.Is(err, os.ErrNotExist) || err == nil && p.Phase != "installed" {
			return retried
		}
		if err != nil {
			return errors.Join(retried, err)
		}
		if p.Staging == nil || p.Staging.Before != d.record.InitialIndex || p.Base != d.edits.Host || p.OriginalBase != d.record.Base {
			return errors.Join(retried, errSavedUpdate)
		}
		return errors.Join(retried, p.finishTasks(ctx, d.edits, true))
	}
	published := errors.Join(retried, g.publishSession(ctx), g.settleSharing())
	if err := g.draft.noteHeld(ctx, g.dir, published); err != nil {
		return errors.Join(published, err)
	}
	return published
}

func (g *GateCheckout) publishSession(ctx context.Context) error {
	d := g.draft
	e := d.edits
	// A shell or a retry can finish what an editor session left.
	e.editor = e.editor || editorKind(d.record.Session.Kind)
	p, err := e.readPublication()
	if errors.Is(err, os.ErrNotExist) && !e.Host.Folder {
		d.saveSessionSettings(g.parent, g.dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		// A rebase can detach HEAD. Recognize the operation before trying
		// to identify a branch or flattening a conflicted index.
		if !e.Host.Folder {
			if err := forkspace.CheckGitPublication(g.dir); err != nil {
				return errors.Join(ErrPrivateOperation, err)
			}
		}
		// Another agent or the person may have committed meanwhile.
		// Continue from their commit before assembling the publication.
		if err := g.followSession(ctx); err != nil {
			return g.holdFollow(ctx, err)
		}
		if g.sharing != nil {
			if err := g.adoptSharing(ctx); err != nil {
				return err
			}
		}
		// Restore the pending set after a crash, including files that
		// disappeared while the last writer was still running.
		files, err := e.census(ctx)
		if err != nil {
			return err
		}
		e.pending = map[string]bool{}
		for name := range files {
			e.pending[name] = true
		}
		for name := range e.Common {
			e.pending[name] = true
		}
		for _, set := range []map[string]bool{e.pending, e.conflicts} {
			maps.DeleteFunc(set, func(name string, _ bool) bool { return !g.sharing.carries(e, name) })
		}
		if d.record.Declined != "" && !g.worker.session.recovery {
			if version, _ := e.editorVersion(ctx); version == d.record.Declined {
				if tasks, readErr := e.sessionTasks(); readErr == nil && len(tasks) == 0 {
					return ErrDeclinedSession
				}
			}
		}
		if !d.initial.objectTimes(g.git, false) {
			d.initial = nil
		}
		p, err = e.prepareSession(ctx, d.record.InitialIndex, d.record.DeclinedProposal)
		if !d.initial.objectTimes(g.git, true) {
			d.initial = nil
		}
		var held *EditorGitHeld
		if errors.As(err, &held) {
			// Stay quiet until the session or the project changes.
			requests, _ := e.sessionTasks()
			held.TasksPending = len(requests) != 0
			version, _ := e.editorVersion(ctx)
			d.record.HeldFile = ""
			d.record.EditorHold = e.holdVersion(ctx, version, requests, "")
			if saveErr := d.write(); saveErr != nil {
				return saveErr
			}
		}
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if p.Staging == nil || p.Staging.Before != d.record.InitialIndex || p.Base != e.Host || p.OriginalBase != d.record.Base {
		return errSavedUpdate
	}
	if p.Request != "" {
		return g.requestSessionApproval(ctx, p)
	}
	err = p.finishSession(ctx, e)
	if err != nil {
		// Nothing reached the project yet. Plan anew next time instead of
		// repeating a plan that the project no longer fits.
		if now, readErr := e.readPublication(); readErr == nil && now.Phase == "prepared" && now.Attempted == 0 {
			return errors.Join(err, os.Remove(filepath.Join(e.stage.Name(), localJournal)))
		}
	}
	return err
}
