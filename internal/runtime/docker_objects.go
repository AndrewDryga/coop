package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

// DockerRef is exact owner custody, not a discovery filter. Before creation ID
// is empty; once a container ID is known every mutation uses that full ID.
type DockerRef struct {
	Name, ID string
	Labels   map[string]string
}

func (r DockerRef) valid(volume bool) bool {
	validName := dockerName(r.Name)
	if volume {
		validName = volumeName(r.Name)
	}
	if !validName || len(r.Labels) == 0 || len(r.Labels) > 32 || r.ID != "" && (volume && r.ID != r.Name || !volume && !dockerHexID(r.ID)) {
		return false
	}
	for key, value := range r.Labels {
		if !dockerToken(key, 128) || !dockerToken(value, 512) || strings.Contains(key, "=") {
			return false
		}
	}
	return true
}

func (r DockerRef) matches(name, id string, labels map[string]string) bool {
	if name != r.Name || r.ID != "" && id != r.ID {
		return false
	}
	for key, value := range r.Labels {
		if labels[key] != value {
			return false
		}
	}
	return true
}

type DockerContainer struct {
	ID, Name, Image, User, NetworkMode, PidMode, IpcMode, UsernsMode, CgroupnsMode string
	CgroupParent                                                                   string
	Entrypoint, Cmd, Shell                                                         []string
	Healthcheck                                                                    *DockerHealthcheck
	RestartPolicy                                                                  string
	Labels                                                                         map[string]string
	CapAdd, CapDrop, SecurityOpt                                                   []string
	Privileged, AutoRemove, ReadonlyRootfs, Tty, OpenStdin                         bool
	RestartCount                                                                   int
	State                                                                          DockerContainerState
	Mounts                                                                         []DockerMount
	WritableLayerBytes                                                             int64
	ShmSize, Memory, PidsLimit, NanoCpus                                           int64
	Tmpfs                                                                          map[string]string
}

type DockerContainerState struct {
	Status                string
	Running, Paused       bool
	ExitCode              int
	StartedAt, FinishedAt time.Time
}

type DockerMount struct {
	Type, Name, Source, Destination string
	RW                              bool
}

// Secret file case covers can require thousands of mounts. Observation must
// accommodate the mount plans accepted at creation, including their JSON overhead.
const maxDockerMounts = 8192

// The Engine wire response repeats bind sources in HostConfig and Mounts.
const maxDockerContainerObservation = 8 << 20

// InspectContainer distinguishes confirmed current absence from unavailable
// inspection. Absence does not settle a still-in-flight creating intention.
func (d *Docker) InspectContainer(ctx context.Context, ref DockerRef) (DockerContainer, bool, error) {
	if !ref.valid(false) {
		return DockerContainer{}, false, errors.New("invalid exact Docker container reference")
	}
	if err := d.Verify(ctx); err != nil {
		return DockerContainer{}, false, err
	}
	target := ref.ID
	if target == "" {
		target = ref.Name
	}
	value, present, err := d.inspectContainerJSON(ctx, target)
	if err != nil || !present {
		return DockerContainer{}, false, err
	}
	if !dockerHexID(value.ID) || !strings.HasPrefix(value.Name, "/") || len(value.Mounts) > maxDockerMounts || len(value.Tmpfs) > 32 || len(value.Labels) > 256 || value.RestartCount < 0 ||
		!slices.Contains([]string{"created", "running", "paused", "restarting", "removing", "exited", "dead"}, value.State.Status) {
		return DockerContainer{}, false, errors.New("invalid Docker container observation")
	}
	value.Name = strings.TrimPrefix(value.Name, "/")
	if !ref.matches(value.Name, value.ID, value.Labels) {
		return DockerContainer{}, false, ErrDockerOwnership
	}
	return value, true, nil
}

type DockerVolume struct {
	Name, Driver, Scope, CreatedAt string
	Labels, Options                map[string]string
}

func (d *Docker) InspectVolume(ctx context.Context, ref DockerRef) (DockerVolume, bool, error) {
	if !ref.valid(true) {
		return DockerVolume{}, false, errors.New("invalid exact Docker volume reference")
	}
	if err := d.Verify(ctx); err != nil {
		return DockerVolume{}, false, err
	}
	var value DockerVolume
	present, err := d.readVolume(ctx, ref.Name, &value)
	if err != nil {
		return DockerVolume{}, false, err
	}
	if err := d.Verify(ctx); err != nil || !present {
		return DockerVolume{}, false, err
	}
	if value.Driver != "local" || value.Scope != "local" || len(value.Options) != 0 || value.CreatedAt == "" {
		return DockerVolume{}, false, errors.New("Docker volume driver conflict")
	}
	if !ref.matches(value.Name, value.Name, value.Labels) {
		return DockerVolume{}, false, ErrDockerOwnership
	}
	return value, true, nil
}

