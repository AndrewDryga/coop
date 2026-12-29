package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/tasks"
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
		ctrl.Notify(recoveredSavesNotice(owner.TakeRecoveredSaves()))
		return fmt.Errorf("kept private editor checkout %s: %w", key, err)
	}
	defer func() { err = errors.Join(err, g.Close()) }()
	if changed {
		return a.rotateEditor(ctx, ctrl, g, key)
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
	if s.retrySaved != nil {
		s.retrySaved()
	}
	return notifyUnfinishedTasks(ctrl, g)
}

func notifyUnfinishedTasks(ctrl *acpctl.Control, g *box.GateCheckout) error {
	left, err := g.UnfinishedTasks()
	for _, task := range left {
		ctrl.Notify(unfinishedTaskNotice(task))
	}
	return err
}

func unfinishedTaskNotice(task box.UnfinishedTask) string {
	id := "A task"
	if ref := unfinishedTaskRef(task); ref != "" {
		id = "“" + ui.SafeInline(ref) + "”"
	}
	next := "Ask the agent to check the task and complete it again."
	if task.Retries != 0 {
		next = "co:op tries again after the agent's next update and when this session ends."
	}
	return acpctl.ProblemText(acpctl.Problem{
		Title:  "A finished task stayed open.",
		Detail: id + " could not be closed: " + ui.SafeInline(task.Reason) + ". co:op had added its commit to the project. " + next,
	})
}

