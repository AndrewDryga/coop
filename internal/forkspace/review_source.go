package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// ObserveReviewSource reads HEAD and tracked changes from the same private
// index and refs. A concurrent task may advance HEAD without changing any of
// the reviewer's pending edits, so keep the branch, HEAD and edits separate.
func ObserveReviewSource(ctx context.Context, repo string) (head, branch, edits string, err error) {
	ctx, cancel := context.WithTimeout(ctx, gitStallLimit)
	defer cancel()
	args := []string{"status", "--porcelain=v2", "--branch", "-z", "--no-renames", "--no-ahead-behind", "--untracked-files=no"}
	view, err := fsckGitView(ctx, repo)
	if err != nil {
		return "", "", "", err
	}
	defer os.RemoveAll(view.dir)
	if err := copyObservationIndex(ctx, view); err != nil {
		return "", "", "", err
	}
	operation, err := reviewOperation(view.gitDir)
	if err != nil {
		return "", "", "", err
	}
	if err := view.revealLocalChanges(ctx); err != nil {
		return "", "", "", err
	}
	env := view.observationEnv(IndependentGitEnv())
	cmd := TrustedGitCommand(ctx, repo, env, args...)
	data, err := gitCommandOutput(cmd, args...)
	if err != nil {
		return "", "", "", err
	}
	if !strings.HasSuffix(data, "\x00") {
		return "", "", "", errors.New("incomplete review source status")
	}
	for strings.HasPrefix(data, "# ") {
		line, rest, ok := strings.Cut(data, "\x00")
		if !ok {
			return "", "", "", errors.New("incomplete review status header")
		}
		data = rest
		switch {
		case strings.HasPrefix(line, "# branch.oid "):
			if head != "" {
				return "", "", "", errors.New("duplicate review HEAD")
			}
			head = strings.TrimPrefix(line, "# branch.oid ")
		case strings.HasPrefix(line, "# branch.head "):
			if branch != "" {
				return "", "", "", errors.New("duplicate review branch")
			}
			branch = strings.TrimPrefix(line, "# branch.head ")
		}
	}
	if !ValidObjectID(head) || branch == "" {
		return "", "", "", errors.New("could not resolve review source HEAD")
	}
	if data != "" {
		edits, err = reviewEdits(ctx, repo, data, gitStoreFileLimit)
		if err != nil {
			return "", "", "", err
		}
	}
	// A paused operation is tied to its current parent, even when a
	// concurrently completed task could otherwise advance the branch.
	after, err := reviewOperation(view.gitDir)
	if err != nil {
		return "", "", "", err
	}
	if !bytes.Equal(operation, after) {
		return "", "", "", errors.New("the Git operation changed during review")
	}
	if operation != nil {
		edits += fmt.Sprintf("\x00operation %s %x", head, operation)
	}
	replacements, err := replacementDigest(ctx, repo, env)
	if err != nil {
		return "", "", "", err
	}
	if replacements != sha256.Sum256(nil) {
		edits += fmt.Sprintf("\x00replacements %x", replacements)
	}
	return head, branch, edits, ctx.Err()
}

// Porcelain v2 includes the staged objects, including unmerged stages, but
// two different edits to an already dirty file can have identical rows.
// Only read the worktree bytes missing from those rows. No checkout filter
// or symlink target should be read to qualify a review.
func reviewEdits(ctx context.Context, repo, data string, budget int64) (string, error) {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer root.Close()
	sum := sha256.New()
	for row := range strings.SplitSeq(strings.TrimSuffix(data, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		count, workMode := 9, 5 // 1 XY sub mH mI mW hH hI path
		if strings.HasPrefix(row, "u ") {
			count, workMode = 11, 6 // u XY sub m1 m2 m3 mW h1 h2 h3 path
		}
		fields := strings.SplitN(row, " ", count)
		if len(fields) != count || (fields[0] != "1" && fields[0] != "u") || len(fields[1]) != 2 {
			return "", errors.New("invalid tracked review status")
		}
		mode, name := fields[workMode], fields[count-1]
		if fields[1][1] == '.' || mode == "000000" {
			continue
		}
		hash, err := reviewFile(ctx, root, name, mode, &budget)
		if err != nil {
			return "", fmt.Errorf("read changed review file %q: %w", name, err)
		}
		sum.Write(hash[:])
	}
	return data + fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func reviewFile(ctx context.Context, root *os.File, name, mode string, budget *int64) ([32]byte, error) {
	var result [32]byte
	if mode == "160000" {
		child, err := SubmoduleDirectory(root.Name(), name)
		if err != nil {
			return result, err
		}
		// Git discovery otherwise climbs into the parent if an update
		// removes the child's Git pointer between status and observation.
		store := filepath.Join(child, ".git")
		before, err := os.Lstat(store)
		if err != nil || !(before.Mode().IsRegular() || before.IsDir()) {
			return result, errors.Join(errors.New("missing or redirected gitlink metadata"), err)
		}
		raw, err := ObserveGit(ctx, child, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || !ValidObjectID(strings.TrimSpace(string(raw))) {
			return result, errors.Join(errors.New("invalid gitlink HEAD"), err)
		}
		after, err := os.Lstat(store)
		if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			return result, errors.Join(errors.New("gitlink metadata changed"), err)
		}
		return sha256.Sum256(raw), nil
	}
	if mode == "120000" {
		parent := root
		if dir := filepath.Dir(name); dir != "." {
			var err error
			parent, err = safefile.OpenDir(root, dir)
			if err != nil {
				return result, err
			}
			defer parent.Close()
		}
		target, err := safefile.ReadLink(parent, filepath.Base(name))
		return sha256.Sum256([]byte(target)), err
	}
	f, err := safefile.OpenRegular(root, name)
	if err != nil {
		return result, err
	}
	defer f.Close()
	before, err := reviewVersion(f)
	if err != nil {
		return result, err
	}
	hash := sha256.New()
	if before.size <= *budget {
		hash.Write([]byte("contents:"))
		*budget -= before.size
		if _, err := io.CopyN(hash, &gitMetadataReader{ctx, f}, before.size); err != nil {
			return result, err
		}
	} else {
		// A sparse file can claim terabytes. Beyond the aggregate read
		// budget invalidate on any host change, even a same-byte rewrite.
		fmt.Fprintf(hash, "version:%v", before)
	}
	current, err := safefile.OpenRegular(root, name)
	if err != nil {
		return result, err
	}
	defer current.Close()
	after, err := reviewVersion(current)
	if err != nil || before != after {
		return result, errors.Join(errors.New("file changed during review observation"), err)
	}
	hash.Sum(result[:0])
	return result, ctx.Err()
}

type reviewFileVersion struct {
	device, inode     uint64
	size              int64
	mode              uint32
	modified, changed unix.Timespec
}

func reviewVersion(file *os.File) (reviewFileVersion, error) {
	var s unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &s); err != nil {
		return reviewFileVersion{}, err
	}
	return reviewFileVersion{uint64(s.Dev), s.Ino, s.Size, uint32(s.Mode), s.Mtim, s.Ctim}, nil
}
