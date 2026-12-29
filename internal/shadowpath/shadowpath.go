// Package shadowpath owns the repository visibility policy shared by every path that exports
// repository bytes into a sandbox or model prompt. A byte hidden in the primary checkout must not
// reappear through a synthesized home directory, preset prompt, build context, or sidecar bind.
package shadowpath

import (
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/secretname"
	"golang.org/x/sys/unix"
)

const (
	CoopIgnoreFile = ".coopignore"
	ignoreLimit    = 1 << 20
)

// UnreadableCoopignore is a .coopignore that is there but is not a regular file of at most 1 MiB
// that coop can read, so coop cannot tell what it hides. Everything that decides what a box sees
// refuses it rather than drop its rules. File is its path from the repository, or its full path in
// a folder above the repository; Reason follows "it".
type UnreadableCoopignore struct{ File, Reason string }

func (e UnreadableCoopignore) Error() string {
	return "co:op cannot tell what " + e.File + " hides, because it " + e.Reason
}

type UserGlobs struct {
	Base []string
	Path []string
}

// Snapshot is an immutable view of every .coopignore relevant to one pinned repository subtree,
// those in the folders above the repository included. It exists for paths that re-export
// repository bytes outside the normally shadowed checkout: source bytes and their visibility rules
// must come from the same directory authority.
type Snapshot struct {
	enclosing []enclosingPolicy
	policies  map[string]UserGlobs
	bytes     int64
}

var ErrProtected = errors.New("path is protected by the repository secret policy")

const MaxSnapshotPolicyBytes = 16 << 20

// OpenTree opens rel through raw no-follow directory descriptors and freezes the root, ancestor,
// .coopignore files from those same pinned directories. Descendant policies are added only while
// traversing their actual pinned directory descriptors (Extend / ReadRegular), so swapping two
// real child directories cannot pair bytes from one with visibility rules from the other. The
// returned tree has an untouched read offset and remains valid after a repository path rename.
// repo is the path root was pinned from: the rules of the folders above it, outside the pinned
// tree, are read by that path (enclosingPolicies), and one that cannot be read fails the open.
func OpenTree(root *os.File, repo, rel string) (*os.File, *Snapshot, error) {
	parts, err := cleanParts(rel)
	if err != nil {
		return nil, nil, err
	}
	enclosing, totalBytes, err := enclosingPolicies(repo)
	if err != nil {
		return nil, nil, err
	}
	current, err := safefile.CloneDir(root)
	if err != nil {
		return nil, nil, err
	}
	policies := make(map[string]UserGlobs)
	dirRel := ""
	if err := snapshotPolicy(current, dirRel, policies, &totalBytes); err != nil {
		_ = current.Close()
		return nil, nil, err
	}
	for _, part := range parts {
		next, openErr := safefile.OpenDir(current, part)
		_ = current.Close()
		if openErr != nil {
			return nil, nil, openErr
		}
		current = next
		if dirRel == "" {
			dirRel = part
		} else {
			dirRel += "/" + part
		}
		if err := snapshotPolicy(current, dirRel, policies, &totalBytes); err != nil {
			_ = current.Close()
			return nil, nil, err
		}
	}
	return current, &Snapshot{enclosing: enclosing, policies: policies, bytes: totalBytes}, nil
}

func (s *Snapshot) PolicyBytes() int64 { return s.bytes }

// Extend returns a new snapshot containing the policy read from this exact pinned descendant.
func (s *Snapshot) Extend(dirRel string, dir *os.File) (*Snapshot, error) {
	policies := make(map[string]UserGlobs, len(s.policies)+1)
	for rel, globs := range s.policies {
		policies[rel] = globs
	}
	dirRel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(dirRel)))
	totalBytes := s.bytes
	if err := snapshotPolicy(dir, dirRel, policies, &totalBytes); err != nil {
		return nil, err
	}
	return &Snapshot{enclosing: s.enclosing, policies: policies, bytes: totalBytes}, nil
}

