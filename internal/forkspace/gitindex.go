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
	"syscall"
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
	return importStages(ctx, list, update)
}

func importStages(ctx context.Context, list, update *exec.Cmd) error {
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

// An agent can leave index hints that ordinary Git status respects.
// Inspect the staged copies, including split indexes, without changing
// the real flags or turning absent sparse paths into deleted files.
func (v *gitView) revealLocalChanges(ctx context.Context) error {
	root, err := os.OpenRoot(v.workTree)
	if err != nil {
		return err
	}
	defer root.Close()
	git := func(args ...string) *exec.Cmd {
		return TrustedGitCommand(ctx, v.workTree, v.observationEnv(IndependentGitEnv()), args...)
	}
	var assumed, skipped bytes.Buffer
	err = VisitGitRecords(git("ls-files", "-v", "-z"), func(row string) error {
		if len(row) < 3 || row[1] != ' ' {
			return errors.New("cannot read Git index flags for review")
		}
		if row[0] == 'S' || row[0] == 's' {
			_, err := root.Lstat(row[2:])
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return nil
			}
			if err != nil {
				return err
			}
			skipped.WriteString(row[2:])
			skipped.WriteByte(0)
		}
		if row[0] >= 'a' && row[0] <= 'z' {
			assumed.WriteString(row[2:])
			assumed.WriteByte(0)
		}
		if assumed.Len()+skipped.Len() > 16<<20 {
			return errors.New("too many marked Git paths for review")
		}
		return nil
	})
	if err != nil {
		return err
	}
	clear := func(option string, names *bytes.Buffer) error {
		if names.Len() == 0 {
			return nil
		}
		path := filepath.Join(v.dir, "index")
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		update := git("update-index", option, "-z", "--stdin")
		update.Stdin = names
		if err := update.Run(); err != nil {
			return err
		}
		// Clearing hints rewrites the copy. Keep the original cutoff
		// even for entries that were previously skipped.
		return os.Chtimes(path, st.ModTime(), st.ModTime())
	}
	if err := clear("--no-assume-unchanged", &assumed); err != nil {
		return err
	}
	return clear("--no-skip-worktree", &skipped)
}

// PrivateIndexTree seals the staged content of a stopped, independently
// owned checkout. Only its object store receives new tree objects. Build
// the tree from the logical stages, never an agent-supplied cache-tree.
// A partial add must not accidentally stage the rest of the working file.
func PrivateIndexTree(ctx context.Context, repo string) (string, error) {
	return CapturePrivateIndex(ctx, repo, nil)
}

// CapturePrivateIndex visits skip-worktree entries within the same
// generation check as the staged tree. The tree itself loses these flags.
func CapturePrivateIndex(ctx context.Context, repo string, skipped func(string) error) (string, error) {
	if err := ValidateIndependentGit(repo); err != nil {
		return "", err
	}
	if err := CheckGitPublication(repo); err != nil {
		return "", err
	}
	v, err := fsckGitView(ctx, repo)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(v.dir)
	// Read every stage, intent and sparse flag from the exact copy
	// hashed here. Reopen the live store independently at the end.
	before, err := v.snapshotIndexGeneration(ctx)
	if err != nil {
		return "", err
	}
	if err := v.copyExclude(repo); err != nil {
		return "", err
	}
	original := v.observationEnv(IndependentGitEnv())
	observe := func(args ...string) *exec.Cmd { return TrustedGitCommand(ctx, repo, original, args...) }
	env := append(slices.Clone(original), "GIT_INDEX_FILE="+filepath.Join(v.dir, "candidate-index"))
	git := func(args ...string) *exec.Cmd { return TrustedGitCommand(ctx, repo, env, args...) }
	if err := git("read-tree", "--empty").Run(); err != nil {
		return "", err
	}
	if err := importStages(ctx, observe("ls-files", "--stage", "-z", "--"), git("update-index", "-z", "--index-info")); err != nil {
		return "", err
	}
	tree, err := git("write-tree").Output()
	if err != nil {
		return "", fmt.Errorf("cannot capture unresolved staging: %w", err)
	}
	id := string(bytes.TrimSuffix(tree, []byte("\n")))
	if !ValidObjectID(id) {
		return "", errors.New("invalid staged tree")
	}
	// --index-info drops the intent-to-add flag. Never turn an intention
	// into a staged empty file. Keep such an index in the private checkout.
	if err := observe("diff", "--cached", "--quiet", "--ita-invisible-in-index", "--no-ext-diff", "--no-textconv", "--no-renames", id, "--").Run(); err != nil {
		return "", errors.Join(errors.New("keep incomplete staging in the private checkout"), err)
	}
	if skipped != nil {
		if err := visitIndexFlags(observe("ls-files", "--stage", "-z", "-v", "--"), false, skipped); err != nil {
			return "", err
		}
	}
	if after, err := IndexGeneration(ctx, repo); err != nil || after != before {
		return "", errors.Join(errors.New("staging changed while preparing the update"), err)
	}
	return id, ctx.Err()
}

// VisitSkipped streams the sparse exceptions without retaining the full index.
func VisitSkipped(ctx context.Context, repo string, skipped func(string) error) error {
	return VisitIndexFlags(ctx, repo, false, skipped)
}

// VisitIndexFlags streams sparse entries and, for an editor, all other
// flagged entries too, even when a saved SourceIndex would be too large.
func VisitIndexFlags(ctx context.Context, repo string, editor bool, visit func(string) error) error {
	list, cleanup, err := stagedEntries(ctx, repo, true, nil)
	if err != nil {
		return err
	}
	defer cleanup()
	return visitIndexFlags(list, editor, visit)
}

func visitIndexFlags(list *exec.Cmd, editor bool, visit func(string) error) error {
	return VisitGitRecords(list, func(row string) error {
		if strings.HasPrefix(row, "H ") || !editor && !strings.HasPrefix(row, "S ") && !strings.HasPrefix(row, "s ") {
			return nil
		}
		_, name, ok := strings.Cut(row, "\t")
		if !ok {
			return errors.New("invalid sparse index entry")
		}
		return visit(name)
	})
}
