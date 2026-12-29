package box

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/AndrewDryga/coop/internal/shadowpath"
	"golang.org/x/sys/unix"
)

// Inventory every object, including hidden descendants and .git aliases. The
// coordinator owns the result; workers only read directory metadata. Policy is
// evaluated afterwards in lexical order, so scheduling cannot change origins.
type filesystemInventory struct {
	shares   *checkShares
	objects  map[string]filesystemObject
	paths    []string
	symlinks []string
	sorted   []string
	// hostRules is claudeHostFiles' answer for this census, once asked.
	hostRules    *claudeRules
	gateCheckout *GateCheckout
	ignored      ignoreMachine
	shared       []string
	names        *shadowpath.BuiltinNames
	// unreadable holds the folders co:op may not read, with the error of each.
	// Only a walk for a private checkout lists them. Every other one fails.
	unreadable map[string]error
}

func filesystemObjects(root string) (*filesystemInventory, error) {
	return inventoryFilesystem(root, true, nil)
}

// The APFS final check needs every name and every directory identity, but pinned
// objects already protect new public aliases. Other backends use full metadata.
func inventoryFilesystem(root string, fullMetadata bool, reuse *directoryListings) (*filesystemInventory, error) {
	return walkInventory(root, fullMetadata, false, false, reuse)
}

// inventorySource is the walk behind each live save. A build changes folders
// while it runs, so a folder that changed under the walk is read again. Every
// other caller refuses a tree that moves: see snapshotScope.live.
func inventorySource(root string, reuse *directoryListings) (*filesystemInventory, error) {
	return walkInventory(root, true, true, true, reuse)
}

// inventoryCheckout is the walk one copy, baseline or publication relies on.
// Its caller decides about the folders it could not read.
func inventoryCheckout(root string, reuse *directoryListings) (*filesystemInventory, error) {
	return walkInventory(root, true, false, true, reuse)
}

var (
	errInventoryDirChanged    = errors.New("filesystem directory changed during inventory")
	errInventoryMount         = errors.New("filesystem admission cannot cross a mounted filesystem")
	errInventoryBounds        = errors.New("filesystem inventory exceeds admission bounds")
	errInventoryObjectChanged = errors.New("filesystem object identity changed during inventory")
)

// maxInventoryRounds bounds how often one walk catches up with changes.
const maxInventoryRounds = 20

const maxInventoryObjects = 1_000_000

