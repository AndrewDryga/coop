package box

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A consumer's box reaches a producer's dev server over a private Docker network Coop makes for the
// pair, never through the host. The network is internal and gives the host no address, so nothing
// on it reaches the internet or the host. Its members are the consumer's boxes and the producer's
// serving box: a third project is never on it, and the consumer's Compose services are not either.
// The producer joins at one fixed address, the last of the subnet, which Docker never hands out by
// itself (the network's ip-range is the lower half), so a filtered consumer's grant and its
// COOP_FORWARD name an address that outlives a producer restart. Both sides make the network the
// first time they need it, and `coop down` removes the empty ones.

const (
	labelUsesConsumer = "coop.uses.consumer" // sha256 of the consumer's checkout, never the path itself
	labelUsesProducer = "coop.uses.producer" // sha256 of the producer's checkout
	labelUsesProbe    = "coop.uses.probe"    // the throwaway network that lets Docker pick a subnet
	labelUsesBox      = "coop.uses.box"      // names the one box `docker run` starts, for its networks to join
	// usesProducerAlias names the producer on its network for a person reading docker network inspect.
	// Coop connects by address: a filtered box resolves names only through its gateway.
	usesProducerAlias = "coop-producer"
)

// usesDocker is the runtime surface the uses: networks need. *runtime.Docker has it; a filtered
// launch's test daemon does not, which turns the networks off there.
type usesDocker interface {
	Info() runtime.DockerInfo
	Networks(context.Context) ([]runtime.DockerNetwork, error)
	NetworkMembers(context.Context, string) (map[string]netip.Addr, error)
	CreateIsolatedNetwork(context.Context, string, netip.Prefix, netip.Prefix, map[string]string) error
	RemoveNetwork(context.Context, string) error
}

