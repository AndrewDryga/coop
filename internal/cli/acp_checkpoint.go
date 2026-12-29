package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

func (s *editorSession) reviewID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.review
}

func (s *editorSession) waitingReview() bool {
	return s != nil && box.EditorReviewPending(s.project, s.reviewID())
}

// A spare can still be starting when its pool drains. Remember every
// child that received a lease until it exits, including those in flight.
func (s *editorSession) track(cmd *exec.Cmd, stop func(), done <-chan struct{}) {
	s.mu.Lock()
	if s.children == nil {
		s.children = map[*exec.Cmd]func(){}
	}
	s.children[cmd] = stop
	s.mu.Unlock()
	go func() {
		<-done
		s.mu.Lock()
		delete(s.children, cmd)
		s.mu.Unlock()
	}()
}

func (s *editorSession) policyChanged(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == nil {
		return false, nil
	}
	return s.owner.PolicyChanged(ctx)
}

func (s *editorSession) idleWork(ctx context.Context, afterTurn bool) (checkpoint, pack bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.owner == nil {
		return false, false
	}
	changed, err := s.owner.PolicyChanged(ctx)
	if err != nil {
		return false, false
	}
	// Only a completed turn warrants scanning the checkout for publication.
	if !afterTurn {
		return false, !changed && s.fork == nil
	}
	if changed {
		return true, false
	}
	checkpoint = s.owner.CheckpointDue(ctx)
	return checkpoint, !checkpoint && s.fork == nil
}

