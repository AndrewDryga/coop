package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

type ForkTaskStateSummary struct {
	Assignments       int      `json:"assignments"`
	AssignedTasks     []string `json:"assigned_tasks,omitempty"` // their task IDs, so a refusal can name them
	DeletedTasks      []string `json:"deleted_tasks,omitempty"`  // of those, the tasks whose assigned folder was deleted since, or replaced
	Candidate         bool     `json:"candidate"`
	CandidatePhase    string   `json:"candidate_phase,omitempty"`
	CandidateRound    uint64   `json:"candidate_round,omitempty"`
	PreparedProposals int      `json:"prepared_proposals"`
	ImportedReceipts  int      `json:"imported_proposal_receipts"`
	PendingProposals  int      `json:"pending_proposals"`
	DiscardPending    bool     `json:"discard_pending"`
	Fingerprint       string   `json:"fingerprint"`
}

func (summary ForkTaskStateSummary) Active() bool {
	return summary.Assignments > 0 || summary.Candidate || summary.PreparedProposals > 0 ||
		summary.ImportedReceipts > 0 || summary.PendingProposals > 0 || summary.DiscardPending
}

// ReadForkTaskStateSummary returns both the operator-facing blast radius and an exact fingerprint
// over every generation-scoped authority record plus pending proposal bytes. Destructive callers
// capture it before confirmation and compare it under the lifecycle lock, so newly-acquired work
// can never be silently folded into an earlier "yes".
func ReadForkTaskStateSummary(repo string, identity forkspace.Identity) (ForkTaskStateSummary, error) {
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(problems) > 0 {
		return ForkTaskStateSummary{}, errors.Join(problems...)
	}
	candidateState, hasCandidateState, err := forkCandidateFingerprintValue(repo, identity)
	if err != nil {
		return ForkTaskStateSummary{}, err
	}
	discard, hasDiscard, err := readForkDiscard(repo, identity)
	if err != nil {
		return ForkTaskStateSummary{}, err
	}
	records, proposalProblems := forkProposalRecords(repo, identity)
	if len(proposalProblems) > 0 {
		return ForkTaskStateSummary{}, errors.Join(proposalProblems...)
	}
	summary := ForkTaskStateSummary{Assignments: len(indexes), DiscardPending: hasDiscard}
	for _, index := range indexes {
		summary.AssignedTasks = append(summary.AssignedTasks, index.Task.Ref.ID)
	}
	sort.Strings(summary.AssignedTasks)
	if hasCandidateState {
		state := forkCandidateState{manifest: candidateState.Manifest}
		status := forkCandidateStateStatus(state)
		summary.CandidatePhase, summary.CandidateRound = status.Phase, status.CurrentRound
		if status.PendingRound > 0 {
			summary.CandidateRound = status.PendingRound
		} else if status.Phase == forkCandidateSuperseding {
			summary.CandidateRound++
		}
		summary.Candidate = forkCandidateManifestActive(*candidateState.Manifest)
	}
	hash := sha256.New()
	write := func(kind string, value any) error {
		body, err := json.Marshal(value)
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%s\x00", kind)
		hash.Write(body)
		hash.Write([]byte{0})
		return nil
	}
	for _, index := range indexes {
		if err := write("assignment", index); err != nil {
			return ForkTaskStateSummary{}, err
		}
	}
	if hasCandidateState {
		if err := write("candidate-state", candidateState); err != nil {
			return ForkTaskStateSummary{}, err
		}
	}
	if hasDiscard {
		if err := write("discard", discard); err != nil {
			return ForkTaskStateSummary{}, err
		}
	}
	for _, record := range records {
		if record.Phase == ForkProposalPrepared {
			summary.PreparedProposals++
		} else if record.Phase == ForkProposalImported {
			summary.ImportedReceipts++
		}
		if err := write("proposal-record", record); err != nil {
			return ForkTaskStateSummary{}, err
		}
	}
	var pending []string
	for _, index := range indexes {
		owner, err := ownerForProposalIndex(index)
		if earlier, ok := deletedFolderAssignment(index, err); ok {
			// The task's folder, or its whole queue, was deleted after the fork took it, and may have
			// been made again. The assignment still counts, and its proposals too, until deleting the
			// fork ends it (endForkAssignment).
			owner, err = *earlier.Fork, nil
			if assignedFolderReplacedNow(index) {
				summary.DeletedTasks = append(summary.DeletedTasks, index.Task.Ref.ID)
			}
		} else if err != nil && taskFolderDeleted(index) {
			// The folder is gone and the owner record is gone too, or another assignment's: this
			// assignment holds nothing in the queue, and deleting the fork ends it alone
			// (discardForkAssignment). Its proposals are still in its outbox.
			if _, _, readErr := readTaskOwnerRecordUnvalidated(index.CanonicalRoot, index.Task.Ref.ID); readErr == nil {
				owner, err = ForkTaskOwner{Fork: index.Fork, AssignmentID: index.AssignmentID, Projection: index.Projection, BaselineHead: index.BaselineHead}, nil
				summary.DeletedTasks = append(summary.DeletedTasks, index.Task.Ref.ID)
			}
		}
		if err != nil {
			if hasDiscard {
				// Mid-discard: the owner record can already be gone while its index remains
				// (the crash window between the two removals). The journaled replay finishes
				// it; refusing here would keep `fork rm --force` from ever reaching that replay.
				continue
			}
			return ForkTaskStateSummary{}, err
		}
		root, err := openForkProposalOutbox(repo, owner)
		if errors.Is(err, os.ErrNotExist) {
			// The workspace directory or its outbox is gone (deleted by hand, or `git clean -fdx`
			// in the box): nothing can be pending there, and the fork must still be discardable —
			// otherwise its canonical tasks stay fork-owned forever.
			continue
		}
		if err != nil {
			return ForkTaskStateSummary{}, err
		}
		entries, readErr := readDirBounded(root, forkProposalCountLimit)
		if readErr == nil {
			afterRegistryDirectoryRead()
			for _, entry := range entries {
				data, _, entryErr := readForkProposalFile(root, entry.Name())
				if errors.Is(entryErr, os.ErrNotExist) {
					// The host imported it, or its box removed it, after the directory was read. A
					// read a moment later would not list it.
					continue
				}
				if entryErr != nil {
					readErr = entryErr
					break
				}
				pending = append(pending, index.AssignmentID+"/"+entry.Name()+"/"+proposalDigest(data))
			}
		}
		closeErr := root.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return ForkTaskStateSummary{}, err
		}
	}
	sort.Strings(summary.DeletedTasks)
	sort.Strings(pending)
	summary.PendingProposals = len(pending)
	if err := write("pending-proposals", pending); err != nil {
		return ForkTaskStateSummary{}, err
	}
	summary.Fingerprint = hex.EncodeToString(hash.Sum(nil))
	return summary, nil
}

