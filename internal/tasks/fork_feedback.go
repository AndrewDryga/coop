package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A person's feedback sent to a fork with `coop fork rework`. The fork's loop leases its own copy
// of each task (the projection), so the host feedback record is kept for that copy: the loop's
// prompt quotes it from there, as it quotes a reopened task's in the project.

// ForkFeedback is the task of a fork that took a person's feedback, and the feedback's round.
type ForkFeedback struct {
	TaskID string
	Title  string
	Round  int
}

// ErrForkFeedbackNoTask is AddFeedbackToForkTask's answer for a fork working on no task.
var ErrForkFeedbackNoTask = errors.New("the fork is working on no task")

// RequestForkCandidateChanges sends a person's feedback to a fork that is ready to merge. The
// reviewed round stays in history and is no longer landable; the candidate moves from active to
// reworking with a person's intent, and the chosen tasks reopen in the fork the way a failed
// candidate review reopens them (replayForkCandidateReworkLocked). Without only, the task whose
// commit is nearest the fork's HEAD takes the feedback. The second result is the hand-backs of the
// reopened tasks that kept the project's task.md over a change in the fork's copy.
func RequestForkCandidateChanges(repo string, identity forkspace.Identity, feedback string, only []string, now time.Time) ([]ForkFeedback, []ProjectionResult, error) {
	if !ValidFeedback(feedback) {
		return nil, nil, errors.New("invalid feedback: " + FeedbackRule())
	}
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
		return nil, nil, err
	}
	if err := requireNoForkLifecycleIntent(repo, identity); err != nil {
		return nil, nil, err
	}
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil {
		return nil, nil, err
	}
	if !exists || state.manifest.Phase != forkCandidateActive {
		return nil, nil, errors.New("the fork has no reviewed work ready to merge")
	}
	manifest := *state.manifest
	active, err := candidateFromManifest(repo, manifest)
	if err != nil {
		return nil, nil, err
	}
	workspace := forkspace.Workspace(repo, identity.Name)
	head, err := forkspace.GitOutErr(workspace, "rev-parse", "HEAD")
	if err != nil {
		return nil, nil, err
	}
	tree, err := forkspace.GitOutErr(workspace, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return nil, nil, err
	}
	assignments, err := candidateAssignments(repo, identity)
	if err != nil {
		return nil, nil, err
	}
	if !sameForkCandidateSnapshot(active, head, tree, assignments) {
		return nil, nil, errors.New("the fork changed after its review")
	}
	chosen, err := chooseFeedbackTasks(workspace, head, assignments, only)
	if err != nil {
		return nil, nil, err
	}
	pending := newForkCandidate(identity, head, tree, assignments)
	rework := &forkCandidateRework{CandidateID: pending.ID, Head: head, Person: true}
	var restores []func() error
	undo := func(err error) error {
		for _, restore := range restores {
			if restoreErr := restore(); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore a feedback record: %w", restoreErr))
			}
		}
		return err
	}
	var sent []ForkFeedback
	for _, assignment := range chosen {
		id := assignment.Index.Task.Ref.ID
		audit, prior, err := PrepareReviewReopen(workspace, assignment.Index.Projection, id, "")
		if err != nil {
			return nil, nil, undo(fmt.Errorf("reopen task %s in the fork: %w", id, err))
		}
		round, restore, err := addTaskFeedbackRound(assignment.Index.Projection, id, feedback, shortCommitIn(workspace, head), now)
		if err != nil {
			return nil, nil, undo(fmt.Errorf("save the feedback for %s: %w", id, err))
		}
		restores = append(restores, restore)
		audit.Feedback = round.SHA256
		rework.Tasks = append(rework.Tasks, forkCandidateTaskRework{
			AssignmentID: assignment.Index.AssignmentID,
			Finding: ForkCandidateFinding{
				TaskID: id, Gate: "a person's feedback", Finding: "a person's feedback, round " + strconv.Itoa(round.Round),
			},
			Reopen: &audit, Pending: prior,
		})
		sent = append(sent, ForkFeedback{TaskID: id, Title: taskTitleIn(assignment.Index.CanonicalRoot, id), Round: round.Round})
	}
	sort.Slice(rework.Tasks, func(i, j int) bool { return rework.Tasks[i].Finding.TaskID < rework.Tasks[j].Finding.TaskID })
	manifest.Phase, manifest.Pending, manifest.Rework, manifest.UpdatedAt = forkCandidateReworking, &pending, rework, time.Now().UTC()
	if err := writeForkCandidateManifest(repo, manifest); err != nil {
		return nil, nil, undo(err)
	}
	// From here the journal holds the request: a stop is finished by the fork's next loop start.
	var differ []ProjectionResult
	if err := replayForkCandidateReworkLocked(repo, &manifest, &differ); err != nil {
		return sent, differ, fmt.Errorf("the fork's loop finishes reopening the task when it starts: %w", err)
	}
	return sent, differ, nil
}