// Only the proxy can atomically decide that no prompt is in flight.
// RestartIdleWith uses normal adapter handoff, so incoming messages wait
// for the replacement. A concurrent switch can serve the same request.
func (a *app) watchEditor(ctx context.Context, ctrl *acpctl.Control, r *acpproxy.Restarter) func() {
	s := a.editor
	if s == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	kicks := make(chan struct{}, 1)
	ctrl.OnTurnEnd(func() {
		select {
		case kicks <- struct{}{}:
		default:
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var maintenance sync.WaitGroup
		defer maintenance.Wait()
		maintenance.Go(func() { s.watchHeldFiles(ctx, ctrl) })
		packed := false
		pack := func() {
			if packed || a.cfg == nil {
				return
			}
			release, _, err := a.cfg.TryLock("editor-pack", "host")
			if err != nil {
				return // Another project can be packing. Try again after a turn.
			}
			packed = true
			maintenance.Go(func() {
				defer release()
				ctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				_ = forkspace.PackEditorHistory(ctx, s.project)
			})
		}
		// A restored desktop session may sit idle without ever receiving a prompt.
		// Its first idle window is for maintenance only, never a checkpoint.
		for initial := ctrl.DesktopOptions && s.fork == nil; ; initial = false {
			if !initial {
				select {
				case <-ctx.Done():
					return
				case <-kicks:
				}
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				// Another prompt can arrive while we wait. Recompute the
				// checkpoint hint only after it finishes, then let the proxy
				// make the final atomic decision under its control lock.
				if !r.Idle() || (initial && !r.Serving()) {
					continue
				}
				checkpoint, eligible := s.idleWork(ctx, !initial)
				if !checkpoint {
					if eligible {
						pack()
					}
					break
				}
				if r.RestartIdleWith(func() { s.requested.Store(true) }) {
					break
				}
			}
		}
	}()
	return sync.OnceFunc(func() { cancel(); <-done })
}

// Called by the replacement factory before it chooses a parked adapter.
// The workspace and supervisor stay the same, including named volumes.
// Hold the spawn barrier until publication releases the old stage.
func (a *app) checkpointEditor(pool *acpctl.WarmPool, ctrl *acpctl.Control, changed bool) (err error) {
	s := a.editor
	s.spawns.Lock()
	defer s.spawns.Unlock()
	pool.Drain()
	if prepared := a.acpRefresh.take(acpSpawn{}); prepared != nil {
		prepared.Stop()
	}
	s.mu.Lock()
	var stops sync.WaitGroup
	for _, stop := range s.children {
		stops.Go(stop)
	}
	owner, key, wait := s.owner, s.key, s.waitServices
	s.mu.Unlock()
	stops.Wait()
	if owner == nil {
		return nil
	}
	if wait != nil {
		wait()
	}
	cleanup := a.reapACPBoxes(s.supervisor)
	if cleanup == nil {
		cleanup = a.retireACPServices(s.project, s.supervisor, changed)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.mu.Lock()
	g, err := owner.Stop(ctx, cleanup)
	s.owner, s.waitServices = nil, nil
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("kept private editor checkout %s: %w", key, err)
	}
	defer func() { err = errors.Join(err, g.Close()) }()
	if changed {
		// Never lend files that the host has stopped sharing. Keep the
		// old checkout for recovery, without applying its pending work.
		s.mu.Lock()
		s.key, s.lastWorkspace, s.initial, s.resumed = "", "", nil, false
		s.mu.Unlock()
		message := fmt.Sprintf("File sharing changed. The previous private checkout is saved as %s. New work uses the current file permissions.", key)
		ctrl.Notify(message)
		ui.Note("%s", message)
		return nil
	}
	commits, err := a.publishStoppedSession(ctx, s.project, g)
	if err != nil && !errors.Is(err, box.ErrSessionApproval) && g.SessionNeedsReplay() {
		// An installation interrupted after writing its journal may
		// only replay the exact remaining work, never admit a writer.
		commits, err = a.publishStoppedSession(ctx, s.project, g)
		if err != nil && !errors.Is(err, box.ErrSessionApproval) {
			return fmt.Errorf("recover with coop shell --resume-checkout %s: %w", key, err)
		}
	}
	switch {
	case errors.Is(err, box.ErrSessionApproval):
		id, readErr := g.EditorReviewID()
		if readErr != nil {
			return readErr
		}
		s.mu.Lock()
		s.review = id
		s.mu.Unlock()
		return a.acpBoxWait.refresh(ctx)
	case err != nil:
		// A private operation or simultaneous edit can be resolved in
		// the same checkout. Never replace it with a fresh working copy.
		ctrl.Notify(editorCheckpointNotice(key, err))
		return nil
	}
	if s.fork == nil {
		a.signSession(s.project, commits)
	}
	return nil
}

// restartFailure is err at a stage of an editor box's restart, with its cause when it is one the
// thread has words for.
func restartFailure(stage, err error) error {
	return acpproxy.RestartFailure(stage, map[box.CheckoutBlock]*acpproxy.RestartCause{
		box.CheckoutBlockBranch:       acpproxy.CauseBranchMoved,
		box.CheckoutBlockSharing:      acpproxy.CauseSharingChanged,
		box.CheckoutBlockForkBusy:     acpproxy.CauseForkBusy,
		box.CheckoutBlockGitOperation: acpproxy.CauseGitOperation,
		box.CheckoutBlockFiles:        acpproxy.CauseFilesChanged,
		box.CheckoutBlockRuntime:      acpproxy.CauseRuntimeDown,
		box.CheckoutBlockDisk:         acpproxy.CauseDiskFull,
	}[box.CheckoutBlockOf(err)], err)
}

func editorCheckpointNotice(key string, err error) string {
	// The agent can see the project's commit and is the one who can fit
	// its own commit onto it. Tell the person what to ask for.
	var moved *box.SessionFollowHeld
	if errors.As(err, &moved) {
		detail := ui.SafeInline(moved.Reason)
		if moved.Path != "" {
			detail = fmt.Sprintf("“%s” %s", ui.SafeInline(moved.Path), ui.SafeInline(moved.Reason))
		}
		detail = "The project branch changed and " + detail + "."
		if moved.Rebase {
			detail += " Ask the agent to rebase its commits onto " + box.SessionProjectRef + " and keep both changes. They publish after its next reply."
		}
		if moved.TasksPending {
			detail += " Task completion is still pending."
		}
		return acpctl.ProblemText(acpctl.Problem{Title: "This session's commits are waiting.", Detail: detail})
	}
	var held *box.EditorGitHeld
	if errors.As(err, &held) {
		detail := fmt.Sprintf("“%s” is up to date in your project. Your staging area is unchanged. Review the file before committing.", ui.SafeInline(held.Path))
		if held.TasksPending {
			detail += " Task completion is still pending."
		}
		return acpctl.ProblemText(acpctl.Problem{
			Title:  "Git changes stayed in this session.",
			Detail: detail,
		})
	}
	return acpctl.ProblemText(acpctl.Problem{
		Title:  "Some changes stayed in this session.",
		Detail: ui.SafeInline(err.Error()),
	}) + "\n\nPrivate checkout " + acpctl.MarkdownText(key)
}
