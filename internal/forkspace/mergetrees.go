package forkspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// MergeTrees merges two commits of repo in its object store and returns
// the merged tree, or one path both sides changed in the same place. No
// checkout, index or ref is read or written.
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
		return "", fields[1], nil
	}
	if err != nil || !ValidObjectID(fields[0]) {
		return "", "", errors.Join(errors.New("could not merge the two histories"), err, ctx.Err())
	}
	return fields[0], "", nil
}