func walkInventory(root string, fullMetadata, relist, skipUnreadable bool, reuse *directoryListings) (*filesystemInventory, error) {
	var previous directoryListings
	if reuse != nil {
		if inventory := reuse.refresh(root); inventory != nil {
			return inventory, nil
		}
		previous = *reuse
		*reuse = directoryListings{}
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("filesystem admission root %s is not a real directory", root)
	}
	id, ok := identityOf(info)
	if !ok {
		return nil, errors.New("filesystem object identity unavailable")
	}
	objects := map[string]filesystemObject{".": {id: id, mode: info.Mode().Type()}}
	type entry struct {
		rel string
		filesystemObject
	}
	type result struct {
		dir     string
		entries []entry
		err     error
		last    bool
		stamp   directoryStamp
		// gone is set when dir, or an entry it lists, moved under the walk.
		gone bool
	}
	jobs := make(chan entry)
	results := make(chan result)
	done := make(chan struct{})
	var workers sync.WaitGroup
	defer func() { close(done); close(jobs); workers.Wait() }()
	emit := func(r result) bool {
		select {
		case results <- r:
			return true
		case <-done:
			return false
		}
	}
	readDirectory := func(directory entry) {
		dir := directory.rel
		name := filepath.Join(root, dir)
		var stamp directoryStamp
		if reuse != nil {
			stamp = readDirectoryStamp(name, directory.id)
			// A layout change invalidates the flat path order, but unrelated
			// directories can still supply their own verified direct children.
			if prior := previous.dirs[dir]; stamp != (directoryStamp{}) && prior.stamp == stamp {
				for batch := range slices.Chunk(prior.children, 256) {
					entries := make([]entry, len(batch))
					for i, rel := range batch {
						entries[i] = entry{rel, previous.objects[rel]}
					}
					if !emit(result{dir: dir, entries: entries}) {
						return
					}
				}
				emit(result{dir: dir, stamp: stamp, last: true})
				return
			}
		}
		f, err := openInventoryDir(name, directory.id)
		if err != nil {
			emit(result{dir: dir, err: err, last: true, gone: inventoryMoved(err)})
			return
		}
		defer f.Close()
		for {
			// Bound each worker's retained metadata as well as the final map.
			entries, err := f.ReadDir(256)
			r := result{dir: dir, err: err, last: err != nil}
			if errors.Is(err, io.EOF) {
				r.err = nil
				if reuse != nil && stamp == readDirectoryStamp(name, directory.id) {
					r.stamp = stamp
				}
			} else if err != nil {
				r.gone = inventoryMoved(err)
				emit(r)
				return
			}
			r.entries = make([]entry, 0, len(entries))
			for _, d := range entries {
				rel := d.Name()
				if dir != "." {
					rel = dir + "/" + rel
				}
				if !fullMetadata && !d.IsDir() {
					r.entries = append(r.entries, entry{rel, filesystemObject{mode: d.Type()}})
					continue
				}
				object, err := inventoryObject(dir, d)
				if err != nil {
					r.err, r.last, r.gone = err, true, inventoryMoved(err)
					break
				}
				r.entries = append(r.entries, entry{rel, object})
			}
			if !emit(r) || r.last || r.err != nil {
				return
			}
		}
	}
	limit := 8
	if runtime.GOOS == "darwin" {
		// Concurrent opens contend on APFS, especially for many small directories.
		limit = 5
	}
	for range min(limit, runtime.GOMAXPROCS(0)) {
		workers.Go(func() {
			for dir := range jobs {
				readDirectory(dir)
			}
		})
	}
	children := map[string][]string{}
	pending := []entry{{".", objects["."]}}
	active := 0
	dirs := map[string]directoryListing{}
	// Bound the extra state retained between saves even on a very deep tree.
	const maxCachedObjects = 150_000
	const maxCachedNames = 16 << 20
	nameBytes := 0
	cacheable := reuse != nil
	changed := map[string]bool{}
	unreadable := map[string]error{}
	unread := func(dir string, err error) bool {
		if !skipUnreadable || dir == "." || !errors.Is(err, os.ErrPermission) {
			return false
		}
		unreadable[dir] = err
		return true
	}
	rounds := 0
	var moved error // the last failure that started a round
	// forget drops a folder's contents, never the folder itself.
	var forget func(string)
	forget = func(dir string) {
		for _, rel := range children[dir] {
			forget(rel)
			delete(objects, rel)
			nameBytes -= len(rel)
		}
		delete(children, dir)
		delete(dirs, dir)
	}
	// again replaces a folder's direct entries with a fresh listing. An entry
	// that is still the same object keeps what the walk found below it.
	again := func(dir string, queued map[string]bool) error {
		fresh, stamp, err := listInventoryDir(root, dir, objects[dir].id, reuse != nil)
		if err != nil {
			return err
		}
		for _, rel := range children[dir] {
			if now, found := fresh[rel]; !found || now != objects[rel] {
				forget(rel)
				delete(objects, rel)
				nameBytes -= len(rel)
			}
		}
		for rel, object := range fresh {
			if _, kept := objects[rel]; kept {
				continue
			}
			e := entry{rel, object}
			if e.id.dev != id.dev {
				return errInventoryMount
			}
			if len(objects) >= maxInventoryObjects {
				return errInventoryBounds
			}
			nameBytes += len(rel)
			objects[rel] = object
			if object.mode.IsDir() {
				pending, queued[rel] = append(pending, e), true
			}
		}
		children[dir] = slices.Collect(maps.Keys(fresh))
		if stamp == (directoryStamp{}) {
			dirs, cacheable = nil, false
		} else if cacheable {
			dirs[dir] = directoryListing{stamp, children[dir]}
		}
		return nil
	}
	for len(pending) > 0 || active > 0 || len(changed) > 0 {
		if len(pending) == 0 && active == 0 {
			// No worker is reading, so the maps can be corrected in place.
			// Parents sort first and settle which folders still exist.
			batch := slices.Sorted(maps.Keys(changed))
			clear(changed)
			if rounds >= maxInventoryRounds {
				return nil, moved
			}
			rounds++
			queued := map[string]bool{}
			for _, dir := range batch {
				if _, exists := objects[dir]; !exists || queued[dir] {
					continue
				}
				if err := again(dir, queued); err != nil {
					if unread(dir, err) {
						continue
					}
					if !inventoryMoved(err) {
						return nil, err
					}
					moved = err
					changed[dir], changed[path.Dir(dir)] = true, true
				}
			}
			continue
		}
		var send chan entry
		var next entry
		if len(pending) > 0 {
			send, next = jobs, pending[len(pending)-1]
		}
		select {
		case send <- next:
			pending = pending[:len(pending)-1]
			active++
		case r := <-results:
			retry := relist && r.gone
			if retry {
				moved = r.err
				changed[r.dir], changed[path.Dir(r.dir)] = true, true
			}
			if r.last {
				active--
				if cacheable && !retry {
					if r.stamp == (directoryStamp{}) || len(objects) > maxCachedObjects || nameBytes > maxCachedNames {
						dirs = nil
						cacheable = false
					} else {
						dirs[r.dir] = directoryListing{r.stamp, children[r.dir]}
					}
				}
			}
			if r.err != nil && !retry {
				if unread(r.dir, r.err) {
					continue
				}
				return nil, r.err
			}
			for _, e := range r.entries {
				if (fullMetadata || e.mode.IsDir()) && e.id.dev != id.dev {
					return nil, errInventoryMount
				}
				if len(objects) >= maxInventoryObjects {
					return nil, errInventoryBounds
				}
				nameBytes += len(e.rel)
				objects[e.rel] = e.filesystemObject
				children[r.dir] = append(children[r.dir], e.rel)
				if e.mode.IsDir() {
					pending = append(pending, e)
				}
			}
		}
	}
	// What was listed before the refusal is not a whole folder either.
	for _, dir := range slices.Sorted(maps.Keys(unreadable)) {
		if _, exists := objects[dir]; exists {
			forget(dir)
			cacheable = false
		} else {
			delete(unreadable, dir)
		}
	}
	// Sort siblings, then visit subtrees, matching WalkDir without comparing
	// long shared prefixes across the entire repository.
	for _, entries := range children {
		slices.Sort(entries)
	}
	paths := make([]string, 0, len(objects))
	var visit func(string)
	visit = func(rel string) {
		paths = append(paths, rel)
		for _, child := range children[rel] {
			visit(child)
		}
	}
	visit(".")
	inventory := &filesystemInventory{objects: objects, paths: paths, unreadable: unreadable}
	if cacheable {
		inventory.sorted = slices.Clone(paths)
		slices.Sort(inventory.sorted)
		*reuse = directoryListings{objects: objects, paths: paths, sorted: inventory.sorted, dirs: dirs}
		inventory.names = &reuse.names
	}
	return inventory, nil
}

