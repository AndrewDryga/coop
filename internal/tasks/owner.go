package tasks

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	taskOwnershipRecordVersion = 2

	taskOwnerSourceInteractiveClaim = "interactive-claim"
	taskOwnerLockPrefix             = "\x00task-owner:"
)

type TaskOwnerKind string

const (
	TaskOwnerHuman TaskOwnerKind = "human"
	TaskOwnerFork  TaskOwnerKind = "fork"
)

type ForkAssignmentPhase string

const (
	ForkAssignmentPreparing ForkAssignmentPhase = "preparing"
	ForkAssignmentWorking   ForkAssignmentPhase = "working"
	ForkAssignmentPaused    ForkAssignmentPhase = "paused"
	ForkAssignmentBlocking  ForkAssignmentPhase = "blocking"
	ForkAssignmentReviewing ForkAssignmentPhase = "reviewing"
	ForkAssignmentReady     ForkAssignmentPhase = "ready"
	ForkAssignmentBlocked   ForkAssignmentPhase = "blocked"
)

type ForkTaskOwner struct {
	Fork             forkspace.Identity  `json:"fork"`
	AssignmentID     string              `json:"assignment_id"`
	Phase            ForkAssignmentPhase `json:"phase"`
	Projection       string              `json:"projection"`
	BaselineHead     string              `json:"baseline_head"`
	ProjectionDigest string              `json:"projection_digest,omitempty"`
	// TaskTextDigest is taskTextDigest of the task.md text the project and the fork's copy last
	// both held. A copy whose text still matches it has not been edited since.
	TaskTextDigest string    `json:"task_text_digest,omitempty"`
	CandidateID    string    `json:"candidate_id,omitempty"`
	AssignedAt     time.Time `json:"assigned_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// TaskOwnerRecord keeps the human fields flat beside a typed owner and exact task instance. A record
// of any version but taskOwnershipRecordVersion fails closed instead of adopting a sandbox-owned
// task.
type TaskOwnerRecord struct {
	Version int           `json:"version"`
	TaskID  string        `json:"task_id"`
	Kind    TaskOwnerKind `json:"kind,omitempty"`
	Task    *TaskInstance `json:"task,omitempty"`

	Source    string    `json:"source,omitempty"`
	User      string    `json:"user,omitempty"`
	Host      string    `json:"host,omitempty"`
	ClaimedAt time.Time `json:"claimed_at,omitzero"`

	// A claim made by an agent process (no terminal) is bound to that process: Actor is the label
	// the queue shows (the process's command name unless --as named it), ActorPID/ActorStart its
	// kernel identity, read back through processidentity so a reused pid never counts as the same
	// owner. Liveness is inspected when a row is rendered, never stored. All three stay empty for
	// a person's claim.
	Actor      string `json:"actor,omitempty"`
	ActorPID   int    `json:"actor_pid,omitempty"`
	ActorStart string `json:"actor_start,omitempty"`
	// ActorTarget is the full target of the agent session the claim was made for (ClaimActor.Target),
	// which coop tasks watch names the claim by. Display only; empty for a claim Coop has no session for.
	ActorTarget string `json:"actor_target,omitempty"`
	// TakenFromPID and TakenFromStart name the live process a forced claim took the task from
	// (coop tasks claim --force). That process can no longer complete, lease or plainly re-claim the
	// task: it is not its own any more (see takenFrom).
	TakenFromPID   int    `json:"taken_from_pid,omitempty"`
	TakenFromStart string `json:"taken_from_start,omitempty"`

	// Released: co:op let this claim go because its process ended (ReleaseEndedClaims). Every read
	// says that the task has no owner. Only the claim's own editor, started again, gets it back
	// (AdoptSessionClaims), and only while nobody else has claimed or leased the task.
	Released bool `json:"released,omitempty"`

	Fork *ForkTaskOwner `json:"fork,omitempty"`
}

var ErrTaskSandboxOwned = errors.New("task is assigned to an isolated sandbox")

func taskOwnerRecordName(root, id string) (string, error) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return "", err
	}
	return key + ".owner.json", nil
}

func validAssignmentID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == strings.ToLower(id)
}

func validCommitID(id string) bool {
	if id == "" {
		return true
	}
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == strings.ToLower(id)
}

func validDigest(digest string) bool {
	if digest == "" {
		return true
	}
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil && digest == strings.ToLower(digest)
}

func validForkPhase(phase ForkAssignmentPhase) bool {
	switch phase {
	case ForkAssignmentPreparing, ForkAssignmentWorking, ForkAssignmentPaused, ForkAssignmentBlocking,
		ForkAssignmentReviewing, ForkAssignmentReady, ForkAssignmentBlocked:
		return true
	default:
		return false
	}
}

func validateTaskOwnerRecord(record TaskOwnerRecord, id string) error {
	if record.TaskID != id {
		return errors.New("invalid task owner record")
	}
	// A record of another version is refused, not read as no owner: the task stays claimed.
	if record.Version != taskOwnershipRecordVersion {
		return fmt.Errorf("the owner record of task %s is version %d; this co:op reads version %d", id, record.Version, taskOwnershipRecordVersion)
	}
	if record.Task == nil || record.Task.Ref.ID != id ||
		!durableIdentityRE.MatchString(record.Task.Ref.QueueID) ||
		!durableIdentityRE.MatchString(record.Task.Ref.TaskID) ||
		record.Task.Generation.Device == 0 || record.Task.Generation.Inode == 0 {
		return errors.New("invalid task owner identity")
	}
	switch record.Kind {
	case TaskOwnerHuman:
		if record.Fork != nil || record.Source != taskOwnerSourceInteractiveClaim ||
			strings.TrimSpace(record.User) == "" || strings.TrimSpace(record.Host) == "" ||
			record.ClaimedAt.IsZero() {
			return errors.New("invalid human task owner record")
		}
		if record.Actor != claimActorLabel(record.Actor) ||
			(record.ActorPID != 0) != (record.ActorStart != "") ||
			(record.ActorPID != 0 && (record.ActorPID <= 1 || !processidentity.Stable(record.ActorStart))) {
			return errors.New("invalid claim actor identity")
		}
		if (record.TakenFromPID != 0) != (record.TakenFromStart != "") ||
			(record.TakenFromPID != 0 && (record.TakenFromPID <= 1 || !processidentity.Stable(record.TakenFromStart))) {
			return errors.New("invalid taken-over process identity")
		}
	case TaskOwnerFork:
		owner := record.Fork
		if owner == nil || record.Source != "" || record.User != "" || record.Host != "" ||
			!record.ClaimedAt.IsZero() || record.Actor != "" || record.ActorPID != 0 || record.ActorStart != "" ||
			record.TakenFromPID != 0 || record.TakenFromStart != "" ||
			owner.Fork.Name == "" ||
			!forkspace.ValidGeneration(owner.Fork.Generation) || !validAssignmentID(owner.AssignmentID) ||
			!validForkPhase(owner.Phase) || !filepath.IsAbs(owner.Projection) ||
			filepath.Clean(owner.Projection) != owner.Projection || !validCommitID(owner.BaselineHead) ||
			!validDigest(owner.ProjectionDigest) || !validDigest(owner.TaskTextDigest) || owner.AssignedAt.IsZero() || owner.UpdatedAt.IsZero() ||
			owner.UpdatedAt.Before(owner.AssignedAt) {
			return errors.New("invalid fork task owner record")
		}
		if owner.Phase == ForkAssignmentReady && (owner.ProjectionDigest == "" || owner.CandidateID == "") {
			return errors.New("ready fork task owner has no candidate evidence")
		}
		if owner.CandidateID != "" && !validAssignmentID(owner.CandidateID) {
			return errors.New("fork task owner has an invalid candidate identity")
		}
	default:
		return errors.New("invalid typed task owner record")
	}
	return nil
}

func readTaskOwnerRecordUnvalidated(root, id string) (TaskOwnerRecord, bool, error) {
	record, ok, err := readTaskOwnerRecordFile(root, id)
	if err != nil || !ok || record.Released {
		return TaskOwnerRecord{}, false, err
	}
	return record, true, nil
}

// readReleasedClaim reads the claim ReleaseEndedClaims let go on item, the same folder of the task.
func readReleasedClaim(root string, item Item) (TaskOwnerRecord, bool, error) {
	record, ok, err := readTaskOwnerRecordFile(root, item.ID)
	if err != nil || !ok || !record.Released || record.Kind != TaskOwnerHuman {
		return TaskOwnerRecord{}, false, err
	}
	return ownerRecordOfInstance(root, item, record)
}

// dropReleasedClaim makes a release final. The caller holds no owner lock.
func dropReleasedClaim(root, id string) error {
	if record, ok, err := readTaskOwnerRecordFile(root, id); err != nil || !ok || !record.Released {
		return nil // a record nobody can read is for the owner check to report
	}
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return err
	}
	defer lock.Close()
	if record, ok, err := readTaskOwnerRecordFile(root, id); err != nil || !ok || !record.Released {
		return err
	}
	return removeTaskOwnerRecordFile(root, id)
}

func readTaskOwnerRecordFile(root, id string) (TaskOwnerRecord, bool, error) {
	name, err := taskOwnerRecordName(root, id)
	if err != nil {
		return TaskOwnerRecord{}, false, err
	}
	var record TaskOwnerRecord
	ok, err := readLeaseRecord(name, &record)
	if err != nil || !ok {
		return TaskOwnerRecord{}, false, err
	}
	if err := validateTaskOwnerRecord(record, id); err != nil {
		return TaskOwnerRecord{}, false, err
	}
	return record, true, nil
}

// ReadTaskOwnerRecord reports durable human or fork ownership. Version 2 is also fenced to the
// current folder instance; a copied/recreated task cannot inherit an old assignment merely because
// it reused the slug.
func ReadTaskOwnerRecord(root, id string) (TaskOwnerRecord, bool, error) {
	record, ok, err := readTaskOwnerRecordUnvalidated(root, id)
	if err != nil || !ok {
		return record, ok, err
	}
	item, exists, err := CurrentTask(root, id)
	if err != nil {
		return TaskOwnerRecord{}, false, err
	}
	if !exists {
		return TaskOwnerRecord{}, false, errors.New("owned task is missing from its canonical queue")
	}
	return ownerRecordOfInstance(root, item, record)
}

// readTaskOwnerRecordOf is ReadTaskOwnerRecord for item, a task the caller just read from root's
// tree. It avoids looking up the task again unless its folder moved after the scan.
func readTaskOwnerRecordOf(root string, item Item) (TaskOwnerRecord, bool, error) {
	record, ok, err := readTaskOwnerRecordUnvalidated(root, item.ID)
	if err != nil || !ok {
		return record, ok, err
	}
	return ownerRecordOfInstance(root, item, record)
}

// taskOwnerRecordsOf is readTaskOwnerRecordOf for every task of one reading of root's tree. The
// queue's real path, which names each record, is found once for all of them: finding it again for
// each of a few thousand archived tasks was a sixth of a project snapshot's time.
func taskOwnerRecordsOf(root string) func(Item) (TaskOwnerRecord, bool, error) {
	_, canonical, rootErr := leaseAuthorityKey(root, "")
	return func(item Item) (TaskOwnerRecord, bool, error) {
		if rootErr != nil {
			return TaskOwnerRecord{}, false, rootErr
		}
		var record TaskOwnerRecord
		ok, err := readLeaseRecord(leaseKeyOf(canonical, item.ID)+".owner.json", &record)
		if err != nil || !ok {
			return TaskOwnerRecord{}, false, err
		}
		if err := validateTaskOwnerRecord(record, item.ID); err != nil || record.Released {
			return TaskOwnerRecord{}, false, err
		}
		return ownerRecordOfInstance(root, item, record)
	}
}

func ownerRecordOfInstance(root string, item Item, record TaskOwnerRecord) (TaskOwnerRecord, bool, error) {
	instance, err := ReadTaskInstance(root, item)
	if errors.Is(err, os.ErrNotExist) {
		// Ownership is published before a lifecycle move. A concurrent scan can therefore
		// find the owner through an obsolete path; validate the new path against that same
		// record, never treat a missing or replaced owned task as unowned.
		current, exists, lookupErr := CurrentTask(root, item.ID)
		if lookupErr != nil {
			return TaskOwnerRecord{}, false, lookupErr
		}
		if exists && current.Dir != item.Dir {
			instance, err = ReadTaskInstance(root, current)
		}
	}
	if identityFileMissing(err) {
		// The folder is there without an identity, which a move carries along: the queue or the
		// task folder was made again after this record. A folder still missing stays an error.
		return TaskOwnerRecord{}, false, &staleClaimError{record: record}
	}
	if err != nil {
		return TaskOwnerRecord{}, false, err
	}
	if !sameTaskInstance(*record.Task, instance) {
		return TaskOwnerRecord{}, false, &staleClaimError{record: record}
	}
	return record, true, nil
}

// staleClaimError refuses an owner record made on an earlier folder of its task: since the record,
// the queue or the task's folder was deleted and made again, or replaced by a copy. This read never
// lets the folder there now inherit that owner, so it is neither owned nor free. A caller that judges
// a claim by who made it reads the claim of a person or an agent as the claim on the task
// (ReadTaskClaim, taskOwnerLock.Read), so the usual rules decide it and claim, release, block, unblock,
// done, rm and pre-flight clear it. A fork's stays refused, since its projection names that folder,
// until the fork is deleted: its discard removes it (discardReplacedForkAssignment), and the host
// task commands name that (earlierForkRefusal).
type staleClaimError struct{ record TaskOwnerRecord }

func (e *staleClaimError) Error() string {
	id := ui.SafeInline(e.record.TaskID)
	if e.record.Kind == TaskOwnerFork && e.record.Fork != nil {
		return fmt.Sprintf("%s was assigned to fork %s on an earlier folder of this task", id, ui.SafeInline(e.record.Fork.Fork.Name))
	}
	return fmt.Sprintf("%s was claimed by %s on an earlier folder of this task", id, ui.SafeInline(claimHolder(e.record, true)))
}

// staleClaim returns the person's or agent's claim err refuses as one on an earlier folder of the task.
func staleClaim(err error) (TaskOwnerRecord, bool) {
	var stale *staleClaimError
	if errors.As(err, &stale) && stale.record.Kind == TaskOwnerHuman {
		return stale.record, true
	}
	return TaskOwnerRecord{}, false
}

// claimOf takes an owner read's result and reads a person's or an agent's claim made on an earlier
// folder of the task as the claim on it; earlier says it was one.
func claimOf(record TaskOwnerRecord, owned bool, err error) (TaskOwnerRecord, bool, bool, error) {
	if claim, stale := staleClaim(err); stale {
		return claim, true, true, nil
	}
	return record, owned, false, err
}

// ReadTaskClaim is ReadTaskOwnerRecord for a caller that judges a claim by who made it, or shows who
// holds a task: a person's or an agent's claim made on an earlier folder of the task reads as the claim
// on it (staleClaimError).
func ReadTaskClaim(root, id string) (TaskOwnerRecord, bool, error) {
	record, owned, _, err := claimOf(ReadTaskOwnerRecord(root, id))
	return record, owned, err
}

func writeTaskOwnerRecord(root string, record TaskOwnerRecord) error {
	if err := validateTaskOwnerRecord(record, record.TaskID); err != nil {
		return err
	}
	if record.Version == taskOwnershipRecordVersion {
		item, ok, err := CurrentTask(root, record.TaskID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("cannot own a missing task")
		}
		instance, err := ReadTaskInstance(root, item)
		if err != nil {
			return err
		}
		if !sameTaskInstance(*record.Task, instance) {
			return errors.New("task changed before ownership was recorded")
		}
	}
	name, err := taskOwnerRecordName(root, record.TaskID)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return AtomicWriteTaskFile(registry, name, append(data, '\n'))
}

func removeTaskOwnerRecordFile(root, id string) error {
	name, err := taskOwnerRecordName(root, id)
	if err != nil {
		return err
	}
	return removeLeaseAuthorityRecord(name)
}

type taskOwnerLock struct {
	root string
	id   string
	file *os.File
}

func lockTaskOwner(root, id string) (*taskOwnerLock, error) {
	file, err := lockLeaseAuthority(root, taskOwnerLockPrefix+id, true, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	return &taskOwnerLock{root: root, id: id, file: file}, nil
}

func (lock *taskOwnerLock) Close() error { return unlockLeaseFile(lock.file) }

func (lock *taskOwnerLock) Read() (TaskOwnerRecord, bool, error) {
	record, ok, _, err := lock.readClaim()
	return record, ok, err
}

// readClaim is ReadTaskOwnerRecord for the lock's holder, except that a person's or an agent's claim
// made on an earlier folder of this task (staleClaimError) reads as the claim on it, and earlier says
// so. A holder judges it by who made it, then leaves it, removes it or writes a new claim on the folder
// there now. It never writes it back: writeTaskOwnerRecord refuses a record naming another folder, so
// adoptSessionClaim skips such a claim and an unblock's rollback does not restore it.
func (lock *taskOwnerLock) readClaim() (record TaskOwnerRecord, ok, earlier bool, err error) {
	return claimOf(ReadTaskOwnerRecord(lock.root, lock.id))
}

func (lock *taskOwnerLock) Write(record TaskOwnerRecord) error {
	if record.TaskID != lock.id {
		return errors.New("task owner lock does not match record")
	}
	return writeTaskOwnerRecord(lock.root, record)
}

func (lock *taskOwnerLock) RemoveHumanOrAbsent() error {
	record, ok, err := lock.Read()
	if err != nil || !ok {
		return err
	}
	if record.Kind == TaskOwnerFork {
		return fmt.Errorf("%w: %s is owned by fork %s generation %s", ErrTaskSandboxOwned,
			lock.id, record.Fork.Fork.Name, record.Fork.Fork.Generation)
	}
	return removeTaskOwnerRecordFile(lock.root, lock.id)
}

// removeTaskOwnerRecord is the human/local lifecycle clear. It is idempotent for absent records
// and refuses a fork assignment; land/discard perform exact-match removal in their transactions.
func removeTaskOwnerRecord(root, id string) error {
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return err
	}
	defer lock.Close()
	return lock.RemoveHumanOrAbsent()
}

func newAssignmentID() string { return randid.Hex(16) }

func sameForkAssignment(a, b ForkTaskOwner) bool {
	return a.Fork == b.Fork && a.AssignmentID == b.AssignmentID
}

func UpdateForkTaskAssignment(root, id string, expected ForkTaskOwner, update func(*ForkTaskOwner) error) (TaskOwnerRecord, error) {
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return TaskOwnerRecord{}, err
	}
	defer lock.Close()
	record, ok, err := lock.Read()
	if err != nil {
		return TaskOwnerRecord{}, err
	}
	if !ok || record.Kind != TaskOwnerFork || record.Fork == nil || !sameForkAssignment(*record.Fork, expected) {
		return TaskOwnerRecord{}, errors.New("task assignment changed before update")
	}
	if err := update(record.Fork); err != nil {
		return TaskOwnerRecord{}, err
	}
	record.Fork.UpdatedAt = time.Now().UTC()
	if err := lock.Write(record); err != nil {
		return TaskOwnerRecord{}, err
	}
	return record, nil
}

// TaskOwnerLabel renders who holds a task. A human claim names its actor — the claiming agent's
// process, or the user when the claim was made at a terminal — and, when the claim is bound to a
// process, whether that process still exists. Liveness is read here, at render time, never stored.
func TaskOwnerLabel(record TaskOwnerRecord) string {
	return taskOwnerLabel(record, true)
}

// claimantElsewhere reports whether a claim's process was started on another operating system, as a
// coop in a Linux container sharing this folder with macOS: a pid this kernel cannot check. A claim
// with no readable start token is not elsewhere, only unverified.
func claimantElsewhere(record TaskOwnerRecord) bool {
	return processidentity.Stable(record.ActorStart) && !processidentity.Native(record.ActorStart)
}

func taskOwnerLabel(record TaskOwnerRecord, includePID bool) string {
	if record.Kind == TaskOwnerFork && record.Fork != nil {
		return "assigned to fork " + record.Fork.Fork.Name + " (" + string(record.Fork.Phase) + ")"
	}
	label := "claimed by " + claimHolder(record, includePID)
	if !ownerProcessLive(record) {
		label += " · owner process has stopped"
	}
	return label
}

// claimHolder names who holds a human claim: the claiming agent, with its PID when asked, or the
// person who claimed it at a terminal.
func claimHolder(record TaskOwnerRecord, includePID bool) string {
	who := record.User
	if record.Actor != "" {
		who = record.Actor
	}
	if record.ActorPID == 0 || !includePID {
		return who
	}
	where := ""
	if claimantElsewhere(record) {
		where = " on " + processidentity.System(record.ActorStart)
	}
	return fmt.Sprintf("%s (PID %d%s)", who, record.ActorPID, where)
}

// takenFrom reports whether a forced claim took this task from actor's process. A person at a
// terminal binds to no process, so it is never the one a task was taken from.
func takenFrom(record TaskOwnerRecord, actor ClaimActor) bool {
	return record.TakenFromPID != 0 && record.TakenFromPID == actor.PID &&
		processidentity.Same(record.TakenFromStart, actor.StartToken)
}

// ErrTaskTakenOver matches every refusal of the process a forced claim took a task from.
var ErrTaskTakenOver = errors.New("task was taken over by a forced claim")

// takenOverError is why the process a forced claim took a task from may not act on it: who holds
// the task now, and that it is theirs. Its Error is the plain text a box's tools relay;
// takenOverRefusal draws the same two sentences for a person at the CLI.
type takenOverError struct{ id, holder, from string }

func (e *takenOverError) sentences() (string, string) {
	return e.holder + " took it over from " + e.from + ".", "It is theirs now, so stop working on it."
}

func (e *takenOverError) Error() string {
	took, theirs := e.sentences()
	return took + " " + theirs
}

func (e *takenOverError) Unwrap() error { return ErrTaskTakenOver }

// takenOver refuses actor's process when a forced claim took the task from it and that claim still
// stands: its process runs, or a person holds it. A claim whose process stopped protects nothing,
// as everywhere else, so then the displaced process may act like anyone. Nil for anyone else.
func takenOver(record TaskOwnerRecord, actor ClaimActor) *takenOverError {
	if !takenFrom(record, actor) || !ownerProcessLive(record) {
		return nil
	}
	return &takenOverError{id: record.TaskID, holder: claimHolder(record, true), from: claimedBy(actor)}
}

// takenOverRefusal is takenOver drawn for the CLI, under "Could not <verb> <id>": complete, block,
// release, lease, or a plain claim. Only --force takes the task back.
func takenOverRefusal(verb string, record TaskOwnerRecord, actor ClaimActor) error {
	e := takenOver(record, actor)
	if e == nil {
		return nil
	}
	took, theirs := e.sentences()
	return &drawnRefusal{usage: ui.CommandFailed("Could not "+verb+" "+ui.SafeInline(e.id), took+"\n"+theirs), err: e}
}

func refuseForkTaskOwner(root, id, action string) error {
	record, ok, err := ReadTaskClaim(root, id)
	if err != nil {
		return err
	}
	if ok && record.Kind == TaskOwnerFork {
		return &forkHeldError{action: action, id: id, record: record}
	}
	return nil
}

// forkHeldError refuses a person's change to a task a fork holds. It matches ErrTaskSandboxOwned.
type forkHeldError struct {
	action, id string
	record     TaskOwnerRecord
}

func (e *forkHeldError) Error() string {
	return fmt.Sprintf("%v: cannot %s %s while it is %s", ErrTaskSandboxOwned, e.action, e.id, TaskOwnerLabel(e.record))
}

func (e *forkHeldError) Unwrap() error { return ErrTaskSandboxOwned }

// completionRefusal is the refusal `coop tasks done` draws: merging the fork's reviewed work
// completes the task, and a person who already brought its commit to this branch takes it from the
// fork instead. The merge is offered only once the fork's work is ready to merge.
func (e *forkHeldError) completionRefusal() *ui.UsageError {
	id, owner := ui.SafeInline(e.id), e.record.Fork
	rows := [][2]string{{"If its commit is already on this branch:", "coop tasks done " + id + " --from-fork"}}
	if owner.Phase == ForkAssignmentReady {
		rows = append([][2]string{{"Merge the fork:", "coop fork merge " + owner.Fork.Name}}, rows...)
	}
	return ui.CommandFailed("Could not complete "+id,
		id+" is "+TaskOwnerLabel(e.record)+".\nIt completes when the fork's reviewed work is merged.", rows...)
}
