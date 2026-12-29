package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const AppleCompleted = "coop.apple.completed."
const AppleStopSeconds = "coop.apple.stop-seconds"
const AppleInstance = "coop.apple.instance"
const AppleWorkspace = "/run/coop-workspace"
const AppleServiceSource = "/run/coop-service-source"
const AppleSubpathLabel = "coop.apple.sources"

type AppleSubpath struct {
	Path, Target string
	ReadOnly     bool
	Private      bool `json:",omitempty"`
}

// AppleResource contains only inventory fields Coop needs. In particular,
// commands and environment values from the image never enter diagnostics.
type AppleResource struct {
	ID            string
	Configuration struct {
		ID, Name, Mode                       string
		CreationDate, Driver, Format, Source string
		Options                              map[string]string
		Networks                             []struct{ Network string }
		Image                                struct{ Descriptor struct{ Digest string } }
		Labels                               map[string]string
		InitProcess                          struct{ WorkingDirectory string }
		Mounts                               []struct {
			Source, Destination string
			Options             []string
			Type                map[string]json.RawMessage
		}
		PublishedPorts []struct {
			HostAddress, Proto             string
			HostPort, ContainerPort, Count int
		}
	}
	Status struct {
		State, IPv4Subnet, IPv4Gateway string
		Networks                       []struct{ Network, IPv4Address, IPv4Gateway string }
	}
}

func (row AppleResource) Address(network string) (netip.Addr, error) {
	for _, n := range row.Status.Networks {
		if n.Network == network && row.Status.State == "running" {
			p, err := netip.ParsePrefix(n.IPv4Address)
			if err == nil && p.Addr().Is4() && p.Addr().String() != n.IPv4Gateway {
				return p.Addr(), nil
			}
		}
	}
	return netip.Addr{}, errors.New("missing running Apple Container address")
}

func (r Runtime) AppleResources(ctx context.Context, kind string, all bool, labels map[string]string) ([]AppleResource, error) {
	args := []string{"list", "--format", "json"}
	switch kind {
	case "volume", "network":
		args = append([]string{kind}, args...)
	case "container":
		if all {
			args = append(args, "--all")
		}
	default:
		return nil, errors.New("unknown Apple Container resource")
	}
	if err := r.AppleUnsupported(); err != nil {
		return nil, err
	}
	if !r.AppleReady() || ctx == nil {
		return nil, errors.New("the Apple Container runtime is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := r.checkAppleBinding(ctx); err != nil {
		return nil, err
	}
	data, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("list Apple %s resources: %w", kind, clientError(ctx, err))
	}
	var rows []AppleResource
	if len(data) > 32<<20 || json.Unmarshal(data, &rows) != nil || rows == nil {
		return nil, errors.New("invalid Apple Container inventory")
	}
	var matched []AppleResource
	seen := map[string]bool{}
	for _, row := range rows {
		id := row.ID
		if id == "" || strings.HasPrefix(id, "-") || seen[id] || row.Configuration.ID != "" && row.Configuration.ID != id || row.Configuration.Name != "" && row.Configuration.Name != id {
			return nil, errors.New("invalid Apple Container resource identity")
		}
		seen[id] = true
		if row.matches(labels) {
			matched = append(matched, row)
		}
	}
	return matched, nil
}

func (row *AppleResource) matches(labels map[string]string) bool {
	for k, v := range labels {
		if actual, ok := row.Configuration.Labels[k]; !ok || v != "" && actual != v {
			return false
		}
	}
	return true
}

func (r Runtime) appleBindings(ctx context.Context, labels map[string]string, all, writable bool) ([]BindMount, map[string]MountHolder, error) {
	rows, err := r.AppleResources(ctx, "container", all, labels)
	if err != nil {
		return nil, nil, err
	}
	return appleMountInventory(rows, writable)
}

func appleMountInventory(rows []AppleResource, writable bool) ([]BindMount, map[string]MountHolder, error) {
	holders := map[string]MountHolder{}
	var binds []BindMount
	for _, row := range rows {
		for _, m := range row.Configuration.Mounts {
			if _, ok := m.Type["virtiofs"]; !ok {
				if len(m.Type) == 0 {
					return nil, nil, errors.New("unknown Apple Container mount")
				}
				continue
			}
			if !filepath.IsAbs(m.Source) {
				return nil, nil, errors.New("invalid Apple Container mount path")
			}
			if m.Destination == "/run/coop-admission" {
				continue
			}
			if m.Destination == AppleWorkspace || m.Destination == AppleServiceSource {
				var entries []AppleSubpath
				if json.Unmarshal([]byte(row.Configuration.Labels[AppleSubpathLabel]), &entries) != nil || len(entries) == 0 {
					return nil, nil, errors.New("missing Apple service subpaths")
				}
				for _, e := range entries {
					if !filepath.IsLocal(e.Path) {
						return nil, nil, errors.New("invalid Apple service path")
					}
					if e.Private != (m.Destination == AppleServiceSource) || writable && e.ReadOnly {
						continue
					}
					src := filepath.Join(m.Source, e.Path)
					binds = append(binds, BindMount{Source: src, Stopped: row.Status.State == "stopped", Container: row.ID})
					holders[src] = MountHolder{Container: row.ID, WorkingDir: row.Configuration.InitProcess.WorkingDirectory}
				}
				continue
			}
			if writable && slices.Contains(m.Options, "ro") {
				continue
			}
			binds = append(binds, BindMount{Source: m.Source, Stopped: row.Status.State == "stopped", Container: row.ID})
			holders[m.Source] = MountHolder{Container: row.ID, WorkingDir: row.Configuration.InitProcess.WorkingDirectory}
		}
	}
	slices.SortFunc(binds, func(a, b BindMount) int { return strings.Compare(a.Source, b.Source) })
	return binds, holders, nil
}

