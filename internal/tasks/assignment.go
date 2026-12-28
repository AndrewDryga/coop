package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

type ForkAssignmentOutcome uint8

const (
	ForkAssignmentExecutorDrained ForkAssignmentOutcome = iota
	ForkAssignmentUnavailable
	ForkAssignmentSelected
)

type ForkAssignmentRequest struct {
	AuthorityRepo string
	Fork          forkspace.Identity
	WorkspaceRoot string
	BaselineHead  string
	LeaseOwner    TaskLeaseOwner
	// StopAfterReview takes no new task once the fork holds one that passed review, so the fork
	// finishes what it holds and publishes it for merging (coop fork --stop-after-review).
	StopAfterReview bool
	// Only limits the new tasks the fork may take to these IDs, in this order (coop fork --task).
	// Tasks the fork already holds are unaffected.
	Only []string
	// Expected pins each selected task to the queue and folder chosen before automatic launch.
	Expected map[string]TaskInstance
	// held is the authority lock of a task AssignNewForkTask made for this assignment, held from
	// before the task existed so no other loop could take it.
	held *heldTaskAuthority
}

type ForkAssignment struct {
	AuthorityRepo string
	Task          QueuedTask
	Owner         ForkTaskOwner
	Lease         *TaskLease
	Outcome       ForkAssignmentOutcome
	// ProjectTaskCopied says the resume copied the project's edited task.md into the fork's copy.
	ProjectTaskCopied bool
	// TaskCopiesDiffer holds the hand-backs AssignForkTask finished first, a blocked task's or a
	// candidate rework's, that kept the project's task.md over a change in the fork's copy
	// (ProjectionResult.TaskCopiesDiffer). It is set with an error too: those hand-backs are not
	// made again.
	TaskCopiesDiffer []ProjectionResult
}

func projectionPath(workspace string, fork forkspace.Identity, assignmentID string) string {
	return filepath.Join(workspace, ".coop", "task-executions", string(fork.Generation), assignmentID, "tasks")
}

func validateForkAssignmentRequest(request ForkAssignmentRequest) error {
	if !forkspace.ValidExistingName(request.Fork.Name) || !forkspace.ValidGeneration(request.Fork.Generation) {
		return errors.New("invalid fork assignment identity")
	}
	if !filepath.IsAbs(request.WorkspaceRoot) || filepath.Clean(request.WorkspaceRoot) != request.WorkspaceRoot {
		return errors.New("fork assignment workspace must be a clean absolute path")
	}
	if !filepath.IsAbs(request.AuthorityRepo) || filepath.Clean(request.AuthorityRepo) != request.AuthorityRepo {
		return errors.New("fork assignment authority repo must be a clean absolute path")
	}
	if !validCommitID(request.BaselineHead) || request.BaselineHead == "" {
		return errors.New("fork assignment requires an exact baseline HEAD")
	}
	return nil
}

