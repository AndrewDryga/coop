package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
)

const (
	LeaseAuthorityVersion     = "v1"
	auditReopenVersion        = 3
	auditReopenPendingVersion = 4
	leaseHeartbeatInterval    = 10 * time.Second
	leaseStaleAfter           = time.Minute
	leaseMetadataVersion      = 1
)

const TestLeaseAuthorityRootEnv = "COOP_TEST_LEASE_AUTHORITY_ROOT"

var errLeaseCandidateGone = errors.New("lease candidate changed state")

type leaseCompletionReceipt struct {
	Version               int    `json:"version"`
	Device                uint64 `json:"device"`
	Inode                 uint64 `json:"inode"`
	Nonce                 string `json:"nonce"`
	AuditReopenGeneration string `json:"audit_reopen_generation,omitempty"`
	// HostCommit is the sole binding accepted by a host close, never by a box's task tools.
	// Old receipts leave it empty and grant no concurrent-work exception.
	HostCommit string `json:"host_commit,omitempty"`
	// LoopDigest binds an accepted loop change across host signing. Only
	// a fresh preview can use it, never a concurrent host close.
	LoopDigest string `json:"loop_digest,omitempty"`
}

type AuditReopenCommit struct {
	TaskID        string `json:"task_id"`
	ChangeTree    string `json:"change_tree"`
	AuthorName    string `json:"author_name"`
	AuthorEmail   string `json:"author_email"`
	AuthorDate    string `json:"author_date"`
	CommitMessage string `json:"commit_message"`
}

type AuditReopenRecord struct {
	Version      int    `json:"version"`
	Generation   string `json:"generation"`
	TaskID       string `json:"task_id"`
	BaselineHead string `json:"baseline_head,omitempty"`
	// ReviewedHead is the commit that ends Subject and History once a person's unblock moved
	// BaselineHead past commits that landed later and touch neither this task nor its History.
	// Empty means BaselineHead ends them. Rework then starts at BaselineHead.
	ReviewedHead    string              `json:"reviewed_head,omitempty"`
	Subject         AuditReopenCommit   `json:"subject"`
	History         []AuditReopenCommit `json:"history"`
	UnblockPending  bool                `json:"unblock_pending,omitempty"`
	Finding         string              `json:"finding,omitempty"`
	DisputedReceipt string              `json:"disputed_receipt,omitempty"`
	Repaired        bool                `json:"repaired,omitempty"`
	// Answered marks authority a person's unblock granted a task its own attempt committed and then
	// blocked (answeredBlockReopen), rather than a review's reopen.
	Answered bool `json:"answered,omitempty"`
	// Feedback marks authority a person's coop tasks reopen granted, rather than a review's: the
	// SHA-256 of the feedback round it recorded (taskFeedbackRecord). The prompt quotes that round
	// from the host registry, never from task.md, which a box can edit.
	Feedback string `json:"feedback,omitempty"`
	// Interrupted marks authority the host granted when it took back a completion it had accepted
	// and whose final review gave no verdict (interruptedCompletionReopen), rather than a review's
	// reopen: no finding exists, and the commit it names is the one the host accepted.
	Interrupted bool `json:"interrupted,omitempty"`
	// TaggedRepair is the exact pair a person's unblock accepted, never inferred from trailers.
	TaggedRepair *AcceptedTaskRepair `json:"tagged_repair,omitempty"`
}

// TaskLeaseOwner identifies the controller in lease metadata. The kernel lock, rather than any
// one of these fields, is the authority: run ids and PIDs exist for recovery evidence and UI only.
type TaskLeaseOwner struct {
	RunID    string
	PID      int
	Provider string
	Target   string
	Now      func() time.Time
	Ticker   func(time.Duration) (<-chan time.Time, func())

	// An outside holder (`coop tasks lease`) also records its own start token and the agent
	// identity it is bound to, so `coop tasks done` run by that same agent can tell the holder
	// to stand down instead of refusing the completion. Loop iterations leave these empty.
	ControllerStart string
	ActorPID        int
	ActorStart      string
}

func (o TaskLeaseOwner) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

type taskLeaseMetadata struct {
	Version         int       `json:"version"`
	RunID           string    `json:"run_id"`
	ControllerPID   int       `json:"controller_pid"`
	ControllerStart string    `json:"controller_start,omitempty"`
	Provider        string    `json:"provider"`
	Target          string    `json:"target"`
	ActorPID        int       `json:"actor_pid,omitempty"`
	ActorStart      string    `json:"actor_start,omitempty"`
	AcquiredAt      time.Time `json:"acquired_at"`
	HeartbeatAt     time.Time `json:"heartbeat_at"`
}

// TaskLease holds the host-only authoritative flock for one agent iteration. Metadata is keyed by
// repository and task id, so heartbeats remain stable while the worker moves the task folder.
type TaskLease struct {
	root       string
	id         string
	authority  *os.File
	meta       taskLeaseMetadata
	now        func() time.Time
	ticker     func(time.Duration) (<-chan time.Time, func())
	Reopen     *AuditReopenRecord
	hostCommit string // set only by completeTrustedTask for a host close

	assignedQueue, assignedTask *os.Root // loop workers only, until Release
	releaseOnce                 sync.Once
	quiesceOnce                 sync.Once
	releaseErr                  error
	stop                        chan struct{}
	done                        chan struct{}
}

func (l *TaskLease) startHeartbeat() {
	ticks, stopTicker := l.ticker(leaseHeartbeatInterval)
	go func() {
		defer stopTicker()
		defer close(l.done)
		for {
			select {
			case <-l.stop:
				return
			case <-ticks:
				// A heartbeat is evidence, not authority. Losing a race with a task move must not
				// recreate an old state path or drop the still-held inode lock.
				_ = l.refresh()
			}
		}
	}()
}