const (
	forkDiscardVersion = 1
	forkDiscardLimit   = 8 << 20
)

type forkDiscardIntent struct {
	Version     int                   `json:"version"`
	Fork        forkspace.Identity    `json:"fork"`
	Assignments []ForkAssignmentIndex `json:"assignments"`
	CandidateID string                `json:"candidate_id,omitempty"`
	CreatedAt   time.Time             `json:"created_at"`
}

func forkDiscardPath(repo string, identity forkspace.Identity) string {
	return filepath.Join(forkspace.StateDir(repo), identity.Name+"."+string(identity.Generation)+".discard.json")
}

func validateForkDiscard(intent forkDiscardIntent) error {
	if intent.Version != forkDiscardVersion || !forkspace.ValidExistingName(intent.Fork.Name) ||
		!forkspace.ValidGeneration(intent.Fork.Generation) || intent.CreatedAt.IsZero() ||
		(intent.CandidateID != "" && !validAssignmentID(intent.CandidateID)) {
		return errors.New("invalid fork discard intent")
	}
	seen := map[string]bool{}
	for _, assignment := range intent.Assignments {
		if err := validateForkAssignmentIndex(assignment); err != nil || assignment.Fork != intent.Fork ||
			seen[assignment.AssignmentID] {
			return errors.New("invalid assignment in fork discard intent")
		}
		seen[assignment.AssignmentID] = true
	}
	return nil
}

