package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
)

const (
	completionWindowIndexID    = "\x00completion-windows"
	completionWindowLockPrefix = "\x00completion-window:"
	completionWindowVersion    = 1
	completionWindowIndexLimit = 16 << 20
	// completionWindowOneTaskVersion is the version of an index that holds a window of one task
	// (CompletionWindowRecord.OnlyTask). A Coop before that field drops it, reads the window as one
	// over the whole archive with an empty baseline, and its recovery would take every archived task
	// without a receipt out of done; it refuses this version instead. Once no such window is left,
	// the index is written as version 1 again.
	completionWindowOneTaskVersion = 2
)

var (
	ErrCompletionWindowSetup = errors.New("completion window setup failed")
	ErrCompletionWindowAudit = errors.New("completion window audit failed")
)

// CompletionFingerprint is what an archived task looked like when a window or a review captured it.
// Device is recorded for diagnosis but never compared: a volume's device number is assigned when it
// is mounted, so a reboot changes it while the folder, its inode and its contents are untouched (see
// TaskGeneration.SameInstanceAs). Compare with Matches or sameArchive, never with ==.
type CompletionFingerprint struct {
	Device      uint64 `json:"device"`
	Inode       uint64 `json:"inode"`
	ChangeSec   int64  `json:"change_sec"`
	ChangeNsec  int64  `json:"change_nsec"`
	Receipt     string `json:"receipt,omitempty"`
	ReceiptBusy bool   `json:"receipt_busy,omitempty"`
	Tree        string `json:"tree"`
	// TreeFormat is the version of the Tree digest (completionTreeFormat); a fingerprint of another
	// is refused (checkCompletionTreeFormat), since its Tree cannot be compared.
	TreeFormat int `json:"tree_format,omitempty"`

	// walk is the live tree Tree was computed from; nil for a recorded fingerprint. Its presence
	// also keeps the type from being compared with ==, which would compare the device.
	walk []completionTreeEntry
}

const completionTreeFormat = 1

// completionTreeEntry is one path below a task folder, with the metadata the tree digest binds.
type completionTreeEntry struct {
	rel       string
	mode      uint32
	size      int64
	inode     uint64
	sec, nsec int64
}

// Matches reports whether live is the completion that recorded captured: the same archive, and the
// same receipt state.
func (recorded CompletionFingerprint) Matches(live CompletionFingerprint) bool {
	return recorded.sameArchive(live) && recorded.Receipt == live.Receipt && recorded.ReceiptBusy == live.ReceiptBusy
}

// sameArchive reports whether live shows the folder recorded showed — its inode, its change time
// and every path below it — whatever device number the volume carries now.
func (recorded CompletionFingerprint) sameArchive(live CompletionFingerprint) bool {
	return recorded.Inode == live.Inode && recorded.ChangeSec == live.ChangeSec && recorded.ChangeNsec == live.ChangeNsec &&
		recorded.TreeFormat == live.TreeFormat && recorded.Tree == live.Tree
}

// checkCompletionTreeFormat refuses a fingerprint whose tree digest has another format: it would
// read as a changed task, which recovery acts on.
func checkCompletionTreeFormat(fingerprint CompletionFingerprint, what string) error {
	if fingerprint.TreeFormat == completionTreeFormat {
		return nil
	}
	return fmt.Errorf("%s holds a task completion fingerprint of tree format %d; this co:op reads tree format %d", what, fingerprint.TreeFormat, completionTreeFormat)
}

type CompletionWindowRecord struct {
	Baseline              map[string]CompletionFingerprint `json:"baseline"`
	AllowedDoneDepartures []string                         `json:"allowed_done_departures,omitempty"`
	ReviewWindow          bool                             `json:"review_window,omitempty"`
	ReviewSubjects        []string                         `json:"review_subjects,omitempty"`
	ReviewSubjectScoped   bool                             `json:"review_subject_scoped,omitempty"`
	PendingReview         *PendingReviewPlan               `json:"pending_review,omitempty"`
	WorkWindow            bool                             `json:"work_window,omitempty"`
	WorkSubject           string                           `json:"work_subject,omitempty"`
	BaselineMutations     []string                         `json:"baseline_mutations,omitempty"`
	RecoveredDepartures   []string                         `json:"recovered_departures,omitempty"`
	// OnlyTask is the one task the window of a close watches (beginTaskCompletionWindow), in whatever
	// state it is. A close moves no other folder, so that window reads no other task, and the windows
	// of loops and reviews keep auditing the whole archive. Empty for those: they watch every task.
	// A window that lost it would audit the whole archive against its one-task baseline, so the
	// index carrying it has its own version (completionWindowOneTaskVersion).
	OnlyTask string `json:"only_task,omitempty"`
}

type completionWindowIndex struct {
	Version int                               `json:"version"`
	Windows map[string]CompletionWindowRecord `json:"windows"`
}

type completionWindow struct {
	root   string
	id     string
	record CompletionWindowRecord
	live   *os.File
}

type CompletionWindowSet struct {
	windows []completionWindow
	scan    func(string, map[string]CompletionFingerprint, string) ([]QueuedTask, error)
	// movedOutside are the tasks FinishReview returned to in progress after a process outside the
	// loop moved them to done; they outlive Close so the loop can name them.
	movedOutside []string
	// queueSealed says the review box could not write any task queue (QueueSealed).
	queueSealed bool
}

// QueueSealed tells FinishReview that the review box could not write any task queue: its whole
// repository was mounted read-only (writes: tasks). Only then is a task that newly reached done
// during the review known to be a move by a process outside the loop. A review with a writable
// repository (writes: repo) mounts the queues read-only in its own box, but its project services
// bind the real workspace, so it could reach a queue through them, and its audit stays strict.
func (s *CompletionWindowSet) QueueSealed() {
	if s != nil {
		s.queueSealed = true
	}
}

// MovedOutside names the tasks FinishReview returned to in progress because a process outside the
// loop moved them to done while the review ran. The review's result on its own tasks stands.
func (s *CompletionWindowSet) MovedOutside() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.movedOutside)
}

// doneTasks returns the archived tasks a window audits: every task in done, or, for a window that
// watches only one task (CompletionWindowRecord.OnlyTask), that task when it is in done. That one is
// read alone, under its exact folder name, and an ID in two states is refused, as a whole read does.
func doneTasks(root, only string) ([]Item, error) {
	if only != "" {
		task, ok, err := exactTask(root, only)
		if err != nil || !ok || task.State != StateDone {
			return nil, err
		}
		return []Item{task}, nil
	}
	// Known by folder alone: a fingerprint binds task.md by its metadata and reads no text, so a pass
	// over the archive opens no archived task.md. changedDoneCompletions parses the ones it returns.
	items, err := ReadOpenTaskTree(root)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(task Item) bool { return task.State != StateDone }), nil
}

func snapshotDoneCompletions(root, only string) (map[string]CompletionFingerprint, error) {
	snapshot := map[string]CompletionFingerprint{}
	archive, err := readDoneArchive(root, only)
	if err != nil {
		return nil, err
	}
	for i, task := range archive.items {
		snapshot[task.ID] = archive.fingerprints[i]
	}
	return snapshot, nil
}

// completionFingerprints is CompletionFingerprintFor of each of items, in their order, a few at a
// time: a window opens and closes over every archived task, and each one costs its receipt's lock
// and a walk of its folder. items are all in done, which is opened once for the pass.
func completionFingerprints(root string, items []Item) ([]CompletionFingerprint, error) {
	if len(items) == 0 {
		return nil, nil
	}
	done, err := openStateFolder(filepath.Join(root, StateDone))
	if err != nil {
		return nil, err
	}
	defer done.Close()
	leases, err := openQueueLeases(root)
	if err != nil {
		return nil, err
	}
	defer leases.Close()
	fingerprints, errs := make([]CompletionFingerprint, len(items)), make([]error, len(items))
	var readers sync.WaitGroup
	const workers = 4
	for start := range workers {
		readers.Go(func() {
			for i := start; i < len(items); i += workers {
				receipt, busy := receiptNonce(leases.inspectReceipt(items[i]))
				fingerprints[i], errs[i] = completionFingerprintIn(done, items[i], receipt, busy)
			}
		})
	}
	readers.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return fingerprints, nil
}