// chooseFeedbackTasks is the candidate tasks a fork rework sends the feedback to: those only names,
// or else the one whose commit is nearest head, as the final review reopens the latest task.
func chooseFeedbackTasks(workspace, head string, assignments []ForkCandidateAssignment, only []string) ([]ForkCandidateAssignment, error) {
	if len(only) > 0 {
		var chosen []ForkCandidateAssignment
		for _, id := range only {
			i := slices.IndexFunc(assignments, func(a ForkCandidateAssignment) bool { return a.Index.Task.Ref.ID == id })
			if i < 0 {
				return nil, fmt.Errorf("task %s is not in the fork's reviewed work", ui.SafeInline(id))
			}
			if !slices.ContainsFunc(chosen, func(a ForkCandidateAssignment) bool { return a.Index.Task.Ref.ID == id }) {
				chosen = append(chosen, assignments[i])
			}
		}
		return chosen, nil
	}
	if len(assignments) == 1 {
		return assignments, nil
	}
	bindings, ok := rawTaskBindings(workspace, head)
	if !ok {
		return nil, errors.New("read the fork's commits")
	}
	best, distance := -1, 0
	for i, assignment := range assignments {
		for _, commit := range bindings[assignment.Index.Task.Ref.ID] {
			count, err := forkspace.GitOutErr(workspace, "rev-list", "--count", commit+".."+head)
			n, convErr := strconv.Atoi(count)
			if err != nil || convErr != nil {
				continue
			}
			if best < 0 || n < distance {
				best, distance = i, n
			}
		}
	}
	if best < 0 {
		return nil, errors.New("no commit in the fork carries a reviewed task's trailer; choose the task with --task")
	}
	return assignments[best : best+1], nil
}

