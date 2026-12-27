package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/randid"
)

const (
	queueIdentityVersion = 1
	taskIdentityVersion  = 1
	queueIdentityLockID  = "\x00queue-identity"

	// QueueIdentityFile and TaskIdentityFile travel with the Markdown authority. A projected task
	// carries the same identities, so the host can reject a folder that was replaced or redirected
	// without treating its human-readable slug as authority.
	QueueIdentityFile = ".coop-queue.json"
	TaskIdentityFile  = ".coop-task.json"
)

var durableIdentityRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

type queueIdentityRecord struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

type taskIdentityRecord struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskRef is the stable identity of one canonical Markdown task. ID remains the readable folder
// slug; QueueID and TaskID are random durable identities and are the authority carried by fork
// assignments, projections, candidates, and land intents.
type TaskRef struct {
	QueueID string `json:"queue_id"`
	TaskID  string `json:"task_id"`
	ID      string `json:"id"`
}

// TaskGeneration is a filesystem replacement signal carried beside the authoritative random
// QueueID and TaskID. Inodes can be reused after unlink, so callers never treat this tuple alone as
// durable authority; operation-time locks and pinned directory handles close the live mutation
// window. Device is recorded for diagnosis but is NOT identity: see SameInstanceAs.
type TaskGeneration struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// SameInstanceAs compares the inode and deliberately not the device: a reboot may renumber a mount
// while the folder and its durable TaskID remain untouched. This is always combined with TaskRef;
// ordinary recreation mints a new random TaskID even on filesystems that immediately reuse the
// inode. A live destructive operation additionally pins and rechecks the directory it mutates.
func (g TaskGeneration) SameInstanceAs(other TaskGeneration) bool {
	return g.Inode == other.Inode
}

type TaskInstance struct {
	Ref        TaskRef        `json:"task_ref"`
	Generation TaskGeneration `json:"task_generation"`
}

func newDurableIdentity() string { return randid.Hex(16) }

func decodeIdentityRecord(data []byte, out any) error {
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(data), taskMetadataFileLimit+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("identity record contains multiple JSON values")
		}
		return err
	}
	return nil
}

func validateIdentity(version int, id string, createdAt time.Time) error {
	if version != 1 || !durableIdentityRE.MatchString(id) || createdAt.IsZero() {
		return errors.New("invalid durable task identity")
	}
	return nil
}