// ReadRegular walks a path from one pinned subtree root, loading each descendant directory's
// policy from the same descriptor used for the next lookup. It refuses a protected path before
// opening its file bytes.
func (s *Snapshot) ReadRegular(tree *os.File, treeRel, rel string, limit int64) ([]byte, error) {
	parts, err := cleanParts(rel)
	if err != nil || len(parts) == 0 {
		if err == nil {
			err = fmt.Errorf("path %q is not a file", rel)
		}
		return nil, err
	}
	current, err := safefile.CloneDir(tree)
	if err != nil {
		return nil, err
	}
	defer func() { _ = current.Close() }()
	policy := s
	currentRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(treeRel)))
	if currentRel == "." {
		currentRel = ""
	}
	for _, part := range parts[:len(parts)-1] {
		childRel := part
		if currentRel != "" {
			childRel = path.Join(currentRel, part)
		}
		if policy.Shadowed(childRel) {
			return nil, fmt.Errorf("%w: %s", ErrProtected, childRel)
		}
		next, openErr := safefile.OpenDir(current, part)
		if openErr != nil {
			return nil, openErr
		}
		policy, err = policy.Extend(childRel, next)
		if err != nil {
			_ = next.Close()
			return nil, err
		}
		_ = current.Close()
		current = next
		currentRel = childRel
	}
	fileRel := parts[len(parts)-1]
	if currentRel != "" {
		fileRel = path.Join(currentRel, fileRel)
	}
	if policy.Shadowed(fileRel) {
		return nil, fmt.Errorf("%w: %s", ErrProtected, fileRel)
	}
	return safefile.ReadRegular(current, parts[len(parts)-1], limit)
}

// Shadowed reports whether relSlash is hidden by the built-in policy or the frozen repository
// rules. Invalid or escaping paths fail closed.
func (s *Snapshot) Shadowed(relSlash string) bool {
	local := filepath.Clean(filepath.FromSlash(relSlash))
	if filepath.IsAbs(local) || !filepath.IsLocal(local) || local == "." {
		return true
	}
	relSlash = filepath.ToSlash(local)
	return shadowed(relSlash, s.enclosing, func(dirRel string) UserGlobs {
		return s.policies[dirRel]
	})
}

func snapshotPolicy(dir *os.File, dirRel string, policies map[string]UserGlobs, totalBytes *int64) error {
	data, err := readCoopignore(dir, path.Join(dirRel, CoopIgnoreFile))
	if errors.Is(err, fs.ErrNotExist) {
		policies[dirRel] = UserGlobs{}
		return nil
	}
	if err != nil {
		return err
	}
	*totalBytes += int64(len(data))
	if *totalBytes > MaxSnapshotPolicyBytes {
		return fmt.Errorf("repository policy snapshot exceeds %d bytes", MaxSnapshotPolicyBytes)
	}
	policies[dirRel] = ParseUserGlobs(data)
	return nil
}

// enclosingPolicy is the .coopignore of a folder above a repository. Its rules reach the folder's
// whole subtree, so a path in the repository is matched as its path from that folder: prefix, the
// repository's own path from there ending in "/", then the path in the repository.
type enclosingPolicy struct {
	prefix string
	globs  UserGlobs
}