// inventoryMoved reports a failure that says the tree changed, not that it
// cannot be read.
func inventoryMoved(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, errInventoryDirChanged) || errors.Is(err, errInventoryObjectChanged)
}

func inventoryObject(dir string, d os.DirEntry) (filesystemObject, error) {
	info, err := d.Info()
	if errors.Is(err, os.ErrNotExist) && pathContains(desktopBrief, dir) {
		return filesystemObject{}, ErrDesktopBriefChanged
	}
	if err != nil {
		return filesystemObject{}, err
	}
	id, ok := identityOf(info)
	if !ok || info.Mode().Type() != d.Type() {
		return filesystemObject{}, errInventoryObjectChanged
	}
	return filesystemObject{id: id, mode: info.Mode().Type()}, nil
}

// listInventoryDir reads one folder in full. It returns nothing unless every
// entry was still there, so its answer is one a walk could have had.
func listInventoryDir(root, dir string, id fileIdentity, stamped bool) (map[string]filesystemObject, directoryStamp, error) {
	var stamp directoryStamp
	name := filepath.Join(root, dir)
	if stamped {
		stamp = readDirectoryStamp(name, id)
	}
	f, err := openInventoryDir(name, id)
	if err != nil {
		return nil, stamp, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, stamp, err
	}
	objects := make(map[string]filesystemObject, len(entries))
	for _, d := range entries {
		object, err := inventoryObject(dir, d)
		if err != nil {
			return nil, stamp, err
		}
		objects[path.Join(dir, d.Name())] = object
	}
	if stamped && stamp != readDirectoryStamp(name, id) {
		stamp = directoryStamp{}
	}
	return objects, stamp, nil
}

// inventoryOpenStep is a test-only point before a folder is opened.
var inventoryOpenStep func(name string)

func openInventoryDir(name string, expected fileIdentity) (*os.File, error) {
	if inventoryOpenStep != nil {
		inventoryOpenStep(name)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err == nil {
		if id, ok := identityOf(opened); ok && opened.IsDir() && id == expected {
			return f, nil
		}
		err = errInventoryDirChanged
	}
	f.Close()
	return nil, err
}
