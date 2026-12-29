package tasks

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
)

// A box session — an editor's `coop acp` box or an interactive `coop <agent>` box — has no task
// assigned to it: its agent picks its own work and claims it through the box's task tools
// (internal/taskmcp). These are the host-side moves those tools make. They hold the same task
// authority as the host CLI but take over less, since the box is the less trusted party: a session
// replaces only a claim that is its own or whose process provably stopped.

var errTaskChangedBeforeClaim = errors.New("task changed before it could be claimed")

// SessionClaimActor is the identity a session's claims bind to: the host process serving the
// session, so a claim ends with it — the queue then shows its owner process stopped, and the loop's
// pre-flight releases it. An unreadable identity is an error, never a claim bound to nothing,
// which would read as a person's claim that only a person releases.
func SessionClaimActor(label string, pid int) (ClaimActor, error) {
	actor := ClaimActor{Label: claimActorLabel(label), PID: pid}
	if pid > 1 {
		actor.StartToken = processidentity.StartToken(pid)
	}
	if !actor.Bound() {
		return ClaimActor{}, fmt.Errorf("cannot read the identity of process %d, which this session's task claims would bind to", pid)
	}
	return actor, nil
}

// Bound reports whether the actor names a process whose identity Coop can check later.
func (a ClaimActor) Bound() bool { return a.PID > 1 && processidentity.Stable(a.StartToken) }

// Gone reports whether the actor's process provably no longer runs, by the rule that lets go of a
// stopped claim (ownerProcessLive): a process this kernel cannot check is never gone.
func (a ClaimActor) Gone() bool {
	return processidentity.Inspect(a.PID, a.StartToken).ProvesGone()
}

// AdoptSessionClaims moves the claims of a stopped session process to the process that serves its
// work now: an editor restarted, and its new `coop acp` supervisor reloaded a thread the old one
// served. A claim cannot name its editor thread, so without this the thread's tasks read as stopped
// until its agent claims each again, and meanwhile another agent's plain claim or the loop's
// pre-flight takes them. For the same reason it moves every in-progress claim that names from,
// whichever of from's threads made it: the ones pre-flight would release (ReleaseGoneOwners). Only
// the process changes on a record: who claimed, when, and the mark a forced claim left stay. It
// moves them only once from is provably gone, so a live claim still changes hands only by a
// person's --force, and it leaves a task somebody holds a lease on, as ClaimSessionTask refuses
// one. It lists such a task in leased, not as a failure: that is the one skip worth trying again
// (RetryLeasedClaims). Each adopted task's log.md gets a note of the move (adoptedClaimNote). The
// queues sit in top, the workspace a box mounts, and are read as the box's own task tools read them
// (ReadOpenTaskTreeBelow): the box writes the project's queue list and can swap a folder for a link,
// and a queue reached through one is refused, never followed into another project. Returns the
// adopted ids in ReadTaskTree order; a queue or task that fails is reported and the rest are still
// adopted.
func AdoptSessionClaims(top string, roots []string, from, to ClaimActor) (adopted []string, leased []LeasedClaim, err error) {
	if ok, err := adoptsBetween(from, to); !ok {
		return nil, nil, err
	}
	var failed error
	for _, root := range roots {
		items, err := ReadOpenTaskTreeBelow(top, root)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		for _, t := range items {
			moved, held, err := adoptListedClaim(root, t, from, to)
			failed = errors.Join(failed, err)
			if moved {
				adopted = append(adopted, t.ID)
			}
			if held {
				leased = append(leased, LeasedClaim{Root: root, ID: t.ID})
			}
		}
	}
	return adopted, leased, failed
}

// LeasedClaim is a claim AdoptSessionClaims left only because somebody held a lease on its task,
// in the queue at Root. A lease tied to the stopped process, a `coop tasks lease` holder bound to
// its claim, ends a moment after that process does (leaseHoldPoll), so the claim is often free to
// move soon after.
type LeasedClaim struct{ Root, ID string }

