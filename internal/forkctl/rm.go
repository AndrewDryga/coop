package forkctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// RecoverOrphanedGenerationLocked removes the exact host generation of a fork whose workspace is
// gone or a shell of empty folders (forkspace.WorkspaceGone), as a crash or an interrupted removal
// leaves it, with the shell and every other record of the fork. The caller holds
// LockState(repo,name) and removes the lock file after it. Any surviving worker, sandbox, session
// reservation, task authority, land journal, or review branch makes the state ambiguous and
// therefore non-recoverable without its owning workflow. A shell no generation claims is removed
// with the name's other records unless a box is on record for it, and reports false.
func RecoverOrphanedGenerationLocked(repo, name string, force bool) (bool, error) {
	if !forkspace.WorkspaceGone(repo, name) {
		return false, nil
	}
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return false, err
	}
	if !ok {
		if !forkspace.WorkspaceShell(repo, name) {
			return false, nil
		}
		if err := refuseForkBoxes(repo, name, false); err != nil {
			return false, err
		}
		return false, forkspace.RemoveRemainsLocked(repo, name, forkspace.Identity{})
	}
	if err := CheckWorkerStateFormat(repo, name); err != nil {
		return false, err
	}
	if forkspace.NeedsStop(repo, name) {
		return false, errors.New("orphaned fork generation still has worker cleanup state")
	}
	_, refErr := observed(repo, "show-ref", "--verify", "--quiet", "refs/heads/review/"+name)
	if refErr == nil {
		return false, errors.New("missing fork workspace still has a review branch; recover or inspect that Git work before removing its generation")
	}
	var exitErr *exec.ExitError
	if !errors.As(refErr, &exitErr) || exitErr.ExitCode() != 1 {
		return false, fmt.Errorf("inspect missing fork review ref: %w", refErr)
	}
	if pending, err := ForkHasPendingLand(repo, identity); err != nil {
		return false, err
	} else if pending {
		return false, errors.New("missing fork workspace has an interrupted land journal")
	}
	if err := forkspace.RequireNoForkExecutionsLocked(repo, identity); err != nil {
		return false, err
	}
	// A tree an interrupted removal of this fork left in the staging folder is its own, and the name
	// check below refuses one.
	if _, err := forkspace.PurgeStagedDiscards(repo, name); err != nil {
		return false, err
	}
	if err := forkspace.RequireForkNameAvailable(repo, name); err != nil {
		return false, err
	}
	if active, err := tasks.ForkTaskState(repo, identity); err != nil {
		return false, err
	} else if active {
		// The workspace is gone but the fork still owns canonical tasks (an assignment, a reviewed
		// candidate). Without --force that is a stop; with it, the journaled discard returns the
		// tasks to the queue exactly as it does for a present workspace.
		if !force {
			return false, errors.New("missing fork workspace still owns canonical task authority — use --force to return its tasks to the queue")
		}
		if err := tasks.DiscardForkTaskStateLocked(repo, identity); err != nil {
			return false, fmt.Errorf("return the missing fork's canonical assignments: %w", err)
		}
	}
	if err := forkspace.RemoveRemainsLocked(repo, name, identity); err != nil {
		return false, err
	}
	if err := forkspace.RemoveGenerationIfMatchesLocked(repo, identity); err != nil {
		return false, err
	}
	return true, nil
}

// DestroyFork stops the fork's sibling services, then removes the fork itself. Teardown is driven
// by the fork's own compose file, so it must run BEFORE the workspace goes: DownServices otherwise
// finds no file and silently no-ops, which is how removed forks left containers running for days
// (measured: a fork's keycloak + postgres still up five days after `fork rm`, holding disk the whole
// time). Volumes go with them — a fork is disposable by definition.
//
// Unless force, a service with a writable bind can still write to the fork until it is gone, and
// the fork's own work was checked before its services stopped: so a teardown that failed keeps the
// fork, and so does work found in it once they stopped. The caller holds the fork's lifecycle lock.
// With force the removal goes ahead after the warnings, as the operator asked. pinned is the
// workspace's FileInfo from forkspace.Pin, which forkspace.Destroy requires to be the folder it moves.
func DestroyFork(rt runtime.Runtime, repo, name string, pinned os.FileInfo, force bool, exposedRoots ...string) error {
	if err := forkspace.RefuseImmutablePrimaryMutation(forkspace.Workspace(repo, name)); err != nil {
		return err
	}
	stopErr := stopForkServices(rt, repo, name, exposedRoots...)
	if !force {
		if stopErr != nil {
			return fmt.Errorf("fork %s was kept: co:op could not confirm its services stopped, so they may still write to it — fix what the warnings above name and run again, or delete it anyway with --force", name)
		}
		if err := ForkWorktreeClean(forkspace.Workspace(repo, name)); err != nil {
			return fmt.Errorf("fork %s was kept: it has work written while its services stopped (%w) — review it, or delete it anyway with --force", name, err)
		}
	}
	// The checkout's markers are what prove which approvals are its own, so they go before it.
	if err := box.RetireForkApprovals(context.Background(), repo, forkspace.Workspace(repo, name), exposedRoots...); err != nil {
		if !force {
			return fmt.Errorf("fork %s was kept: co:op could not retire its approvals (%w) — fix what this names and run the command again, or delete it anyway with --force", name, err)
		}
		ui.Warn("fork %s: some of its approvals could not be retired (%v); deleting it anyway", name, err)
	}
	return destroyForkWorkspace(rt, repo, name, pinned)
}

