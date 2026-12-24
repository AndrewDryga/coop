package forkspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// Refuse redirected strong metadata before any operational view can reconcile
// HEAD. Check containing execution roots too: host calls may start in a child.
func validateIsolatedGitAccess(workspace string) error {
	path, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	var metadataRoots []string
	for {
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			metadataRoots = append(metadataRoots, path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(path)
		if strings.HasSuffix(parent, Suffix) && ValidExistingName(filepath.Base(path)) {
			repo := strings.TrimSuffix(parent, Suffix)
			identity, present, err := ReadGeneration(repo, filepath.Base(path))
			if err != nil {
				return err
			}
			isolated := false
			if present {
				isolated, err = IsolatedGeneration(repo, identity)
				if err != nil {
					return err
				}
			}
			// Binding or converting an ordinary fork's record itself needs host Git. Do not
			// apply strong admission to it or recursively demand a converted anchor.
			if !isolated {
				path = parent
				continue
			}
			if err := ValidateGenerationWorkspace(repo, identity); err != nil {
				return err
			}
			// Missing root metadata must not fall through to an ancestor repository.
			if err := ValidateIndependentGit(path); err != nil {
				return fmt.Errorf("isolated host Git admission: %w", err)
			}
			for _, root := range metadataRoots {
				if root == path {
					continue
				}
				if err := ValidateIndependentGit(root); err != nil {
					return fmt.Errorf("isolated host Git admission: %w", err)
				}
			}
			return nil
		}
		if parent == path {
			return nil
		}
		path = parent
	}
}

// GitMetadataDirectories resolves the parent's administrative and common stores as data only.
// Linked worktrees and separate gitdirs must be fenced alongside the checkout itself.
func GitMetadataDirectories(workspace string) ([]string, error) {
	workspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, err
	}
	metadata := filepath.Join(workspace, ".git")
	info, err := os.Lstat(metadata)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		data, present, err := readGitPointerFile(metadata)
		if err != nil || !present {
			return nil, errors.Join(errors.New("parent Git directory cannot be inspected"), err)
		}
		line := strings.TrimSpace(string(data))
		if !strings.HasPrefix(line, "gitdir:") {
			return nil, errors.New("parent .git is not a Git directory pointer")
		}
		metadata, err = resolveGitPointer(workspace, []byte(strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))), "Git-directory")
		if err != nil {
			return nil, err
		}
	}
	metadata, err = filepath.EvalSymlinks(metadata)
	if err != nil {
		return nil, err
	}
	data, present, err := readGitPointerFile(filepath.Join(metadata, "commondir"))
	if err != nil {
		return nil, err
	}
	roots := []string{metadata}
	if present {
		common, err := resolveGitPointer(metadata, data, "common-directory")
		if err != nil {
			return nil, err
		}
		if common != metadata {
			roots = append(roots, common)
		}
	}
	for _, root := range roots {
		info, err := os.Lstat(root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("parent Git metadata root is not a real directory")
		}
	}
	return roots, nil
}

// IndependentShallowCommits is what an isolated workspace's own .git/shallow lists, none without
// one. The box can write that file, so it is read without following a link and only up to 1 MiB.
func IndependentShallowCommits(workspace string) ([]string, error) {
	root, err := safefile.OpenRoot(filepath.Join(workspace, ".git"))
	if err != nil {
		return nil, err
	}
	data, err := safefile.ReadRegular(root, "shallow", 1<<20)
	err = errors.Join(err, root.Close())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return strings.Fields(string(data)), err
}

// ValidateIndependentGit refuses metadata redirectors before host capture. Isolated execution
// owns a real .git and object store; a gitfile, alternate, hardlink or symlink cannot restore
// write authority over the parent. Callers must also fence live sandbox writers before capture.
func ValidateIndependentGit(workspace string) error {
	return validateIndependentGit(workspace, filepath.WalkDir)
}

var errIndependentGitChanged = errors.New("isolated Git metadata changed during inspection")

