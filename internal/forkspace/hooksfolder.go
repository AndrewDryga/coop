package forkspace

import (
	"bytes"
	"context"
	"io"
	"os"
	"path"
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
// config is a file a box can write, so Git reads its bounded bytes on stdin: no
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
	cmd := configFileCommand(context.Background(), "-", "--path", "--get", "core.hooksPath")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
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

// HookFolderTracked checks the index and all locally reachable history in
// one private view. A branch switch must never check out source into a copy
// that disappears on exit. Neither query needs an excludes file or hooks.
func HookFolderTracked(ctx context.Context, repo, rel string, linkedConfig []byte, fold bool) (bool, error) {
	return gitPathTracked(ctx, repo, rel, linkedConfig, fold, false)
}

// GitInputTracked also checks for tracked files where protection of a
// settings path would require a directory. A checkout must remain free
// to install such a file even when the whole directory is missing now.
func GitInputTracked(ctx context.Context, repo, rel string, fold bool) (bool, error) {
	return gitPathTracked(ctx, repo, rel, nil, fold, true)
}

func gitPathTracked(ctx context.Context, repo, rel string, linkedConfig []byte, fold, parents bool) (bool, error) {
	view, err := snapshotGitView(ctx, repo, linkedConfig)
	if err != nil {
		return true, err
	}
	defer os.RemoveAll(view.dir)
	if err := copyObservationIndex(ctx, view); err != nil {
		return true, err
	}
	magic := "literal"
	if fold {
		// The spelling in Git may predate a case-only change on disk.
		magic += ",icase"
	}
	for name := rel; name != "." && name != "/"; name = path.Dir(name) {
		spec := ":(" + magic + ")" + name
		for _, args := range [][]string{
			{"ls-files", "-z", "--", spec},
			{"rev-list", "--all", "--full-history", "-1", "--", spec},
		} {
			if name != rel {
				// The trailing slash excludes descendants but leaves a
				// matching file. A tracked sibling needs no special handling.
				args = append(args, ":(exclude,"+magic+")"+name+"/")
			}
			var found hookHistoryOutput
			cmd := TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), args...)
			cmd.Stdout = &found
			if err := cmd.Run(); err != nil {
				return true, err
			}
			if found {
				return true, nil
			}
		}
		if !parents {
			break
		}
	}
	return false, nil
}

// Only existence matters, even when the folder contains thousands of files.
type hookHistoryOutput bool

func (w *hookHistoryOutput) Write(data []byte) (int, error) {
	*w = *w || len(data) != 0
	return len(data), nil
}