// Stays bounded and no-follow, as every read of a record a box could once write.
func readForkDiscard(repo string, identity forkspace.Identity) (forkDiscardIntent, bool, error) {
	data, exists, err := readForkControlFile(forkspace.ByPath{}, forkDiscardPath(repo, identity), "fork discard intent", forkDiscardLimit)
	if err != nil || !exists {
		return forkDiscardIntent{}, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var intent forkDiscardIntent
	if err := dec.Decode(&intent); err != nil {
		return forkDiscardIntent{}, false, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return forkDiscardIntent{}, false, errors.New("fork discard intent contains multiple JSON values")
		}
		return forkDiscardIntent{}, false, err
	}
	if err := validateForkDiscard(intent); err != nil {
		return forkDiscardIntent{}, false, err
	}
	if intent.Fork != identity {
		return forkDiscardIntent{}, false, errors.New("fork discard intent belongs to another generation")
	}
	return intent, true, nil
}

func writeForkDiscard(repo string, intent forkDiscardIntent) error {
	if err := validateForkDiscard(intent); err != nil {
		return err
	}
	body, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	state, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return err
	}
	defer state.Close()
	name := filepath.Base(forkDiscardPath(repo, intent.Fork))
	return publishRegistryRecord(state, "."+intent.Fork.Name+".discard-", name, append(body, '\n'))
}

// ForkTaskState reports generation-scoped assignment/candidate/discard authority. Corruption is an
// error, never an empty result that would authorize workspace destruction.
func ForkTaskState(repo string, identity forkspace.Identity) (bool, error) {
	summary, err := ReadForkTaskStateSummary(repo, identity)
	return summary.Active(), err
}

