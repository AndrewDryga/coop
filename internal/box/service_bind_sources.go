package box

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// MissingServiceFile is one bind source a service needs and the host does not have.
type MissingServiceFile struct {
	Service string
	Path    string // relative to the repository, with forward slashes
}

// ServiceFilesMissing is a start refused because bind sources of the services it starts do not exist.
// It lists every one, so a person creates them all before the next try. Only the host can: a box
// cannot create a file for a service that runs outside it.
type ServiceFilesMissing struct {
	Missing []MissingServiceFile
}

// Rows is one sentence per missing source, safe to print.
func (e *ServiceFilesMissing) Rows() []string {
	rows := make([]string, len(e.Missing))
	for i, missing := range e.Missing {
		rows[i] = fmt.Sprintf("Service %s needs %s, which does not exist.", ui.SafeInline(missing.Service), ui.SafeInline(missing.Path))
	}
	return rows
}

// Create is what to do about it, without the retry: "Create it on the host".
func (e *ServiceFilesMissing) Create() string {
	if len(e.Missing) == 1 {
		return "Create it on the host"
	}
	return "Create them on the host"
}

func (e *ServiceFilesMissing) Error() string {
	return strings.Join(e.Rows(), "\n") + "\n" + e.Create() + ", then run the command again."
}

func serviceBindPath(file, source string) string {
	if filepath.IsAbs(source) {
		return filepath.Clean(source)
	}
	return filepath.Join(filepath.Dir(file), source)
}

// Inspecting and stopping services must still work after a bind source disappears, or when one is
// spelled where a start cannot mount it. Starts alone require sources, including dependencies of the
// selected services, and their spelling, before contacting Compose. Every missing source is named at
// once (*ServiceFilesMissing), and only by a stat: nothing here opens a source.
func checkServiceBindSources(workspace, file string, data []byte, selected []string) error {
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if err := checkServiceBindSpellings(workspace, file, doc.Services); err != nil {
		return err
	}
	names, err := activeServiceNames(doc, selected)
	if err != nil {
		return err
	}
	var p *project.Project
	var missing []MissingServiceFile
	for _, name := range names {
		for _, volume := range doc.Services[name].Volumes {
			source, _ := bindSourceTarget(volume)
			if !serviceVolumeIsBind(volume, source) {
				continue
			}
			path := serviceBindPath(file, source)
			info, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				row := MissingServiceFile{Service: name, Path: serviceBindRepoPath(workspace, path, source)}
				if !slices.Contains(missing, row) {
					missing = append(missing, row)
				}
				continue
			}
			if err != nil {
				// The cause alone: the whole error also names the absolute host path.
				if failed := (*fs.PathError)(nil); errors.As(err, &failed) {
					err = failed.Err
				}
				return fmt.Errorf("service %q: bind source %q cannot be checked: %w", name, source, err)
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
	if len(missing) != 0 {
		slices.SortFunc(missing, func(a, b MissingServiceFile) int {
			return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.Path, b.Path))
		})
		return &ServiceFilesMissing{Missing: missing}
	}
	return nil
}

// serviceBindRepoPath is how a refusal names a bind source: by its place in the repository, which a
// person can create from the project's folder, and never by the absolute host path. A source with no
// place there keeps the spelling the Compose file gives it.
func serviceBindRepoPath(workspace, path, source string) string {
	rel, err := RepoRelative(workspace, path)
	if err != nil || !filepath.IsLocal(rel) {
		return source
	}
	return filepath.ToSlash(rel)
}

// bindByAnotherPath refuses a bind source that is in the repo but not written as a path inside it, and
// names the spelling to use: the service, the source as written, the spelling.
const bindByAnotherPath = "service %q: bind mount %q reaches the repo by another path — write it as %q"