func usesKey(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// usesNetworkName is the pair's network.
func usesNetworkName(consumer, producer string) string {
	sum := sha256.Sum256([]byte(consumer + "\x00" + producer))
	return "coop-uses-" + hex.EncodeToString(sum[:8])
}

func usesLabels(consumer, producer string) map[string]string {
	return map[string]string{labelUsesConsumer: usesKey(consumer), labelUsesProducer: usesKey(producer)}
}

// usesNetwork is one pair network as Coop made it.
type usesNetwork struct {
	name   string
	subnet netip.Prefix
}

// producer is the producer's fixed address: the last usable one of the subnet.
func (n usesNetwork) producer() netip.Addr {
	raw := n.subnet.Addr().As4()
	last := binary.BigEndian.Uint32(raw[:]) | (uint32(1)<<(32-n.subnet.Bits()) - 1)
	binary.BigEndian.PutUint32(raw[:], last-1)
	return netip.AddrFrom4(raw)
}

// usesIPRange is the half of the subnet Docker hands out by itself: the lower one, which never holds
// the producer's address.
func usesIPRange(subnet netip.Prefix) netip.Prefix {
	return netip.PrefixFrom(subnet.Addr(), subnet.Bits()+1)
}

// ensureUsesNetwork returns the pair's network, making it when it does not exist yet. Docker picks
// the subnet for a throwaway network first, because only a network created with --subnet can keep
// part of it out of Docker's own hands (--ip-range); the real network then declares that subnet.
// Another launch making the same network, or taking that subnet, at the same moment is met by
// looking again.
func ensureUsesNetwork(ctx context.Context, d usesDocker, consumer, producer string) (usesNetwork, error) {
	// Docker 28 is the first that keeps the host off an internal network (IsolatedGatewayOption).
	if filteredServicesDocker(d.Info().ServerVersion) != nil {
		return usesNetwork{}, fmt.Errorf("reaching another project's dev server needs Docker 28 or later; this Docker is %s", d.Info().ServerVersion)
	}
	name, labels := usesNetworkName(consumer, producer), usesLabels(consumer, producer)
	var last error
	for attempt := 0; ; attempt++ {
		networks, err := d.Networks(ctx)
		if err != nil {
			return usesNetwork{}, err
		}
		// One this launch just made is read back like one another launch made.
		if i := slices.IndexFunc(networks, func(n runtime.DockerNetwork) bool { return n.Name == name }); i >= 0 {
			return readUsesNetwork(networks[i], labels)
		}
		if attempt == 3 {
			return usesNetwork{}, errors.Join(fmt.Errorf("could not create network %s", name), last)
		}
		subnet, err := freeUsesSubnet(ctx, d)
		if err != nil {
			return usesNetwork{}, err
		}
		last = d.CreateIsolatedNetwork(ctx, name, subnet, usesIPRange(subnet), labels)
	}
}

// freeUsesSubnet is a subnet Docker would give a new network now, found by making one and removing
// it again.
func freeUsesSubnet(ctx context.Context, d usesDocker) (netip.Prefix, error) {
	probe := "coop-uses-probe-" + randid.Hex(8)
	if err := d.CreateIsolatedNetwork(ctx, probe, netip.Prefix{}, netip.Prefix{}, map[string]string{labelUsesProbe: "1"}); err != nil {
		return netip.Prefix{}, err
	}
	networks, err := d.Networks(ctx)
	removeErr := d.RemoveNetwork(context.WithoutCancel(ctx), probe)
	if err != nil {
		return netip.Prefix{}, err
	}
	if removeErr != nil {
		return netip.Prefix{}, errors.Join(fmt.Errorf("could not remove network %s", probe), removeErr)
	}
	i := slices.IndexFunc(networks, func(n runtime.DockerNetwork) bool { return n.Name == probe })
	if i < 0 || len(networks[i].Subnets) != 1 || networks[i].Subnets[0].Bits() > 29 {
		return netip.Prefix{}, errors.New("a new network got no IPv4 subnet of at least 8 addresses")
	}
	return networks[i].Subnets[0], nil
}

// readUsesNetwork accepts an existing network only as Coop makes it: internal, the host given no
// address, one subnet whose lower half is all Docker hands out, and this pair's labels.
func readUsesNetwork(n runtime.DockerNetwork, labels map[string]string) (usesNetwork, error) {
	if !n.Internal || !n.IsolatedGateway || len(n.Subnets) != 1 || n.Subnets[0].Bits() > 29 ||
		!slices.Equal(n.IPRanges, []netip.Prefix{usesIPRange(n.Subnets[0])}) ||
		n.Labels[labelUsesConsumer] != labels[labelUsesConsumer] || n.Labels[labelUsesProducer] != labels[labelUsesProducer] {
		return usesNetwork{}, fmt.Errorf("network %s is not one Coop made for uses:; remove it with docker network rm %s", n.Name, n.Name)
	}
	return usesNetwork{name: n.Name, subnet: n.Subnets[0]}, nil
}

// usesLinks are the pair networks one box joins: as a consumer, to reach its producers, and as a
// producer, to serve its consumers at its fixed address.
type usesLinks struct {
	consumes []usesConsumerLink
	serves   []usesServedLink
}

type usesConsumerLink struct {
	name    string
	network usesNetwork
	ports   []UsePort
}

type usesServedLink struct {
	network usesNetwork
	ports   []int // container ports
}

func (l usesLinks) empty() bool { return len(l.consumes) == 0 && len(l.serves) == 0 }

// planUsesLinks makes the networks this box joins: one to each producer env reaches, and, when
// this box serves ports on their stable host ports itself (served), so it is the dev server the
// host browser reaches, one to each consumer whose approval maps them. producer is this box's own
// checkout. A network it cannot make is a warning: the box starts without that reach, as it does
// when uses: cannot resolve.
func planUsesLinks(ctx context.Context, d usesDocker, env UsesEnvironment, producer string, served []int) usesLinks {
	var links usesLinks
	for _, reach := range env.Reach {
		if len(links.consumes) == networkgateway.MaxUsesRoutes {
			ui.Warn("uses.%s: a box reaches at most %d dev servers, so this box can't reach this one", reach.Name, networkgateway.MaxUsesRoutes)
			continue
		}
		network, err := ensureUsesNetwork(ctx, d, env.Consumer, reach.Producer)
		if err != nil {
			ui.Warn("uses.%s: this box can't reach its dev server: %s", reach.Name, ui.SafeInline(firstErrorLine(err)))
			continue
		}
		links.consumes = append(links.consumes, usesConsumerLink{name: reach.Name, network: network, ports: reach.Ports})
		if !slices.Contains(env.Down, reach.Name) {
			if members, err := d.NetworkMembers(ctx, network.name); err == nil && !slices.Contains(slices.Collect(maps.Values(members)), network.producer()) {
				ui.Warn("uses.%s: its dev server started before this project's uses: were approved, so this box can't reach it. Restart it once: cd %s && coop up --serve",
					reach.Name, ui.SafeInline(reach.Producer))
			}
		}
	}
	if len(served) == 0 {
		return links
	}
	consumers, err := usesConsumersOf(producer)
	if err != nil {
		ui.Warn("uses: projects that use this one can't reach this box: %s", ui.SafeInline(firstErrorLine(err)))
	}
	for _, c := range consumers {
		var ports []int
		for _, port := range served {
			if slices.Contains(c.hostPorts, project.HostPort(producer, port)) {
				ports = append(ports, port)
			}
		}
		if len(ports) == 0 {
			continue
		}
		if len(links.serves) == networkgateway.MaxUsesRoutes {
			ui.Warn("uses: a box serves at most %d projects that use it, so %s can't reach this box", networkgateway.MaxUsesRoutes, ui.SafeInline(c.path))
			continue
		}
		network, err := ensureUsesNetwork(ctx, d, c.path, producer)
		if err != nil {
			ui.Warn("uses: %s can't reach this box: %s", ui.SafeInline(c.path), ui.SafeInline(firstErrorLine(err)))
			continue
		}
		links.serves = append(links.serves, usesServedLink{network: network, ports: ports})
	}
	return links
}

// attach joins the box's network namespace to each network through connect: at the fixed address
// to serve consumers, at a Docker-picked one to reach a producer. Each network is joined once: two
// dependencies can name one producer, and a project can use itself. A join that fails is a warning;
// the box runs without that reach.
func (l usesLinks) attach(connect func(network string, address netip.Addr, aliases ...string) error) {
	joined := map[string]bool{}
	for _, link := range l.serves {
		if joined[link.network.name] {
			continue
		}
		joined[link.network.name] = true
		if err := connect(link.network.name, link.network.producer(), usesProducerAlias); err != nil {
			ui.Warn("uses: a project that uses this one can't reach this box: %s", ui.SafeInline(firstErrorLine(err)))
		}
	}
	for _, link := range l.consumes {
		if joined[link.network.name] {
			continue
		}
		joined[link.network.name] = true
		if err := connect(link.network.name, netip.Addr{}); err != nil {
			ui.Warn("uses.%s: this box can't reach its dev server: %s", link.name, ui.SafeInline(firstErrorLine(err)))
		}
	}
}

// join attaches the container ref, which owns its box's network namespace, through d.
func (l usesLinks) join(ctx context.Context, d *runtime.Docker, ref runtime.DockerRef) {
	l.attach(func(network string, address netip.Addr, aliases ...string) error {
		return d.ConnectNetworkAt(ctx, network, ref, address, aliases...)
	})
}

// usesBoxRef names a box `docker run` starts, so attachWhenRunning joins that box and no other.
// args are its docker run options.
func usesBoxRef() (ref runtime.DockerRef, args []string) {
	token := randid.Hex(16)
	ref = runtime.DockerRef{Name: "coop-uses-box-" + token, Labels: map[string]string{labelUsesBox: token}}
	return ref, []string{"--name", ref.Name, "--label", labelUsesBox + "=" + token}
}

// routes are a filtered box's gateway routes (networkgateway.UsesRoute): to each producer's fixed
// address on the container ports its approval maps, and from each consumer's network to the serve
// ports its approval maps. Port 53 to a producer is left out: the gateway sends every port 53 to its
// own resolver.
func (l usesLinks) routes() (producers, consumers []networkgateway.UsesRoute) {
	add := func(routes []networkgateway.UsesRoute, network netip.Prefix, ports []int) []networkgateway.UsesRoute {
		i := slices.IndexFunc(routes, func(route networkgateway.UsesRoute) bool { return route.Network == network })
		if i < 0 {
			routes, i = append(routes, networkgateway.UsesRoute{Network: network}), len(routes)
		}
		for _, port := range ports {
			if !slices.Contains(routes[i].Ports, port) && len(routes[i].Ports) < egress.MaxConstraints {
				routes[i].Ports = append(routes[i].Ports, port)
			}
		}
		if len(routes[i].Ports) == 0 {
			routes = slices.Delete(routes, i, i+1)
		}
		return routes
	}
	for _, link := range l.consumes {
		var ports []int
		for _, port := range link.ports {
			if port.Port != 53 {
				ports = append(ports, port.Port)
			}
		}
		producers = add(producers, netip.PrefixFrom(link.network.producer(), 32), ports)
	}
	for _, link := range l.serves {
		consumers = add(consumers, link.network.subnet, link.ports)
	}
	return producers, consumers
}

// attachWhenRunning joins a box `docker run` starts to its networks once Docker reports it running:
// that box has no step between its create and its start to join them in. The box is named ref by
// its run, so this finds that box and no other. stop ends the wait and returns once it has.
func (l usesLinks) attachWhenRunning(ctx context.Context, d *runtime.Docker, ref runtime.DockerRef) (stop func()) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			if observed, present, err := d.InspectContainer(ctx, ref); err == nil && present && observed.State.Running {
				ref.ID = observed.ID
				l.join(ctx, d, ref)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

// forwards are the COOP_FORWARD entries for the producers this box reaches: localhost:<host port>
// in the box goes to the producer's port at its fixed address, the URL the host browser uses.
func (l usesLinks) forwards() []string {
	var out []string
	seen := map[int]bool{}
	for _, link := range l.consumes {
		for _, port := range link.ports {
			if !seen[port.HostPort] {
				seen[port.HostPort] = true
				out = append(out, fmt.Sprintf("%d:%s:%d", port.HostPort, link.network.producer(), port.Port))
			}
		}
	}
	return out
}

// reached names each dependency this box joined a network for.
func (l usesLinks) reached() []string {
	var names []string
	for _, link := range l.consumes {
		names = append(names, link.name)
	}
	return names
}

// usesConsumer is a checkout on this computer whose approved uses: name a producer, with the host
// ports that approval maps.
type usesConsumer struct {
	path      string
	hostPorts []int
}

// usesConsumersOf reads every consumer's approval on this computer for the ones that resolve to
// producer. They live outside every repository, so no box can add itself here.
func usesConsumersOf(producer string) ([]usesConsumer, error) {
	state, err := config.StateHome()
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(state, "coop", "uses", "*.json"))
	if err != nil || len(files) == 0 {
		return nil, err
	}
	var out []usesConsumer
	for _, file := range files[:min(len(files), 1000)] {
		body, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var record usesState
		if json.Unmarshal(body, &record) != nil || record.Approved == nil || record.Path == "" {
			continue
		}
		for _, grant := range *record.Approved {
			if grant.Location == producer && len(grant.Ports) > 0 {
				out = append(out, usesConsumer{path: record.Path, hostPorts: grant.Ports})
			}
		}
	}
	return out, nil
}

// RemoveUsesNetworks removes this checkout's pair networks, as consumer or producer, that nothing is
// attached to. Docker refuses one a box still uses, and that box keeps it.
func RemoveUsesNetworks(ctx context.Context, rt runtime.Runtime, repo string) {
	if !rt.IsDocker() {
		return
	}
	for _, label := range []string{labelUsesConsumer, labelUsesProducer} {
		networks, err := rt.Networks(ctx, []string{"label=" + label + "=" + usesKey(repo)})
		if err != nil {
			continue
		}
		for _, network := range networks {
			if ids, err := rt.ContainerIDsOnNetwork(ctx, network); err == nil && len(ids) == 0 {
				_ = rt.RemoveNetwork(ctx, network.ID)
			}
		}
	}
}
