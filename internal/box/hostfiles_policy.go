package box

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// Claude Code on the host runs what a project's .claude/settings.json and settings.local.json
// name: hooks on a session start and on every tool call, a status line, credential helpers. It
// also starts the MCP servers .mcp.json lists once their names were approved. Codex on the host
// does the same from .codex/config.toml and .codex/hooks.json once the project is trusted, and
// its .codex/rules folder chooses the commands it runs without asking. A box that could
// write those files, the hooks folder or a script a hook calls would run a command as the person
// the next time they opened Claude Code or Codex in the project, with nothing but a diff to show it. So the
// box reads these paths and never changes them, as with Git's own folder above. A change goes
// through the box's proposal folder and coop approve (hostfiles.go).
//
// .claude and .codex as a whole stay writable: they also hold worktrees, which are whole
// checkouts, agents, and skills, which is often a link into .agent.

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
	// unread are the commands in the Claude Code settings that co:op could not read to the end,
	// and codexUnread those in the Codex settings.
	unread      []string
	codexUnread []string
	// git are the paths Git's settings on the host lead to inside the project, as protected, and
	// gitUnread what of those settings co:op could not read (hostfiles_git.go).
	git       []hostGitPath
	gitUnread []string
	// Generated hooks and the app's brief have no approval path. Keep them
	// separate from flags, which the box uses for host file proposals.
	hooks        []string
	privateFlags map[string]uint32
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

