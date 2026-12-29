package forkspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
)

const stagedDiscardCount = 4096

var stagedDiscardSuffix = regexp.MustCompile(`^[0-9a-f]{16}$`)

// StagedDiscardDir is where a workspace waits between "proven removable" and "gone".
//
// Deleting a workspace in place is not resumable: a crash partway through leaves a directory that
// still occupies the fork's name but can no longer be inspected — no .git, no branch, no HEAD — so
// every later plan refuses it and its bytes are stranded for good. Renaming the proven inode into
// this owner-private directory first is a single atomic operation on the same filesystem. After it
// the fork name is free, and what remains is unambiguously coop's own garbage that any later pass
// can finish removing without rebuilding the original Git cleanliness proof.
// A surviving immutable-primary receipt must still prove a supported format and
// the same directory; unknown newer data remains protected.
//
// It is a sibling of the fork workspaces rather than a child of .coop so that storage accounting
// can measure control state and mid-removal garbage as two separate trees instead of subtracting
// one from the other.
func StagedDiscardDir(repo string) string { return filepath.Join(Home(repo), ".discarding") }

// openStagedDiscardDir opens the forks folder, and the staging folder in it, by descriptor without
// following a link (the staging folder made owner-only first, with its parent barrier), so a
// workspace moved between the two never goes where a link a box swapped in points.
func openStagedDiscardDir(repo string) (home, staging *os.File, err error) {
	if err := ensureForkHome(repo); err != nil {
		return nil, nil, err
	}
	if home, err = safefile.OpenRoot(Home(repo)); err != nil {
		return nil, nil, err
	}
	if staging, err = openStateChild(home, StagedDiscardDir(repo), filepath.Base(StagedDiscardDir(repo)), true); err != nil {
		return nil, nil, errors.Join(err, home.Close())
	}
	return home, staging, nil
}

func stagedDiscardName(name string) string { return name + "." + randid.Hex(8) }

// stagedDiscardFork recovers the fork name from a staged entry, and reports false for anything
// that does not carry the exact staging shape — an operator's own copy parked in the control
// directory is data, not garbage.
func stagedDiscardFork(entry string) (string, bool) {
	cut := strings.LastIndex(entry, ".")
	if cut <= 0 || !stagedDiscardSuffix.MatchString(entry[cut+1:]) {
		return "", false
	}
	name := entry[:cut]
	if !ValidExistingName(name) {
		return "", false
	}
	return name, true
}

// StageWorkspaceDiscardLocked moves the exact pinned workspace inode into the staging directory.
// The caller must hold LockState(repo, name) and must have proven the plan; pinned is the
// os.FileInfo from Pin, so a workspace unlinked and recreated under the same name between the
// proof and this move is refused instead of destroyed.
func StageWorkspaceDiscardLocked(repo, name string, pinned os.FileInfo) (string, error) {
	if !ValidExistingName(name) {
		return "", fmt.Errorf("invalid fork name %q", name)
	}
	if pinned == nil {
		return "", errors.New("staging a workspace discard requires its pinned identity")
	}
	workspace := Workspace(repo, name)
	if !SamePinned(workspace, pinned) {
		return "", fmt.Errorf("refusing to stage %q: the workspace is missing or was replaced", workspace)
	}
	if _, _, err := ReadImmutablePrimarySnapshot(workspace); err != nil {
		return "", err
	}
	// Its commits can be pushed and not pulled yet. Broken ones must not keep the fork from being removed.
	if err := RecordForkPointers(context.Background(), repo, name, ""); errors.Is(err, ErrWithheldLFSUnreadable) {
		return "", err
	}
	home, staging, err := openStagedDiscardDir(repo)
	if err != nil {
		return "", err
	}
	defer home.Close()
	defer staging.Close()
	staged := stagedDiscardName(name)
	target := filepath.Join(StagedDiscardDir(repo), staged)
	if err := renameIntoStaging(int(home.Fd()), name, int(staging.Fd()), staged); err != nil {
		return "", fmt.Errorf("stage fork workspace %q for discard: %w", workspace, &os.LinkError{Op: "rename", Old: workspace, New: target, Err: err})
	}
	return target, nil
}