// enclosingPolicies reads the .coopignore of each folder above repo, stopping before the home
// folder or a folder above it. A box can make any folder it writes a repository by planting a .git
// there, and a command run from inside takes that folder for the project: without these rules,
// what a .coopignore above it hides there would mount, copy and build like any other file. A real
// submodule keeps them too. The walk does not stop at the repository around repo, since a box can
// move that .git away; it cannot change a .coopignore, which every box mounts read-only. The owner
// of the folder decides, not the file's: a .coopignore in a folder another user owns is skipped,
// since anyone can create /tmp/.coopignore or hard-link one of your files there so it looks like
// yours, while one saved with sudo in your own folder applies. Root's /tmp, /private and /Volumes
// therefore count for nothing. It returns the rules it read and their size, and the first
// .coopignore it cannot read, the nearest the repository, as an UnreadableCoopignore naming its
// full path. It reads on past that one: OpenTree refuses the error, while NewDecider still lets
// the readable rules hide what they hide.
func enclosingPolicies(repo string) ([]enclosingPolicy, int64, error) {
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		if canonical, err = filepath.Abs(repo); err != nil {
			return nil, 0, err
		}
	}
	var (
		policies []enclosingPolicy
		size     int64
		unread   error
	)
	for child, dir := canonical, filepath.Dir(canonical); dir != child; child, dir = dir, filepath.Dir(dir) {
		if homeOnRealPath(dir) {
			break
		}
		file := filepath.Join(dir, CoopIgnoreFile)
		if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if uid, known := ownerOf(dir); known && uid != os.Getuid() {
			continue
		}
		root, err := safefile.OpenRoot(dir)
		if err != nil {
			if unread == nil {
				unread = unreadableCoopignore(nil, file, err)
			}
			continue
		}
		data, err := readCoopignore(root, file)
		_ = root.Close()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since the Lstat
		}
		if err != nil {
			if unread == nil {
				unread = err
			}
			continue
		}
		size += int64(len(data))
		if g := ParseUserGlobs(data); len(g.Base) > 0 || len(g.Path) > 0 {
			rel, _ := filepath.Rel(dir, canonical) // dir is above canonical, so this cannot fail
			policies = append(policies, enclosingPolicy{prefix: filepath.ToSlash(rel) + "/", globs: g})
		}
	}
	return policies, size, unread
}

// readCoopignore reads the .coopignore in dir; file is the path a refusal names it by. Nothing there
// is fs.ErrNotExist. Anything else that is not a regular file of at most ignoreLimit coop can read
// is an UnreadableCoopignore saying why.
func readCoopignore(dir *os.File, file string) ([]byte, error) {
	data, err := safefile.ReadRegular(dir, CoopIgnoreFile, ignoreLimit)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, unreadableCoopignore(dir, file, err)
	}
	return data, err
}

// unreadableCoopignore says why the .coopignore in dir could not be read, from what dir holds under
// that name; dir is nil when its folder could not be opened. Anything else, such as a file without
// read permission, is named by what made the read fail.
func unreadableCoopignore(dir *os.File, file string, err error) UnreadableCoopignore {
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	reason := "cannot be read: " + err.Error()
	var st unix.Stat_t
	if dir != nil && unix.Fstatat(int(dir.Fd()), CoopIgnoreFile, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			reason = "is a link"
		case unix.S_IFDIR:
			reason = "is a folder"
		case unix.S_IFREG:
			if st.Size > ignoreLimit {
				reason = "is larger than 1 MiB"
			}
		default:
			reason = "is not a regular file"
		}
	}
	return UnreadableCoopignore{File: file, Reason: reason}
}

// ownerOf is the user ID that owns path, by Lstat; known is false when that cannot be told. It is
// a variable so tests can stand in owners that only root could set up.
var ownerOf = func(path string) (uid int, known bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// HomeOrAbove reports whether dir is the user's home folder or a folder that holds it, and names
// the home folder. box.FindRepo never picks one for a project, box.ResolveRepo refuses a link to
// one, host git in forkspace refuses one its search climbed to, and the rules a project takes from
// the folders above it stop below them. It compares folders, not spellings, so neither a
// case-insensitive disk, a linked home nor a second mount of home's filesystem lets one through. A
// HOME that is unset or relative falls back to the account's home folder.
func HomeOrAbove(dir string) (string, bool) {
	home, real, target, ok := homeAndFolder(dir)
	if !ok {
		return home, false
	}
	if onPath(real, target) {
		return home, true
	}
	// A folder can also hold home through a path the walk up real never passes: a filesystem
	// mounted at a second place, whole or one folder of it, reaches home there too, as macOS reaches
	// /Users/me as /System/Volumes/Data/Users/me. Those paths come from the mount table, never from
	// dir, so nothing a box plants below dir can add one.
	homeInfo, err := os.Stat(real)
	if err != nil {
		return home, false
	}
	for _, other := range otherHomePaths(real, homeInfo) {
		if onPath(other, target) {
			return home, true
		}
	}
	return home, false
}

// homeOnRealPath reports whether dir is the home folder or a folder on its real path above it, where
// the walk for the .coopignore files above a project stops (docs/box.md: up to the home folder, or
// to the folder just below /). It leaves out the folders above home's other mounted paths that
// HomeOrAbove counts: for the walk, counting more folders would read fewer .coopignore files.
func homeOnRealPath(dir string) bool {
	_, real, target, ok := homeAndFolder(dir)
	return ok && onPath(real, target)
}

// homeAndFolder names the home folder and its real path, and stats dir.
func homeAndFolder(dir string) (home, real string, target os.FileInfo, ok bool) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		u, err := user.Current()
		if err != nil || u.HomeDir == "" {
			return "", "", nil, false
		}
		home = u.HomeDir
	}
	if target, err = os.Stat(dir); err != nil {
		return home, "", nil, false
	}
	real = home
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		real = resolved
	}
	return home, real, target, true
}

