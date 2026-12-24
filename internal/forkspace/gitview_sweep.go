package forkspace

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// viewName is the name openGitView gives a view: the first eight bytes of its git dir's hash.
var viewName = regexp.MustCompile(`^[0-9a-f]{16}$`)

// An interrupted snapshot has no user edits to retain. Match only the
// private name created by gitScratchDir and require proof its owner exited.
var snapshotName = regexp.MustCompile(`^snapshot-([1-9][0-9]{0,9})-([a-f0-9]+)-[0-9]{1,10}$`)

func abandonedSnapshot(name string) bool {
	parts := snapshotName.FindStringSubmatch(name)
	if parts == nil {
		return false
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	token, err := hex.DecodeString(parts[2])
	return err == nil && OwnerProvablyDead(ProcessIdentityOf(pid, string(token)))
}

// SweepGitViews removes abandoned snapshots and persistent views whose repository is gone.
// It reports how many it removed. Every eval, session and temporary repository leaves its view behind, and a view is
// rebuilt on its next use, so dropping one costs nothing. A test binary sweeps only a root it was
// pointed at, never the real one.
func SweepGitViews() (int, error) {
	if os.Getenv(GitViewRootEnv) == "" && strings.HasSuffix(os.Args[0], ".test") {
		return 0, nil
	}
	path, err := GitViewRoot()
	if err != nil {
		return 0, err
	}
	return sweepGitViews(path)
}

// Remove a persistent view only if its objects link names a store that no longer exists. A view
// still being laid out has no link yet, a store that cannot be checked is kept, a view holding an
// unfinished rebase or merge is kept (only it holds that state, and its repository may just be on
// a disk that is not mounted), and nothing under the root is followed: an entry that is not a
// plain directory is left alone.
func sweepGitViews(path string) (int, error) {
	root, err := os.OpenRoot(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, name := range names {
		snapshot := abandonedSnapshot(name)
		if !snapshot && !viewName.MatchString(name) {
			continue
		}
		if info, err := root.Lstat(name); err != nil || !info.IsDir() {
			continue
		}
		if !snapshot {
			target, err := root.Readlink(filepath.Join(name, "objects"))
			if err != nil || !filepath.IsAbs(target) {
				continue
			}
			if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if holdsOperation(root, name) {
				continue
			}
		}
		if err := root.RemoveAll(name); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// holdsOperation is viewHoldsOperation inside the sweep's root, so a view swapped for a link after
// its check cannot steer the read elsewhere.
func holdsOperation(root *os.Root, view string) bool {
	for _, name := range viewOperationState {
		if _, err := root.Lstat(filepath.Join(view, name)); err == nil {
			return true
		}
	}
	return false
}