// The old volumes and covers must survive if teardown leaves a usable
// checkout behind. Capture the canonical path while it still exists.
func destroyForkWorkspace(rt runtime.Runtime, repo, name string, pinned os.FileInfo) error {
	// A missing workspace can leave an empty shell or link. Only a
	// confirmed workspace owns volumes. Never follow a replacement link.
	if pinned == nil {
		return forkspace.Destroy(repo, name, nil)
	}
	parent, err := box.ResolveRepo(repo)
	if err != nil {
		return err
	}
	ws := forkspace.Workspace(parent, name)
	if !forkspace.SamePinned(ws, pinned) {
		return errors.New("the fork changed before removal")
	}
	private := box.HasPrivateFolderRecord(ws)
	if !private && rt.Name != "" {
		// A checkout that has only run on older versions has no record.
		for _, dir := range []string{repo, ws} {
			if p, err := project.Load(dir); err == nil && len(p.Box.Private) > 0 {
				private = true
				break
			}
		}
	}
	if err := noteWhenSlow(deleteNoteAfter, "Deleting the files of fork "+name, func() error {
		return forkspace.Destroy(repo, name, pinned)
	}); err != nil {
		return err
	}
	if forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+name) != "" {
		ui.Note("Kept the branch review/%s: it is checked out or has commits the fork did not. Rename it before you make another fork %s: %s", name, name, renameReviewBranch(name))
	}
	if !private {
		return nil
	}
	if rt.Name != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := box.RemovePrivateVolumes(ctx, rt, ws); err != nil {
			ui.Note("fork %s: its box.private volumes were not all removed (%v). List them with: docker volume ls --filter label=coop=%s", name, err, box.LabelPrivateFolder)
		}
	}
	if err := box.RetirePrivateFolders(ws); err != nil {
		ui.Note("fork %s: could not retire its private folder list (%v)", name, err)
	}
	return nil
}

// deleteNoteAfter is how long a fork's deletion is silent. A large project takes several seconds.
const deleteNoteAfter = time.Second

// noteWhenSlow runs do, and prints note once if it still runs after wait. It never prints after do
// returned, so the note cannot follow the result.
func noteWhenSlow(wait time.Duration, note string, do func() error) error {
	done := make(chan error, 1)
	go func() { done <- do() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		ui.Note("%s", note)
		return <-done
	}
}

// teardownRuntime detects the container runtime before a fork's teardown. Fork commands start with
// none, and DestroyFork reads a zero runtime as "nothing to stop", so a removal that skipped this
// deleted the compose file its services need and left them running. With no runtime installed no
// services can exist, so that is no reason to keep the fork; any other detection failure keeps it,
// as a failed teardown does, unless force.
func (c *Control) teardownRuntime(name string, force bool) error {
	err := c.ensureRuntime()
	if err == nil || noRuntimeInstalled(c.cfg) {
		return nil
	}
	if force {
		ui.Warn("fork %s: co:op could not reach its container runtime (%v), so its services may still be running; deleting it anyway", name, err)
		return nil
	}
	return fmt.Errorf("fork %s was kept: stopping its services needs the container runtime (%v) — start it and run again, or delete it anyway with --force", name, err)
}

// noRuntimeInstalled reports that no container runtime could have run this fork's services: no
// COOP_RUNTIME and neither runtime Coop detects is on PATH.
func noRuntimeInstalled(cfg *config.Config) bool {
	if cfg != nil && cfg.RuntimeName != "" {
		return false
	}
	_, dockerErr := exec.LookPath("docker")
	_, appleErr := exec.LookPath("container")
	return dockerErr != nil && appleErr != nil
}

// stopForkServices stops the fork's services and returns what failed. Its warnings, when it has
// any, end with the blank line that separates them from the caller's next section.
func stopForkServices(rt runtime.Runtime, repo, name string, exposedRoots ...string) error {
	if rt.Name == "" {
		return nil
	}
	var failures []error
	ws := forkspace.Workspace(repo, name)
	err := box.DownServices(rt, ws, repo, true, io.Discard, io.Discard, exposedRoots...)
	// Validation protects starting services, not stopping them: a Compose file it refuses still
	// leaves the fork's containers to stop, by the label Coop gave them, as coop down does.
	if refused := (*box.ComposeRefused)(nil); errors.As(err, &refused) {
		err = stopForkServicesByLabel(rt, ws)
	}
	if err != nil {
		ui.Note("fork %s: project services did not stop cleanly (%v). Check the reported service error and review any remaining containers or volumes", name, err)
		failures = append(failures, err)
	}
	// A killed fork run's own services are scoped to this workspace, which no later sweep
	// reaches once it is gone.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := box.ReapOrphanServices(ctx, rt, ws); err != nil {
		ui.Note("fork %s: services its stopped runs left behind were not all removed (%v). Review any remaining containers or volumes", name, err)
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		ui.Note("")
	}
	return errors.Join(failures...)
}

