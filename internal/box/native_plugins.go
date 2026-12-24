package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// A registration, its marketplace and installed code are one version.
// Approval records hold a manifest, never a second copy of every binary.
func (h personalFolder) plugins() personalFolder {
	h.kind, h.sub = "plugins", "home"
	return h
}

// builtinCounter is a note Claude's own built-in plugins keep for themselves, such as how often one
// ran. It installs nothing and changes with every session, so it is neither asked about nor kept.
var builtinCounter = regexp.MustCompile(`^store/cc-plugin-[\w.-]+_builtin-[0-9a-f]+\.json$`)

func withoutCounters(files map[string]personalFile) map[string]personalFile {
	maps.DeleteFunc(files, func(name string, _ personalFile) bool { return builtinCounter.MatchString(name) })
	return files
}

// pluginCounters is whether a proposal holds such notes and nothing else.
func (h personalFolder) pluginCounters(draft personalDraft) bool {
	manifest, ok := draft.Files["plugins"]
	return h.kind == "plugins" && ok && len(installedPlugins(manifest)) == 0
}

// installedPlugins is a manifest's files without those notes; one that cannot be read keeps a name.
func installedPlugins(manifest personalFile) map[string]string {
	versions := map[string]string{}
	if len(manifest.Data) != 0 && json.Unmarshal(manifest.Data, &versions) != nil {
		return map[string]string{"": ""}
	}
	maps.DeleteFunc(versions, func(name, _ string) bool { return builtinCounter.MatchString(name) })
	return versions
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
	files, err := h.readPersonalFiles(root)
	return withoutCounters(files), err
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
	if loose {
		files = withoutCounters(files)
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
	if maps.Equal(installedPlugins(before.Files["plugins"]), installedPlugins(after["plugins"])) {
		return nil
	}
	if err := h.storePlugins(files, after["plugins"]); err != nil {
		return err
	}
	return h.saveChanges(context.Background(), before, after)
}
