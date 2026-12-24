package fsidentity

import (
	"errors"
	"os"
	"path/filepath"
)

// AliasesAncestor compares the source inode with every existing ancestor of path.
// Callers separately check lexical overlap, including paths that do not exist yet.
func AliasesAncestor(root, path string) (bool, error) {
	return AliasesAncestorWithStat(root, path, os.Stat)
}

// AliasesAncestorWithStat lets a single validation compare many paths
// against the same observations. The caller must recheck any saved identities.
func AliasesAncestorWithStat(root, path string, stat func(string) (os.FileInfo, error)) (bool, error) {
	rootInfo, err := stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := stat(current)
		if err == nil && os.SameFile(rootInfo, info) {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false, nil
		}
	}
}