func (d *Docker) volumeAbsent(ctx context.Context, name string) (bool, error) {
	if err := d.Verify(ctx); err != nil {
		return false, err
	}
	data, err := d.output(ctx, 64<<10, "volume", "ls", "--filter", "name="+name, "--format", "{{json .Name}}")
	if err != nil {
		return false, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var item string
		if err := decoder.Decode(&item); errors.Is(err, io.EOF) {
			return true, nil
		} else if err != nil || !volumeName(item) {
			return false, errors.New("invalid Docker volume absence observation")
		}
		if item == name {
			return false, nil
		}
	}
}

func dockerLabelArgs(labels map[string]string) []string {
	var args []string
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return args
}

// CreateVolume never treats an existing volume as a successful fresh create.
// Reconciliation of an ambiguous prior call must use InspectVolume explicitly.
func (d *Docker) CreateVolume(ctx context.Context, ref DockerRef) (DockerVolume, error) {
	return d.CreateVolumeWithLabels(ctx, ref, nil)
}

// CreateVolumeWithLabels keeps path labels separate from the exact ownership
// tokens. Checkout paths can contain spaces and non-ASCII characters.
func (d *Docker) CreateVolumeWithLabels(ctx context.Context, ref DockerRef, metadata map[string]string) (DockerVolume, error) {
	if len(metadata) > 32 {
		return DockerVolume{}, ErrDockerCreateNotAttempted
	}
	for key, value := range metadata {
		if !dockerToken(key, 128) || strings.Contains(key, "=") || ref.Labels[key] != "" || len(value) > 4096 || strings.ContainsRune(value, 0) {
			return DockerVolume{}, errors.Join(ErrDockerCreateNotAttempted, errors.New("invalid Docker volume metadata label"))
		}
	}
	if err := d.VerifyLaunch(ctx); err != nil {
		return DockerVolume{}, errors.Join(ErrDockerCreateNotAttempted, err)
	}
	_, present, err := d.InspectVolume(ctx, ref)
	if err != nil || present || ref.ID != "" {
		return DockerVolume{}, errors.Join(ErrDockerCreateNotAttempted, errors.New("Docker volume creation requires a fresh intention"), err)
	}
	args := append([]string{"volume", "create", "--driver", "local"}, dockerLabelArgs(ref.Labels)...)
	args = append(args, dockerLabelArgs(metadata)...)
	settled, release, err := settleCreate(ctx)
	if err != nil {
		return DockerVolume{}, err
	}
	defer release()
	data, err := d.outputWithin(settled, DockerCreateTimeout, 1024, append(args, ref.Name)...)
	if err != nil {
		if errors.Is(err, errDockerCommandNotStarted) {
			err = errors.Join(ErrDockerCreateNotAttempted, err)
		}
		return DockerVolume{}, err
	}
	if strings.TrimSpace(string(data)) != ref.Name {
		return DockerVolume{}, errors.New("Docker volume create outcome is invalid")
	}
	value, present, err := d.InspectVolume(settled, ref)
	if err != nil || !present {
		return DockerVolume{}, errors.Join(errors.New("Docker volume create outcome is unavailable"), err)
	}
	for k, expected := range metadata {
		if got, ok := value.Labels[k]; !ok || got != expected {
			return DockerVolume{}, errors.New("Docker volume metadata changed during setup")
		}
	}
	return value, nil
}

func (d *Docker) RemoveVolume(ctx context.Context, ref DockerRef) error {
	_, present, err := d.InspectVolume(ctx, ref)
	if err != nil || !present {
		return err
	}
	_, removeErr := d.output(ctx, 1024, "volume", "rm", ref.Name)
	absent, err := d.volumeAbsent(ctx, ref.Name)
	if err == nil && absent {
		return nil
	}
	return errors.Join(errors.New("Docker volume cleanup remains pending"), removeErr, err)
}