// DiscardForkTaskStateLocked durably returns exact sandbox-owned tasks to canonical control before
// a forced workspace deletion. In-progress tasks become todo, blocked tasks stay blocked, and a
// crash replays from the immutable intent instead of guessing from current configuration.
func DiscardForkTaskStateLocked(repo string, identity forkspace.Identity) error {
	intent, exists, err := readForkDiscard(repo, identity)
	if err != nil {
		return err
	}
	if !exists {
		indexes, problems := IndexedForkAssignments(repo, identity)
		if len(problems) > 0 {
			return errors.Join(problems...)
		}
		status, hasCandidate, err := ReadForkCandidateRoundStatus(repo, identity)
		if err != nil {
			return err
		}
		intent = forkDiscardIntent{
			Version: forkDiscardVersion, Fork: identity, Assignments: indexes, CreatedAt: time.Now().UTC(),
		}
		if hasCandidate {
			intent.CandidateID = status.PendingID
			if intent.CandidateID == "" {
				intent.CandidateID = status.CurrentID
			}
		}
		if err := writeForkDiscard(repo, intent); err != nil {
			return err
		}
	}
	if exists {
		// Builds up to v12.1.0 let a fork acquire an assignment after a discard was interrupted,
		// and a replay then covered it. This one replays only the journaled set, so it refuses
		// rather than leave such an assignment fork-owned once the generation is removed.
		indexes, problems := IndexedForkAssignments(repo, identity)
		if len(problems) > 0 {
			return errors.Join(problems...)
		}
		if len(unionForkAssignmentIndexes(intent.Assignments, indexes)) != len(intent.Assignments) {
			return fmt.Errorf("fork %s holds an assignment its interrupted discard did not journal, which Coop v12.1.0 and earlier allowed — Coop left everything unchanged; finish the discard with Coop v12.1.0 (coop fork rm %s --force)", identity.Name, identity.Name)
		}
	}
	if err := discardForkProposalsLocked(repo, identity); err != nil {
		return err
	}
	for _, index := range intent.Assignments {
		if err := discardForkAssignment(repo, identity, index); err != nil {
			return err
		}
	}
	if status, ok, err := ReadForkCandidateRoundStatus(repo, identity); err != nil {
		return err
	} else if ok {
		currentID := status.TerminalID
		if currentID == "" {
			currentID = status.PendingID
			if currentID == "" {
				currentID = status.CurrentID
			}
		}
		if intent.CandidateID == "" || currentID != intent.CandidateID {
			return errors.New("fork candidate changed during discard")
		}
		if err := DiscardForkCandidateStateLocked(repo, identity); err != nil {
			return err
		}
	}
	state, err := forkspace.OpenStateRoot(repo, "", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer state.Close()
	if err := state.Remove(filepath.Base(forkDiscardPath(repo, identity))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// unionForkAssignmentIndexes appends the current indexes the journaled intent does not name,
// keyed by assignment id, keeping the journaled order first so a replay stays deterministic.
func unionForkAssignmentIndexes(journaled, current []ForkAssignmentIndex) []ForkAssignmentIndex {
	seen := make(map[string]bool, len(journaled))
	for _, index := range journaled {
		seen[index.AssignmentID] = true
	}
	merged := append([]ForkAssignmentIndex(nil), journaled...)
	for _, index := range current {
		if !seen[index.AssignmentID] {
			seen[index.AssignmentID] = true
			merged = append(merged, index)
		}
	}
	return merged
}

// discardedWith opens the log.md note untickDiscardedWork writes (coopLogNotes).
const discardedWith = "Discarded with fork "

// untickDiscardedWork unticks every ticked subtask of a task whose fork is being discarded. The
// fork's accepted copy ticked them for work that goes with the fork, and a task back in the queue
// with its checklist done would let `coop tasks done` close it with nothing committed. The note
// goes in log.md first, so a discard replayed after a crash between the two repeats the note
// rather than lose it; a second pass finds nothing ticked.
func untickDiscardedWork(taskDir, fork string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := ReadTaskMetadataFile(root, "task.md")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read task.md: %w", err)
	}
	content := string(data)
	_, body := SplitFrontmatter(content)
	lines := strings.Split(body, "\n")
	var unticked []string
	inFence := false
	for i, line := range lines {
		if fenceMarker(line) {
			inFence = !inFence
			continue
		}
		m := subtaskRe.FindStringSubmatch(line)
		if inFence || m == nil || !strings.EqualFold(m[1], "x") {
			continue
		}
		marker := len(m[0]) - 3 // the marker sits before the closing "] "
		lines[i] = line[:marker] + " " + line[marker+1:]
		unticked = append(unticked, sanitizeCell(strings.TrimSpace(line[len(m[0]):])))
	}
	if len(unticked) == 0 {
		return nil
	}
	note := fmt.Sprintf("%s%s: its work for this task went with it, so Coop unticked %s: %s. Tick again any whose work is already on your branch.",
		discardedWith, fork, ui.Count(len(unticked), "subtask"), strings.Join(unticked, "; "))
	if err := appendTaskLogNoteIn(root, note); err != nil {
		return err
	}
	out := content[:len(content)-len(body)] + strings.Join(lines, "\n")
	if err := AtomicWriteTaskFile(root, "task.md", []byte(out)); err != nil {
		return fmt.Errorf("write task.md: %w", err)
	}
	return nil
}

func discardForkAssignment(repo string, identity forkspace.Identity, index ForkAssignmentIndex) (retErr error) {
	root, id := index.CanonicalRoot, index.Task.Ref.ID
	authority, err := lockLeaseAuthority(root, id, true, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, unlockLeaseFile(authority)) }()
	ownerLock, err := lockTaskOwner(root, id)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, ownerLock.Close()) }()
	item, ok, err := currentTaskOrGoneQueue(root, id)
	if err != nil {
		return err
	}
	if !ok {
		// The task's folder, or its whole queue, was deleted after the fork took it and is not there
		// now: nothing goes back to the queue, and the assignment ends as one on a folder made again
		// does.
		record, recorded, err := readTaskOwnerRecordUnvalidated(root, id)
		if err != nil {
			return fmt.Errorf("discard assignment %s: %w", index.AssignmentID, err)
		}
		return endForkAssignment(repo, index, authority, recorded && isForkAssignment(record, index))
	}
	replaced, err := assignedFolderReplaced(index, item)
	if err != nil {
		return fmt.Errorf("discard assignment %s: %w", index.AssignmentID, err)
	}
	if replaced {
		return discardReplacedForkAssignment(repo, index, authority, ownerLock)
	}
	record, owned, err := ownerLock.Read()
	if earlier, ok := earlierFolderAssignment(index, err); ok {
		// The assigned folder itself, whose identity file is gone: its fork's ticks and snapshot are
		// there, so it goes back like any other.
		record, owned, err = earlier, true, nil
	}
	if err != nil {
		return err
	}
	if owned {
		if record.Kind != TaskOwnerFork || record.Fork == nil || record.Fork.Fork != identity ||
			record.Fork.AssignmentID != index.AssignmentID {
			return errors.New("canonical task owner changed during fork discard")
		}
		if item.State == StateDone {
			return errors.New("cannot discard a canonical task already moved to done; replay its land journal")
		}
		if err := untickDiscardedWork(item.Dir, identity.Name); err != nil {
			return err
		}
		if item.State != StateBlocked {
			if item.State != StateTodo {
				if err := MoveTaskDir(root, item, StateTodo); err != nil {
					return err
				}
				item.State = StateTodo
				item.Dir = filepath.Join(root, StateTodo, id)
			}
			// The snapshot describes the fork's work, which is gone, so it starts over; log.md keeps
			// the history.
			if err := resetTaskState(id, item.Dir, "ready — sandbox assignment discarded",
				"nothing on your branch: the work went with fork "+identity.Name+" when it was discarded",
				"claim or assign this canonical task again", "review retained artifacts before retrying"); err != nil {
				return err
			}
		}
		if err := removeTaskOwnerRecordFile(root, id); err != nil {
			return err
		}
	} else if item.State != StateTodo && item.State != StateBlocked {
		return errors.New("fork discard found an unowned canonical task in an ambiguous state")
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		return err
	}
	return RemoveForkAssignmentIndex(repo, index)
}

