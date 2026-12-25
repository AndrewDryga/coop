package box

import (
	"context"
	"errors"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// SessionCheckpoint belongs to the host controller. Provider session IDs,
// repository paths and task IDs are never keys for a writable checkout.
type SessionCheckpoint struct{ Key, Name, Base string }

type sessionBinding struct {
	Key     string
	Kind    forkspace.ExecutionKind
	Session string
	Queues  []string
}

func (s *sessionBinding) matches(other *sessionBinding) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.Key == other.Key && s.Kind == other.Kind && s.Session == other.Session && slices.Equal(s.Queues, other.Queues)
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
	return err == nil && slices.Equal(s.Queues, queues) && !spec.Review && !spec.ControllerJob && !spec.HandshakeOnly && spec.PolicyRepo == parent &&
		spec.ActivityRepo == parent && spec.ActivitySession == s.Session && spec.ActivityKind == s.Kind &&
		spec.ActivityTask == nil && spec.AssignedTask == "" && spec.ForkName == "" && spec.ForkGeneration == "" &&
		spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == "" &&
		len(spec.LoopQueues) == 0 && len(spec.RepoReadOnlyPaths) == 0
}

// OpenSessionCheckout creates a private writable checkout or reacquires
// exactly one stopped generation. The caller keeps the checkpoint outside
// the checkout, retires all writers before publishing, and parks it on error.
func OpenSessionCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, checkpoint SessionCheckpoint) (*GateCheckout, RunSpec, SessionCheckpoint, error) {
	invalid := errors.New("invalid session checkout")
	if spec.Ctx == nil {
		spec.Ctx = context.Background()
	}
	if spec.Repo == "" || spec.ActivityRepo != spec.Repo || spec.PolicyRepo != "" ||
		(spec.ActivityKind != forkspace.ExecutionInteractive && spec.ActivityKind != forkspace.ExecutionACP) {
		return nil, RunSpec{}, checkpoint, invalid
	}
	queues, err := sessionQueues(spec)
	if err != nil {
		return nil, RunSpec{}, checkpoint, err
	}
	if checkpoint == (SessionCheckpoint{}) {
		base, err := observeLocalBase(spec.Ctx, spec.Repo)
		if err != nil {
			return nil, RunSpec{}, checkpoint, err
		}
		checkpoint.Key, checkpoint.Base = randid.Hex(16), base.Head
	} else if len(checkpoint.Key) != 32 || !lowerHex(checkpoint.Key) || checkpoint.Name == "" || !forkspace.ValidObjectID(checkpoint.Base) {
		return nil, RunSpec{}, checkpoint, invalid
	}
	binding := &sessionBinding{Key: checkpoint.Key, Kind: spec.ActivityKind, Session: spec.ActivitySession, Queues: queues}
	worker := workerAssignment{session: binding, localQueues: queues}
	g, run, err := newWorkerCheckout(cfg, spec, checkpoint.Base, "", &workerRequest{worker, rt, checkpoint.Name}, forkspace.Identity{}, false)
	if err != nil {
		return nil, RunSpec{}, checkpoint, err
	}
	checkpoint.Name = g.draft.record.Name
	return g, run, checkpoint, nil
}

// PublishSession must run under the host ref authority window. A stopped
// generation can only resume its original publication, never replace it.
func (g *GateCheckout) PublishSession(ctx context.Context) error {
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
	if err := g.validateLocked(); err != nil {
		return err
	}
	d := g.draft
	e := d.edits
	p, err := e.readPublication()
	if errors.Is(err, os.ErrNotExist) {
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
		p, err = e.prepareSession(ctx, d.record.InitialIndex)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if p.Staging == nil || p.Staging.Before != d.record.InitialIndex || p.Base != e.Host || p.OriginalBase != d.record.Base {
		return ErrHostFilesChanged
	}
	if p.Request != "" {
		return g.requestSessionApproval(ctx, p)
	}
	return p.finish(ctx, e)
}