// forkAssignmentCandidates lists the tasks fork may take from hosts, its queues in the order they are
// configured, in the order coop loop claims them: tasks in progress first, then todo tasks by a person's
// priority, each in queue order and then folder order.
func forkAssignmentCandidates(hosts []string, fork forkspace.Identity) (owned, unowned []QueuedTask, foreign bool, err error) {
	index := queueIndex{}
	for _, root := range hosts {
		items, readErr := ReadOpenTaskTree(root)
		if readErr != nil {
			return nil, nil, false, readErr
		}
		for _, item := range items {
			index.add(item)
		}
		for _, item := range items {
			if item.State != StateInProgress && item.State != StateTodo {
				continue
			}
			// A person's or an agent's claim made on an earlier folder of the task is still theirs. A
			// fork's assignment there is refused (staleClaimError): no fork may take the task until
			// deleting that fork ends it, and the other tasks stay free, as the plain loop skips it.
			// The fork it names stops instead: draining past its own task would send it to review
			// without that task's work.
			record, ok, _, readErr := claimOf(readTaskOwnerRecordOf(root, item))
			var stale *staleClaimError
			if errors.As(readErr, &stale) && (stale.record.Fork == nil || stale.record.Fork.Fork != fork) {
				foreign = true
				continue
			}
			if stale != nil {
				return nil, nil, false, ownEarlierFolderRefusal(fork, item.ID, readErr)
			}
			if readErr != nil {
				return nil, nil, false, fmt.Errorf("read owner record for task %s: %w", item.ID, readErr)
			}
			candidate := QueuedTask{Root: root, Item: item}
			if !ok {
				if item.NeedsHost == "" {
					unowned = append(unowned, candidate)
				}
				continue
			}
			if record.Kind == TaskOwnerFork {
				owned = append(owned, candidate)
			} else {
				foreign = true
			}
		}
	}
	configured := make(map[string]int, len(hosts))
	for i, root := range hosts {
		if _, seen := configured[root]; !seen {
			configured[root] = i
		}
	}
	less := func(a, b QueuedTask) bool {
		ai, bi := 1, 1
		if a.Item.State == StateInProgress {
			ai = 0
		}
		if b.Item.State == StateInProgress {
			bi = 0
		}
		if ai != bi {
			return ai < bi
		}
		if ai == 1 && priorityRank(a.Item) != priorityRank(b.Item) {
			return priorityRank(a.Item) < priorityRank(b.Item) // between todo tasks, a person's priority first
		}
		if a.Root != b.Root {
			return configured[a.Root] < configured[b.Root] // the queues in the order coop loop takes them
		}
		if ai == 1 && rankKey(a.Item) != rankKey(b.Item) {
			return rankKey(a.Item) < rankKey(b.Item) // inside one queue, the order a person set
		}
		return a.Item.ID < b.Item.ID
	}
	// A fork takes no task that waits for another (wait.go); the plain loop settles those waits.
	unowned = slices.DeleteFunc(unowned, func(candidate QueuedTask) bool {
		return candidate.Item.State == StateTodo && index.waiting(candidate.Item)
	})
	// Nor a task a final review reopened (AuditReopenRecord), in progress or back in todo: its rework
	// is held to the history the review saw in this checkout, and the review waits on it. A fork's
	// copy carries no reopen record, so the fork would work it as a new task, and its commit would be
	// a second one carrying the task's trailer, which `coop tasks done --from-fork` refuses.
	// The same goes for a task a person reopened (coop tasks reopen), and for one with no commit
	// they reopened as ordinary work: the prompt quotes the feedback from this checkout's host
	// record, which a fork's copy does not have.
	unowned = slices.DeleteFunc(unowned, func(candidate QueuedTask) bool {
		_, reopened, err := ReadAuditReopenRecord(candidate.Root, candidate.Item.ID)
		if reopened || err != nil {
			return true
		}
		open, err := UnansweredFeedback(candidate.Root, candidate.Item.ID)
		return len(open) > 0 || err != nil
	})
	sort.Slice(owned, func(i, j int) bool { return less(owned[i], owned[j]) })
	sort.Slice(unowned, func(i, j int) bool { return less(unowned[i], unowned[j]) })
	return owned, unowned, foreign, nil
}

// onlyChosenTasks keeps the candidates a --task run named, in the order they were named.
func onlyChosenTasks(candidates []QueuedTask, ids []string) []QueuedTask {
	kept := slices.DeleteFunc(candidates, func(candidate QueuedTask) bool { return !slices.Contains(ids, candidate.Item.ID) })
	sort.SliceStable(kept, func(i, j int) bool {
		return slices.Index(ids, kept[i].Item.ID) < slices.Index(ids, kept[j].Item.ID)
	})
	return kept
}

// AssignForkTask acquires or resumes exactly one durable canonical assignment. The returned short
// lease is held only while the caller materializes/reconciles the projection; model and Git work
// happen later under the durable owner record, never under this flock.
func AssignForkTask(hosts []string, request ForkAssignmentRequest) (ForkAssignment, error) {
	var differ []ProjectionResult
	assignment, err := assignForkTask(hosts, request, &differ)
	assignment.TaskCopiesDiffer = differ
	return assignment, err
}

