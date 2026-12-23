package box

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// Claude Code on the host runs what a project's .claude/settings.json and settings.local.json
// name: hooks on a session start and on every tool call, a status line, credential helpers. It
// also starts the MCP servers .mcp.json lists once their names were approved. A box that could
// write those files, the hooks folder or a script a hook calls would run a command as the person
// the next time they opened Claude Code in the project, with nothing but a diff to show it. So the
// box reads these paths and never changes them, as with Git's own folder above. A change goes
// through the box's proposal folder and coop approve (hostfiles.go).
//
// .claude as a whole stays writable: it also holds worktrees, which are whole checkouts, and
// skills, which is often a link into .agent.

const (
	// maxHostFileBytes bounds a settings file a launch parses, a file a box is given a copy of and
	// a file a box may propose.
	maxHostFileBytes = 1 << 20
	// maxHostLinkHops bounds the links followed from one protected name to the file it opens.
	maxHostLinkHops = 8
	// hostFilesStaging is the folder in .claude where an approved file is written before it is
	// renamed into place. No box can write in it, so no box can reach a file on its way.
	hostFilesStaging = ".coop-publish"
	// maxProjectSpellingDepth bounds the folders looked up for an absolute path a command names.
	maxProjectSpellingDepth = 40
)

// claudeRules is the protection of the Claude Code paths of one project.
type claudeRules struct {
	// applies is false for a fork's checkout, which has no rules.
	applies bool
	// flags are the paths that exist, and reserved the ones that do not and must not be made.
	flags    map[string]uint32
	reserved map[string]uint32
	// unread are the commands in the settings that co:op could not read to the end.
	unread []string
	// git are the paths Git's settings on the host lead to inside the project, as protected, and
	// gitUnread what of those settings co:op could not read (hostfiles_git.go).
	git       []hostGitPath
	gitUnread []string
}

// hostFileTree answers questions about the names in a project's inventory, in the disk's own
// spelling: a Mac opens .Claude as .claude. Without an inventory it asks the disk for each name,
// which is how a review looks at the project: it has no census, and needs none for a few paths.
type hostFileTree struct {
	root      string
	inventory *filesystemInventory
	profile   fsfilter.Profile
	children  map[string]map[string]string
}

// child is the path of dir's entry that the disk opens as name, and whether it exists.
func (t *hostFileTree) child(dir, name string) (string, bool) {
	if t.inventory == nil {
		rel := path.Join(dir, name)
		_, err := os.Lstat(filepath.Join(t.root, filepath.FromSlash(rel)))
		return rel, err == nil
	}
	names, listed := t.children[dir]
	if !listed {
		names = map[string]string{}
		prefix := ""
		if dir != "." {
			prefix = dir + "/"
		}
		// The inventory is sorted, so a folder's subtree is one run of it.
		paths := t.inventory.paths
		for i := sort.SearchStrings(paths, prefix); i < len(paths) && strings.HasPrefix(paths[i], prefix); i++ {
			if rest := paths[i][len(prefix):]; rest != "" && paths[i] != "." && !strings.Contains(rest, "/") {
				names[fsfilter.NormalizeName(rest, t.profile)] = paths[i]
			}
		}
		t.children[dir] = names
	}
	if rel, exists := names[fsfilter.NormalizeName(name, t.profile)]; exists {
		return rel, true
	}
	return path.Join(dir, name), false
}

// mode is the type of the path rel, which exists.
func (t *hostFileTree) mode(rel string) os.FileMode {
	if t.inventory != nil {
		return t.inventory.objects[rel].mode
	}
	info, err := os.Lstat(filepath.Join(t.root, filepath.FromSlash(rel)))
	if err != nil {
		return os.ModeIrregular
	}
	return info.Mode()
}

// resolved is where a project path leads when the links in it are followed inside the project.
type resolved struct {
	// final is the path with no link in it. When missing is not empty, final is the last part
	// that exists and missing the names below it that do not.
	final   string
	missing []string
	// links are the links passed on the way, each of which the box must not repoint.
	links []string
	// ok is false when the path leaves the project or cannot be followed.
	ok bool
	// blocked is the regular file that stands where the path needs a folder, when that is why it
	// cannot be followed.
	blocked string
}

// resolve follows rel from the project's top folder, one name at a time, as the disk does: ".."
// is the folder above where the names before it led, which after a link is not the folder above
// the link. A link is followed only to a place inside the project.
func (t *hostFileTree) resolve(rel string) resolved {
	result := resolved{final: "."}
	pending := strings.Split(rel, "/")
	for hops := 0; len(pending) > 0; {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if result.final == "." {
				return result
			}
			result.final = path.Dir(result.final)
			continue
		}
		child, exists := t.child(result.final, name)
		if !exists {
			result.missing = append([]string{name}, pending...)
			result.ok = !slices.Contains(pending, "..")
			return result
		}
		mode := t.mode(child)
		switch {
		case mode&os.ModeSymlink != 0:
			result.links = append(result.links, child)
			if hops++; hops > maxHostLinkHops {
				return result
			}
			target, err := os.Readlink(filepath.Join(t.root, filepath.FromSlash(child)))
			if err != nil {
				return result
			}
			if filepath.IsAbs(target) {
				inside, err := filepath.Rel(t.root, target)
				if err != nil || !filepath.IsLocal(inside) {
					return result
				}
				result.final, target = ".", inside
			}
			pending = append(strings.Split(filepath.ToSlash(target), "/"), pending...)
		case mode.IsDir():
			result.final = child
		default:
			// Names that add nothing may follow a file; anything else needs a folder here.
			if slices.ContainsFunc(pending, func(name string) bool { return name != "" && name != "." }) {
				result.blocked = child
				return result
			}
			result.final = child
		}
	}
	result.ok = true
	return result
}