// discardReplacedForkAssignment ends an assignment whose task folder, or whole queue, was deleted and
// made again after the fork took it. The folder there now is another instance of the task, which the
// fork never owned, so it stays as it is. The owner record goes only while it is still this exact
// assignment on the earlier folder (earlierFolderAssignment); a claim on the folder there now is
// left alone. Deleting the fork is the one way such an assignment ends: every other command refuses
// it.
func discardReplacedForkAssignment(repo string, index ForkAssignmentIndex, authority *os.File, ownerLock *taskOwnerLock) error {
	record, owned, err := ownerLock.Read()
	if _, ours := earlierFolderAssignment(index, err); ours {
		return endForkAssignment(repo, index, authority, true)
	} else if owned && record.Kind == TaskOwnerFork && record.Fork != nil && record.Fork.AssignmentID == index.AssignmentID {
		// The folder read as this assignment's own a moment after it read as another: its identity
		// file came back. Removing the index alone would leave the task owned by a deleted fork.
		return errors.New("canonical task owner changed during fork discard")
	} else if err != nil && !errors.As(err, new(*staleClaimError)) {
		return err
	}
	return endForkAssignment(repo, index, authority, false)
}

// endForkAssignment removes index and, when ours, first the owner record, which is still this
// assignment's, with the completion receipt of that time, cleared first so a replay after a crash
// between the two still clears it.
func endForkAssignment(repo string, index ForkAssignmentIndex, authority *os.File, ours bool) error {
	if ours {
		if err := clearLeaseCompletionReceipt(authority); err != nil {
			return err
		}
		if err := removeTaskOwnerRecordFile(index.CanonicalRoot, index.Task.Ref.ID); err != nil {
			return err
		}
	}
	return RemoveForkAssignmentIndex(repo, index)
}

