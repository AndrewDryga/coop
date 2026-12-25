package forkspace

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

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// PublicationCheckout identifies the working directory, its two Git stores
// and logical replacements. A pathname alone can name a different checkout
// between a preview and a retry.
func PublicationCheckout(ctx context.Context, repo string) (string, error) {
	view, err := snapshotGitView(ctx, repo, nil)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(view.dir)
	return view.publicationCheckout(ctx, repo)
}

func (view *gitView) publicationCheckout(ctx context.Context, repo string) (string, error) {
	sum := sha256.New()
	for _, path := range []string{repo, view.gitDir, view.commonDir} {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return "", err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return "", os.ErrInvalid
		}
		fmt.Fprintf(sum, "%d/%d\n", st.Dev, st.Ino)
	}
	replacements, err := replacementDigest(ctx, repo, view.observationEnv(IndependentGitEnv()))
	if err != nil {
		return "", err
	}
	sum.Write(replacements[:])
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

// PublicationHead binds a commit and branch to the same private copy of
// HEAD, refs and replacements. No part of this query needs the index.
// Empty revisions require the separate unborn-branch check.
func PublicationHead(ctx context.Context, repo string) (identity, commit, branch string, err error) {
	view, err := snapshotGitView(ctx, repo, nil)
	if err != nil {
		return "", "", "", err
	}
	defer os.RemoveAll(view.dir)
	identity, err = view.publicationCheckout(ctx, repo)
	if err != nil {
		return "", "", "", err
	}
	env := view.observationEnv(IndependentGitEnv())
	data, err := TrustedGitCommand(ctx, repo, env, "rev-parse", "--revs-only", "HEAD^{commit}", "--symbolic-full-name", "HEAD").Output()
	if err != nil || ctx.Err() != nil {
		return "", "", "", errors.Join(err, ctx.Err())
	}
	if len(data) == 0 {
		return identity, "", "", nil
	}
	commit, branch, _ = strings.Cut(strings.TrimSuffix(string(data), "\n"), "\n")
	if !ValidObjectID(commit) || strings.Contains(branch, "\n") || branch != "HEAD" && !strings.HasPrefix(branch, "refs/heads/") {
		return "", "", "", errors.New("cannot identify the checked out branch")
	}
	return identity, commit, branch, nil
}

// IndexGeneration distinguishes the old staging area from a deliberate
// later reset to the same entries. Bind the referenced split base too.
func IndexGeneration(ctx context.Context, repo string) (string, error) {
	view, err := fsckGitView(ctx, repo)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(view.dir)
	return view.snapshotIndexGeneration(ctx)
}

