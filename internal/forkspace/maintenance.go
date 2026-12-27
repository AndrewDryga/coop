package forkspace

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// PackEditorHistory gives future private exports a delta-compressed source.
// Run only in the background. Never prune, rewrite refs, or borrow objects
// from a checkout that has been handed to a box.
func PackEditorHistory(ctx context.Context, repo string) error {
	view, err := pinnedSourceView(ctx, repo)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	if view.gitDir != view.commonDir || !sameFile(view.gitDir, filepath.Join(repo, ".git")) {
		return nil
	}
	env := view.observationEnv(pinnedTransferEnv())
	data, err := TrustedGitCommand(ctx, repo, env, "count-objects", "-v").Output()
	if err != nil {
		return err
	}
	stats := map[string]int64{}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if ok {
			stats[key], _ = strconv.ParseInt(value, 10, 64)
		}
	}
	// Only consolidate when loose storage dominates. Once a pack covers
	// loose objects, leave all previous packs alone and add only new data.
	if stats["count"]-stats["prune-packable"] < 1024 {
		return nil
	}
	incremental := stats["prune-packable"] != 0 || stats["size-pack"] > stats["size"]
	return packHistory(ctx, view, env, incremental)
}

func packHistory(ctx context.Context, view *gitView, env []string, incremental bool) error {
	root, err := safefile.OpenRoot(view.commonDir)
	if err != nil {
		return err
	}
	defer root.Close()
	dest, err := safefile.OpenDir(root, "objects/pack")
	if err != nil {
		return err
	}
	defer dest.Close()
	// Write under the private Git view, then install by name in the held
	// directory, index last. Existing packs are never overwritten. A scratch
	// directory on another volume just misses this optimization.
	packs := filepath.Join(view.dir, "output", "pack")
	if err := os.MkdirAll(packs, 0700); err != nil {
		return err
	}
	args := []string{"pack-objects", "--quiet", "--revs", "--all", "--non-empty", "--delta-base-offset", "--threads=2", "--window-memory=32m"}
	if incremental {
		args = append(args, "--incremental")
	}
	args = append(args, filepath.Join(packs, "pack"))
	data, err := TrustedGitCommand(ctx, view.workTree, privatePackEnv(view, env, packs), args...).Output()
	if err != nil {
		return err
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return nil
	}
	if !ValidObjectID(id) {
		return errors.New("invalid Git pack identifier")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, ext := range []string{".pack", ".idx"} {
		name := "pack-" + id + ext
		src := filepath.Join(packs, name)
		if err := unix.Linkat(unix.AT_FDCWD, src, int(dest.Fd()), name, 0); err != nil {
			// A prior installation can be interrupted between the two
			// links. Finish it only if the installed bytes agree.
			if !errors.Is(err, os.ErrExist) || !samePack(dest, name, src) {
				return err
			}
		}
	}
	return nil
}

func samePack(dest *os.File, name, src string) bool {
	existing, err := safefile.OpenRegular(dest, name)
	if err != nil {
		return false
	}
	defer existing.Close()
	f, err := os.Open(src)
	if err != nil {
		return false
	}
	defer f.Close()
	a, b := sha256.New(), sha256.New()
	n, err := io.Copy(a, f)
	if err != nil {
		return false
	}
	m, err := io.Copy(b, io.LimitReader(existing, n+1))
	return err == nil && n == m && string(a.Sum(nil)) == string(b.Sum(nil))
}