// stopForkServicesByLabel removes the fork's service containers and volumes without running its
// Compose file. The containers go even when the runtime would not list the volumes.
func stopForkServicesByLabel(rt runtime.Runtime, ws string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	volumes, listErr := box.ServiceVolumes(rt, ws, io.Discard)
	return errors.Join(listErr, box.StopDevelopmentServices(ctx, rt, ws, volumes, io.Discard, io.Discard))
}

// InvalidForkName refuses a name forkspace would not accept. command is the refused command's path.
func InvalidForkName(name, command string) *ui.UsageError {
	cause := "Use letters, digits, '.', '_' and '-'.\nA name cannot start with '.' or '-', contain '..', or end with '.' or '.lock'."
	if forkspace.Reserved(name) {
		cause = "A fork cannot take the name of a fork command."
	}
	return &ui.UsageError{
		Headline: fmt.Sprintf("Invalid fork name %q for %q", name, command),
		Cause:    cause,
		Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
	}
}

// NoSuchFork refuses a fork name with no fork behind it, the same way for every fork command: what
// is missing, how to create it, and how to list the forks that exist. The name already passed
// forkspace.ValidExistingName, so it is plain text. It is rejected input (exit 2), and a launch that
// only reuses a fork (an editor session) sets its own exit code.
func NoSuchFork(name string) *ui.UsageError {
	return &ui.UsageError{
		Headline: fmt.Sprintf("No fork named %q", name),
		Rows: [][2]string{
			{"Create it:", "coop fork " + name + " <target|preset>"},
			{"Forks:", "coop fork ls"},
		},
	}
}

// ForkWorkspace is the lookup of every command that acts on one fork by name: it returns the fork's
// folder, or the refusal to show before any Git command runs in it. A folder that is missing or holds
// only empty folders (forkspace.WorkspaceGone) is no fork, unless the fork's generation record stays
// (forkspace.PartlyRemoved): then its removal stopped partway, and the refusal names coop fork rm, as
// coop fork ls does. Both refusals are rejected input (exit 2).
func ForkWorkspace(repo, name string) (string, *ui.UsageError) {
	ws := forkspace.Workspace(repo, name)
	switch {
	case forkspace.CreationUnfinished(repo, name):
		return "", UnfinishedFork(repo, name)
	case pathExists(ws) && !forkspace.WorkspaceGone(repo, name):
		return ws, nil
	case forkspace.PartlyRemoved(repo, name):
		return "", partlyRemovedFork(name)
	}
	return "", NoSuchFork(name)
}

// UnfinishedFork refuses fork name, whose folder is not a whole fork yet. While its creation runs, that
// command holds the lifecycle lock, and the only way on is to wait. Once nothing holds it, the
// creation was stopped. Nothing there is repaired or deleted by itself, since a person may have worked
// in it. The caller does not hold the lock.
func UnfinishedFork(repo, name string) *ui.UsageError {
	unlock, free := forkspace.TryLockState(repo, name)
	if !free {
		return ui.CommandFailed("Fork "+name+" is still being made", "Another co:op command is working on it.",
			[2]string{"", "Wait for that command to finish, then try again."})
	}
	unlock()
	return ui.CommandFailed("Fork "+name+" was never finished being made", "Its creation was interrupted.",
		[2]string{"Delete it, then create it again:", "coop fork rm " + name})
}

// partlyRemovedFork refuses fork name, whose removal stopped partway, with the command that finishes it.
func partlyRemovedFork(name string) *ui.UsageError {
	return &ui.UsageError{
		Headline: "Fork " + name + " was only partly removed",
		Rows:     [][2]string{{"Finish removing it:", "coop fork rm " + name}},
	}
}

// oneForkName returns the single fork name from the positionals, refusing anything else by the
// shared rule (ui.ExtraArgument): a second name, since acting on only one and printing success is a
// data-loss footgun (`fork rm a b` looks like it removed both), and a word starting with "-", which
// is an option this verb does not have, never a name. usage is the verb's help page syntax line.
// Zero positionals returns "" so callers can apply their own "name required" usage error.
func oneForkName(verb, usage string, pos []string) (string, error) {
	for i, arg := range pos {
		if i > 0 || strings.HasPrefix(arg, "-") {
			return "", ui.ExtraArgument(arg, "coop fork "+verb, usage, nil)
		}
	}
	if len(pos) == 0 {
		return "", nil
	}
	return pos[0], nil
}

// ForkRmSafe is the guard for `rm`: never silently drop an agent's work. Its sentence is also part of
// --fresh's refusals; `coop fork rm` itself draws the guard as rmGuardRefusal.
func ForkRmSafe(unmerged, dirty, force bool) error {
	if force {
		return nil
	}
	if dirty {
		return errors.New("fork has uncommitted changes — use --force to discard")
	}
	if unmerged {
		return errors.New("fork has unmerged commits — merge it first, or use --force")
	}
	return nil
}

