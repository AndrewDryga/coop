package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/safefile"
)

func ignoredProfile(repo string) fsfilter.Profile {
	return fsfilter.Profile{Fold: foldsCase(filepath.Join(repo, ".git")), Normalize: runtime.GOOS == "darwin"}
}

// Capture once per inventory. In particular a box editing an ignore file or
// staging an ignored name cannot change the rules already loaded by its guard.
func ignoredHidden(root string, inventory *filesystemInventory, profile fsfilter.Profile, shared []string, taskViews ...string) (ignoreMachine, error) {
	var empty ignoreMachine
	git := filepath.Join(root, ".git")
	info, err := os.Lstat(git)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return empty, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var linked []byte
	if cfg, e := os.Lstat(filepath.Join(git, "config")); e == nil && cfg.Mode()&os.ModeSymlink != 0 {
		linked = readGitTargets(&hostFileTree{root: root, children: map[string]map[string]string{}}).linkedConfig
	}
	tracked, exclude, err := forkspace.IgnoreInputs(ctx, root, linked)
	if err != nil {
		return empty, fmt.Errorf("cannot check Git-ignored hidden files: %w", err)
	}
	gitlinks := map[string]bool{}
	for _, name := range tracked {
		if dir, link := strings.CutSuffix(name, "/"); link {
			gitlinks[fsfilter.NormalizeName(dir, profile)] = true
		}
	}
	var rules []ignoreRule
	budget := 4 << 20
	add := func(file, base string, data []byte) error {
		budget -= len(base)
		if len(data) > budget {
			line := 1 + bytes.Count(data[:max(0, budget)], []byte{'\n'})
			return fmt.Errorf("%s:%d: the Git ignore files exceed the filesystem policy budget", file, line)
		}
		budget -= len(data)
		lines, err := ignoreLines(file, base, string(data), profile)
		if err != nil {
			return err
		}
		if len(rules)+len(lines) > 10000 {
			return fmt.Errorf("%s:%d: too many Git ignore patterns", file, lines[10000-len(rules)].line)
		}
		rules = append(rules, lines...)
		return nil
	}
	if global := forkspace.GlobalGitignorePath(); filepath.IsAbs(global) {
		if st, err := os.Stat(global); err == nil && st.Mode().IsRegular() {
			file, err := os.Open(global)
			if err != nil {
				return empty, err
			}
			data, ok := readBounded(file, 1<<20)
			file.Close()
			if !ok {
				return empty, errors.New("cannot read global Git ignore rules")
			}
			if err := add(global, ".", data); err != nil {
				return empty, err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return empty, err
		}
	}
	if err := add(".git/info/exclude", ".", exclude); err != nil {
		return empty, err
	}
	ignoreName := func(name string) bool {
		return len(name) > 0 && name[0] == '.' && fsfilter.NormalizeName(name, profile) == ".gitignore"
	}
	var names []string
	if inventory != nil {
		for _, rel := range inventory.paths {
			if ignoreName(path.Base(rel)) && inventory.objects[rel].mode.IsRegular() && !strings.Contains("/"+fsfilter.NormalizeName(rel, profile), "/.git/") {
				names = append(names, rel)
			}
		}
	} else {
		err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && strings.HasPrefix(d.Name(), ".") && fsfilter.NormalizeName(d.Name(), profile) == ".git" {
				return fs.SkipDir
			}
			if ignoreName(d.Name()) && d.Type().IsRegular() {
				rel, err := filepath.Rel(root, file)
				if err != nil {
					return err
				}
				names = append(names, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return empty, err
		}
	}
	dir, err := safefile.OpenRoot(root)
	if err != nil {
		return empty, err
	}
	defer dir.Close()
	slices.SortFunc(names, func(a, b string) int {
		if delta := strings.Count(a, "/") - strings.Count(b, "/"); delta != 0 {
			return delta
		}
		return strings.Compare(a, b)
	})
	// Git stops consulting nested rules at an excluded directory. In
	// particular, dependency trees and local task archives may contain
	// thousands of unrelated .gitignore files.
	var compiled []*regexp.Regexp
	excluded := map[string]bool{".": false}
	var skip func(string) (bool, error)
	skip = func(base string) (bool, error) {
		if known, ok := excluded[base]; ok {
			return known, nil
		}
		if gitlinks[fsfilter.NormalizeName(base, profile)] {
			return false, nil
		}
		if parent, err := skip(path.Dir(base)); err != nil || parent {
			return parent, err
		}
		for len(compiled) < len(rules) {
			re, err := regexp.Compile("^(?s:" + rules[len(compiled)].expr + ")$")
			if err != nil {
				return false, err
			}
			compiled = append(compiled, re)
		}
		candidate := ignoreBytes(fsfilter.NormalizeName(base, profile))
		for i := len(compiled) - 1; i >= 0; i-- {
			if compiled[i].MatchString(candidate) {
				excluded[base] = !rules[i].negate
				return excluded[base], nil
			}
		}
		excluded[base] = false
		return false, nil
	}
	for _, name := range names {
		if omit, err := skip(path.Dir(name)); err != nil {
			return empty, err
		} else if omit {
			continue
		}
		data, err := safefile.ReadRegular(dir, name, 1<<20)
		if err != nil {
			return empty, err
		}
		if err := add(name, path.Dir(name), data); err != nil {
			return empty, err
		}
	}
	if len(rules) == 0 {
		return empty, nil
	}
	// Git administration, task mounts and generated inputs already have their
	// own policies. These exceptions never grant access under those policies.
	for _, expr := range []string{`(?:.*/)?\.git(?:/.*)?`, `(?:.*/)?\.agent(?:/tasks(?:/.*)?|/tmp(?:/(?:app|attachments)(?:/.*)?)?)?`, `\.husky/_(?:/.*)?`} {
		rules = append(rules, ignoreRule{expr: expr, exception: true})
	}
	// Ordinary forks ignore .coop/. Only the assigned queue and proposal
	// snapshots use task policy instead. Keep unrelated assignments private.
	var parents []string
	for _, view := range taskViews {
		rel, err := filepath.Rel(root, view)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 5 || parts[0] != ".coop" || parts[1] != "task-executions" ||
			(parts[4] != "tasks" && parts[4] != "proposals") {
			continue
		}
		name := fsfilter.NormalizeName(filepath.ToSlash(rel), profile)
		rules = append(rules, ignoreRule{expr: regexp.QuoteMeta(ignoreBytes(name)) + "(?:/.*)?", exception: true})
		parents = append(parents, path.Dir(name))
	}
	// These public identity markers are deliberately in info/exclude.
	// Their authority comes from separate host-owned bindings.
	for _, name := range []string{serviceApprovalMarker, networkstate.ProjectApprovalMarker, forkspace.GenerationMarkerName} {
		rules = append(rules, ignoreRule{expr: regexp.QuoteMeta(name), exception: true})
	}
	// A gitlink is itself tracked. Clear the directory match so the
	// submodule's contents do not inherit it. Its own rules still apply.
	for _, name := range sortedKeys(gitlinks) {
		rules = append(rules, ignoreRule{expr: regexp.QuoteMeta(ignoreBytes(name)), dir: true, negate: true})
	}
	machine, err := compileIgnore(rules)
	if err != nil {
		return empty, err
	}
	exceptions := map[string]bool{}
	retain := func(name string, isDir bool) {
		if !strings.HasPrefix(name, ".") && !strings.Contains(name, "/.") {
			return
		}
		name = fsfilter.NormalizeName(name, profile)
		for ; name != "."; isDir = true {
			if machine.private(name, isDir, profile) {
				exceptions[name] = true
			}
			name = path.Dir(name)
		}
	}
	for _, name := range tracked {
		retain(strings.TrimSuffix(name, "/"), strings.HasSuffix(name, "/"))
	}
	for _, parent := range parents {
		retain(parent, true)
	}
	for _, name := range shared {
		retain(name, false)
	}
	// A private volume can sit below an ignored folder. Leave its parents
	// traversable without sharing their other children. Only the effective
	// host record (including pending removals) can name such a volume.
	folders, _ := readPrivateFolders(canonicalWorkspace(root))
	for _, folder := range folders {
		f, err := safefile.OpenDir(dir, folder)
		if err != nil {
			continue
		}
		f.Close()
		retain(path.Dir(folder), true)
	}
	if len(exceptions) == 0 {
		return machine, nil
	}
	names = names[:0]
	for name := range exceptions {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		rules = append(rules, ignoreRule{expr: regexp.QuoteMeta(ignoreBytes(name)), exception: true})
	}
	return compileIgnore(rules)
}

type sourceLinks struct {
	hostFileTree
	targets map[string]bool
	folders map[string]uint32
}

// Ignored virtual environments often link to the computer's interpreter.
// The whole parent must be hidden, with or without a box.private volume.
// Do not relax the existing checks on secret or .coopignore links.
func (m ignoreMachine) linksToCheck(root string, links []string, profile fsfilter.Profile, covered func(string) bool, source *sourceLinks) []string {
	if len(m.steps) == 0 || len(links) == 0 {
		return links
	}
	shadowed := NewShadowDecider(root)
	return slices.DeleteFunc(links, func(rel string) bool {
		parent := path.Dir(rel)
		underIgnored := m.private(parent, true, profile) && covered(parent)
		if !underIgnored && (source == nil || source.targets == nil || !m.private(rel, false, profile)) {
			return false
		}
		if hidden, err := shadowed(rel); hidden || err != nil {
			return false
		}
		for name := rel; name != "."; name = path.Dir(name) {
			if foldedSecretName(path.Base(name), profile) {
				return false
			}
		}
		// Generated dependency trees can link to another directory, to
		// an omitted object or to a missing build output. The private
		// copy never follows the link. A visible file is still refused,
		// including when it appears later, before syncing host edits.
		if source != nil {
			if dest := source.resolve(rel); dest.ok {
				if source.folders != nil {
					// A service sees the mounted tree. Keep the entire path to a generated
					// directory a directory, so no writer can replace it with a file.
					target, err := os.Readlink(filepath.Join(root, rel))
					if err != nil || target != filepath.Clean(target) || len(dest.links) != 1 || len(dest.missing) != 0 || !source.mode(dest.final).IsDir() {
						return false
					}
					for dir := dest.final; dir != "."; dir = path.Dir(dir) {
						if source.folders[dir] == 0 {
							source.folders[dir] = fsfilter.Folder
						}
					}
					return true
				}
				if covered(dest.final) {
					return true
				}
				if len(dest.missing) == 0 && !source.mode(dest.final).IsDir() {
					return false
				}
				// Never let sync turn the destination into a readable
				// file. The contents of an ordinary directory stay public.
				name := path.Join(dest.final, strings.Join(dest.missing, "/"))
				source.targets[fsfilter.NormalizeName(name, profile)] = true
				return true
			}
		}
		if !underIgnored {
			return false
		}
		target, err := os.Readlink(filepath.Join(root, rel))
		if err != nil || !filepath.IsAbs(target) {
			return false
		}
		base := fsfilter.NormalizeName(canonicalWorkspace(root), profile)
		if _, inside := checkoutSuffix(base, fsfilter.NormalizeName(filepath.Clean(target), profile)); inside {
			return false
		}
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			// A cache on a different machine can be entirely absent.
			if source == nil || !errors.Is(err, fs.ErrNotExist) || target != filepath.Clean(target) {
				return false
			}
			dir := filepath.Dir(target)
			if _, err = os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				return false
			}
			// An outside spelling can point back into the repo via an ancestor.
			for errors.Is(err, fs.ErrNotExist) && dir != filepath.Dir(dir) {
				dir = filepath.Dir(dir)
				resolved, err = filepath.EvalSymlinks(dir)
			}
			if err != nil {
				return false
			}
		} else if source != nil && source.folders != nil {
			info, err := os.Stat(resolved)
			if err != nil || !info.IsDir() {
				return false
			}
		}
		_, resolvesInside := checkoutSuffix(base, fsfilter.NormalizeName(resolved, profile))
		return !resolvesInside
	})
}