// RetryLeasedClaims makes AdoptSessionClaims's decision again for only the claims it left for a
// held lease, reading each task by its id alone (FindTaskByID), so a retry reads no whole queue.
// still lists the ones a lease still holds back. One that no longer names from, a task no longer in
// progress or gone, and one that fails drop out: like every other skip, they are not tried again.
func RetryLeasedClaims(top string, leased []LeasedClaim, from, to ClaimActor) (adopted []string, still []LeasedClaim, err error) {
	if ok, err := adoptsBetween(from, to); !ok {
		return nil, nil, err
	}
	var failed error
	for _, claim := range leased {
		t, ok, err := FindTaskByID(top, claim.Root, claim.ID)
		if err != nil || !ok {
			failed = errors.Join(failed, err)
			continue
		}
		moved, held, err := adoptListedClaim(claim.Root, t, from, to)
		failed = errors.Join(failed, err)
		if moved {
			adopted = append(adopted, t.ID)
		}
		if held {
			still = append(still, claim)
		}
	}
	return adopted, still, failed
}

// adoptsBetween reports whether from's claims can move to to: both identities must be ones Coop
// can check, and a process adopts nothing from itself.
func adoptsBetween(from, to ClaimActor) (bool, error) {
	if !from.Bound() || !to.Bound() {
		return false, errors.New("adopting a session's claims needs the identity of both processes")
	}
	return from.PID != to.PID || !processidentity.Same(from.StartToken, to.StartToken), nil
}

// adoptListedClaim adopts the claim on t, a task just read from root, if it names from, and notes
// the move in its log.md. leased reports that a held lease was all that kept it.
func adoptListedClaim(root string, t Item, from, to ClaimActor) (adopted, leased bool, err error) {
	if t.State != StateInProgress {
		return false, false, nil
	}
	// A cheap filter: adoptSessionClaim decides again under the locks. A record that cannot be read
	// is not provably from's, so it stays.
	record, owned, err := readTaskOwnerRecordOf(root, t)
	if err == nil && !owned {
		record, owned, err = readReleasedClaim(root, t)
	}
	if err != nil || !owned || !sameClaimant(record, from) {
		return false, false, nil
	}
	previous, adopted, err := adoptSessionClaim(root, t.ID, from, to)
	if errors.Is(err, ErrTaskLeased) {
		return false, true, nil
	}
	if err != nil {
		err = fmt.Errorf("adopt the claim on %s: %w", t.ID, err)
	}
	if adopted {
		// Best effort, as pre-flight's note on a claim it released: the claim has moved, and a log
		// line that cannot be written is no reason to report that it did not.
		appendTaskLog(t.Dir, adoptedClaimNote(previous, to))
	}
	return adopted, false, err
}

// claimFollowedRestart opens the log.md note an adopted claim leaves (coopLogNotes).
const claimFollowedRestart = "The editor session restarted, so the claim by "

// adoptedClaimNote says in a task's log.md that its claim changed process and why: the board shows
// only the new PID, and nothing else records that the old one ever held the task.
func adoptedClaimNote(previous TaskOwnerRecord, to ClaimActor) string {
	return fmt.Sprintf("%s%s moved from its old process (PID %d) to its new one (PID %d)",
		claimFollowedRestart, claimHolder(previous, false), previous.ActorPID, to.PID)
}

// adoptSessionClaim rewrites one claim's process under the locks a session's own claim takes
// (lockLeaseThenOwner), re-reading the record and re-inspecting its process there, so a claim
// released, taken over or revived in between stays as it is. A leased task is refused: its holder
// works it, and tasks_claim would not get it either. A fork assignment and a person's claim name no
// process, so neither matches from. A task a forced claim took from to stays where that claim put
// it: to gets it back only by claiming it. previous is the claim as it was before it moved.
func adoptSessionClaim(root, id string, from, to ClaimActor) (previous TaskOwnerRecord, adopted bool, err error) {
	lock, unlock, err := lockLeaseThenOwner(root, id)
	if err != nil {
		return TaskOwnerRecord{}, false, err
	}
	// A claim made on an earlier folder of the task stays as it is: only a new claim names this one.
	record, ok, earlier, err := lock.readClaim()
	if err == nil && !ok {
		var t Item
		if t, ok, err = CurrentTask(root, id); err == nil && ok && t.State == StateInProgress {
			record, ok, err = readReleasedClaim(root, t)
		}
	}
	if err != nil || !ok || earlier {
		return TaskOwnerRecord{}, false, unlock(err)
	}
	if record.Kind != TaskOwnerHuman || !sameClaimant(record, from) || ownerProcessLive(record) || takenFrom(record, to) {
		return TaskOwnerRecord{}, false, unlock(nil)
	}
	previous = record
	record.ActorPID, record.ActorStart, record.Released = to.PID, to.StartToken, false
	if err := lock.Write(record); err != nil {
		return TaskOwnerRecord{}, false, unlock(err)
	}
	return previous, true, unlock(nil)
}

