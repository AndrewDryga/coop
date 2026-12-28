package box

import (
	"os"
	"path"

	"github.com/AndrewDryga/coop/internal/fsfilter"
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
		e.folded = make(map[string]string, len(e.Common))
		for at, version := range e.Common {
			if version.Sum != "" {
				e.folded[fsfilter.NormalizeName(at, e.authority.profile)] = at
			}
		}
	}
	shared := e.folded[fsfilter.NormalizeName(name, e.authority.profile)]
	if shared == "" || shared == name {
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

// sameEntry reports whether both names open one entry, or neither does.
func sameEntry(root *os.File, a, b string) bool {
	x, foundA, err := lstatSource(root, a)
	if err != nil {
		return false
	}
	y, foundB, err := lstatSource(root, b)
	if err != nil || foundA != foundB {
		return false
	}
	return !foundA || x.Dev == y.Dev && x.Ino == y.Ino && x.Nlink == 1 && x.Mode&unix.S_IFMT == unix.S_IFREG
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
// leaves each name alone, and so does a folder that changed its spelling.
func (e *sourceEdits) mirrorSpelling(shared string, allowed func(string) bool, valid func() bool) string {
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
	if !allowed(path.Join(path.Dir(shared), to)) || !valid() || !sameEntry(dirs[dst], was, to) {
		return was
	}
	// Both names open this one entry, so the rename cannot replace another
	// file. RenameNew also refuses if the folder changed since the check.
	if safefile.RenameNew(int(dirs[dst].Fd()), was, int(dirs[dst].Fd()), to) != nil {
		return was
	}
	return to
}

// listedName is the name both folders list for a file recorded as shared.
func (e *sourceEdits) listedName(shared string) string {
	if now := e.Respelled[shared]; now != "" {
		return path.Join(path.Dir(shared), now)
	}
	return shared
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
