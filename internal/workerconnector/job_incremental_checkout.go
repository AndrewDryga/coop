package workerconnector

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// The destination is an unpublished private Git repository. Git still owns the
// index, HEAD and all checkout conversions. Pre-install identical ordinary files
// so checkout-index writes only the missing paths. Writable session forks never
// use this path.
func checkoutStagedRevision(ctx context.Context, destination, seed string, previous *workerproto.JobSource, source workerproto.JobSource) error {
	target := source.Binding.SelectedCommit
	full := func() error {
		return runSourceGit(ctx, destination, "", "", "checkout", "--quiet", "--detach", target)
	}
	if previous == nil {
		return full()
	}
	changed := map[string]bool{}
	attributesChanged := false
	if base := previous.Binding.SelectedCommit; base != target {
		diff := sourceGitCommand(ctx, destination, "", "diff", "--name-only", "--no-renames", "-z", base, target, "--")
		err := forkspace.VisitGitRecords(diff, func(path string) error {
			changed[path] = true
			if filepath.Base(path) == ".gitattributes" {
				attributesChanged = true
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if attributesChanged {
		return full()
	}
	from, err := os.OpenRoot(seed)
	if errors.Is(err, os.ErrNotExist) {
		return full()
	}
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer to.Close()
	if err := runSourceGit(ctx, destination, "", "", "read-tree", "--reset", target); err != nil {
		return err
	}
	converted, err := forkspace.PathsWithCheckoutAttributes(
		sourceGitCommand(ctx, destination, "", "ls-files", "-z"),
		sourceGitCommand(ctx, destination, "", "check-attr", "--cached", "--all", "-z", "--stdin"))
	if err != nil {
		return err
	}
	buffer := make([]byte, 128<<10)
	list := sourceGitCommand(ctx, destination, "", "ls-files", "--stage", "-z")
	checkout := sourceGitCommand(ctx, destination, "", "checkout-index", "--stdin", "-z")
	err = forkspace.CheckoutIndexFiles(list, checkout, func(path, mode, oid string) (bool, error) {
		if changed[path] || converted[path] {
			return false, nil
		}
		return linkGitBlob(ctx, from, to, path, oid, mode == "100755", buffer)
	})
	if err != nil {
		return err
	}
	return runSourceGit(ctx, destination, "", "", "update-ref", "--no-deref", "HEAD", target)
}

// A seed may disappear during GC. A linked file survives removal of its seed;
// a cache miss is materialized by Git. A raw-blob match also excludes hydrated
// LFS and transformed working-tree bytes.
func linkGitBlob(ctx context.Context, from, to *os.Root, path, oid string, executable bool, buffer []byte) (bool, error) {
	info, err := from.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != executable {
		return false, nil
	}
	file, err := from.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	matches, err := forkspace.MatchesGitBlob(ctx, file, oid, buffer)
	if !matches || err != nil {
		return false, err
	}
	if info.Mode().Perm()&0222 != 0 {
		if err := file.Chmod(info.Mode().Perm() &^ 0222); err != nil {
			return false, err
		}
	}
	if err := to.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	seedPath := filepath.Join(from.Name(), path)
	err = os.Link(seedPath, filepath.Join(to.Name(), path))
	if hardlinkUnavailable(err) {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		_, seedErr := os.Lstat(seedPath)
		_, parentErr := to.Stat(filepath.Dir(path))
		if errors.Is(seedErr, os.ErrNotExist) && parentErr == nil {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	linked, err := to.Lstat(path)
	if err != nil || !os.SameFile(info, linked) {
		return false, errors.Join(ErrJobSourceIntegrity, err)
	}
	return true, nil
}
