package forkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// ReviewBranchInUse protects a person's checkout across forced review updates
// and cleanup. The trusted Git view omits other worktrees. Ask Git for their
// actual checkouts, then check the operations that temporarily detach HEAD
// under the common administrative directory, never a worktree-supplied path.
func ReviewBranchInUse(ctx context.Context, repo, ref string) (bool, error) {
	list, err := GitRefCommand(ctx, repo, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return false, fmt.Errorf("check worktrees before updating %s: %w", ref, err)
	}
	for field := range strings.SplitSeq(string(list), "\x00") {
		if field == "branch "+ref {
			return true, nil
		}
	}
	_, commonDir, err := gitDirsOf(repo)
	if err != nil {
		return false, err
	}
	common, err := safefile.OpenRoot(commonDir)
	if err != nil {
		return false, err
	}
	defer common.Close()
	if busy, err := operationUsesBranch(common, ref); busy || err != nil {
		return busy, err
	}
	trees, err := safefile.OpenDir(common, "worktrees")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer trees.Close()
	for {
		entries, err := trees.ReadDir(128)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !entry.IsDir() {
				continue
			}
			tree, err := safefile.OpenDir(trees, entry.Name())
			if err != nil {
				return false, err
			}
			busy, err := operationUsesBranch(tree, ref)
			tree.Close()
			if busy || err != nil {
				return busy, err
			}
		}
	}
}

// ReviewBranchHasOwnCommits reports whether tip, the commit repo's review/<name> branch is on, holds
// work co:op did not put there: a person made the branch, or committed on it. Everything co:op
// points it at came out of the fork at ws, which keeps its rewritten commits too, so a commit that
// neither the fork nor the checked out branch has exists only on that branch. ws is "" before the
// fork is made, when nothing on the branch can be co:op's. A fork that borrows objects the project does
// not borrow is no witness either: its box can point it at the project's own, which hold every commit.
// Nor is one whose file for tip is a link, which can name the project's file, or holds something else.
func ReviewBranchHasOwnCommits(ctx context.Context, repo, ws, tip string) (bool, error) {
	if !ValidObjectID(tip) {
		return false, errors.New("invalid review branch commit")
	}
	if ws != "" {
		holds, err := forkHoldsCommit(ctx, repo, ws, tip)
		if err != nil || holds {
			return false, err
		}
	}
	_, err := ObserveGit(ctx, repo, "merge-base", "--is-ancestor", tip, "HEAD")
	if err == nil {
		return false, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return false, fmt.Errorf("check who made the review branch's commits: %w", err)
	}
	return true, nil
}

// forkHoldsCommit reports whether the fork at ws has the commit tip in its own store. The fork's box
// writes that store, so whatever cannot be read there, such as an empty file at the object's path, is
// no witness, and no error either: the box could stop every review and removal of the fork with one.
func forkHoldsCommit(ctx context.Context, repo, ws, tip string) (bool, error) {
	// One refused here, such as a linked objects folder, is no witness for the same reason.
	_, common, err := gitDirsOf(ws)
	if err != nil {
		return false, ctx.Err()
	}
	linked := func() bool {
		info, err := os.Lstat(filepath.Join(common, "objects", tip[:2], tip[2:]))
		return err == nil && !info.Mode().IsRegular() || err != nil && !errors.Is(err, os.ErrNotExist)
	}
	if borrows, err := borrowsOtherObjects(repo, ws); err != nil || borrows || linked() {
		return false, ctx.Err()
	}
	// Not cat-file -e, which any file at the object's path satisfies: peeling hashes the object.
	_, err = ObserveGit(ctx, ws, "rev-parse", "--verify", "--quiet", tip+"^{commit}")
	// A running box can put a link there after the check above.
	return err == nil && !linked(), ctx.Err()
}

// borrowsOtherObjects reports whether the fork at ws reads objects from a store that repo does not. Git
// copies the project's own list into a clone of it, so a fork of a project made with clone --shared
// or --reference has one honestly.
func borrowsOtherObjects(repo, ws string) (bool, error) {
	forks, err := alternateStores(ws)
	if err != nil || len(forks) == 0 {
		return false, err
	}
	projects, err := alternateStores(repo)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(forks, func(store string) bool { return !slices.Contains(projects, store) }), nil
}

// alternateStores lists the object folders repo's alternates file names.
func alternateStores(repo string) ([]string, error) {
	_, common, err := gitDirsOf(repo)
	if err != nil {
		return nil, err
	}
	dir, err := safefile.OpenRoot(common)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	data, err := safefile.ReadRegular(dir, "objects/info/alternates", 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var stores []string
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !filepath.IsAbs(line) {
			line = filepath.Join(common, "objects", line)
		}
		if real, err := filepath.EvalSymlinks(line); err == nil {
			line = real
		}
		stores = append(stores, filepath.Clean(line))
	}
	return stores, nil
}

func operationUsesBranch(tree *os.File, ref string) (bool, error) {
	for _, path := range []string{"BISECT_START", "rebase-merge/head-name", "rebase-apply/head-name", "rebase-merge/update-refs"} {
		data, err := safefile.ReadRegular(tree, path, gitPointerLimit)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if line == ref || path == "BISECT_START" && line == strings.TrimPrefix(ref, "refs/heads/") {
				return true, nil
			}
		}
	}
	return false, nil
}
