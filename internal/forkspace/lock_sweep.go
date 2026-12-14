package forkspace

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// SweepForkRecords is the daily pass's share of coop fork rm --gone, looking at no more than limit
// folders and lock files, and says how many it removed: the records folders that hold nothing but
// lock files no process holds (GoneForkRecords' Empty), and, in the other folders, each fork lock
// file no process holds whose fork has no record left there. Earlier builds left one such lock for
// every fork they removed, and a sessions-service discard did until it unlinked its own. Removing a
// gone project's records, or any record, stays a person's command.
func SweepForkRecords(limit int, now time.Time) (int, error) {
	forks, err := openForksFolder()
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	defer forks.Close()
	entries, err := fs.ReadDir(forks.FS(), ".")
	if err != nil {
		return 0, err
	}
	budget, removed := limit, 0
	for _, entry := range entries {
		if budget <= 0 {
			break
		}
		if !entry.IsDir() || !validRecordsKey(entry.Name()) {
			continue
		}
		budget--
		switch _, empty, err := goneRecordsFolder(forks, entry.Name(), now); {
		case err != nil:
		case empty:
			if removeEmptyFolder(forks, entry.Name()) {
				removed++
			}
		default:
			removed += removeUnusedForkLocks(forks, entry.Name(), now, &budget)
		}
	}
	return removed, nil
}

// removeUnusedForkLocks removes the lock files in the records folder key whose fork has no record:
// no other file at the top named <fork>.*, no temporary .<fork>.* and no reservation. A name that
// another fork's records also start with (fork a beside fork a.b) only keeps more locks.
func removeUnusedForkLocks(forks *os.Root, key string, now time.Time, budget *int) int {
	folder, err := forks.OpenRoot(key)
	if err != nil {
		return 0
	}
	defer folder.Close()
	names, err := folderNames(folder, ".")
	if err != nil {
		return 0
	}
	reserved, err := folderNames(folder, "reservations")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	removed := 0
	for _, file := range names {
		if *budget <= 0 {
			break
		}
		name, ok := strings.CutSuffix(file, ".lock")
		if !ok || !forkLockFile(file) {
			continue
		}
		*budget--
		if !hasForkRecord(names, name, file) && !hasForkRecord(reserved, name, "") && removeUnheldLock(folder, file, now) {
			removed++
		}
	}
	return removed
}

func folderNames(folder *os.Root, path string) ([]string, error) {
	dir, err := folder.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// hasForkRecord says whether sorted holds a file of fork name other than self.
func hasForkRecord(sorted []string, name, self string) bool {
	for _, prefix := range []string{name + ".", "." + name + "."} {
		for i := sort.SearchStrings(sorted, prefix); i < len(sorted) && strings.HasPrefix(sorted[i], prefix); i++ {
			if sorted[i] != self {
				return true
			}
		}
	}
	return false
}

// removeUnheldLock unlinks the lock file while it holds it, taken without waiting, so never one a
// process holds; a coop command that opened it meanwhile finds it unlinked once it holds it and
// locks a new one (lockStateFile). A lock made within emptyRecordsAge may be a fork being created.
func removeUnheldLock(folder *os.Root, file string, now time.Time) bool {
	f, err := folder.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < emptyRecordsAge {
		return false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if linked, err := folder.Lstat(file); err != nil || !os.SameFile(info, linked) {
		return false
	}
	return folder.Remove(file) == nil
}
