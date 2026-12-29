package box

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A database container can leave a data folder that only its own user may
// read. A box goes without such a folder when Git ignores it: the person can
// neither read nor commit it. A private checkout leaves the folder out, and a
// box or service on the project itself gets an empty one over it. co:op
// refuses any other one, because it could hold project files.

// skippedFolders returns the unreadable folders in order, or the error of the
// first one Git does not ignore.
func skippedFolders(root string, unreadable map[string]error) ([]string, error) {
	names := slices.Sorted(maps.Keys(unreadable))
	if len(names) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignored, _ := forkspace.IgnoredFolders(ctx, root, names) // no answer refuses each of them
	for _, name := range names {
		if !ignored[name] {
			return nil, unreadable[name]
		}
	}
	if name := closedSettings(root, names); name != "" {
		return nil, fmt.Errorf("co:op cannot read %q, a folder with agent settings. They can name programs that a box must not change. Make the folder readable for your user: %w", name, os.ErrPermission)
	}
	return names, nil
}

// closedSettings returns the first of folders that holds the settings of an
// agent. An agent on the host can open them by name in a folder that does not
// list them, and co:op would not know which programs they run.
func closedSettings(root string, folders []string) string {
	for _, folder := range folders {
		if hostsurface.AgentFolder(path.Base(folder)) {
			return folder
		}
	}
	// A link can lead there from the usual place.
	tree := &hostFileTree{root: root}
	for _, name := range hostSettingsFiles() {
		at := tree.resolve(name)
		for _, through := range append(at.links, path.Join(at.final, "-")) {
			for _, folder := range folders {
				if (&folderGap{folders: []string{folder}}).below(root, filepath.Join(root, through)) {
					return folder
				}
			}
		}
	}
	return ""
}

// inventoryAround lists a project and the unreadable folders it goes without.
func inventoryAround(root string) (*filesystemInventory, []string, error) {
	inventory, err := inventoryCheckout(root, nil)
	if err != nil {
		return nil, nil, err
	}
	folders, err := skippedFolders(root, inventory.unreadable)
	return inventory, folders, err
}

// unaccountedLinks returns the visible files with more hard links than the
// walk found names. The other name may be a hidden file in a folder it could
// not read, and that would make this file hidden too.
func unaccountedLinks(root string, inventory *filesystemInventory, flags map[string]uint32) ([]string, error) {
	names := map[fileIdentity]uint64{}
	for _, object := range inventory.objects {
		if object.mode.IsRegular() {
			names[object.id]++
		}
	}
	var found []string
	for _, rel := range inventory.paths {
		object := inventory.objects[rel]
		if !object.mode.IsRegular() || flags[rel]&fsfilter.Secret != 0 || strings.Contains("/"+rel, "/.git/") {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			return nil, err
		}
		if id, ok := identityOf(info); !ok || id != object.id {
			return nil, errInventoryObjectChanged
		}
		if uint64(info.Sys().(*syscall.Stat_t).Nlink) > names[object.id] {
			found = append(found, rel)
		}
	}
	return found, nil
}

// folderGap is the full listing of a project with folders co:op cannot read.
type folderGap struct {
	inventory *filesystemInventory
	folders   []string
}

// maybeFolderGap reports an error an unreadable folder can give. In one that
// lists its names but opens none, the ignore file fails first.
func maybeFolderGap(err error) bool {
	var ignore shadowpath.UnreadableCoopignore
	return errors.Is(err, os.ErrPermission) || errors.As(err, &ignore)
}

// findFolderGap decides about a walk that cause stopped.
func findFolderGap(root string, cause error) (*folderGap, error) {
	inventory, err := inventoryCheckout(root, nil)
	if err != nil {
		return nil, cause
	}
	folders, err := skippedFolders(root, inventory.unreadable)
	if err != nil {
		return nil, err
	}
	if len(folders) == 0 {
		return nil, cause
	}
	return &folderGap{inventory, folders}, nil
}

func (g *folderGap) names() []string {
	if g == nil {
		return nil
	}
	return g.folders
}

