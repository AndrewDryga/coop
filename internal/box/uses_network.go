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
	"strings"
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
// first time they need it, and `coop down` removes the empty ones that no launch holds (usesLock).

const (
	labelUsesConsumer = "coop.uses.consumer" // sha256 of the consumer's checkout, never the path itself
	labelUsesProducer = "coop.uses.producer" // sha256 of the producer's checkout
	labelUsesProbe    = "coop.uses.probe"    // the throwaway network that lets Docker pick a subnet
	labelUsesBox      = "coop.uses.box"      // names the one box `docker run` starts, for its networks to join
	// usesProducerAlias names the producer on its network for a person reading docker network inspect.
	// Coop connects by address: a filtered box resolves names only through its gateway.
	usesProducerAlias = "coop-producer"
	usesNetworkPrefix = "coop-uses-"
	usesProbePrefix   = "coop-uses-probe-"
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
	return usesNetworkPrefix + hex.EncodeToString(sum[:8])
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

// usesLock takes a lock file in Coop's uses: state. A launch holds a pair network's lock shared from
// planning the network until its box ends, and coop down takes it exclusive without waiting, so it
// never removes a network a launch is about to join. "probe" makes the throwaway networks one at a
// time. A lock ends with its process, so a crash leaves none held.
func usesLock(ctx context.Context, name string, exclusive, wait bool) (*os.File, error) {
	state, err := config.StateHome()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(state, "coop", "uses", "networks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return filesystemControllerLock(ctx, filepath.Join(dir, name+".lock"), exclusive, wait)
}

// freeUsesSubnet is a subnet Docker would give a new network now, found by making one and removing
// it again.
func freeUsesSubnet(ctx context.Context, d usesDocker) (netip.Prefix, error) {
	lock, err := usesLock(ctx, "probe", true, true)
	if err != nil {
		return netip.Prefix{}, err
	}
	defer lock.Close()
	if err := removeUsesProbes(ctx, d); err != nil {
		return netip.Prefix{}, err
	}
	probe := usesProbePrefix + randid.Hex(8)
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

// removeUsesProbes removes the throwaway networks a launch that stopped mid-probe left behind, each
// holding a subnet. The caller holds the probe lock, so no probe found here is in use. One Docker
// will not remove stays, as it does not stop a new probe.
func removeUsesProbes(ctx context.Context, d usesDocker) error {
	networks, err := d.Networks(ctx)
	if err != nil {
		return err
	}
	for _, n := range networks {
		if n.Labels[labelUsesProbe] == "1" && strings.HasPrefix(n.Name, usesProbePrefix) {
			_ = d.RemoveNetwork(ctx, n.Name)
		}
	}
	return nil
}

// readUsesNetwork accepts an existing network only as Coop makes it: an internal IPv4-only bridge,
// the host given no address, one subnet whose lower half is all Docker hands out, and this pair's
// labels.
func readUsesNetwork(n runtime.DockerNetwork, labels map[string]string) (usesNetwork, error) {
	if n.Driver != "bridge" || n.IPv6 || !n.Internal || !n.IsolatedGateway || len(n.Subnets) != 1 || n.Subnets[0].Bits() > 29 ||
		!slices.Equal(n.IPRanges, []netip.Prefix{usesIPRange(n.Subnets[0])}) ||
		n.Labels[labelUsesConsumer] != labels[labelUsesConsumer] || n.Labels[labelUsesProducer] != labels[labelUsesProducer] {
		return usesNetwork{}, fmt.Errorf("network %s is not one co:op made for uses:; remove it with docker network rm %s", n.Name, n.Name)
	}
	return usesNetwork{name: n.Name, subnet: n.Subnets[0]}, nil
}

// usesLinks are the pair networks one box joins: as a consumer, to reach its producers, and as a
// producer, to serve its consumers at its fixed address. locks are each network's shared lock
// (usesLock), which release lets go once the box has ended.
type usesLinks struct {
	appleOwn     []UsePort
	appleReached []string
	consumes     []usesConsumerLink
	serves       []usesServedLink
	locks        []*os.File
	own          ownServe // this project's own dev server (own_serve.go)
	// ownNetworks are the own-serve networks planned, which release removes once no box is on them,
	// through docker: every project with serve ports makes them, and Docker's pools hold few networks.
	ownNetworks []string
	docker      usesDocker
	hold        *ownServeHold // an editor session's standby box (own_serve.go)
}

type usesConsumerLink struct {
	name    string // the dependency; none for this project's own dev server
	network usesNetwork
	ports   []UsePort
}

type usesServedLink struct {
	network usesNetwork
	ports   []int // container ports
	standby bool  // at an address Docker picks until the session names the box (ownServeHold)
}

func (l usesLinks) empty() bool { return len(l.consumes) == 0 && len(l.serves) == 0 }

// release lets coop down remove the networks again, and removes this checkout's own-serve networks
// that no box is on and no launch holds. The box's owner calls it once the box has ended, while the
// Docker it planned with is still bound.
func (l usesLinks) release() {
	l.hold.end()
	for _, lock := range l.locks {
		_ = lock.Close()
	}
	if l.docker == nil || len(l.ownNetworks) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, name := range l.ownNetworks {
		removeEmptyUsesNetwork(ctx, l.docker, name)
	}
}

// planUsesLinks makes the networks this box joins: one to each producer env reaches, and, when
// this box serves ports on their stable host ports itself (served), so it is the dev server the
// host browser reaches, one to each consumer whose approval maps them. producer is this box's own
// checkout. own is its side of its project's own dev server: the network to the serve box it
// reaches, or, in the serve box, the networks of the project's other boxes. A network it cannot
// make is a warning: the box starts without that reach, as it does when uses: cannot resolve. The
// caller releases the links once the box has ended.
func planUsesLinks(ctx context.Context, d usesDocker, env UsesEnvironment, producer string, served []int, own ownServe) usesLinks {
	links := usesLinks{own: own, docker: d}
	ensure := func(consumer, producer string) (usesNetwork, error) {
		lock, err := usesLock(ctx, usesNetworkName(consumer, producer), false, true)
		if err != nil {
			return usesNetwork{}, err
		}
		network, err := ensureUsesNetwork(ctx, d, consumer, producer)
		if err != nil {
			_ = lock.Close()
			return usesNetwork{}, err
		}
		links.locks = append(links.locks, lock)
		return network, nil
	}
	// The project's own dev server comes first, so the uses: limit below counts it. Only the agent's
	// note says when it can't be reached: a warning would repeat at every launch of a project with
	// serve ports on a Docker older than 28.
	if len(own.reach) > 0 {
		if network, err := ensure(ownServeConsumer(producer, own.filtered), producer); err == nil {
			links.ownNetworks = append(links.ownNetworks, network.name)
			links.consumes = append(links.consumes, usesConsumerLink{network: network, ports: own.reach})
			links.own.reached = true
			members, err := d.NetworkMembers(ctx, network.name)
			links.own.running = err == nil && slices.Contains(slices.Collect(maps.Values(members)), network.producer())
			if !links.own.running {
				links.own.answering = slices.ContainsFunc(links.ownForwarded(), func(port UsePort) bool { return ownServeAnswers(port.HostPort) })
			}
			switch {
			case links.own.answering && own.filtered:
				ui.Warn("serve: this project's dev server answers on this computer, but this filtered box can't reach it: only a dev server that runs filtered serves filtered boxes")
			case links.own.answering:
				ui.Warn("serve: this project's dev server answers on this computer, but this box can't reach it. If an older co:op started it, restart it once: coop up --serve")
			}
		}
	}
	for _, reach := range env.Reach {
		if len(links.consumes) == networkgateway.MaxUsesRoutes {
			ui.Warn("uses.%s: a box reaches at most %d dev servers, so this box can't reach this one", reach.Name, networkgateway.MaxUsesRoutes)
			continue
		}
		network, err := ensure(env.Consumer, reach.Producer)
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
	// As on the consumer side, a Docker older than 28 is no warning: it would repeat at every launch.
	serveOwn := func(ports []int, standby bool) {
		for _, filtered := range ownServeModes(own.filtered) {
			if filteredServicesDocker(d.Info().ServerVersion) != nil {
				break
			}
			network, err := ensure(ownServeConsumer(producer, filtered), producer)
			if err != nil {
				ui.Warn("serve: this project's other boxes can't reach this box: %s", ui.SafeInline(firstErrorLine(err)))
				continue // the other mode's network may still work
			}
			links.ownNetworks = append(links.ownNetworks, network.name)
			links.serves = append(links.serves, usesServedLink{network: network, ports: ports, standby: standby})
			if standby {
				links.hold.networks = append(links.hold.networks, network)
			}
		}
	}
	if len(own.standby) > 0 && own.session != "" {
		links.hold = &ownServeHold{session: own.session}
		serveOwn(own.standby, true)
	}
	if len(served) == 0 {
		return links
	}
	serveOwn(served, false)
	consumers, err := usesConsumersOf(producer)
	if err != nil {
		ui.Warn("uses: projects that use this one can't reach this box: %s", ui.SafeInline(firstErrorLine(err)))
	}
	for _, c := range consumers {
		var ports []int
		for _, port := range served {
			if slices.Contains(c.servePorts, port) && slices.Contains(c.hostPorts, project.HostPort(producer, port)) {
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
		network, err := ensure(c.path, producer)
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
// dependencies can name one producer, and a project can use itself. It returns the joins that
// failed, but for a standby one, which only warns. held, when set, reports whether another box
// is at network's fixed address: an editor session's box leaves it within a poll once its session
// stops serving, so a serving join waits up to ownServeHandoffWait for it before it fails.
func (l usesLinks) attach(connect func(network string, address netip.Addr, aliases ...string) error, held func(network usesNetwork) bool) []error {
	var failed []error
	for _, join := range l.joins() {
		switch {
		case join.standby:
			// A session's warm box starts without it, filtered too: the box would only serve on it,
			// and its gateway admits only connections in from it and their replies, so being off it
			// opens nothing. Its hold never moves a box that is not on the network.
			if err := connect(join.network.name, netip.Addr{}); err != nil {
				ui.Warn("serve: this project's other boxes can't reach this box: network %s: %s", join.network.name, ui.SafeInline(firstErrorLine(err)))
			}
		case join.serve:
			err := connect(join.network.name, join.network.producer(), usesProducerAlias)
			for deadline := time.Now().Add(ownServeHandoffWait); err != nil && held != nil && held(join.network) && time.Now().Before(deadline); {
				time.Sleep(ownServeHoldPoll / 2)
				err = connect(join.network.name, join.network.producer(), usesProducerAlias)
			}
			if err != nil {
				failed = append(failed, fmt.Errorf("uses: a project that uses this one, or this project's other boxes, can't reach this box: network %s: %w", join.network.name, err))
			}
		case join.dependency == "":
			if err := connect(join.network.name, netip.Addr{}); err != nil {
				failed = append(failed, fmt.Errorf("serve: this box can't reach this project's dev server: network %s: %w", join.network.name, err))
			}
		default:
			if err := connect(join.network.name, netip.Addr{}); err != nil {
				failed = append(failed, fmt.Errorf("uses.%s: this box can't reach its dev server: network %s: %w", join.dependency, join.network.name, err))
			}
		}
	}
	return failed
}

// usesJoin is one network a box joins: to serve its consumers at the producer's fixed address, or
// to reach the dependency it names (none: this project's own dev server).
type usesJoin struct {
	network    usesNetwork
	serve      bool
	standby    bool // serving, at an address Docker picks until the session names this box
	dependency string
}

// joins are the distinct networks the box joins, each once and serving first, so a project that
// uses itself joins its own pair network at the producer's fixed address.
func (l usesLinks) joins() []usesJoin {
	var out []usesJoin
	seen := map[string]bool{}
	for _, link := range l.serves {
		if !seen[link.network.name] {
			seen[link.network.name] = true
			out = append(out, usesJoin{network: link.network, serve: true, standby: link.standby})
		}
	}
	for _, link := range l.consumes {
		if !seen[link.network.name] {
			seen[link.network.name] = true
			out = append(out, usesJoin{network: link.network, dependency: link.name})
		}
	}
	return out
}

// usesConnector joins a container to a network, and moves a standby box (ownServeHold);
// *runtime.Docker is one.
type usesConnector interface {
	ConnectNetworkAt(context.Context, string, runtime.DockerRef, netip.Addr, ...string) error
	DisconnectNetwork(context.Context, string, runtime.DockerRef) error
	NetworkMembers(context.Context, string) (map[string]netip.Addr, error)
}

// join attaches the container ref, which owns an open box's network namespace, through d. A join
// that fails is a warning: an open box has no rule a missing network could bypass, and runs
// without that reach.
func (l usesLinks) join(ctx context.Context, d usesConnector, ref runtime.DockerRef) {
	for _, err := range l.attach(func(network string, address netip.Addr, aliases ...string) error {
		return d.ConnectNetworkAt(ctx, network, ref, address, aliases...)
	}, func(network usesNetwork) bool { return ownServeAddressHeld(ctx, d, network) }) {
		ui.Warn("%s", ui.SafeInline(firstErrorLine(err)))
	}
	l.hold.start(d, ref)
}

// usesJoined is the runtime surface verifyJoined reads.
type usesJoined interface {
	Networks(context.Context) ([]runtime.DockerNetwork, error)
	NetworkMembers(context.Context, string) (map[string]netip.Addr, error)
}

// verifyJoined confirms that container id sits on each network at an address of the subnet this
// launch planned, and that the network still has exactly that subnet. A filtered box's gateway
// admits the uses: addresses ahead of its protected drop, so a network that was removed, or made
// again with another subnet, between the plan and the join would send those packets out of the
// box's default route instead. Membership is read first: Docker removes no network a container is
// on, so the inventory read after it shows the network the box joined. A standby join is best
// effort (attach), with no route out to the network, so it is not confirmed.
func (l usesLinks) verifyJoined(ctx context.Context, d usesJoined, id string) error {
	joins := slices.DeleteFunc(l.joins(), func(join usesJoin) bool { return join.standby })
	if len(joins) == 0 {
		return nil
	}
	for _, join := range joins {
		members, err := d.NetworkMembers(ctx, join.network.name)
		if err != nil {
			return err
		}
		address, joined := members[id]
		if !joined || !join.network.subnet.Contains(address) || join.serve && address != join.network.producer() {
			return fmt.Errorf("this box is not on network %s at an address it planned", join.network.name)
		}
	}
	networks, err := d.Networks(ctx)
	if err != nil {
		return err
	}
	for _, join := range joins {
		i := slices.IndexFunc(networks, func(n runtime.DockerNetwork) bool { return n.Name == join.network.name })
		if i < 0 || networks[i].IPv6 || !slices.Equal(networks[i].Subnets, []netip.Prefix{join.network.subnet}) {
			return fmt.Errorf("network %s is not the one this box planned to join", join.network.name)
		}
	}
	return nil
}

// usesBoxRef names a box `docker run` starts, so attachWhenRunning joins that box and no other.
// args are its docker run options.
func usesBoxRef() (ref runtime.DockerRef, args []string) {
	token := randid.Hex(16)
	ref = runtime.DockerRef{Name: "coop-uses-box-" + token, Labels: map[string]string{labelUsesBox: token}}
	return ref, []string{"--name", ref.Name, "--label", labelUsesBox + "=" + token}
}

// routes are a filtered box's gateway routes (networkgateway.UsesRoute): to each producer's fixed
// address on the container ports its approval maps, and from the half of each consumer's network
// Docker hands out (where every consumer box is) to the serve ports its approval maps. Port 53 to a
// producer is left out: the gateway sends every port 53 to its own resolver.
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
		consumers = add(consumers, usesIPRange(link.network.subnet), link.ports)
	}
	return producers, consumers
}

// usesStartWait is how long attachWhenRunning waits for Docker to report the box running.
var usesStartWait = 2 * time.Minute

// attachWhenRunning joins a box `docker run` starts to its networks once Docker reports it running:
// that box has no step between its create and its start to join them in. The box is named ref by
// its run, so this finds that box and no other. stop ends the wait and returns once it has; a box
// still not running when the wait runs out is warned about, as it can't reach its dev servers.
func (l usesLinks) attachWhenRunning(ctx context.Context, d interface {
	usesConnector
	InspectContainer(context.Context, runtime.DockerRef) (runtime.DockerContainer, bool, error)
}, ref runtime.DockerRef) (stop func()) {
	ctx, cancel := context.WithTimeout(ctx, usesStartWait)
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
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					ui.Warn("uses: Docker did not report the box running within %s, so it did not join the networks to other projects' dev servers", usesStartWait)
				}
				return
			case <-tick.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

// forwards are the COOP_FORWARD entries for the producers this box reaches: localhost:<host port>
// in the box goes to the producer's port at its fixed address, the URL the host browser uses. They
// name exactly the ports routes() grants a filtered box, so no forward points at a port the gateway
// sends elsewhere, such as 53.
func (l usesLinks) forwards() []string {
	producers, _ := l.routes()
	var out []string
	seen := map[int]bool{}
	for _, link := range l.consumes {
		address := link.network.producer()
		i := slices.IndexFunc(producers, func(route networkgateway.UsesRoute) bool { return route.Network.Addr() == address })
		for _, port := range link.ports {
			if i >= 0 && slices.Contains(producers[i].Ports, port.Port) && !seen[port.HostPort] {
				seen[port.HostPort] = true
				out = append(out, fmt.Sprintf("%d:%s:%d", port.HostPort, address, port.Port))
			}
		}
	}
	return out
}

// reached names each dependency this box joined a network for.
func (l usesLinks) reached() []string {
	names := slices.Clone(l.appleReached)
	for _, link := range l.consumes {
		if link.name != "" {
			names = append(names, link.name)
		}
	}
	return names
}

// usesConsumer is a checkout on this computer whose approved uses: name a producer, with the host
// ports that approval maps and the producer's own ports behind them.
type usesConsumer struct {
	path       string
	hostPorts  []int
	servePorts []int
}

// usesConsumersOf reads every consumer's approval on this computer for the ones that resolve to
// producer. They live outside every repository, so no box can add itself here.
func usesConsumersOf(producer string) ([]usesConsumer, error) {
	return readUsesConsumers(producer, false)
}

// A network join needs explicit ports. A shutdown check also needs consumers
// without a port mapping, and cannot treat an incomplete inventory as idle.
func readUsesConsumers(producer string, shutdown bool) ([]usesConsumer, error) {
	state, err := config.StateHome()
	if err != nil {
		return nil, err
	}
	// Glob would treat part of the state path as a pattern and silently
	// ignore read errors, either of which can hide a live consumer.
	dir := filepath.Join(state, "coop", "uses")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	var out []usesConsumer
	if shutdown && len(files) > 1000 {
		return nil, errors.New("incomplete dependency inventory")
	}
	for _, file := range files[:min(len(files), 1000)] {
		body, err := os.ReadFile(file)
		if err != nil {
			if shutdown {
				return nil, err
			}
			continue
		}
		var record usesState
		if json.Unmarshal(body, &record) != nil || record.Path == "" {
			if shutdown {
				return nil, errors.New("unreadable dependency record")
			}
			continue
		}
		if record.Approved == nil {
			continue
		}
		for _, grant := range *record.Approved {
			if grant.Location == producer && (shutdown || len(grant.Ports) > 0) {
				out = append(out, usesConsumer{path: record.Path, hostPorts: grant.Ports, servePorts: grant.ServePorts})
			}
		}
	}
	return out, nil
}

// RemoveUsesNetworks removes this checkout's pair networks, as consumer or producer, that no box is
// on and no launch holds, and the throwaway networks a stopped probe left behind.
func RemoveUsesNetworks(ctx context.Context, rt runtime.Runtime, repo string) {
	if !rt.IsDocker() {
		return
	}
	endpoint, daemon := rt.ComposeBinding()
	d, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		return
	}
	defer d.Close()
	removeUsesNetworks(ctx, d, repo)
}

// removeUsesNetworks returns how many networks it removed.
func removeUsesNetworks(ctx context.Context, d usesDocker, repo string) int {
	if lock, err := usesLock(ctx, "probe", true, true); err == nil {
		_ = removeUsesProbes(ctx, d)
		_ = lock.Close()
	}
	networks, err := d.Networks(ctx)
	if err != nil {
		return 0
	}
	key, removed := usesKey(repo), 0
	for _, n := range networks {
		if n.Labels[labelUsesConsumer] != key && n.Labels[labelUsesProducer] != key || !strings.HasPrefix(n.Name, usesNetworkPrefix) {
			continue
		}
		if removeEmptyUsesNetwork(ctx, d, n.Name) {
			removed++
		}
	}
	return removed
}

// removeEmptyUsesNetwork removes one pair network that no box is on and no launch holds. A launch
// holds the lock from planning the network until its box ends: one about to join has no member
// yet, and keeps its network.
func removeEmptyUsesNetwork(ctx context.Context, d usesDocker, name string) bool {
	lock, err := usesLock(ctx, name, true, false)
	if err != nil {
		return false
	}
	defer lock.Close()
	members, err := d.NetworkMembers(ctx, name)
	return err == nil && len(members) == 0 && d.RemoveNetwork(ctx, name) == nil
}