// lockLeaseThenOwner takes task id's lease authority lock and then its owner lock, the order every
// path that holds both takes them in. A task somebody leases is refused with ErrTaskLeased, never
// waited for. unlock releases both and joins what that reports onto the error it is given.
func lockLeaseThenOwner(root, id string) (owner *taskOwnerLock, unlock func(error) error, err error) {
	authority, err := lockLeaseAuthorityExclusive(root, id, true)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, nil, fmt.Errorf("task %s is %w", id, ErrTaskLeased)
		}
		return nil, nil, err
	}
	owner, err = lockTaskOwner(root, id)
	if err != nil {
		return nil, nil, errors.Join(err, unlockLeaseFile(authority))
	}
	return owner, func(err error) error { return errors.Join(err, owner.Close(), unlockLeaseFile(authority)) }, nil
}

// ClaimSessionTask claims a task for a box session: the in-box half of `coop tasks claim`. Like
// ReleaseTrustedTask it holds the lease-authority flock and the owner lock while it re-resolves the
// exact task, moves the folder and writes the claim, so a controller leasing the task is refused,
// never overtaken, and no loop can lease it in between (the loop re-reads the claim once it holds
// the lease). The folder moves first: a crash before the record lands leaves an unclaimed task in
// progress, which the loop resumes, never a todo task held by a claim nothing releases. A blocked
// task waits for a human's answer and completed work stays archived, so both are refused, and so is
// a todo task before its not_before time, as `coop tasks claim` refuses it.
// replaced names a stopped owner whose claim this took over.
func ClaimSessionTask(root string, t Item, actor ClaimActor) (replaced string, err error) {
	switch t.State {
	case StateTodo:
		if at, early := t.notYet(); early {
			return "", fmt.Errorf("%s cannot start before %s, the not_before time in its task.md; work another task, and leave that line for a person to change", t.ID, startTime(at))
		}
	case StateInProgress:
	case StateBlocked:
		return "", fmt.Errorf("%s is blocked on a decision only a human can answer; use tasks_unblock with their answer before claiming it", t.ID)
	default:
		return "", fmt.Errorf("%s is done; completed work stays in the archive", t.ID)
	}
	if !actor.Bound() {
		return "", errors.New("a session claim needs the identity of the process serving the session")
	}
	ownerLock, unlock, err := lockLeaseThenOwner(root, t.ID)
	if err != nil {
		return "", err
	}
	current, ok, err := CurrentTask(root, t.ID)
	if err != nil {
		return "", unlock(err)
	}
	if !ok || current.State != t.State || current.Dir != t.Dir {
		return "", unlock(errTaskChangedBeforeClaim)
	}
	if current.NeedsHost != "" {
		return "", unlock(fmt.Errorf("%s needs a host session: %s — remove needs_host from task.md in the host session when it can resume", current.ID, current.NeedsHost))
	}
	// A crash inside `coop tasks unblock` leaves authority no lease may start on (TryTaskLease): a
	// claim would hold a task nobody could then work, so it waits for the person to finish.
	if reopen, reopened, err := ReadAuditReopenRecord(root, t.ID); err != nil {
		return "", unlock(fmt.Errorf("read audit reopen authority for task %s: %w", t.ID, err))
	} else if reopened && reopen.UnblockPending {
		return "", unlock(fmt.Errorf("%s is halfway through a person's unblock; it cannot be claimed until they finish it", t.ID))
	}
	previous, owned, earlier, err := ownerLock.readClaim()
	if err != nil {
		return "", unlock(err)
	}
	if owned {
		if err := boxClaimRefusal(t.ID, previous, actor); err != nil {
			return "", unlock(err)
		}
		// Repeating the same claim keeps the original generation. A release
		// followed by a fresh claim gets a new timestamp and output folder.
		if !earlier && sameClaimant(previous, actor) && current.State == StateInProgress {
			return "", unlock(nil)
		}
		if !sameClaimant(previous, actor) {
			replaced = TaskOwnerLabel(previous)
		}
	}
	if current.State == StateTodo {
		if err := MoveTaskDir(root, current, StateInProgress); err != nil {
			return "", unlock(err)
		}
		if current, ok, err = CurrentTask(root, t.ID); err != nil || !ok {
			return "", unlock(errors.Join(errTaskChangedBeforeClaim, err))
		}
	}
	// The record names the folder where it now sits; a rename keeps the folder's identity.
	claim, err := humanClaimRecord(root, current, actor)
	if err != nil {
		return "", unlock(err)
	}
	return replaced, unlock(ownerLock.Write(claim))
}

