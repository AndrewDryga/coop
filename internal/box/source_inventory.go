package box

import (
	"errors"
	"io"
	"maps"
	"path/filepath"
)

// One live editor owns the inventory. Never reuse host rules, remembered
// identities or sharing decisions, which can change without directory edits.
type directoryListings struct {
	objects       map[string]filesystemObject
	paths, sorted []string
	dirs          []directoryListing
}

type directoryListing struct {
	rel   string
	stamp directoryStamp
	count int
}

// A normal save either edits in place or atomically replaces a regular
// file. Recheck every directory, including hidden descendants. A different
// tree shape or uncertain result takes the full inventory path.
func (c *directoryListings) refresh(root string) *filesystemInventory {
	if c.objects == nil {
		return nil
	}
	objects := c.objects
	copied := false
	for i, d := range c.dirs {
		name := filepath.Join(root, d.rel)
		id := c.objects[d.rel].id
		stamp := readDirectoryStamp(name, id)
		if stamp == (directoryStamp{}) {
			return nil
		}
		if stamp == d.stamp {
			continue
		}
		if d.count > 256 {
			return nil
		}
		dir, err := openInventoryDir(name, id)
		if err != nil {
			return nil
		}
		entries, err := dir.ReadDir(d.count + 1)
		if err == nil {
			_, err = dir.ReadDir(1)
		}
		dir.Close()
		if len(entries) != d.count || !errors.Is(err, io.EOF) {
			return nil
		}
		for _, entry := range entries {
			rel := filepath.Join(d.rel, entry.Name())
			old, ok := objects[rel]
			if !ok || old.mode != entry.Type() {
				return nil
			}
			info, err := entry.Info()
			if err != nil || info.Mode().Type() != old.mode {
				return nil
			}
			now, ok := identityOf(info)
			if !ok || now.dev != id.dev {
				return nil
			}
			if old.id == now {
				continue
			}
			if !old.mode.IsRegular() {
				return nil
			}
			if !copied {
				objects = maps.Clone(objects)
				copied = true
			}
			objects[rel] = filesystemObject{id: now}
		}
		if readDirectoryStamp(name, id) != stamp {
			return nil
		}
		c.dirs[i].stamp = stamp
	}
	c.objects = objects
	return &filesystemInventory{objects: objects, paths: c.paths, sorted: c.sorted}
}
