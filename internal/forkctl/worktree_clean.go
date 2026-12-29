package forkctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ForkWorktreeClean proves that the workspace and every populated submodule are
// clean through separate trusted Git views. A failed inspection is not clean.
// Removal and recreation use the same check before confirmation and under the
// lifecycle lock; their explicit --force policy may override a dirty result.
func ForkWorktreeClean(ws string) error {
	remaining := 1024
	return forkWorktreeClean(ws, 0, &remaining, "", "")
}

// Status trusts index flags and submodule ignore configuration. Inspect every
// populated gitlink ourselves; active=false must not hide a child from deletion.
// A pinned head checks merge inputs only. Removal (no head) must also
// preserve untracked files and refuse hidden entries, including sparse ones.
func forkWorktreeClean(ws string, depth int, remaining *int, branch, head string) error {
	if depth > 32 || *remaining <= 0 {
		return errors.New("too many nested submodules; keeping the workspace")
	}
	*remaining--
	if err := forkspace.CheckGitPublication(ws); err != nil {
		return fmt.Errorf("keeping the workspace: %w", err)
	}
	top, err := forkspace.GitOutput(ws, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("inspect fork Git root: %w", err)
	}
	top = strings.TrimSuffix(top, "\n") // remove Git's terminator, not part of the path
	root, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer root.Close()
	actual, actualErr := os.Stat(top)
	expected, expectedErr := root.Stat(".")
	if err := errors.Join(actualErr, expectedErr); err != nil {
		return err
	}
	if !os.SameFile(actual, expected) {
		return errors.New("fork Git root does not match its workspace")
	}
	entries, err := forkspace.ObserveStaged(context.Background(), ws, true)
	if err != nil {
		return fmt.Errorf("inspect fork index: %w", err)
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if entry == "" {
			continue
		}
		if head == "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return errors.New("fork index hides worktree changes with assume-unchanged or skip-worktree; keeping its workspace")
		}
		header, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 4 || !filepath.IsLocal(path) || filepath.Clean(path) == "." {
			return errors.New("cannot inspect fork index entry")
		}
		if fields[1] != "160000" || fields[3] != "0" {
			continue
		}
		// Gitlink workspaces are directories, not symlink aliases. Check ancestors
		// too, so recursion cannot leave the approved tree or return to its parent.
		present := true
		prefix := ""
		for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
			prefix = filepath.Join(prefix, part)
			info, err := root.Lstat(prefix)
			if errors.Is(err, os.ErrNotExist) {
				present = false
				break
			}
			if err != nil {
				return fmt.Errorf("inspect submodule %q: %w", path, err)
			}
			if !info.IsDir() {
				return fmt.Errorf("submodule %q has a non-directory or symlinked workspace", path)
			}
		}
		if !present {
			continue // uninitialized submodule; there is no child worktree to erase
		}
		child, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		info, statErr := child.Stat()
		if statErr != nil || !info.IsDir() {
			child.Close()
			return errors.Join(fmt.Errorf("submodule %q changed while opening its workspace", path), statErr)
		}
		contents, readErr := child.ReadDir(1)
		if errors.Is(readErr, io.EOF) {
			readErr = nil
		}
		closeErr := child.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return err
		}
		if len(contents) == 0 {
			continue // an empty uninitialized submodule is safe too
		}
		if _, err := root.Lstat(filepath.Join(path, ".git")); err != nil {
			return fmt.Errorf("cannot inspect populated submodule %q: %w", path, err)
		}
		childHead := ""
		if head != "" {
			childHead = fields[2]
		}
		if err := forkWorktreeClean(filepath.Join(ws, path), depth+1, remaining, "", childHead); err != nil {
			return fmt.Errorf("submodule %q: %w", path, err)
		}
	}
	// Each populated child was checked through its own trusted view above. Let Git
	// compare gitlink HEADs, but never run child status using box-written config.
	if head != "" {
		ctx, cancel := context.WithTimeout(context.Background(), forkspace.PayloadTimeLimit)
		defer cancel()
		return checkMergeStatus(ctx, ws, branch, head)
	}
	changed, err := forkspace.HasChanges(ws, "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return fmt.Errorf("inspect fork worktree: %w", err)
	}
	if changed {
		return errors.New("fork has uncommitted changes; keeping its workspace")
	}
	return nil
}

// Read the branch, HEAD and tracked changes together. Private index flags
// expose edits without refreshing or changing the fork's real staging area.
func checkMergeStatus(ctx context.Context, ws, branch, head string) error {
	cmd, closeView, err := forkspace.ReviewStatusCommand(ctx, ws, forkspace.IndependentGitEnv(),
		"--branch", "--no-ahead-behind", "--no-renames", "--ignore-submodules=dirty", "--untracked-files=no")
	if err != nil {
		return err
	}
	defer closeView()
	var status mergeStatus
	if err := runTrackedStatus(ctx, ws, cmd, &status); err != nil {
		return err
	}
	if status.tip != head || branch != "" && status.branch != branch {
		return errors.New("the checked branch or commit changed")
	}
	return nil
}

// runTrackedStatus runs a ReviewStatusCommand and leaves out Git LFS files that hold the payload their
// staged pointer names.
func runTrackedStatus(ctx context.Context, ws string, cmd *exec.Cmd, output io.Writer) error {
	return forkspace.RunLFSStatus(ctx, ws, cmd, output, func(limit int, args ...string) ([]byte, error) {
		read := forkspace.TrustedGitCommand(ctx, ws, cmd.Env, args...)
		data := newGateTail(limit, nil)
		read.Stdout = data
		if err := read.Run(); err != nil {
			return nil, err
		}
		if data.truncated {
			return nil, errors.New("LFS status read exceeds its bound")
		}
		return data.buf, nil
	})
}

type mergeStatus struct{ tip, branch string }

// RunLFSStatus writes one complete record at a time. Stop at the first
// real edit, before checking attributes for any more modified files.
func (s *mergeStatus) Write(data []byte) (int, error) {
	row := strings.TrimSuffix(string(data), "\x00")
	switch {
	case strings.HasPrefix(row, "# branch.oid "):
		s.tip = strings.TrimPrefix(row, "# branch.oid ")
	case strings.HasPrefix(row, "# branch.head "):
		s.branch = strings.TrimPrefix(row, "# branch.head ")
	case !strings.HasPrefix(row, "# "):
		if fields := strings.SplitN(row, " ", 9); len(fields) == 9 && fields[0] == "1" {
			return 0, fmt.Errorf("uncommitted changes to %q", fields[8])
		}
		return 0, errors.New("fork has uncommitted changes")
	}
	return len(data), nil
}