func CompletionFingerprintFor(root string, task Item) (CompletionFingerprint, error) {
	receipt, busy := receiptNonce(inspectTaskCompletionReceipt(root, task))
	return completionFingerprintWithReceipt(task, receipt, busy)
}

// receiptNonce turns what inspectTaskCompletionReceipt returns into what a fingerprint records: the
// receipt's nonce, empty when the task has no valid one, and whether another process held its lock.
func receiptNonce(accepted leaseCompletionReceipt, valid, busy bool) (string, bool) {
	if !valid {
		return "", busy
	}
	return accepted.Nonce, busy
}

// PendingTaskFingerprint binds the task itself while the local loop is
// waiting for approval. No completion receipt exists yet.
func PendingTaskFingerprint(item Item) (CompletionFingerprint, error) {
	return completionFingerprintWithReceipt(item, "", false)
}

func completionFingerprintWithReceipt(task Item, receipt string, receiptBusy bool) (CompletionFingerprint, error) {
	if task.Dir == "" {
		return CompletionFingerprint{}, errors.New("fingerprint task: no folder given") // never the working directory
	}
	state, err := openStateFolder(filepath.Dir(task.Dir))
	if err != nil {
		return CompletionFingerprint{}, err
	}
	defer state.Close()
	return completionFingerprintIn(state, task, receipt, receiptBusy)
}

// openStateFolder opens the state folder dir of a queue, a real folder and not a link, as
// OpenTaskMetadataRoot opens the task folders in it.
func openStateFolder(dir string) (*os.Root, error) {
	queue, err := openQueueRoot(filepath.Dir(dir))
	if err != nil {
		return nil, fmt.Errorf("open task state folder %s: %w", dir, err)
	}
	defer queue.Close()
	state, err := openRealSubroot(queue, filepath.Base(dir))
	if err != nil {
		return nil, fmt.Errorf("open task state folder %s: %w", dir, err)
	}
	return state, nil
}

// completionFingerprintIn is completionFingerprintWithReceipt for a task in the open folder state.
func completionFingerprintIn(state *os.Root, task Item, receipt string, receiptBusy bool) (CompletionFingerprint, error) {
	name := filepath.Base(task.Dir)
	info, err := state.Lstat(name)
	if err != nil {
		return CompletionFingerprint{}, fmt.Errorf("task completion path %q: %w", task.Dir, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ok {
		return CompletionFingerprint{}, fmt.Errorf("task completion path %q is not a real directory", task.Dir)
	}
	sec, nsec := statChangeTime(stat)
	walk, err := walkCompletionTree([]completionTreeEntry{}, state, name, "", info) // non-nil: see CompletionFingerprint.walk
	if err != nil {
		return CompletionFingerprint{}, fmt.Errorf("read task folder %s: %w", task.Dir, err)
	}
	return CompletionFingerprint{
		Device: uint64(stat.Dev), Inode: uint64(stat.Ino), ChangeSec: sec, ChangeNsec: nsec,
		Receipt: receipt, ReceiptBusy: receiptBusy, Tree: completionTreeDigest(walk),
		TreeFormat: completionTreeFormat, walk: walk,
	}, nil
}

func completionFingerprintLocked(task Item, lock crashCompletionLock) (CompletionFingerprint, error) {
	receipt, valid := lock.completionReceipt(task.Dir)
	if !valid {
		receipt.Nonce = ""
	}
	return completionFingerprintWithReceipt(task, receipt.Nonce, false)
}

// walkCompletionTree records the metadata that detects in-place writes below a done task without
// reading task contents. File ctime cannot be restored by the boxed provider, while sorted relative
// paths and inode/type/size metadata also bind adds, removals, replacements, links, and nested
// artifacts.
//
// It appends the entries below dir, a folder in state that listed described, to walk, each named by
// prefix and its name. Entries are looked up in the open folder that listed them, so a task costs
// one open for each folder in it and one lookup for each entry.
func walkCompletionTree(walk []completionTreeEntry, state *os.Root, dir, prefix string, listed os.FileInfo) ([]completionTreeEntry, error) {
	// O_NONBLOCK: a box can put a FIFO in a folder's place, and an open must not wait on it.
	folder, err := state.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	opened, err := folder.Stat()
	if err == nil && !os.SameFile(listed, opened) {
		err = fmt.Errorf("%s changed while it was read", dir)
	}
	var entries []os.FileInfo
	if err == nil {
		entries, err = folder.Readdir(-1)
	}
	if err := errors.Join(err, folder.Close()); err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	for _, info := range entries {
		rel := prefix + info.Name()
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("task completion child %q has unsupported file metadata", filepath.Join(dir, info.Name()))
		}
		sec, nsec := statChangeTime(stat)
		walk = append(walk, completionTreeEntry{rel: rel, mode: uint32(info.Mode()), size: info.Size(),
			inode: uint64(stat.Ino), sec: sec, nsec: nsec})
		if info.IsDir() {
			if walk, err = walkCompletionTree(walk, state, filepath.Join(dir, info.Name()), rel+"/", info); err != nil {
				return nil, err
			}
		}
	}
	return walk, nil
}

func completionTreeDigest(walk []completionTreeEntry) string {
	hash := sha256.New()
	for _, e := range walk {
		fmt.Fprintf(hash, "%d:%s\x00%d:%d:%d:%d:%d\x00", len(e.rel), e.rel, e.mode, e.size, e.inode, e.sec, e.nsec)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// doneArchive is one pass over the archived tasks a window audits (doneTasks): each with what it
// looks like now. One pass serves every window of a queue that audits the same tasks.
type doneArchive struct {
	root         string
	items        []Item
	fingerprints []CompletionFingerprint
}

func readDoneArchive(root, only string) (doneArchive, error) {
	items, err := doneTasks(root, only)
	if err != nil {
		return doneArchive{}, err
	}
	fingerprints, err := completionFingerprints(root, items)
	return doneArchive{root: root, items: items, fingerprints: fingerprints}, err
}

// changed returns the tasks that differ from baseline or are not in it, read in full, by id.
func (a doneArchive) changed(baseline map[string]CompletionFingerprint) ([]QueuedTask, error) {
	var changed []QueuedTask
	for i, task := range a.items {
		before, existed := baseline[task.ID]
		if !existed || completionFingerprintChanged(before, a.fingerprints[i]) {
			task, err := ParsedTask(task)
			if err != nil {
				return nil, err
			}
			changed = append(changed, QueuedTask{Root: a.root, Item: task})
		}
	}
	slices.SortFunc(changed, func(a, b QueuedTask) int { return strings.Compare(a.Item.ID, b.Item.ID) })
	return changed, nil
}

func changedDoneCompletions(root string, baseline map[string]CompletionFingerprint, only string) ([]QueuedTask, error) {
	archive, err := readDoneArchive(root, only)
	if err != nil {
		return nil, err
	}
	return archive.changed(baseline)
}

// changedInWindows is changedDoneCompletions for several windows of one queue, plus the tasks a
// window's record marks. The windows of loops and reviews audit the same whole archive, so one pass
// serves them all; a window of one task reads only that task.
func changedInWindows(root string) func(CompletionWindowRecord) ([]QueuedTask, error) {
	whole := sync.OnceValues(func() (doneArchive, error) { return readDoneArchive(root, "") })
	return func(record CompletionWindowRecord) ([]QueuedTask, error) {
		read := whole
		if record.OnlyTask != "" {
			read = func() (doneArchive, error) { return readDoneArchive(root, record.OnlyTask) }
		}
		archive, err := read()
		if err != nil {
			return nil, err
		}
		changed, err := archive.changed(record.Baseline)
		if err != nil {
			return nil, err
		}
		return markedCompletionCandidates(root, changed, record.BaselineMutations)
	}
}

type completionCandidateKind uint8

const (
	completionCandidateUnchanged completionCandidateKind = iota
	completionCandidateReplay
	completionCandidateMutation
)

func completionFingerprintChanged(before, current CompletionFingerprint) bool {
	return !before.sameArchive(current) || before.Receipt != current.Receipt ||
		before.ReceiptBusy || current.ReceiptBusy
}

func classifyCompletionCandidate(
	record CompletionWindowRecord,
	id string,
	current CompletionFingerprint,
) completionCandidateKind {
	if record.OnlyTask != "" && id != record.OnlyTask {
		// Recovery classifies every window's candidates against each window, and a task this
		// window never read is in no baseline of its own: the windows that read it judge it.
		return completionCandidateUnchanged
	}
	before, existed := record.Baseline[id]
	if !existed {
		return completionCandidateReplay
	}
	if !completionFingerprintChanged(before, current) &&
		!slices.Contains(record.BaselineMutations, id) {
		return completionCandidateUnchanged
	}
	// A fresh host receipt can supersede a crash-persisted mutation marker. A window whose
	// baseline already carries that same receipt still proves any later metadata mutation.
	if current.Receipt != "" && (before.ReceiptBusy || before.Receipt != current.Receipt) {
		return completionCandidateReplay
	}
	// Trusted reopen invalidates the old receipt before moving the folder. If the controller dies
	// in that gap, startup must finish the intended departure instead of blessing the old archive.
	if current.Receipt == "" && completionWindowAllowsDoneDeparture(record, id) {
		return completionCandidateReplay
	}
	return completionCandidateMutation
}

// BaselineMutationError reports archived tasks whose files changed while a completion window that
// already counted them as done was left behind. Recovery has settled by the time it is returned:
// the window is gone and each task's completion receipt is cleared, so the tasks stay in done
// without one. It is a report, not a blocked state: a retry finds nothing left to recover.
type BaselineMutationError struct {
	IDs []string
}

func (e *BaselineMutationError) Error() string {
	return fmt.Sprintf(
		"archived task metadata changed before completion-window recovery for %s; "+
			"the tasks were already in the window baseline and remain done — inspect or restore "+
			"their task metadata manually",
		strings.Join(e.IDs, ", "),
	)
}

func baselineCompletionMutationError(tasks []QueuedTask) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].Item.ID
	}
	return &BaselineMutationError{IDs: ids}
}