func unfinishedTaskRef(task box.UnfinishedTask) string {
	var intent tasks.SessionCompletion
	if json.Unmarshal(task.Request, &intent) != nil {
		return ""
	}
	return intent.Instance.Ref.ID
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

// rotateEditor publishes what the project still shares, then gives new work
// a fresh checkout. Never lend the old one again: it can hold files that the
// host has stopped sharing. Whatever could not be published stays in it.
func (a *app) rotateEditor(ctx context.Context, ctrl *acpctl.Control, g *box.GateCheckout, key string) error {
	s := a.editor
	g.ChangeSharing()
	commits, err := a.publishStoppedSession(ctx, s.project, g)
	if err != nil && !errors.Is(err, box.ErrSessionApproval) && g.SessionNeedsReplay() {
		commits, err = a.publishStoppedSession(ctx, s.project, g)
	}
	review := ""
	if errors.Is(err, box.ErrSessionApproval) {
		id, readErr := g.EditorReviewID()
		if readErr != nil {
			return readErr
		}
		review = id
	}
	s.mu.Lock()
	s.key, s.lastWorkspace, s.initial, s.resumed, s.review = "", "", nil, false, review
	s.mu.Unlock()
	var refused error
	if err != nil && review == "" && !g.SessionNeedsReplay() {
		// The checkout never opens under the new rules, so what keeps these
		// commits back can only be settled in the project.
		refused = a.offerCommits(ctx, s.project, g)
	}
	result := g.SharingResult()
	if refused != nil {
		result.Refused = refused.Error()
	}
	message := sharingChangedNotice(key, g.Dir(), result, sharingTaskNotes(result, review != ""), err)
	ctrl.Notify(message)
	ui.Note("%s", message)
	if review != "" {
		return a.acpBoxWait.refresh(ctx)
	}
	if err == nil {
		if err := notifyUnfinishedTasks(ctrl, g); err != nil {
			return err
		}
	}
	if err == nil && s.fork == nil {
		a.signSession(s.project, commits)
		if commits.Tip == commits.Base && len(result.Hidden)+len(result.Added) == 0 {
			return g.CloseIdleCommand(ctx)
		}
	}
	return nil
}

func (a *app) offerCommits(ctx context.Context, repo string, g *box.GateCheckout) error {
	release, err := tasks.LockRefAuthority(a.cfg, repo)
	if err != nil {
		return err
	}
	defer release()
	return g.OfferCommits(ctx)
}

// sharingTaskNotes names each task whose commits lost files, with its state
// in the queue now: only that shows whether its completion was accepted.
func sharingTaskNotes(r box.SharingResult, review bool) []string {
	var notes []string
	for _, t := range r.Tasks {
		var intent tasks.SessionCompletion
		if json.Unmarshal(t.Request, &intent) != nil {
			continue
		}
		item, found, err := tasks.CurrentTask(intent.Root, intent.Instance.Ref.ID)
		done := err == nil && found && item.State == tasks.StateDone
		note := acpctl.MarkdownText(ui.SafeInline(intent.Instance.Ref.ID))
		switch {
		case t.Dropped && done:
			continue
		case t.Dropped:
			note += " is still open. Its last commit changed only files that were not published."
		case done:
			note += " is done, without " + heldNames(t.Withheld) + "."
		case review:
			note += " waits for your review, without " + heldNames(t.Withheld) + "."
		default:
			note += " is still open. Its commits lost " + heldNames(t.Withheld) + "."
		}
		notes = append(notes, note)
	}
	return notes
}

func heldNames(names []string) string {
	var shown []string
	for i, name := range names {
		if i == maxHeldNames {
			shown = append(shown, fmt.Sprintf("%d more", len(names)-i))
			break
		}
		shown = append(shown, acpctl.MarkdownText("“"+ui.SafeInline(name)+"”"))
	}
	if n := len(shown); n > 1 {
		return strings.Join(shown[:n-1], ", ") + " and " + shown[n-1]
	}
	return strings.Join(shown, "")
}

func sharingChangedNotice(key, dir string, r box.SharingResult, notes []string, err error) string {
	left := len(r.Hidden)+len(r.Added) != 0
	text := "File sharing changed. New work uses the current file permissions."
	switch {
	case errors.Is(err, box.ErrSessionApproval):
		text += " This session's earlier work waits for your review. If you decline it, it stays in the private checkout " + key + "."
	case err != nil && r.Published:
		text += " This session's earlier work is in your project, but a later step failed: " + acpctl.MarkdownText(ui.SafeInline(err.Error())) + "."
	case err != nil:
		text += " This session's earlier work could not be published and is saved in the private checkout " + key + ": " + acpctl.MarkdownText(ui.SafeInline(err.Error())) + "."
	case r.Published && left:
		text += " This session's other work is in your project."
	case r.Published:
		text += " This session's earlier work is in your project."
	case left:
		text += " None of this session's waiting commits or staged changes were published."
	default:
		text += " This session had nothing left to publish."
	}
	list := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		text += "\n\n" + title + "\n"
		for i, line := range lines {
			if i == maxHeldNames {
				text += fmt.Sprintf("\n- and %d more", len(lines)-i)
				break
			}
			text += "\n- " + line
		}
	}
	quoted := func(names []string) (lines []string) {
		for _, name := range names {
			lines = append(lines, acpctl.MarkdownText("“"+ui.SafeInline(name)+"”"))
		}
		return lines
	}
	list("Your project does not share these files. The agent's changes to them were not published:", quoted(r.Hidden))
	list("Your project shares these files now, but did not when this session started. The agent's changes to them were not published:", quoted(r.Added))
	list("Tasks whose commits lost files:", notes)
	if r.Unsigned != 0 {
		text += fmt.Sprintf("\n\nSignatures removed from rewritten commits: %d. A signature does not cover the new content.", r.Unsigned)
	}
	if o := r.Offer; o != nil {
		read, apply := o.Commands()
		text += "\n\nThe session's commits are saved in your project's Git, but not on a branch"
		if left {
			text += ". They leave out the files your project does not share"
		}
		text += ". To read them, run this command in your project:\n\n" + acpctl.CodeBlock(read)
		list("Read the changes to these files first. Tools in your project run them or read them as settings:", quoted(o.Review))
		text += "\n\nTo apply them, commit or stash your own changes and run this command. Git stops at a conflict so you can resolve it:\n\n" + acpctl.CodeBlock(apply) +
			"\n\nco:op keeps these commits until you discard the private checkout " + key + "."
	}
	if r.Refused != "" {
		text += "\n\nco:op does not offer the session's commits for your project: " + acpctl.MarkdownText(ui.SafeInline(r.Refused)) + "."
	}
	if left {
		text += "\n\nThe agent's versions of these files are in this folder:\n\n" + acpctl.CodeBlock(dir)
	}
	if r.Originals != "" {
		// Fetching runs no program named by the box's own Git settings.
		// Running git log in the private checkout could.
		text += "\n\nThe original commits are saved there too. To read them, run this in your project:\n\n" +
			acpctl.CodeBlock(shellword.Join([]string{"git", "fetch", dir, r.Originals})+"\ngit log -p FETCH_HEAD")
	}
	return text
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
		detail := fmt.Sprintf("Your last commit left out a part of your edit to “%s”, and the agent's commit has all of it. Commit the rest, or ask the agent to leave it out. The agent's commits follow after its next reply.", ui.SafeInline(held.Path))
		if held.TasksPending {
			detail += " Task completion is still pending."
		}
		return acpctl.ProblemText(acpctl.Problem{Title: "Git changes stayed in this session.", Detail: detail})
	}
	return acpctl.ProblemText(acpctl.Problem{
		Title:  "Some changes stayed in this session.",
		Detail: ui.SafeInline(err.Error()),
	}) + "\n\nPrivate checkout " + acpctl.MarkdownText(key)
}