// ReleaseSessionTask hands a session's claim back: the task returns to todo with its notes, under
// the authority ReleaseTrustedTask holds. A session gives up only a claim that is its own or
// provably stopped — or none, for a task left in progress unclaimed.
func ReleaseSessionTask(root string, t Item, actor ClaimActor) error {
	return releaseUnderAuthority(root, t, func(record TaskOwnerRecord, _ bool) error {
		return boxClaimRefusal(t.ID, record, actor)
	})
}

// CompleteBoxTask is CompleteTrustedTask for a box's task tools: the same move, receipt and
// normalization, refused when the task is someone else's (boxClaimRefusal). The claim is judged
// while the completion holds the lease authority, the lock a box session needs to claim, so a
// claim that lands after the tool's first check still wins. actor is the box session's, or the
// zero actor for a loop box, which owns no claim. A task several commits carry the trailer of
// closes only for the session that claimed it. earlier is what the close told the task's log about
// a final review still waiting on an earlier task, the sentences `coop tasks done` prints, so the
// box's agent can pass them on; empty when there is nothing to say.
func CompleteBoxTask(project, root string, task Item, actor ClaimActor) (earlier string, err error) {
	closed, err := completeTrustedTask(project, root, task, completionOptions{actor: actor, claimed: true, refuse: func(record TaskOwnerRecord) error {
		return boxClaimRefusal(task.ID, record, actor)
	}})
	return closed.earlierReviews(), err
}

// BlockBoxTask is BlockTrustedTask for a box's task tools, refused like CompleteBoxTask under the
// same locks.
func BlockBoxTask(root string, t Item, actor ClaimActor) error {
	return blockTrustedTask(root, t, actor, func(record TaskOwnerRecord) error {
		return boxClaimRefusal(t.ID, record, actor)
	})
}

// releaseUnderAuthority returns a live task to 00_todo/. It takes the authority flock and holds it
// with the owner lock through re-resolving the exact task instance, the move, and clearing the
// claim, so a fork assignment cannot appear after a stale precheck and be stranded in todo. The
// claim is held ACROSS the move and dropped only afterwards: a crash in between leaves the task in
// todo still claimed, which an identical retry finishes. A fork-owned task and a task another
// controller leases are refused; refuse decides whether the caller may give up an existing claim,
// told whether it was made on an earlier folder of the task.
func releaseUnderAuthority(root string, t Item, refuse func(record TaskOwnerRecord, earlier bool) error) error {
	return withReturnToTodoLocks(root, t, func(current Item, record TaskOwnerRecord, owned, earlier bool) error {
		if owned && record.Kind == TaskOwnerFork {
			return fmt.Errorf("%w: cannot release %s while it is %s", ErrTaskSandboxOwned, t.ID, TaskOwnerLabel(record))
		}
		if owned {
			if err := refuse(record, earlier); err != nil {
				return err
			}
		}
		return moveToTodoAndClearClaim(root, current, owned)
	})
}

// UnblockSessionTask records the answer a person gave an interactive session to question n of the
// task's decision.md (from 1), or to its first open question when n is 0, and returns the task to
// Todo once every question is answered. While a question is still open the task stays blocked, and
// its questions come back so the session can say which. The host CLI also resolves fork and review
// authority, which a box cannot exercise.
func UnblockSessionTask(root string, t Item, actor ClaimActor, n int, answer string) ([]TaskDecision, error) {
	if !actor.Bound() {
		return nil, errors.New("unblocking needs an interactive session")
	}
	if n < 0 {
		return nil, errors.New("question must be the number of a question in decision.md, from 1")
	}
	if !ValidTaskText(answer, false, TaskLineLimit) {
		return nil, fmt.Errorf("answer must be %s", TaskTextRequirement(false, TaskLineLimit))
	}
	answer = strings.TrimSpace(answer)
	if decisionAnswer(" "+answer) != answer {
		return nil, errors.New("give the user's answer as plain text on one line; a placeholder or pending decision cannot unblock a task")
	}
	return unblockOrdinaryTask(root, t, actor, n, answer)
}

