package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// sharedName is the name Common records for the file at name. They differ
// only after a rename that changed nothing but letter case (or, on a Mac,
// Unicode form) on a disk that opens the file by either spelling. Common
// keeps its first spelling: Git's index usually does too.
func (e *sourceEdits) sharedName(name string) string {
	if e.Common[name].Sum != "" || !e.authority.profile.Fold && !e.authority.profile.Normalize {
		return name
	}
	if e.folded == nil {
		e.folded, e.foldedTwice = make(map[string]string, len(e.Common)), false
		for at, version := range e.Common {
			if version.Sum != "" {
				e.fold(at)
			}
		}
	}
	shared := e.folded[fsfilter.NormalizeName(name, e.authority.profile)]
	if shared == "" {
		return e.inKeptFolder(name)
	}
	if shared == name {
		return name
	}
	// The profile describes the volume. Ask the folder itself, because two
	// names that open different files must never share a baseline.
	for _, root := range e.roots {
		if !sameEntry(root, shared, name) {
			return name
		}
	}
	return shared
}

func (e *sourceEdits) fold(name string) {
	key := fsfilter.NormalizeName(name, e.authority.profile)
	if at := e.folded[key]; at != "" && at != name {
		e.foldedTwice = true
	}
	e.folded[key] = name
}

// treeChange is one file that differs between two trees. Git records a
// rename that changes only letter case as two names, and a disk that folds
// case has one file under both.
type treeChange struct {
	Name     string   // the file's name in Common, see sharedName
	Git      []string // its names in the trees, the present one last
	Old, New gitFile
}

func (c treeChange) was() string { return c.Git[0] }
func (c treeChange) now() string { return c.Git[len(c.Git)-1] }

// names is what a localPath or a followPath keeps: nothing when Name is the
// only one.
func (c treeChange) names() []string {
	if len(c.Git) == 1 && c.Git[0] == c.Name {
		return nil
	}
	return c.Git
}

var errInvalidPaths = errors.New("a changed path has an unusable name")

// twoSpellings refuses a change that a folding disk could not hold.
func twoSpellings(name string) error {
	return fmt.Errorf("%q exists under two names that differ only in letter case", name)
}

