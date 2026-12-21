package tasks

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

// A lock from before identity records (lease_sweep.go) names no queue, so the daily sweep keeps it.
// About 74k of them came from September's tests. `coop tasks rm --old-locks` deletes them by a
// person's hand, never on its own: a lock that names nothing cannot be proved dead, only unheld.

// oldLeaseLockExamples is how many file names the preview shows.
const oldLeaseLockExamples = 3

type oldLeaseLock struct {
	key      string
	modified time.Time
}

// findOldLeaseLocks lists the registry's old locks: <key>.lock files of the old shape that are the
// only file of their key, so no identity, lease or other record names them. A link, a folder or a
// file of any other name is never one.
func findOldLeaseLocks(registry *os.Root, now time.Time) ([]oldLeaseLock, error) {
	folder, err := registry.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := folder.Readdirnames(-1)
	_ = folder.Close()
	if err != nil {
		return nil, err
	}
	named := map[string]bool{} // keys some other record names
	var keys []string
	for _, name := range names {
		if key, ok := strings.CutSuffix(name, ".lock"); ok && validLeaseKey(key) {
			keys = append(keys, key)
		} else if len(name) > 64 && validLeaseKey(name[:64]) {
			named[name[:64]] = true
		}
	}
	slices.Sort(keys)
	var locks []oldLeaseLock
	for _, key := range keys {
		if named[key] {
			continue
		}
		info, err := registry.Lstat(key + ".lock")
		if err != nil || !isOldLeaseLock(info, now) {
			continue
		}
		locks = append(locks, oldLeaseLock{key: key, modified: info.ModTime()})
	}
	return locks, nil
}

// oldLeaseLockMinAge keeps a lock just created: Coop creates a lock and then takes it, and a
// completion window's lock never gets an identity record, so a fresh empty lock is not an old one.
const oldLeaseLockMinAge = 24 * time.Hour

// isOldLeaseLock is the shape of an old lock file: a regular empty file at least a day old.
func isOldLeaseLock(info os.FileInfo, now time.Time) bool {
	return info.Mode().IsRegular() && info.Size() == 0 && now.Sub(info.ModTime()) >= oldLeaseLockMinAge
}

// removeOldLeaseLock deletes one old lock while this process holds it shared, taken without
// waiting. Every lease, completion and window owner holds its lock exclusively, so this fails on
// any lock such a process holds. A folder's run lock is the exception: a close holds it shared,
// and it is empty for good. Its own record keeps it from being listed (lockLoopRun), and one from
// before that record is taken again by its holder if it is unlinked meanwhile; observers and receipt reads hold it shared for an instant and so are
// never made to see a busy lock, which could move a done task out of done (the daily sweep's
// exclusive lock is safe only for a gone queue). A process that opened the file meanwhile finds it
// unlinked once it holds it and locks a new one (lockLeaseAuthorityWith). A lock that gained an
// identity record or changed since it was listed stays.
func removeOldLeaseLock(registry *os.Root, key string, now time.Time) (bool, error) {
	lock, err := registry.OpenFile(key+".lock", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, nil
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
		return false, nil
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	info, err := lock.Stat()
	if err != nil || !isOldLeaseLock(info, now) {
		return false, nil
	}
	if linked, err := registry.Lstat(key + ".lock"); err != nil || !os.SameFile(info, linked) {
		return false, nil
	}
	// The two records a lock can gain after it was listed: a task lock's identity and a run lock's mark.
	for _, record := range []string{".task.json", loopRunMarkSuffix} {
		if _, err := registry.Lstat(key + record); !errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	if err := registry.Remove(key + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// removeOldLeaseLocks is `coop tasks rm --old-locks`: it shows what it would delete, asks, then
// deletes each old lock no process holds.
func removeOldLeaseLocks(yes bool) (int, error) {
	dir, err := leaseAuthorityRoot()
	if err != nil {
		return -1, err
	}
	registry, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		ui.Note("No old lock files to delete.")
		return 0, nil
	} else if err != nil {
		return -1, err
	}
	defer registry.Close()
	now := time.Now()
	locks, err := findOldLeaseLocks(registry, now)
	if err != nil {
		return -1, err
	}
	if len(locks) == 0 {
		ui.Note("No old lock files to delete.")
		return 0, nil
	}
	oldest, newest := locks[0].modified, locks[0].modified
	for _, lock := range locks[1:] {
		if lock.modified.Before(oldest) {
			oldest = lock.modified
		}
		if lock.modified.After(newest) {
			newest = lock.modified
		}
	}
	ui.Note("Delete %s that name no task\n", ui.Count(len(locks), "empty lock file"))
	ui.Note("  Folder:   %s", ui.SafeInline(dir))
	ui.Note("  Created:  %s to %s", oldest.Format(time.DateOnly), newest.Format(time.DateOnly))
	for i, lock := range locks[:min(len(locks), oldLeaseLockExamples)] {
		label := ""
		if i == 0 {
			label = "Files:"
		}
		ui.Note("  %-9s %s.lock", label, lock.key)
	}
	if len(locks) > oldLeaseLockExamples {
		ui.Note("  %-9s and %d more", "", len(locks)-oldLeaseLockExamples)
	}
	ui.Note("")
	if err := ui.DestroyGate("Delete these lock files", yes); err != nil {
		return ui.DeclineExit(err), cancelledDeletion(err, "coop tasks rm", "No lock files deleted.")
	}
	removed := 0
	for _, lock := range locks {
		gone, err := removeOldLeaseLock(registry, lock.key, now)
		if err != nil {
			return -1, fmt.Errorf("deleted %s, then stopped: %w", ui.Count(removed, "lock file"), err)
		}
		if gone {
			removed++
		}
	}
	ui.OK("Deleted %s", ui.Count(removed, "lock file"))
	if kept := len(locks) - removed; kept > 0 {
		ui.Note("Kept %s: held or changed since listed", ui.Count(kept, "lock file"))
	}
	return 0, nil
}
