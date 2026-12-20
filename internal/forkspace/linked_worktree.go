package forkspace

import (
	"errors"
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
