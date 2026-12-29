package box

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

// Only paths covered by a writable source in the selected service
// closure can send edits back. Keep the distinction between a file and
// a subtree even if a later save replaces the original inode.
type serviceSources struct {
	Profile fsfilter.Profile
	Dirs    []string
	Files   []string
	Sockets []string
}

func (s serviceSources) empty() bool { return len(s.Dirs)+len(s.Files) == 0 }

func (s serviceSources) singleFile(name string) bool {
	return slices.Contains(s.Files, fsfilter.NormalizeName(name, s.Profile))
}

// A file mount follows an inode, even after an atomic editor save.
// Update only the private inode. Host saves always use a checked swap.
func (e *sourceEdits) refreshMountedFile(dir *os.File, name string, from, to hostFileState, check func() error) error {
	// Keep the mounted file intact until we have the complete version
	// we checked. An interrupted write cannot be mistaken for a save
	// while the host and the private copy both differ from Common.
	staged, err := os.CreateTemp(e.stage.Name(), "mounted-")
	if err != nil {
		return err
	}
	defer staged.Close()
	if err := os.Remove(staged.Name()); err != nil {
		return err
	}
	if from.filled != "" {
		if _, err := staged.Write(from.data); err != nil {
			return err
		}
	} else if got, err := copySourceInto(e.roots[0], name, staged); err != nil {
		return err
	} else if !got.matches(from.sha256, from.mode) {
		return ErrHostFilesChanged
	}
	if _, err := staged.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	leaf := path.Base(name)
	fd, err := unix.Openat(int(dir.Fd()), leaf, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	bound := func() bool {
		var st unix.Stat_t
		return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1 && st.Mode&07000 == 0 && sameNamedFile(dir, leaf, fd)
	}
	old, ok := readSourceInto(dir, leaf, io.Discard)
	if !ok || !old.matches(to.sha256, to.mode) || !bound() {
		return ErrHostFilesChanged
	}
	size, err := io.Copy(f, staged)
	if err != nil {
		return err
	}
	if !bound() {
		return ErrHostFilesChanged
	}
	if err = f.Truncate(size); err != nil {
		return err
	}
	if err = f.Chmod(from.mode.Perm()); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	current, ok := readSourceInto(dir, leaf, io.Discard)
	if !ok || !current.matches(from.sha256, from.mode) || !bound() {
		return ErrHostFilesChanged
	}
	return nil
}

// without leaves out the folders that services get themselves.
func (s serviceSources) without(opened map[string][]string) serviceSources {
	for _, folders := range opened {
		for _, folder := range folders {
			s.Dirs = slices.DeleteFunc(slices.Clone(s.Dirs), func(dir string) bool { return dir == fsfilter.NormalizeName(folder, s.Profile) })
		}
	}
	return s
}

func (s serviceSources) covers(name string) bool {
	if !fs.ValidPath(name) {
		return false
	}
	name = fsfilter.NormalizeName(name, s.Profile)
	if name == "" || !fs.ValidPath(name) {
		return false
	}
	if slices.Contains(s.Files, name) {
		return true
	}
	for _, dir := range s.Dirs {
		if dir == "." || name == dir || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

func writableServiceSources(repo, file string, data []byte, selected []string) (serviceSources, error) {
	var doc composeDoc
	var sources serviceSources
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return sources, err
	}
	names, err := activeServiceNames(doc, selected)
	if err != nil {
		return sources, err
	}
	spelled, real, err := workspaceRoots(repo)
	if err != nil {
		return sources, err
	}
	sources.Profile = ignoredProfile(real)
	for _, name := range names {
		for _, entry := range doc.Services[name].Volumes {
			src, _ := bindSourceTarget(entry)
			_, write := serviceVolumeTargetAccess(entry)
			if !write || !serviceVolumeIsBind(entry, src) {
				continue
			}
			abs := serviceBindPath(file, src)
			rel, ok := workspaceSubpath(abs, spelled, real)
			if !ok {
				return sources, bindOutsideWorkspace(name, src, spelled)
			}
			info, err := os.Stat(abs)
			if err != nil {
				return sources, err
			}
			if info.Mode()&os.ModeSocket != 0 {
				sources.Sockets = append(sources.Sockets, rel)
				continue
			}
			// A symlink remains a symlink in the private copy. Only its
			// original in-project destination may exchange ordinary saves.
			resolved, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return sources, err
			}
			rel, ok = workspaceSubpath(resolved, real)
			if !ok {
				return sources, bindOutsideWorkspace(name, src, spelled)
			}
			now, err := os.Lstat(resolved)
			if err != nil || !os.SameFile(info, now) {
				return sources, ErrHostFilesChanged
			}
			rel = fsfilter.NormalizeName(rel, sources.Profile)
			switch {
			case info.IsDir():
				sources.Dirs = append(sources.Dirs, rel)
			case info.Mode().IsRegular():
				sources.Files = append(sources.Files, rel)
			default:
				return sources, errors.New("unsupported service source")
			}
		}
	}
	for _, list := range []*[]string{&sources.Dirs, &sources.Files, &sources.Sockets} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return sources, nil
}

func privateServicePath(rel string) bool {
	key := "/" + hostsurface.Key(rel)
	return strings.HasSuffix(key, "/.coop") || strings.HasSuffix(key, "/.agent/tasks") || strings.HasSuffix(key, "/.agent/runs") || strings.HasSuffix(key, "/.agent/tmp")
}

// Keep task state, local sockets and control files outside the service
// copy. An explicit socket mount is transported separately. The initial
// list only decides what to copy. Fresh saves also pass sourceRules.
func serviceExclusions(repo string) ([]string, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	review, err := ReviewPrivateFolders(repo, p.Box.Private)
	if err != nil {
		return nil, err
	}
	excluded := slices.Clone(review.effective())
	inventory, err := inventoryCheckout(repo, nil)
	if err != nil {
		return nil, err
	}
	if _, err := skippedFolders(repo, inventory.unreadable); err != nil {
		return nil, err
	}
	for _, rel := range inventory.paths {
		if privateServicePath(rel) || inventory.objects[rel].mode&os.ModeSocket != 0 {
			excluded = append(excluded, rel)
		}
	}
	slices.Sort(excluded)
	return slices.Compact(excluded), nil
}

// Keep directory access for images running under a different UID. The
// private parent outside the mount remains owner-only. Never apply a mode
// through a link or relax access to the independent Git database.
func serviceDirectoryModes(host, work *os.File, snap *filesystemSnapshot) error {
	for name, obj := range snap.objects {
		if !obj.mode.IsDir() || name == "." || strings.Contains("/"+hostsurface.Key(name)+"/", "/.git/") {
			continue
		}
		dst, err := safefile.OpenDir(work, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		src, err := safefile.OpenDir(host, name)
		if err != nil {
			dst.Close()
			return err
		}
		err = serviceDirectoryMode(src, dst)
		src.Close()
		dst.Close()
		if err != nil {
			return err
		}
	}
	return serviceDirectoryMode(host, work)
}

func serviceDirectoryMode(src, dst *os.File) error {
	info, err := src.Stat()
	if err != nil {
		return err
	}
	return dst.Chmod(info.Mode().Perm() | 0700)
}

// Neither the service's index nor any commit it makes is a request to
// publish. The service can exchange ordinary source files only.
func (s serviceSources) open(ctx context.Context, repo, dir string, private []string, resume bool) (*sourceEdits, error) {
	if s.empty() {
		return nil, errors.New("no writable service sources")
	}
	work, stage := filepath.Join(dir, "tree"), filepath.Join(dir, "state")
	base, err := sessionBase(ctx, repo)
	if err != nil {
		return nil, err
	}
	if !resume {
		if err := os.Mkdir(work, 0700); err != nil {
			return nil, err
		}
		if err := os.Mkdir(stage, 0700); err != nil {
			return nil, err
		}
		mode := workingModules
		if base.Folder {
			mode = folderFiles
		}
		var withheld []string
		if err := copyPrivateCheckout(ctx, repo, work, base.Head, nil, private, &withheld, &checkShares{source: repo}, mode); err != nil {
			return nil, err
		}
	}
	if !base.Folder {
		if err := forkspace.ValidateIndependentGit(work); err != nil {
			return nil, err
		}
	}
	edits, err := openSourceBaseline(ctx, repo, work, stage, nil, private, resume, nil, base.Folder, &s, nil)
	if err != nil {
		return nil, err
	}
	if edits.Host.Checkout != base.Checkout {
		edits.close()
		return nil, ErrHostFilesChanged
	}
	return edits, nil
}
