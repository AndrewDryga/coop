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

// ErrMirrorTooLarge is a project with more in the folders Coop sets up than a preview copies.
var ErrMirrorTooLarge = errors.New("the folders co:op sets up in this project hold too much to preview the changes")

// ErrMirrorTooWide is a project with more folders and files than a preview looks through.
var ErrMirrorTooWide = errors.New("the project has too many files to preview the changes")

const (
	// mirrorFileLimit is the largest file copied whole. Every reader in this package refuses a
	// larger one, so a larger file is mirrored as an empty file of the same size and is refused
	// the same way.
	mirrorFileLimit = maxReadBytes
	// mirrorEntryLimit and mirrorByteLimit bound the copy. A project's agent folders hold a
	// few hundred small files.
	mirrorEntryLimit = 20000
	mirrorByteLimit  = 256 << 20
	// mirrorVisitLimit bounds the walk, which looks at every folder for a nested .agent and
	// copies almost nothing from most of them.
	mirrorVisitLimit = 2_000_000
	// mirrorLinkHops is how many links in a row a root-level link's target is followed through.
	mirrorLinkHops = 8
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
	bare    bool  // leave out what the folders Coop owns hold
	entries int   // files, links and folders copied
	bytes   int64 // file content copied
	visited int   // entries looked at
}

// copied counts one entry the mirror holds.
func (m *mirror) copied() error {
	if m.entries++; m.entries > mirrorEntryLimit {
		return ErrMirrorTooLarge
	}
	return nil
}

// list reads a folder's entries. It opens the path without following a link and without
// waiting, so a path swapped for a FIFO or a link after it was listed is skipped.
func (m *mirror) list(rel string) []fs.DirEntry {
	dir, err := m.src.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil // a folder Init could not list either
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries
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
	if err := m.folder(".", 0, false); err != nil {
		return err
	}
	return m.docs()
}

// docs adds the files ProjectDocs lists, each as an empty file unless it is copied already: the plan
// reports their paths, and nothing reads them. The copy holds the project's own root-level links, so it
// is written through an os.Root, which follows none out of it. A file it cannot add is left out.
func (m *mirror) docs() error {
	dst, err := os.OpenRoot(m.dst)
	if err != nil {
		return err
	}
	defer dst.Close()
	guidance, ci := projectDocs(m.src)
	for _, rel := range append(guidance, ci...) {
		// Where the project links the top folder, such as .github, to another one, the copy has the link
		// and needs the folder it leads to.
		top, _, inFolder := strings.Cut(rel, "/")
		if info, err := dst.Lstat(top); inFolder && err == nil && info.Mode()&fs.ModeSymlink != 0 {
			repo, err := filepath.EvalSymlinks(m.src.Name())
			target, linkErr := filepath.EvalSymlinks(filepath.Join(m.src.Name(), top))
			if err != nil || linkErr != nil {
				continue
			}
			if at, err := filepath.Rel(repo, target); err != nil || dst.MkdirAll(at, 0o755) != nil {
				continue
			}
		}
		if dst.MkdirAll(path.Dir(rel), 0o755) != nil {
			continue
		}
		if file, err := dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			_ = file.Close()
		}
	}
	return nil
}

// MirrorInputs is Mirror without what the folders Coop and the agents own hold. Init on that copy
// writes every file it would give this project if it had none of them, so the paths it writes
// there are the files setup manages here. A member's .agent stays, as an empty folder: it is what
// makes the folder a member.
func MirrorInputs(repo, dst string) error {
	src, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open %s: %w", repo, err)
	}
	defer src.Close()
	m := &mirror{src: src, dst: dst, owned: mirrorOwnedDirs(), bare: true}
	return m.folder(".", 0, false)
}

// MirrorFile adds one more file of repo to a copy Mirror made: one that setup edits only for a
// certain choice, such as a Compose file the project keeps in a folder of its own.
func MirrorFile(repo, dst, rel string) error {
	rel = path.Clean(filepath.ToSlash(rel))
	if !filepath.IsLocal(filepath.FromSlash(rel)) || rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return nil // setup refuses such a path itself
	}
	src, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open %s: %w", repo, err)
	}
	defer src.Close()
	info, err := src.Lstat(rel)
	if err != nil {
		return nil // no such file: setup creates it
	}
	if _, err := os.Lstat(filepath.Join(dst, filepath.FromSlash(rel))); err == nil {
		return nil // copied already
	}
	m := &mirror{src: src, dst: dst}
	if info.Mode()&fs.ModeSymlink != 0 {
		return m.link(rel)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := m.parents(rel); err != nil {
		return err
	}
	return m.file(rel, info)
}

