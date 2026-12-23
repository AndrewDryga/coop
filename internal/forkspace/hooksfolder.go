package forkspace

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// maxHooksConfig bounds the repository config HooksFolder reads.
const maxHooksConfig = 1 << 20

// HooksFolder is the folder inside repo that core.hooksPath names on this computer, as a
// slash-separated path from the repository's root: ".githooks" after coop init. "" when the
// setting is unset, names a folder outside the repository, or cannot be read. It is for TELLING a
// person which changed files Git would run, never for running one: co:op's own Git has hooks off
// (GitHardening).
//
// The repository's own config wins over the person's global one, as in Git. The repository's
// config is a file a box can write, so Git reads a copy of its bytes alone (ConfigFile): no
// include is followed, and a value an include sets is not seen.
func HooksFolder(repo string) string {
	value := repoHooksPath(repo)
	if value == "" {
		value = GlobalGitConfig("--path", "core.hooksPath")
	}
	if value == "" {
		return ""
	}
	if !filepath.IsAbs(value) {
		return insideRepo(value)
	}
	// The setting and the caller may each name the repository through a link or by its real path.
	roots, values := []string{repo}, []string{value}
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		roots = append(roots, real)
	}
	if real, err := filepath.EvalSymlinks(value); err == nil {
		values = append(values, real)
	}
	for _, root := range roots {
		for _, value := range values {
			if rel, err := filepath.Rel(root, value); err == nil {
				if inside := insideRepo(rel); inside != "" {
					return inside
				}
			}
		}
	}
	return ""
}

// insideRepo is a path from the repository's root, cleaned and slash-separated, or "" when it is
// the root itself or leaves the repository.
func insideRepo(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return ""
	}
	return rel
}

// repoHooksPath is core.hooksPath in the repository's own config file, "" for none.
func repoHooksPath(repo string) string {
	_, common, err := gitDirsOf(repo)
	if err != nil {
		return ""
	}
	file, err := os.OpenFile(filepath.Join(common, "config"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, maxHooksConfig+1))
	_ = file.Close()
	// Git spells the setting's name out in the file, so most configs start no Git here.
	if err != nil || len(data) > maxHooksConfig || !bytes.Contains(bytes.ToLower(data), []byte("hookspath")) {
		return ""
	}
	copied, err := os.CreateTemp("", "coop-hooks-*.config")
	if err != nil {
		return ""
	}
	defer os.Remove(copied.Name())
	_, err = copied.Write(data)
	if closeErr := copied.Close(); err != nil || closeErr != nil {
		return ""
	}
	out, err := ConfigFile(copied.Name(), "--path", "--get", "core.hooksPath")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// BlobAt reads the file at path as revision rev of repo holds it, up to limit bytes. ok is false
// when the revision has no such file, it is larger than limit, or Git could not read it.
func BlobAt(repo, rev, path string, limit int64) (data []byte, ok bool) {
	object := rev + ":" + path
	size, err := GitOutErr(repo, "cat-file", "-s", object)
	if err != nil {
		return nil, false
	}
	if n, err := strconv.ParseInt(size, 10, 64); err != nil || n > limit {
		return nil, false
	}
	out, err := GitOutput(repo, "cat-file", "blob", object)
	if err != nil {
		return nil, false
	}
	return []byte(out), true
}
