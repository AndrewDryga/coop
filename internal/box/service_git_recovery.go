package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A container can be the only owner of a commit or a staged file. Compare
// its refs, index and operation records with the seed before discarding it.
// Never run Git over a retired service's files or follow a link out of them.
// Unreadable, unfamiliar or oversized state is kept for recovery.
func serviceGitWork(ctx context.Context, dir string) (string, error) {
	root, err := safefile.OpenRoot(filepath.Join(dir, ".git"))
	if err != nil {
		return "", err
	}
	defer root.Close()
	h := sha256.New()
	left, bytes := fsfilter.MaxPaths, int64(256<<20)
	var visit func(*os.File, string, int) error
	visit = func(folder *os.File, rel string, depth int) error {
		if depth > 128 {
			return os.ErrInvalid
		}
		var names []string
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch, err := folder.Readdirnames(256)
			left -= len(batch)
			if left < 0 {
				return os.ErrInvalid
			}
			names = append(names, batch...)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
		}
		slices.Sort(names)
		for _, name := range names {
			if rel == "" && (name == "objects" || name == "config" || name == "hooks") {
				continue
			}
			path := filepath.Join(rel, name)
			if child, err := safefile.OpenDir(folder, name); err == nil {
				err = visit(child, path, depth+1)
				if err = errors.Join(err, child.Close()); err != nil {
					return err
				}
				continue
			}
			file, err := safefile.OpenRegular(folder, name)
			if err != nil {
				return err
			}
			sum := sha256.New()
			n, err := io.Copy(sum, io.LimitReader(file, bytes+1))
			if err := errors.Join(err, file.Close()); err != nil {
				return err
			}
			bytes -= n
			if bytes < 0 {
				return os.ErrInvalid
			}
			fmt.Fprintf(h, "%q %x\n", path, sum.Sum(nil))
		}
		return nil
	}
	err = visit(root, "", 0)
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

// The baseline lives one level above every mount. An interrupted preparation
// cannot be consumed before the baseline has been written.
func saveServiceGitBase(ctx context.Context, dir string) error {
	fingerprint, err := serviceGitWork(ctx, dir)
	if err != nil {
		fingerprint = "unknown"
	}
	return os.WriteFile(filepath.Join(dir, "baseline"), []byte(fingerprint), 0600)
}

func retireServiceGitDir(ctx context.Context, dir string) error {
	before, err := os.ReadFile(filepath.Join(dir, "baseline"))
	if os.IsNotExist(err) {
		return os.RemoveAll(dir)
	}
	if err != nil {
		return err
	}
	if after, err := serviceGitWork(ctx, dir); err == nil && string(before) == after {
		return os.RemoveAll(dir)
	}
	// Keep the full store, including objects. Never attach it to another
	// service. Remove the name that would make a host client auto-discover it.
	old := filepath.Join(dir, ".git")
	if err := os.Rename(old, filepath.Join(dir, "metadata")); err != nil && !os.IsNotExist(err) {
		return err
	}
	saved := filepath.Join(filepath.Dir(dir), "recovery-"+strings.TrimPrefix(filepath.Base(dir), "session-"))
	if err := os.Rename(dir, saved); err != nil {
		return err
	}
	ui.Warn("A service changed Git history or staging, or co:op could not verify it. Kept its private Git data in %q. Treat these files as untrusted.", saved)
	return nil
}