// folderThrough reports whether dir joined with parts, every part a real folder and not a link, is
// the folder want.
func folderThrough(dir string, parts []string, want os.FileInfo) bool {
	path := dir
	info, err := os.Lstat(path)
	for _, part := range parts {
		if err != nil || !info.IsDir() {
			return false
		}
		if part != "" && part != "." {
			path = filepath.Join(path, part)
			info, err = os.Lstat(path)
		}
	}
	return err == nil && info.IsDir() && os.SameFile(info, want)
}

// onPath reports whether target is the folder at path or one above it.
func onPath(path string, target os.FileInfo) bool {
	for walk := path; ; walk = filepath.Dir(walk) {
		if info, err := os.Stat(walk); err == nil && os.SameFile(info, target) {
			return true
		}
		if filepath.Dir(walk) == walk {
			return false
		}
	}
}

func cleanParts(rel string) ([]string, error) {
	if rel == "" || rel == "." {
		return nil, nil
	}
	if filepath.IsAbs(rel) {
		return nil, fmt.Errorf("path %q is not local", rel)
	}
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." {
		return nil, fmt.Errorf("path %q is not local", rel)
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("path %q is not clean", rel)
		}
	}
	return parts, nil
}

func ParseUserGlobs(data []byte) UserGlobs {
	var g UserGlobs
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "./")
		line = strings.TrimPrefix(line, "/")
		line = strings.TrimSuffix(line, "/")
		if line == "" {
			continue
		}
		if strings.Contains(line, "/") {
			g.Path = append(g.Path, filepath.ToSlash(line))
			if !strings.ContainsAny(line, "*?[") {
				g.Base = append(g.Base, filepath.Base(line))
			}
		} else {
			g.Base = append(g.Base, line)
		}
	}
	return g
}

// CommentedEntries lists the .coopignore entries that carry a comment after the pattern, such as
// "prod.yml   # basename". As in .gitignore, only a line that starts with # is a comment, so each
// of these is one pattern, comment and all, which hides nothing its author meant to hide.
func CommentedEntries(data []byte) []string {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "#"); i > 0 && (line[i-1] == ' ' || line[i-1] == '\t') {
			out = append(out, line)
		}
	}
	return out
}

// RepoCommentedEntries is CommentedEntries for the repository's root .coopignore, the file the
// docs tell people to write; an unreadable or absent file has none.
func RepoCommentedEntries(repo string) []string {
	if repo == "" {
		return nil
	}
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	data, err := safefile.ReadRegular(root, CoopIgnoreFile, ignoreLimit)
	if err != nil {
		return nil
	}
	return CommentedEntries(data)
}

// NewDecider returns the one visibility predicate for a repository-relative slash path. A launch
// asks it about every path in the repository, so it remembers each directory's verdict, ancestors
// included: a path then costs its own check plus one lookup. Re-deciding every ancestor for every
// path took 4 s in a checkout whose task folders held 41,000 files (2026-10-04). Its own check is
// shadowedHere's, made cheap: the built-in patterns are compiled once (see globSet), and only the
// directories above the path whose .coopignore has rules are consulted, instead of every level
// (0.4 s of a 0.6 s walk over 40,000 paths on 2026-10-06). The answers are shadowed's, which stays
// the reference (TestDeciderMatchesShadowed).
//
// A .coopignore that is there but cannot be read, in the repository or a folder above it, leaves
// the paths it covers undecided unless the rest decides them. Rules only ever hide, so a path that
// a readable rule or a secret name hides, by its own name or a folder's above it, is hidden
// whatever that file says: shadowed's answer with the file read as empty, which lets a scan name
// it. Every other path it covers comes back hidden with its UnreadableCoopignore, which OpenTree
// refuses too: a caller that refuses meets it at the first such path, and one that cannot refuse
// still hides it.
func NewDecider(repo string) func(string) (bool, error) {
	return newDecider(repo, nil, nil)
}