// AddFeedbackToForkTask sends a person's feedback to the task a stopped fork is working on or has
// paused: the round goes into the project's task.md and the fork's copy, and its host record is kept
// for the copy the fork's loop leases. The task is not done, so it gets no reopen record: its own
// resume rules apply. only, when set, chooses among several such tasks. ErrForkFeedbackNoTask when
// the fork holds none.
func AddFeedbackToForkTask(repo string, identity forkspace.Identity, feedback string, only []string, now time.Time) (ForkFeedback, error) {
	if !ValidFeedback(feedback) {
		return ForkFeedback{}, errors.New("invalid feedback: " + FeedbackRule())
	}
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		return ForkFeedback{}, err
	}
	defer unlock()
	assignments, err := ForkAssignments(repo, identity)
	if err != nil {
		return ForkFeedback{}, err
	}
	var working []LocatedForkAssignment
	for _, assignment := range assignments {
		if len(only) > 0 && !slices.Contains(only, assignment.Item.ID) {
			continue
		}
		switch assignment.Record.Fork.Phase {
		case ForkAssignmentPreparing, ForkAssignmentWorking, ForkAssignmentPaused:
			working = append(working, assignment)
		}
	}
	switch {
	case len(working) == 0 && len(only) > 0:
		return ForkFeedback{}, fmt.Errorf("the fork is not working on task %s", ui.SafeInline(only[0]))
	case len(working) == 0:
		return ForkFeedback{}, ErrForkFeedbackNoTask
	case len(working) > 1:
		return ForkFeedback{}, errors.New("the fork is working on more than one task; choose one with --task")
	}
	assignment := working[0]
	owner, id := *assignment.Record.Fork, assignment.Item.ID
	// The fork's scheduler leases the project's task and its loop leases the copy while it works on
	// it; a held lease is a loop this command must not write under.
	for _, root := range []string{assignment.Root, owner.Projection} {
		lease, err := lockLeaseAuthority(root, id, true, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return ForkFeedback{}, fmt.Errorf("a loop is working on task %s", id)
			}
			return ForkFeedback{}, err
		}
		defer lease.Close()
	}
	projection, err := openAssignedProjection(repo, owner)
	if err != nil {
		return ForkFeedback{}, err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(assignment.Root, id, owner, projection)
	if err != nil {
		return ForkFeedback{}, err
	}
	dest, err := openProjectedTask(projection, result.State, id)
	if err != nil {
		return ForkFeedback{}, err
	}
	defer dest.Close()
	// The two files before the round, to move the owner record's digests with it below. A project
	// file that cannot be read matches no digest, and the write below warns about it.
	forkBefore, err := ReadTaskMetadataFile(dest, "task.md")
	if err != nil {
		return ForkFeedback{}, fmt.Errorf("read the fork's copy of %s: %w", id, err)
	}
	projectBefore, _ := readTaskFile(assignment.Item.Dir)
	round, restore, err := addTaskFeedbackRound(owner.Projection, id, feedback, "", now)
	if err != nil {
		return ForkFeedback{}, fmt.Errorf("save the feedback for %s: %w", id, err)
	}
	if err := addFeedbackIn(dest, round, now); err != nil {
		return ForkFeedback{}, errors.Join(fmt.Errorf("write the feedback into the fork's copy of %s: %w", id, err), restore())
	}
	// The fork works from its copy; the project's task.md shows the request to people meanwhile.
	if err := AddFeedbackToTask(assignment.Item.Dir, round, now); err != nil {
		ui.Warn("The project's task.md of %s does not show the feedback; the fork's copy does: %v", id, err)
	}
	// The round is Coop's write, not an edit by the person or the agent. The owner record's digests
	// say what the two files held when they last matched, and the resume reads any other text as
	// such an edit: it would stop on two changed files, or keep a needs_host line the person
	// removed. So the digests take the round too.
	forkAfter, err := ReadTaskMetadataFile(dest, "task.md")
	if err != nil {
		return ForkFeedback{}, fmt.Errorf("read the fork's copy of %s: %w", id, err)
	}
	projectAfter, _ := readTaskFile(assignment.Item.Dir)
	after, err := validateForkProjectionOpened(assignment.Root, id, owner, projection)
	if err != nil {
		return ForkFeedback{}, err
	}
	if _, err := UpdateForkTaskAssignment(assignment.Root, id, owner, func(next *ForkTaskOwner) error {
		next.TaskTextDigest = taskTextBaseAfterCoopWrite(next.TaskTextDigest, projectBefore, forkBefore, projectAfter, forkAfter)
		if next.ProjectionDigest == result.Digest {
			next.ProjectionDigest = after.Digest
		}
		return nil
	}); err != nil {
		return ForkFeedback{}, fmt.Errorf("the feedback is in task.md of %s, but the fork's record of that file was not updated: %w", id, err)
	}
	return ForkFeedback{TaskID: id, Title: assignment.Item.Title, Round: round.Round}, nil
}

// taskTitleIn is task id's title in root, or its ID when the task cannot be read.
func taskTitleIn(root, id string) string {
	if item, ok, err := CurrentTask(root, id); err == nil && ok && item.Title != "" {
		return item.Title
	}
	return id
}

func shortCommitIn(repo, commit string) string {
	if short := forkspace.GitOut(repo, "rev-parse", "--short", commit); short != "" {
		return short
	}
	return shortCommit(commit)
}

// newForkTaskMade is a test seam: AssignNewForkTask calls it once the new task's folder exists, while
// it still holds the task's authority and before the fork owns it.
var newForkTaskMade = func(root, id string) {}

type heldTaskAuthority struct {
	root, id  string
	authority *os.File
}

// forkRequestTitleLimit bounds the part of a new task's title taken from the feedback.
const forkRequestTitleLimit = 60

// ForkRequestTitle is the title of the task a person's feedback makes for fork name: the feedback's
// first line, cut at a word.
func ForkRequestTitle(name, feedback string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(feedback), "\n")
	line = strings.Join(strings.Fields(line), " ")
	if utf8.RuneCountInString(line) > forkRequestTitleLimit {
		runes := []rune(line)[:forkRequestTitleLimit]
		cut := string(runes)
		if i := strings.LastIndex(cut, " "); i > forkRequestTitleLimit/2 {
			cut = cut[:i]
		}
		line = strings.TrimRight(cut, " .,;:") + "…"
	}
	return "Requested changes in fork " + name + ": " + line
}