func realLeaseTicker(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

func (l *TaskLease) refresh() error {
	l.meta.HeartbeatAt = l.now()
	return writeLeaseAuthorityMetadata(l.root, l.id, l.meta)
}

// quiesce stops heartbeat writes while retaining the authoritative flock. Completion validation
// and cleanup call it before mutating the task directory, so metadata cannot race those changes.
func (l *TaskLease) Quiesce() {
	l.quiesceOnce.Do(func() { close(l.stop) })
	<-l.done
}

// MarkCompleted records host-only evidence on the already-persistent authority inode while its
// flock is held. Task-local state is provider-writable and cannot distinguish a foreign controller
// from an agent that moved an unleased folder.
func (l *TaskLease) MarkCompleted(taskDir string) error {
	if plan, ok, err := pendingReviewPlanForConcurrentCompletion(l.root, l.id); err != nil {
		return fmt.Errorf("inspect active final-review windows: %w", err)
	} else if ok {
		current, exists, currentErr := CurrentTask(l.root, l.id)
		if currentErr != nil || !exists || current.State != StateDone || current.Dir != taskDir {
			return errors.Join(currentErr, fmt.Errorf("task %s changed before concurrent final-review enrollment", l.id))
		}
		return l.MarkCompletedForReview(plan.Workspace, current, plan, false)
	}
	if prior, ok, err := readPendingReviewRecord(l.root, l.id); err != nil {
		return fmt.Errorf("inspect pending final review: %w", err)
	} else if ok {
		if prior.Phase != PendingReviewReopened || prior.Prepared {
			return fmt.Errorf("task %s already has pending final review", l.id)
		}
		current, exists, currentErr := CurrentTask(l.root, l.id)
		if currentErr != nil || !exists || current.State != StateDone || current.Dir != taskDir {
			return errors.Join(currentErr, fmt.Errorf("task %s changed before final-review recompletion", l.id))
		}
		return l.MarkCompletedForReview(prior.Plan.Workspace, current, prior.Plan, false)
	}
	receipt, err := l.completionReceipt(taskDir)
	if err != nil {
		return err
	}
	if err := writeLeaseCompletionReceiptValue(l.authority, receipt); err != nil {
		return err
	}
	l.answerFeedback()
	return nil
}

// answerFeedback marks the task's open feedback rounds answered once its completion is accepted.
// Best effort: the record only decides which rounds a later prompt quotes, and a completion that
// already holds is not undone for it.
func (l *TaskLease) answerFeedback() {
	_ = markTaskFeedbackAnswered(l.root, l.id, time.Now())
}

func sameRootInfo(root *os.Root, info os.FileInfo) bool {
	held, err := root.Stat(".")
	return err == nil && os.SameFile(held, info)
}

// CheckAssignment follows real task moves, including a block, wait or completion.
// The same id in a replacement queue or folder needs a fresh assignment.
func (l *TaskLease) CheckAssignment(root, id, state string) error {
	if root != l.root || id != l.id || l.assignedQueue == nil {
		return fmt.Errorf("task %s has no matching loop assignment", id)
	}
	return checkAssignmentDirs(root, id, state, l.assignedQueue, l.assignedTask)
}

func checkAssignmentDirs(root, id, state string, assignedQueue, assignedTask *os.Root) error {
	queue, err := openQueueRoot(root)
	if err != nil {
		return err
	}
	defer queue.Close()
	// A call may still pin the old queue after a host rename. Check the
	// live name independently, using its metadata only, never for writes.
	live, liveErr := os.Lstat(root)
	pinned, pinErr := queue.Stat(".")
	if pinErr != nil || !sameRootInfo(assignedQueue, pinned) || liveErr != nil || !sameRootInfo(assignedQueue, live) {
		return fmt.Errorf("the leased queue for task %s changed during this attempt", id)
	}
	task, err := openProjectedTask(queue, state, id)
	if err != nil {
		return err
	}
	defer task.Close()
	current, err := task.Stat(".")
	if err != nil || !sameRootInfo(assignedTask, current) {
		return fmt.Errorf("the assigned folder for task %s changed during this attempt", id)
	}
	return nil
}

func (l *TaskLease) completionReceipt(taskDir string) (leaseCompletionReceipt, error) {
	info, err := lstatTaskPath(taskDir)
	if err != nil {
		return leaseCompletionReceipt{}, err
	}
	if l.assignedTask != nil {
		if err := l.CheckAssignment(l.root, l.id, StateDone); err != nil {
			return leaseCompletionReceipt{}, err
		}
		if !sameRootInfo(l.assignedTask, info) {
			return leaseCompletionReceipt{}, fmt.Errorf("completion folder changed for task %s", l.id)
		}
	}
	receipt, err := completionDirectoryReceipt(taskDir, info)
	if err != nil {
		return leaseCompletionReceipt{}, err
	}
	receipt.Nonce = randid.Hex(16)
	receipt.HostCommit = l.hostCommit
	if l.Reopen != nil {
		receipt.AuditReopenGeneration = l.Reopen.Generation
	}
	return receipt, nil
}

func (l *TaskLease) ClearCompleted() error {
	return clearLeaseCompletionReceipt(l.authority)
}

func (l *TaskLease) ConsumeAuditReopen() error {
	if l.Reopen == nil {
		return nil
	}
	return removeAuditReopenRecordIfMatches(l.root, l.id, l.Reopen.Generation)
}

// Release stops metadata mutation before removing the evidence and dropping the flock. Authority
// lock files persist in the host-only registry so every controller opens the same inode.
func (l *TaskLease) Release() error {
	l.releaseOnce.Do(func() {
		l.Quiesce()
		// Who last held the task outlives the lease: coop tasks watch names that worker under a
		// task left in progress. Best effort, and never read as authority.
		last := l.meta
		last.HeartbeatAt = l.now()
		_ = writeLeaseHolderRecord(l.root, l.id, last)
		if l.assignedTask != nil {
			l.releaseErr = errors.Join(l.assignedTask.Close(), l.assignedQueue.Close())
		}
		l.releaseErr = errors.Join(l.releaseErr,
			removeLeaseAuthorityMetadata(l.root, l.id),
			unlockLeaseFile(l.authority),
		)
	})
	return l.releaseErr
}

func LeaseAuthorityKey(root, id string) (string, error) {
	key, _, err := leaseAuthorityKey(root, id)
	return key, err
}

// leaseAuthorityKey is LeaseAuthorityKey and the resolved queue root it hashes.
func leaseAuthorityKey(root, id string) (key, canonical string, err error) {
	canonical, err = canonicalQueueRoot(root)
	if err != nil {
		return "", "", err
	}
	return leaseKeyOf(canonical, id), canonical, nil
}

// canonicalQueueRoot resolves the links in a queue root, for the keys of its records.
func canonicalQueueRoot(root string) (string, error) {
	resolved, pinned := pinnedCanonical(root)
	if !pinned {
		var err error
		if resolved, err = evalSymlinksOfGone(root); err != nil {
			return "", err
		}
	}
	return filepath.Abs(resolved)
}

func leaseKeyOf(canonical, id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(canonical+"\x00"+id)))
}