func assignForkTask(hosts []string, request ForkAssignmentRequest, differ *[]ProjectionResult) (ForkAssignment, error) {
	if err := validateForkAssignmentRequest(request); err != nil {
		return ForkAssignment{}, err
	}
	unlockFork, err := forkspace.LockState(request.AuthorityRepo, request.Fork.Name)
	if err != nil {
		return ForkAssignment{}, fmt.Errorf("lock fork assignment lifecycle: %w", err)
	}
	defer unlockFork()
	if err := forkspace.ValidateGenerationWorkspace(request.AuthorityRepo, request.Fork); err != nil {
		return ForkAssignment{}, fmt.Errorf("validate fork assignment generation: %w", err)
	}
	// A discard that crashed mid-way leaves its intent behind; until it is replayed the fork must
	// take no new work — index recovery below would otherwise drop the half-discarded assignment
	// as an orphan, and a later replay would remove the generation under the new assignment.
	if _, pending, err := readForkDiscard(request.AuthorityRepo, request.Fork); err != nil {
		return ForkAssignment{}, err
	} else if pending {
		return ForkAssignment{}, fmt.Errorf("fork %s has an interrupted discard — replay it with 'coop fork rm %s --force' before assigning work", request.Fork.Name, request.Fork.Name)
	}
	if err := recoverForkAssignmentIndexes(request.AuthorityRepo, request.Fork); err != nil {
		return ForkAssignment{}, err
	}
	recovered, err := recoverForkBlockingAssignmentsLocked(request.AuthorityRepo, request.Fork)
	*differ = append(*differ, recovered...)
	if err != nil {
		return ForkAssignment{}, err
	}
	// A queue that cannot be read stops the fork even when the check below closes this generation:
	// a drained fork goes on to review and publish its candidate.
	for _, root := range hosts {
		if _, err := ReadOpenTaskTree(root); err != nil {
			return ForkAssignment{}, err
		}
	}
	// Any candidate lifecycle record freezes the generation's assignment set. Transitional
	// reviewing/publication state is deliberately non-landable, but it is still live authority and
	// may not be mistaken for permission to claim another task. Terminal history also closes this
	// generation; a kept landed workspace is evidence, not a fresh scheduler.
	state, frozen, err := readForkCandidateState(request.AuthorityRepo, request.Fork)
	if err != nil {
		return ForkAssignment{}, err
	}
	var rework map[string]bool
	if frozen {
		if state.manifest.Phase != forkCandidateReworking {
			return ForkAssignment{Outcome: ForkAssignmentExecutorDrained}, nil
		}
		if err := replayForkCandidateReworkLocked(request.AuthorityRepo, state.manifest, differ); err != nil {
			return ForkAssignment{}, err
		}
		rework = make(map[string]bool)
		for _, task := range state.manifest.Rework.Tasks {
			rework[task.AssignmentID] = true
		}
	}
	for attempt := 0; attempt < maxLeaseRescans; attempt++ {
		owned, unowned, foreign, err := forkAssignmentCandidates(hosts, request.Fork)
		if err != nil {
			return ForkAssignment{}, err
		}
		if len(request.Only) > 0 {
			unowned = onlyChosenTasks(unowned, request.Only)
		}
		var candidates []QueuedTask
		reviewed := false
		for _, candidate := range owned {
			record, ok, err := ReadTaskOwnerRecord(candidate.Root, candidate.Item.ID)
			if err != nil {
				return ForkAssignment{}, err
			}
			if !ok || record.Kind != TaskOwnerFork || record.Fork.Fork != request.Fork {
				foreign = true
				continue
			}
			if candidate.Item.NeedsHost != "" && (record.Fork.Phase == ForkAssignmentPreparing ||
				record.Fork.Phase == ForkAssignmentWorking || record.Fork.Phase == ForkAssignmentPaused) {
				current, exists, currentErr := CurrentTask(candidate.Root, candidate.Item.ID)
				if currentErr != nil {
					return ForkAssignment{}, currentErr
				}
				if !exists || current.State != candidate.Item.State {
					continue
				}
				if current.NeedsHost != "" {
					return ForkAssignment{Outcome: ForkAssignmentUnavailable, Task: QueuedTask{Root: candidate.Root, Item: current}}, nil
				}
				candidate.Item = current
			}
			if frozen && !rework[record.Fork.AssignmentID] {
				continue
			}
			// Reviewing, ready and blocked work is settled for this executor and must not be reworked.
			switch record.Fork.Phase {
			case ForkAssignmentPreparing, ForkAssignmentWorking, ForkAssignmentPaused:
				candidates = append(candidates, candidate)
			case ForkAssignmentReviewing, ForkAssignmentReady:
				reviewed = true
			}
		}
		// A fork asked to stop after review finishes what it holds but takes no new task.
		takeNew := !frozen && !(request.StopAfterReview && reviewed)
		if takeNew {
			candidates = append(candidates, unowned...)
		}
		var busy TaskLeaseSummary
		for _, candidate := range candidates {
			var lease *TaskLease
			var observation TaskLeaseObservation
			var leaseErr error
			if held := request.held; held != nil && held.authority != nil && held.root == candidate.Root && held.id == candidate.Item.ID {
				authority := held.authority
				held.authority = nil
				lease, observation, leaseErr = tryTaskLeaseLocked(candidate.Root, candidate.Item, request.LeaseOwner, authority)
			} else {
				lease, observation, leaseErr = TryTaskLease(candidate.Root, candidate.Item, request.LeaseOwner)
			}
			if leaseErr != nil {
				if errors.Is(leaseErr, errLeaseCandidateGone) {
					continue
				}
				return ForkAssignment{}, leaseErr
			}
			if lease == nil {
				busy.add(observation)
				continue
			}
			lock, err := lockTaskOwner(candidate.Root, candidate.Item.ID)
			if err != nil {
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			record, ok, err := lock.Read()
			if err != nil {
				_ = lock.Close()
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			current, currentOK, currentErr := CurrentTask(candidate.Root, candidate.Item.ID)
			if currentErr != nil {
				_ = lock.Close()
				return ForkAssignment{}, errors.Join(currentErr, lease.Release())
			}
			if !currentOK || current.State != candidate.Item.State {
				_ = lock.Close()
				_ = lease.Release()
				continue
			}
			if request.Expected != nil {
				instance, readErr := ReadTaskInstance(candidate.Root, current)
				if readErr != nil || !sameTaskInstance(instance, request.Expected[current.ID]) {
					return ForkAssignment{}, errors.Join(errors.New("selected fork task changed before assignment"), readErr, lock.Close(), lease.Release())
				}
			}
			if current.NeedsHost != "" {
				if err := errors.Join(lock.Close(), lease.Release()); err != nil {
					return ForkAssignment{}, err
				}
				if ok && record.Kind == TaskOwnerFork && record.Fork.Fork == request.Fork {
					return ForkAssignment{Outcome: ForkAssignmentUnavailable, Task: QueuedTask{Root: candidate.Root, Item: current}}, nil
				}
				continue
			}
			if ok {
				if record.Kind != TaskOwnerFork || record.Fork.Fork != request.Fork ||
					(record.Fork.Phase != ForkAssignmentPreparing && record.Fork.Phase != ForkAssignmentWorking &&
						record.Fork.Phase != ForkAssignmentPaused) {
					foreign = true
					_ = lock.Close()
					_ = lease.Release()
					continue
				}
				owner := *record.Fork
				// The owner intent is durable before the folder move. A crash in that window leaves
				// an exact owned todo task; resuming the same generation completes the move while
				// holding both the canonical lease and owner lock. Paused tasks follow the same path
				// after an explicit unblock.
				if current.State == StateTodo {
					if err := MoveTaskDir(candidate.Root, current, StateInProgress); err != nil {
						_ = lock.Close()
						return ForkAssignment{}, errors.Join(err, lease.Release())
					}
					current.State = StateInProgress
					current.Dir = filepath.Join(candidate.Root, StateInProgress, current.ID)
				}
				index := ForkAssignmentIndex{
					Version: forkAssignmentIndexVersion, Fork: owner.Fork, AssignmentID: owner.AssignmentID,
					CanonicalRoot: candidate.Root, Task: *record.Task, Projection: owner.Projection,
					BaselineHead: owner.BaselineHead, CreatedAt: owner.AssignedAt,
				}
				if err := RegisterForkAssignmentIndex(request.AuthorityRepo, index); err != nil {
					_ = lock.Close()
					return ForkAssignment{}, errors.Join(err, lease.Release())
				}
				if err := lock.Close(); err != nil {
					return ForkAssignment{}, errors.Join(err, lease.Release())
				}
				selected := ForkAssignment{AuthorityRepo: request.AuthorityRepo, Task: QueuedTask{Root: candidate.Root, Item: current},
					Owner: owner, Lease: lease, Outcome: ForkAssignmentSelected}
				copied, err := materializeForkProjection(selected)
				if err != nil {
					return ForkAssignment{}, errors.Join(err, lease.Release())
				}
				selected.ProjectTaskCopied = copied
				return selected, nil
			}

			instance, err := EnsureTaskInstance(candidate.Root, current)
			if err != nil {
				_ = lock.Close()
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			assignmentID := newAssignmentID()
			now := time.Now().UTC()
			owner := ForkTaskOwner{
				Fork: request.Fork, AssignmentID: assignmentID, Phase: ForkAssignmentPreparing,
				Projection:   projectionPath(request.WorkspaceRoot, request.Fork, assignmentID),
				BaselineHead: request.BaselineHead, AssignedAt: now, UpdatedAt: now,
			}
			newRecord := TaskOwnerRecord{
				Version: taskOwnershipRecordVersion, TaskID: current.ID, Kind: TaskOwnerFork,
				Task: &instance, Fork: &owner,
			}
			index := ForkAssignmentIndex{
				Version: forkAssignmentIndexVersion, Fork: owner.Fork, AssignmentID: owner.AssignmentID,
				CanonicalRoot: candidate.Root, Task: instance, Projection: owner.Projection,
				BaselineHead: owner.BaselineHead, CreatedAt: owner.AssignedAt,
			}
			if err := RegisterForkAssignmentIndex(request.AuthorityRepo, index); err != nil {
				_ = lock.Close()
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			if err := lock.Write(newRecord); err != nil {
				_ = RemoveForkAssignmentIndex(request.AuthorityRepo, index)
				_ = lock.Close()
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			if current.State == StateTodo {
				if err := MoveTaskDir(candidate.Root, current, StateInProgress); err != nil {
					rollbackErr := removeTaskOwnerRecordFile(candidate.Root, current.ID)
					rollbackErr = errors.Join(rollbackErr, RemoveForkAssignmentIndex(request.AuthorityRepo, index))
					_ = lock.Close()
					return ForkAssignment{}, errors.Join(err, rollbackErr, lease.Release())
				}
				current.State = StateInProgress
				current.Dir = filepath.Join(candidate.Root, StateInProgress, current.ID)
			}
			if err := lock.Close(); err != nil {
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			selected := ForkAssignment{AuthorityRepo: request.AuthorityRepo, Task: QueuedTask{Root: candidate.Root, Item: current},
				Owner: owner, Lease: lease, Outcome: ForkAssignmentSelected}
			if err := MaterializeForkProjection(selected); err != nil {
				return ForkAssignment{}, errors.Join(err, lease.Release())
			}
			return selected, nil
		}
		if busy.Busy+busy.Stalled > 0 {
			return ForkAssignment{Outcome: ForkAssignmentUnavailable}, nil
		}
		if !takeNew || len(unowned) == 0 || foreign {
			return ForkAssignment{Outcome: ForkAssignmentExecutorDrained}, nil
		}
	}
	return ForkAssignment{Outcome: ForkAssignmentUnavailable}, nil
}

// recoverForkBlockingAssignmentsLocked finishes both sides of the blocked transition. The owner
// enters blocking before the canonical folder move, so either crash boundary is replayable without
// treating a blocked task as available work. It returns the hand-backs that kept the project's
// task.md over a change in the fork's copy, also with an error.
func recoverForkBlockingAssignmentsLocked(repo string, identity forkspace.Identity) ([]ProjectionResult, error) {
	assignments, err := ForkAssignments(repo, identity)
	if err != nil {
		return nil, err
	}
	var differ []ProjectionResult
	for _, assignment := range assignments {
		owner := *assignment.Record.Fork
		if owner.Phase != ForkAssignmentBlocking {
			continue
		}
		result, err := acceptForkProjectionLocked(repo, assignment.Root, assignment.Item.ID, owner)
		if err != nil {
			return differ, fmt.Errorf("recover blocked fork assignment %s: %w", owner.AssignmentID, err)
		}
		differ = appendTaskCopiesDiffer(differ, result)
	}
	return differ, nil
}

// appendTaskCopiesDiffer adds a hand-back's result to differ when it names two task.md files for
// the command to print.
func appendTaskCopiesDiffer(differ []ProjectionResult, result ProjectionResult) []ProjectionResult {
	if result.TaskCopiesDiffer == nil {
		return differ
	}
	return append(differ, result)
}

type LocatedForkAssignment struct {
	Root   string
	Item   Item
	Record TaskOwnerRecord
	Index  ForkAssignmentIndex
}

func ForkAssignments(repo string, identity forkspace.Identity) ([]LocatedForkAssignment, error) {
	return forkAssignmentsIn(repo, identity, nil)
}

// ForkAssignments is the package ForkAssignments over the queues this snapshot already read, so a
// listing of every fork reads each queue once, not once per fork. A task of a queue the
// snapshot could not read, or did not read, is read here.
func (s ProjectSnapshot) ForkAssignments(identity forkspace.Identity) ([]LocatedForkAssignment, error) {
	trees := map[string][]Item{}
	for _, queue := range s.Queues {
		if queue.Error == "" {
			trees[queue.Root] = nil
		}
	}
	for _, task := range s.Tasks {
		if items, read := trees[task.Queue]; read {
			trees[task.Queue] = append(items, task.Item)
		}
	}
	return forkAssignmentsIn(s.Repository, identity, trees)
}

// forkAssignmentsIn looks each assignment's task up in trees, the queues already read, or reads that
// task alone: a queue holds every archived task, and a fork has a few assignments.
func forkAssignmentsIn(repo string, identity forkspace.Identity, trees map[string][]Item) ([]LocatedForkAssignment, error) {
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	var out []LocatedForkAssignment
	for _, index := range indexes {
		var item Item
		var found bool
		if items, read := trees[index.CanonicalRoot]; read {
			if i := slices.IndexFunc(items, func(item Item) bool { return item.ID == index.Task.Ref.ID }); i >= 0 {
				item, found = items[i], true
			}
		} else {
			var err error
			if item, found, err = CurrentTask(index.CanonicalRoot, index.Task.Ref.ID); err != nil {
				return nil, err
			}
		}
		if !found {
			return nil, fmt.Errorf("indexed fork assignment %s lost canonical task %s", index.AssignmentID, index.Task.Ref.ID)
		}
		instance, err := ReadTaskInstance(index.CanonicalRoot, item)
		if err != nil || !sameTaskInstance(index.Task, instance) {
			return nil, errors.Join(err, fmt.Errorf("indexed fork assignment %s names a replaced task", index.AssignmentID))
		}
		record, owned, err := readTaskOwnerRecordOf(index.CanonicalRoot, item)
		if err != nil {
			return nil, err
		}
		if !owned || record.Kind != TaskOwnerFork || record.Fork == nil ||
			record.Fork.Fork != identity || record.Fork.AssignmentID != index.AssignmentID {
			return nil, fmt.Errorf("indexed fork assignment %s has no matching canonical owner", index.AssignmentID)
		}
		out = append(out, LocatedForkAssignment{Root: index.CanonicalRoot, Item: item, Record: record, Index: index})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Root != out[j].Root {
			return out[i].Root < out[j].Root
		}
		return out[i].Item.ID < out[j].Item.ID
	})
	return out, nil
}

// PauseForkAssignments is how coop fork stop leaves the fork's assignments: those at work are paused,
// for the fork's next pass to resume. The caller holds the fork's lifecycle lock and has stopped the
// worker. A task whose copy that worker had just parked on a question is accepted as blocked instead,
// as the worker would have accepted it had its acceptance not waited on the stop's lock: a paused
// copy keeps the question in the fork, where coop tasks decisions does not show it, and the next pass
// would restore the copy as if the project had answered it. It returns the hand-backs that kept the
// project's task.md over a change in the fork's copy, also with an error.
func PauseForkAssignments(repo string, identity forkspace.Identity) ([]ProjectionResult, error) {
	assignments, err := ForkAssignments(repo, identity)
	if err != nil {
		return nil, err
	}
	var differ []ProjectionResult
	workspace := forkspace.ValidateGenerationWorkspace(repo, identity) == nil
	var joined error
	for _, assignment := range assignments {
		owner := *assignment.Record.Fork
		if owner.Phase != ForkAssignmentWorking && owner.Phase != ForkAssignmentPreparing && owner.Phase != ForkAssignmentPaused {
			continue
		}
		if workspace {
			// A copy that cannot be read is paused, as before: only a parked one has a question to carry.
			if parked, _ := forkCopyParked(repo, assignment.Root, assignment.Item, owner); parked {
				result, acceptErr := acceptForkProjectionLocked(repo, assignment.Root, assignment.Item.ID, owner)
				joined = errors.Join(joined, acceptErr)
				differ = appendTaskCopiesDiffer(differ, result)
				continue
			}
		}
		if owner.Phase == ForkAssignmentPaused {
			continue
		}
		_, updateErr := UpdateForkTaskAssignment(assignment.Root, assignment.Item.ID, owner, func(next *ForkTaskOwner) error {
			next.Phase = ForkAssignmentPaused
			return nil
		})
		joined = errors.Join(joined, updateErr)
	}
	return differ, joined
}

// ownEarlierFolderRefusal stops fork's loop on its own assignment of task id made on a folder since
// deleted or replaced, and names the one command that ends it: deleting the fork (its host side).
func ownEarlierFolderRefusal(fork forkspace.Identity, id string, err error) error {
	name, task := ui.SafeInline(fork.Name), ui.SafeInline(id)
	return &drawnRefusal{
		usage: ui.CommandFailed("Fork "+name+" cannot take its next task",
			"It was assigned "+task+" on an earlier folder of this task, since deleted or replaced.\n"+
				"That assignment ends only when fork "+name+" is deleted.",
			[2]string{"Delete the fork:", "coop fork rm " + name + " --force"}),
		err: err,
	}
}

// recoverForkAssignmentIndexes completes the only harmless partial registry transition: an index
// published before its canonical owner, while the exact task still remains todo. Every later state
// is ambiguous and therefore fails closed for operator recovery.
func recoverForkAssignmentIndexes(repo string, identity forkspace.Identity) error {
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, index := range indexes {
		item, ok, err := CurrentTask(index.CanonicalRoot, index.Task.Ref.ID)
		if err != nil {
			return err
		}
		if !ok {
			return ownEarlierFolderRefusal(identity, index.Task.Ref.ID,
				fmt.Errorf("recover assignment %s: canonical task is missing", index.AssignmentID))
		}
		instance, err := ReadTaskInstance(index.CanonicalRoot, item)
		if err != nil || !sameTaskInstance(index.Task, instance) {
			replaced := errors.Join(err, fmt.Errorf("recover assignment %s: canonical task was replaced", index.AssignmentID))
			if err == nil || errors.Is(err, fs.ErrNotExist) { // another folder, or one without its identity
				return ownEarlierFolderRefusal(identity, index.Task.Ref.ID, replaced)
			}
			return replaced
		}
		record, owned, err := ReadTaskOwnerRecord(index.CanonicalRoot, item.ID)
		if err != nil {
			return err
		}
		if owned {
			if record.Kind != TaskOwnerFork || record.Fork == nil || record.Fork.Fork != identity ||
				record.Fork.AssignmentID != index.AssignmentID {
				return fmt.Errorf("recover assignment %s: canonical owner changed", index.AssignmentID)
			}
			continue
		}
		if item.State != StateTodo {
			return fmt.Errorf("recover assignment %s: owner is missing after canonical state changed", index.AssignmentID)
		}
		if err := RemoveForkAssignmentIndex(repo, index); err != nil {
			return err
		}
	}
	return nil
}