// BuiltinNames memoizes only the fixed secret-name globs. A live editor
// keeps one for the lifetime of a single bounded list of names.
type BuiltinNames struct{ hidden map[string]bool }

// NewInventoryDecider uses a complete, fresh no-follow inventory to avoid looking
// for absent policies again. paths must include every slash-relative entry,
// including hidden entries and nonregular .coopignore names. Rebuild the inventory
// and decider for each validation; this is not a cache across admissions.
// Case variants trigger the ordinary read, preserving the host's lookup semantics.
func NewInventoryDecider(repo string, paths iter.Seq[string], names *BuiltinNames) func(string) (bool, error) {
	present := map[string]bool{}
	for rel := range paths {
		if strings.EqualFold(path.Base(rel), CoopIgnoreFile) {
			present[parentSlash(rel)] = true
		}
	}
	return newDecider(repo, present, names)
}

func newDecider(repo string, present map[string]bool, names *BuiltinNames) func(string) (bool, error) {
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		canonical, _ = filepath.Abs(repo)
	}
	enclosing, _, unread := enclosingPolicies(canonical)
	// The directories at and above dirRel whose .coopignore has rules, the folders above the
	// repository first. Almost every chain is empty; a directory without rules can never match, so
	// skipping it changes nothing. A folder above the repository matches its path rules against
	// prefix plus the path; one inside it, against the path below dir. A chain that meets a
	// .coopignore it cannot read carries the first such error, and keeps the rules of the ones it
	// can read, below that one too.
	type policy struct {
		dir, prefix string
		globs       UserGlobs
	}
	type chain struct {
		policies []policy
		err      error
	}
	chains := map[string]chain{}
	var policies func(string) ([]policy, error)
	policies = func(dirRel string) ([]policy, error) {
		if c, ok := chains[dirRel]; ok {
			return c.policies, c.err
		}
		var c chain
		if dirRel != "" {
			c.policies, c.err = policies(parentSlash(dirRel))
		} else {
			for _, p := range enclosing {
				c.policies = append(c.policies, policy{prefix: p.prefix, globs: p.globs})
			}
			c.err = unread
		}
		var data []byte
		var err error
		if present == nil || present[dirRel] {
			data, err = readRepoPolicy(canonical, dirRel)
		}
		if c.err == nil {
			c.err = err
		}
		if g := ParseUserGlobs(data); len(g.Base) > 0 || len(g.Path) > 0 {
			c.policies = append(c.policies[:len(c.policies):len(c.policies)], policy{dir: dirRel, globs: g}) // never extend a shared chain
		}
		chains[dirRel] = c
		return c.policies, c.err
	}
	// Worktrees and dependencies repeat basenames; built-in rules are path-independent.
	if names == nil {
		names = &BuiltinNames{}
	}
	if names.hidden == nil {
		names.hidden = map[string]bool{}
	}
	builtin := names.hidden
	builtinsOnly := present != nil && len(present) == 0 && len(enclosing) == 0 && unread == nil
	// here is shadowedHere over the rules coop can read, with the same answers: hidden by the path's
	// own name or a readable rule on its chain, else not, with the chain's error, if it has one.
	here := func(relSlash string) (bool, error) {
		name := relSlash[strings.LastIndexByte(relSlash, '/')+1:]
		hidden, known := builtin[name]
		if !known {
			hidden = BuiltinHidden(name)
			builtin[name] = hidden
		}
		if hidden || builtinsOnly {
			return hidden, nil
		}
		chain, err := policies(parentSlash(relSlash))
		for _, p := range chain {
			remaining := relSlash
			if p.dir != "" {
				remaining = relSlash[len(p.dir)+1:]
			}
			if MatchesAny(name, p.globs.Base) || MatchesAny(p.prefix+remaining, p.globs.Path) {
				return true, nil
			}
		}
		return false, err
	}
	// Whether a directory is hidden by what coop can read, by its own verdict or one above it. Only
	// that is remembered: a directory left undecided does not decide what it holds, since their own
	// names and rules can still hide them, and each carries its own chain's error otherwise.
	dirs := map[string]bool{"": false} // the repository root is never hidden
	var dirShadowed func(string) bool
	dirShadowed = func(dirRel string) bool {
		hidden, ok := dirs[dirRel]
		if !ok {
			if hidden = dirShadowed(parentSlash(dirRel)); !hidden {
				hidden, _ = here(dirRel)
			}
			dirs[dirRel] = hidden
		}
		return hidden
	}
	return func(relSlash string) (bool, error) {
		relSlash = cleanSlash(relSlash)
		if dirShadowed(parentSlash(relSlash)) {
			return true, nil
		}
		hidden, err := here(relSlash)
		return hidden || err != nil, err
	}
}

