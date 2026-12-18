package forkspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WorktreeParent returns the main checkout only for a registered linked
// worktree. The child's pointer alone is untrusted. safeExcludeTarget also
// requires Git's private entry under the main repository to point back.
func WorktreeParent(tree string) string {
	if info, err := os.Lstat(filepath.Join(tree, ".git")); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	common, _, err := safeExcludeTarget(tree)
	if err != nil || filepath.Base(common) != ".git" {
		return ""
	}
	parent := filepath.Dir(common)
	if within(parent, tree) || sameFile(filepath.Dir(tree), Home(parent)) {
		return "" // A managed fork keeps its creation-time approvals.
	}
	if _, err := os.Lstat(filepath.Join(common, "commondir")); !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	return parent
}

// linkedWorktreeAdmin is the folder Git keeps in the project's repository for a fork whose folder
// is a linked worktree of it, as older Coop builds made forks: <common dir>/worktrees/<id>, named
// by the fork's `.git` file. Once the fork's folder is gone, that folder is a dangling worktree
// entry until something prunes it.
//
// A box can write the fork's `.git` file, so the pointer is trusted only as far as gitDirsOf
// proves it (the admin folder's gitdir file names this fork back) and only when it lands in the
// project's own worktrees folder. A pointer anywhere else is no worktree of this project:
// findLinkedWorktreeAdmin reports false, and removing the fork deletes nothing outside its folder.
type linkedWorktreeAdmin struct {
	worktrees string      // <the project's common git dir>/worktrees
	name      string      // the admin folder's name in it
	gitDir    string      // its path as the fork's git view is keyed
	info      os.FileInfo // its identity when proved, so a folder swapped in later is kept
}

func findLinkedWorktreeAdmin(repo, ws string) (linkedWorktreeAdmin, bool) {
	if info, err := os.Lstat(filepath.Join(ws, ".git")); err != nil || !info.Mode().IsRegular() {
		return linkedWorktreeAdmin{}, false
	}
	gitDir, commonDir, err := gitDirsOf(ws)
	if err != nil || gitDir == commonDir {
		return linkedWorktreeAdmin{}, false
	}
	_, projectCommon, err := gitDirsOf(repo)
	if err != nil || !sameFile(commonDir, projectCommon) {
		return linkedWorktreeAdmin{}, false
	}
	worktrees := filepath.Join(projectCommon, "worktrees")
	if info, err := os.Lstat(worktrees); err != nil || !info.IsDir() || !sameFile(filepath.Dir(gitDir), worktrees) {
		return linkedWorktreeAdmin{}, false
	}
	admin := linkedWorktreeAdmin{worktrees: worktrees, name: filepath.Base(gitDir), gitDir: gitDir}
	info, err := os.Lstat(filepath.Join(worktrees, admin.name))
	if err != nil || !info.IsDir() || !sameFile(filepath.Join(worktrees, admin.name), gitDir) {
		return linkedWorktreeAdmin{}, false
	}
	admin.info = info
	return admin, true
}

// remove deletes the admin folder, as `git worktree prune` would once the worktree is gone, through
// a handle on the worktrees folder so no link in it is followed, and that folder too once empty.
// The caller has already moved the fork's folder away from its name.
func (a linkedWorktreeAdmin) remove() error {
	root, err := os.OpenRoot(a.worktrees)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(a.name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, a.info) {
		return fmt.Errorf("%s changed after co:op checked it, and co:op kept it; remove it with: git worktree prune", filepath.Join(a.worktrees, a.name))
	}
	if err := root.RemoveAll(a.name); err != nil {
		return fmt.Errorf("remove the fork's worktree entry %s: %w; remove it with: git worktree prune", filepath.Join(a.worktrees, a.name), err)
	}
	_ = removeGitView(a.gitDir)
	_ = os.Remove(a.worktrees) // git's prune drops the folder once it holds no worktree
	return nil
}