// dockerNetworkName is the bounded Compose network spelling this launcher will
// touch. It is never an operator string: the caller derives it from the run's
// own Compose project.
func dockerNetworkName(value string) bool {
	if len(value) == 0 || len(value) > 128 || strings.HasPrefix(value, "-") {
		return false
	}
	return strings.Trim(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-") == ""
}

// ConnectNetwork attaches ONE exactly-owned container to one existing network.
// It is not `docker network create`: a network this daemon does not already
// have is an error, so a launch cannot invent connectivity for itself.
func (d *Docker) ConnectNetwork(ctx context.Context, network string, ref DockerRef, aliases ...string) error {
	if err := d.connectNetwork(ctx, network, ref, netip.Addr{}, aliases); err != nil {
		return errors.Join(errors.New("cannot attach the gateway to the project's services network"), err)
	}
	return nil
}

// ConnectNetworkAt is ConnectNetwork at one fixed IPv4 address, which must lie in a subnet the
// network was created with, or at the address Docker picks when address is the zero value.
func (d *Docker) ConnectNetworkAt(ctx context.Context, network string, ref DockerRef, address netip.Addr, aliases ...string) error {
	if address.IsValid() && !address.Is4() {
		return errors.New("invalid exact Docker network attachment")
	}
	if err := d.connectNetwork(ctx, network, ref, address, aliases); err != nil {
		return errors.Join(errors.New("cannot attach the container to network "+network), err)
	}
	return nil
}

func (d *Docker) connectNetwork(ctx context.Context, network string, ref DockerRef, address netip.Addr, aliases []string) error {
	if !dockerNetworkName(network) || !ref.valid(false) || ref.ID == "" {
		return errors.New("invalid exact Docker network attachment")
	}
	for _, alias := range aliases {
		if !dockerName(alias) {
			return errors.New("invalid exact Docker network attachment")
		}
	}
	if err := d.VerifyLaunch(ctx); err != nil {
		return err
	}
	// Confirm ownership before mutating: the ref's labels prove this is the
	// container this run created, not another box that reused the name.
	if _, present, err := d.InspectContainer(ctx, ref); err != nil || !present {
		return errors.Join(errors.New("network attachment target is not this run's container"), err)
	}
	args := []string{"network", "connect"}
	for _, alias := range aliases {
		args = append(args, "--alias", alias)
	}
	if address.IsValid() {
		args = append(args, "--ip", address.String())
	}
	args = append(args, network, ref.ID)
	_, err := d.output(ctx, 64<<10, args...)
	return err
}

// DisconnectNetwork detaches ONE exactly-owned container from one network, so it can join again
// at another address.
func (d *Docker) DisconnectNetwork(ctx context.Context, network string, ref DockerRef) error {
	if !dockerNetworkName(network) || !ref.valid(false) || ref.ID == "" {
		return errors.New("invalid exact Docker network detachment")
	}
	if err := d.VerifyLaunch(ctx); err != nil {
		return err
	}
	if _, present, err := d.InspectContainer(ctx, ref); err != nil || !present {
		return errors.Join(errors.New("network detachment target is not this run's container"), err)
	}
	if _, err := d.output(ctx, 4096, "network", "disconnect", network, ref.ID); err != nil {
		return errors.Join(errors.New("cannot detach the container from network "+network), err)
	}
	return nil
}

// CreateIsolatedNetwork creates one internal IPv4-only bridge network that gives the host no address
// on it (IsolatedGatewayOption), so nothing on it reaches the internet or the host's listeners. IPv6
// stays off even where the daemon's default-network-opts turn it on. A valid subnet is declared with
// ipRange as the part Docker hands out by itself, which leaves the rest for addresses a caller fixes
// with ConnectNetworkAt. Without one, Docker picks the subnet.
func (d *Docker) CreateIsolatedNetwork(ctx context.Context, name string, subnet, ipRange netip.Prefix, labels map[string]string) error {
	if !dockerNetworkName(name) || len(labels) == 0 || len(labels) > 8 ||
		subnet.IsValid() && (!subnet.Addr().Is4() || subnet != subnet.Masked() || !ipRange.IsValid() || ipRange != ipRange.Masked() ||
			ipRange.Bits() < subnet.Bits() || !subnet.Contains(ipRange.Addr())) {
		return errors.New("invalid Docker network creation")
	}
	args := []string{"network", "create", "--driver", "bridge", "--internal", "--ipv6=false", "--opt", IsolatedGatewayOption + "=isolated"}
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		if !dockerToken(key, 128) || !dockerToken(labels[key], 512) || strings.Contains(key, "=") {
			return errors.New("invalid Docker network creation")
		}
		args = append(args, "--label", key+"="+labels[key])
	}
	if subnet.IsValid() {
		args = append(args, "--subnet", subnet.String(), "--ip-range", ipRange.String())
	}
	if err := d.VerifyLaunch(ctx); err != nil {
		return err
	}
	if _, err := d.output(ctx, 4096, append(args, name)...); err != nil {
		return errors.Join(errors.New("cannot create Docker network "+name), err)
	}
	return nil
}