// earlierFolderAssignment returns the owner record of index when err refuses it as one on an earlier
// folder of the task (staleClaimError) and it is still exactly this assignment.
func earlierFolderAssignment(index ForkAssignmentIndex, err error) (TaskOwnerRecord, bool) {
	var stale *staleClaimError
	if !errors.As(err, &stale) || !isForkAssignment(stale.record, index) {
		return TaskOwnerRecord{}, false
	}
	return stale.record, true
}

// deletedFolderAssignment is earlierFolderAssignment, and also returns the owner record of index when
// its task is in no folder of its queue now (an owner read refuses that as a missing task) and the
// record is still exactly this assignment.
func deletedFolderAssignment(index ForkAssignmentIndex, err error) (TaskOwnerRecord, bool) {
	if record, ok := earlierFolderAssignment(index, err); ok || err == nil {
		return record, ok
	}
	if !taskFolderDeleted(index) {
		return TaskOwnerRecord{}, false
	}
	record, ok, readErr := readTaskOwnerRecordUnvalidated(index.CanonicalRoot, index.Task.Ref.ID)
	if readErr != nil || !ok || !isForkAssignment(record, index) {
		return TaskOwnerRecord{}, false
	}
	return record, true
}

// taskFolderDeleted says whether index's task is in no folder of its queue now, or its whole queue
// is gone.
func taskFolderDeleted(index ForkAssignmentIndex) bool {
	_, exists, err := currentTaskOrGoneQueue(index.CanonicalRoot, index.Task.Ref.ID)
	return err == nil && !exists
}

// currentTaskOrGoneQueue is CurrentTask, except that a queue folder that does not exist holds no
// task, where CurrentTask refuses it.
func currentTaskOrGoneQueue(root, id string) (Item, bool, error) {
	item, ok, err := CurrentTask(root, id)
	if err != nil {
		if _, statErr := os.Lstat(root); errors.Is(statErr, os.ErrNotExist) {
			return Item{}, false, nil
		}
	}
	return item, ok, err
}

// isForkAssignment says whether record is exactly the owner record of index's assignment.
func isForkAssignment(record TaskOwnerRecord, index ForkAssignmentIndex) bool {
	return record.Kind == TaskOwnerFork && record.Fork != nil && record.Fork.Fork == index.Fork &&
		record.Fork.AssignmentID == index.AssignmentID && record.Task != nil && sameTaskInstance(*record.Task, index.Task)
}

// assignedFolderReplaced says whether item, the folder of index's task there now, is another folder
// than the one the fork was assigned: another instance, or, when an identity file is gone, another
// folder. The assigned folder whose identity file was deleted is still the assigned folder.
func assignedFolderReplaced(index ForkAssignmentIndex, item Item) (bool, error) {
	instance, err := ReadTaskInstance(index.CanonicalRoot, item)
	if identityFileMissing(err) {
		generation, err := taskFolderGeneration(item.Dir)
		if err != nil {
			return false, err
		}
		return !generation.SameInstanceAs(index.Task.Generation), nil
	}
	if err != nil {
		return false, err
	}
	return !sameTaskInstance(instance, index.Task), nil
}

// assignedFolderReplacedNow is assignedFolderReplaced for a summary, which looks the task up itself
// and counts a folder it cannot judge as replaced: the discard judges it again under the task's lock.
func assignedFolderReplacedNow(index ForkAssignmentIndex) bool {
	item, ok, err := CurrentTask(index.CanonicalRoot, index.Task.Ref.ID)
	if err != nil || !ok {
		return true
	}
	replaced, err := assignedFolderReplaced(index, item)
	return replaced || err != nil
}
