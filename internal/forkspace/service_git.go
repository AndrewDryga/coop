package forkspace

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// A service can start before the first commit. Pin the inputs for its label
// without repacking the repository on every join. Neither a stat refresh of
// the index nor changing its split representation changes the staged files.
type ServiceGitSnapshot struct {
	view        *gitView
	Fingerprint string
	children    []*ServiceGitSnapshot
	access      map[string]fs.FileMode
}

func SnapshotServiceGit(ctx context.Context, source string) (*ServiceGitSnapshot, error) {
	// Use the same spelling as gitDirsOf when deriving module backlinks.
	abs, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	left := 1024
	return snapshotServiceGit(ctx, root, 0, &left)
}

func snapshotServiceGit(ctx context.Context, source string, depth int, left *int) (_ *ServiceGitSnapshot, result error) {
	if depth > 64 || *left == 0 {
		return nil, errors.New("too many service submodules")
	}
	*left--
	view, err := pinnedSourceView(ctx, source)
	if err != nil {
		return nil, err
	}
	s := &ServiceGitSnapshot{view: view, access: map[string]fs.FileMode{}}
	defer func() {
		if result != nil {
			result = errors.Join(result, s.Close())
		}
	}()
	if view.gitDir != view.commonDir {
		return nil, errors.New("expected a single Git store for service")
	}
	if err := copyObservationIndex(ctx, view); err != nil {
		return nil, err
	}
	h := sha256.New()
	root, err := safefile.OpenRoot(view.gitDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := fs.WalkDir(os.DirFS(view.dir), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(name, "sharedindex.") || name == "index" {
			return nil
		}
		mode := serviceGitAccess(root, name, e.IsDir() || name == "objects")
		s.access[name] = mode
		fmt.Fprintf(h, "%q %o\n", name, mode)
		if e.IsDir() || name == "objects" {
			return nil
		}
		f, err := os.Open(filepath.Join(view.dir, name))
		if err != nil {
			return err
		}
		body := sha256.New()
		_, err = io.Copy(body, f)
		h.Write(body.Sum(nil))
		return errors.Join(err, f.Close())
	}); err != nil {
		return nil, err
	}
	s.access["index"] = serviceGitAccess(root, "index", false)
	fmt.Fprintf(h, "index %o\n", s.access["index"])
	env := view.observationEnv(pinnedTransferEnv())
	list := TrustedGitCommand(ctx, source, env, "ls-files", "--stage", "-v", "-z")
	var modules []string
	if err := VisitGitRecords(list, func(record string) error {
		io.WriteString(h, record+"\x00")
		header, name, ok := strings.Cut(record, "\t")
		if ok && len(header) > 2 && strings.HasPrefix(header[2:], "160000 ") && strings.HasSuffix(header, " 0") {
			if len(modules) >= *left {
				return errors.New("too many indexed service submodules")
			}
			modules = append(modules, name)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, rel := range modules {
		child, err := SubmoduleDirectory(source, rel)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		info, err := os.Lstat(filepath.Join(child, ".git"))
		if os.IsNotExist(err) || err == nil && info.IsDir() {
			continue
		}
		if err != nil {
			return nil, err
		}
		nested, err := snapshotServiceGit(ctx, child, depth+1, left)
		if err != nil {
			return nil, err
		}
		s.children = append(s.children, nested)
		store, err := s.modulePath(nested)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(h, "module %q %q %s\n", rel, store, nested.Fingerprint)
	}
	s.Fingerprint = fmt.Sprintf("%x", h.Sum(nil))
	return s, nil
}

func (s *ServiceGitSnapshot) modulePath(child *ServiceGitSnapshot) (string, error) {
	rel, err := filepath.Rel(filepath.Join(s.view.gitDir, "modules"), child.view.gitDir)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", errors.New("service submodule outside the parent store")
	}
	return filepath.Join("modules", rel), nil
}

func (s *ServiceGitSnapshot) Close() error {
	err := os.RemoveAll(s.view.dir)
	for _, nested := range s.children {
		err = errors.Join(err, nested.Close())
	}
	return err
}

// The host-private parent stays 0700. Within the mount, a service using a
// different UID keeps the original read and directory traversal permissions.
func serviceGitAccess(root *os.File, name string, dir bool) fs.FileMode {
	var file *os.File
	var err error
	if name == "." {
		file = root
	} else {
		if dir {
			file, err = safefile.OpenDir(root, name)
		} else {
			file, err = safefile.OpenRegular(root, name)
		}
		if err != nil {
			return 0
		}
		defer file.Close()
	}
	info, err := file.Stat()
	if err != nil {
		return 0
	}
	return info.Mode().Perm() & 0055
}

// CopyTo writes once to an unpublished directory. Module pointers in the
// working tree continue to resolve into the matching private modules tree.
func (s *ServiceGitSnapshot) CopyTo(ctx context.Context, dst string) error {
	return s.copyTo(ctx, filepath.Join(dst, ".git"), false)
}

func (s *ServiceGitSnapshot) copyTo(ctx context.Context, metadata string, module bool) error {
	env := s.view.observationEnv(pinnedTransferEnv())
	if err := TrustedGitCommand(ctx, s.view.workTree, env, "update-index", "--no-split-index", "--no-fsmonitor", "--no-untracked-cache", "--force-write-index").Run(); err != nil {
		return fmt.Errorf("normalize service index: %w", err)
	}
	if err := copyGitStore(ctx, s.view.workTree, metadata, s.view, env, ""); err != nil {
		return err
	}
	if module {
		rel, err := filepath.Rel(s.view.gitDir, s.view.workTree)
		if err != nil || !safeGitConfigValue(rel) {
			return errors.New("invalid module worktree")
		}
		cfg, err := os.OpenFile(filepath.Join(metadata, "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cfg, "\n[core]\n\tworktree = %s\n", quoteGitConfigValue(rel))
		if err := errors.Join(err, cfg.Close()); err != nil {
			return err
		}
	}
	err := fs.WalkDir(os.DirFS(metadata), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(name, "sharedindex.") {
			return os.Remove(filepath.Join(metadata, name))
		}
		access := s.access[name]
		if strings.HasPrefix(name, "objects/") {
			access = s.access["objects"]
		}
		if e.IsDir() {
			access |= 0700
		} else {
			access = 0600 | access&0044
		}
		return os.Chmod(filepath.Join(metadata, name), access)
	})
	if err != nil {
		return err
	}
	for _, nested := range s.children {
		rel, err := s.modulePath(nested)
		if err != nil {
			return err
		}
		target := filepath.Join(metadata, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err := nested.copyTo(ctx, target, true); err != nil {
			return err
		}
	}
	return nil
}
