package forkspace

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// SetupGitEnv preserves configured global and system settings, including
// a person's custom hooks path, but never targets a different repository
// or an ambient config file while planning or applying setup.
func SetupGitEnv() []string {
	return slices.DeleteFunc(withoutGitEnv(os.Environ()), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_CONFIG=")
	})
}

// UsesGitStore checks that the checkout resolves to the expected
// administration directory and has a usable HEAD and object store.
// Matching registration files alone do not establish ownership.
func UsesGitStore(root, store string) bool {
	git, common, err := gitDirsOf(root)
	return err == nil && sameFile(git, store) && gitCanUse(git, common)
}

// HookWorktrees lists the checkouts affected by a repository-local relative
// core.hooksPath. A backlink on its own never identifies a checkout to read.
func HookWorktrees(root string) ([]string, error) {
	git, common, err := gitDirsOf(root)
	if err != nil {
		return nil, err
	}
	if !gitCanUse(git, common) {
		return nil, errors.New("cannot confirm Git worktree")
	}
	store, err := safefile.OpenRoot(common)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	trees, err := safefile.OpenDir(store, "worktrees")
	if errors.Is(err, os.ErrNotExist) && git == common {
		return []string{root}, nil
	}
	if err != nil {
		return nil, err
	}
	defer trees.Close()
	main := filepath.Dir(common)
	if filepath.Base(common) != ".git" {
		return nil, errors.New("cannot identify the main worktree")
	}
	out := []string{main}
	names, err := trees.Readdirnames(65)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > 64 {
		return nil, errors.New("too many worktrees to review Git hooks")
	}
	for _, name := range names {
		data, err := safefile.ReadRegular(trees, filepath.Join(name, "gitdir"), 4096)
		if err != nil {
			return nil, err
		}
		admin := filepath.Join(common, "worktrees", name)
		back := strings.TrimSuffix(string(data), "\n")
		if !filepath.IsAbs(back) {
			back = filepath.Join(admin, back)
		}
		tree := filepath.Dir(back)
		if filepath.Base(back) != ".git" {
			return nil, errors.New("invalid worktree backlink")
		}
		actual, shared, err := gitDirsOf(tree)
		if err != nil || actual != admin || shared != common {
			return nil, errors.New("the Git worktree registration changed")
		}
		out = append(out, tree)
	}
	if !slices.Contains(out, root) {
		return nil, errors.New("missing Git worktree registration")
	}
	slices.Sort(out)
	return out, nil
}
