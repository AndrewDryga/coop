package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

// DockerHostPath translates Docker Desktop's VM spelling of a Mac share.
// Bind inventories must compare the local names before coalescing holders.
func DockerHostPath(source string) string {
	if goruntime.GOOS == "darwin" && strings.HasPrefix(source, "/host_mnt/") {
		return strings.TrimPrefix(source, "/host_mnt")
	}
	return source
}

// MountHolder is a container that mounts a host path: its name, and the folder it works in, which
// for a box is the project it was started in.
type MountHolder struct {
	Container  string
	WorkingDir string
}

// mountHolderFormat is what MountSourcesByLabel inspects of each container.
const mountHolderFormat = `{"ID":{{json .Id}},"Name":{{json .Name}},"WorkingDir":{{json .Config.WorkingDir}},"Mounts":{{json .Mounts}}}`

// inspectBatch is how many containers one inspect names, which bounds its arguments and its output.
const inspectBatch = 32

// inspectListed hands add the line args' --format prints for each container of ids, which list has
// just listed. It inspects them together, and one by one when that fails or its answer is not one
// line for each id, in order, that idOf says is that container's: a container removed since the
// listing fails the whole call, and only asking in turn tells that from a failure.
//
// A container that cannot be inspected is an error, unless it is gone. The inspect's wording proves
// nothing (Docker 29 changed it), so only the same listing, run again and no longer showing its id,
// does. Another container that shares the short id stays listed and keeps the error.
func (r Runtime) inspectListed(ctx context.Context, ids, args []string, list func() ([]string, error),
	inspect func(args ...string) ([]byte, error), idOf func(line []byte) string, add func(id string, line []byte) error) error {
	for batch := range slices.Chunk(ids, inspectBatch) {
		if lines := inspectTogether(batch, args, inspect, idOf); lines != nil {
			for i, line := range lines {
				if err := add(batch[i], line); err != nil {
					return err
				}
			}
			continue
		}
		for _, id := range batch {
			one := append(slices.Clone(args), id)
			out, err := inspect(one...)
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				} else {
					remaining, listErr := list()
					if listErr == nil && !slices.Contains(remaining, id) {
						continue
					}
					err = errors.Join(err, listErr)
				}
				return fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(one, " "), commandOutputError(err, out))
			}
			if err := add(id, bytes.TrimSpace(out)); err != nil {
				return err
			}
		}
	}
	return nil
}

// inspectTogether returns each container's line from one inspect of ids, or nil when they must be
// asked one by one.
func inspectTogether(ids, args []string, inspect func(args ...string) ([]byte, error), idOf func(line []byte) string) [][]byte {
	if len(ids) < 2 {
		return nil
	}
	out, err := inspect(append(slices.Clone(args), ids...)...)
	if err != nil {
		return nil
	}
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if len(lines) != len(ids) {
		return nil
	}
	for i, line := range lines {
		if ids[i] == "" || !strings.HasPrefix(idOf(line), ids[i]) { // a listing prints short ids
			return nil
		}
	}
	return lines
}

