package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
)

// SparseCheckout is a project's Git sparse checkout: which of its tracked files Git writes to the
// folder. A box can write these settings, so co:op reads them once, as data, and gives Git its own copy
// of what it read. Only a merge's update of the project's own files uses it. Every other command runs
// without it: a review, a policy check and a fork's checkout cover all files. The zero value is a full
// checkout.
type SparseCheckout struct {
	settings []string // key=value, for git -c
	patterns []byte   // the contents of info/sparse-checkout
}

// Active reports whether the project leaves any file out of its folder.
func (s SparseCheckout) Active() bool { return len(s.settings) > 0 }

// ID identifies the selection by its contents: "" for a full checkout.
func (s SparseCheckout) ID() string {
	if !s.Active() {
		return ""
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\n\n", strings.Join(s.settings, "\n"))
	sum.Write(s.patterns)
	return fmt.Sprintf("%x", sum.Sum(nil))
}

// ReadSparseCheckout reads the sparse checkout of the project at repo as Git would: config.worktree
// counts only with extensions.worktreeConfig, and without a pattern file there is none.
func ReadSparseCheckout(ctx context.Context, repo string) (SparseCheckout, error) {
	selected, err := readSparseCheckout(ctx, repo)
	if err != nil {
		return SparseCheckout{}, fmt.Errorf("read the project's sparse checkout: %w", err)
	}
	return selected, nil
}

func readSparseCheckout(ctx context.Context, repo string) (SparseCheckout, error) {
	gitDir, commonDir, err := gitDirsOf(repo)
	if err != nil {
		return SparseCheckout{}, err
	}
	values := map[string][]byte{}
	read := func(path string) error {
		data, err := readGitConfigSource(path)
		if err != nil {
			return err
		}
		records, err := gitConfigRecords(ctx, data)
		for _, record := range records {
			key, _, _ := bytes.Cut(record, []byte{'\n'})
			values[strings.ToLower(string(key))] = record // the last one wins, as in Git
		}
		return err
	}
	if err := read(filepath.Join(commonDir, "config")); err != nil {
		return SparseCheckout{}, err
	}
	if own, err := gitConfigBool(values["extensions.worktreeconfig"]); err != nil {
		return SparseCheckout{}, err
	} else if own {
		if err := read(filepath.Join(gitDir, "config.worktree")); err != nil {
			return SparseCheckout{}, err
		}
	}
	if on, err := gitConfigBool(values["core.sparsecheckout"]); err != nil || !on {
		return SparseCheckout{}, err
	}
	base, rel, err := gitInputRoot(repo, gitDir)
	if err != nil {
		return SparseCheckout{}, err
	}
	patterns, err := readCheckoutInput(base, filepath.Join(rel, "info/sparse-checkout"), gitConfigLimit, nil)
	if errors.Is(err, os.ErrNotExist) {
		return SparseCheckout{}, nil
	}
	if err != nil {
		return SparseCheckout{}, err
	}
	if bytes.IndexByte(patterns, 0) >= 0 {
		return SparseCheckout{}, errors.New("info/sparse-checkout is not a text file")
	}
	selected := SparseCheckout{settings: []string{"core.sparseCheckout=true"}, patterns: patterns}
	for _, key := range []string{"core.sparseCheckoutCone", "index.sparse"} {
		record, set := values[strings.ToLower(key)]
		if !set {
			continue // Git's own default holds
		}
		on, err := gitConfigBool(record)
		if err != nil {
			return SparseCheckout{}, err
		}
		selected.settings = append(selected.settings, fmt.Sprintf("%s=%t", key, on))
	}
	return selected, nil
}

// gitConfigBool is Git's reading of a boolean record: a key alone is true, an empty value false. An
// unset key (nil) is false.
func gitConfigBool(record []byte) (bool, error) {
	key, value, hasValue := strings.Cut(string(record), "\n")
	if !hasValue {
		return key != "", nil
	}
	switch strings.ToLower(value) {
	case "true", "yes", "on":
		return true, nil
	case "false", "no", "off", "":
		return false, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return false, fmt.Errorf("%s is not true or false", key)
	}
	return n != 0, nil
}

// MergeCommand is GitCommandWithEnv for a command that updates the project's files and leaves out what
// s leaves out. The view holds the patterns until done; no other command there turns sparse checkout on,
// so none uses them.
func (s SparseCheckout) MergeCommand(ctx context.Context, repo string, env []string, args ...string) (cmd *exec.Cmd, done func(), err error) {
	done = func() {}
	if !s.Active() {
		cmd, err = GitCommandWithEnv(ctx, repo, env, args...)
		return cmd, done, err
	}
	view, viewEnv, err := openGitView(ctx, repo, env)
	if err != nil {
		return nil, done, err
	}
	path := filepath.Join(view.dir, "info", "sparse-checkout")
	if err := config.WriteFileAtomic(path, s.patterns); err != nil {
		return nil, done, err
	}
	return TrustedGitCommand(ctx, repo, viewEnv, append(s.gitArgs(), args...)...), func() { _ = os.Remove(path) }, nil
}

func (s SparseCheckout) gitArgs() (args []string) {
	for _, setting := range s.settings {
		args = append(args, "-c", setting)
	}
	return args
}

// LeftOut is which of paths, files of one commit, s keeps out of the folder. Git decides, in an index of
// those names alone in an empty repository of co:op's own, so the project's own index and files stay as
// they are and a file that the project does not have yet counts too.
func (s SparseCheckout) LeftOut(ctx context.Context, paths []string) (left []string, err error) {
	if !s.Active() || len(paths) == 0 {
		return nil, nil
	}
	dir, err := os.MkdirTemp("", "coop-sparse-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	gitDir, files := filepath.Join(dir, "git"), filepath.Join(dir, "files")
	if err := errors.Join(os.Mkdir(files, 0o700), os.MkdirAll(filepath.Join(gitDir, "info"), 0o700)); err != nil {
		return nil, err
	}
	env := append(IndependentGitEnv(), "GIT_DIR="+gitDir, "GIT_WORK_TREE="+files)
	run := func(input string, args ...string) (string, error) {
		cmd := TrustedGitCommand(ctx, files, env, args...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		return string(out), GitStalled(cmd, err)
	}
	if _, err := run("", "init", "--quiet", "--template="); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(gitDir, "info", "sparse-checkout"), s.patterns, 0o600); err != nil {
		return nil, err
	}
	empty, err := run("", "hash-object", "-w", "--stdin")
	if err != nil {
		return nil, err
	}
	var entries strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&entries, "100644 %s\t%s\x00", strings.TrimSpace(empty), path)
	}
	if _, err := run(entries.String(), "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	// A sparse index would list a folder in place of its files.
	if _, err := run("", append(s.gitArgs(), "-c", "index.sparse=false", "sparse-checkout", "reapply")...); err != nil {
		return nil, err
	}
	out, err := run("", "ls-files", "-t", "-z")
	for _, row := range strings.Split(out, "\x00") {
		if path, ok := strings.CutPrefix(row, "S "); ok {
			left = append(left, path)
		}
	}
	return left, err
}