// treeChanges lists the files that differ between two trees. clash is a name
// that shares its folded spelling with another changed one and is not simply
// that file renamed. Both then stay in the list.
func (e *sourceEdits) treeChanges(ctx context.Context, repo, before, after string) (changes []treeChange, clash string, err error) {
	at := map[string][]int{}
	var shared []string
	err = forkspace.VisitTreeDelta(ctx, repo, before, after, func(header, name string) error {
		fields := strings.Fields(header)
		if len(fields) != 5 || !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." || len(changes) >= 100000 {
			return errInvalidPaths
		}
		key := hostsurface.Key(name)
		if at[key] = append(at[key], len(changes)); len(at[key]) == 2 {
			shared = append(shared, key)
		}
		changes = append(changes, treeChange{Name: e.sharedName(name), Git: []string{name},
			Old: treeFile(strings.TrimPrefix(fields[0], ":"), fields[2]), New: treeFile(fields[1], fields[3])})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	folds := e.authority.profile.Fold || e.authority.profile.Normalize
	joined := map[int]bool{}
	for _, key := range shared {
		var gone, left []int
		for _, i := range at[key] {
			if changes[i].New.ID == "" {
				gone = append(gone, i)
			} else {
				left = append(left, i)
			}
		}
		if len(left) < 2 && !folds {
			continue // two files, one of them deleted
		}
		if len(gone) == 1 && len(left) == 1 && changes[left[0]].Old.ID == "" {
			a, b := &changes[gone[0]], changes[left[0]]
			if a.Name == b.Name || sameEntry(e.roots[0], a.Name, b.now()) && sameEntry(e.roots[1], a.Name, b.now()) {
				a.Git, a.New = append(a.Git, b.now()), b.New
				joined[left[0]] = true
				continue
			}
		}
		clash = changes[at[key][1]].now()
	}
	if len(joined) == 0 {
		return changes, clash, nil
	}
	kept := changes[:0]
	for i, change := range changes {
		if !joined[i] {
			kept = append(kept, change)
		}
	}
	return kept, clash, nil
}

// respellAll gives the side that still has the old name of a file renamed by
// letter case, or of a folder above it, the new one.
func (e *sourceEdits) respellAll(name string, folders map[string]bool, allowed func(string) bool, valid func() bool) {
	e.mirrorFolders(name, folders, allowed, valid)
	e.respell(name, e.mirrorSpelling(name, allowed, valid))
}

// refold keeps the index of a large project after a save instead of
// folding every name again for the next new file.
func (e *sourceEdits) refold(names []string) {
	if e.folded == nil {
		return
	}
	for _, name := range names {
		if e.Common[name].Sum != "" {
			e.fold(name)
		} else if key := fsfilter.NormalizeName(name, e.authority.profile); e.folded[key] == name {
			if e.foldedTwice {
				e.folded = nil // The other name of this key may still be shared.
				return
			}
			delete(e.folded, key)
		}
	}
}

// sameEntry reports whether both names open one entry, or neither does.
func sameEntry(root *os.File, a, b string) bool {
	return sameEntryType(root, a, b, unix.S_IFREG)
}

func sameEntryType(root *os.File, a, b string, kind uint32) bool {
	x, foundA, err := lstatSource(root, a)
	if err != nil {
		return false
	}
	y, foundB, err := lstatSource(root, b)
	if err != nil || foundA != foundB {
		return false
	}
	return !foundA || x.Dev == y.Dev && x.Ino == y.Ino && (kind != unix.S_IFREG || x.Nlink == 1) && uint32(x.Mode&unix.S_IFMT) == kind
}

func lstatSource(root *os.File, name string) (unix.Stat_t, bool, error) {
	var st unix.Stat_t
	dir, leaf, err := openParentAt(root, name, false)
	if err == nil {
		defer dir.Close()
		err = unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	}
	if os.IsNotExist(err) {
		return st, false, nil
	}
	return st, err == nil, err
}

// entrySpelling returns the name the folder really lists for leaf.
func (e *sourceEdits) entrySpelling(dir *os.File, leaf string) string {
	listing, err := safefile.CloneDir(dir)
	if err != nil {
		return ""
	}
	defer listing.Close()
	names, err := listing.Readdirnames(-1)
	if err != nil {
		return ""
	}
	want, found := fsfilter.NormalizeName(leaf, e.authority.profile), ""
	for _, name := range names {
		if fsfilter.NormalizeName(name, e.authority.profile) == want {
			if found != "" {
				return ""
			}
			found = name
		}
	}
	return found
}

// mirrorSpelling gives the other side the new spelling of a renamed file and
// returns the spelling both sides now share. It moves no bytes: the ordinary
// comparison still decides those. Both sides renaming the file differently
// leaves each name alone.
func (e *sourceEdits) mirrorSpelling(shared string, allowed func(string) bool, valid func() bool) string {
	return e.mirrorEntry(shared, unix.S_IFREG, func(_ *os.File, to string) bool { return allowed(to) }, valid)
}

// mirrorFolders does the same for the folders above a file. Every file in a
// folder gets a new path with it, so a folder that also holds a file sync
// does not carry keeps its own spelling: a hidden name must stay hidden.
func (e *sourceEdits) mirrorFolders(shared string, done map[string]bool, allowed func(string) bool, valid func() bool) {
	for i := range shared {
		if shared[i] != '/' || done[shared[:i]] {
			continue
		}
		at := shared[:i]
		if kept, found := e.keptFolders[at]; found && !e.released(kept) {
			continue
		}
		done[at] = true
		now := e.mirrorEntry(at, unix.S_IFDIR, func(root *os.File, to string) bool {
			delete(e.keptFolders, at)
			entry, ok := e.allShared(root, at, to, allowed)
			if entry != "" {
				if e.keptFolders == nil {
					e.keptFolders = map[string]keptFolder{}
				}
				// Do not walk it again for every save.
				e.keptFolders[at] = keptFolder{root: root, entry: entry, shared: e.shares(entry)}
			}
			return ok
		}, valid)
		e.respell(at, now)
	}
}

// keptFolder is a folder that keeps its own spelling because of one entry.
type keptFolder struct {
	root   *os.File
	entry  string
	shared bool // sync carried the entry already, so only its removal helps
}

// inKeptFolder names a new file by the spelling its folder has in Common.
// Under another one, the folder would look renamed on the wrong side.
func (e *sourceEdits) inKeptFolder(name string) string {
	parts, longest := strings.Split(name, "/"), 0
	for at := range e.keptFolders {
		n := strings.Count(at, "/") + 1
		if n > longest && n < len(parts) && fsfilter.NormalizeName(path.Join(parts[:n]...), e.authority.profile) == fsfilter.NormalizeName(at, e.authority.profile) {
			longest, name = n, path.Join(at, path.Join(parts[n:]...))
		}
	}
	return name
}

func (e *sourceEdits) shares(name string) bool { return e.Common[e.sharedName(name)].Sum != "" }

// released reports whether the entry that kept a folder's spelling is gone
// or became a file sync carries.
func (e *sourceEdits) released(kept keptFolder) bool {
	if _, found, err := lstatSource(kept.root, kept.entry); err != nil || !found {
		return err == nil
	}
	return !kept.shared && e.shares(kept.entry)
}

// releasedFolders returns the folders that can take their new spelling now.
func (e *sourceEdits) releasedFolders() []string {
	var folders []string
	for at, kept := range e.keptFolders {
		if e.released(kept) {
			delete(e.keptFolders, at)
			folders = append(folders, at)
		}
	}
	return folders
}

// allShared reports whether sync carries everything below the folder at,
// under its present name and below to. If not, it names the entry in the way.
func (e *sourceEdits) allShared(root *os.File, at, to string, allowed func(string) bool) (string, bool) {
	dir, err := safefile.OpenDir(root, at)
	if err != nil {
		return "", false
	}
	defer dir.Close()
	entries, err := dir.Readdirnames(-1)
	if err != nil {
		return "", false
	}
	for _, leaf := range entries {
		name, next := path.Join(at, leaf), path.Join(to, leaf)
		if !allowed(name) || !allowed(next) {
			return name, false
		}
		if e.shares(name) {
			continue
		}
		if !holdsFolder(root, name) {
			return name, false
		}
		if entry, ok := e.allShared(root, name, next, allowed); !ok {
			return entry, false
		}
	}
	return "", true
}

func (e *sourceEdits) mirrorEntry(shared string, kind uint32, allowed func(root *os.File, to string) bool, valid func() bool) string {
	was := path.Base(e.listedName(shared))
	var dirs [2]*os.File
	var spelled [2]string
	for i, root := range e.roots {
		dir, leaf, err := openParentAt(root, shared, false)
		if err != nil {
			return was
		}
		defer dir.Close()
		if dirs[i], spelled[i] = dir, e.entrySpelling(dir, leaf); spelled[i] == "" {
			return was
		}
	}
	dst := 0
	switch {
	case spelled[0] == spelled[1]:
		return spelled[0]
	case spelled[0] == was:
	case spelled[1] == was:
		dst = 1
	default:
		return was
	}
	to := spelled[1-dst]
	next := path.Join(path.Dir(e.listedName(shared)), to)
	if !allowed(e.roots[dst], next) || !valid() || !sameEntryType(dirs[dst], was, to, kind) {
		return was
	}
	// Both names open this one entry, so the rename cannot replace another
	// file. RenameNew also refuses if the folder changed since the check.
	at := int(dirs[dst].Fd())
	if safefile.RenameNew(at, was, at, to) != nil {
		return was
	}
	// A file added to a folder since the check must not get a new path that
	// the hide rules do not know.
	if !allowed(e.roots[dst], next) {
		if safefile.RenameNew(at, to, at, was) == nil {
			return was
		}
		e.strand(shared, strandedEntry{dst, was, to})
	}
	return to
}

// strandedEntry is a folder that has its new spelling although a file in it
// must stay hidden, because the rename back failed. The hide rules may not
// match the file's new path, so nothing below the folder syncs.
type strandedEntry struct {
	Side    int // of sourceEdits.roots
	Was, To string
}

func (e *sourceEdits) strand(shared string, s strandedEntry) {
	e.skipped.mu.Lock()
	if e.skipped.stranded == nil {
		e.skipped.stranded = map[string]strandedEntry{}
	}
	if first, found := e.skipped.stranded[shared]; found {
		s.Was = first.Was // a later spelling may be the one the hide rules miss
	}
	e.skipped.stranded[shared] = s
	e.skipped.mu.Unlock()
	e.held.set(shared, heldFolder)
	// A stop from here on must not make the new name look like the owner's.
	// If this fails, the end of the exchange saves it or reports why not.
	e.respelled = true
	_ = e.save()
}

// keepStranded goes on with the folders an earlier process, or the baseline
// before this one, could not rename back.
func (e *sourceEdits) keepStranded(stranded map[string]strandedEntry) {
	e.skipped.mu.Lock()
	e.skipped.stranded = maps.Clone(stranded)
	e.skipped.mu.Unlock()
	for at := range stranded {
		e.held.set(at, heldFolder)
	}
}

// isStranded reports whether name is a stranded folder or below one, in any
// spelling that opens it.
func (e *sourceEdits) isStranded(name string) bool {
	e.skipped.mu.Lock()
	defer e.skipped.mu.Unlock()
	if len(e.skipped.stranded) == 0 {
		return false
	}
	name = fsfilter.NormalizeName(name, e.authority.profile) + "/"
	for at := range e.skipped.stranded {
		if strings.HasPrefix(name, fsfilter.NormalizeName(at, e.authority.profile)+"/") {
			return true
		}
	}
	return false
}

// freeStranded tries each rename back again and returns the folders that can
// sync now.
func (e *sourceEdits) freeStranded() []string {
	e.skipped.mu.Lock()
	stranded := maps.Clone(e.skipped.stranded)
	e.skipped.mu.Unlock()
	var freed []string
	for at, s := range stranded {
		now, ok := e.unstrand(at, s)
		if !ok {
			continue
		}
		e.skipped.mu.Lock()
		delete(e.skipped.stranded, at)
		e.skipped.mu.Unlock()
		e.held.set(at, "")
		e.respell(at, now)
		e.respelled = true
		freed = append(freed, at)
	}
	return freed
}

// unstrand returns the folder's spelling when no hidden file has a new path.
func (e *sourceEdits) unstrand(at string, s strandedEntry) (string, bool) {
	root := e.roots[s.Side]
	if _, found, err := lstatSource(root, at); err != nil || !found {
		return path.Base(at), err == nil
	}
	dir, leaf, err := openParentAt(root, at, false)
	if err != nil {
		return "", false
	}
	defer dir.Close()
	now := e.entrySpelling(dir, leaf)
	if now == "" {
		return "", false
	}
	if now == s.Was || !e.hidesAny(root, path.Join(path.Dir(at), s.Was)) {
		return now, true
	}
	if now != s.To {
		return "", false // the person's own name for it: keep that and hold the folder
	}
	return s.Was, safefile.RenameNew(int(dir.Fd()), s.To, int(dir.Fd()), s.Was) == nil
}

// hidesAny reports whether the folder at holds a file that is hidden under
// that name of the folder, or cannot be read.
func (e *sourceEdits) hidesAny(root *os.File, at string) bool {
	dir, err := safefile.OpenDir(root, at)
	if err != nil {
		return true
	}
	defer dir.Close()
	entries, err := dir.Readdirnames(-1)
	if err != nil {
		return true
	}
	for _, leaf := range entries {
		name := path.Join(at, leaf)
		if !e.authority.allows(name) && !e.authority.eligible(name, true) || holdsFolder(root, name) && e.hidesAny(root, name) {
			return true
		}
	}
	return false
}

// listedName is the name both folders list for a file recorded as shared.
func (e *sourceEdits) listedName(shared string) string {
	if len(e.Respelled) == 0 {
		return shared
	}
	listed := ""
	for i := 0; i <= len(shared); i++ {
		if i == len(shared) || shared[i] == '/' {
			leaf := path.Base(shared[:i])
			if now := e.Respelled[shared[:i]]; now != "" {
				leaf = now
			}
			listed = path.Join(listed, leaf)
		}
	}
	return listed
}

// removed forgets the spelling of a file that is gone from both sides, and
// of the folders that went with it.
func (e *sourceEdits) removed(shared string) {
	if len(e.Respelled) == 0 {
		return
	}
	e.respell(shared, path.Base(shared))
	for dir := path.Dir(shared); dir != "."; dir = path.Dir(dir) {
		if e.Respelled[dir] != "" && !holdsFolder(e.roots[0], dir) && !holdsFolder(e.roots[1], dir) {
			e.respell(dir, path.Base(dir))
		}
	}
}

func (e *sourceEdits) respell(shared, now string) {
	if now == path.Base(shared) {
		now = ""
	}
	if e.Respelled[shared] == now {
		return
	}
	e.respelled = true
	if now == "" {
		delete(e.Respelled, shared)
		return
	}
	if e.Respelled == nil {
		e.Respelled = map[string]string{}
	}
	e.Respelled[shared] = now
}