// unlinked is unaccountedLinks for a plan that hides the paths in hidden.
func (g *folderGap) unlinked(root string, hidden []string) ([]string, error) {
	flags := map[string]uint32{}
	for _, name := range hidden {
		flags[name] = fsfilter.Secret
	}
	for _, name := range g.inventory.paths { // parents first
		if flags[path.Dir(name)] != 0 {
			flags[name] = fsfilter.Secret
		}
	}
	return unaccountedLinks(root, g.inventory, flags)
}

// coverUnlinked puts an empty file over each of files. The plan may already
// show one read-only, as it does a .coopignore.
func coverUnlinked(mounts []Mount, workdir string, files []string) []Mount {
	for _, name := range files {
		cover := Mount{Kind: Decoy, Target: workdir + "/" + name, RO: true}
		if i := slices.IndexFunc(mounts, func(m Mount) bool { return m.Target == cover.Target }); i >= 0 {
			mounts[i] = cover
		} else {
			mounts = append(mounts, cover)
		}
	}
	return mounts
}

// covered refuses a plan with more covers, over folders and files, than a
// runtime takes in one start. A package manager can link every file it installs.
func (g *folderGap) covered(folders, files []string, next string) error {
	if len(folders)+len(files) <= maxHiddenFileCovers {
		return nil
	}
	if len(files) <= len(folders) {
		return ui.CommandFailed("co:op cannot cover every folder it cannot read",
			fmt.Sprintf("co:op cannot read %d folders, such as %s.", len(folders), ui.SafeInline(folders[0])),
			[2]string{"", "Make the folders readable."})
	}
	return ui.CommandFailed("co:op cannot cover every hard link",
		fmt.Sprintf("%d files, such as %s, have another hard link. It may be a hidden file in %s, which co:op cannot read.", len(files), ui.SafeInline(files[0]), ui.SafeInline(g.folders[0])),
		[2]string{"", next})
}

// below reports whether real, a resolved path in the project at root, is in
// one of the folders. A folder can be closed to listing and still open what is
// in it by name. The files themselves say which folder it is: a path can spell
// a folder in another letter case than the listing.
func (g *folderGap) below(root, real string) bool {
	if g == nil {
		return false
	}
	for dir := real; dir != root && dir != filepath.Dir(dir); {
		dir = filepath.Dir(dir)
		at, err := os.Stat(dir)
		if err != nil {
			continue
		}
		for _, folder := range g.folders {
			if info, err := os.Stat(filepath.Join(root, folder)); err == nil && os.SameFile(at, info) {
				return true
			}
		}
	}
	return false
}

// misses reports whether a volume names one of the folders in another way than
// the listing, such as in other letter case. rel is its path in the project.
func (g *folderGap) misses(root, rel string, at os.FileInfo) bool {
	if slices.Contains(g.folders, rel) {
		return false
	}
	return slices.ContainsFunc(g.folders, func(folder string) bool {
		info, err := os.Stat(filepath.Join(root, folder))
		return err == nil && os.SameFile(at, info)
	})
}

func outsideFolders(names, folders []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return covers(folders, name) })
}

var warnedSkipped sync.Map

// warnSkippedFiles names once per process what the boxes and services of the
// project at root go without.
func warnSkippedFiles(root string, folders, files []string) {
	if len(folders) == 0 {
		return
	}
	key := strings.Join(slices.Concat([]string{root}, folders, []string{""}, files), "\x00")
	if _, warned := warnedSkipped.LoadOrStore(key, true); warned {
		return
	}
	for _, folder := range folders {
		ui.Warn("Boxes and services run without %s. co:op cannot read this folder, and Git ignores it.", ui.SafeInline(folder))
	}
	if len(files) == 0 {
		return
	}
	ui.Warn("Files that boxes and services run without: %d. Each has another hard link, which may be a hidden file in a folder co:op cannot read.", len(files))
	for i, file := range files {
		if i == 5 {
			ui.Detail("And %d more.", len(files)-i)
			break
		}
		ui.Detail("%s", ui.SafeInline(file))
	}
	for _, holder := range linkHolders(context.Background(), root, files) {
		ui.Detail("%s", ui.SafeInline(holder.Folder)+fmt.Sprintf(" holds %d of them. ", holder.Files)+PrivateFolderFact)
	}
}