// rmGuardRefusal is ForkRmSafe's refusal for `coop fork rm`: what deleting the fork would discard,
// and the ways forward. name passed forkspace.ValidExistingName, so it is plain text.
func rmGuardRefusal(repo, name string, unmerged, dirty bool) error {
	anyway := [2]string{"Delete it anyway:", "coop fork rm " + name + " --force"}
	mergeIt := [2]string{"Merge it:", "coop fork merge " + name}
	if forkNeedsRebase(repo, name) {
		mergeIt = [2]string{"Rebase and review it:", "coop fork " + name + " --loop"}
	}
	switch {
	case dirty && unmerged:
		return ui.CommandFailed(fmt.Sprintf("Fork %q has uncommitted changes and unmerged commits", name),
			"Deleting it would discard both.", [2]string{"Review it:", "coop fork review " + name}, anyway)
	case dirty:
		return ui.CommandFailed(fmt.Sprintf("Fork %q has uncommitted changes", name),
			"Deleting it would discard them.", [2]string{"Review it:", "coop fork review " + name}, anyway)
	default:
		cause := "Deleting it would discard them."
		// A merge takes the fork's own branch alone, so it is no way on for commits held elsewhere.
		if _, work, err := forkWork(repo, forkspace.Workspace(repo, name)); err == nil && len(work) > 0 {
			cause = "Deleting it would discard what is in " + ui.List(work, "and") + "."
			mergeIt = [2]string{"Open it:", "coop fork open " + name}
		}
		return ui.CommandFailed(fmt.Sprintf("Fork %q has unmerged commits", name), cause, mergeIt, anyway)
	}
}

// taskStateRefusal is the task-state guard for `coop fork rm`: it names what this fork actually
// holds, read from the same summary the --force preview shows, and offers only the ways out that
// apply. Unmerged commits were refused before this, so merge is offered only for a reviewed change.
func taskStateRefusal(name string, needsRebase bool, s tasks.ForkTaskStateSummary) error {
	var held []string
	// A task whose folder was deleted since the fork took it, and maybe made again, is not returned
	// to the queue: the fork can no longer work it, and deleting the fork only ends the assignment.
	returned := slices.DeleteFunc(slices.Clone(s.AssignedTasks), func(id string) bool { return slices.Contains(s.DeletedTasks, id) })
	if len(returned) > 0 {
		held = append(held, ui.Count(len(returned), "assigned task")+": "+listTaskIDs(returned))
	}
	if n := len(s.DeletedTasks); n == 1 {
		held = append(held, "1 assigned task whose folder was deleted: "+listTaskIDs(s.DeletedTasks))
	} else if n > 1 {
		held = append(held, fmt.Sprintf("%d assigned tasks whose folders were deleted: %s", n, listTaskIDs(s.DeletedTasks)))
	}
	if s.Candidate {
		held = append(held, "a reviewed change waiting to merge")
	}
	if proposed := s.PreparedProposals + s.PendingProposals; proposed > 0 {
		held = append(held, ui.Count(proposed, "proposed task")+" not yet added to the project")
	}
	if s.ImportedReceipts > 0 {
		held = append(held, "a record of "+ui.Count(s.ImportedReceipts, "task")+" it added to the project")
	}
	if s.DiscardPending {
		held = append(held, "an earlier forced delete that stopped partway")
	}
	headline, cause := fmt.Sprintf("Fork %q still has %s", name, held[0]), ""
	if len(held) > 1 {
		headline = fmt.Sprintf("Fork %q still has task work", name)
		lines := make([]string, len(held))
		for i, h := range held {
			lines[i] = strings.ToUpper(h[:1]) + h[1:] + "."
		}
		cause = strings.Join(lines, "\n")
	}
	var rows [][2]string
	switch {
	case s.Candidate && needsRebase:
		rows = append(rows, [2]string{"Rebase and review it:", "coop fork " + name + " --loop"})
	case s.Candidate:
		rows = append(rows, [2]string{"Merge it:", "coop fork merge " + name})
	case len(returned) > 0 || len(s.DeletedTasks) == 0 && s.PreparedProposals+s.PendingProposals > 0:
		rows = append(rows, [2]string{"Finish it:", "coop fork " + name + " --loop"})
	}
	force := "coop fork rm " + name + " --force"
	switch {
	case len(returned) == 1:
		rows = append(rows, [2]string{"Return the task and delete it:", force})
	case len(returned) > 1:
		rows = append(rows, [2]string{"Return the tasks and delete it:", force})
	case len(s.DeletedTasks) == 1:
		rows = append(rows, [2]string{"End the assignment and delete it:", force})
	case len(s.DeletedTasks) > 1:
		rows = append(rows, [2]string{"End the assignments and delete it:", force})
	case s.DiscardPending && len(held) == 1:
		rows = append(rows, [2]string{"Finish deleting it:", force})
	default:
		rows = append(rows, [2]string{"Delete it anyway:", force})
	}
	return ui.CommandFailed(headline, cause, rows...)
}

// listTaskIDs names up to three tasks, then counts the rest, so a refusal stays one line.
func listTaskIDs(ids []string) string {
	if len(ids) <= 3 {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:3], ", ") + fmt.Sprintf(" and %d more", len(ids)-3)
}

