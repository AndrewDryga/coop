package box

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// A database container can leave a data folder that only its own user may
// read. A private checkout goes without such a folder when Git ignores it:
// the person can neither read nor commit it. co:op refuses any other one,
// because it could hold project files.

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
	return names, nil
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

// skipFolder lets a scan go on without a project folder it may not read, by
// the same rule as the walk for a whole checkout.
func (e *sourceEdits) skipFolder(name string, err error) error {
	if e.service != nil {
		return err // a service needs the whole project
	}
	if e.skipped.covers(name) {
		return nil
	}
	if _, err := skippedFolders(e.roots[0].Name(), map[string]error{name: err}); err != nil {
		return err
	}
	e.skipped.add(name)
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