// RemoveNetwork removes one network by name. Docker refuses while anything is attached, and that
// refusal is returned.
func (d *Docker) RemoveNetwork(ctx context.Context, name string) error {
	if !dockerNetworkName(name) {
		return errors.New("invalid Docker network name")
	}
	if err := d.Verify(ctx); err != nil {
		return err
	}
	_, err := d.output(ctx, 4096, "network", "rm", name)
	return err
}

// NetworkMembers returns the IPv4 address each container on this network holds,
// keyed by full container ID. It reads the runtime once, at launch: the box
// never resolves a sidecar itself, so an address that changes later cannot
// silently redirect a grant — the run keeps the address it was launched with.
func (d *Docker) NetworkMembers(ctx context.Context, network string) (map[string]netip.Addr, error) {
	if !dockerNetworkName(network) {
		return nil, errors.New("invalid Docker network name")
	}
	if err := d.Verify(ctx); err != nil {
		return nil, err
	}
	data, err := d.output(ctx, 256<<10, "network", "inspect", "--format", "{{json .Containers}}", network)
	if err != nil {
		return nil, errors.Join(errors.New("the project's services network is unavailable"), err)
	}
	var members map[string]struct{ IPv4Address string }
	if json.Unmarshal(data, &members) != nil || len(members) > 512 {
		return nil, errors.New("invalid Docker network observation")
	}
	out := make(map[string]netip.Addr, len(members))
	for id, member := range members {
		prefix, err := netip.ParsePrefix(member.IPv4Address)
		if !dockerHexID(id) || err != nil || !prefix.Addr().Is4() {
			continue // an IPv6-only or malformed endpoint is not an IPv4 grant
		}
		out[id] = prefix.Addr()
	}
	return out, nil
}

// ComposeServiceID resolves one Compose service of one project to its single
// running container ID. Ambiguity fails: two replicas are two addresses, and a
// grant names exactly one destination.
func (d *Docker) ComposeServiceID(ctx context.Context, project, service string) (string, error) {
	return d.composeServiceID(ctx, project, service)
}

// LabeledComposeServiceID is ComposeServiceID for a running container that also carries label=value.
func (d *Docker) LabeledComposeServiceID(ctx context.Context, project, service, label, value string) (string, error) {
	if !dockerToken(label, 128) || !dockerToken(value, 512) || strings.Contains(label, "=") {
		return "", errors.New("invalid Compose service label")
	}
	return d.composeServiceID(ctx, project, service, "--filter", "label="+label+"="+value)
}

func (d *Docker) composeServiceID(ctx context.Context, project, service string, filters ...string) (string, error) {
	if !dockerToken(project, 256) || !dockerToken(service, 256) {
		return "", errors.New("invalid Compose service reference")
	}
	if err := d.Verify(ctx); err != nil {
		return "", err
	}
	args := append([]string{"container", "ls", "--no-trunc", "--filter", "label=com.docker.compose.project=" + project,
		"--filter", "label=com.docker.compose.service=" + service, "--format", "{{.ID}}"}, filters...)
	data, err := d.output(ctx, 64<<10, args...)
	if err != nil {
		return "", err
	}
	ids := strings.Fields(string(data))
	if len(ids) != 1 || !dockerHexID(ids[0]) {
		return "", errors.New("service " + service + " is not running as exactly one container")
	}
	return ids[0], nil
}

// maxDockerNetworks bounds one inventory. A daemon with more networks than this
// is not a topology a filtered run can promise to protect.
const maxDockerNetworks = 256

// DockerNetwork is one daemon network's IPv4 topology: the subnets it allocates
// to containers and the gateway addresses the daemon itself holds in them.
type DockerNetwork struct {
	Name     string
	Internal bool
	// IsolatedGateway is a bridge that gives the host no IPv4 address on it (Docker 28's
	// gateway_mode_ipv4=isolated), so nothing on the network can reach the host's listeners.
	IsolatedGateway bool
	Subnets         []netip.Prefix
	Gateways        []netip.Addr
	// IPRanges are the parts of Subnets Docker hands out by itself, when the network declares them.
	IPRanges []netip.Prefix
	Labels   map[string]string
	Driver   string
	// IPv6 is a network with IPv6 on or an IPv6 subnet, which Subnets leaves out.
	IPv6 bool
}

