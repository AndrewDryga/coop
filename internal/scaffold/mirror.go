package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// A setup preview runs the real Init on a mirror of the project and reports what changed there.
// Init's later steps read what its earlier steps wrote, so a dry run that only recorded writes
// would drift from the real one; a mirror runs the same code on the same inputs instead.
//
// The mirror holds only what Init reads or edits: the project folder's own files, the folders Coop
// and the agents own, and from every other folder the little the detectors look at. Nothing in it
// is executed, and nothing is written to the project.

// ErrMirrorTooLarge is a project with more Coop-owned files than a preview copies.
var ErrMirrorTooLarge = errors.New("the project has too many files in the folders Coop sets up to preview the changes")

const (
	// mirrorFileLimit is the largest file copied whole. Every reader in this package refuses a
	// larger one, so a larger file is mirrored as an empty file of the same size and is refused
	// the same way.
	mirrorFileLimit = maxReadBytes
	// mirrorEntryLimit bounds the copy. A project's agent folders hold a few hundred files.
	mirrorEntryLimit = 20000
	// PreviewLimit is the largest file whose text a preview carries.
	PreviewLimit = 64 << 10
)

// mirrorOwnedDirs are the hidden folders at the project root that Init reads or writes.
func mirrorOwnedDirs() map[string]bool {
	owned := map[string]bool{".agent": true, ".githooks": true}
	first := func(rel string) {
		if rel = filepath.ToSlash(rel); rel != "" {
			owned[strings.SplitN(rel, "/", 2)[0]] = true
		}
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		spec := ag.Scaffold()
		first(spec.EstablishedSkills)
		for _, layout := range []agents.ScaffoldLayout{spec.Project, spec.Fallback} {
			first(layout.Dir)
			for _, dir := range layout.Dirs {
				first(dir)
			}
			for _, file := range layout.Files {
				first(file.Path)
			}
			first(layout.CommitGatePath)
		}
	}
	return owned
}

type mirror struct {
	src     *os.Root
	dst     string
	owned   map[string]bool
	entries int
}

// Mirror copies into the empty folder dst what Init reads or edits in repo. Links are recreated,
// never followed, and FIFOs and devices are left out, so a project a box wrote to cannot make the
// copy read anything else or wait.
func Mirror(repo, dst string) error {
	src, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open %s: %w", repo, err)
	}
	defer src.Close()
	m := &mirror{src: src, dst: dst, owned: mirrorOwnedDirs()}
	return m.folder(".", 0, false)
}

