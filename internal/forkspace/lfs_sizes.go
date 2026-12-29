package forkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Git LFS removes a stored payload when a checkout meets a pointer to its hash with another size, and then asks
// the server for it. A payload that is on no server is lost. So no pointer like that goes from a box or a fork
// into the project.

// LFSSizeError is a pointer that names a payload of the project with a size that it does not have.
type LFSSizeError struct{ Path string }

// Reason is the end of a sentence about the file.
func (e *LFSSizeError) Reason() string {
	return "is a Git LFS pointer whose size does not match the contents in your project. " +
		"With it there, git checkout would delete those contents from the project's Git LFS storage"
}

func (e *LFSSizeError) Error() string {
	return fmt.Sprintf("%q %s. Write the pointer again with git lfs pointer, and leave the wrong one out of the commits", e.Path, e.Reason())
}

// lfsSizes asks for the size of payloads in every store that the person's Git LFS uses in a project.
// It finds the stores at the first question, since most commits and saves have no pointer.
type lfsSizes struct {
	project string
	opened  bool
	folders []string
}

func (s *lfsSizes) open(ctx context.Context) error {
	if s.opened {
		return nil
	}
	_, common, err := gitDirsOf(s.project)
	if err != nil {
		return err
	}
	folders := givenLFSFolders(common)
	// The project's own config can name another one. co:op gives nothing from there, but Git LFS deletes there.
	used, _, err := gitConfigContext(ctx, s.project, "lfs.storage")
	if err != nil {
		return fmt.Errorf("read lfs.storage: %w", err)
	}
	if used != "" {
		if !filepath.IsAbs(used) {
			used = filepath.Join(common, used)
		}
		folders = append(folders, filepath.Clean(used))
	}
	s.folders, s.opened = distinct(folders), true
	return nil
}

// check fails for a pointer whose size is not that of the stored payload. A stored file that is itself damaged
// says nothing, and neither does a payload that no store has.
func (s *lfsSizes) check(ctx context.Context, path, oid string, size int64) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	for _, folder := range s.folders {
		object := lfsStoredObject(folder, oid)
		info, err := os.Lstat(object)
		if errors.Is(err, os.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() == size) {
			continue
		}
		var root *os.Root
		if err == nil {
			root, err = os.OpenRoot(filepath.Dir(object))
		}
		if err != nil {
			return fmt.Errorf("check the size in the Git LFS pointer %q: %w", path, err)
		}
		whole := lfsFileMatches(ctx, root, oid, LFSPointer{OID: oid, Size: info.Size()})
		_ = root.Close()
		if whole {
			return &LFSSizeError{path}
		}
	}
	return ctx.Err()
}

var (
	lfsOIDLine  = regexp.MustCompile(`(?m)^oid sha256:([0-9a-f]{64})`)
	lfsSizeLine = regexp.MustCompile(`(?m)^size ([^\n]*)`)
)

// namedLFSSize is the payload that Git LFS takes from the pointer data, in any form that it reads. It takes no
// other file for a pointer.
func namedLFSSize(data []byte) (oid string, size int64, ok bool) {
	named, sized := lfsOIDLine.FindSubmatch(data), lfsSizeLine.FindSubmatch(data)
	if !looksLikeLFSPointer(data) || named == nil || sized == nil {
		return "", 0, false
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(sized[1])), 10, 64)
	return string(named[1]), size, err == nil && size >= 0
}

// CheckLFSSizes fails for a pointer with a wrong size in what the commits of tip add to the project, before a
// branch of the project gets them. The project has their objects.
func CheckLFSSizes(ctx context.Context, project, tip string) error {
	if !ValidObjectID(tip) {
		return errors.New("invalid LFS commit")
	}
	sizes := lfsSizes{project: project}
	if err := sizes.open(ctx); err != nil || !slices.ContainsFunc(sizes.folders, holdsLFSObjects) {
		return err
	}
	revisions := []string{tip}
	if head, err := gitOutputContext(ctx, project, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		revisions = append(revisions, "--not", head)
	}
	return visitAddedLFSBlobs(ctx, project, "", revisions, func(path string, data []byte) error {
		if oid, size, ok := namedLFSSize(data); ok {
			return sizes.check(ctx, path, oid, size)
		}
		return nil
	})
}