func canonicalTaskRoot(root string) (string, error) {
	resolved, pinned := pinnedCanonical(root)
	if !pinned {
		var err error
		if resolved, err = filepath.EvalSymlinks(root); err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	info, err := lstatTaskPath(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("task queue %q is not a real directory", root)
	}
	return filepath.Clean(abs), nil
}

func readQueueIdentity(root string) (queueIdentityRecord, error) {
	canonical, err := canonicalTaskRoot(root)
	if err != nil {
		return queueIdentityRecord{}, err
	}
	opened, err := OpenTaskMetadataRoot(canonical)
	if err != nil {
		return queueIdentityRecord{}, err
	}
	defer opened.Close()
	data, err := identityFile(opened, QueueIdentityFile)
	if err != nil {
		return queueIdentityRecord{}, err
	}
	var record queueIdentityRecord
	if err := decodeIdentityRecord(data, &record); err != nil {
		return queueIdentityRecord{}, err
	}
	if err := validateIdentity(record.Version, record.ID, record.CreatedAt); err != nil {
		return queueIdentityRecord{}, err
	}
	return record, nil
}

// EnsureQueueIdentity returns the queue's durable identity, creating it atomically when the queue
// first enters an ownership transition. Read-only views never call this function.
func EnsureQueueIdentity(root string) (string, error) {
	canonical, err := canonicalTaskRoot(root)
	if err != nil {
		return "", err
	}
	// Atomic rename makes the file durable, but it does not make two different temporary
	// identities agree: concurrent first claims could each return the value they wrote while only
	// the last rename remains authoritative. Serialize that first creation on the same host registry
	// used for task authority, then re-read under that lock.
	authority, err := lockLeaseAuthority(canonical, queueIdentityLockID, true, syscall.LOCK_EX)
	if err != nil {
		return "", err
	}
	defer unlockLeaseFile(authority)
	if record, err := readQueueIdentity(canonical); err == nil {
		return record.ID, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	id := newDurableIdentity()
	record := queueIdentityRecord{Version: queueIdentityVersion, ID: id, CreatedAt: time.Now().UTC()}
	body, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	opened, err := OpenTaskMetadataRoot(canonical)
	if err != nil {
		return "", err
	}
	defer opened.Close()
	if _, err := opened.Lstat(QueueIdentityFile); err == nil {
		record, readErr := readQueueIdentity(canonical)
		return record.ID, readErr
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := AtomicWriteTaskFile(opened, QueueIdentityFile, append(body, '\n')); err != nil {
		return "", err
	}
	return id, nil
}

func readTaskIdentity(taskDir string) (taskIdentityRecord, error) {
	opened, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return taskIdentityRecord{}, err
	}
	defer opened.Close()
	return readTaskIdentityIn(opened)
}

// readTaskIdentityIn is readTaskIdentity for a task folder the caller opened.
func readTaskIdentityIn(opened *os.Root) (taskIdentityRecord, error) {
	data, err := identityFile(opened, TaskIdentityFile)
	if err != nil {
		return taskIdentityRecord{}, err
	}
	var record taskIdentityRecord
	if err := decodeIdentityRecord(data, &record); err != nil {
		return taskIdentityRecord{}, err
	}
	if err := validateIdentity(record.Version, record.ID, record.CreatedAt); err != nil {
		return taskIdentityRecord{}, err
	}
	return record, nil
}

func ensureTaskIdentity(taskDir string) (string, error) {
	if record, err := readTaskIdentity(taskDir); err == nil {
		return record.ID, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	id := newDurableIdentity()
	record := taskIdentityRecord{Version: taskIdentityVersion, ID: id, CreatedAt: time.Now().UTC()}
	body, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	opened, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return "", err
	}
	defer opened.Close()
	if _, err := opened.Lstat(TaskIdentityFile); err == nil {
		record, readErr := readTaskIdentity(taskDir)
		return record.ID, readErr
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := AtomicWriteTaskFile(opened, TaskIdentityFile, append(body, '\n')); err != nil {
		return "", err
	}
	return id, nil
}

func taskFolderGeneration(taskDir string) (TaskGeneration, error) {
	info, err := lstatTaskPath(taskDir)
	if err != nil {
		return TaskGeneration{}, err
	}
	return folderGeneration(taskDir, info)
}

// folderGeneration is the generation of the task folder taskDir, given its status without
// following a link.
func folderGeneration(taskDir string, info os.FileInfo) (TaskGeneration, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return TaskGeneration{}, fmt.Errorf("task folder %q is not a real directory", taskDir)
	}
	return TaskGeneration{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

// SelectForkTask pins an available Todo task before a foreground group starts.
func SelectForkTask(root string, item Item) (TaskInstance, error) {
	lock, err := lockTaskOwner(root, item.ID)
	if err != nil {
		return TaskInstance{}, err
	}
	defer lock.Close()
	if _, owned, err := lock.Read(); err != nil || owned || item.State != StateTodo || item.NeedsHost != "" {
		return TaskInstance{}, errors.Join(fmt.Errorf("task %s is unavailable", item.ID), err)
	}
	return EnsureTaskInstance(root, item)
}

// EnsureTaskInstance establishes and returns the canonical logical and filesystem identity for
// item. Callers serialize it with the task owner mutation lock before using it as authority.
func EnsureTaskInstance(root string, item Item) (TaskInstance, error) {
	current, ok, err := CurrentTask(root, item.ID)
	if err != nil {
		return TaskInstance{}, err
	}
	if !ok || current.State != item.State || current.Dir != item.Dir {
		return TaskInstance{}, errors.New("task changed while establishing its identity")
	}
	queueID, err := EnsureQueueIdentity(root)
	if err != nil {
		return TaskInstance{}, fmt.Errorf("ensure queue identity: %w", err)
	}
	taskID, err := ensureTaskIdentity(item.Dir)
	if err != nil {
		return TaskInstance{}, fmt.Errorf("ensure task identity: %w", err)
	}
	generation, err := taskFolderGeneration(item.Dir)
	if err != nil {
		return TaskInstance{}, err
	}
	return TaskInstance{
		Ref:        TaskRef{QueueID: queueID, TaskID: taskID, ID: item.ID},
		Generation: generation,
	}, nil
}

// ReadTaskInstance is the non-mutating counterpart used by snapshot and fencing checks.
func ReadTaskInstance(root string, item Item) (TaskInstance, error) {
	queue, err := readQueueIdentity(root)
	if err != nil {
		return TaskInstance{}, err
	}
	return taskInstanceIn(queue, item)
}

// taskInstanceIn is ReadTaskInstance with item's queue identity already read, for a caller that
// walks every task of one queue and would otherwise re-read the same queue record per task.
func taskInstanceIn(queue queueIdentityRecord, item Item) (TaskInstance, error) {
	task, err := readTaskIdentity(item.Dir)
	if err != nil {
		return TaskInstance{}, err
	}
	generation, err := taskFolderGeneration(item.Dir)
	if err != nil {
		return TaskInstance{}, err
	}
	return TaskInstance{
		Ref:        TaskRef{QueueID: queue.ID, TaskID: task.ID, ID: item.ID},
		Generation: generation,
	}, nil
}

// missingIdentityError is a queue or task identity file absent from its folder, which the read had
// already opened, rather than the folder itself missing. It reads as the read's own error.
type missingIdentityError struct{ err error }

func (e *missingIdentityError) Error() string { return e.err.Error() }
func (e *missingIdentityError) Unwrap() error { return e.err }

// identityFile reads an identity file from its opened folder, marking an absent one.
func identityFile(folder *os.Root, name string) ([]byte, error) {
	data, err := ReadTaskMetadataFile(folder, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &missingIdentityError{err: err}
	}
	return data, err
}

// identityFileMissing reports whether err is a missingIdentityError.
func identityFileMissing(err error) bool {
	var missing *missingIdentityError
	return errors.As(err, &missing)
}

// taskInstancesOf is taskInstanceIn for each of items, the tasks ReadTaskTree just read from the
// queue at root. Each task folder is opened from its state folder, opened once for all of them, not
// through the queue and the state folder again for every task, which in a queue of thousands of
// tasks was half of a project snapshot's time.
func taskInstancesOf(root string, queue queueIdentityRecord, items []Item) ([]TaskInstance, []error) {
	instances, errs := make([]TaskInstance, len(items)), make([]error, len(items))
	opened, err := openQueueRoot(root)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return instances, errs
	}
	defer opened.Close()
	type stateFolder struct {
		root *os.Root
		err  error
	}
	states := map[string]stateFolder{}
	defer func() {
		for _, folder := range states {
			if folder.root != nil {
				folder.root.Close()
			}
		}
	}()
	for i, item := range items {
		if read := item.instance; read != nil {
			// Read with the item, through the folder the item came from.
			instances[i], errs[i] = TaskInstance{}, read.err
			if read.err == nil {
				instances[i] = TaskInstance{Ref: TaskRef{QueueID: queue.ID, TaskID: read.taskID, ID: item.ID}, Generation: read.generation}
			}
			continue
		}
		folder, ok := states[item.State]
		if !ok {
			folder.root, folder.err = openRealSubroot(opened, item.State)
			states[item.State] = folder
		}
		if folder.err != nil {
			errs[i] = folder.err
			continue
		}
		if item.State == StateDone && keepArchived.Load() {
			instances[i], errs[i] = archivedInstanceAt(folder.root, queue, item)
		} else {
			instances[i], errs[i] = taskInstanceAt(folder.root, queue, item)
		}
	}
	return instances, errs
}

// taskInstanceAt is taskInstanceIn for item, a task folder in state, its open state folder.
func taskInstanceAt(state *os.Root, queue queueIdentityRecord, item Item) (TaskInstance, error) {
	opened, err := openRealSubroot(state, item.ID)
	if err != nil {
		return TaskInstance{}, err
	}
	defer opened.Close()
	task, err := readTaskIdentityIn(opened)
	if err != nil {
		return TaskInstance{}, err
	}
	// openRealSubroot checked that this is the real folder it named, not a link.
	info, err := opened.Stat(".")
	if err != nil {
		return TaskInstance{}, err
	}
	generation, err := folderGeneration(item.Dir, info)
	if err != nil {
		return TaskInstance{}, err
	}
	return TaskInstance{
		Ref:        TaskRef{QueueID: queue.ID, TaskID: task.ID, ID: item.ID},
		Generation: generation,
	}, nil
}

func sameTaskInstance(a, b TaskInstance) bool {
	return a.Ref == b.Ref && a.Generation.SameInstanceAs(b.Generation)
}