// readRepoPolicy reads the .coopignore of the folder dirRel in the repository at root through
// descriptors that never follow a link. A folder reached through a link or a file has none of its
// own: the walks that ask about paths never enter one, and the folder the link reaches is judged
// by its own path.
func readRepoPolicy(root, dirRel string) ([]byte, error) {
	file := path.Join(dirRel, CoopIgnoreFile)
	// Almost no directory has a .coopignore, and one lstat says so; the safe read below opens the
	// root and every component. Only "nothing there" skips it: anything else, a link or an error
	// included, gets the safe read, which alone decides what counts.
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(file))); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	dir, err := safefile.OpenRoot(root)
	if err == nil && dirRel != "" {
		var sub *os.File
		sub, err = safefile.OpenDir(dir, filepath.FromSlash(dirRel))
		_ = dir.Close()
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		dir = sub
	}
	if err != nil {
		return nil, unreadableCoopignore(nil, file, err)
	}
	defer dir.Close()
	data, err := readCoopignore(dir, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // removed since the lstat
	}
	return data, err
}

// globSet is MatchesAny over a fixed list of patterns, for a caller that asks about many names.
// A name can match a pattern only if it starts with the text before the pattern's first wildcard
// and ends with the text after its last one, and almost no name passes both string comparisons;
// Literal patterns use exact lookup; filepath.Match decides the remaining wildcard candidates.
// Matching 40,000 names against secretname.SecretGlobs with filepath.Match alone took 0.31 s (2026-10-06).
type globSet struct {
	literals map[string]bool
	patterns []compiledGlob
}

type compiledGlob struct {
	pattern, prefix, suffix string
}