// evalSymlinksOfGone is filepath.EvalSymlinks, except that names at the end of path that do not
// exist are kept as they are under the real path of the rest. A queue deleted by hand keeps the key
// of its records, so deleting the fork that holds one of its tasks can still end that assignment. A
// name that exists but cannot be resolved, such as a dangling link, is still an error.
func evalSymlinksOfGone(path string) (string, error) {
	path, tail := filepath.Clean(path), ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, tail), nil
		}
		parent := filepath.Dir(path)
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) || parent == path {
			return "", err
		}
		path, tail = parent, filepath.Join(filepath.Base(path), tail)
	}
}

// leaseAuthorityRoot resolves where the host-global completion-trust registry lives. Everything
// in this registry — lock-authority inodes, completion receipts, audit-reopen authority, departure
// records, and the completion-window journal — is durable trust state, so it lives with the session
// store's state root (see defaultSessionStateRoot in internal/cli/session_cmd.go). Losing this
// directory could split lock authority and erase the receipts used by crash recovery.
//
// A test binary must name its own root: falling back to HOME let one package's tests leave 120,000
// records in a developer's real registry (2026-10-06), so a package that forgets fails instead.
func leaseAuthorityRoot() (string, error) {
	if strings.HasSuffix(filepath.Base(os.Args[0]), ".test") {
		if root := os.Getenv(TestLeaseAuthorityRootEnv); root != "" {
			return root, nil
		}
		return "", fmt.Errorf("a test binary must set %s (internal/testutil/teststate does); without it, tests write the real task-lease registry", TestLeaseAuthorityRootEnv)
	}
	return durableLeaseAuthorityRoot()
}

// durableLeaseAuthorityRoot is where every real coop process keeps the registry.
func durableLeaseAuthorityRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "coop", "task-leases", LeaseAuthorityVersion), nil
}

func OpenLeaseAuthorityRoot() (*os.Root, error) {
	dir, err := leaseAuthorityRoot()
	if err != nil {
		return nil, err
	}
	err = os.MkdirAll(dir, 0o700)
	if err == nil {
		var registry *os.Root
		if registry, err = os.OpenRoot(dir); err == nil {
			return registry, nil
		}
	}
	return nil, fmt.Errorf("open the task lease registry %s: %w", dir, err)
}

// readLeaseRecord decodes one of coop's own records in the host-only lease registry and reports
// whether it exists (see config.ReadRecord: no box mounts the registry).
func readLeaseRecord(name string, v any) (bool, error) {
	dir, err := leaseAuthorityRoot()
	if err != nil {
		return false, err
	}
	return config.ReadRecord(filepath.Join(dir, name), v)
}

// leaseRelinkAttempts bounds how often a lock is taken again because its file was unlinked meanwhile.
const leaseRelinkAttempts = 100

// lockLeaseAuthorityWith opens the registry lock file for id and takes the caller's kernel lock on
// it. flock binds to an inode, not a name, and the daily sweep unlinks the locks of gone queues
// while it holds them (SweepGoneLeaseRecords), so once locked the name must still be the file
// locked; otherwise the lock is taken again on the file there now. A lock it may create also gets
// its identity record (writeLeaseIdentity), which is what lets that sweep judge it.
func lockLeaseAuthorityWith(root, id string, create bool, lock func(*os.File) error) (*os.File, error) {
	registry, err := openQueueLeases(root)
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	return registry.lock(id, create, lock)
}

// queueLeases is the lease registry opened for the records of one queue. A pass over a queue's tasks
// opens it once: resolving the root and opening the registry cost more than the lock itself.
type queueLeases struct {
	*os.Root
	canonical string // the resolved queue root its keys hash
}

func openQueueLeases(root string) (queueLeases, error) {
	canonical, err := canonicalQueueRoot(root)
	if err != nil {
		return queueLeases{}, err
	}
	registry, err := OpenLeaseAuthorityRoot()
	return queueLeases{Root: registry, canonical: canonical}, err
}