// MountSourcesByLabel returns the host paths mounted into every container
// matching key=value, running or stopped, each with one container that mounts it.
//
// It exists so cleanup can ask "is this path in use?" instead of "is this path
// old?". Age is a guess about a box's lifetime; a mount is a fact about it.
//
// A query or inspect failure is an error, never an empty result. An empty
// result means "nothing is mounted", and a caller that deletes what is not
// mounted would take a transient docker failure as permission to delete
// everything. The one failure that is no error is a container removed between
// the listing and its inspect: it mounts nothing any more.
//
// A runtime frozen by FreezeCompose lists its one daemon through that daemon's socket, never the
// current Docker context, and fails unless the daemon answering there is still the frozen one when
// the listing is done: a caller that judges files by one daemon's word needs all of it from there.
func (r Runtime) MountSourcesByLabel(
	ctx context.Context,
	key, value string,
) (map[string]MountHolder, error) {
	if r.kind() == runtimeAppleContainer {
		_, holders, err := r.appleBindings(ctx, map[string]string{key: value}, true, false)
		return holders, err
	}
	filter := "label=" + key + "=" + value
	list := func() ([]string, error) { return r.containerIDsContext(ctx, true, filter) }
	inspect := func(args ...string) ([]byte, error) { return contextCommand(ctx, r.Name, args...).CombinedOutput() }
	var docker *Docker
	if r.composeEndpoint != "" {
		var err error
		if docker, err = bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false); err != nil {
			return nil, fmt.Errorf("bind the frozen Docker daemon: %w", err)
		}
		defer docker.Close()
		list = func() ([]string, error) {
			out, err := docker.output(ctx, 1<<20, "ps", "-q", "-a", "--filter", filter)
			return strings.Fields(string(out)), err
		}
		inspect = func(args ...string) ([]byte, error) { return docker.output(ctx, 4<<20, args...) }
	}
	ids, err := list()
	if err != nil {
		return nil, fmt.Errorf("list matching containers: %w", err)
	}
	type holderRecord struct {
		ID         string `json:"ID"`
		Name       string `json:"Name"`
		WorkingDir string `json:"WorkingDir"`
		Mounts     []struct {
			Source string `json:"Source"`
		} `json:"Mounts"`
	}
	sources := make(map[string]MountHolder)
	add := func(id string, line []byte) error {
		var record holderRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return fmt.Errorf("decode mounts for container %s: %w", id, err)
		}
		holder := MountHolder{Container: strings.TrimPrefix(record.Name, "/"), WorkingDir: record.WorkingDir}
		for _, mount := range record.Mounts {
			if mount.Source != "" {
				// For cleanup, count both spellings as in use.
				sources[mount.Source] = holder
				sources[DockerHostPath(mount.Source)] = holder
			}
		}
		return nil
	}
	idOf := func(line []byte) string {
		var record holderRecord
		_ = json.Unmarshal(line, &record)
		return record.ID
	}
	if err := r.inspectListed(ctx, ids, []string{"inspect", "--format", mountHolderFormat}, list, inspect, idOf, add); err != nil {
		return nil, err
	}
	if docker != nil {
		if err := docker.Verify(ctx); err != nil {
			return nil, err
		}
	}
	return sources, nil
}

// RunningWritableBindSourcesByLabels inventories live Compose sidecars that can replace host
// paths while Coop validates a new launch. Named-volume backing paths are not repository writes.
func (r Runtime) RunningWritableBindSourcesByLabels(ctx context.Context, labels map[string]string) ([]string, error) {
	mounts, err := r.BindMountsByLabels(ctx, labels, false, true)
	if err != nil {
		return nil, err
	}
	sources := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		sources = append(sources, mount.Source)
	}
	return sources, nil
}

// BindMount records whether every observed container using this source was created/exited.
// An unresolved live bind may retain an inode even after its source name disappears.
type BindMount struct {
	Source  string
	Stopped bool
	// Container is one container that binds Source, by its short ID, so a refusal can name it.
	Container string
}