// OnlyBaselineMutations returns the archived tasks err reports when every error in it is a
// BaselineMutationError, and nil when err holds anything else: a recovery that could not finish
// must still stop its caller.
func OnlyBaselineMutations(err error) []string {
	var ids []string
	var walk func(error) bool
	walk = func(err error) bool {
		if err == nil {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				if !walk(inner) {
					return false
				}
			}
			return true
		}
		report, ok := err.(*BaselineMutationError)
		if !ok {
			return false
		}
		ids = append(ids, report.IDs...)
		return true
	}
	if err == nil || !walk(err) || len(ids) == 0 {
		return nil
	}
	return slices.Compact(slices.Sorted(slices.Values(ids)))
}

// invalidateStaleCandidateReceipts removes the receipt of each archived task whose folder changed
// since the window began, and returns the nonce of every receipt it removed, by task id: the one
// proof left that the host had accepted that completion (changedArchiveCompletionReopen).
func invalidateStaleCandidateReceipts(root string, baseline map[string]CompletionFingerprint, candidates []QueuedTask) (map[string]string, error) {
	cleared := map[string]string{}
	var errs []error
	for _, candidate := range candidates {
		if candidate.Root != root {
			continue
		}
		before, existed := baseline[candidate.Item.ID]
		if !existed || before.Receipt == "" {
			continue
		}
		current, err := CompletionFingerprintFor(root, candidate.Item)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !before.sameArchive(current) && current.Receipt == before.Receipt && !current.ReceiptBusy {
			removed, clearErr := clearTaskCompletionReceiptIfMatches(root, candidate.Item, before.Receipt)
			if removed && clearErr == nil {
				cleared[candidate.Item.ID] = before.Receipt
			}
			errs = append(errs, clearErr)
		}
	}
	return cleared, errors.Join(errs...)
}

func completionWindowAllowsDoneDeparture(record CompletionWindowRecord, id string) bool {
	return slices.Contains(record.AllowedDoneDepartures, id)
}

func CompletionWindowIndexName(root string) (string, error) {
	key, err := LeaseAuthorityKey(root, completionWindowIndexID)
	return key + ".windows.json", err
}

func ReadCompletionWindowIndex(root string) (completionWindowIndex, error) {
	name, err := CompletionWindowIndexName(root)
	if err != nil {
		return completionWindowIndex{}, err
	}
	var index completionWindowIndex
	ok, err := readLeaseRecord(name, &index)
	if err != nil {
		return completionWindowIndex{}, fmt.Errorf("read completion window index: %w", err)
	}
	if !ok {
		return completionWindowIndex{Version: completionWindowVersion, Windows: map[string]CompletionWindowRecord{}}, nil
	}
	if index.Version != completionWindowVersion && index.Version != completionWindowOneTaskVersion {
		return completionWindowIndex{}, fmt.Errorf("completion window index %q has unsupported version %d", name, index.Version)
	}
	if index.Windows == nil {
		return completionWindowIndex{}, fmt.Errorf("completion window index %q is missing its windows map", name)
	}
	for id, record := range index.Windows {
		for task, fingerprint := range record.Baseline {
			if err := checkCompletionTreeFormat(fingerprint, fmt.Sprintf("completion window %q in %q (task %s)", id, name, task)); err != nil {
				return completionWindowIndex{}, err
			}
		}
		if record.PendingReview != nil {
			if !record.ReviewWindow {
				return completionWindowIndex{}, fmt.Errorf("completion window %q has pending review outside a review stage", id)
			}
			if err := validatePendingReviewPlan(*record.PendingReview); err != nil {
				return completionWindowIndex{}, fmt.Errorf("completion window %q has invalid pending review: %w", id, err)
			}
		}
	}
	return index, nil
}

func writeCompletionWindowIndex(root string, index completionWindowIndex) error {
	index.Version = completionWindowVersion
	for _, record := range index.Windows {
		if record.OnlyTask != "" {
			index.Version = completionWindowOneTaskVersion
			break
		}
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if len(data)+1 > completionWindowIndexLimit {
		return fmt.Errorf("completion window index exceeds %d bytes", completionWindowIndexLimit)
	}
	name, err := CompletionWindowIndexName(root)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	return AtomicWriteTaskFile(registry, name, append(data, '\n'))
}

func lockCompletionWindowIndex(root string) (*os.File, completionWindowIndex, error) {
	file, err := lockLeaseAuthority(root, completionWindowIndexID, true, syscall.LOCK_EX)
	if err != nil {
		return nil, completionWindowIndex{}, err
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		_ = unlockLeaseFile(file)
		return nil, completionWindowIndex{}, err
	}
	return file, index, nil
}

func BeginCompletionWindows(hosts []string) (*CompletionWindowSet, error) {
	return beginCompletionWindowsWithPolicy(hosts, nil, nil, false, nil, "")
}

// beginTaskCompletionWindow opens the window of a close of task id, which watches that task alone
// (CompletionWindowRecord.OnlyTask), so a close reads no other archived task.
func beginTaskCompletionWindow(root, id string) (*CompletionWindowSet, error) {
	return beginCompletionWindowsWithPolicy([]string{root}, nil, nil, false, nil, id)
}

func duplicateReviewTaskIDs(hosts, ids []string) ([]string, error) {
	duplicates, err := aggregateDuplicateTaskIDs(hosts)
	if err != nil {
		return nil, err
	}
	var relevant []string
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		if slices.Contains(duplicates, id) {
			relevant = append(relevant, id)
		}
	}
	return relevant, nil
}

// BeginReviewCompletionWindows opens review-stage windows bound to the exact task ids under
// review, persisting the subject set in the journal record so FinishReview and crash replay
// apply the same scope: subjects stay strict, other completions are classified by ownership.
// ReviewWindow stays explicit because an empty unscoped subject list is strict for preflight/verify,
// while ReviewSubjectScoped preserves concurrent-host semantics if authoritative deletion later
// removes the last id from a subject-scoped review.
func BeginReviewCompletionWindows(hosts, subjects []string) (*CompletionWindowSet, error) {
	return beginReviewCompletionWindows(hosts, subjects, nil)
}

