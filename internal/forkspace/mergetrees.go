package forkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// MergeTrees merges two commits of repo in its object store and returns
// the merged tree. When both sides changed the same place it also names one
// such path, and the tree holds Git's conflict markers there. No checkout,
// index or ref is read or written.
//
// The commits may come from a box. Git chooses a merge driver from
// attributes, and a driver is a command from configuration. So the merge
// sees an empty work tree in place of the repository's, where a box can
// write .gitattributes, and no global or system configuration, where the
// person may define drivers. The view already hides the repository's own.
func MergeTrees(ctx context.Context, repo, ours, theirs string) (tree, conflict string, err error) {
	if !ValidObjectID(ours) || !ValidObjectID(theirs) {
		return "", "", errors.New("invalid merge commits")
	}
	empty, err := os.MkdirTemp("", "coop-merge-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(empty)
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + empty, "XDG_CONFIG_HOME=" + empty,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	cmd, err := GitCommandWithEnv(ctx, repo, env, "merge-tree", "--write-tree", "--no-messages", "--name-only", "-z", ours, theirs)
	if err != nil {
		return "", "", err
	}
	// Git reads .gitattributes from the folder it runs in when that is
	// outside the work tree, so both must be the empty one. The last value
	// of a variable is the one a child process gets.
	at := slices.Index(cmd.Args, "-C")
	if at < 0 || at+1 >= len(cmd.Args) || cmd.Args[at+1] != repo {
		return "", "", errors.New("the merge command does not name its folder")
	}
	cmd.Args[at+1] = empty
	cmd.Env = append(cmd.Env, "GIT_WORK_TREE="+empty)
	out, err := cmd.Output()
	fields := strings.Split(string(out), "\x00")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(fields) > 1 && fields[1] != "" {
		if !ValidObjectID(fields[0]) {
			return "", "", errors.New("could not read the merged tree")
		}
		return fields[0], fields[1], nil
	}
	if err != nil || !ValidObjectID(fields[0]) {
		return "", "", errors.Join(errors.New("could not merge the two histories"), err, ctx.Err())
	}
	return fields[0], "", nil
}

// ReplaceTreeEntries writes a copy of tree with other files at some paths.
// Each row is what `git update-index -z --index-info` reads. No checkout,
// index or ref of repo is read or written.
func ReplaceTreeEntries(ctx context.Context, repo, tree string, rows []byte) (string, error) {
	if !ValidObjectID(tree) {
		return "", errors.New("invalid tree")
	}
	dir, err := os.MkdirTemp("", "coop-tree-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var out []byte
	for _, args := range [][]string{{"read-tree", tree}, {"update-index", "-z", "--index-info"}, {"write-tree"}} {
		cmd, err := GitCommandWithEnv(ctx, repo, IndependentGitEnv(), args...)
		if err != nil {
			return "", err
		}
		// The last value of a variable is the one a child process gets.
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		if args[0] == "update-index" {
			cmd.Stdin = bytes.NewReader(rows)
		}
		if out, err = cmd.Output(); err != nil {
			return "", errors.Join(fmt.Errorf("git %s: %w", args[0], err), ctx.Err())
		}
	}
	id := strings.TrimSpace(string(out))
	if !ValidObjectID(id) {
		return "", errors.New("invalid tree")
	}
	return id, nil
}
