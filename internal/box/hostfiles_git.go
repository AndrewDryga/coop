package box

import (
	"bytes"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// Git on the host reads every setting of a file an include names, and takes filters and hidden
// files from core.attributesFile and core.excludesFile. When such a path is inside the project
// (../.gitconfig as an include) a box that could write it would set core.fsmonitor or an alias
// and run a command as the person at their next Git command, exactly as with .git/config. The
// same holds for what a .git/hooks, .git/info or .git/config that is a link leads to. So a launch
// reads what the host's settings name, from the files as the host has them, and protects those
// paths with the rules of hostfiles_policy.go; a change goes through the same proposal folder.
//
// Read the main settings and config.worktree for discovered Git stores. Keep
// all include resolution inside the checkout, including conditional includes.
//
// The folders core.hooksPath names are considered separately. A tracked one (.githooks from coop init)
// stays writable source: the card filesystem-enforcement.md has what freezing it cost. One Git
// tracks nothing in (.husky/_ from Husky) is frozen and the box gets a copy of it (hookfolder.go).

const (
	// maxGitIncludeDepth is how many includes deep a settings file is read, and
	// maxGitIncludeFiles how many settings files in all.
	maxGitIncludeDepth = 4
	maxGitIncludeFiles = 16
	// maxGitHookLinks bounds the links looked at in one hooks folder.
	maxGitHookLinks = 64
)

// hostGitPath is one path Git's settings name, and what Git does with it (hostsurface.Git*).
type hostGitPath struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	// The top-level repository has the empty origin. A module or
	// worktree using the same file must be counted independently.
	Origin string `json:"origin,omitempty"`
}

// gitFolderKind reports whether a path of this kind is a folder protected with all it holds.
func gitFolderKind(kind string) bool {
	return kind == hostsurface.GitHooksFolder || kind == hostsurface.GitInfoFolder
}

// gitTargets is what Git's settings name inside a project, as they spell it: no link is followed.
type gitTargets struct {
	linkedConfig []byte // only for the host history check, never mounted or saved
	targets      []hostGitPath
	hooks        []string // candidates for a private generated copy, never an approval target
	// unread says what of the settings could not be read; what that part names is not protected.
	unread []string
}

// gitSettingsWords are the names of the settings read here. Git spells a setting's name out in
// the file, so a file with none of these words names nothing, and Git is not started for it.
var gitSettingsWords = [][]byte{[]byte("hookspath"), []byte("attributesfile"), []byte("excludesfile")}

func mayNameGitInputs(data []byte) bool {
	lower := bytes.ToLower(data)
	// Include and includeIf are sections. A remote URL or a
	// core.worktree such as ../includes/lib is common in modules.
	for section := range bytes.SplitSeq(lower, []byte("[")) {
		if bytes.HasPrefix(bytes.TrimSpace(section), []byte("include")) {
			return true
		}
	}
	return slices.ContainsFunc(gitSettingsWords, func(word []byte) bool { return bytes.Contains(lower, word) })
}