// forkNeedsRebase says whether the fork's last merge, or a gated review, left an open request for its
// loop to rebase the reviewed commits and review them again (a conflict, or a change that would land
// changed). Its merge
// refuses until then, so a refusal that names merge as the way on sends the person in a circle. An
// isolated fork's record is no such request (no agent may rebase it), and one the merge alone can
// explain (a skipped task commit, a merge commit) leaves merge as the way on.
func forkNeedsRebase(repo, name string) bool {
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		return false
	}
	rebase, requested, err := tasks.ReadForkCandidateRebase(repo, identity)
	return err == nil && requested && (rebase.Cause == tasks.RebaseCauseConflict || rebase.Cause == tasks.RebaseCauseChanged || rebase.Cause == tasks.RebaseCauseReviewConflict)
}

// ForkCancelled turns a declined confirmation into the plain sentence a person expects, and refuses
// a gate nothing could answer (a pipe with no --yes) in the shared block, pointing at command's
// page. It is emitted only BEFORE any mutation, so it can truthfully say what was kept. The caller
// exits ui.DeclineExit(err).
func ForkCancelled(err error, command, kept string) error {
	if errors.Is(err, ui.ErrCancelled) {
		ui.Note("")
		ui.Note("Cancelled. %s", kept)
		return ui.Reported(err)
	}
	if errors.Is(err, ui.ErrNeedsConfirmation) {
		return ui.ConfirmationRequired(command)
	}
	return err
}

// destroyGate is ui.DestroyGate, answered by askDelete when a test set it.
func (c *Control) destroyGate(what string, yes bool) error {
	if c.askDelete == nil {
		return ui.DestroyGate(what, yes)
	}
	return ui.DestroyGate(what, yes, c.askDelete)
}

// ForkDestroyPreview is what a deletion will actually do, grouped the way a person decides:
// what Coop is about to DO, what is gone for good, and what survives. Only present consequences
// appear — a group with nothing in it is omitted, never rendered as an empty promise.
type ForkDestroyPreview struct {
	Will    []string // actions Coop takes, in the order it takes them
	Deleted []string // unrecoverable losses
	Kept    []string // what the deletion deliberately leaves behind
}

// ForkDestroyDescription builds that preview from the snapshot taken BEFORE the confirmation, so
// the question a person answers describes the exact state they were shown.
func ForkDestroyDescription(needsStop, dirty, unmerged bool, summary tasks.ForkTaskStateSummary) ForkDestroyPreview {
	var p ForkDestroyPreview
	if needsStop {
		p.Will = append(p.Will, "Stop its running worker.")
	}
	if returned := summary.Assignments - len(summary.DeletedTasks); returned > 0 {
		p.Will = append(p.Will, fmt.Sprintf("Return %s to the project queue.", ui.Count(returned, "assigned task")))
	}
	if deleted := len(summary.DeletedTasks); deleted == 1 {
		p.Will = append(p.Will, "End its assignment of a task whose folder was deleted, and leave any new folder of that task as it is.")
	} else if deleted > 1 {
		p.Will = append(p.Will, fmt.Sprintf("End its assignments of %d tasks whose folders were deleted, and leave any new folders of those tasks as they are.", deleted))
	}
	switch {
	case dirty && unmerged:
		p.Deleted = append(p.Deleted, "Uncommitted changes and unmerged commits.")
	case dirty:
		p.Deleted = append(p.Deleted, "Uncommitted changes.")
	case unmerged:
		p.Deleted = append(p.Deleted, "Unmerged commits.")
	}
	// The workspace is never the whole loss: a fork owns its own service containers and volumes,
	// and removing it removes their stored data too.
	p.Deleted = append(p.Deleted, "Service containers, Docker volumes, and their stored data.")
	if summary.Candidate {
		p.Deleted = append(p.Deleted, "1 reviewed set of changes waiting to merge.")
	}
	if pending := summary.PreparedProposals + summary.PendingProposals; pending > 0 {
		p.Deleted = append(p.Deleted, fmt.Sprintf("%s not yet added to the project.", ui.Count(pending, "proposed task")))
	}
	if summary.ImportedReceipts > 0 {
		p.Kept = append(p.Kept, fmt.Sprintf("%s already added to the project.", ui.Count(summary.ImportedReceipts, "task")))
	}
	return p
}

// PrintForkDestroyPreview shows the blast radius above the question, so the answer is informed:
// the fork and its exact folder, then what happens, what is lost, and what is kept.
func PrintForkDestroyPreview(heading, path string, p ForkDestroyPreview) {
	ui.Note("%s", heading)
	ui.Note("")
	ui.Note("  %s", path)
	group := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		ui.Note("")
		ui.Note("%s", title)
		for _, item := range items {
			ui.Note("  - %s", item)
		}
	}
	group("co:op will:", p.Will)
	group("Will be permanently deleted:", p.Deleted)
	group("Will be kept:", p.Kept)
	ui.Note("")
}

// ForkUnmerged reports whether the fork holds commits the parent repo's HEAD does not: its checked
// out commit is NOT yet an ancestor of it (unknown-to-parent counts as unmerged, which is the safe
// side), or another branch, a stash or a submodule holds some (otherWork).
func ForkUnmerged(repo, ws string) bool {
	merged, work, err := forkWork(repo, ws)
	return err != nil || !merged || len(work) > 0
}