// checkServiceBindSpellings refuses a bind a start cannot mount: validation accepts a source that
// resolves into the workspace, but the snapshot places each one by its spelling and follows no link, so
// a source that reaches the workspace through a link to it has no place there. Every service counts,
// started or not, because the snapshot rewrites every bind of the file. The roots are the snapshot's
// own (workspaceRoots), so the two cannot disagree, and the refusal names the spelling that works.
func checkServiceBindSpellings(workspace, file string, services map[string]serviceSpec) error {
	file, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	var spelled, root string
	for _, name := range slices.Sorted(maps.Keys(services)) {
		for _, volume := range services[name].Volumes {
			source, _ := bindSourceTarget(volume)
			if !serviceVolumeIsBind(volume, source) {
				continue
			}
			if spelled == "" {
				if spelled, root, err = workspaceRoots(workspace); err != nil {
					return err
				}
			}
			path := serviceBindPath(file, source)
			if _, ok := workspaceSubpath(path, spelled, root); ok {
				continue
			}
			// Reading links is safe here: the answer only words a refusal.
			if real, err := resolveExisting(path); err == nil {
				if spelling, ok := repoBindSpelling(filepath.Dir(file), spelled, root, real); ok {
					return fmt.Errorf(bindByAnotherPath, name, source, spelling)
				}
			}
			return bindOutsideWorkspace(name, source, spelled)
		}
	}
	return nil
}

// repoBindSpelling is how a Compose file in composeDir writes a bind source that resolves to real, when
// real is in the repo: relative to the file's own folder, and opening with a dot so Compose reads a path
// and not a volume's name. It matches folders, not spellings (RepoRelative), so it places a source that
// reaches the repo through a link to it or in another letter case. ok is false outside the repo.
func repoBindSpelling(composeDir, repo, realRepo, real string) (spelling string, ok bool) {
	rel, err := RepoRelative(realRepo, real)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	path := filepath.Join(repo, rel)
	spelling, err = filepath.Rel(composeDir, path)
	if err != nil {
		return path, true // no relative form; the path under the repo is spelled inside it too
	}
	if spelling != "." && spelling != ".." && !strings.HasPrefix(spelling, ".."+string(filepath.Separator)) {
		spelling = "." + string(filepath.Separator) + spelling
	}
	return spelling, true
}

func bindOutsideWorkspace(service, source, workspace string) error {
	return fmt.Errorf("service %q: bind mount %q is not spelled inside the workspace (%s)", service, source, workspace)
}

// workspaceRoots is the workspace as spelled and as resolved: the two roots a bind source may be spelled
// under (workspaceSubpath).
func workspaceRoots(workspace string) (spelled, root string, err error) {
	spelled, err = filepath.Abs(workspace)
	if err != nil {
		return "", "", err
	}
	root, err = filepath.EvalSymlinks(spelled)
	if err != nil {
		return "", "", fmt.Errorf("resolve the workspace for its services: %w", err)
	}
	return spelled, root, nil
}

// serviceWorkspaceVolume is the volume every private Compose snapshot adds: a local volume bound to the
// canonical workspace, which each repository bind becomes a subpath of (composeSourceSnapshot). Compose names
// it after the project (<project>_v2_coop-workspace), so each Compose project, a session's or a loop's
// included, has its own, and it goes with the project's volumes. The name is Coop's: a project's file
// may not declare or use it (checkReservedVolumes).
// Change the logical source to replace old containers once. Reusing the
// old public name with new driver options prompts to destroy the volume.
const legacyWorkspaceVolume = "coop-workspace"
const serviceWorkspaceVolume = "v2_" + legacyWorkspaceVolume

// Compose 2.26 converts a local volume with exactly "bind" into a
// short bind, losing the requested subdirectory. Spell out the local
// driver's default rw. Each service mount still has its own read_only.
const serviceVolumeOptions = "bind,rw"

