package box

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/AndrewDryga/coop/internal/shadowpath"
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
}

func filesystemObjects(root string) (*filesystemInventory, error) {
	return inventoryFilesystem(root, true, nil)
}

// The APFS final check needs every name and every directory identity, but pinned
// objects already protect new public aliases. Other backends use full metadata.
func inventoryFilesystem(root string, fullMetadata bool, reuse *directoryListings) (*filesystemInventory, error) {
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
			emit(result{dir: dir, err: err, last: true})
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
				info, err := d.Info()
				var identity fileIdentity
				if err == nil {
					var ok bool
					if identity, ok = identityOf(info); !ok || info.Mode().Type() != d.Type() {
						err = errors.New("filesystem object identity changed during inventory")
					}
				}
				if errors.Is(err, os.ErrNotExist) && pathContains(desktopBrief, dir) {
					err = ErrDesktopBriefChanged
				}
				if err != nil {
					r.err, r.last = err, true
					break
				}
				r.entries = append(r.entries, entry{rel, filesystemObject{id: identity, mode: info.Mode().Type()}})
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
	for len(pending) > 0 || active > 0 {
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
			if r.last {
				active--
				if cacheable {
					if r.stamp == (directoryStamp{}) || len(objects) > maxCachedObjects || nameBytes > maxCachedNames {
						dirs = nil
						cacheable = false
					} else {
						dirs[r.dir] = directoryListing{r.stamp, children[r.dir]}
					}
				}
			}
			if r.err != nil {
				return nil, r.err
			}
			for _, e := range r.entries {
				if (fullMetadata || e.mode.IsDir()) && e.id.dev != id.dev {
					return nil, errors.New("filesystem admission cannot cross a mounted filesystem")
				}
				if len(objects) >= 1_000_000 {
					return nil, errors.New("filesystem inventory exceeds admission bounds")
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
	inventory := &filesystemInventory{objects: objects, paths: paths}
	if cacheable {
		inventory.sorted = slices.Clone(paths)
		slices.Sort(inventory.sorted)
		*reuse = directoryListings{objects: objects, paths: paths, sorted: inventory.sorted, dirs: dirs}
		inventory.names = &reuse.names
	}
	return inventory, nil
}

func openInventoryDir(name string, expected fileIdentity) (*os.File, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err == nil {
		if id, ok := identityOf(opened); ok && opened.IsDir() && id == expected {
			return f, nil
		}
		err = errors.New("filesystem directory changed during inventory")
	}
	f.Close()
	return nil, err
}
