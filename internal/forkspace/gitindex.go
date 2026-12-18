package forkspace

import (
	"context"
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