// folder copies one folder. whole is true inside a folder Coop owns, where everything is copied;
// elsewhere only what the detectors read is.
func (m *mirror) folder(rel string, depth int, whole bool) error {
	entries := m.list(rel)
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
		// The project's own Git folder, or the file or link a worktree and a submodule have in
		// its place. The preview makes a scratch repository of its own: a copied pointer would
		// send every Git command the preview runs to the real repository.
		if depth == 0 && name == ".git" {
			continue
		}
		info, err := m.src.Lstat(child)
		if err != nil {
			continue
		}
		if m.visited++; m.visited > mirrorVisitLimit {
			return ErrMirrorTooWide
		}
		switch mode := info.Mode(); {
		case mode&fs.ModeSymlink != 0:
			if whole || depth == 0 {
				if err := m.link(child); err != nil {
					return err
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
			if whole || depth == 0 || (depth == 1 && detectorReads(name)) || marksBuildFolder(name) {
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
	mk := func() error {
		if err := m.copied(); err != nil {
			return err
		}
		return os.MkdirAll(filepath.Join(m.dst, filepath.FromSlash(child)), 0o755)
	}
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
		if m.bare && depth == 0 {
			// The chosen skills source determines where Init writes the setup guide.
			// Preserve directory presence for that choice, never the user's skills.
			for _, rel := range append(agents.EstablishedSkillsSources(), ".agent/skills") {
				if filepath.Dir(rel) == child {
					if info, err := m.src.Lstat(rel); err == nil && info.IsDir() {
						return os.MkdirAll(filepath.Join(m.dst, rel), 0o755)
					}
				}
			}
			return nil
		}
		if err := mk(); err != nil || m.bare {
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
	// An ordinary folder below the root is created only when something in it is copied: a
	// large project has far more folders than the copy has entries.
	if depth == 0 {
		if err := mk(); err != nil {
			return err
		}
	}
	return m.folder(child, depth+1, false)
}

// shallow copies only the files Docker detection reads from a folder the subproject walk skips.
func (m *mirror) shallow(rel string) error {
	for _, e := range m.list(rel) {
		child := path.Join(rel, e.Name())
		if m.visited++; m.visited > mirrorVisitLimit {
			return ErrMirrorTooWide
		}
		info, err := m.src.Lstat(child)
		if err != nil || !info.Mode().IsRegular() || !detectorReads(e.Name()) {
			continue
		}
		if err := m.file(child, info); err != nil {
			return err
		}
	}
	return nil
}

// link recreates a link, and copies the file it names when that file is inside the project:
// setup's readers follow such a link, so the preview has to find the same content there.
func (m *mirror) link(rel string) error {
	for hop := 0; hop < mirrorLinkHops; hop++ {
		target, err := m.src.Readlink(rel)
		if err != nil {
			return nil
		}
		if _, err := os.Lstat(filepath.Join(m.dst, filepath.FromSlash(rel))); err == nil {
			return nil // copied already
		}
		if err := m.copied(); err != nil {
			return err
		}
		if err := m.parents(rel); err != nil {
			return err
		}
		if err := os.Symlink(target, filepath.Join(m.dst, filepath.FromSlash(rel))); err != nil {
			return nil
		}
		if path.IsAbs(filepath.ToSlash(target)) {
			return nil
		}
		next := path.Join(path.Dir(rel), filepath.ToSlash(target))
		if next == "." || next == ".." || strings.HasPrefix(next, "../") || len(next) >= maxWalkPath {
			return nil // outside the project: setup's readers refuse it
		}
		if next == ".git" || strings.HasPrefix(next, ".git/") {
			return nil
		}
		info, err := m.src.Lstat(next)
		if err != nil {
			return nil
		}
		switch mode := info.Mode(); {
		case mode&fs.ModeSymlink != 0:
			rel = next
		case mode.IsRegular():
			if _, err := os.Lstat(filepath.Join(m.dst, filepath.FromSlash(next))); err == nil {
				return nil
			}
			if err := m.parents(next); err != nil {
				return err
			}
			return m.file(next, info)
		default:
			return nil
		}
	}
	return nil
}

// parents creates the mirror's folders above rel.
func (m *mirror) parents(rel string) error {
	return os.MkdirAll(filepath.Join(m.dst, filepath.FromSlash(path.Dir(rel))), 0o755)
}

func (m *mirror) file(rel string, info fs.FileInfo) error {
	dest := filepath.Join(m.dst, filepath.FromSlash(rel))
	if err := m.copied(); err != nil {
		return err
	}
	if err := m.parents(rel); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil // a root-level link named this file, and it is copied already
	}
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
	n, err := io.Copy(out, io.LimitReader(in, mirrorFileLimit))
	if m.bytes += n; m.bytes > mirrorByteLimit {
		return ErrMirrorTooLarge
	}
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