// gitPathInside is the project path a setting's value names, read from the folder base as Git
// does, and whether it can be inside the project. A relative value is joined to base as it is
// written: Git hands the joined path to the disk, where ".." after a link is the folder above
// the link's target, so only hostFileTree.resolve can say where it leads.
func gitPathInside(root, value, base string) (string, bool) {
	switch {
	case value == "":
		return "", false
	case strings.HasPrefix(value, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		value = home + value[1:]
	case strings.HasPrefix(value, "~"), strings.HasPrefix(value, "%(prefix)"):
		return "", false // another person's home, or Git's own install folder
	}
	if filepath.IsAbs(value) {
		return projectRelative(root, value)
	}
	return base + "/" + filepath.ToSlash(value), true
}

// Git can reach an in-project file through the directory itself or a
// single entry. Look up the hooks Git calls, leaving README and sample
// links alone. See https://git-scm.com/docs/githooks.
var gitHookNames = strings.Fields(`
	applypatch-msg pre-applypatch post-applypatch pre-commit pre-merge-commit
	prepare-commit-msg commit-msg post-commit pre-rebase post-checkout post-merge
	pre-push pre-receive update proc-receive post-receive post-update
	reference-transaction receive-report push-to-checkout pre-auto-gc post-rewrite
	sendemail-validate fsmonitor-watchman p4-changelist p4-prepare-changelist
	p4-post-changelist p4-pre-submit post-index-change`)

func gitInputNames(kind string) []string {
	if kind == hostsurface.GitHooksFolder {
		return gitHookNames
	}
	return []string{"attributes", "exclude", "sparse-checkout", "grafts"}
}

type gitSettingsInput struct {
	origin     string
	path       string
	depth      int
	moduleRoot bool
}

func (t *hostFileTree) linkedGitInputs(git string, record func(string, string, string), unread func(string)) []gitSettingsInput {
	var settings, common []gitSettingsInput
	worktree := func(dir, origin string) {
		if rel, ok := t.child(dir, "config.worktree"); ok {
			if t.mode(rel)&os.ModeSymlink != 0 {
				record(rel, hostsurface.GitSettingsFile, origin)
			}
			if origin != "" {
				settings = append(settings, gitSettingsInput{origin: origin, path: rel})
			}
		}
	}
	link := func(dir, name, kind, origin string) {
		if rel, ok := t.child(dir, name); ok && t.mode(rel)&os.ModeSymlink != 0 {
			record(rel, kind, origin)
		}
	}
	folder := func(dir, name, kind, file, origin string) {
		rel, ok := t.child(dir, name)
		if !ok {
			return
		}
		if t.mode(rel)&os.ModeSymlink != 0 {
			record(rel, kind, origin)
			at := t.resolve(rel)
			if !at.ok || len(at.missing) > 0 || at.final == "." {
				return
			}
			rel = at.final
		}
		// Always bind the known names to their Git purpose, even if
		// sample links exhaust the supplementary link budget in resolve.
		if t.mode(rel).IsDir() {
			for _, n := range gitInputNames(kind) {
				link(rel, n, file, origin)
			}
		}
	}
	link(git, "config", hostsurface.GitSettingsFile, "")
	stores := []string{git}
	left := fsfilter.MaxPaths
	for len(stores) > 0 {
		dir := stores[0]
		stores = stores[1:]
		origin := ""
		if dir != git {
			origin = dir
			// Count the module's common settings separately from
			// config.worktree, even when they share an include.
			if cfg, ok := t.child(dir, "config"); ok {
				if t.mode(cfg)&os.ModeSymlink != 0 {
					record(cfg, hostsurface.GitSettingsFile, cfg)
				}
				common = append(common, gitSettingsInput{origin: cfg, path: cfg, moduleRoot: true})
			}
		}
		worktree(dir, origin)
		folder(dir, "hooks", hostsurface.GitHooksFolder, hostsurface.GitHookFile, origin)
		folder(dir, "info", hostsurface.GitInfoFolder, hostsurface.GitAttributesFile, origin)

		groups := []string{path.Join(dir, "modules")}
		for _, wt := range t.gitChildren(path.Join(dir, "worktrees"), &left) {
			if t.mode(wt).IsDir() {
				worktree(wt, wt)
				groups = append(groups, path.Join(wt, "modules"))
			}
		}
		// A module name can have several components. Never enumerate
		// objects or refs in an initialized module.
		for len(groups) > 0 {
			group := groups[0]
			groups = groups[1:]
			for _, sub := range t.gitChildren(group, &left) {
				if !t.mode(sub).IsDir() {
					continue
				}
				if t.mode(sub+"/objects").IsDir() && t.mode(sub+"/refs").IsDir() {
					stores = append(stores, sub)
				} else {
					groups = append(groups, sub)
				}
			}
		}
	}
	if left < 0 {
		unread("could not list all linked worktree and submodule settings")
	}
	return append(settings, common...)
}

// Bound discovery separately from the number of editable proposals. An
// incomplete directory has no reliable first entry on a different disk.
func (t *hostFileTree) gitChildren(dir string, left *int) []string {
	if *left < 0 || !t.mode(dir).IsDir() {
		return nil
	}
	names, ok := t.boundedNames(dir, *left)
	if !ok {
		*left = -1
		return nil
	}
	*left -= len(names)
	return names
}

// readGitTargets reads what the host's Git settings name inside the project of t. A project whose
// .git is not a real folder has none: its Git folder is somewhere a box does not reach.
func readGitTargets(t *hostFileTree) gitTargets {
	var out gitTargets
	git, exists := t.child(".", ".git")
	if !exists || !t.mode(git).IsDir() {
		return out
	}
	seen := map[hostGitPath]bool{}
	add := func(rel, kind, origin string) {
		if target := (hostGitPath{Path: rel, Kind: kind, Origin: origin}); rel != "." && !seen[target] {
			seen[target] = true
			out.targets = append(out.targets, target)
		}
	}
	unread := func(row string) {
		if !slices.Contains(out.unread, row) {
			out.unread = append(out.unread, row)
		}
	}
	stores := t.linkedGitInputs(git, add, unread)
	// Ordinary modules have a config even when they name no host files.
	// Bound the additional reads independently of the include graph.
	moduleBytes := maxGitIncludeFiles * maxHostFileBytes
	// config.worktree counts once extensions.worktreeConfig is set, and Git then follows its
	// includes too. It is read whether or not the extension is set: the file is the box's to
	// neither make nor change, so reading it costs nothing and misses nothing.
	queue := []gitSettingsInput{{path: git + "/config"}, {path: git + "/config.worktree"}}
	// A file is read once for each name it is reached by: a relative include in it starts from
	// the folder of that name, so two names give two sets of targets.
	read := map[[3]string]bool{}
	for len(queue) > 0 || len(stores) > 0 {
		// Finish the main repository's include graph first. Extra
		// worktrees cannot displace any settings it already protects.
		if len(queue) == 0 {
			queue = append(queue, stores[0])
			stores = stores[1:]
		}
		next := queue[0]
		queue = queue[1:]
		at := t.resolve(next.path)
		shown := path.Clean(next.path)
		use := [3]string{next.origin, next.path, at.final}
		switch {
		case !at.ok && at.blocked == "" && !filepath.IsLocal(filepath.FromSlash(shown)):
			continue // outside the project by its name alone: not the box's to write
		case !at.ok:
			unread(shown + " leads out of the project or cannot be followed")
			continue
		case len(at.missing) > 0:
			continue // not there, so it sets nothing; the name is reserved
		case !t.mode(at.final).IsRegular():
			unread(shown + " is not a regular file")
			continue
		case read[use]:
			continue
		}
		data, err := readSmallFile(t.root, at.final)
		interesting := mayNameGitInputs(data)
		if next.moduleRoot {
			moduleBytes -= len(data)
			if moduleBytes < 0 {
				unread("the module settings are too large; " + shown + " and the rest were not checked")
				return out
			}
			if err == nil && !interesting {
				continue
			}
		}
		if len(read) >= maxGitIncludeFiles {
			unread("more than 16 settings files are included; " + shown + " and the rest were not read")
			return out
		}
		read[use] = true
		if err != nil {
			unread(shown + " could not be read")
			continue
		}
		if next.path == git+"/config" && len(at.links) > 0 {
			out.linkedConfig = data
		}
		if !interesting {
			continue
		}
		values, err := listGitConfigBytes("", data)
		if err != nil {
			unread(shown + " is not a settings file Git can list")
			continue
		}
		// Hooks paths refer to the worktree even in an included file. Keep all
		// branches' candidates, but bound the number of history checks per launch.
		// An include is relative to its including name. In contrast,
		// a relative hook or attributes path belongs to its own worktree,
		// which need not even be mounted under the current checkout.
		ownPath := func(value string) (string, bool) {
			if next.origin != "" && !filepath.IsAbs(value) && !strings.HasPrefix(value, "~/") {
				return "", false
			}
			return gitPathInside(t.root, value, ".")
		}
		// Generated copies are classified against the current index. The
		// parent's index cannot tell us whether a child's hooks are tracked.
		hooks := values["core.hookspath"]
		if next.origin != "" {
			hooks = nil
		}
		for _, value := range hooks {
			rel, inside := ownPath(value)
			if !inside || slices.Contains(out.hooks, rel) {
				continue
			}
			if len(out.hooks) >= maxGitIncludeFiles {
				unread("more than 16 distinct hook folders are configured. Additional folders were not checked")
				break
			}
			out.hooks = append(out.hooks, rel)
		}
		for _, key := range []string{"core.attributesfile", "core.excludesfile"} {
			for _, value := range values[key] {
				if rel, inside := ownPath(value); inside {
					add(rel, hostsurface.GitAttributesFile, next.origin)
				}
			}
		}
		// Every condition counts as met: which branch is checked out or where the folder is can
		// change after the launch.
		for _, key := range slices.Sorted(mapKeys(values)) {
			if key != "include.path" && !(strings.HasPrefix(key, "includeif.") && strings.HasSuffix(key, ".path")) {
				continue
			}
			for _, value := range values[key] {
				// Git reads a relative include from the folder of the file that names it: the
				// name as written, up to its last part.
				base := "."
				if cut := strings.LastIndexByte(next.path, '/'); cut >= 0 {
					base = next.path[:cut]
				}
				rel, inside := gitPathInside(t.root, value, base)
				if !inside {
					continue
				}
				add(rel, hostsurface.GitSettingsFile, next.origin)
				if next.depth >= maxGitIncludeDepth {
					unread(path.Clean(rel) + " is included more than 4 files deep and was not read")
					continue
				}
				queue = append(queue, gitSettingsInput{origin: next.origin, path: rel, depth: next.depth + 1})
			}
		}
	}
	return out
}

func (t *hostFileTree) boundedNames(dir string, maxEntries int) ([]string, bool) {
	if t.inventory == nil {
		root, err := os.OpenRoot(t.root)
		if err != nil {
			return nil, false
		}
		defer root.Close()
		folder, err := root.OpenFile(filepath.FromSlash(dir), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return nil, false
		}
		defer folder.Close()
		names, err := folder.Readdirnames(maxEntries + 1)
		if len(names) > maxEntries || err != nil && err != io.EOF {
			return nil, false
		}
		for i, name := range names {
			names[i] = path.Join(dir, name)
		}
		slices.Sort(names)
		return names, true
	}
	t.child(dir, ".") // lists the folder
	if len(t.children[dir]) > maxEntries {
		return nil, false
	}
	names := make([]string, 0, len(t.children[dir]))
	for _, rel := range t.children[dir] {
		names = append(names, rel)
	}
	slices.Sort(names)
	return names, true
}

// resolve is the targets as a launch protects them: each where it leads inside the project, a
// folder that is in fact a file as that file, and what a link in such a folder leads to as a file.
// A target that leaves the project is left out.
func (g gitTargets) resolve(t *hostFileTree) []hostGitPath {
	var out []hostGitPath
	seen := map[hostGitPath]bool{}
	add := func(rel, kind, origin string) {
		if target := (hostGitPath{Path: rel, Kind: kind, Origin: origin}); rel != "." && !seen[target] {
			seen[target] = true
			out = append(out, target)
		}
	}
	fileKind := map[string]string{hostsurface.GitHooksFolder: hostsurface.GitHookFile, hostsurface.GitInfoFolder: hostsurface.GitAttributesFile}
	for _, target := range g.targets {
		at := t.resolve(target.Path)
		if !at.ok {
			continue
		}
		final := path.Join(append([]string{at.final}, at.missing...)...)
		switch {
		case !gitFolderKind(target.Kind):
			// A name that is a folder today is protected as it stands and takes no proposal.
			if len(at.missing) > 0 || !t.mode(final).IsDir() {
				add(final, target.Kind, target.Origin)
			}
		case len(at.missing) > 0:
			add(final, target.Kind, target.Origin)
		case !t.mode(final).IsDir():
			add(final, fileKind[target.Kind], target.Origin)
		default:
			add(final, target.Kind, target.Origin)
			links := 0
			children, _ := t.boundedNames(final, maxHookFolderEntries)
			for _, name := range children {
				if t.mode(name)&os.ModeSymlink == 0 {
					continue
				}
				if links++; links > maxGitHookLinks {
					break
				}
				if to := t.resolve(name); to.ok && len(to.missing) == 0 && t.mode(to.final).IsRegular() {
					add(to.final, fileKind[target.Kind], target.Origin)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b hostGitPath) int {
		return strings.Compare(a.Path+"\x00"+a.Kind+"\x00"+a.Origin, b.Path+"\x00"+b.Kind+"\x00"+b.Origin)
	})
	return out
}

// gitPathKind is what Git does with the project path rel according to paths: the kind of the file
// itself, or of the folder that holds it. Like every check of a protected name it compares the
// spellings a Mac's disk opens as one file.
func gitPathKind(paths []hostGitPath, rel string) (string, bool) {
	named, ok := gitPathNamed(paths, rel)
	return named.Kind, ok
}

// gitUses compares the inventory's disk spelling with the spelling Git
// asked for, under this checkout's naming rules. With no file selected
// admission checks the whole set. During review unrelated changes can pass.
func gitUses(paths []hostGitPath, profile fsfilter.Profile, file string) map[hostGitPath]struct{} {
	var uses map[hostGitPath]struct{}
	file = fsfilter.NormalizeName(file, profile)
	for _, target := range paths {
		target.Path = fsfilter.NormalizeName(target.Path, profile)
		target.Origin = fsfilter.NormalizeName(target.Origin, profile)
		if file != "" && file != target.Path && !(gitFolderKind(target.Kind) && strings.HasPrefix(file, target.Path+"/")) {
			continue
		}
		if uses == nil {
			uses = make(map[hostGitPath]struct{})
		}
		uses[target] = struct{}{}
	}
	return uses
}

// gitPathNamed is the entry of paths that gitPathKind judges rel by.
func gitPathNamed(paths []hostGitPath, rel string) (hostGitPath, bool) {
	key := hostsurface.Key(rel)
	for _, named := range paths {
		if !gitFolderKind(named.Kind) && hostsurface.Key(named.Path) == key {
			return named, true
		}
	}
	for _, named := range paths {
		if gitFolderKind(named.Kind) && strings.HasPrefix(key, hostsurface.Key(named.Path)+"/") {
			return named, true
		}
	}
	return hostGitPath{}, false
}

// gitPathSpelledAsHost reports whether a proposal for rel, judged by named, is written under the
// name the host has. gitPathNamed compares folded names, which on a Mac's disk are one file. On a
// disk that tells Tools from tools a proposal under Tools/Hooks would be published as an
// ordinary new file beside the folder Git runs. So the part of rel that stands for named is
// named itself, or a second spelling the host's disk opens as the same file.
func gitPathSpelledAsHost(root *os.File, named hostGitPath, rel string) bool {
	parts := strings.Split(rel, "/")
	count := strings.Count(named.Path, "/") + 1
	if len(parts) < count {
		return false
	}
	spelled := strings.Join(parts[:count], "/")
	if spelled == named.Path {
		return true
	}
	var host, proposed unix.Stat_t
	return unix.Fstatat(int(root.Fd()), named.Path, &host, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		unix.Fstatat(int(root.Fd()), spelled, &proposed, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		host.Dev == proposed.Dev && host.Ino == proposed.Ino
}

// currentGitPaths is what the host's Git settings name in repo now, read from the disk. A review
// asks it before a proposal for such a path is shown or applied: the settings may have changed
// since the box that proposes started.
func currentGitPaths(repo string) []hostGitPath {
	t := &hostFileTree{root: repo, children: map[string]map[string]string{}}
	return readGitTargets(t).resolve(t)
}