// forkWork reports whether the parent has the work of the fork's checked out commit, and when it
// does, what else the fork holds (otherWork).
func forkWork(repo, ws string) (merged bool, work []string, err error) {
	identity, present, err := forkspace.ReadGeneration(repo, filepath.Base(ws))
	if err != nil {
		return false, nil, err
	}
	isolated := false
	if present {
		if isolated, err = forkspace.IsolatedGeneration(repo, identity); err != nil {
			return false, nil, err
		}
	}
	sha, err := observed(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || sha == "" {
		return false, nil, err
	}
	if isolated && !isolatedSourcePublished(repo, ws, identity) || !isolated && !parentHas(repo, sha) {
		return false, nil, nil
	}
	work, err = otherWork(repo, ws, sha)
	return true, work, err
}

func (c *Control) ForkRm(args []string) (int, error) {
	const usage = "coop fork rm <name> [<options>]"
	force, gone, yes := false, false, false
	var pos []string
	for _, x := range args {
		switch x {
		case "--force", "-f":
			force = true
		case "--gone":
			gone = true
		case "--yes", "-y":
			yes = true
		default:
			if strings.HasPrefix(x, "-") {
				return 2, ui.UnknownOptionAmong(x, "coop fork rm", []string{"--force", "-f", "--gone", "--yes", "-y"})
			}
			pos = append(pos, x)
		}
	}
	if gone {
		if force {
			return 2, ui.ConflictingOptions("--gone", "--force", "coop fork rm")
		}
		if len(pos) > 0 {
			return 2, ui.UnexpectedArgument(pos[0], "coop fork rm", "coop fork rm --gone [--yes]")
		}
		return c.removeGoneRecords(yes)
	}
	name, err := oneForkName("rm", usage, pos)
	if err != nil {
		return 2, err
	}
	if name == "" {
		return 2, ui.MissingArgument("fork name", "coop fork rm", usage)
	}
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork rm")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if err := CheckWorkerStateFormat(repo, name); err != nil {
		return 1, err
	}
	ws := forkspace.Workspace(repo, name)
	if err := forkspace.RefuseImmutablePrimaryMutation(ws); err != nil {
		return 1, err
	}
	if forkspace.WorkspaceGone(repo, name) {
		return c.removeForkRemains(repo, name, force, yes)
	}
	handle, originalWS, err := forkspace.Pin(ws)
	if err != nil {
		return -1, fmt.Errorf("open fork %s before removal: %w", name, err)
	}
	defer handle.Close()
	// This early check avoids offering a destructive prompt for a known session-owned fork.
	// It is advisory only: the final check under LockState is the deletion authority. A tree left
	// in the staging folder under this name is not checked: it is the fork's own, which rm removes.
	if err := forkspace.RequireNoNameReservation(repo, name); err != nil {
		return 1, err
	}
	// A running loop has the worktree bind-mounted RW; deleting it would orphan the worker +
	// container and strand the pidfile. Refuse (like merge/prune do) — or with --force, stop the
	// loop first so its container is reaped before the worktree goes.
	needsStop := forkspace.NeedsStop(repo, name)
	if needsStop && !force {
		return 1, fmt.Errorf("fork %q is running or awaiting cleanup — stop it first: coop fork stop %s (or use --force)", name, name)
	}
	if err := refuseForkBoxes(repo, name, needsStop); err != nil {
		return 1, err
	}
	initialUnmerged, initialDirty := ForkUnmerged(repo, ws), ForkWorktreeClean(ws) != nil
	if err := ForkRmSafe(initialUnmerged, initialDirty, force); err != nil {
		return 1, rmGuardRefusal(repo, name, initialUnmerged, initialDirty)
	}
	initialIdentity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, err
	}
	var initialTaskState tasks.ForkTaskStateSummary
	if hasGeneration {
		initialTaskState, err = tasks.ReadForkTaskStateSummary(repo, initialIdentity)
		if err != nil {
			return 1, err
		}
		if initialTaskState.Active() && !force {
			return 1, taskStateRefusal(name, forkNeedsRebase(repo, name), initialTaskState)
		}
	}
	// Confirm the (unrecoverable) delete — default-No at a TTY, refuse piped without --yes. Distinct
	// from --force above, which overrides the unmerged/dirty guard, not this prompt.
	PrintForkDestroyPreview(fmt.Sprintf("Delete fork %q", name), ws,
		ForkDestroyDescription(needsStop, initialDirty, initialUnmerged, initialTaskState))
	if err := c.destroyGate("Delete this fork", yes); err != nil {
		return ui.DeclineExit(err), ForkCancelled(err, "coop fork rm", "The fork was kept.")
	}
	// One blank line closes every section, so the result below needs none of its own: the preview
	// closed with one, an answered question gets one here (--yes asked nothing), and a forced stop's
	// lines get one after them.
	if !yes {
		ui.Note("")
	}
	if needsStop {
		if code, err := c.StopBeforeDestroy(name); err != nil {
			return code, err
		}
		ui.Note("")
	}
	if err := c.teardownRuntime(name, force); err != nil {
		return 1, err
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return -1, fmt.Errorf("lock fork %s state: %w", name, err)
	}
	defer unlock()
	// State may change while the confirmation prompt is open. Re-check under the same lock used by
	// detached startup so a newly-starting worker cannot lose its workspace underneath it.
	if !pathExists(ws) {
		return 1, fmt.Errorf("fork %q changed while awaiting confirmation — it no longer exists", name)
	}
	if err := forkspace.RefuseImmutablePrimaryMutation(ws); err != nil {
		return 1, err
	}
	if !forkspace.SamePinned(ws, originalWS) {
		return 1, fmt.Errorf("fork %q was replaced while awaiting confirmation", name)
	}
	if forkspace.NeedsStop(repo, name) {
		return 1, fmt.Errorf("fork %q started while awaiting confirmation — stop it first: coop fork stop %s", name, name)
	}
	currentUnmerged, currentDirty := ForkUnmerged(repo, ws), ForkWorktreeClean(ws) != nil
	if currentUnmerged != initialUnmerged || currentDirty != initialDirty {
		return 1, fmt.Errorf("fork %q Git work changed while awaiting confirmation — retry to review the new deletion impact", name)
	}
	if err := ForkRmSafe(currentUnmerged, currentDirty, force); err != nil {
		return 1, fmt.Errorf("fork %q changed while awaiting confirmation: %w", name, err)
	}
	if _, err := forkspace.PurgeStagedDiscards(repo, name); err != nil {
		return 1, err
	}
	if err := forkspace.RequireForkNameAvailable(repo, name); err != nil {
		return 1, err
	}
	if err := refuseForkBoxes(repo, name, false); err != nil {
		return 1, err
	}
	identity, hasGenerationNow, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, err
	}
	if hasGenerationNow != hasGeneration || hasGenerationNow && identity != initialIdentity {
		return 1, fmt.Errorf("fork %q generation changed while awaiting confirmation", name)
	}
	if hasGenerationNow {
		if pendingLand, err := ForkHasPendingLand(repo, identity); err != nil {
			return 1, err
		} else if pendingLand {
			return 1, fmt.Errorf("fork %q has an interrupted land journal — rerun 'coop fork merge %s' before removal", name, name)
		}
		currentTaskState, err := tasks.ReadForkTaskStateSummary(repo, identity)
		if err != nil {
			return 1, err
		}
		if currentTaskState.Fingerprint != initialTaskState.Fingerprint {
			return 1, fmt.Errorf("fork %q task authority changed while awaiting confirmation — retry to review the new deletion impact", name)
		}
		if currentTaskState.Active() && !force {
			return 1, fmt.Errorf("fork %q took on task work while awaiting confirmation — retry to review the new deletion impact", name)
		}
		if currentTaskState.Active() {
			if err := tasks.DiscardForkTaskStateLocked(repo, identity); err != nil {
				return 1, fmt.Errorf("return fork %s canonical assignments before removal: %w", name, err)
			}
		}
	}
	if err := DestroyFork(c.rt, repo, name, originalWS, force, box.ConfigExposureRoots(c.cfg)...); err != nil {
		if forkspace.WorkspaceGone(repo, name) {
			refusal := partlyRemovedFork(name)
			refusal.Cause, refusal.ExitCode = err.Error(), 1 // what stopped the removal, as ui.CommandFailed
			return 1, refusal
		}
		return 1, err
	}
	if hasGenerationNow {
		if err := forkspace.RemoveGenerationIfMatchesLocked(repo, identity); err != nil {
			return -1, fmt.Errorf("remove fork %s generation: %w", name, err)
		}
	}
	forkspace.RemoveLockLocked(repo, name)
	ui.OK("Deleted fork %s", name)
	return 0, nil
}