// unblockOrdinaryTask returns a blocked task to Todo once its decision.md answers every question,
// saving answer, when given, to question n first (sessionAnswerTarget). It returns the task's
// questions when the answer left one open and the task stays blocked. Preflight supplies no new
// answer and rechecks the saved answers under the same locks.
func unblockOrdinaryTask(root string, t Item, actor ClaimActor, n int, answer string) ([]TaskDecision, error) {
	var open []TaskDecision
	err := withReturnToTodoLocks(root, t, func(current Item, owner TaskOwnerRecord, owned, _ bool) error {
		if owned && owner.Kind == TaskOwnerFork {
			return fmt.Errorf("%s belongs to a fork — unblock it explicitly: coop tasks unblock %s", t.ID, t.ID)
		}
		if owned {
			if err := boxClaimRefusal(t.ID, owner, actor); err != nil {
				return err
			}
		}
		if _, audited, err := ReadAuditReopenRecord(root, t.ID); err != nil {
			return err
		} else if audited {
			return fmt.Errorf("%s has host audit-reopen authority — unblock it explicitly: coop tasks unblock %s \"<answer>\"", t.ID, t.ID)
		}
		if _, committed, err := readCommittedBlock(root, t.ID); err != nil {
			return err
		} else if committed {
			return fmt.Errorf("%s was committed before it blocked — give your answer on the host: coop tasks unblock %s \"<answer>\"", t.ID, t.ID)
		}
		decision := filepath.Join(current.Dir, "decision.md")
		if current.State != StateBlocked && !(current.State == StateTodo && answer != "") {
			return fmt.Errorf("%s is %s; only a blocked task takes an answer", t.ID, StateLabel(current.State))
		}
		sections, err := readDecisionSections(decision)
		if err != nil {
			return err
		}
		if current.State == StateTodo {
			// A move may have succeeded before clearing the session's claim failed: the same call
			// again finishes it.
			if i, err := sessionAnswerTarget(t.ID, sections, n, answer); err != nil || !allAnswered(sections) || sections[i].Answer != answer {
				return fmt.Errorf("%s is already in Todo with a different or missing resolution", t.ID)
			}
			return moveToTodoAndClearClaim(root, current, owned)
		}
		note := "preflight: resolution filled in — unblocked"
		if answer != "" {
			i, err := sessionAnswerTarget(t.ID, sections, n, answer)
			if err != nil {
				return err
			}
			if err := recordAnswer(root, t.ID, decision, i, sections[i].revision(), answer, sessionAnswer(actor)); err != nil {
				return err
			}
			if sections, err = readDecisionSections(decision); err != nil {
				return err
			}
			if !allAnswered(sections) {
				for _, s := range sections {
					open = append(open, s.TaskDecision)
				}
				return nil
			}
			note = unblockedNote(joinedAnswers(sections))
		} else if !allAnswered(sections) {
			return fmt.Errorf("%s still needs a resolution", t.ID)
		}
		if err := moveToTodoAndClearClaim(root, current, owned); err != nil {
			return err
		}
		appendTaskLog(filepath.Join(root, StateTodo, t.ID), note)
		return nil
	})
	return open, err
}

// sessionAnswerTarget is the question (0-based) a session's answer goes to: question n, or with n 0
// the first open one. A question that already holds this very answer takes it again, as a retry after
// a failure finds it; with n 0 that holds only while no question is open (repeatedAnswer), so a retry
// never copies an answer to the next open one. A number past the last question is refused, and so is
// a question that holds a different answer: a person reviews it before it changes.
func sessionAnswerTarget(id string, sections []decisionSection, n int, answer string) (int, error) {
	if n > len(sections) {
		return 0, fmt.Errorf("%s has no question %d; its decision.md asks %d", id, n, len(sections))
	}
	i := n - 1
	if n == 0 {
		k, retry, repeated := repeatedAnswer(sections, answer)
		switch {
		case retry:
			return k, nil
		case repeated:
			return 0, fmt.Errorf("question %d of %s already has this answer; pass its number as question to save it again, or the number of the open question it answers", k+1, id)
		}
		if i = slices.IndexFunc(sections, func(s decisionSection) bool { return !s.Answered }); i < 0 {
			return 0, fmt.Errorf("%s already has a different resolution in decision.md; review it before changing the answer", id)
		}
	}
	if s := sections[i]; s.Answered && s.Answer != answer {
		return 0, fmt.Errorf("%s already has a different resolution to question %d in decision.md; review it before changing the answer", id, i+1)
	}
	return i, nil
}