// IsolatedGatewayOption is the bridge driver option that keeps the host off an internal network.
const IsolatedGatewayOption = "com.docker.network.bridge.gateway_mode_ipv4"

// Networks inventories every network this daemon has. A filtered run protects
// them: a granted CIDR that happens to cover a bridge subnet would otherwise
// reach sibling containers, other sessions' boxes and the daemon's own gateway,
// none of which any rule may grant.
//
// Local networks include their IPAM configuration in the list response. Swarm
// summaries can omit node-local allocations, so those need exact-ID inspection.
// An incomplete response never establishes which networks the policy must protect.
func (d *Docker) Networks(ctx context.Context) ([]DockerNetwork, error) {
	if ctx == nil {
		return nil, errors.Join(errDockerCommandNotStarted, errors.New("invalid bounded Docker operation"))
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := d.Verify(ctx); err != nil {
		return nil, err
	}
	// Bound all wire data, including optional Swarm inspections, before decoding.
	remaining := int64(4 << 20)
	read := func(path string) ([]byte, error) {
		response, err := d.daemonGet(ctx, path)
		if err != nil {
			return nil, errors.Join(errors.New("Docker network inventory unavailable"), ctx.Err())
		}
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, remaining+1))
		if err != nil {
			return nil, errors.Join(errors.New("Docker network inventory incomplete"), ctx.Err())
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return nil, errors.New("Docker observation exceeded its bound; outcome unknown")
		}
		if err := d.Verify(ctx); err != nil {
			return nil, err
		}
		if response.StatusCode != http.StatusOK {
			return nil, errors.New("Docker network inventory unavailable")
		}
		return data, nil
	}
	data, err := read("/networks")
	if err != nil {
		return nil, err
	}
	type observation struct {
		ID, Name, Scope, Driver string
		Internal, EnableIPv6    bool
		Options                 map[string]string
		Labels                  map[string]string
		IPAM                    *struct {
			Config []struct{ Subnet, Gateway, IPRange string }
		}
	}
	var values []observation
	if json.Unmarshal(data, &values) != nil {
		return nil, errors.New("invalid Docker network inventory")
	}
	if len(values) == 0 {
		return nil, errors.New("the container runtime reported no networks at all")
	}
	if len(values) > maxDockerNetworks {
		return nil, errors.New("the container runtime has more networks than a filtered run can protect")
	}
	var out []DockerNetwork
	seen := map[string]bool{}
	for _, value := range values {
		// Swarm IDs are opaque strings, not container-style hex IDs.
		if !dockerToken(value.ID, 128) || seen[value.ID] || value.Name == "" || value.IPAM == nil {
			return nil, errors.New("invalid Docker network inventory")
		}
		seen[value.ID] = true
		if value.Scope != "local" && value.Scope != "global" && value.Scope != "swarm" {
			return nil, errors.New("invalid Docker network scope")
		}
		if value.Scope == "swarm" {
			// List prefers the cluster record; inspect prefers the local record
			// and includes subnets allocated by node-local drivers such as bridge.
			data, err := read("/networks/" + url.PathEscape(value.ID))
			if err != nil {
				return nil, err
			}
			var inspected observation
			if json.Unmarshal(data, &inspected) != nil || inspected.ID != value.ID || inspected.Name != value.Name || inspected.IPAM == nil {
				return nil, errors.New("invalid Docker network inspection")
			}
			value = inspected
		}
		network := DockerNetwork{Name: value.Name, Internal: value.Internal, IsolatedGateway: value.Options[IsolatedGatewayOption] == "isolated", Labels: value.Labels,
			Driver: value.Driver, IPv6: value.EnableIPv6}
		for _, config := range value.IPAM.Config {
			if prefix, err := netip.ParsePrefix(config.Subnet); err == nil && prefix.Addr().Is4() {
				network.Subnets = append(network.Subnets, prefix.Masked())
			} else if err == nil {
				network.IPv6 = true
			}
			if address, err := netip.ParseAddr(config.Gateway); err == nil && address.Is4() {
				network.Gateways = append(network.Gateways, address)
			}
			if prefix, err := netip.ParsePrefix(config.IPRange); err == nil && prefix.Addr().Is4() {
				network.IPRanges = append(network.IPRanges, prefix.Masked())
			}
		}
		out = append(out, network)
	}
	if projection, err := json.Marshal(out); err != nil || len(projection) > 1<<20 {
		return nil, errors.New("Docker network inventory exceeded its bound")
	}
	return out, nil
}