// removeForkRemains is coop fork rm for a fork whose folder is gone or is a shell of empty folders
// (forkspace.WorkspaceGone), as a removal that stopped partway leaves it: it removes the shell and
// every record of the fork, its generation included, or refuses and names what keeps them.
func (c *Control) removeForkRemains(repo, name string, force, yes bool) (int, error) {
	identity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, fmt.Errorf("read missing fork %q generation state: %w", name, err)
	}
	if !hasGeneration && !forkspace.HasRemains(repo, name) {
		return 2, NoSuchFork(name)
	}
	needsStop := forkspace.NeedsStop(repo, name)
	if needsStop && !force {
		return 1, fmt.Errorf("fork %q is running or awaiting cleanup — stop it first: coop fork stop %s (or use --force)", name, name)
	}
	if err := refuseForkBoxes(repo, name, needsStop); err != nil {
		return 1, err
	}
	if err := c.destroyGate("Remove orphaned fork state "+name, yes); err != nil {
		return ui.DeclineExit(err), ForkCancelled(err, "coop fork rm", "Its state was kept.")
	}
	if !yes {
		ui.Note("") // an answered question is a section of its own; --yes asked nothing
	}
	if needsStop {
		if code, err := c.StopBeforeDestroy(name); err != nil {
			return code, err
		}
		ui.Note("")
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return -1, err
	}
	defer unlock()
	current, stillBound, err := forkspace.ReadGeneration(repo, name)
	if err != nil || stillBound != hasGeneration || current != identity || !forkspace.WorkspaceGone(repo, name) {
		return 1, errors.Join(err, fmt.Errorf("orphaned fork %q changed while awaiting confirmation", name))
	}
	if forkspace.NeedsStop(repo, name) {
		return 1, fmt.Errorf("fork %q started while awaiting confirmation — stop it first: coop fork stop %s", name, name)
	}
	if err := refuseForkBoxes(repo, name, false); err != nil {
		return 1, err
	}
	if hasGeneration {
		// A merge interrupted before the folder went can only be ended here: merge needs the folder.
		if err := endGoneForkLandLocked(repo, name, identity); err != nil {
			return 1, fmt.Errorf("end the interrupted merge of fork %q: %w", name, err)
		}
		recovered, err := RecoverOrphanedGenerationLocked(repo, name, force)
		if err != nil {
			return 1, fmt.Errorf("recover missing fork %q: %w", name, err)
		}
		if !recovered {
			return 2, NoSuchFork(name)
		}
	} else if err := forkspace.RemoveRemainsLocked(repo, name, forkspace.Identity{}); err != nil {
		return 1, fmt.Errorf("remove what is left of fork %q: %w", name, err)
	}
	forkspace.RemoveLockLocked(repo, name)
	ui.OK("Removed leftover state for fork %s", name)
	return 0, nil
}