// BeginReviewCompletionWindowsWithPending persists the cohort plan in the crash journal. A
// trusted non-subject completion can then acquire review debt while it still owns its task receipt
// lock, before this review window can retire.
func BeginReviewCompletionWindowsWithPending(hosts, subjects []string, plan PendingReviewPlan) (*CompletionWindowSet, error) {
	if err := validatePendingReviewPlan(plan); err != nil {
		return nil, err
	}
	return beginReviewCompletionWindows(hosts, subjects, &plan)
}

func beginReviewCompletionWindows(hosts, subjects []string, plan *PendingReviewPlan) (*CompletionWindowSet, error) {
	duplicates, err := duplicateReviewTaskIDs(hosts, subjects)
	if err != nil {
		return nil, err
	}
	if len(duplicates) > 0 {
		return nil, fmt.Errorf("review subject id(s) %s exist in multiple task queues", strings.Join(duplicates, ", "))
	}
	return beginCompletionWindowsWithPolicy(hosts, nil, subjects, true, plan, "")
}

// BeginWorkCompletionWindows journals the exact leased task. A work box cannot change its own
// subject's completion state outside the normal finalization path, but a host-receipted move of a
// different archived task is concurrent queue activity rather than box ownership churn.
func BeginWorkCompletionWindows(hosts []string, subject string) (*CompletionWindowSet, error) {
	if subject == "" {
		return nil, errors.New("work completion window is missing its assigned subject")
	}
	duplicates, err := duplicateReviewTaskIDs(hosts, []string{subject})
	if err != nil {
		return nil, err
	}
	if len(duplicates) > 0 {
		return nil, fmt.Errorf("work subject id(s) %s exist in multiple task queues", strings.Join(duplicates, ", "))
	}
	return beginCompletionWindowsWithPolicy(hosts, nil, nil, false, nil, "", subject)
}

func beginCompletionWindowsAllowingTasks(hosts, taskIDs []string) (*CompletionWindowSet, error) {
	return beginCompletionWindowsWithPolicy(hosts, taskIDs, nil, false, nil, "")
}

func beginCompletionWindowsWithPolicy(hosts, allowedDoneDepartures, reviewSubjects []string, reviewWindow bool, pendingReview *PendingReviewPlan, onlyTask string, workSubjects ...string) (*CompletionWindowSet, error) {
	if len(hosts) == 0 {
		return &CompletionWindowSet{}, nil
	}
	id := newSupervisorID()
	set := &CompletionWindowSet{}
	for _, root := range hosts {
		// Snapshot and register under one index critical section. Task deletion uses the same
		// boundary, so a window cannot capture a task before deletion and register that stale
		// baseline after deletion has purged the index.
		indexFile, index, err := lockCompletionWindowIndex(root)
		if err != nil {
			return nil, errors.Join(err, set.Close())
		}
		baseline, err := snapshotDoneCompletions(root, onlyTask)
		if err != nil {
			return nil, errors.Join(err, unlockLeaseFile(indexFile), set.Close())
		}
		// The window's lock name embeds a freshly minted supervisor id, so nothing else can own it:
		// on any failure to take it — including a failure to open it — the record is ours to remove.
		live, err := lockLeaseAuthority(root, completionWindowLockPrefix+id, true, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			removeErr := removeLeaseAuthorityLock(root, completionWindowLockPrefix+id)
			return nil, errors.Join(err, removeErr, unlockLeaseFile(indexFile), set.Close())
		}
		record := CompletionWindowRecord{
			Baseline:              baseline,
			AllowedDoneDepartures: slices.Compact(slices.Sorted(slices.Values(allowedDoneDepartures))),
			ReviewWindow:          reviewWindow,
			ReviewSubjects:        slices.Compact(slices.Sorted(slices.Values(reviewSubjects))),
			ReviewSubjectScoped:   len(reviewSubjects) > 0,
			OnlyTask:              onlyTask,
		}
		if pendingReview != nil {
			plan := clonePendingReviewPlan(*pendingReview)
			record.PendingReview = &plan
		}
		if len(workSubjects) == 1 {
			record.WorkWindow, record.WorkSubject = true, workSubjects[0]
		}
		index.Windows[id] = record
		writeErr := writeCompletionWindowIndex(root, index)
		unlockErr := unlockLeaseFile(indexFile)
		if writeErr != nil {
			liveUnlockErr := unlockLeaseFile(live)
			var removeErr error
			if liveUnlockErr == nil {
				removeErr = removeLeaseAuthorityLock(root, completionWindowLockPrefix+id)
			}
			return nil, errors.Join(writeErr, unlockErr, liveUnlockErr, removeErr, set.Close())
		}
		if unlockErr != nil {
			return nil, errors.Join(unlockErr, unlockLeaseFile(live), set.Close())
		}
		set.windows = append(set.windows, completionWindow{root: root, id: id, record: record, live: live})
	}
	return set, nil
}

func (s *CompletionWindowSet) AuditDoneCandidates(assigned QueuedTask) ([]QueuedTask, []string, error) {
	return s.auditDoneCandidates(assigned, nil, nil)
}

// auditDoneCandidates uses the review's classifications only to select recovery diagnostics.
// Ownership checks and receipt invalidation are the same for every candidate.
func (s *CompletionWindowSet) auditDoneCandidates(assigned QueuedTask, changedArchive, outside func(QueuedTask) bool) ([]QueuedTask, []string, error) {
	candidates, err := s.candidates()
	if err != nil {
		return nil, nil, err
	}
	cleared := map[[2]string]string{} // by queue root and task id
	for _, window := range s.windows {
		removed, err := invalidateStaleCandidateReceipts(window.root, window.record.Baseline, candidates)
		if err != nil {
			return candidates, nil, err
		}
		for id, nonce := range removed {
			cleared[[2]string{window.root, id}] = nonce
		}
	}
	// A changed archive whose receipt this audit just removed may be a completion the host accepted
	// at the commit still at HEAD. Only a review that carries its cohort's plan knows the checkout
	// that commit is in; any other window grants nothing.
	var accepted func(QueuedTask, *os.File) (AuditReopenRecord, bool)
	if plan, planned, err := s.pendingReviewPlan(); err == nil && planned {
		accepted = func(task QueuedTask, authority *os.File) (AuditReopenRecord, bool) {
			nonce := cleared[[2]string{task.Root, task.Item.ID}]
			return changedArchiveCompletionReopen(plan.Workspace, task.Root, task.Item.ID, nonce, authority)
		}
	}
	rejected, err := rejectUnownedCompletions(candidates, assigned, changedArchive, outside, accepted)
	return candidates, rejected, err
}

// arrived reports a task that was not in done when its queue's window began. One already archived
// that changed there is not a move, and keeps the strict path.
func (s *CompletionWindowSet) arrived(task QueuedTask) bool {
	for _, window := range s.windows {
		if window.root == task.Root {
			_, archived := window.record.Baseline[task.Item.ID]
			return !archived
		}
	}
	return false
}

// ConcurrentHostCompletions names new arrivals whose host close accepted exactly the binding
// still reachable at head. A receipt alone is insufficient: box task tools also mint receipts.
// Ambiguous IDs, baseline archives, missing proof and unreadable history grant no exception.
func (s *CompletionWindowSet) ConcurrentHostCompletions(repo, head string, candidates []QueuedTask) []string {
	counts := map[string]int{}
	for _, task := range candidates {
		counts[task.Item.ID]++
	}
	proofs := map[string]string{}
	for _, task := range candidates {
		if counts[task.Item.ID] != 1 || task.Item.State != StateDone || !s.arrived(task) {
			continue
		}
		receipt, valid, _ := inspectTaskCompletionReceipt(task.Root, task.Item)
		if valid && receipt.HostCommit != "" {
			proofs[task.Item.ID] = receipt.HostCommit
		}
	}
	if len(proofs) == 0 {
		return nil
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok {
		return nil
	}
	var concurrent []string
	for id, commit := range proofs {
		if shas := bindings[id]; len(shas) == 1 && shas[0] == commit {
			concurrent = append(concurrent, id)
		}
	}
	slices.Sort(concurrent)
	return concurrent
}

func completionWindowBaselineChanges(root string, record CompletionWindowRecord) ([]Item, []string, error) {
	// A window of one task holds at most that task in its baseline: look it up alone.
	lookup := func(id string) (Item, bool, error) { return exactTask(root, id) }
	if record.OnlyTask == "" {
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, nil, err
		}
		currentByID := map[string]Item{}
		for _, task := range items {
			currentByID[task.ID] = task
		}
		lookup = func(id string) (Item, bool, error) {
			task, ok := currentByID[id]
			return task, ok, nil
		}
	}
	var departed []Item
	var missing []string
	for id := range record.Baseline {
		current, ok, err := lookup(id)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			missing = append(missing, id)
			continue
		}
		if current.State != StateDone {
			departed = append(departed, current)
		}
	}
	slices.SortFunc(departed, func(a, b Item) int { return strings.Compare(a.ID, b.ID) })
	slices.Sort(missing)
	return departed, missing, nil
}