// wildcards are the bytes filepath.Match treats specially, escapes and classes included; the
// literal text is what lies outside them.
const wildcards = `*?[]\`

func compileGlobs(globs []string) globSet {
	set := globSet{literals: map[string]bool{}}
	for _, glob := range globs {
		first := strings.IndexAny(glob, wildcards)
		if first < 0 {
			set.literals[glob] = true
			continue
		}
		set.patterns = append(set.patterns, compiledGlob{pattern: glob, prefix: glob[:first], suffix: glob[strings.LastIndexAny(glob, wildcards)+1:]})
	}
	return set
}

func (set globSet) matches(name string) bool {
	if set.literals[name] {
		return true
	}
	for _, glob := range set.patterns {
		if !strings.HasPrefix(name, glob.prefix) || !strings.HasSuffix(name, glob.suffix) {
			continue
		}
		if ok, _ := filepath.Match(glob.pattern, name); ok {
			return true
		}
	}
	return false
}

// builtinGlobs is secretname's four lists, compiled once per process.
var builtinGlobs = sync.OnceValue(func() (g struct{ secret, allow, template, hard globSet }) {
	g.secret, g.allow = compileGlobs(secretname.SecretGlobs), compileGlobs(secretname.AllowGlobs)
	g.template, g.hard = compileGlobs(secretname.TemplateGlobs), compileGlobs(secretname.HardGlobs)
	return g
})

// BuiltinHidden is secretname.Hidden for a caller that asks about every file of a repository.
// secretname itself stays plain: its source is part of the filesystem helper's image, so a change
// there makes every host build that image again.
func BuiltinHidden(name string) bool {
	g := builtinGlobs()
	lname := strings.ToLower(name)
	return g.secret.matches(lname) && !(g.allow.matches(lname) || g.template.matches(lname) && !g.hard.matches(lname))
}

// parentSlash is the directory holding a cleaned slash path, "" at the top.
func parentSlash(relSlash string) string {
	if i := strings.LastIndexByte(relSlash, '/'); i >= 0 {
		return relSlash[:i]
	}
	return ""
}

// shadowed hides a path when it, or any directory above it, is hidden on its own.
func shadowed(relSlash string, enclosing []enclosingPolicy, loadDir func(string) UserGlobs) bool {
	relSlash = cleanSlash(relSlash)
	for i := 0; i < len(relSlash); i++ {
		if relSlash[i] == '/' && shadowedHere(relSlash[:i], enclosing, loadDir) {
			return true
		}
	}
	return shadowedHere(relSlash, enclosing, loadDir)
}

// shadowedHere is one path's own verdict, its ancestors aside: a secret name no allow rule
// rescues, or a .coopignore rule on the way down to it, from the folders above the repository on.
func shadowedHere(relSlash string, enclosing []enclosingPolicy, loadDir func(string) UserGlobs) bool {
	name := relSlash
	if i := strings.LastIndexByte(relSlash, '/'); i >= 0 {
		name = relSlash[i+1:]
	}
	return secretname.Hidden(name) || shadowedByCoopignore(relSlash, enclosing, loadDir)
}

// OnlyNameHides reports whether the built-in list hides relSlash by its own name and nothing else
// does: no folder above it is hidden and no .coopignore rule reaches it. A person's approval of a
// file's content answers for that name alone. A .coopignore it cannot read is an error.
func OnlyNameHides(repo, relSlash string) (bool, error) {
	parts, err := cleanParts(relSlash)
	if err != nil || len(parts) == 0 || !secretname.Hidden(parts[len(parts)-1]) {
		return false, err
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return false, err
	}
	enclosing, _, err := enclosingPolicies(canonical)
	if err != nil {
		return false, err
	}
	policies := map[string]UserGlobs{}
	for i := range parts {
		dir := strings.Join(parts[:i], "/")
		data, err := readRepoPolicy(canonical, dir)
		if err != nil {
			return false, err
		}
		policies[dir] = ParseUserGlobs(data)
	}
	load := func(dir string) UserGlobs { return policies[dir] }
	for i := 1; i < len(parts); i++ {
		if shadowedHere(strings.Join(parts[:i], "/"), enclosing, load) {
			return false, nil
		}
	}
	return !shadowedByCoopignore(strings.Join(parts, "/"), enclosing, load), nil
}

func cleanSlash(relSlash string) string {
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(relSlash)))
}

func shadowedByCoopignore(relSlash string, enclosing []enclosingPolicy, loadDir func(string) UserGlobs) bool {
	base := relSlash
	if i := strings.LastIndexByte(relSlash, '/'); i >= 0 {
		base = relSlash[i+1:]
	}
	for _, p := range enclosing {
		if MatchesAny(base, p.globs.Base) || MatchesAny(p.prefix+relSlash, p.globs.Path) {
			return true
		}
	}
	dir, remaining := "", relSlash
	for {
		g := loadDir(dir)
		if MatchesAny(base, g.Base) || MatchesAny(remaining, g.Path) {
			return true
		}
		i := strings.IndexByte(remaining, '/')
		if i < 0 {
			return false
		}
		if dir == "" {
			dir = remaining[:i]
		} else {
			dir += "/" + remaining[:i]
		}
		remaining = remaining[i+1:]
	}
}

func MatchesAny(name string, globs []string) bool {
	for _, glob := range globs {
		if ok, _ := filepath.Match(glob, name); ok {
			return true
		}
	}
	return false
}