func (view *gitView) snapshotIndexGeneration(ctx context.Context) (string, error) {
	root, err := safefile.OpenRoot(view.gitDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return view.indexGeneration(ctx, root)
}

func (view *gitView) indexGeneration(ctx context.Context, root *os.File) (string, error) {
	index, err := safefile.OpenRegular(root, "index")
	if errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	defer index.Close()
	before, err := reviewVersion(index)
	if err != nil {
		return "", err
	}
	// Split-index discovery scans the directory. Rechecking the same
	// pinned directory needs a fresh offset or it misses the base.
	scan, err := safefile.CloneDir(root)
	if err != nil {
		return "", err
	}
	if err := errors.Join(copyObservationIndexFrom(ctx, view, scan), scan.Close()); err != nil {
		return "", err
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%v", before)
	names, err := os.ReadDir(view.dir)
	if err != nil {
		return "", err
	}
	for _, entry := range names {
		if entry.Name() != "index" && !strings.HasPrefix(entry.Name(), "sharedindex.") {
			continue
		}
		f, err := os.Open(filepath.Join(view.dir, entry.Name()))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(sum, "\n%s\n", entry.Name())
		_, err = io.Copy(sum, &gitMetadataReader{ctx, f})
		if err := errors.Join(err, f.Close()); err != nil {
			return "", err
		}
	}
	current, err := safefile.OpenRegular(root, "index")
	if err != nil {
		return "", err
	}
	defer current.Close()
	if after, err := reviewVersion(current); err != nil || before != after {
		return "", errors.Join(errors.New("the Git index changed during publication"), err)
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), ctx.Err()
}

// Applied checks only the reviewed paths. This lets recovery acknowledge
// a finished merge without writing over any more recent staging.
func (u ReviewedIndexUpdate) Applied(ctx context.Context, repo string, paths []string) (bool, error) {
	if _, err := u.command(); err != nil || len(paths) == 0 {
		return false, os.ErrInvalid
	}
	for batch := range slices.Chunk(paths, 64) {
		args := []string{"diff-index", "--cached", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", u.After, "--"}
		for _, path := range batch {
			if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
				return false, os.ErrInvalid
			}
			args = append(args, ":(literal)"+path)
		}
		list, cleanup, err := snapshotCommand(ctx, repo, observeIndex, args...)
		if err != nil {
			return false, err
		}
		out, err := list.Output()
		cleanup()
		if err != nil || len(out) > 0 {
			return false, err
		}
	}
	return true, ctx.Err()
}

// Apply prepares the merge in a fresh private index, both on the first
// attempt and on recovery. A normal read-tree accepts either endpoint
// even when the owner deliberately staged the old value again.
func (u ReviewedIndexUpdate) Apply(ctx context.Context, repo, generation string, sameCheckout func() bool) error {
	merge, err := u.command()
	if err != nil {
		return err
	}
	view, err := fsckGitView(ctx, repo)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	pinned, err := safefile.OpenRoot(view.gitDir)
	if err != nil {
		return err
	}
	defer pinned.Close()
	dir, err := pinned.Stat()
	if err != nil {
		return err
	}
	const changed = "the staging area changed after the setup commit"
	if got, err := view.indexGeneration(ctx, pinned); err != nil || got != generation {
		return errors.Join(errors.New(changed), err)
	}
	// Only the base referenced by the input was brought into this
	// snapshot. A new one would disappear when we delete the snapshot.
	var base string
	limit := int64(gitStoreFileLimit)
	entries, err := os.ReadDir(view.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "sharedindex.") {
			stat, err := entry.Info()
			if err != nil {
				return err
			}
			base = entry.Name()
			limit -= stat.Size()
		}
	}
	var commands [][]string
	// With no file at all Git assumes a first checkout and brings back
	// unchanged paths. An explicit empty index keeps them staged as deleted.
	if generation == "absent" {
		commands = append(commands, []string{"read-tree", "--empty"})
	}
	commands = append(commands, merge)
	for _, args := range commands {
		cmd := TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), args...)
		if base != "" {
			// Only this private merge may carry an existing base forward.
			// Leave the shared command policy for all live indexes intact.
			i := slices.Index(cmd.Args, "core.splitIndex=false")
			if i < 1 || cmd.Args[i-1] != "-c" {
				return errors.New("missing split-index policy for the private Git merge")
			}
			cmd.Args[i] = "splitIndex.maxPercentChange=100"
		}
		if err := cmd.Run(); err != nil {
			return errors.Join(errors.New("could not merge the reviewed staging changes"), err)
		}
	}
	prepared, err := os.Open(filepath.Join(view.dir, "index"))
	if err != nil {
		return err
	}
	defer prepared.Close()
	st, err := prepared.Stat()
	if err != nil {
		return err
	}
	if st.Size() > limit {
		return gitFileTooLarge(prepared.Name(), st.Size(), limit)
	}
	payload := io.NewSectionReader(prepared, 0, st.Size()-int64(view.hashBytes))
	name, err := splitIndexName(&gitMetadataReader{ctx, payload}, view.hashBytes)
	if err != nil || name != base {
		return errors.Join(errors.New("the private Git merge changed the split index base"), err)
	}
	root, err := os.OpenRoot(view.gitDir)
	if err != nil {
		return err
	}
	defer root.Close()
	bound := func() bool {
		st, err := root.Stat(".")
		current, statErr := os.Lstat(view.gitDir)
		return err == nil && statErr == nil && os.SameFile(st, dir) && os.SameFile(current, dir)
	}
	if !bound() {
		return errors.New("the Git directory changed during index recovery")
	}
	const lock = "index.lock"
	f, err := root.OpenFile(lock, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return err
	}
	defer f.Close()
	owned, err := f.Stat()
	if err != nil {
		return err
	}
	ours := func() bool {
		st, err := root.Lstat(lock)
		return err == nil && os.SameFile(owned, st)
	}
	defer func() {
		if ours() {
			_ = root.Remove(lock)
		}
	}()
	if st, err := root.Lstat("index"); err == nil {
		if err := f.Chmod(st.Mode().Perm()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	want := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, want), &gitMetadataReader{ctx, prepared}); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	written, err := reviewVersion(f)
	if err != nil {
		return err
	}
	if !sameCheckout() || !bound() || !ours() {
		return errors.New("the checkout changed during index publication")
	}
	check, err := fsckGitView(ctx, repo)
	if err != nil {
		return err
	}
	defer os.RemoveAll(check.dir)
	if got, err := check.indexGeneration(ctx, pinned); err != nil || got != generation {
		return errors.Join(errors.New(changed), err)
	}
	// A writer that ignores Git's lock can also change the lock in
	// place. Check the bytes and retain the version through rename.
	got := sha256.New()
	n, err := io.Copy(got, &gitMetadataReader{ctx, io.NewSectionReader(f, 0, limit+1)})
	if err != nil || n != st.Size() || !slices.Equal(got.Sum(nil), want.Sum(nil)) {
		return errors.Join(errors.New("the prepared index changed during publication"), err)
	}
	if err := checkOperationMarkers(root, checkoutOperations); err != nil {
		return err
	}
	if current, err := reviewVersion(f); err != nil || written != current || !bound() || !ours() {
		return errors.Join(errors.New("the checkout changed during index publication"), err)
	}
	if err := root.Rename(lock, "index"); err != nil {
		return err
	}
	return pinned.Sync()
}