func completionWindowDepartures(root string, record CompletionWindowRecord) ([]string, error) {
	departed, missing, err := completionWindowBaselineChanges(root, record)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("task(s) %s left the queue during this completion window; restore the missing task folder to a lifecycle state, then re-run `coop loop`", strings.Join(missing, ", "))
	}
	var disallowed []string
	for _, task := range departed {
		if slices.Contains(record.RecoveredDepartures, task.ID) {
			continue
		}
		if record.WorkWindow {
			if task.ID == record.WorkSubject {
				disallowed = append(disallowed, task.ID)
				continue
			}
			before := record.Baseline[task.ID]
			departure, ok, err := readTrustedDoneDeparture(root, task.ID)
			if err != nil {
				return nil, fmt.Errorf("read trusted departure for task %s: %w", task.ID, err)
			}
			if before.Receipt == "" || before.ReceiptBusy || !ok || !slices.Contains(departure.Nonces, before.Receipt) {
				disallowed = append(disallowed, task.ID)
			}
			continue
		}
		if !completionWindowAllowsDoneDeparture(record, task.ID) {
			disallowed = append(disallowed, task.ID)
		}
	}
	return disallowed, nil
}

func (s *CompletionWindowSet) Departures() ([]string, error) {
	if s == nil {
		return nil, nil
	}
	var departed []string
	for _, window := range s.windows {
		ids, err := window.departures()
		if err != nil {
			return nil, err
		}
		departed = append(departed, ids...)
	}
	slices.Sort(departed)
	return slices.Compact(departed), nil
}

// departures is completionWindowDepartures for the window as the index holds it now. `coop tasks
// rm` deletes a task from every window's stored baseline under the index lock before it deletes the
// folder, so a task gone from the stored baseline left by host authority, not out of the window's
// sight. The index sits in the host-only lease registry no box can write. A window the index no
// longer holds keeps its own baseline, so a missing task still fails closed.
func (w completionWindow) departures() (_ []string, err error) {
	indexFile, index, err := lockCompletionWindowIndex(w.root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, unlockLeaseFile(indexFile)) }()
	record := w.record
	if stored, ok := index.Windows[w.id]; ok {
		record.Baseline = maps.Clone(record.Baseline)
		maps.DeleteFunc(record.Baseline, func(id string, _ CompletionFingerprint) bool {
			_, kept := stored.Baseline[id]
			return !kept
		})
	}
	return completionWindowDepartures(w.root, record)
}

// BaselineDoneIDs returns every task id that was already archived (in 99_done) when this window's
// baseline snapshot was captured — for the work window (BeginWorkCompletionWindows), that snapshot is
// taken before the box is even launched, so it is queue state the box could not have influenced.
// internal/loop folds this into the foreign-binding touched set: a Coop-Task trailer naming an already
// archived task is always authority-touching, even when that task's folder never moves during the
// iteration, because an archived task's history is meant to be closed — a forged extra commit
// corrupts that closed record without needing to touch its folder at all. See unbindableTasks and
// .agent/kb/loop-range-rejects-outside-commits.md.
func (s *CompletionWindowSet) BaselineDoneIDs() map[string]bool {
	ids := map[string]bool{}
	if s == nil {
		return ids
	}
	for _, window := range s.windows {
		for id := range window.record.Baseline {
			ids[id] = true
		}
	}
	return ids
}

func (s *CompletionWindowSet) candidates() ([]QueuedTask, error) {
	if s == nil {
		return nil, nil
	}
	var candidates []QueuedTask
	scan := s.scan
	if scan == nil {
		scan = changedDoneCompletions
	}
	for _, window := range s.windows {
		changed, err := scan(window.root, window.record.Baseline, window.record.OnlyTask)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, changed...)
	}
	slices.SortFunc(candidates, func(a, b QueuedTask) int {
		if byID := strings.Compare(a.Item.ID, b.Item.ID); byID != 0 {
			return byID
		}
		return strings.Compare(a.Root, b.Root)
	})
	return candidates, nil
}

func (s *CompletionWindowSet) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	for i := range s.windows {
		window := &s.windows[i]
		indexFile, index, err := lockCompletionWindowIndex(window.root)
		if err == nil {
			delete(index.Windows, window.id)
			writeErr := writeCompletionWindowIndex(window.root, index)
			err = errors.Join(writeErr, unlockLeaseFile(indexFile))
			if writeErr == nil {
				unlockErr := unlockLeaseFile(window.live)
				err = errors.Join(err, unlockErr)
				if unlockErr == nil {
					err = errors.Join(err, removeLeaseAuthorityLock(window.root, completionWindowLockPrefix+window.id))
				}
				window.live = nil
			}
		}
		if window.live != nil {
			err = errors.Join(err, unlockLeaseFile(window.live))
			window.live = nil
		}
		errs = append(errs, err)
	}
	s.windows = nil
	return errors.Join(errs...)
}

// Abandon releases liveness while retaining the durable record. Startup can then replay the same
// window; Close is reserved for an audit whose every candidate was accepted or restored.
func (s *CompletionWindowSet) Abandon() error {
	if s == nil {
		return nil
	}
	var errs []error
	for i := range s.windows {
		if s.windows[i].live != nil {
			errs = append(errs, unlockLeaseFile(s.windows[i].live))
			s.windows[i].live = nil
		}
	}
	s.windows = nil
	return errors.Join(errs...)
}

func (s *CompletionWindowSet) rejectAndClose(assigned QueuedTask) error {
	_, rejected, err := s.AuditDoneCandidates(assigned)
	if err != nil {
		return errors.Join(err, s.Abandon())
	}
	departed, err := s.Departures()
	if err != nil {
		return errors.Join(err, s.Abandon())
	}
	var ownershipErr error
	if len(rejected) > 0 {
		ownershipErr = UnownedCompletionError(rejected, nil)
	}
	var departureErr error
	if len(departed) > 0 {
		departureErr = fmt.Errorf("completion ownership changed: archived task(s) %s left done during a stage that may not reopen them", strings.Join(departed, ", "))
	}
	return errors.Join(ownershipErr, departureErr, s.Close())
}

func classifyReviewCompletionCandidates(candidates []QueuedTask, rejected, subjectIDs []string, subjectScoped bool) (changed, concurrent []string) {
	subjects := make(map[string]bool, len(subjectIDs))
	for _, id := range subjectIDs {
		subjects[id] = true
	}
	rejectedSet := make(map[string]bool, len(rejected))
	for _, id := range rejected {
		rejectedSet[id] = true
	}
	for _, candidate := range candidates {
		switch id := candidate.Item.ID; {
		case (!subjectScoped && len(subjects) == 0) || subjects[id]:
			changed = append(changed, id)
		case !rejectedSet[id]:
			concurrent = append(concurrent, id)
		}
	}
	return slices.Compact(changed), slices.Compact(concurrent) // candidates are sorted by id
}

