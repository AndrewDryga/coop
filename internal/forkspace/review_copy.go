package forkspace

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// CopyReviewCheckout is only for an unpublished, host-created preview with
// no other writers. Keep its exact refs and projected settings without
// packing the entire history again. No writable inode crosses to the gate.
// Git LFS files get the payloads that from allows. The rest stay pointers and are returned.
func CopyReviewCheckout(ctx context.Context, preview, dst, head, branch string, from ForkLFS) (pointers []string, err error) {
	if err := CopyReviewStore(ctx, preview, dst, head, branch); err != nil {
		return nil, err
	}
	if err := GitSwitchBranch(ctx, dst, branch, CheckoutEnv()); err != nil {
		return nil, err
	}
	if !UsesLFS(from.Project) && !UsesLFS(from.Fork) {
		return nil, nil
	}
	return HydrateForkLFSFiles(ctx, dst, head, nil, from)
}

// CopyReviewStore copies the same host-owned preview metadata without
// checkout conversions. Controller jobs materialize it with CheckoutIndependent.
func CopyReviewStore(ctx context.Context, preview, dst, head, branch string) error {
	if err := ValidateIndependentGit(preview); err != nil {
		return err
	}
	view, err := pinnedSourceView(ctx, preview)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	// The observation view links to the original object store. Replace
	// that link with independent files before Git can see the new copy.
	if err := os.Remove(filepath.Join(view.dir, "objects")); err != nil {
		return err
	}
	metadata := filepath.Join(dst, ".git")
	if err := os.CopyFS(metadata, os.DirFS(view.dir)); err != nil {
		return err
	}
	objects := filepath.Join(view.commonDir, "objects")
	err = filepath.WalkDir(objects, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(objects, path)
		if err != nil {
			return err
		}
		target := filepath.Join(metadata, "objects", rel)
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !entry.Type().IsRegular() {
			return errors.New("unexpected review object type")
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		if err := cloneWritableFile(src, target); err == nil {
			return nil
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, src)
		return errors.Join(err, out.Close())
	})
	if err != nil {
		return err
	}
	if err := ValidateIndependentGit(dst); err != nil {
		return err
	}
	if id, err := ObserveGit(ctx, dst, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}"); err != nil || string(id) != head+"\n" {
		return errors.Join(errors.New("review copy does not contain the pinned branch"), err)
	}
	return nil
}