// BindMountsByLabels retains lifecycle evidence from the same complete mount observation.
// Other runtimes cannot prove stopped custody and conservatively leave Stopped false.
func (r Runtime) BindMountsByLabels(ctx context.Context, labels map[string]string, all, writable bool) ([]BindMount, error) {
	if r.kind() == runtimeAppleContainer {
		binds, _, err := r.appleBindings(ctx, labels, all, writable)
		return binds, err
	}
	var docker *Docker
	if r.kind() == runtimeDocker && (r.composeEndpoint != "" || all) {
		var err error
		docker, err = bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
		if err != nil {
			return nil, fmt.Errorf("bind running service inventory: %w", err)
		}
		defer docker.Close()
	}
	filters := make([]string, 0, len(labels))
	for key, value := range labels {
		filter := "label=" + key
		if value != "" {
			filter += "=" + value
		}
		filters = append(filters, filter)
	}
	sort.Strings(filters)
	// Containers come and go while this runs, and an inspect's wording proves nothing, so only this
	// listing, run again and no longer showing one, proves a container gone (MountSourcesByLabel).
	list := func() ([]string, error) { return r.containerIDsContext(ctx, all, filters...) }
	if docker != nil {
		args := []string{"ps", "-q", "--no-trunc"}
		if all {
			args = append(args, "-a")
		}
		for _, filter := range filters {
			args = append(args, "--filter", filter)
		}
		list = func() ([]string, error) {
			out, err := docker.output(ctx, 1<<20, args...)
			return strings.Fields(string(out)), err
		}
	}
	ids, err := list()
	if err != nil {
		return nil, fmt.Errorf("list running Compose containers: %w", err)
	}
	seen := map[string]bool{}
	holders := map[string]string{}
	if docker != nil {
		if err := docker.Verify(ctx); err != nil {
			return nil, err
		}
		if err := docker.collectBindSources(ctx, ids, writable, seen, holders, list); err != nil {
			return nil, err
		}
		ids = nil
	}
	var volumes []volumeMount
	for _, id := range ids {
		args := []string{"inspect", "--format", `{"Mounts":{{json .Mounts}},"Requested":{{json (index .HostConfig "Mounts")}}}`, id}
		out, err := contextCommand(ctx, r.Name, args...).CombinedOutput()
		if err != nil {
			if ctx.Err() == nil {
				if remaining, listErr := list(); listErr == nil && !slices.Contains(remaining, id) {
					continue // removed after the listing: it binds nothing now
				}
			}
			return nil, fmt.Errorf("inspect running Compose container %s: %w", id, commandOutputError(err, out))
		}
		var record struct {
			Mounts []struct {
				Type   string `json:"Type"`
				Name   string `json:"Name"`
				Source string `json:"Source"`
				Target string `json:"Destination"`
				Driver string `json:"Driver"`
				RW     bool   `json:"RW"`
			} `json:"Mounts"`
			Requested []requestedMount `json:"Requested"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &record); err != nil {
			return nil, fmt.Errorf("decode running Compose mounts for %s: %w", id, err)
		}
		for _, mount := range record.Mounts {
			if mount.Type == "volume" && (!writable || mount.RW) && mount.Driver == "local" && mount.Name != "" {
				volumes = append(volumes, volumeMount{name: mount.Name, subpath: requestedSubpath(record.Requested, mount.Name, mount.Target), container: id})
			}
			if mount.Type == "bind" && (!writable || mount.RW) && mount.Source != "" {
				mount.Source = DockerHostPath(mount.Source)
				seen[mount.Source] = false
				if holders[mount.Source] == "" {
					holders[mount.Source] = id
				}
			}
		}
	}
	if len(volumes) > 0 {
		run := func(args ...string) ([]byte, error) { return contextCommand(ctx, r.Name, args...).Output() }
		if err := addVolumeBinds(volumes, run, func(source string, mount volumeMount) {
			seen[source] = false
			if holders[source] == "" {
				holders[source] = mount.container
			}
		}); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(seen))
	for source := range seen {
		keys = append(keys, source)
	}
	sort.Strings(keys)
	out := make([]BindMount, 0, len(keys))
	for _, source := range keys {
		out = append(out, BindMount{Source: source, Stopped: seen[source], Container: shortContainerID(holders[source])})
	}
	return out, nil
}

// Batch process startup, not custody checks: every full ID must yield exactly one mount record, or
// be gone by the listing, run again (list). Streaming keeps the existing per-container limit without
// imposing it on the whole inventory.
func (d *Docker) collectBindSources(ctx context.Context, ids []string, writable bool, sources map[string]bool, holders map[string]string, list func() ([]string, error)) error {
	const batchSize = 32
	const mountsLimit = 1 << 20
	var volumes []volumeMount
	listed := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !dockerHexID(id) || listed[id] {
			return fmt.Errorf("container inventory contains an invalid or repeated identity")
		}
		listed[id] = true
	}
	for start := 0; start < len(ids); start += batchSize {
		if err := d.Verify(ctx); err != nil {
			return err
		}
		batch := ids[start:min(start+batchSize, len(ids))]
		expected := make(map[string]bool, len(batch))
		for _, id := range batch {
			expected[id] = true
		}
		args := append([]string{"inspect", "--type", "container", "--format", `{"ID":{{json .Id}},"Status":{{json .State.Status}},"Mounts":{{json .Mounts}},"Requested":{{json (index .HostConfig "Mounts")}}}`}, batch...)
		err := d.read(ctx, 15*time.Second, func(reader io.Reader) error {
			scanner := bufio.NewScanner(reader)
			scanner.Buffer(make([]byte, 4096), mountsLimit+256)
			for scanner.Scan() {
				var record struct {
					ID        string          `json:"ID"`
					Status    string          `json:"Status"`
					Mounts    json.RawMessage `json:"Mounts"`
					Requested json.RawMessage `json:"Requested"`
				}
				decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&record); err != nil {
					return fmt.Errorf("container mount inventory is malformed")
				}
				if decoder.Decode(new(any)) != io.EOF || !expected[record.ID] || len(record.Mounts) == 0 || len(record.Mounts) > mountsLimit {
					return fmt.Errorf("container mount inventory is incomplete or mismatched")
				}
				delete(expected, record.ID)
				switch record.Status {
				case "created", "exited", "running", "paused", "restarting", "removing", "dead":
				default:
					return fmt.Errorf("container lifecycle inventory is incomplete")
				}
				var mounts []struct {
					Type   string `json:"Type"`
					Name   string `json:"Name"`
					Source string `json:"Source"`
					Target string `json:"Destination"`
					Driver string `json:"Driver"`
					RW     *bool  `json:"RW"`
				}
				var requested []requestedMount
				if err := json.Unmarshal(record.Mounts, &mounts); err != nil || len(record.Requested) > 0 && json.Unmarshal(record.Requested, &requested) != nil {
					return fmt.Errorf("container mount inventory is malformed")
				}
				stopped := record.Status == "created" || record.Status == "exited"
				for _, mount := range mounts {
					if mount.Type == "volume" && mount.Driver == "local" && mount.Name != "" && mount.RW != nil && (!writable || *mount.RW) {
						volumes = append(volumes, volumeMount{name: mount.Name, subpath: requestedSubpath(requested, mount.Name, mount.Target), container: record.ID, stopped: stopped})
					}
					if mount.Type != "bind" {
						continue
					}
					if mount.RW == nil || mount.Source == "" {
						return fmt.Errorf("container bind inventory is incomplete")
					}
					if !writable || *mount.RW {
						stopped := record.Status == "created" || record.Status == "exited"
						mount.Source = DockerHostPath(mount.Source)
						if previous, exists := sources[mount.Source]; exists {
							stopped = stopped && previous
						}
						sources[mount.Source] = stopped
						if holders[mount.Source] == "" {
							holders[mount.Source] = record.ID
						}
					}
				}
			}
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("container mount inventory could not be read within its bound")
			}
			return nil
		}, args...)
		if len(expected) != 0 && errors.As(err, new(dockerFailure)) {
			// docker inspect fails for a container removed after the listing, as Compose projects and
			// test suites do all the time. One gone binds nothing, so the batch stands once the
			// listing no longer shows any container it is missing.
			remaining, listErr := list()
			err = listErr
			for _, id := range remaining {
				if expected[id] {
					err = fmt.Errorf("container mount inventory is incomplete") // still listed, so its record is owed
				}
			}
			if err == nil {
				clear(expected)
			}
		}
		if err == nil && len(expected) != 0 {
			err = fmt.Errorf("container mount inventory is incomplete")
		}
		if err != nil {
			return fmt.Errorf("inspect container mount inventory: %w", err)
		}
		if err := d.Verify(ctx); err != nil {
			return err
		}
	}
	if len(volumes) > 0 {
		run := func(args ...string) ([]byte, error) { return d.output(ctx, 4<<20, args...) }
		err := addVolumeBinds(volumes, run, func(source string, mount volumeMount) {
			stopped := mount.stopped
			if previous, exists := sources[source]; exists {
				stopped = stopped && previous
			}
			sources[source] = stopped
			if holders[source] == "" {
				holders[source] = mount.container
			}
		})
		if err != nil {
			return err
		}
	}
	return d.Verify(ctx)
}

// volumeMount is a container's mount of a local volume, which is a bind in all but name when the volume
// is bound to a host folder: Coop's own workspace volume, for one, which every repository bind of a
// service start is a subpath of.
type volumeMount struct {
	name, subpath, container string
	stopped                  bool
}

// requestedMount is one of the mounts a container was created with (HostConfig.Mounts). Only it keeps a
// volume's subpath: the observed mount names the volume's own folder.
type requestedMount struct {
	Type          string `json:"Type"`
	Source        string `json:"Source"`
	Target        string `json:"Target"`
	VolumeOptions *struct {
		Subpath string `json:"Subpath"`
	} `json:"VolumeOptions"`
}

func requestedSubpath(requested []requestedMount, name, target string) string {
	for _, mount := range requested {
		if mount.Type == "volume" && mount.Source == name && mount.Target == target && mount.VolumeOptions != nil {
			return mount.VolumeOptions.Subpath
		}
	}
	return ""
}

// addVolumeBinds reports each volume mount whose volume is bound to a host folder as the host path it
// reaches: the folder, then the subpath. It reads every such volume once. A volume removed since the
// containers were read is gone only when a fresh volume listing no longer shows it, as a container is
// (MountSourcesByLabel); anything else fails the whole inventory.
func addVolumeBinds(mounts []volumeMount, run func(args ...string) ([]byte, error), add func(source string, mount volumeMount)) error {
	var names []string
	for _, mount := range mounts {
		if !slices.Contains(names, mount.name) {
			names = append(names, mount.name)
		}
	}
	sort.Strings(names)
	devices := map[string]string{}
	for attempt := 0; len(names) > 0; attempt++ {
		out, err := run(append([]string{"volume", "inspect", "--format", `{"Name":{{json .Name}},"Driver":{{json .Driver}},"Options":{{json .Options}}}`}, names...)...)
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				var volume struct {
					Name, Driver string
					Options      map[string]string
				}
				if json.Unmarshal([]byte(line), &volume) != nil || !slices.Contains(names, volume.Name) {
					return fmt.Errorf("volume inventory is malformed")
				}
				if device := volume.Options["device"]; volume.Driver == "local" && device != "" && slices.ContainsFunc(strings.Split(volume.Options["o"], ","), func(option string) bool { return option == "bind" || option == "rbind" }) {
					devices[volume.Name] = device
				}
			}
			break
		}
		listed, listErr := run("volume", "ls", "-q")
		if listErr != nil || attempt == 2 {
			return fmt.Errorf("inspect volume inventory: %w", errors.Join(err, listErr))
		}
		present := strings.Fields(string(listed))
		names = slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(present, name) })
	}
	for _, mount := range mounts {
		device, ok := devices[mount.name]
		if !ok {
			continue
		}
		source := device
		if mount.subpath != "" {
			source = path.Join(device, mount.subpath)
		}
		add(DockerHostPath(source), mount)
	}
	return nil
}

// shortContainerID is the 12-character form Docker prints, or the whole value when shorter.
func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ContainerBinds is one container and the host folders it binds.
type ContainerBinds struct {
	ID    string
	Binds []string
}

// LabelledContainerBinds lists every container, running or stopped, carrying labels (all of them for
// none), with its bind sources. Docker only. A runtime pinned to one daemon asks that daemon.
func (r Runtime) LabelledContainerBinds(ctx context.Context, labels map[string]string) ([]ContainerBinds, error) {
	if r.kind() != runtimeDocker {
		return nil, fmt.Errorf("container inspection is unsupported by %s", r.Name)
	}
	run := func(args ...string) ([]byte, error) { return contextCommand(ctx, r.Name, args...).Output() }
	if r.composeEndpoint != "" {
		docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
		if err != nil {
			return nil, err
		}
		defer docker.Close()
		run = func(args ...string) ([]byte, error) { return docker.output(ctx, 4<<20, args...) }
	}
	args := []string{"ps", "-q", "-a"}
	var filters []string
	for key, value := range labels {
		filters = append(filters, "label="+key+"="+value)
	}
	sort.Strings(filters)
	for _, filter := range filters {
		args = append(args, "--filter", filter)
	}
	list := func() ([]string, error) {
		out, err := run(args...)
		if err != nil {
			return nil, fmt.Errorf("list containers: %w", err)
		}
		return strings.Fields(string(out)), nil
	}
	ids, err := list()
	if err != nil {
		return nil, err
	}
	var out []byte
	// docker inspect fails as a whole when one container is removed after the listing, as Compose
	// projects and test suites do all the time. Relist and inspect what is still there; a few tries
	// cover churn, and a failure that persists is returned.
	for attempt := 1; len(ids) > 0; attempt++ {
		out, err = run(append([]string{"inspect", "--type", "container", "--format", `{"ID":{{json .Id}},"Mounts":{{json .Mounts}}}`}, ids...)...)
		if err == nil {
			break
		}
		if attempt == 3 {
			return nil, fmt.Errorf("inspect containers: %w", err)
		}
		if ids, err = list(); err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var found []ContainerBinds
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		var record struct {
			ID     string
			Mounts []struct{ Type, Source string }
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			return nil, fmt.Errorf("container inspection is malformed")
		}
		c := ContainerBinds{ID: record.ID}
		for _, mount := range record.Mounts {
			if mount.Type == "bind" {
				c.Binds = append(c.Binds, DockerHostPath(mount.Source))
			}
		}
		found = append(found, c)
	}
	return found, nil
}

// RemoveListedContainer removes a container LabelledContainerBinds found, from the same daemon.
func (r Runtime) RemoveListedContainer(ctx context.Context, id string) error {
	if r.composeEndpoint == "" {
		return r.RemoveContainerContext(ctx, id)
	}
	docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
	if err != nil {
		return err
	}
	defer docker.Close()
	_, err = docker.output(ctx, 1<<20, "rm", "-f", id)
	return err
}