func observeApple(rows []AppleResource, labels map[string]string) (ServiceContainerObservation, bool, error) {
	var c ServiceContainerObservation
	if len(labels) == 0 {
		return c, false, errors.New("invalid Apple service ownership")
	}
	var row *AppleResource
	for i := range rows {
		if rows[i].matches(labels) {
			if row != nil {
				return c, false, errors.New("ambiguous Apple service ownership")
			}
			row = &rows[i]
		}
	}
	if row == nil {
		return c, false, nil
	}
	c.ID, c.Status, c.Running = row.ID, row.Status.State, row.Status.State == "running"
	if value := row.Configuration.Labels[AppleInstance]; value != "" {
		if !dockerHexID(value) {
			return c, false, errors.New("invalid Apple service identity")
		}
		c.ID = value
		if project := labels["com.docker.compose.project"]; c.Status == "stopped" && project != "" {
			for i := range rows {
				peer := &rows[i]
				l := peer.Configuration.Labels
				if peer.Status.State == "running" && l["com.docker.compose.project"] == project && l[AppleCompleted+value] == "true" {
					c.Completed = true
					break
				}
			}
		}
	}
	c.Networks = map[string]bool{}
	for _, n := range row.Status.Networks {
		c.Networks[n.Network] = true
	}
	c.Ports = map[string][]ServicePortBinding{}
	for key, value := range row.Configuration.Labels {
		if text, ok := strings.CutPrefix(key, "coop.apple.port."); ok {
			host, e := strconv.Atoi(text)
			guest, err := strconv.Atoi(value)
			if e != nil || err != nil || host < 1 || host > 65535 || guest < 1 || guest > 65535 {
				return c, false, errors.New("invalid Apple port binding")
			}
			k := strconv.Itoa(guest) + "/tcp"
			c.Ports[k] = append(c.Ports[k], ServicePortBinding{HostIP: "127.0.0.1", HostPort: strconv.Itoa(host)})
		}
	}
	for _, p := range row.Configuration.PublishedPorts {
		if p.Count != 1 || p.HostAddress != "127.0.0.1" {
			return c, false, errors.New("invalid Apple service publication")
		}
		k := strconv.Itoa(p.ContainerPort) + "/" + p.Proto
		c.Ports[k] = append(c.Ports[k], ServicePortBinding{HostIP: p.HostAddress, HostPort: strconv.Itoa(p.HostPort)})
	}
	return c, true, nil
}

func (r Runtime) RemoveAppleResources(ctx context.Context, kind string, labels map[string]string) (int, error) {
	for k, v := range labels {
		if k == "" || v == "" {
			return 0, errors.New("empty resource ownership")
		}
	}
	if len(labels) == 0 || kind != "network" && kind != "volume" {
		return 0, errors.New("missing resource ownership")
	}
	rows, err := r.AppleResources(ctx, kind, true, labels)
	if err != nil {
		return 0, err
	}
	for i, row := range rows {
		if _, err = contextCommand(ctx, r.Name, kind, "rm", row.ID).Output(); err != nil {
			return i, fmt.Errorf("remove %s %s: %w", kind, row.ID, clientError(ctx, err))
		}
	}
	return len(rows), nil
}

// InspectAppleVolume binds a review to an ordinary disk in the active
// store. Creation timestamps alone have only one-second granularity.
func (r Runtime) InspectAppleVolume(ctx context.Context, name string) (NamedVolumeIdentity, bool, error) {
	var zero NamedVolumeIdentity
	if !volumeName(name) || r.composeDaemon == "" {
		return zero, false, errors.New("invalid Apple volume review")
	}
	id, root, err := r.AppleIdentity(ctx)
	if err != nil || id != r.composeDaemon {
		return zero, false, errors.New("volume store changed")
	}
	rows, err := r.AppleResources(ctx, "volume", true, nil)
	if err != nil {
		return zero, false, err
	}
	for _, row := range rows {
		if row.ID != name {
			continue
		}
		c := row.Configuration
		file := filepath.Join(root, "volumes", name, "volume.img")
		if c.Name != name || c.Driver != "local" || c.Format != "ext4" || c.Source != file || c.CreationDate == "" {
			return zero, false, errors.New("unexpected volume backing store")
		}
		for k := range c.Options {
			if k != "size" && k != "journal" {
				return zero, false, errors.New("unsupported volume options")
			}
		}
		resolved, e := filepath.EvalSymlinks(file)
		info, e2 := os.Lstat(file)
		if e != nil || e2 != nil || resolved != file || !info.Mode().IsRegular() {
			return zero, false, errors.New("unexpected Apple volume image")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return zero, false, errors.New("ambiguous Apple volume identity")
		}
		return NamedVolumeIdentity{Name: name, Mountpoint: file, CreatedAt: fmt.Sprintf("%s (%d/%d)", c.CreationDate, stat.Dev, stat.Ino)}, true, nil
	}
	return zero, false, nil
}

func (r Runtime) CreateAppleVolume(ctx context.Context, name string) error {
	if !volumeName(name) || r.composeDaemon == "" {
		return errors.New("invalid volume approval")
	}
	if err := r.checkAppleBinding(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, DockerCreateTimeout)
	defer cancel()
	if _, err := contextCommand(ctx, r.Name, "volume", "create", name).Output(); err != nil {
		return fmt.Errorf("create volume %s: %w", name, clientError(ctx, err))
	}
	return nil
}
