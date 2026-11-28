package box

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/project"
)

func serviceBindPath(file, source string) string {
	if filepath.IsAbs(source) {
		return filepath.Clean(source)
	}
	return filepath.Join(filepath.Dir(file), source)
}

// Inspecting and stopping services must still work after a bind source disappears. Starts alone
// require sources, including dependencies of the selected services, before contacting Compose.
func checkServiceBindSources(workspace, file string, data []byte, selected []string) error {
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if len(selected) == 0 {
		for name, service := range doc.Services {
			if profiles, ok := service.Profiles.([]any); ok && len(profiles) > 0 {
				continue
			}
			selected = append(selected, name)
		}
		slices.Sort(selected)
	}
	names, err := composeServiceClosure(doc.Services, selected)
	if err != nil {
		return err
	}
	var p *project.Project
	for _, name := range names {
		for _, volume := range doc.Services[name].Volumes {
			source, _ := bindSourceTarget(volume)
			if !serviceVolumeIsBind(volume, source) {
				continue
			}
			path := serviceBindPath(file, source)
			info, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("service %q: bind source %q must already exist — create it before starting services: %w", name, source, err)
			}
			if info.Mode().IsRegular() {
				continue
			}
			// A directory, or a Unix socket a service shares (which Compose validation accepts), may be
			// bound unless the project declares this path as one that must be a real file. Anything
			// else, such as a device or a named pipe, must be a regular file.
			if !info.IsDir() && info.Mode()&os.ModeSocket == 0 {
				return fmt.Errorf("service %q: bind source %q must be a regular file", name, source)
			}
			// Frozen controller stacks cannot bind the checkout and must not depend on its mutable
			// project config, so only these binds read the request list.
			if p == nil {
				p, err = project.Load(workspace)
				if err != nil {
					return err
				}
			}
			for _, request := range p.Services.RequireRealFiles {
				if SameFolder(filepath.Join(workspace, filepath.FromSlash(request)), path) {
					return fmt.Errorf("service %q: bind source %q must be a regular file", name, source)
				}
			}
		}
	}
	return nil
}

// serviceWorkspaceVolume is the volume every private Compose snapshot adds: a local volume bound to the
// canonical workspace, which each repository bind becomes a subpath of (composeSnapshot). Compose names
// it after the project (<project>_coop-workspace), so each Compose project, a session's or a loop's
// included, has its own, and it goes with the project's volumes. The name is Coop's: a project's file
// may not declare or use it (checkReservedVolumes).
const serviceWorkspaceVolume = "coop-workspace"

// composeSnapshot is the file Compose runs instead of the project's own. Every bind becomes a subpath
// of serviceWorkspaceVolume, so Docker itself resolves the path under the workspace each time it starts
// the container, a restart included (Docker Engine 26 or later): it follows a link that stays inside and
// refuses one that leads out. The subpath is the declared source's place in the workspace, worked out
// from its spelling alone, as Compose does (relative to the file's folder), and never by following a
// link: a link read here would be read again by nobody, and a box can swap one between the check and this
// snapshot. A plain bind would be resolved by whatever path was there at each start. A source spelled
// outside the workspace is refused: validation keeps them out of a project's file, and the mounts Coop
// adds itself (decoys, guard control) live in its own override files, not here. nocopy keeps an image's
// files out of an empty source folder. Approval and secret shadowing keep reading the original bytes.
// file must be absolute.
func composeSnapshot(workspace, file string, data []byte) ([]byte, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	spelled, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(spelled)
	if err != nil {
		return nil, fmt.Errorf("resolve the workspace for its services: %w", err)
	}
	services, _ := doc["services"].(map[string]any)
	changed := false
	for name, value := range services {
		service, _ := value.(map[string]any)
		volumes, _ := service["volumes"].([]any)
		for i, entry := range volumes {
			source, target := bindSourceTarget(entry)
			if !serviceVolumeIsBind(entry, source) {
				continue
			}
			rel, ok := workspaceSubpath(serviceBindPath(file, source), spelled, root)
			if !ok {
				return nil, fmt.Errorf("service %q: bind mount %q is not spelled inside the workspace (%s)", name, source, spelled)
			}
			_, writable := serviceVolumeTargetAccess(entry)
			options := map[string]any{"nocopy": true}
			if rel != "." {
				options["subpath"] = composeLiteral(filepath.ToSlash(rel))
			}
			volumes[i] = map[string]any{"type": "volume", "source": serviceWorkspaceVolume, "target": target, "read_only": !writable, "volume": options}
			changed = true
		}
	}
	if !changed {
		return data, nil
	}
	declared, _ := doc["volumes"].(map[string]any)
	if declared == nil {
		declared = map[string]any{}
	}
	if _, taken := declared[serviceWorkspaceVolume]; taken {
		return nil, fmt.Errorf("the volume name %q is Coop's own", serviceWorkspaceVolume)
	}
	declared[serviceWorkspaceVolume] = map[string]any{"driver": "local", "driver_opts": map[string]any{"type": "none", "o": "bind", "device": composeLiteral(root)}}
	doc["volumes"] = declared
	return yaml.Marshal(doc)
}

// workspaceSubpath is path's place in the workspace by spelling alone: under the workspace as spelled
// or as resolved (an absolute source may name either), "." for the root itself, or ok false outside.
func workspaceSubpath(path string, roots ...string) (string, bool) {
	path = filepath.Clean(path)
	for _, root := range roots {
		if rel, err := filepath.Rel(root, path); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return rel, true
		}
	}
	return "", false
}

// composeLiteral keeps a path Compose would otherwise interpolate: a folder may be named with a "$".
func composeLiteral(value string) string { return strings.ReplaceAll(value, "$", "$$") }