// paths is the inventory's paths in the order of their text, in which everything below a folder
// is one run that a search finds. The inventory's own order is a walk's: a folder's files come
// right after it, before a sibling such as hooks.json or hooks-old, which as text sorts between
// hooks and hooks/x.
func (t *hostFileTree) paths() []string {
	if t.inventory.sorted == nil {
		t.inventory.sorted = slices.Clone(t.inventory.paths)
		slices.Sort(t.inventory.sorted)
	}
	return t.inventory.sorted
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
		paths := t.paths()
		for i := sort.SearchStrings(paths, prefix); i < len(paths) && strings.HasPrefix(paths[i], prefix); i++ {
			rest := paths[i][len(prefix):]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				// Skip the contiguous descendants, starting at the first slash.
				subtree := paths[i][:len(prefix)+slash+1]
				tail := paths[i+1:]
				i += sort.Search(len(tail), func(j int) bool { return !strings.HasPrefix(tail[j], subtree) })
				continue
			}
			if rest != "" && paths[i] != "." {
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

// checkoutSuffix preserves ".." for resolve to interpret after each link.
func checkoutSuffix(root, target string) (string, bool) {
	root = strings.TrimSuffix(root, "/")
	if target == root {
		return ".", true
	}
	tail, inside := strings.CutPrefix(target, root+"/")
	return strings.TrimLeft(tail, "/"), inside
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
				// Rel and Clean would collapse ".." before following a
				// preceding link. Keep the suffix for the component walk.
				inside, ok := checkoutSuffix(t.root, target)
				if !ok {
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
	paths := t.paths()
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
		t := &hostFileTree{root: root, inventory: inventory, profile: profile, children: map[string]map[string]string{}}
		rules := readHostFileRules(t)
		// The desktop also writes a brief in a fork, independently of whether
		// that checkout has Claude or Git settings to protect.
		rules.protectBrief(t)
		rules.gitMetadata(t)
		inventory.hostRules = &rules
	}
	return *inventory.hostRules
}

// A folder rule must never relax an existing reservation on the same
// name. Several settings files and the desktop can name the same path.
func (r *claudeRules) reserveName(name string, flag uint32) {
	prev := r.reserved[name]
	if prev == 0 || prev == fsfilter.Folder || flag == fsfilter.Frozen {
		r.reserved[name] = flag
	}
}

// The desktop refreshes these files between messages, including in a warm
// session. Protect the live directory, never a startup snapshot. The desktop
// refuses symlinked parents, so never freeze a link's destination as a brief.
const desktopBrief = ".agent/tmp/app"

func (r *claudeRules) protectBrief(t *hostFileTree) {
	if r.privateFlags == nil {
		r.privateFlags = map[string]uint32{}
	}
	if r.reserved == nil {
		r.reserved = map[string]uint32{}
	}
	dir := "."
	missing := false
	for _, part := range strings.Split(desktopBrief, "/") {
		name, exists := t.child(dir, part)
		if missing || !exists {
			missing = true
			flag := fsfilter.Folder
			if part == "app" {
				flag = fsfilter.Frozen
			}
			r.reserveName(name, flag)
		} else if !t.mode(name).IsDir() {
			r.privateFlags[name] = fsfilter.ReadOnly
			return
		}
		dir = name
	}
	if !missing {
		for _, name := range t.subtree(dir) {
			r.privateFlags[name] = fsfilter.Frozen
		}
	}
}

// reserve keeps the names below the last folder that exists from being made: the folders on
// the way as folders only, and the last name with flag.
func (rules *claudeRules) reserve(at resolved, flag uint32) {
	name := at.final
	for i, part := range at.missing {
		name = path.Join(name, part)
		if i < len(at.missing)-1 {
			rules.reserveName(name, fsfilter.Folder)
		} else {
			rules.reserveName(name, flag)
		}
	}
}

// A kept service sees the same name before and after a host branch
// switch. Existing ancestors need the rule that reserve gives missing
// ones. They are directories, never host-file proposals.
func (rules *claudeRules) protectParents(at resolved) {
	if !at.ok {
		return
	}
	dir := at.final
	if len(at.missing) == 0 {
		dir = path.Dir(dir)
	}
	for ; dir != "."; dir = path.Dir(dir) {
		if rules.privateFlags[dir] == 0 {
			rules.privateFlags[dir] = fsfilter.Folder
		}
	}
}

// readHostFileRules reads the rules claudeHostFiles returns.
func readHostFileRules(t *hostFileTree) claudeRules {
	// A session runs against its own pinned store. The host's activation
	// rules still govern every write back through the relay and review.
	if t.inventory != nil {
		if g := t.inventory.gateCheckout; g != nil && g.worker != nil && g.worker.session != nil && g.dir == t.root {
			return claudeRules{}
		}
	}
	root := t.root
	if _, fork, err := forkspace.ResolveProjectBinding(root); err == nil && fork != nil {
		return claudeRules{}
	}
	return activationRules(t, readGitTargets(t), nil)
}

// A fork's runtime has no host-file proposal folder. When a controller
// is about to update the fork, examine its startup files as ordinary files.
func activationRules(t *hostFileTree, named gitTargets, reviewed *activationInputs) claudeRules {
	root, inventory := t.root, t.inventory
	rules := claudeRules{applies: true, flags: map[string]uint32{}, reserved: map[string]uint32{}, privateFlags: map[string]uint32{}}
	// file protects the file rel names and returns where it is, or "" when it does not exist.
	file := func(rel string) string {
		at := t.resolve(rel)
		rules.protectParents(at)
		for _, link := range at.links {
			rules.flags[link] |= fsfilter.ReadOnly
		}
		switch {
		case !at.ok:
			return ""
		case len(at.missing) > 0:
			rules.reserve(at, fsfilter.ReadOnly)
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
		rules.protectParents(at)
		for _, link := range at.links {
			rules.flags[link] |= fsfilter.ReadOnly
		}
		switch {
		case !at.ok:
			return
		case len(at.missing) > 0:
			rules.reserve(at, fsfilter.Frozen)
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

	// commands protects each project file that the commands in a Claude Code or Codex file name:
	// a hook's script, a helper, the program of an MCP server. at is where the file is, "" when it
	// is not there, read the reader for the name the tool knows it by, and unread the list that
	// gets what could not be read.
	commands := func(scope, setting, at string, unread *[]string) {
		if at == "" {
			return
		}
		data, err := reviewed.read(root, at)
		if err != nil {
			*unread = append(*unread, at+" could not be read for the commands it runs")
			return
		}
		named, _ := hostsurface.FileCommandsIn(setting, data, scope)
		if named.Unparsed {
			*unread = append(*unread, at+" could not be parsed, so the commands in it are not known")
		}
		// A tool a package runner fetches names no file to protect, so nothing is said about it.
		*unread = append(*unread, named.Notes(func(rel string) bool {
			at := t.resolve(rel)
			return at.ok && len(at.missing) == 0 && at.final != "." && !inventory.objects[at.final].mode.IsDir()
		})...)
		for _, target := range named.Targets {
			if rel, inside := projectRelative(root, target); inside {
				file(rel)
				if reviewed != nil {
					reviewed.add(at, rel, t.resolve(rel))
				}
			}
		}
	}
	// settingsFolder protects the name of a tool's settings folder at the project's top: .claude,
	// .codex. dir is where its files are, linked whether a link led there, and ok false when
	// nothing below the name can be protected. The folder itself stays writable.
	settingsFolder := func(name string) (dir string, linked, ok bool) {
		at := t.resolve(name)
		for _, link := range at.links {
			rules.flags[link] |= fsfilter.ReadOnly
		}
		switch {
		case !at.ok:
			return "", false, false
		case len(at.missing) > 0 && len(at.links) == 0:
			// The box may still make the folder, for its worktrees and skills, but only as a folder.
			rules.reserveName(path.Join(at.final, at.missing[0]), fsfilter.Folder)
		case len(at.missing) > 0:
			return "", false, false // a link to a folder that does not exist
		case !inventory.objects[at.final].mode.IsDir():
			rules.flags[at.final] |= fsfilter.ReadOnly
			return "", false, false
		}
		return path.Join(append([]string{at.final}, at.missing...)...), len(at.links) > 0, true
	}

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
	// Only mount planning needs Git history to distinguish generated
	// hooks from tracked ones. Source sync and review protect both.
	if reviewed == nil {
		rules.hooks = generatedHookFolders(t, named, &rules.gitUnread)
		for _, dir := range rules.hooks {
			// Label each object so a hard link cannot bypass the freeze.
			for _, name := range t.subtree(dir) {
				rules.privateFlags[name] = fsfilter.Frozen
			}
		}
	}

	// Existing settings can start a helper even if the update changes only
	// that helper. Collect scopes from the same inventory, including links.
	scopes := []string{"."}
	if reviewed != nil {
		for _, rel := range inventory.paths {
			base := path.Base(rel)
			if base == "" || base[0] != '.' && base[0] < utf8.RuneSelf {
				continue
			}
			switch hostsurface.Key(base) {
			case hostsurface.ClaudeDir, hostsurface.CodexDir, hostsurface.ClaudeMCPFile:
				if len(scopes) > 3*maxSettingsScopes {
					reviewed.err = errSettingsBudget
					return rules
				}
				scopes = append(scopes, path.Dir(rel))
			}
		}
		slices.Sort(scopes)
	}
	for _, scope := range slices.Compact(scopes) {
		if reviewed != nil && reviewed.err != nil {
			break
		}
		commands(scope, hostsurface.ClaudeMCPFile, file(path.Join(scope, hostsurface.ClaudeMCPFile)), &rules.unread)
		if dir, linked, ok := settingsFolder(path.Join(scope, hostsurface.ClaudeDir)); ok {
			folder(path.Join(dir, hostsurface.ClaudeHooksDir))
			if !linked {
				folder(path.Join(dir, hostFilesStaging))
			}
			for _, name := range hostsurface.ClaudeSettingsFiles {
				commands(scope, path.Join(hostsurface.ClaudeDir, name), file(path.Join(dir, name)), &rules.unread)
			}
		}
		// Codex: its settings file, its hooks file, the folder of hook scripts and the rules that let
		// a command run unasked. Skills and agents in the same folder stay the box's to write.
		if dir, _, ok := settingsFolder(path.Join(scope, hostsurface.CodexDir)); ok {
			folder(path.Join(dir, hostsurface.CodexHooksDir))
			folder(path.Join(dir, hostsurface.CodexRulesDir))
			commands(scope, path.Join(hostsurface.CodexDir, hostsurface.CodexConfigFile), file(path.Join(dir, hostsurface.CodexConfigFile)), &rules.codexUnread)
			commands(scope, path.Join(hostsurface.CodexDir, hostsurface.CodexHooksFile), file(path.Join(dir, hostsurface.CodexHooksFile)), &rules.codexUnread)
		}
	}
	for name := range rules.flags {
		delete(rules.reserved, name)
	}
	return rules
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
	if rel, inside := checkoutSuffix(repo, target); inside {
		return rel, rel != "." && filepath.IsLocal(rel)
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
		above, err := filepath.EvalSymlinks("/" + strings.Join(parts[:i], "/"))
		if err != nil {
			return "", false // a folder that does not exist leads nowhere
		}
		if above == real {
			if rel := strings.TrimLeft(strings.Join(parts[i:], "/"), "/"); rel != "." && filepath.IsLocal(rel) {
				return filepath.ToSlash(rel), true
			}
			return "", false
		}
	}
	return "", false
}

// hostMetadata joins the classifiers of paths the host runs things from: Git's own folder, Claude
// Code's settings and hooks, and the hooks folders Git tracks nothing in.
func hostMetadata(root string, inventory *filesystemInventory, profile fsfilter.Profile) map[string]uint32 {
	flags := map[string]uint32{}
	claude := claudeHostFiles(root, inventory, profile)
	for rel, flag := range claude.flags {
		flags[rel] |= flag
	}
	for rel, flag := range claude.privateFlags {
		flags[rel] |= flag
	}
	return flags
}
