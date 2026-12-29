package tasks

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// A registry record is named by a hash of its queue root and task id, so nothing could tell whose a
// lock is: on 2026-12-14 the owner's registry held 87,879 lock files, about 74k of them from test
// queues of September. Each lock a lease may create now has an identity record, <key>.task.json,
// naming the two, and the daily pass removes the lease records of a queue that is gone. Old, empty locks
// without related records are the only ones removable without a known queue.

// leaseIdentityVersion versions <key>.task.json (.agent/kb/rules/one-upgrade-for-old-state.md).
const leaseIdentityVersion = 1

type leaseIdentity struct {
	Version int    `json:"version"`
	Root    string `json:"root"` // the resolved queue root the key hashes
	TaskID  string `json:"task_id"`
}

// writeLeaseIdentity records whose lock key is, once. A completion-window lock goes with its window
// (removeLeaseAuthorityLock), so it needs none. A missing record never permits deleting a receipt.
func writeLeaseIdentity(registry *os.Root, key, canonical, id string) {
	if strings.HasPrefix(id, completionWindowLockPrefix) {
		return
	}
	if _, err := registry.Lstat(key + ".task.json"); !errors.Is(err, os.ErrNotExist) {
		return
	}
	data, err := json.Marshal(leaseIdentity{Version: leaseIdentityVersion, Root: canonical, TaskID: id})
	if err == nil {
		_ = AtomicWriteTaskFile(registry, key+".task.json", append(data, '\n'))
	}
}

// SweepGoneLeaseRecords removes the lease records (lock, lease metadata, last holder and identity)
// of queues that are gone, looking at no more than limit identity records, picked at random, and says
// how many keys it cleared. Every other record of such a task (reopen authority, departures, owner records) stays.
func SweepGoneLeaseRecords(limit int) (int, error) {
	dir, err := leaseAuthorityRoot()
	if err != nil {
		return 0, err
	}
	registry, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	defer registry.Close()
	folder, err := registry.Open(".")
	if err != nil {
		return 0, err
	}
	names, err := folder.Readdirnames(-1)
	_ = folder.Close()
	if err != nil {
		return 0, err
	}
	var keys, locks []string
	records := make(map[string]bool)
	for _, name := range names {
		key, suffix, ok := strings.Cut(name, ".")
		if !ok || !validLeaseKey(key) {
			continue
		}
		if suffix == "lock" {
			locks = append(locks, key)
			continue
		}
		records[key] = true
		if suffix == "task.json" {
			keys = append(keys, key)
		}
	}
	// In a new order each pass: past limit records, a fixed order would never reach the last ones.
	rand.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	removed := 0
	var errs []error
	for _, key := range keys[:min(len(keys), max(limit, 0))] {
		gone, err := sweepGoneLeaseKey(registry, key)
		if err != nil {
			errs = append(errs, err)
		}
		if gone {
			removed++
		}
	}
	// Some locks carry completion receipts even though they have no
	// identity record. Never contend with a receipt reader on those.
	now := time.Now()
	rand.Shuffle(len(locks), func(i, j int) { locks[i], locks[j] = locks[j], locks[i] })
	for _, key := range locks {
		if limit <= 0 {
			break
		}
		if records[key] {
			continue
		}
		limit--
		if config.RemoveIdleLock(registry, key+".lock", now, func(info os.FileInfo) bool {
			if info.Size() != 0 {
				return false
			}
			_, err := registry.Lstat(key + ".task.json")
			return errors.Is(err, os.ErrNotExist)
		}) {
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

func validLeaseKey(key string) bool {
	return len(key) == 64 && strings.Trim(key, "0123456789abcdef") == ""
}

// sweepGoneLeaseKey keeps whatever it cannot judge. The lock goes only while this pass holds it,
// taken without waiting, so never one a process holds; a process that opened it meanwhile finds it
// unlinked once it holds it and locks a new one (lockLeaseAuthorityWith). Unlink only the inode held,
// after retiring the records it guards.
func sweepGoneLeaseKey(registry *os.Root, key string) (bool, error) {
	var identity leaseIdentity
	if ok, err := readLeaseRecord(key+".task.json", &identity); err != nil || !ok ||
		identity.Version != leaseIdentityVersion || !filepath.IsAbs(identity.Root) ||
		leaseKeyOf(identity.Root, identity.TaskID) != key || !leaseQueueGone(identity.Root) {
		return false, nil
	}
	lock, err := registry.OpenFile(key+".lock", os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return false, nil
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false, nil
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if linked, err := registry.Lstat(key + ".lock"); err != nil || !os.SameFile(info, linked) {
		return false, nil
	}
	var current leaseIdentity
	if ok, err := readLeaseRecord(key+".task.json", &current); err != nil || !ok || current != identity || !leaseQueueGone(current.Root) {
		return false, nil
	}
	names := []string{key + ".json", key + ".holder.json", key + ".task.json", key + ".lock"}
	for _, name := range names {
		if err := registry.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

// leaseQueueGone says that a queue's records can go: a queue at <repo>/.agent/tasks goes with its
// repository, which forkspace.ProjectGone judges (so a repository deleted from a folder that still
// holds other work counts, and one on a disk that is not attached, or whose whole parent folder is
// gone, does not); any other queue root is judged the same way by itself.
func leaseQueueGone(root string) bool {
	if repo, ok := strings.CutSuffix(root, string(filepath.Separator)+filepath.Join(".agent", "tasks")); ok {
		return forkspace.ProjectGone(repo)
	}
	return forkspace.ProjectGone(root)
}