// PrivateFolderFact says how a box gets files that are left out for their hard links.
const PrivateFolderFact = "If box.private in .agent/project.yaml lists the folder, the box gets its own copy of it. Installing the packages in the box fills that copy."

// LinkHolder is an ignored folder and how many files a box lacks in it.
type LinkHolder struct {
	Folder string
	Files  int
}

// linkHolders finds the folders that box.private could list for files, the
// one with the most files first: the topmost ones Git ignores.
func linkHolders(ctx context.Context, root string, files []string) []LinkHolder {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	count := map[string]int{}
	for depth := 1; len(files) != 0; depth++ {
		at := func(file string) string {
			parts := strings.SplitN(file, "/", depth+1)
			if len(parts) <= depth {
				return "" // the file itself
			}
			return strings.Join(parts[:depth], "/")
		}
		folders := map[string]bool{}
		for _, file := range files {
			if folder := at(file); folder != "" {
				folders[folder] = true
			}
		}
		if len(folders) == 0 {
			break
		}
		ignored, err := forkspace.IgnoredFolders(ctx, root, sortedKeys(folders))
		if err != nil {
			break
		}
		var deeper []string
		for _, file := range files {
			if folder := at(file); ignored[folder] {
				count[folder]++
			} else if folder != "" {
				deeper = append(deeper, file)
			}
		}
		files = deeper
	}
	var holders []LinkHolder
	for _, folder := range slices.Sorted(maps.Keys(count)) {
		if paths := []string{folder}; project.NormalizePrivate(paths) == nil {
			holders = append(holders, LinkHolder{folder, count[folder]})
		}
	}
	slices.SortStableFunc(holders, func(a, b LinkHolder) int { return b.Files - a.Files })
	return holders[:min(len(holders), 3)]
}

// skippedSource is what one session does without. The watcher adds a folder
// that becomes unreadable later, while other goroutines read the set.
type skippedSource struct {
	mu       sync.Mutex
	folders  map[string]bool
	unlinked []string
	stranded map[string]strandedEntry // by the name Common has (source_names.go)
}

func (s *skippedSource) add(folder string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.folders == nil {
		s.folders = map[string]bool{}
	}
	s.folders[folder] = true
}

func (s *skippedSource) readable(folder string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.folders, folder)
}

// covers reports whether name is a skipped folder or below one.
func (s *skippedSource) covers(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for folder := range s.folders {
		if name == folder || strings.HasPrefix(name, folder+"/") {
			return true
		}
	}
	return false
}

// closed is the set of folders a scan goes without on one side.
func (e *sourceEdits) closed(side int) *skippedSource {
	if side == 1 {
		return &e.kept
	}
	return &e.skipped
}

// skipFolder lets a scan go on without a folder it may not read, by the same
// rule as the walk for a whole checkout. The project's rules decide for the
// private copy too. Nothing moves in or out of a folder closed on either side:
// a file whose folder does not open is neither saved nor counted as removed.
func (e *sourceEdits) skipFolder(side int, name string, err error) error {
	if e.closed(side).covers(name) {
		return nil
	}
	if _, err := skippedFolders(e.roots[0].Name(), map[string]error{name: err}); err != nil {
		return err
	}
	e.closed(side).add(name)
	return nil
}

// SkippedFiles lists the unreadable folders this session goes without, and
// the files it leaves out because one of those folders may hold their other
// name.
func (e *EditorCheckout) SkippedFiles() (folders, files []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return nil, nil
	}
	s := &e.g.draft.edits.skipped
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.folders), s.unlinked
}

// LinkHolders lists the ignored folders that hold most of files.
func (e *EditorCheckout) LinkHolders(ctx context.Context, files []string) []LinkHolder {
	return linkHolders(ctx, e.g.parent, files)
}