// lock is lockLeaseAuthorityWith in the open registry.
func (r queueLeases) lock(id string, create bool, lock func(*os.File) error) (*os.File, error) {
	key := leaseKeyOf(r.canonical, id)
	for range leaseRelinkAttempts {
		file, err := openLeaseLock(r.Root, key+".lock", create)
		if err != nil {
			return nil, err
		}
		if err := lock(file); err != nil {
			return nil, errors.Join(err, file.Close())
		}
		if leaseLockStillLinked(r.Root, key+".lock", file) {
			if create {
				writeLeaseIdentity(r.Root, key, r.canonical, id)
			}
			return file, nil
		}
		if err := unlockLeaseFile(file); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("task %s: its lock file kept being removed while co:op waited for it", id)
}

// leaseLockStillLinked says whether the registry's name is still the file locked. Only a name that is
// gone or names another file says no: one Coop cannot look at keeps the lock as before the check.
func leaseLockStillLinked(registry *os.Root, name string, file *os.File) bool {
	held, err := file.Stat()
	if err != nil {
		return true
	}
	linked, err := registry.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || os.SameFile(held, linked)
}

func flockHow(how int) func(*os.File) error {
	return func(file *os.File) error { return syscall.Flock(int(file.Fd()), how) }
}

func lockLeaseAuthority(root, id string, create bool, how int) (*os.File, error) {
	return lockLeaseAuthorityWith(root, id, create, flockHow(how))
}

// leaseProbeGrace bounds how long lockLeaseAuthorityExclusive retries a busy lock. A board refresh
// (observeLeaseAt) or a receipt read holds the lock shared for well under a millisecond.
const leaseProbeGrace = 50 * time.Millisecond

// lockLeaseAuthorityExclusive takes task id's authority lock exclusively without waiting on a
// real lease. A bare LOCK_EX|LOCK_NB also fails while an observer's shared probe holds the lock for
// an instant, which would report a lease nobody holds, so a busy lock is retried for
// leaseProbeGrace before the caller sees EWOULDBLOCK. A real lease is held far longer and still
// refuses.
func lockLeaseAuthorityExclusive(root, id string, create bool) (*os.File, error) {
	deadline := time.Now().Add(leaseProbeGrace)
	for {
		file, err := lockLeaseAuthority(root, id, create, syscall.LOCK_EX|syscall.LOCK_NB)
		busy := errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
		if !busy || time.Now().After(deadline) {
			return file, err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func lockLeaseAuthorityForAudit(root, id string, create bool, label string, owned func() bool) (*os.File, error) {
	return lockLeaseAuthorityWith(root, id, create, func(file *os.File) error {
		return lockExclusiveForCompletionAudit(file, label, owned)
	})
}

func openLeaseLock(registry *os.Root, name string, create bool) (*os.File, error) {
	for range leaseRelinkAttempts {
		file, err := registry.OpenFile(name, os.O_RDWR, 0)
		if !errors.Is(err, os.ErrNotExist) || !create {
			return file, err
		}
		// Elect one creator, then open the inode it made: os.Root's plain O_CREATE can report
		// "no such file" to a process that races another creator.
		file, err = registry.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			file, err = registry.OpenFile(name, os.O_RDWR, 0)
		}
		// The sweep can unlink the file between the election and the open: elect again.
		if !errors.Is(err, os.ErrNotExist) {
			return file, err
		}
	}
	return nil, fmt.Errorf("lease lock %s kept being removed while co:op opened it", name)
}

func completionReceiptFor(taskDir string) (leaseCompletionReceipt, error) {
	info, err := lstatTaskPath(taskDir)
	if err != nil {
		return leaseCompletionReceipt{}, err
	}
	return completionDirectoryReceipt(taskDir, info)
}

func completionDirectoryReceipt(taskDir string, info os.FileInfo) (leaseCompletionReceipt, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ok {
		return leaseCompletionReceipt{}, fmt.Errorf("task completion path %q is not a real directory", taskDir)
	}
	return leaseCompletionReceipt{Version: 1, Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

func clearLeaseCompletionReceipt(authority *os.File) error {
	if err := authority.Truncate(0); err != nil {
		return err
	}
	if _, err := authority.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return authority.Sync()
}

func writeLeaseCompletionReceipt(authority *os.File, taskDir string, generation ...string) error {
	receipt, err := completionReceiptFor(taskDir)
	if err != nil {
		return err
	}
	receipt.Nonce = randid.Hex(16)
	if len(generation) > 0 {
		receipt.AuditReopenGeneration = generation[0]
	}
	return writeLeaseCompletionReceiptValue(authority, receipt)
}

func writeLeaseCompletionReceiptValue(authority *os.File, receipt leaseCompletionReceipt) error {
	if receipt.Version != 1 || receipt.Nonce == "" {
		return errors.New("invalid task completion receipt")
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		return err
	}
	if _, err := authority.Write(append(data, '\n')); err != nil {
		return err
	}
	return authority.Sync()
}

const (
	trustedDoneDepartureVersion = 1
	trustedDoneDepartureLimit   = 32
)

// trustedDoneDeparture records host-authorized exits from 99_done. Completion receipts are
// deliberately cleared before a task is made actionable again, so a later integrity window needs
// this bounded nonce history to distinguish that host action from an unreceipted folder move.
type trustedDoneDeparture struct {
	Version int      `json:"version"`
	TaskID  string   `json:"task_id"`
	Nonces  []string `json:"nonces"`
}

func trustedDoneDepartureName(root, id string) (string, error) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return "", err
	}
	return key + ".departure.json", nil
}

func validateTrustedDoneDeparture(record trustedDoneDeparture, id string) error {
	if record.Version != trustedDoneDepartureVersion || record.TaskID != id || len(record.Nonces) == 0 || len(record.Nonces) > trustedDoneDepartureLimit {
		return errors.New("invalid trusted done departure record")
	}
	seen := make(map[string]bool, len(record.Nonces))
	for _, nonce := range record.Nonces {
		if len(nonce) != 32 || seen[nonce] {
			return errors.New("invalid trusted done departure record")
		}
		if _, err := hex.DecodeString(nonce); err != nil {
			return errors.New("invalid trusted done departure record")
		}
		seen[nonce] = true
	}
	return nil
}

func readTrustedDoneDeparture(root, id string) (trustedDoneDeparture, bool, error) {
	name, err := trustedDoneDepartureName(root, id)
	if err != nil {
		return trustedDoneDeparture{}, false, err
	}
	var record trustedDoneDeparture
	ok, err := readLeaseRecord(name, &record)
	if err != nil || !ok {
		return trustedDoneDeparture{}, false, err
	}
	if err := validateTrustedDoneDeparture(record, id); err != nil {
		return trustedDoneDeparture{}, false, err
	}
	return record, true, nil
}

func writeTrustedDoneDeparture(root string, record trustedDoneDeparture) error {
	if err := validateTrustedDoneDeparture(record, record.TaskID); err != nil {
		return err
	}
	name, err := trustedDoneDepartureName(root, record.TaskID)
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

func removeTrustedDoneDeparture(root, id string) error {
	name, err := trustedDoneDepartureName(root, id)
	if err != nil {
		return err
	}
	return removeLeaseAuthorityRecord(name)
}

func appendTrustedDoneDeparture(root, id, nonce string) error {
	record, ok, err := readTrustedDoneDeparture(root, id)
	if err != nil {
		return err
	}
	if !ok {
		record = trustedDoneDeparture{Version: trustedDoneDepartureVersion, TaskID: id}
	}
	if !slices.Contains(record.Nonces, nonce) {
		record.Nonces = append(record.Nonces, nonce)
		if len(record.Nonces) > trustedDoneDepartureLimit {
			record.Nonces = record.Nonces[len(record.Nonces)-trustedDoneDepartureLimit:]
		}
	}
	return writeTrustedDoneDeparture(root, record)
}

func auditReopenRecordName(root, id string) (string, error) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return "", err
	}
	return key + ".reopen.json", nil
}

func validateAuditReopenRecord(record AuditReopenRecord, id string) error {
	if err := validateAcceptedTaskRepair(record.TaggedRepair, id); err != nil {
		return err
	}
	if record.TaggedRepair != nil && (record.Answered || record.ReviewedHead == "" || record.TaggedRepair.Subject != record.Subject) {
		return errors.New("invalid accepted repair authority")
	}
	if record.Finding != "" && !ValidTaskText(record.Finding, false, TaskLineLimit) {
		return errors.New("invalid audit reopen finding")
	}
	if record.Feedback != "" && (record.Answered || !validFeedbackDigest(record.Feedback)) {
		return errors.New("invalid audit reopen feedback")
	}
	if record.Interrupted && (record.Answered || record.Feedback != "") {
		return errors.New("invalid interrupted-completion authority")
	}
	if record.DisputedReceipt != "" && (record.Finding == "" || !durableIdentityRE.MatchString(record.DisputedReceipt)) {
		return errors.New("invalid audit dispute receipt")
	}
	current := record.Version == auditReopenVersion && !record.UnblockPending ||
		record.Version == auditReopenPendingVersion && record.UnblockPending
	if !current || record.Generation == "" || record.TaskID != id ||
		record.Subject.TaskID != id || record.Subject.ChangeTree == "" {
		return errors.New("invalid audit reopen record")
	}
	if !validAuditReopenHead(record.BaselineHead) || record.History == nil ||
		len(record.History) > auditReopenHistoryLimit {
		return errors.New("invalid complete-history audit reopen record")
	}
	if record.ReviewedHead != "" && (!validAuditReopenHead(record.ReviewedHead) || record.ReviewedHead == record.BaselineHead) {
		return errors.New("invalid re-anchored audit reopen record")
	}
	seen := map[string]bool{id: true}
	for _, commit := range record.History {
		if commit.ChangeTree == "" || (commit.TaskID != "" && seen[commit.TaskID]) {
			return errors.New("invalid audit reopen history")
		}
		if commit.TaskID != "" {
			seen[commit.TaskID] = true
		}
	}
	return nil
}

func validAuditReopenHead(head string) bool {
	if len(head) != 40 && len(head) != 64 {
		return false
	}
	_, err := hex.DecodeString(head)
	return err == nil
}

func auditReopenRecordActive(record AuditReopenRecord) bool {
	return record.Version == auditReopenVersion && !record.UnblockPending
}

func AuditReopenRecordsEqual(a, b AuditReopenRecord) bool {
	return a.Version == b.Version && a.Generation == b.Generation && a.TaskID == b.TaskID &&
		a.BaselineHead == b.BaselineHead && a.ReviewedHead == b.ReviewedHead && a.Subject == b.Subject &&
		slices.Equal(a.History, b.History) && a.UnblockPending == b.UnblockPending &&
		a.Finding == b.Finding && a.DisputedReceipt == b.DisputedReceipt && a.Repaired == b.Repaired &&
		a.Answered == b.Answered && a.Feedback == b.Feedback && a.Interrupted == b.Interrupted && acceptedTaskRepairsEqual(a.TaggedRepair, b.TaggedRepair)
}

func ReadAuditReopenRecord(root, id string) (AuditReopenRecord, bool, error) {
	name, err := auditReopenRecordName(root, id)
	if err != nil {
		return AuditReopenRecord{}, false, err
	}
	var record AuditReopenRecord
	ok, err := readLeaseRecord(name, &record)
	if err != nil || !ok {
		return AuditReopenRecord{}, false, err
	}
	if record.Version != auditReopenVersion && record.Version != auditReopenPendingVersion {
		return AuditReopenRecord{}, false, fmt.Errorf("unsupported audit reopen record version %d", record.Version)
	}
	if err := validateAuditReopenRecord(record, id); err != nil {
		return AuditReopenRecord{}, false, err
	}
	return record, true, nil
}

func WriteAuditReopenRecord(root string, record AuditReopenRecord) error {
	if err := validateAuditReopenRecord(record, record.TaskID); err != nil {
		return err
	}
	name, err := auditReopenRecordName(root, record.TaskID)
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

func replaceAuditReopenRecordIfMatches(root string, previous, replacement AuditReopenRecord) error {
	current, ok, err := ReadAuditReopenRecord(root, previous.TaskID)
	if err != nil {
		return err
	}
	if !ok || !AuditReopenRecordsEqual(current, previous) {
		return fmt.Errorf("audit reopen authority changed for task %s", previous.TaskID)
	}
	if replacement.Generation != previous.Generation || replacement.TaskID != previous.TaskID {
		return fmt.Errorf("audit reopen replacement changed authority for task %s", previous.TaskID)
	}
	return WriteAuditReopenRecord(root, replacement)
}

func removeAuditReopenRecord(root, id string) error {
	name, err := auditReopenRecordName(root, id)
	if err != nil {
		return err
	}
	return removeLeaseAuthorityRecord(name)
}

// auditReopenRecordExists is the first look a loop's start takes for task id's reopen record,
// before it holds the task's authority lock (crashCompletionCandidate). coop sign replaces that
// record by rename under the lock. Read as "no record" then, a task whose reopening a killed Coop
// did not finish stayed in done for the whole run.
func auditReopenRecordExists(root, id string) bool {
	name, err := auditReopenRecordName(root, id)
	if err != nil {
		return false
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return false
	}
	defer registry.Close()
	return singleLinkFileIn(registry, name)
}

// singleLinkFileIn says name in folder is a regular file with one name. A lookup that races a
// rename over the name, or its removal, answers with the old file and no link left, so the name is
// looked up again (forkspace.ReadSettled). A name that never settles still holds a file and
// counts: the caller's locked read decides what it is.
func singleLinkFileIn(folder forkspace.RecordFolder, name string) bool {
	found := true
	_, _ = forkspace.ReadSettled(name, func() ([]byte, error) {
		info, err := folder.Lstat(name)
		if err != nil {
			found = false
			return nil, nil
		}
		if forkspace.NoLinkLeft(info) {
			return nil, forkspace.ErrRecordChanged
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		found = info.Mode().IsRegular() && ok && stat.Nlink == 1
		return nil, nil
	})
	return found
}

func removeAuditReopenRecordIfMatches(root, id, generation string) error {
	record, ok, err := ReadAuditReopenRecord(root, id)
	if err != nil || !ok {
		return err
	}
	if record.Generation != generation {
		return fmt.Errorf("audit reopen generation changed for task %s", id)
	}
	return removeAuditReopenRecord(root, id)
}

func newAuditReopenGeneration() string { return randid.Hex(16) }

func readLeaseCompletionReceipt(authority *os.File, taskDir string) (leaseCompletionReceipt, bool) {
	want, err := completionReceiptFor(taskDir)
	if err != nil {
		return leaseCompletionReceipt{}, false
	}
	if _, err := authority.Seek(0, io.SeekStart); err != nil {
		return leaseCompletionReceipt{}, false
	}
	data, err := io.ReadAll(io.LimitReader(authority, 4<<10))
	if err != nil {
		return leaseCompletionReceipt{}, false
	}
	// The device is recorded but not compared: a reboot renumbers the volume (see
	// TaskGeneration.SameInstanceAs). This receipt is one signal inside the locked task transition,
	// not standalone durable directory authority.
	var got leaseCompletionReceipt
	if json.Unmarshal(data, &got) != nil || got.Version != want.Version ||
		got.Inode != want.Inode || got.Nonce == "" {
		return leaseCompletionReceipt{}, false
	}
	return got, true
}

func inspectTaskCompletionReceipt(root string, task Item) (leaseCompletionReceipt, bool, bool) {
	registry, err := openQueueLeases(root)
	if err != nil {
		return leaseCompletionReceipt{}, false, !errors.Is(err, os.ErrNotExist)
	}
	defer registry.Close()
	return registry.inspectReceipt(task)
}

func (r queueLeases) inspectReceipt(task Item) (leaseCompletionReceipt, bool, bool) {
	authority, err := r.lock(task.ID, false, flockHow(syscall.LOCK_SH|syscall.LOCK_NB))
	if errors.Is(err, os.ErrNotExist) {
		return leaseCompletionReceipt{}, false, false
	}
	if err != nil {
		return leaseCompletionReceipt{}, false, true
	}
	receipt, ok := readLeaseCompletionReceipt(authority, task.Dir)
	if err := unlockLeaseFile(authority); err != nil {
		return leaseCompletionReceipt{}, false, true
	}
	return receipt, ok, false
}

// HasCompletionReceipt reports whether a task carries the receipt a trusted completion leaves, which
// means it was accepted whatever its checklist shows now. It only reads: it closes nothing.
func HasCompletionReceipt(root string, task Item) bool {
	_, ok, _ := inspectTaskCompletionReceipt(root, task)
	return ok
}

func clearTaskCompletionReceipt(root, id string) error {
	authority, err := lockLeaseAuthority(root, id, false, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return nil // a new owner cleared the old receipt while acquiring this same flock
	}
	if err != nil {
		return err
	}
	return errors.Join(clearLeaseCompletionReceipt(authority), unlockLeaseFile(authority))
}

// clearTaskCompletionReceiptIfMatches invalidates only the generation the caller observed. The
// exclusive authority lock closes the gap between comparing a stale receipt and clearing it, so a
// concurrent trusted completion cannot publish a fresh nonce that this audit then erases.
func clearTaskCompletionReceiptIfMatches(root string, task Item, nonce string) (bool, error) {
	if nonce == "" {
		return false, nil
	}
	authority, err := lockLeaseAuthorityForAudit(root, task.ID, false, "task "+task.ID+" authority", func() bool {
		return leaseAuthorityMetadataExists(root, task.ID)
	})
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errCompletionAuditLockOwned) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return false, errors.Join(err, unlockLeaseFile(authority))
	}
	if !ok || current.State != StateDone || current.Dir != task.Dir {
		return false, unlockLeaseFile(authority)
	}
	receipt, ok := readLeaseCompletionReceipt(authority, current.Dir)
	if !ok || receipt.Nonce != nonce {
		return false, unlockLeaseFile(authority)
	}
	return true, errors.Join(clearLeaseCompletionReceipt(authority), unlockLeaseFile(authority))
}

func writeLeaseAuthorityMetadata(root, id string, meta taskLeaseMetadata) error {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return AtomicWriteTaskFile(registry, key+".json", append(data, '\n'))
}

func readLeaseAuthorityMetadata(root, id string) (taskLeaseMetadata, bool) {
	return readLeaseMetadataRecord(root, id, ".json")
}

func readLeaseMetadataRecord(root, id, suffix string) (taskLeaseMetadata, bool) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return taskLeaseMetadata{}, false
	}
	var meta taskLeaseMetadata
	if ok, err := readLeaseRecord(key+suffix, &meta); err != nil || !ok || meta.Version != leaseMetadataVersion {
		return taskLeaseMetadata{}, false
	}
	return meta, true
}