// refuseForkBoxes refuses to remove fork name while Coop has a box of it on record: one bound to the
// fork, of any generation, or one whose folder is the fork's. Such a box can write into the folder
// while it goes. The refusal names each box with the command that stops it. stopping says the
// removal stops the fork's loop first (rm --force), which ends the loop's own boxes.
func refuseForkBoxes(repo, name string, stopping bool) error {
	observations, problems := forkspace.Executions(repo)
	if len(problems) > 0 {
		return fmt.Errorf("fork %q: co:op could not read its record of running boxes: %w", name, errors.Join(problems...))
	}
	ws := forkspace.Workspace(repo, name)
	var boxes []forkspace.ExecutionObservation
	for _, observation := range observations {
		record := observation.Record
		if (record.Fork == nil || record.Fork.Name != name) && filepath.Clean(record.Workspace) != ws ||
			stopping && record.Kind == forkspace.ExecutionForkLoop {
			continue
		}
		boxes = append(boxes, observation)
	}
	if len(boxes) == 0 {
		return nil
	}
	headline, cause := "Fork "+name+" has a stopped box left to clean up", "co:op deletes a fork only once its boxes are gone."
	switch {
	case slices.ContainsFunc(boxes, func(o forkspace.ExecutionObservation) bool { return o.Running }):
		headline, cause = "Fork "+name+" is still running", "Its agent has a box open, and deleting the fork would remove the files under it."
	case slices.ContainsFunc(boxes, func(o forkspace.ExecutionObservation) bool { return !o.Stale }):
		headline, cause = "co:op cannot tell whether fork "+name+" is still running", "It has a box co:op cannot check."
	}
	rows := make([][2]string, len(boxes))
	for i, observation := range boxes {
		label := ui.Continuation
		switch {
		case i == 0 && len(boxes) == 1:
			label = "Stop it:"
		case i == 0:
			label = "Stop them:"
		}
		rows[i] = [2]string{label, "coop stop " + forkspace.ShortExecutionID(observation.Record.ID, observations)}
	}
	return ui.CommandFailed(headline, cause, rows...)
}

// ForkPath prints a fork's filesystem path (for `cd "$(coop fork path <name>)"` and the
// like). It's the plumbing companion to `coop fork open`, which opens it in your editor.
func (c *Control) ForkPath(args []string) (int, error) {
	const usage = "coop fork path <name>"
	name, err := oneForkName("path", usage, args)
	if err != nil {
		return 2, err
	}
	if name == "" {
		return 2, ui.MissingArgument("fork name", "coop fork path", usage)
	}
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork path")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	ws, refusal := ForkWorkspace(repo, name)
	if refusal != nil {
		return 2, refusal
	}
	fmt.Println(ws)
	return 0, nil
}

// ForkOpenEditor opens a fork in your editor (see resolveEditor for how it's chosen) so
// you can work in or eyeball it on the host. Opening is a host-side action, so it
// doesn't need the box image built.
func (c *Control) ForkOpenEditor(args []string) (int, error) {
	const usage = "coop fork open <name>"
	name, err := oneForkName("open", usage, args)
	if err != nil {
		return 2, err
	}
	if name == "" {
		return 2, ui.MissingArgument("fork name", "coop fork open", usage)
	}
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork open")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	ws, refusal := ForkWorkspace(repo, name)
	if refusal != nil {
		return 2, refusal
	}
	if _, isolated, err := isolatedForkIdentity(repo, name); err != nil {
		return 1, err
	} else if isolated {
		ui.Note("This is the agent's own workspace. Opening it on your computer can run code from its Git and editor settings.")
		ui.Note("To read the committed files in a private copy instead, run coop fork review %s --open.", name)
	}
	return c.openInEditor(ws, name)
}