func (s *CompletionWindowSet) reviewScope() (hosts, subjectIDs []string, subjectScoped bool) {
	for _, window := range s.windows {
		hosts = append(hosts, window.root)
		subjectIDs = append(subjectIDs, window.record.ReviewSubjects...)
		subjectScoped = subjectScoped || window.record.ReviewSubjectScoped || len(window.record.ReviewSubjects) > 0
	}
	return slices.Compact(slices.Sorted(slices.Values(hosts))),
		slices.Compact(slices.Sorted(slices.Values(subjectIDs))),
		subjectScoped
}

func (s *CompletionWindowSet) pendingReviewPlan() (PendingReviewPlan, bool, error) {
	var plan PendingReviewPlan
	found := false
	for _, window := range s.windows {
		if window.record.PendingReview == nil {
			continue
		}
		if found && !pendingReviewPlanEqual(plan, *window.record.PendingReview) {
			return PendingReviewPlan{}, false, errors.New("completion windows have different pending-review plans")
		}
		plan = clonePendingReviewPlan(*window.record.PendingReview)
		found = true
	}
	return plan, found, nil
}

// auditReview applies one snapshot comparison without closing the journal. scanErr means the
// comparison itself could not be trusted and the live window must be abandoned for replay;
// reviewErr is a completed comparison that found lifecycle or ownership churn. moved are the tasks
// a process outside the loop put in done, restored without failing the review.
func (s *CompletionWindowSet) auditReview(hosts, subjectIDs []string, subjectScoped bool) (concurrent, moved []string, scanErr, reviewErr error) {
	changedArchive := func(task QueuedTask) bool {
		if slices.Contains(subjectIDs, task.Item.ID) {
			return true
		}
		for _, window := range s.windows {
			if window.root == task.Root {
				before := window.record.Baseline[task.Item.ID]
				return before.Receipt != "" && !before.ReceiptBusy
			}
		}
		return false
	}
	// Under a subject contract, a task restored here that reached done during a review whose box
	// could not write any queue (QueueSealed) was moved by a process outside the loop: that box
	// mounts the repository read-only and gets no task tools. The verdict covers only the subjects,
	// which stay strict, so it stands and the task is named. A window without subjects (preflight,
	// rebase) or a review with a writable repository stays strict for every task.
	var outside func(QueuedTask) bool
	if subjectScoped && s.queueSealed {
		outside = func(task QueuedTask) bool { return !slices.Contains(subjectIDs, task.Item.ID) && s.arrived(task) }
	}
	candidates, rejected, err := s.auditDoneCandidates(QueuedTask{}, changedArchive, outside)
	if err != nil {
		return nil, nil, err, nil
	}
	changed, concurrent := classifyReviewCompletionCandidates(candidates, rejected, subjectIDs, subjectScoped)
	// A subject or previously receipted archive restored here changed while the review ran: a host note
	// appended to its log.md is enough, since the completion fingerprint binds ctime. Nobody needs
	// to have moved it, so it is reported once as the archive change it is, not also as an unleased
	// completion and a lifecycle change.
	var restored, folders, reclosable, unowned []string
	for _, candidate := range candidates {
		switch id := candidate.Item.ID; {
		case !slices.Contains(rejected, id):
		case changedArchive(candidate):
			restored, folders = append(restored, id), append(folders, candidate.Item.Dir)
			// The restore gave it the authority to close again over its accepted commit
			// (changedArchiveCompletionReopen), so the loop closes it and a person need not.
			if record, ok, err := ReadAuditReopenRecord(candidate.Root, id); err == nil && ok && record.Interrupted {
				reclosable = append(reclosable, id)
			}
		case outside != nil && outside(candidate):
			moved = append(moved, id)
		default:
			unowned = append(unowned, id)
		}
	}
	others := func(ids []string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
			return slices.Contains(restored, id) || slices.Contains(moved, id)
		})
	}
	var archiveErr error
	if len(folders) > 0 {
		way := "Verify the tasks are finished, close each again from the host with `coop tasks done <id>` while no loop is running, then run `coop loop`"
		switch {
		case len(reclosable) == len(folders):
			way = "co:op had accepted each task's commit, which is still HEAD: run the loop again, and its worker verifies that commit and closes the task again without a new commit"
		case len(reclosable) > 0:
			way += ". Leave " + strings.Join(reclosable, ", ") + " to the loop: co:op had accepted its commit, which is still HEAD, and the loop's worker closes it again without a new commit"
		}
		archiveErr = fmt.Errorf("the archive changed during the review: task folder(s) %s changed after it started. The loop fails closed and restored their completions to in_progress. %s", strings.Join(folders, ", "), way)
	}
	var changedErr error
	if changed := others(changed); len(changed) > 0 {
		changedErr = fmt.Errorf("review completion set changed for %s", strings.Join(changed, ", "))
	}
	var ownershipErr error
	if len(unowned) > 0 {
		ownershipErr = UnownedCompletionError(unowned, nil)
	}
	relevant := slices.Clone(subjectIDs)
	for _, candidate := range candidates {
		relevant = append(relevant, candidate.Item.ID)
	}
	var duplicateErr error
	duplicates, err := duplicateReviewTaskIDs(hosts, relevant)
	if err != nil {
		return nil, moved, err, nil
	}
	if len(duplicates) > 0 {
		duplicateErr = fmt.Errorf("review task id(s) %s became ambiguous across task queues", strings.Join(duplicates, ", "))
	}
	departed, departureErr := s.Departures()
	if departed = others(departed); departureErr == nil && len(departed) > 0 {
		departureErr = fmt.Errorf("review task lifecycle changed for %s; reviews must report verdicts for host application", strings.Join(departed, ", "))
	}
	return concurrent, moved, nil, errors.Join(archiveErr, changedErr, ownershipErr, duplicateErr, departureErr)
}

// FinishReview closes a review-stage window, scoping strictness to the exact subjects the
// window recorded at begin. Any completion churn on a subject fails closed, as does a
// completion no host authority finalized (rejected as unowned and restored). A non-subject
// completion that survives ownership rejection was finalized by a parallel host controller —
// concurrent host activity, not this review's mutation — so it is returned to the caller for
// the next review round's baseline instead of failing the run. A pending-review-aware window
// enrolls every such completion before retiring its durable journal. The second scan narrows the
// handoff and trusted completion itself consults the same journal while holding task authority,
// so a completion crossing that handoff publishes its own debt before its receipt.
// Tolerance exists ONLY under an explicit subject contract: a window with no recorded subjects
// and no persisted subject-scoped marker (preflight, a subject-free verify) stays fully strict.
// Under that contract, and when the review box could not write the queue (QueueSealed), a task
// moved to done without host authority is restored and named in MovedOutside, not failed: the
// review box cannot have moved it.
func (s *CompletionWindowSet) FinishReview() ([]string, error) {
	hosts, subjectIDs, subjectScoped := s.reviewScope()
	concurrent, moved, scanErr, reviewErr := s.auditReview(hosts, subjectIDs, subjectScoped)
	s.movedOutside = moved
	if scanErr != nil {
		return nil, errors.Join(scanErr, s.Abandon())
	}
	if reviewErr != nil {
		return nil, errors.Join(reviewErr, s.Close())
	}
	afterInitial, moved, scanErr, reviewErr := s.auditReview(hosts, subjectIDs, subjectScoped)
	s.movedOutside = slices.Compact(slices.Sorted(slices.Values(append(s.movedOutside, moved...))))
	if err := errors.Join(scanErr, reviewErr); err != nil {
		return nil, errors.Join(err, s.Abandon())
	}
	concurrent = slices.Compact(slices.Sorted(slices.Values(append(concurrent, afterInitial...))))
	plan, pending, err := s.pendingReviewPlan()
	if err != nil {
		return nil, errors.Join(err, s.Abandon())
	}
	if pending && len(concurrent) > 0 {
		if err := EnrollExistingPendingReviews(plan.Workspace, hosts, concurrent, plan); err != nil {
			return nil, errors.Join(fmt.Errorf("preserve concurrent pending final review: %w", err), s.Abandon())
		}
	}
	if err := s.Close(); err != nil {
		return nil, err
	}
	return concurrent, nil
}

type completionWindowRecovery struct {
	id         string
	record     CompletionWindowRecord
	live       *os.File
	candidates []QueuedTask
	replay     []QueuedTask
}