// renameNoReplace is safefile.RenameNew; a test replaces it to stand for a filesystem without one.
var renameNoReplace = safefile.RenameNew

// renameIntoStaging moves from in fromDir to the new name to in toDir. A filesystem without a
// rename that refuses to replace (NFS, SMB, exFAT) answers EINVAL, ENOTSUP or ENOSYS, and there a
// plain rename moves it: to is a random name in the owner-only staging folder, so nothing is there.
func renameIntoStaging(fromDir int, from string, toDir int, to string) error {
	err := renameNoReplace(fromDir, from, toDir, to)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) {
		return unix.Renameat(fromDir, from, toDir, to)
	}
	return err
}

// StagedDiscards lists the staged trees still holding storage. name scopes the answer to one fork;
// "" reports every one.
func StagedDiscards(repo, name string) ([]string, error) {
	entries, err := readFolder(StagedDiscardDir(repo))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read staged discard directory: %w", err)
	}
	if len(entries) > stagedDiscardCount {
		return nil, fmt.Errorf("staged discard directory exceeds %d entries", stagedDiscardCount)
	}
	var staged []string
	for _, entry := range entries {
		fork, ok := stagedDiscardFork(entry.Name())
		if !ok || !entry.IsDir() || name != "" && fork != name {
			continue
		}
		staged = append(staged, filepath.Join(StagedDiscardDir(repo), entry.Name()))
	}
	sort.Strings(staged)
	return staged, nil
}

// PurgeStagedDiscards finishes the removals staging began and returns how many trees it retired.
// It is idempotent, resumable after an interrupted delete, and it confirms the tree is physically
// gone before counting it — a caller may only report a discard receipt once this says so.
func PurgeStagedDiscards(repo, name string) (int, error) {
	staged, err := StagedDiscards(repo, name)
	if err != nil {
		return 0, err
	}
	removed := 0
	var problems []error
	for _, path := range staged {
		if err := removeStagedDiscard(path); err != nil {
			problems = append(problems, err)
			continue
		}
		removed++
	}
	if len(problems) > 0 {
		return removed, errors.Join(problems...)
	}
	// Both tidy-ups mirror Destroy. An empty staging directory would keep telling an operator
	// something is mid-removal, and it would keep the fork root alive past the last fork it held.
	if entries, err := readFolder(StagedDiscardDir(repo)); err == nil && len(entries) == 0 &&
		os.Remove(StagedDiscardDir(repo)) == nil {
		if entries, err := readFolder(Home(repo)); err == nil && len(entries) == 0 {
			_ = os.Remove(Home(repo))
		}
	}
	return removed, nil
}

func removeStagedDiscard(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("staged discard %q is not a real directory", path)
	}
	if _, _, err := ReadImmutablePrimarySnapshot(path); err != nil {
		return err
	}
	removeFoldersInParallel(path)
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove staged discard %q: %w", path, err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("staged discard %q remains after removal", path)
		}
		return fmt.Errorf("verify staged discard %q removal: %w", path, err)
	}
	return nil
}

// removeFoldersInParallel deletes most of the tree at path with a few workers, which halves the
// time for a project of 50,000 files. It is only a head start: the caller deletes
// what is left and reports any failure. The workers stay inside the opened folder, whatever a process
// that still has the tree puts in the place of a folder.
func removeFoldersInParallel(path string) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return
	}
	defer root.Close()
	folders := []string{"."}
	for depth := 0; depth < 4 && len(folders) < 64; depth++ {
		var below []string
		for _, folder := range folders {
			entries, _ := fs.ReadDir(root.FS(), folder)
			for _, entry := range entries {
				if entry.IsDir() {
					below = append(below, filepath.Join(folder, entry.Name()))
				}
			}
		}
		if len(below) == 0 {
			break
		}
		folders = below
	}
	if folders[0] == "." {
		return
	}
	next := make(chan string)
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for folder := range next {
				_ = root.RemoveAll(folder)
			}
		})
	}
	for _, folder := range folders {
		next <- folder
	}
	close(next)
	workers.Wait()
}
