package forkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// The only writable checkout which can borrow payloads is a new, unpublished
// fork of a worker-owned stage. Each clone gets an independent inode, and we
// check its final bytes against the private index before accepting it.
func checkoutStagedWritable(ctx context.Context, source, workspace, branch, commit string) error {
	if err := selectBranch(ctx, workspace, branch, nil); err != nil {
		return err
	}
	// Use the same host Git view as GitSwitchBranch, including its index and
	// checkout settings. It never imports drivers from a repository's config.
	init, err := GitCommand(ctx, workspace, "read-tree", "--reset", commit)
	if err != nil {
		return err
	}
	if err := init.Run(); err != nil {
		return err
	}
	command := func(args ...string) *exec.Cmd {
		// The caller writes the Git LFS files from the stage. The person's lfs.storage holds other projects'.
		cmd, err := GitCommandWithEnv(ctx, workspace, CheckoutEnv(), args...)
		if err != nil {
			return &exec.Cmd{Err: err}
		}
		return cmd
	}
	// With either CRLF setting enabled, let Git materialize the entire checkout.
	// The ordinary Unix LF configuration can reuse raw blobs for text=auto.
	for _, key := range []string{"core.autocrlf", "core.eol"} {
		value, err := command("config", "--type=bool-or-str", "--get", key).Output()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			continue
		}
		if err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(string(value))) {
		case "false", "lf", "native":
		default:
			return command("reset", "--hard", "--quiet", commit).Run()
		}
	}
	converted, err := PathsWithCheckoutAttributes(command("ls-files", "-z"), command("check-attr", "--cached", "--all", "-z", "--stdin"))
	if err != nil {
		return err
	}
	root, err := safefile.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	// Git made this directory with 0777 filtered by the worker's umask. Match
	// its ordinary checkout permissions, even if the immutable seed is 0444.
	info, err := os.Stat(workspace)
	if err != nil {
		return err
	}
	buffer := make([]byte, 128<<10)
	supported := true
	list := command("ls-files", "--stage", "-z")
	checkout := command("checkout-index", "--stdin", "-z")
	return CheckoutIndexFiles(list, checkout, func(path, mode, oid string) (bool, error) {
		if !supported || converted[path] {
			return false, nil
		}
		src, err := safefile.OpenRegular(root, path)
		if err != nil {
			return false, nil
		}
		defer src.Close()
		perms := info.Mode().Perm()
		if mode == "100644" {
			perms &= 0666
		}
		dest := filepath.Join(workspace, path)
		if err := os.MkdirAll(filepath.Dir(dest), 0777); err != nil {
			return false, err
		}
		err = cloneWritableFile(src, dest)
		if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.ENOSYS) {
			supported = false
			return false, nil
		}
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			// Some mount policies or individual file attributes prohibit cloning.
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("clone staged file %q: %w", path, err)
		}
		file, err := os.Open(dest)
		if err != nil {
			return false, err
		}
		defer file.Close()
		matches, err := MatchesGitBlob(ctx, file, oid, buffer)
		if err != nil {
			return false, err
		}
		if !matches {
			return false, os.Remove(dest)
		}
		return true, file.Chmod(perms)
	})
}
