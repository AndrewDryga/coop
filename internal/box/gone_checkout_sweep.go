package box

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

// goneCheckoutAge is how long a record must have gone unwritten before the daily sweep removes it
// for a checkout that is gone: a checkout moved away for a while, or a disk that is not attached
// yet looks like a deleted folder, gets that long to come back.
const goneCheckoutAge = 30 * 24 * time.Hour

// SweepGoneHiddenFiles removes hidden-files records, looking at no more than limit of them, and says
// how many it removed: an empty one (it remembers nothing, so it means what no record does), and one
// whose checkout is gone (forkspace.ProjectGone) and that no launch has written for goneCheckoutAge.
// A record from before version 2 does not say its checkout, so unless it is empty it stays until a
// launch rewrites it. Each record's lock goes with it, and a lock with no record goes too, both only
// while this pass holds the lock (lockHiddenFiles re-checks the name).
func SweepGoneHiddenFiles(limit int, now time.Time) (int, error) {
	dir, err := serviceStateRoot("hidden-files")
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	var keys []string
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json.lock")
		if !ok {
			key, ok = strings.CutSuffix(entry.Name(), ".json")
		}
		if ok && validHiddenFilesKey(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	removed := 0
	var errs []error
	for _, key := range keys[:min(len(keys), max(limit, 0))] {
		gone, err := sweepHiddenFilesKey(dir, key, now)
		if err != nil {
			errs = append(errs, err)
		}
		if gone {
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

func validHiddenFilesKey(key string) bool {
	return len(key) == 64 && strings.Trim(key, "0123456789abcdef") == ""
}

// sweepHiddenFilesKey takes the lock without waiting, so never one a launch holds, and a launch that
// waits on it meanwhile finds it unlinked once it holds it and locks a new one (lockHiddenFiles).
func sweepHiddenFilesKey(dir, key string, now time.Time) (bool, error) {
	record := filepath.Join(dir, key+".json")
	lock := record + ".lock"
	_, err := os.Lstat(lock)
	hadLock := err == nil
	file, err := os.OpenFile(lock, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return false, nil // not a plain file: nothing of the sweep's
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false, nil
	}
	defer unix.Flock(int(file.Fd()), unix.LOCK_UN)
	if linked, err := os.Lstat(lock); err != nil || !os.SameFile(info, linked) {
		return false, nil
	}
	removed := false
	if hiddenFilesRecordGone(record, key, now) {
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		removed = true
	}
	_, err = os.Lstat(record)
	if errors.Is(err, fs.ErrNotExist) || !hadLock {
		if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		removed = removed || hadLock
	}
	return removed, nil
}

// hiddenFilesRecordGone keeps whatever it cannot read or judge.
func hiddenFilesRecordGone(path, key string, now time.Time) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var record struct {
		Version int               `json:"version"`
		Repo    string            `json:"repo"`
		Files   []json.RawMessage `json:"files"`
	}
	if json.Unmarshal(data, &record) != nil {
		return false
	}
	if record.Version == hiddenFilesVersion && len(record.Files) == 0 {
		return true
	}
	return record.Version == hiddenFilesVersion && filepath.IsAbs(record.Repo) &&
		hiddenFilesName(record.Repo) == key+".json" && now.Sub(info.ModTime()) >= goneCheckoutAge &&
		forkspace.ProjectGone(record.Repo)
}

// SweepGoneServiceApprovals removes the service approvals, looking at no more than limit of them,
// whose workspace is gone (forkspace.ProjectGone) and that nobody has approved again for
// goneCheckoutAge, and says how many it removed. An approval grants only the checkout its anchor's
// marker sits in, so once that checkout is gone it grants nothing; an approval of a checkout that
// exists stays, whatever its Compose file says now.
func SweepGoneServiceApprovals(limit int, now time.Time) (int, error) {
	dir, err := serviceApprovalRoot()
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	removed, examined := 0, 0
	var errs []error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") || !entry.Type().IsRegular() {
			continue
		}
		if examined == limit {
			break
		}
		examined++
		gone, err := removeGoneServiceApproval(filepath.Join(dir, entry.Name()), now)
		if err != nil {
			errs = append(errs, err)
		}
		if gone {
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

func removeGoneServiceApproval(path string, now time.Time) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < goneCheckoutAge {
		return false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, nil
	}
	var approval struct {
		Workspace string `json:"workspace"`
	}
	if json.Unmarshal(data, &approval) != nil || !filepath.IsAbs(approval.Workspace) || !forkspace.ProjectGone(approval.Workspace) {
		return false, nil
	}
	// An approval written meanwhile replaced the file: it is judged on the next pass.
	if current, err := os.Lstat(path); err != nil || !os.SameFile(info, current) {
		return false, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// SweepGoneNetworkRecords removes the network store's build records of projects that no longer exist,
// its refused builds, its records of earlier Apple images, and its build records and memos of images
// rt no longer has, all once networkstate.ExecutionRetention has passed. A runtime that cannot list
// its images, or whose daemon changed meanwhile, keeps every image's memo and a live project's
// build records.
func SweepGoneNetworkRecords(ctx context.Context, rt runtime.Runtime, now time.Time) (int, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return 0, err
	}
	evidence, err := networkstate.OpenEvidence(root, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil // no filtered run was ever recorded on this host
	}
	if err != nil {
		return 0, err
	}
	defer evidence.Close()
	removed, buildErr := evidence.RemoveGoneProjectBuilds(ctx, FilteredProjectImageName, now)
	refusals, err := evidence.RemoveOldBuildRefusals(ctx, now)
	removed, buildErr = removed+refusals, errors.Join(buildErr, err)
	if base := appleBase(); IsManagedBase(base) { // else its definition is unknown
		apple, err := evidence.RemoveOldAppleRecords(ctx, base, now)
		removed, buildErr = removed+apple, errors.Join(buildErr, err)
	}
	daemon, err := rt.DaemonID(ctx)
	if err != nil {
		return removed, errors.Join(buildErr, err)
	}
	ids, err := rt.LocalImageIDs(ctx)
	if err != nil {
		return removed, errors.Join(buildErr, err)
	}
	// The two answers above follow the current Docker context, so a switch between them would judge one
	// daemon's records by another's images. The next day's pass asks again.
	if after, err := rt.DaemonID(ctx); err != nil || after != daemon {
		return removed, errors.Join(buildErr, err)
	}
	present := make(map[string]bool, len(ids))
	for _, id := range ids {
		present[id] = true
	}
	if daemon != "" { // Podman and Apple Container have none
		builds, err := evidence.RemoveBuildsWithoutImages(ctx, daemon, present, now)
		removed, buildErr = removed+builds, errors.Join(buildErr, err)
	}
	memos, err := evidence.RemoveGoneImageRecords(ctx, present, now)
	return removed + memos, errors.Join(buildErr, err)
}
