package forkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
// fork is made, when nothing on the branch can be co:op's.
func ReviewBranchHasOwnCommits(ctx context.Context, repo, ws, tip string) (bool, error) {
	if !ValidObjectID(tip) {
		return false, errors.New("invalid review branch commit")
	}
	for _, read := range []struct {
		dir  string
		args []string
	}{
		{ws, []string{"cat-file", "-e", tip}},
		{repo, []string{"merge-base", "--is-ancestor", tip, "HEAD"}},
	} {
		if read.dir == "" {
			continue
		}
		_, err := ObserveGit(ctx, read.dir, read.args...)
		if err == nil {
			return false, nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return false, fmt.Errorf("check who made the review branch's commits: %w", err)
		}
	}
	return true, nil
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
