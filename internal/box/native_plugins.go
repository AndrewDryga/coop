package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// A registration, its marketplace and installed code are one version.
// Approval records hold a manifest, never a second copy of every binary.
func (h personalFolder) plugins() personalFolder {
	h.kind, h.sub = "plugins", "home"
	return h
}

func pluginManifest(files map[string]personalFile) map[string]personalFile {
	if len(files) == 0 {
		return nil
	}
	versions := make(map[string]string, len(files))
	for name, file := range files {
		versions[name] = file.version(true)
	}
	data, _ := json.Marshal(versions)
	return map[string]personalFile{"plugins": {Data: data}}
}

func (h personalFolder) pluginPath(manifest personalFile) string {
	return filepath.Join(h.dir, "plugin-tree-"+manifest.version(true))
}

func (h personalFolder) pluginFiles(parent *os.File) (map[string]personalFile, error) {
	root, err := safefile.OpenDir(parent, "plugins")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return h.readPersonalFiles(root)
}

func (h personalFolder) checkedPlugins(manifest personalFile, loose bool) (map[string]personalFile, error) {
	parent, err := safefile.OpenRoot(h.dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	path := filepath.Base(h.pluginPath(manifest))
	if loose {
		path = "home/plugins"
	}
	dir, err := safefile.OpenDir(parent, path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	files, err := h.readPersonalFiles(dir)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(pluginManifest(files)["plugins"].Data, manifest.Data) {
		return nil, ErrHostFilesChanged
	}
	return files, nil
}

func (h personalFolder) storePlugins(files map[string]personalFile, manifest personalFile) error {
	if len(files) == 0 {
		return nil
	}
	target := h.pluginPath(manifest)
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		temp, err := os.MkdirTemp(h.dir, "pending-plugins-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		if err := seedPersonalFiles(temp, files); err != nil {
			return err
		}
		if err := os.Rename(temp, target); err != nil && !os.IsExist(err) {
			return err
		}
	}
	_, err := h.checkedPlugins(manifest, false)
	return err
}

func (h personalFolder) launchPlugins(dir string) (personalSnapshot, error) {
	before, err := h.read()
	if err != nil {
		return before, err
	}
	manifest, ok := before.Files["plugins"]
	if !ok {
		return before, nil
	}
	files, err := h.checkedPlugins(manifest, false)
	if err != nil {
		return before, fmt.Errorf("check approved plugins: %w", err)
	}
	return before, seedPersonalFiles(filepath.Join(dir, "plugins"), files)
}

func (h personalFolder) savePlugins(dir string, before personalSnapshot) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	files, err := h.pluginFiles(root)
	if err != nil {
		return err
	}
	after := pluginManifest(files)
	if bytes.Equal(before.Files["plugins"].Data, after["plugins"].Data) {
		return nil
	}
	if err := h.storePlugins(files, after["plugins"]); err != nil {
		return err
	}
	return h.saveChanges(context.Background(), before, after)
}