func markedCompletionCandidates(
	root string,
	candidates []QueuedTask,
	marked []string,
) ([]QueuedTask, error) {
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		seen[candidate.Item.ID] = true
	}
	for _, id := range marked {
		if seen[id] {
			continue
		}
		task, ok, err := CurrentTask(root, id)
		if err != nil {
			return nil, err
		}
		if ok && task.State == StateDone {
			candidates = append(candidates, QueuedTask{Root: root, Item: task})
			seen[id] = true
		}
	}
	slices.SortFunc(candidates, func(a, b QueuedTask) int {
		return strings.Compare(a.Item.ID, b.Item.ID)
	})
	return candidates, nil
}

func setRecordBaselineMutations(record *CompletionWindowRecord, protected map[string]bool) bool {
	var marked []string
	for id := range record.Baseline {
		if protected[id] {
			marked = append(marked, id)
		}
	}
	slices.Sort(marked)
	if slices.Equal(marked, record.BaselineMutations) {
		return false
	}
	record.BaselineMutations = marked
	return true
}

func recordRecoveredDepartures(record *CompletionWindowRecord, restored map[string]bool) bool {
	recovered := slices.Clone(record.RecoveredDepartures)
	for id := range record.Baseline {
		if restored[id] {
			recovered = append(recovered, id)
		}
	}
	recovered = slices.Compact(slices.Sorted(slices.Values(recovered)))
	if slices.Equal(recovered, record.RecoveredDepartures) {
		return false
	}
	record.RecoveredDepartures = recovered
	return true
}

type lockedCompletionCandidate struct {
	task        QueuedTask
	current     Item
	fingerprint CompletionFingerprint
	lock        crashCompletionLock
}

// lockCompletionCandidates closes classification's receipt race. Recovery derives its final
// disposition from these locked fingerprints, persists the matching journal evidence, and retains
// every lock until task mutation and journal retirement are durable.
func lockCompletionCandidates(
	root string,
	tasks map[string]QueuedTask,
) (map[string]lockedCompletionCandidate, error) {
	ids := slices.Sorted(maps.Keys(tasks))
	locked := make(map[string]lockedCompletionCandidate, len(ids))
	release := func() error {
		return releaseLockedCompletionCandidates(locked)
	}
	for _, id := range ids {
		candidate := tasks[id]
		lock, current, acquired, err := lockCrashCompletion(root, candidate.Item)
		if err != nil {
			return nil, errors.Join(
				fmt.Errorf("lock completion-window task %s: %w", id, err),
				release(),
			)
		}
		if !acquired {
			return nil, errors.Join(
				fmt.Errorf("completion-window task %s changed state or has an authoritative owner; retry recovery", id),
				release(),
			)
		}
		fingerprint, err := completionFingerprintLocked(current, lock)
		if err != nil {
			_ = lock.release()
			return nil, errors.Join(
				fmt.Errorf("fingerprint locked completion-window task %s: %w", id, err),
				release(),
			)
		}
		locked[id] = lockedCompletionCandidate{
			task: candidate, current: current, fingerprint: fingerprint, lock: lock,
		}
	}
	return locked, nil
}

func releaseLockedCompletionCandidates(locked map[string]lockedCompletionCandidate) error {
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(locked)) {
		errs = append(errs, locked[id].lock.release())
	}
	return errors.Join(errs...)
}

func verifyLockedCompletionCandidates(locked map[string]lockedCompletionCandidate) error {
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(locked)) {
		candidate := locked[id]
		current, err := completionFingerprintLocked(candidate.current, candidate.lock)
		if err != nil {
			errs = append(errs, fmt.Errorf("re-fingerprint locked completion-window task %s: %w", id, err))
			continue
		}
		if completionFingerprintChanged(candidate.fingerprint, current) {
			errs = append(errs, fmt.Errorf(
				"completion-window task %s metadata changed while recovery held task authority; retry recovery",
				id,
			))
		}
	}
	return errors.Join(errs...)
}