// folder copies one folder. whole is true inside a folder Coop owns, where everything is copied;
// elsewhere only what the detectors read is.
func (m *mirror) folder(rel string, depth int, whole bool) error {
	dir, err := m.src.Open(rel)
	if err != nil {
		return nil // a folder Init could not list either
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	// A task queue holds one folder per task. Init needs the queue's state folders and its
	// README, never a task's own files.
	queue := whole && path.Base(rel) == "tasks" && path.Base(path.Dir(rel)) == ".agent"
	state := whole && path.Base(path.Dir(rel)) == "tasks" && path.Base(path.Dir(path.Dir(rel))) == ".agent"
	for _, e := range entries {
		name := e.Name()
		child := path.Join(rel, name)
		if len(child) >= maxWalkPath {
			continue
		}
		info, err := m.src.Lstat(child)
		if err != nil {
			continue
		}
		if m.entries++; m.entries > mirrorEntryLimit {
			return ErrMirrorTooLarge
		}
		switch mode := info.Mode(); {
		case mode&fs.ModeSymlink != 0:
			if whole || depth == 0 {
				if target, err := m.src.Readlink(child); err == nil {
					_ = os.Symlink(target, filepath.Join(m.dst, filepath.FromSlash(child)))
				}
			}
		case mode.IsDir():
			if err := m.subfolder(child, name, depth, whole, queue, state); err != nil {
				return err
			}
		case mode.IsRegular():
			if whole && state {
				continue // a task's file
			}
			if whole || depth == 0 || (depth == 1 && detectorReads(name)) {
				if err := m.file(child, info); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// detectorReads is a file one level down that Docker or Terraform detection looks at.
func detectorReads(name string) bool {
	return isDockerfile(name) || isComposeFile(name) || strings.HasSuffix(name, ".tf")
}

func (m *mirror) subfolder(child, name string, depth int, whole, queue, state bool) error {
	mk := func() error { return os.MkdirAll(filepath.Join(m.dst, filepath.FromSlash(child)), 0o755) }
	switch {
	case whole && state:
		return nil // a task's folder
	case whole:
		if queue || name != "tmp" {
			if err := mk(); err != nil {
				return err
			}
			return m.folder(child, depth+1, true)
		}
		return nil
	case name == ".agent" || (depth == 0 && m.owned[name]):
		if err := mk(); err != nil {
			return err
		}
		return m.folder(child, depth+1, true)
	case strings.HasPrefix(name, "."):
		return nil // .git and every other hidden folder: no detector opens one
	case subprojectSkipDirs[name]:
		// The subproject walk skips these. Docker detection opens some of them one level down.
		if depth == 0 && !dockerSkipDirs[name] {
			if err := mk(); err != nil {
				return err
			}
			return m.shallow(child)
		}
		return nil
	}
	if err := mk(); err != nil {
		return err
	}
	return m.folder(child, depth+1, false)
}

// shallow copies only the files Docker detection reads from a folder the subproject walk skips.
func (m *mirror) shallow(rel string) error {
	dir, err := m.src.Open(rel)
	if err != nil {
		return nil
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil
	}
	for _, e := range entries {
		child := path.Join(rel, e.Name())
		info, err := m.src.Lstat(child)
		if err != nil || !info.Mode().IsRegular() || !detectorReads(e.Name()) {
			continue
		}
		if m.entries++; m.entries > mirrorEntryLimit {
			return ErrMirrorTooLarge
		}
		if err := m.file(child, info); err != nil {
			return err
		}
	}
	return nil
}

func (m *mirror) file(rel string, info fs.FileInfo) error {
	dest := filepath.Join(m.dst, filepath.FromSlash(rel))
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	// The file's own permissions, set after it is open for writing: setup reports a mode.
	if err := out.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if info.Size() > mirrorFileLimit {
		return out.Truncate(info.Size())
	}
	in, err := m.src.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil // unreadable here is unreadable to Init: an empty file stands in for it
	}
	defer in.Close()
	if now, err := in.Stat(); err != nil || !now.Mode().IsRegular() {
		return nil
	}
	_, err = io.Copy(out, io.LimitReader(in, mirrorFileLimit))
	return err
}

// TreeEntry is one path in a mirror, as a preview compares it.
type TreeEntry struct {
	Kind   string // file, link or folder
	Mode   fs.FileMode
	Sum    string // a file's SHA-256, or "size:<n>" for one too large to read
	Target string // a link's target
	Text   string // a file's text, when it is short and valid UTF-8
	HasTxt bool
}

// Tree lists every path under dir except its .git folder, by slash-separated relative path.
func Tree(dir string) (map[string]TreeEntry, error) {
	out := map[string]TreeEntry{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = TreeEntry{Kind: "link", Target: target}
		case mode.IsDir():
			out[rel] = TreeEntry{Kind: "folder"}
		case mode.IsRegular():
			entry := TreeEntry{Kind: "file", Mode: mode.Perm()}
			if info.Size() > mirrorFileLimit {
				entry.Sum = fmt.Sprintf("size:%d", info.Size())
			} else {
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(data)
				entry.Sum = hex.EncodeToString(sum[:])
				if len(data) <= PreviewLimit && utf8.Valid(data) {
					entry.Text, entry.HasTxt = string(data), true
				}
			}
			out[rel] = entry
		}
		return nil
	})
	return out, err
}