// AssignNewForkTask makes a project task from a person's feedback in hosts[0] and assigns it to the
// fork in one step: it holds the new task's lease authority from before its folder exists until the
// fork owns it, so no other loop or fork can take it in between. The feedback is the task's first
// round, recorded for the copy the fork's loop leases. On any refusal the new task is removed.
func AssignNewForkTask(hosts []string, request ForkAssignmentRequest, project, feedback string, now time.Time) (ForkAssignment, ForkFeedback, error) {
	if !ValidFeedback(feedback) {
		return ForkAssignment{}, ForkFeedback{}, errors.New("invalid feedback: " + FeedbackRule())
	}
	if len(hosts) == 0 {
		return ForkAssignment{}, ForkFeedback{}, errors.New("the fork has no task queue")
	}
	root := hosts[0]
	title := ForkRequestTitle(request.Fork.Name, feedback)
	slug := slugify(title)
	id := newTaskID(slug)
	// The lock lives beside the queue, so a project with no queue yet gets one first.
	if exists, err := taskQueueExists(root); err != nil {
		return ForkAssignment{}, ForkFeedback{}, err
	} else if !exists && project != "" {
		if _, err := scaffold.InitQueue(project, root); err != nil {
			return ForkAssignment{}, ForkFeedback{}, fmt.Errorf("set up the task queue %s: %w", displayPath(root), err)
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return ForkAssignment{}, ForkFeedback{}, err
	}
	authority, err := lockLeaseAuthority(root, id, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return ForkAssignment{}, ForkFeedback{}, fmt.Errorf("lock the new task %s: %w", id, err)
	}
	held := &heldTaskAuthority{root: root, id: id, authority: authority}
	release := func() {
		if held.authority != nil {
			_ = unlockLeaseFile(held.authority)
			held.authority = nil
		}
	}
	defer release()
	values := map[string]string{
		"Context":             "A person asked for changes in fork " + request.Fork.Name + ". Their feedback is in the " + FeedbackHeading + " section below.",
		"Acceptance criteria": "Every point of the feedback is resolved in the code, or log.md says why the code stays as it is.",
		"Approach":            "Work through the feedback point by point, and answer each point in log.md.",
	}
	if _, _, err := createTaskFolder(project, root, StateTodo, id, title, values, []string{FeedbackSubtask(1)}, taskHeader{}); err != nil {
		return ForkAssignment{}, ForkFeedback{}, err
	}
	newForkTaskMade(root, id)
	dir := filepath.Join(root, StateTodo, id)
	round := FeedbackRound{Round: 1, Text: feedback, At: now.UTC().Truncate(time.Second), SHA256: feedbackDigest(feedback)}
	var differ []ProjectionResult // hand-backs AssignForkTask finished first; they are not made again
	undo := func(cause error) (ForkAssignment, ForkFeedback, error) {
		// The task is this call's own and nothing owns it: remove it with the lock still held.
		if _, owned, err := ReadTaskOwnerRecord(root, id); err == nil && !owned {
			cause = errors.Join(cause, os.RemoveAll(dir))
		}
		return ForkAssignment{TaskCopiesDiffer: differ}, ForkFeedback{}, cause
	}
	if err := AddFeedbackToTask(dir, round, now); err != nil {
		return undo(err)
	}
	request.Only, request.held = []string{id}, held
	assignment, err := AssignForkTask(hosts, request)
	differ = assignment.TaskCopiesDiffer
	if err != nil {
		return undo(err)
	}
	if assignment.Outcome != ForkAssignmentSelected || assignment.Task.Item.ID != id {
		if assignment.Lease != nil {
			_ = assignment.Lease.Release()
		}
		return undo(errors.New("the fork takes no new task"))
	}
	if _, _, err := addTaskFeedbackRound(assignment.Owner.Projection, id, feedback, "", now); err != nil {
		return assignment, ForkFeedback{}, errors.Join(fmt.Errorf("save the feedback for %s: %w", id, err), assignment.Lease.Release())
	}
	return assignment, ForkFeedback{TaskID: id, Title: title, Round: 1}, nil
}