// withReturnToTodoLocks runs apply under the lease and owner locks with the task as it is now and its
// claim; earlier says the claim was made on an earlier folder of the task (taskOwnerLock.readClaim).
func withReturnToTodoLocks(root string, t Item, apply func(current Item, record TaskOwnerRecord, owned, earlier bool) error) error {
	ownerLock, unlock, err := lockLeaseThenOwner(root, t.ID)
	if err != nil {
		return err
	}
	current, ok, err := CurrentTask(root, t.ID)
	if err != nil {
		return unlock(err)
	}
	if !ok || current.State != t.State || current.Dir != t.Dir {
		return unlock(errTaskChangedBeforeRelease)
	}
	record, owned, earlier, err := ownerLock.readClaim()
	if err != nil {
		return unlock(err)
	}
	return unlock(apply(current, record, owned, earlier))
}

// Keep the claim across the move: a failure clearing it can be finished with release.
func moveToTodoAndClearClaim(root string, current Item, owned bool) error {
	if current.State != StateTodo {
		if err := MoveTaskDir(root, current, StateTodo); err != nil {
			return err
		}
	}
	if owned {
		if err := removeTaskOwnerRecordFile(root, current.ID); err != nil {
			return fmt.Errorf("task %s is now in todo, but clearing your claim failed: %w", current.ID, err)
		}
	}
	return nil
}

// BoxWriteRefusal says why a box's task tools may not change a task (boxClaimRefusal), or nil.
// actor is the box session's, or the zero actor for a loop box, which owns no claim.
func BoxWriteRefusal(root, id string, actor ClaimActor) error {
	record, owned, err := ReadTaskClaim(root, id)
	if err != nil || !owned {
		return err
	}
	return boxClaimRefusal(id, record, actor)
}

// SessionClaimLabel says who holds a task, for a session's task listing: "yours" for the session's
// own claim, the owner's label for anyone else's, and "" when nobody holds it.
func SessionClaimLabel(root, id string, actor ClaimActor) (string, error) {
	record, owned, err := ReadTaskClaim(root, id)
	switch {
	case err != nil || !owned:
		return "", err
	case sameClaimant(record, actor):
		return "yours", nil
	}
	return TaskOwnerLabel(record), nil
}

// boxClaimRefusal is the one rule a box's task tools follow on a task someone may hold: a box
// changes, claims or releases only a task that is unclaimed, its own session's, or claimed by a
// process that provably stopped. A fork assignment, a person's claim (bound to no process) and a
// live claim stay with their owner, so a person taking a task back with `coop tasks claim --force`
// stops the session at once — unlike the host CLI, which takes a claim bound to nothing as the
// person's own to re-take. The session a forced claim displaced is told who holds the task now, in
// the words the CLI uses (takenOver).
func boxClaimRefusal(id string, record TaskOwnerRecord, actor ClaimActor) error {
	switch {
	case record.Kind == TaskOwnerFork:
		return fmt.Errorf("%w: %s is %s", ErrTaskSandboxOwned, id, TaskOwnerLabel(record))
	case sameClaimant(record, actor), record.ActorPID != 0 && !ownerProcessLive(record):
		return nil
	}
	if taken := takenOver(record, actor); taken != nil {
		return taken
	}
	return fmt.Errorf("%w: %s is %s", errTaskClaimedByOther, id, TaskOwnerLabel(record))
}

func sameClaimant(record TaskOwnerRecord, actor ClaimActor) bool {
	return record.ActorPID == actor.PID && processidentity.Same(record.ActorStart, actor.StartToken)
}

// humanClaimRecord is the durable claim `coop tasks claim` and a session claim write: a human-kind
// owner record for the exact task instance, bound to actor. The loop's adoption skips any task that
// carries one.
func humanClaimRecord(root string, item Item, actor ClaimActor) (TaskOwnerRecord, error) {
	instance, err := EnsureTaskInstance(root, item)
	if err != nil {
		return TaskOwnerRecord{}, err
	}
	user, host := taskOwnerIdentity()
	return TaskOwnerRecord{
		Version:     taskOwnershipRecordVersion,
		TaskID:      item.ID,
		Kind:        TaskOwnerHuman,
		Task:        &instance,
		Source:      taskOwnerSourceInteractiveClaim,
		User:        user,
		Host:        host,
		ClaimedAt:   time.Now(),
		Actor:       actor.Label,
		ActorPID:    actor.PID,
		ActorStart:  actor.StartToken,
		ActorTarget: knownTarget(actor.Target, ""),
	}, nil
}