// subtree is dir and every path below it.
func (t *hostFileTree) subtree(dir string) []string {
	paths := t.inventory.paths
	out := []string{dir}
	for i := sort.SearchStrings(paths, dir+"/"); i < len(paths) && strings.HasPrefix(paths[i], dir+"/"); i++ {
		out = append(out, paths[i])
	}
	return out
}

// claudeHostFiles returns the protection of each Claude Code path in the project. A fork's
// checkout gets none: the person's Claude Code session runs in the project, and a fork's changes
// reach it only through the merge review.
//
// A protected name that is a link is read-only, and so is the file or folder it leads to when that
// is inside the project.
//
// The same rules hold what Git's settings on the host lead to inside the project (hostfiles_git.go).
// One census is asked more than once in a launch, and reading Git's settings can start Git, so the
// answer is kept with the census.
func claudeHostFiles(root string, inventory *filesystemInventory, profile fsfilter.Profile) claudeRules {
	if inventory.hostRules == nil {
		rules := readHostFileRules(root, inventory, profile)
		inventory.hostRules = &rules
	}
	return *inventory.hostRules
}

// readHostFileRules reads the rules claudeHostFiles returns.
func readHostFileRules(root string, inventory *filesystemInventory, profile fsfilter.Profile) claudeRules {
	if _, fork, err := forkspace.ResolveProjectBinding(root); err == nil && fork != nil {
		return claudeRules{}
	}
	t := &hostFileTree{root: root, inventory: inventory, profile: profile, children: map[string]map[string]string{}}
	rules := claudeRules{applies: true, flags: map[string]uint32{}, reserved: map[string]uint32{}}
	// reserve keeps the names below the last folder that exists from being made: the folders on
	// the way as folders only, and the last name with flag.
	reserve := func(at resolved, flag uint32) {
		name := at.final
		for i, part := range at.missing {
			name = path.Join(name, part)
			if i < len(at.missing)-1 {
				rules.reserved[name] = fsfilter.Folder
			} else if rules.reserved[name] != fsfilter.Folder {
				rules.reserved[name] = flag
			}
		}
	}
	// file protects the file rel names and returns where it is, or "" when it does not exist.
	file := func(rel string) string {
		at := t.resolve(rel)
		for _, link := range at.links {
			rules.flags[link] |= fsfilter.ReadOnly
		}
		switch {
		case !at.ok:
			return ""
		case len(at.missing) > 0:
			reserve(at, fsfilter.ReadOnly)
			return ""
		case at.final == "." || inventory.objects[at.final].mode.IsDir():
			return ""
		}
		rules.flags[at.final] |= fsfilter.ReadOnly
		return at.final
	}
	// folder freezes the folder rel names with everything in it. A link in it is followed once.
	folder := func(rel string) {
		at := t.resolve(rel)
		for _, link := range at.links {
			rules.flags[link] |= fsfilter.ReadOnly
		}
		switch {
		case !at.ok:
			return
		case len(at.missing) > 0:
			reserve(at, fsfilter.Frozen)
			return
		case at.final == ".":
			return
		case !inventory.objects[at.final].mode.IsDir():
			rules.flags[at.final] |= fsfilter.ReadOnly
			return
		}
		// Each file in the frozen folder is labelled too, so a hard link to it that already exists
		// elsewhere in the project is no way to write it.
		for _, name := range t.subtree(at.final) {
			rules.flags[name] |= fsfilter.Frozen
			if inventory.objects[name].mode&os.ModeSymlink != 0 {
				file(name)
			}
		}
	}

	// commands protects each project file that the commands in a Claude Code file name: a hook's
	// script, a helper, the program of an MCP server. at is where the file is, "" when it is not
	// there, and read the reader for the name Claude Code knows it by.
	commands := func(at string, read func([]byte) hostsurface.ClaudeCommands) {
		if at == "" {
			return
		}
		data, err := readSmallFile(root, at)
		if err != nil {
			rules.unread = append(rules.unread, at+" could not be read for the commands it runs")
			return
		}
		named := read(data)
		rules.unread = append(rules.unread, named.Unread...)
		for _, target := range named.Targets {
			if rel, inside := projectRelative(root, target); inside {
				file(rel)
			}
		}
	}
	finish := func() claudeRules {
		for name := range rules.flags {
			delete(rules.reserved, name)
		}
		return rules
	}

	named := readGitTargets(t)
	rules.gitUnread = named.unread
	for _, target := range named.targets {
		if gitFolderKind(target.Kind) {
			folder(target.Path)
			continue
		}
		file(target.Path)
		// A name Git cannot read a file from today, because it is a folder or because a file
		// stands where its path needs a folder: what is in the way stays where it is, or the box
		// would move it aside and put a file of its own under the name.
		switch at := t.resolve(target.Path); {
		case at.blocked != "":
			rules.flags[at.blocked] |= fsfilter.ReadOnly
		case at.ok && len(at.missing) == 0 && at.final != "." && inventory.objects[at.final].mode.IsDir():
			rules.flags[at.final] |= fsfilter.ReadOnly
		}
	}
	rules.git = named.resolve(t)

	commands(file(hostsurface.ClaudeMCPFile), hostsurface.ReadClaudeMCPCommands)
	claude := t.resolve(hostsurface.ClaudeDir)
	for _, link := range claude.links {
		rules.flags[link] |= fsfilter.ReadOnly
	}
	switch {
	case !claude.ok:
		return finish()
	case len(claude.missing) > 0 && len(claude.links) == 0:
		// The box may still make the folder, for its worktrees and skills, but only as a folder.
		rules.reserved[path.Join(claude.final, claude.missing[0])] = fsfilter.Folder
	case len(claude.missing) > 0:
		return finish() // a link to a folder that does not exist
	case !inventory.objects[claude.final].mode.IsDir():
		rules.flags[claude.final] |= fsfilter.ReadOnly
		return finish()
	}
	dir := path.Join(append([]string{claude.final}, claude.missing...)...)
	folder(path.Join(dir, hostsurface.ClaudeHooksDir))
	if len(claude.links) == 0 {
		folder(path.Join(dir, hostFilesStaging))
	}
	for _, name := range hostsurface.ClaudeSettingsFiles {
		commands(file(path.Join(dir, name)), hostsurface.ReadClaudeCommands)
	}
	return finish()
}