// sharedGitFile is a file under .git whose link count is not one. It is refused, but only when
// every pass meets one. Git itself gives a new object or pack its name by hard link and removes
// the temporary name afterwards, so its own files have two names for a moment: beside a box that
// commits and repacks, 65 of 277050 inspections met such a file. A link that stays is met by every
// pass. One that is gone by a later pass is accepted whoever made it, which is what a single pass
// a moment later would have said too: a pass never was a snapshot, only "each file had one name
// when it was looked at".
type sharedGitFile struct{ path string }

func (e sharedGitFile) Error() string {
	return "isolated Git metadata is not independently owned: " + e.path
}

// independentGitPause is how long the inspection waits before another pass. Without it a small
// .git is walked again within the same moment, and all the passes meet the one file Git has not
// finished publishing.
var independentGitPause = 2 * time.Millisecond

func validateIndependentGit(workspace string, walk func(string, fs.WalkDirFunc) error) error {
	var err error
	for pass := range 3 {
		if pass > 0 {
			time.Sleep(time.Duration(pass) * independentGitPause)
		}
		err = validateIndependentGitOnce(workspace, walk)
		if !errors.Is(err, errIndependentGitChanged) && !errors.As(err, new(sharedGitFile)) {
			return err
		}
		// Git maintenance can unlink a listed lock before Info, and Git publishes an object under
		// two names for a moment. Discard the partial pass and inspect everything again, never
		// exempt the path from independent-ownership checks. A pass counts only when it met
		// nothing wrong anywhere.
	}
	return err
}

func validateIndependentGitOnce(workspace string, walk func(string, fs.WalkDirFunc) error) error {
	return validateIndependentStore(filepath.Join(workspace, ".git"), walk)
}

// ValidateReviewModule runs only after writers to the disposable preview
// have stopped. A native submodule may point into its immediate parent's
// private store. Never follow a pointer elsewhere, even to another checkout.
func ValidateReviewModule(parent, child string) error {
	path := filepath.Join(child, ".git")
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return ValidateIndependentGit(child)
	}
	if !st.Mode().IsRegular() {
		return errors.New("unexpected submodule Git pointer type")
	}
	data, err := readGitPointerNoFollow(path)
	if err != nil {
		return err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || target == "" || filepath.IsAbs(target) {
		return errors.New("invalid private submodule Git pointer")
	}
	store := filepath.Join(child, target)
	super, _, err := gitDirsOf(parent)
	if err != nil {
		return err
	}
	modules := filepath.Join(super, "modules")
	if store == modules || !within(store, modules) {
		return errors.New("submodule Git directory is outside the review copy")
	}
	// The parent's entire metadata tree was checked for links before
	// descending. Validate this store's own redirects and backlink too.
	if err := validateIndependentStore(store, filepath.WalkDir); err != nil {
		return err
	}
	return checkSubmodule(child, store)
}

func validateIndependentStore(metadata string, walk func(string, fs.WalkDirFunc) error) error {
	objects := filepath.Join(metadata, "objects")
	for _, path := range []string{"commondir", "objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(metadata, path)); !errors.Is(err, os.ErrNotExist) {
			return errors.Join(fmt.Errorf("isolated Git cannot use %s", path), err)
		}
	}
	for _, path := range []string{metadata, objects} {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("isolated Git requires its own real directory: %s", path)
		}
	}
	return walk(metadata, func(path string, entry fs.DirEntry, err error) error {
		// A folder Git removed after it was listed (an emptied objects folder, a quarantine) is a
		// change like an entry that vanished before Info.
		if errors.Is(err, os.ErrNotExist) && path != metadata && path != objects {
			return errors.Join(errIndependentGitChanged, err)
		}
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) && path != metadata && path != objects {
			return errors.Join(errIndependentGitChanged, err)
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || !ok {
			return fmt.Errorf("isolated Git metadata is not independently owned: %s", path)
		}
		if stat.Nlink != 1 {
			return sharedGitFile{path: path}
		}
		return nil
	})
}