func ReconcileCompletionWindowsWithActivity(hosts []string) ([]string, error) {
	var concurrent []string
	var errs []error
	for _, root := range hosts {
		indexFile, index, err := lockCompletionWindowIndex(root)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		releaseRecoveries := func(recoveries []completionWindowRecovery, remove map[string]bool) error {
			var releaseErrs []error
			for _, recovery := range recoveries {
				unlockErr := unlockLeaseFile(recovery.live)
				releaseErrs = append(releaseErrs, unlockErr)
				if unlockErr == nil && remove[recovery.id] {
					releaseErrs = append(releaseErrs, removeLeaseAuthorityLock(
						root,
						completionWindowLockPrefix+recovery.id,
					))
				}
			}
			return errors.Join(releaseErrs...)
		}

		candidateTasks := map[string]QueuedTask{}
		var recoveries []completionWindowRecovery
		var acquireErrs []error
		changed := changedInWindows(root)
		for id, record := range index.Windows {
			live, lockErr := lockLeaseAuthority(root, completionWindowLockPrefix+id, true, syscall.LOCK_EX|syscall.LOCK_NB)
			if lockErr != nil {
				// A held window lock means a live owner is still replaying it; anything else is a
				// real failure to acquire and must be reported rather than silently skipped.
				if !errors.Is(lockErr, syscall.EWOULDBLOCK) && !errors.Is(lockErr, syscall.EAGAIN) {
					acquireErrs = append(acquireErrs, lockErr)
				}
				continue
			}
			candidates, candidateErr := changed(record)
			if candidateErr != nil {
				acquireErrs = append(acquireErrs, candidateErr, unlockLeaseFile(live))
				continue
			}
			for _, candidate := range candidates {
				candidateTasks[candidate.Item.ID] = candidate
			}
			recoveries = append(recoveries, completionWindowRecovery{
				id: id, record: record, live: live,
			})
		}
		if err := errors.Join(acquireErrs...); err != nil {
			errs = append(errs, err, releaseRecoveries(recoveries, nil), unlockLeaseFile(indexFile))
			continue
		}

		locked, lockErr := lockCompletionCandidates(root, candidateTasks)
		if lockErr != nil {
			errs = append(errs, lockErr, releaseRecoveries(recoveries, nil), unlockLeaseFile(indexFile))
			continue
		}

		// A candidate that appeared while the known set was being locked must be handled by the
		// next retry. Consuming a window from a partial locked set would reopen the same race.
		var stabilizationErrs []error
		stabilizationErrs = append(stabilizationErrs, verifyLockedCompletionCandidates(locked))
		changed = changedInWindows(root) // a fresh look, now that every candidate is locked
		for _, recovery := range recoveries {
			latest, latestErr := changed(recovery.record)
			if latestErr != nil {
				stabilizationErrs = append(stabilizationErrs, latestErr)
				continue
			}
			for _, candidate := range latest {
				if _, ok := locked[candidate.Item.ID]; !ok {
					stabilizationErrs = append(stabilizationErrs, fmt.Errorf(
						"completion-window task %s changed while recovery acquired task authority; retry recovery",
						candidate.Item.ID,
					))
				}
			}
		}
		if err := errors.Join(stabilizationErrs...); err != nil {
			errs = append(
				errs,
				err,
				releaseLockedCompletionCandidates(locked),
				releaseRecoveries(recoveries, nil),
				unlockLeaseFile(indexFile),
			)
			continue
		}

		replaySeen := map[string]bool{}
		unownedReplaySeen := map[string]bool{}
		mutationSeen := map[string]bool{}
		lockedIDs := slices.Sorted(maps.Keys(locked))
		for i := range recoveries {
			recoveries[i].candidates = nil
			recoveries[i].replay = nil
			for _, id := range lockedIDs {
				candidate := locked[id]
				switch classifyCompletionCandidate(recoveries[i].record, id, candidate.fingerprint) {
				case completionCandidateReplay:
					recoveries[i].candidates = append(recoveries[i].candidates, candidate.task)
					recoveries[i].replay = append(recoveries[i].replay, candidate.task)
					replaySeen[id] = true
					if candidate.fingerprint.Receipt == "" {
						unownedReplaySeen[id] = true
					}
				case completionCandidateMutation:
					recoveries[i].candidates = append(recoveries[i].candidates, candidate.task)
					mutationSeen[id] = true
				}
			}
		}

		protectedMutations := map[string]bool{}
		for id := range mutationSeen {
			// An unreceipted arrival was never accepted as an archive, so recovery restores it
			// even if a later overlapping baseline observed provider-written metadata.
			if !unownedReplaySeen[id] {
				protectedMutations[id] = true
			}
		}
		restored := map[string]bool{}
		for id := range replaySeen {
			if unownedReplaySeen[id] && !protectedMutations[id] {
				restored[id] = true
			}
		}

		indexChanged := false
		for i := range recoveries {
			if setRecordBaselineMutations(&recoveries[i].record, protectedMutations) {
				index.Windows[recoveries[i].id] = recoveries[i].record
				indexChanged = true
			}
			if recordRecoveredDepartures(&recoveries[i].record, restored) {
				index.Windows[recoveries[i].id] = recoveries[i].record
				indexChanged = true
			}
		}
		if indexChanged {
			if err := writeCompletionWindowIndex(root, index); err != nil {
				errs = append(
					errs,
					err,
					releaseLockedCompletionCandidates(locked),
					releaseRecoveries(recoveries, nil),
					unlockLeaseFile(indexFile),
				)
				continue
			}
		}

		var actionErrs []error
		for _, id := range slices.Sorted(maps.Keys(protectedMutations)) {
			if err := locked[id].lock.clearCompleted(); err != nil {
				actionErrs = append(actionErrs, fmt.Errorf(
					"invalidate baseline mutation task %s completion receipt: %w",
					id,
					err,
				))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(restored)) {
			candidate := locked[id]
			actionErrs = append(
				actionErrs,
				restoreUnownedCompletion(QueuedTask{Root: root, Item: candidate.current}),
				candidate.lock.clearCompleted(),
			)
		}
		if err := errors.Join(actionErrs...); err != nil {
			errs = append(
				errs,
				err,
				releaseLockedCompletionCandidates(locked),
				releaseRecoveries(recoveries, nil),
				unlockLeaseFile(indexFile),
			)
			continue
		}

		restoredIDs := slices.Sorted(maps.Keys(restored))
		deleteWindows := map[string]bool{}
		var recoveredConcurrent []string
		for _, recovery := range recoveries {
			id, record := recovery.id, recovery.record
			reviewCandidates := slices.DeleteFunc(slices.Clone(recovery.replay), func(candidate QueuedTask) bool {
				return protectedMutations[candidate.Item.ID]
			})
			var reviewErr error
			var observed []string
			if record.ReviewWindow {
				subjectScoped := record.ReviewSubjectScoped || len(record.ReviewSubjects) > 0
				changed, recovered := classifyReviewCompletionCandidates(
					reviewCandidates,
					restoredIDs,
					record.ReviewSubjects,
					subjectScoped,
				)
				observed = recovered
				if len(changed) > 0 {
					reviewErr = fmt.Errorf("review completion set changed before recovery for %s", strings.Join(changed, ", "))
				}
				relevant := slices.Clone(record.ReviewSubjects)
				for _, candidate := range recovery.candidates {
					relevant = append(relevant, candidate.Item.ID)
				}
				duplicates, duplicateErr := duplicateReviewTaskIDs(hosts, relevant)
				if duplicateErr != nil {
					reviewErr = errors.Join(reviewErr, duplicateErr)
				} else if len(duplicates) > 0 {
					reviewErr = errors.Join(reviewErr, fmt.Errorf("review task id(s) %s became ambiguous across task queues before recovery", strings.Join(duplicates, ", ")))
				}
			}
			departed, departureErr := completionWindowDepartures(root, record)
			if err := errors.Join(reviewErr, departureErr); err != nil {
				errs = append(errs, err)
				continue
			}
			if len(departed) > 0 {
				errs = append(errs, fmt.Errorf("completion ownership changed before recovery: archived task(s) %s left done", strings.Join(departed, ", ")))
			}
			if record.PendingReview != nil {
				var pendingErrs []error
				pendingErrs = append(pendingErrs, pendingReviewPlanMatches(record.PendingReview.Workspace, hosts, *record.PendingReview))
				for _, taskID := range observed {
					candidate, ok := locked[taskID]
					if !ok {
						pendingErrs = append(pendingErrs, fmt.Errorf("pending-review completion %s was not authority-locked", taskID))
						continue
					}
					current := QueuedTask{Root: root, Item: candidate.current}
					pendingErrs = append(pendingErrs, enrollExistingPendingReviewLocked(
						record.PendingReview.Workspace, current, candidate.lock.authority, *record.PendingReview,
					))
				}
				if err := errors.Join(pendingErrs...); err != nil {
					errs = append(errs, fmt.Errorf("preserve recovered concurrent final review: %w", err))
					continue
				}
			}
			deleteWindows[id] = true
			recoveredConcurrent = append(recoveredConcurrent, observed...)
		}

		for id := range deleteWindows {
			delete(index.Windows, id)
		}
		if len(deleteWindows) > 0 {
			if err := writeCompletionWindowIndex(root, index); err != nil {
				errs = append(
					errs,
					err,
					releaseLockedCompletionCandidates(locked),
					releaseRecoveries(recoveries, nil),
					unlockLeaseFile(indexFile),
				)
				continue
			}
			concurrent = append(concurrent, recoveredConcurrent...)
		}
		mutations := make([]QueuedTask, 0, len(protectedMutations))
		for _, id := range slices.Sorted(maps.Keys(protectedMutations)) {
			mutations = append(mutations, locked[id].task)
		}
		errs = append(errs, baselineCompletionMutationError(mutations))
		errs = append(errs, releaseLockedCompletionCandidates(locked))
		errs = append(errs, releaseRecoveries(recoveries, deleteWindows))
		errs = append(errs, unlockLeaseFile(indexFile))
	}
	return slices.Compact(slices.Sorted(slices.Values(concurrent))), errors.Join(errs...)
}

// StageLocalCompletion keeps an accepted worker's folder in progress
// during publication. These two renames are internal to the transaction.
// Adding lifecycle log entries here would change the reviewed evidence.
func (l *TaskLease) StageLocalCompletion(task QueuedTask, done bool) (QueuedTask, error) {
	from, to := StateDone, StateInProgress
	if done {
		from, to = to, from
	}
	if task.Item.State != from {
		return task, errors.New("unexpected local completion state")
	}
	if err := l.CheckAssignment(task.Root, task.Item.ID, from); err != nil {
		return task, err
	}
	if err := requireCurrentCompletedChecklist(task.Item.Dir); err != nil {
		return task, err
	}
	if err := renameTaskDir(task.Root, task.Item, to); err != nil {
		return task, err
	}
	task.Item.State = to
	task.Item.Dir = filepath.Join(task.Root, to, task.Item.ID)
	return task, l.CheckAssignment(task.Root, task.Item.ID, to)
}

// FinalEvidence identifies the result of finalization before making its
// two writes. Recovery may observe either state.md version and part of
// tmp/ may already have been removed. All other paths remain bound.
func (f CompletionFingerprint) FinalEvidence(item Item) (string, error) {
	root, err := OpenTaskMetadataRoot(item.Dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	body, err := ReadTaskMetadataFile(root, "state.md")
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(body), "\n")
	status, next := labeledLineIndexes(lines, taskStateStatus), labeledLineIndexes(lines, taskStateNext)
	if len(status) != 1 || len(next) != 1 || status[0] >= next[0] || f.walk == nil {
		return "", errors.New("expected normalized task evidence")
	}
	lines = replaceStateValue(lines, next[0], taskStateNext+" none")
	lines = replaceStateValue(lines, status[0], taskStateStatus+" complete")
	walk := slices.DeleteFunc(slices.Clone(f.walk), func(entry completionTreeEntry) bool {
		return entry.rel == "state.md" || entry.rel == "tmp" || strings.HasPrefix(entry.rel, "tmp/")
	})
	sum := sha256.Sum256([]byte(completionTreeDigest(walk) + "\n" + strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:]), nil
}