// writeLeaseHolderRecord keeps a released lease's metadata, its heartbeat set to the release, as
// the record of who last held the task. It is display evidence only: no authority check reads it.
func writeLeaseHolderRecord(root, id string, meta taskLeaseMetadata) error {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return AtomicWriteTaskFile(registry, key+".holder.json", append(data, '\n'))
}

// removeLeaseHolderRecord drops a deleted task's last-holder record, so the registry does not keep
// one file per task ever leased.
func removeLeaseHolderRecord(root, id string) error {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	if err := registry.Remove(key + ".holder.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// lastLeaseHolder is the metadata of a task's current lease, else of the last one released: who
// last worked the task under a lease, and when.
func lastLeaseHolder(root, id string) (taskLeaseMetadata, bool) {
	if meta, ok := readLeaseAuthorityMetadata(root, id); ok {
		return meta, true
	}
	return readLeaseMetadataRecord(root, id, ".holder.json")
}

func leaseAuthorityMetadataExists(root, id string) bool {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return false
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return false
	}
	defer registry.Close()
	_, err = registry.Lstat(key + ".json")
	return err == nil
}

func removeLeaseAuthorityMetadata(root, id string) error {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	if err := registry.Remove(key + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeLeaseAuthorityLock unlinks a completion-window lock. It runs only once the window's id has
// left the completion-window index (or never reached it), and every other acquire of that lock
// happens under the index lock while the id is listed, so no process can still hold or be opening
// the old inode when the name goes. The only other lock files coop unlinks are a gone queue's, by
// the daily sweep while it holds them; lockLeaseAuthorityWith re-checks the inode after each flock.
func removeLeaseAuthorityLock(root, id string) error {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	if err := registry.Remove(key + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type taskLeaseState uint8

const (
	leaseUnleased taskLeaseState = iota
	leaseBusy
	leaseStalled
)

type TaskLeaseObservation struct {
	State    taskLeaseState
	Provider string
	Target   string        // the holder's target as it recorded it (provider:model/effort@account), unchecked
	Held     time.Duration // how long the current holder has had it; zero when unknown or unleased
	Quiet    time.Duration // how long since the holder's last heartbeat; zero when unknown or unleased
}

// String names the holder the way `coop tasks` does ("busy claude", "stalled codex", "unleased"),
// so a refusal built from an observation reads the same everywhere.
func (o TaskLeaseObservation) String() string { return o.label() }

func (o TaskLeaseObservation) label() string {
	switch o.State {
	case leaseStalled:
		return "stalled " + o.Provider
	case leaseBusy:
		return "busy " + o.Provider
	default:
		return "unleased"
	}
}

type TaskLeaseSummary struct {
	Owned   int // a durable human claim (TaskOwnerRecord) — never a lease state, so add() can't set it
	Busy    int
	Stalled int
	Waiting int // a todo task whose waits_on task is not done yet, or whose not_before time is ahead (wait.go)
	Host    int // active tasks marked needs_host; the host must resume them
	// NotYet counts the Waiting tasks that only their not_before time holds back, and NextStart is
	// the earliest of those times. Nobody has to act for them, so the loop says when one can start.
	NotYet    int
	NextStart time.Time
}

// addWaiting counts a todo task the loop skips for now.
func (s *TaskLeaseSummary) addWaiting(index queueIndex, item Item) {
	if item.NeedsHost != "" {
		s.Host++
		return
	}
	s.Waiting++
	if !index.notYetDue(item) {
		return
	}
	s.NotYet++
	if s.NextStart.IsZero() || item.NotBefore.Before(s.NextStart) {
		s.NextStart = item.NotBefore
	}
}

func (s *TaskLeaseSummary) add(o TaskLeaseObservation) {
	switch o.State {
	case leaseBusy:
		s.Busy++
	case leaseStalled:
		s.Stalled++
	}
}

// CurrentTask finds one task by id in root's lifecycle states, reading only its own folders, so a
// caller looping over many tasks does not reread the whole archive for each one.
func CurrentTask(root, id string) (Item, bool, error) {
	for attempt := 0; attempt < 3; attempt++ {
		item, ok, retry, err := readOneTask(root, id)
		if err != nil || !retry {
			return item, ok, err
		}
	}
	return Item{}, false, fmt.Errorf("task %s kept moving while it was read; retry", id)
}

// TryTaskLease locks a candidate without waiting, writes metadata only after the authoritative
// flock succeeds, then rechecks that the candidate did not move during acquisition.
func TryTaskLease(root string, item Item, owner TaskLeaseOwner) (*TaskLease, TaskLeaseObservation, error) {
	authority, err := lockLeaseAuthority(root, item.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return nil, TaskLeaseObservation{}, err
		}
		observed := observeTaskLease(item, owner.now())
		if observed.State == leaseUnleased {
			return nil, TaskLeaseObservation{}, errLeaseCandidateGone
		}
		return nil, observed, nil
	}
	return tryTaskLeaseLocked(root, item, owner, authority)
}

// tryTaskLeaseLocked is TryTaskLease once its caller holds the task's authority lock, as
// AssignNewForkTask does from before the task exists. It owns authority from here: the lease keeps
// it, or it is unlocked.
func tryTaskLeaseLocked(root string, item Item, owner TaskLeaseOwner, authority *os.File) (*TaskLease, TaskLeaseObservation, error) {
	reject := func(cause error) (*TaskLease, TaskLeaseObservation, error) {
		return nil, TaskLeaseObservation{}, errors.Join(cause, unlockLeaseFile(authority))
	}
	current, ok, err := CurrentTask(root, item.ID)
	if err != nil {
		return reject(err)
	}
	if !ok || current.State != item.State {
		return reject(errLeaseCandidateGone)
	}
	// Whoever works the task now keeps it: an editor that starts again gets no claim back.
	if err := dropReleasedClaim(root, item.ID); err != nil {
		return reject(err)
	}
	var reopen *AuditReopenRecord
	if record, reopened, err := ReadAuditReopenRecord(root, item.ID); err != nil {
		return reject(fmt.Errorf("read audit reopen authority for task %s: %w", item.ID, err))
	} else if reopened {
		if record.UnblockPending {
			recovery := "coop tasks unblock " + item.ID
			if item.State != StateTodo {
				recovery = "coop tasks block " + item.ID + " && " + recovery
			}
			return reject(fmt.Errorf(
				"task %s has a non-authorizing pending audit unblock — no lease started; recover explicitly: %s",
				item.ID, recovery,
			))
		}
		reopen = &record
	}
	abort := func(cause error) (*TaskLease, TaskLeaseObservation, error) {
		cleanup := errors.Join(
			removeLeaseAuthorityMetadata(root, item.ID),
			unlockLeaseFile(authority),
		)
		return nil, TaskLeaseObservation{}, errors.Join(cause, cleanup)
	}
	now := owner.now()
	l := &TaskLease{
		root:      root,
		id:        item.ID,
		authority: authority,
		meta: taskLeaseMetadata{
			Version:         leaseMetadataVersion,
			RunID:           owner.RunID,
			ControllerPID:   owner.PID,
			ControllerStart: owner.ControllerStart,
			Provider:        owner.Provider,
			Target:          owner.Target,
			ActorPID:        owner.ActorPID,
			ActorStart:      owner.ActorStart,
			AcquiredAt:      now,
			HeartbeatAt:     now,
		},
		now:    owner.now,
		ticker: owner.Ticker,
		Reopen: reopen,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	if l.ticker == nil {
		l.ticker = realLeaseTicker
	}
	if err := l.refresh(); err != nil {
		return abort(err)
	}
	current, ok, err = CurrentTask(root, item.ID)
	if err != nil {
		return abort(err)
	}
	if !ok || current.State != item.State {
		// Metadata follows the id across legitimate moves once an iteration owns the task, but a
		// move DURING acquisition means this stale candidate must be rescanned, not launched.
		return abort(errLeaseCandidateGone)
	}
	// A new owned attempt invalidates any receipt from an earlier accepted completion. The same
	// authority flock serializes this with concurrent completion scans.
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		return abort(err)
	}
	l.startHeartbeat()
	return l, TaskLeaseObservation{}, nil
}

// observeTaskLease never creates lease state: task/watch is read-only. An unlocked or missing
// lock is unleased even if a crashed controller left stale metadata behind; only a HELD lock means
// another controller owns the work.
func observeTaskLease(item Item, now time.Time) TaskLeaseObservation {
	return observeLeaseAt(filepath.Dir(filepath.Dir(item.Dir)), item.ID, now)
}

// observeLeaseAt is observeTaskLease for task id of the queue at root. The probe is shared, so
// it collides only with a real (exclusive) lease, never with another observer or a receipt read.
func observeLeaseAt(root, id string, now time.Time) TaskLeaseObservation {
	authority, err := lockLeaseAuthority(root, id, false, syscall.LOCK_SH|syscall.LOCK_NB)
	switch {
	case err == nil:
		_ = unlockLeaseFile(authority)
	case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
		meta, ok := readLeaseAuthorityMetadata(root, id)
		return leaseObservationFromMetadata(meta, ok, now)
	case !errors.Is(err, os.ErrNotExist):
		return TaskLeaseObservation{State: leaseBusy, Provider: "unknown"}
	}
	return TaskLeaseObservation{State: leaseUnleased}
}

func leaseObservationFromMetadata(meta taskLeaseMetadata, ok bool, now time.Time) TaskLeaseObservation {
	provider, held, quiet := "unknown", time.Duration(0), time.Duration(0)
	if ok {
		provider = leaseProvider(meta.Provider)
		if !meta.AcquiredAt.IsZero() && now.After(meta.AcquiredAt) {
			held = now.Sub(meta.AcquiredAt)
		}
		if !meta.HeartbeatAt.IsZero() && now.After(meta.HeartbeatAt) {
			quiet = now.Sub(meta.HeartbeatAt)
		}
		if now.Sub(meta.HeartbeatAt) > leaseStaleAfter {
			return TaskLeaseObservation{State: leaseStalled, Provider: provider, Target: meta.Target, Held: held, Quiet: quiet}
		}
	}
	return TaskLeaseObservation{State: leaseBusy, Provider: provider, Target: meta.Target, Held: held, Quiet: quiet}
}

func leaseProvider(provider string) string {
	p := sanitizeCell(strings.TrimSpace(provider))
	if p == "" {
		return "unknown"
	}
	for _, r := range p {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && !strings.ContainsRune("-_@.:", r) {
			return "unknown"
		}
	}
	return truncate(p, 20)
}

// removeLeaseAuthorityRecord retires metadata, never a held lock inode.
func removeLeaseAuthorityRecord(name string) error {
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	if err := registry.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
