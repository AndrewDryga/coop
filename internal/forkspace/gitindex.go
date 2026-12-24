package forkspace

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
)

// privateIndexVerbs are the commands that build or read a tree in an index file of the caller's
// own. None of them touches a ref or checks a file out.
var privateIndexVerbs = []string{"read-tree", "update-index", "write-tree", "ls-files"}

// GitCommandWithIndex is GitCommand with an index file of the caller's own in place of the
// repository's. It is how host code builds a tree, for a commit of chosen paths, without
// changing what the person has staged: everything else is the trusted view as it is, so the
// repository's configuration, hooks and drivers stay out of reach. index is an absolute path;
// a file that does not exist yet is an empty index.
func GitCommandWithIndex(ctx context.Context, dir, index string, args ...string) (*exec.Cmd, error) {
	if len(args) == 0 || !slices.Contains(privateIndexVerbs, args[0]) {
		return nil, fmt.Errorf("git %v is not a command co:op runs on a private index", args)
	}
	if !filepath.IsAbs(index) {
		return nil, fmt.Errorf("a private index needs an absolute path, not %q", index)
	}
	cmd, err := GitCommand(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	// The last value of a variable is the one a child process gets.
	cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	return cmd, nil
}

// ObserveStaged lists the exact stages of the given literal paths, or
// the full index when none are named. With flags each row starts with
// Git's -v tag for skip-worktree and assume-unchanged checks.
func ObserveStaged(ctx context.Context, repo string, flags bool, paths ...string) (string, error) {
	list, cleanup, err := stagedEntries(ctx, repo, flags, paths)
	if err != nil {
		return "", err
	}
	defer cleanup()
	out, err := list.Output()
	return string(out), errors.Join(err, ctx.Err())
}

func stagedEntries(ctx context.Context, repo string, flags bool, paths []string) (*exec.Cmd, func(), error) {
	args := []string{"ls-files", "--stage", "-z"}
	if flags {
		args = append(args, "-v")
	}
	args = append(args, "--")
	for _, name := range paths {
		if !filepath.IsLocal(name) || name == "." || filepath.Clean(name) != name {
			return nil, nil, fmt.Errorf("invalid staged path %q", name)
		}
		args = append(args, ":(literal)"+name)
	}
	return snapshotCommand(ctx, repo, observeIndex, args...)
}

// ImportTrackedEntries streams the logical stages into an empty private
// index using the caller's update-index --index-info command. A working
// tree comparison must inspect skipped files too, so flags are omitted.
// The source index and its split base stay untouched.
func ImportTrackedEntries(ctx context.Context, source string, update *exec.Cmd) error {
	list, cleanup, err := stagedEntries(ctx, source, false, nil)
	if err != nil {
		return err
	}
	defer cleanup()
	pipe, err := list.StdoutPipe()
	if err != nil {
		return err
	}
	if err := list.Start(); err != nil {
		_ = pipe.Close()
		return err
	}
	update.Stdin = pipe
	err = update.Run()
	// Release the pipe even if the importer exits before reading all entries.
	_ = pipe.Close()
	if err != nil {
		_ = list.Process.Kill()
	}
	return errors.Join(err, list.Wait(), ctx.Err())
}