// composeSourceSnapshot is the file Compose runs instead of the project's own. Every bind becomes a subpath
// of serviceWorkspaceVolume, so Docker itself resolves the path under the workspace each time it starts
// the container, a restart included (Docker Engine 26 or later): it follows a link that stays inside and
// refuses one that leads out. The subpath is the declared source's place in the workspace, worked out
// from its spelling alone, as Compose does (relative to the file's folder), and never by following a
// link: a link read here would be read again by nobody, and a box can swap one between the check and this
// snapshot. A plain bind would be resolved by whatever path was there at each start. A source spelled
// outside the workspace is refused: a start checks the spelling first (checkServiceBindSpellings), and
// the mounts Coop adds itself (decoys, guard control) live in its own override files, not here. nocopy
// keeps an image's files out of an empty source folder. Approval and secret shadowing keep reading the
// original bytes. file must be absolute.
//
// inspect is for a snapshot nothing starts from (port discovery, teardown). Such a source is then left
// out of it, never kept as a bind, so stopping services does not depend on how a source is spelled.
func composeSourceSnapshot(workspace, file string, data []byte, inspect bool, view *serviceView) ([]byte, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	spelled, root, err := workspaceRoots(workspace)
	if err != nil {
		return nil, err
	}
	services, _ := doc["services"].(map[string]any)
	mounted, omitted, private := false, false, false
	for name, value := range services {
		service, _ := value.(map[string]any)
		volumes, _ := service["volumes"].([]any)
		kept := volumes[:0]
		for _, entry := range volumes {
			source, target := bindSourceTarget(entry)
			if !serviceVolumeIsBind(entry, source) {
				kept = append(kept, entry)
				continue
			}
			rel, ok := workspaceSubpath(serviceBindPath(file, source), spelled, root)
			if !ok && inspect {
				omitted = true
				continue
			}
			if !ok {
				return nil, bindOutsideWorkspace(name, source, spelled)
			}
			_, writable := serviceVolumeTargetAccess(entry)
			options := map[string]any{"nocopy": true}
			if rel != "." {
				options["subpath"] = composeLiteral(filepath.ToSlash(rel))
			}
			volume := serviceWorkspaceVolume
			if view != nil && writable && slices.Contains(view.Sources.Sockets, rel) {
				// Connecting to a Unix socket needs no mount write access.
				writable = false
			}
			if view != nil && writable && !slices.Contains(view.opened[name], filepath.ToSlash(rel)) {
				volume = serviceSourceVolume
				private = true
			} else {
				mounted = true
			}
			kept = append(kept, map[string]any{"type": "volume", "source": volume, "target": target, "read_only": !writable, "volume": options})
		}
		if len(kept) < len(volumes) {
			service["volumes"] = kept
		}
	}
	if !mounted && !omitted && !private {
		return data, nil
	}
	if mounted || private {
		declared, _ := doc["volumes"].(map[string]any)
		if declared == nil {
			declared = map[string]any{}
		}
		if _, taken := declared[serviceWorkspaceVolume]; taken {
			return nil, fmt.Errorf("the volume name %q is co:op's own", serviceWorkspaceVolume)
		}
		if mounted {
			declared[serviceWorkspaceVolume] = map[string]any{"driver": "local", "driver_opts": map[string]any{"type": "none", "o": serviceVolumeOptions, "device": composeLiteral(root)}}
		}
		if private {
			if _, taken := declared[serviceSourceVolume]; taken {
				return nil, errors.New("reserved service source volume")
			}
			// Keep an existing relay's exact volume and private edits. An
			// external reference carries no driver options for Compose to
			// rewrite. Only use it after checking the bound daemon's volume.
			if view.legacyVolume {
				declared[serviceSourceVolume] = map[string]any{"name": view.volume(), "external": true}
			} else {
				declared[serviceSourceVolume] = map[string]any{"name": view.volume(), "driver": "local", "driver_opts": map[string]any{"type": "none", "o": serviceVolumeOptions, "device": composeLiteral(view.workspace())}}
			}
		}
		doc["volumes"] = declared
	}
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

func activeServiceNames(doc composeDoc, selected []string) ([]string, error) {
	if len(selected) == 0 {
		for name, service := range doc.Services {
			if profiles, ok := service.Profiles.([]any); ok && len(profiles) > 0 {
				continue
			}
			selected = append(selected, name)
		}
		slices.Sort(selected)
	}
	return serviceClosure(doc.Services, selected, true)
}
