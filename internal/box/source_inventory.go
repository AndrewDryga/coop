package box

import (
	"errors"
	"io"
	"maps"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// One live editor owns the inventory. Never reuse host rules, remembered
// identities or sharing decisions, which can change without directory edits.
type directoryListings struct {
	objects       map[string]filesystemObject
	paths, sorted []string
	dirs          map[string]directoryListing
	names         shadowpath.BuiltinNames
}

type directoryListing struct {
	stamp    directoryStamp
	children []string
}

// A normal save either edits in place or atomically replaces a regular
// file. Recheck every directory, including hidden descendants. A different
// tree shape or uncertain result requires walking the tree again.
func (c *directoryListings) refresh(root string) *filesystemInventory {
	if c.objects == nil {
		return nil
	}
	objects := c.objects
	copied := false
	changed := map[string]directoryListing{}
	for parent, d := range c.dirs {
		name := filepath.Join(root, parent)
		id := c.objects[parent].id
		stamp := readDirectoryStamp(name, id)
		if stamp == (directoryStamp{}) {
			return nil
		}
		if stamp == d.stamp {
			continue
		}
		if len(d.children) > 256 {
			return nil
		}
		dir, err := openInventoryDir(name, id)
		if err != nil {
			return nil
		}
		entries, err := dir.ReadDir(len(d.children) + 1)
		if err == nil {
			_, err = dir.ReadDir(1)
		}
		dir.Close()
		if len(entries) != len(d.children) || !errors.Is(err, io.EOF) {
			return nil
		}
		for _, entry := range entries {
			rel := filepath.Join(parent, entry.Name())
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
		d.stamp = stamp
		changed[parent] = d
	}
	// A later directory can force a new walk. Publish the stamps and
	// identities together only once all directories passed.
	maps.Copy(c.dirs, changed)
	c.objects = objects
	return &filesystemInventory{objects: objects, paths: c.paths, sorted: c.sorted, names: &c.names}
}
