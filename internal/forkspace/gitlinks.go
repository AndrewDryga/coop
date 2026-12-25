package forkspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Gitlinks reads exact committed dependencies without entering their worktrees
// or interpreting .gitmodules. Ordinary tree entries are streamed, not retained.
func Gitlinks(ctx context.Context, repository, commit string) (map[string]string, error) {
	if !ValidObjectID(commit) {
		return nil, errors.New("invalid gitlink tree commit")
	}
	command, cleanup, err := observationGitCommand(ctx, repository, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	output, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 8192), 16<<10)
	scanner.Split(splitGitRecord)
	links := make(map[string]string)
	for scanner.Scan() {
		header, path, ok := strings.Cut(scanner.Text(), "\t")
		if !ok {
			err = errors.New("malformed Git tree entry")
			break
		}
		if !strings.HasPrefix(header, "160000 commit ") {
			continue
		}
		id := strings.TrimPrefix(header, "160000 commit ")
		if !ValidObjectID(id) || links[path] != "" || len(links) >= 1024 {
			err = errors.New("invalid or excessive gitlinks")
			break
		}
		links[path] = id
	}
	err = errors.Join(err, scanner.Err())
	if err != nil {
		_ = command.Process.Kill()
	}
	err = errors.Join(err, command.Wait(), ctx.Err())
	if err != nil {
		return nil, fmt.Errorf("read committed gitlinks: %w", err)
	}
	return links, nil
}

func splitGitRecord(data []byte, eof bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return i + 1, data[:i], nil
	}
	if eof && len(data) > 0 {
		return 0, nil, errors.New("unterminated Git record")
	}
	return 0, nil, nil
}

// SubmoduleDirectory refuses path redirection before a caller touches a child
// repository. Every component must already be a real checkout directory.
func SubmoduleDirectory(repository, path string) (string, error) {
	if !filepath.IsLocal(path) || strings.ContainsAny(path, "\\\x00\r\n") {
		return "", errors.New("invalid submodule path")
	}
	current := repository
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return "", errors.New("invalid submodule path")
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("read submodule directory %s: %w", path, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("submodule directory is missing or redirected: %s", path)
		}
	}
	return current, nil
}

// IndexedGitlinks returns the paths for an editable checkout. The index can
// already include a newly added module or omit a removed one. Never use this
// list to authorize a committed dependency or publication.
func IndexedGitlinks(ctx context.Context, repo string) (map[string]string, error) {
	cmd, cleanup, err := stagedEntries(ctx, repo, false, nil)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	links := make(map[string]string)
	err = VisitGitRecords(cmd, func(record string) error {
		row, ok := strings.CutPrefix(record, "160000 ")
		if !ok {
			return nil
		}
		id, name, ok := strings.Cut(row, " 0\t")
		if !ok || !ValidObjectID(id) || !filepath.IsLocal(name) || filepath.Clean(name) != name || len(links) >= 1024 || links[name] != "" {
			return errors.New("invalid, unmerged or excessive indexed gitlinks")
		}
		links[name] = id
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	return links, ctx.Err()
}