// reservedEntries is the reserved paths in path order.
func (r claudeRules) reservedEntries() []fsfilter.Entry {
	entries := make([]fsfilter.Entry, 0, len(r.reserved))
	for name, flag := range r.reserved {
		entries = append(entries, fsfilter.Entry{Path: name, Flags: flag})
	}
	slices.SortFunc(entries, func(a, b fsfilter.Entry) int { return strings.Compare(a.Path, b.Path) })
	return entries
}

// readSmallFile is the bytes of a project file that is a small regular file with no link in its
// path. It never waits on a FIFO a box left under the name.
func readSmallFile(root, rel string) ([]byte, error) {
	dir, err := safefile.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return safefile.ReadRegular(dir, filepath.FromSlash(rel), maxHostFileBytes)
}

// projectRelative is a path a command names as a path in the project repo, when it is in it. An
// absolute path may spell the project's folder through a link, as /tmp/app does for
// /private/tmp/app on a Mac: the folders above the named file are then compared by where they
// lead. Links inside the project are left in the result for the caller to follow.
func projectRelative(repo, target string) (string, bool) {
	if !filepath.IsAbs(target) {
		if target == "." || !filepath.IsLocal(filepath.FromSlash(target)) {
			return "", false
		}
		return target, true
	}
	target = filepath.Clean(target)
	if rel, err := filepath.Rel(repo, target); err == nil && filepath.IsLocal(rel) {
		if rel == "." {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return "", false
	}
	// The shortest folder above the file that leads to the project is the project as spelled.
	parts := strings.Split(strings.TrimPrefix(target, string(filepath.Separator)), string(filepath.Separator))
	if len(parts) > maxProjectSpellingDepth {
		return "", false
	}
	for i := 1; i < len(parts); i++ {
		above, err := filepath.EvalSymlinks(string(filepath.Separator) + filepath.Join(parts[:i]...))
		if err != nil {
			return "", false // a folder that does not exist leads nowhere
		}
		if above == real {
			if rel := filepath.Join(parts[i:]...); filepath.IsLocal(rel) {
				return filepath.ToSlash(rel), true
			}
			return "", false
		}
	}
	return "", false
}

// hostMetadata joins the two classifiers of paths the host runs things from: Git's own folder and
// Claude Code's settings and hooks.
func hostMetadata(root string, inventory *filesystemInventory, profile fsfilter.Profile) (map[string]uint32, []fsfilter.Entry) {
	flags, reserved := gitMetadata(inventory)
	claude := claudeHostFiles(root, inventory, profile)
	if flags == nil {
		flags = map[string]uint32{}
	}
	for rel, flag := range claude.flags {
		flags[rel] |= flag
	}
	reserved = append(reserved, claude.reservedEntries()...)
	slices.SortFunc(reserved, func(a, b fsfilter.Entry) int { return strings.Compare(a.Path, b.Path) })
	return flags, reserved
}
