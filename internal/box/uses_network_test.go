package box

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// usesDaemon is a Docker that keeps its networks in memory and hands out subnets in turn.
type usesDaemon struct {
	version  string
	networks []runtime.DockerNetwork
	members  map[string]map[string]netip.Addr
	next     byte
	created  []string // each create, with its subnet and range
	removed  []string
	// raced makes the next create of this name fail as if another launch had just made it.
	raced string
	// running is how InspectContainer reports a box; joins are each ConnectNetworkAt.
	running bool
	joins   []string
}

func (d *usesDaemon) InspectContainer(_ context.Context, ref runtime.DockerRef) (runtime.DockerContainer, bool, error) {
	return runtime.DockerContainer{ID: strings.Repeat("c", 64), State: runtime.DockerContainerState{Running: d.running}}, true, nil
}

func (d *usesDaemon) ConnectNetworkAt(_ context.Context, network string, ref runtime.DockerRef, address netip.Addr, _ ...string) error {
	d.joins = append(d.joins, network+" "+ref.ID+" "+address.String())
	return nil
}

func (d *usesDaemon) DisconnectNetwork(_ context.Context, network string, ref runtime.DockerRef) error {
	d.joins = append(d.joins, "leave "+network+" "+ref.ID)
	return nil
}

func (d *usesDaemon) Info() runtime.DockerInfo { return runtime.DockerInfo{ServerVersion: d.version} }

func (d *usesDaemon) Networks(context.Context) ([]runtime.DockerNetwork, error) {
	return slices.Clone(d.networks), nil
}

func (d *usesDaemon) NetworkMembers(_ context.Context, name string) (map[string]netip.Addr, error) {
	return d.members[name], nil
}

func (d *usesDaemon) CreateIsolatedNetwork(_ context.Context, name string, subnet, ipRange netip.Prefix, labels map[string]string) error {
	if slices.ContainsFunc(d.networks, func(n runtime.DockerNetwork) bool { return n.Name == name }) {
		return errors.New("network with name " + name + " already exists")
	}
	if !subnet.IsValid() {
		d.next++
		subnet = netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 30, d.next, 0}), 24)
	}
	network := runtime.DockerNetwork{Name: name, Driver: "bridge", Internal: true, IsolatedGateway: true, Subnets: []netip.Prefix{subnet}, Labels: labels}
	if ipRange.IsValid() {
		network.IPRanges = []netip.Prefix{ipRange}
	}
	d.created = append(d.created, name+" "+subnet.String()+" "+ipRange.String())
	if name == d.raced {
		d.raced = ""
		// Another launch made the same network an instant earlier, from a subnet of its own.
		network.Subnets, network.IPRanges = []netip.Prefix{netip.MustParsePrefix("172.31.9.0/24")}, []netip.Prefix{netip.MustParsePrefix("172.31.9.0/25")}
		d.networks = append(d.networks, network)
		return errors.New("network with name " + name + " already exists")
	}
	d.networks = append(d.networks, network)
	return nil
}

func (d *usesDaemon) RemoveNetwork(_ context.Context, name string) error {
	d.removed = append(d.removed, name)
	d.networks = slices.DeleteFunc(d.networks, func(n runtime.DockerNetwork) bool { return n.Name == name })
	return nil
}

func TestUsesNetworkAddresses(t *testing.T) {
	for subnet, want := range map[string]string{"172.30.0.0/24": "172.30.0.254", "10.8.0.0/16": "10.8.255.254", "192.168.4.8/29": "192.168.4.14"} {
		network := usesNetwork{subnet: netip.MustParsePrefix(subnet)}
		if got := network.producer().String(); got != want {
			t.Errorf("producer in %s = %s, want %s", subnet, got, want)
		}
		if ipRange := usesIPRange(network.subnet); ipRange.Bits() != network.subnet.Bits()+1 || ipRange.Addr() != network.subnet.Addr() || ipRange.Contains(network.producer()) {
			t.Errorf("Docker's own half of %s is %s, which holds the producer", subnet, ipRange)
		}
	}
	name := usesNetworkName("/src/web", "/src/api")
	if name != usesNetworkName("/src/web", "/src/api") || name == usesNetworkName("/src/api", "/src/web") || name == usesNetworkName("/src/other", "/src/api") ||
		!strings.HasPrefix(name, "coop-uses-") || len(name) != len("coop-uses-")+16 {
		t.Errorf("pair network name %q is not one per ordered pair", name)
	}
	for _, value := range usesLabels("/src/web", "/src/api") {
		if strings.Contains(value, "/src") {
			t.Errorf("a label carries a checkout path: %q", value)
		}
	}
}

// The first launch to need a pair's network makes it from a subnet Docker picks, with the upper
// half kept for the producer; later launches reuse it, and a network of that name Coop did not
// make, or made differently, is refused rather than joined. A probe a stopped launch left behind is
// removed before the next one.
func TestEnsureUsesNetwork(t *testing.T) {
	ctx := context.Background()
	leftover := runtime.DockerNetwork{Name: usesProbePrefix + "0123456789abcdef", Driver: "bridge", Subnets: []netip.Prefix{netip.MustParsePrefix("172.30.9.0/24")},
		Labels: map[string]string{labelUsesProbe: "1"}}
	lookalike := runtime.DockerNetwork{Name: usesProbePrefix + "fedcba9876543210", Driver: "bridge", Subnets: []netip.Prefix{netip.MustParsePrefix("172.30.8.0/24")}}
	d := &usesDaemon{version: "29.1.0", networks: []runtime.DockerNetwork{leftover, lookalike}}
	network, err := ensureUsesNetwork(ctx, d, "/src/web", "/src/api")
	name := usesNetworkName("/src/web", "/src/api")
	if err != nil || network.name != name || network.subnet != netip.MustParsePrefix("172.30.1.0/24") {
		t.Fatalf("network = %+v, %v", network, err)
	}
	// The leftover probe went first, a network without the probe label stayed; the new probe took the
	// subnet Docker picked and was removed, and the pair's network declared it.
	if len(d.created) != 2 || !strings.HasPrefix(d.created[0], usesProbePrefix) || d.created[1] != name+" 172.30.1.0/24 172.30.1.0/25" ||
		!reflect.DeepEqual(d.removed, []string{leftover.Name, strings.Fields(d.created[0])[0]}) {
		t.Fatalf("creates %q, removes %q", d.created, d.removed)
	}
	again, err := ensureUsesNetwork(ctx, d, "/src/web", "/src/api")
	if err != nil || again != network || len(d.created) != 2 {
		t.Fatalf("a second launch did not reuse the network: %+v %v %q", again, err, d.created)
	}

	raced := &usesDaemon{version: "29.1.0", raced: name}
	if network, err := ensureUsesNetwork(ctx, raced, "/src/web", "/src/api"); err != nil || network.subnet != netip.MustParsePrefix("172.31.9.0/24") {
		t.Fatalf("a launch that lost the race to create the network did not join the winner's: %+v %v", network, err)
	}

	for what, change := range map[string]func(*runtime.DockerNetwork){
		"not internal":              func(n *runtime.DockerNetwork) { n.Internal = false },
		"with a host address":       func(n *runtime.DockerNetwork) { n.IsolatedGateway = false },
		"handing out every address": func(n *runtime.DockerNetwork) { n.IPRanges = nil },
		"another pair's":            func(n *runtime.DockerNetwork) { n.Labels = usesLabels("/src/other", "/src/api") },
		"with two subnets":          func(n *runtime.DockerNetwork) { n.Subnets = append(n.Subnets, netip.MustParsePrefix("10.1.0.0/24")) },
		"with IPv6 on":              func(n *runtime.DockerNetwork) { n.IPv6 = true },
		"of another driver":         func(n *runtime.DockerNetwork) { n.Driver = "macvlan" },
	} {
		existing := runtime.DockerNetwork{Name: name, Driver: "bridge", Internal: true, IsolatedGateway: true, Subnets: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/24")},
			IPRanges: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/25")}, Labels: usesLabels("/src/web", "/src/api")}
		change(&existing)
		d := &usesDaemon{version: "29.1.0", networks: []runtime.DockerNetwork{existing}}
		if _, err := ensureUsesNetwork(ctx, d, "/src/web", "/src/api"); err == nil || !strings.Contains(err.Error(), "docker network rm "+name) {
			t.Errorf("a network %s was joined: %v", what, err)
		}
	}
	if _, err := ensureUsesNetwork(ctx, &usesDaemon{version: "27.5.1"}, "/src/web", "/src/api"); err == nil || !strings.Contains(err.Error(), "Docker 28") {
		t.Errorf("Docker 27 made a network it cannot keep the host off: %v", err)
	}
}

// A consumer joins one network per producer it reaches, and a producer serving on its stable host
// ports joins one per consumer whose approval maps them, for exactly the ports mapped: the approval
// names the producer's own port as well as the host port, so a producer that moved a variable to
// another port with the same host port serves nobody until the consumer approves again.
func TestPlanUsesLinks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	mapped := project.HostPort("/src/api", 8000)
	for _, state := range []usesState{
		{Path: "/src/web", Approved: &[]UseGrant{{Name: "api", Location: "/src/api", Ports: []int{mapped}, ServePorts: []int{8000}}}},
		{Path: "/src/docs", Approved: &[]UseGrant{{Name: "api", Location: "/src/elsewhere", Ports: []int{mapped}, ServePorts: []int{8000}}}},
		{Path: "/src/moved", Approved: &[]UseGrant{{Name: "api", Location: "/src/api", Ports: []int{mapped}, ServePorts: []int{9999}}}},
		{Path: "/src/admin"}, // never approved
	} {
		if err := saveUsesState(state); err != nil {
			t.Fatal(err)
		}
	}
	d := &usesDaemon{version: "29.1.0"}
	links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/api", []int{8000, 8001}, ownServe{})
	defer links.release()
	// The first network serves the project's own other boxes (own_serve_test.go).
	if len(links.consumes) != 0 || len(links.serves) != 2 || links.serves[1].network.name != usesNetworkName("/src/web", "/src/api") ||
		!reflect.DeepEqual(links.serves[1].ports, []int{8000}) {
		t.Fatalf("producer links = %+v", links)
	}
	if links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/api", nil, ownServe{}); !links.empty() {
		t.Errorf("a box that serves nothing on its stable ports serves consumers: %+v", links)
	}

	port := UsePort{ServePort: project.ServePort{Port: 8000, Name: "web"}, HostPort: mapped}
	env := UsesEnvironment{Consumer: "/src/web", Reach: []UsesReach{{Name: "api", Producer: "/src/api", Ports: []UsePort{port}}}}
	links = planUsesLinks(ctx, d, env, "/src/web", nil, ownServe{})
	defer links.release()
	if len(links.consumes) != 1 || links.consumes[0].network.name != usesNetworkName("/src/web", "/src/api") || len(links.serves) != 0 {
		t.Fatalf("consumer links = %+v", links)
	}
	producer := links.consumes[0].network.producer()
	if got := links.forwards(); !reflect.DeepEqual(got, []string{strconv.Itoa(mapped) + ":" + producer.String() + ":8000"}) {
		t.Errorf("forwards = %q", got)
	}
}

// coop down never removes a pair network a launch has planned and not joined yet: the launch holds
// the network's lock from planning it until its box ends. Once released, the empty network goes,
// and so does a probe a stopped launch left behind; a network a box is on, or another project's,
// stays.
func TestRemoveUsesNetworksSparesHeldNetworks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	port := UsePort{ServePort: project.ServePort{Port: 8000}, HostPort: 24000}
	env := UsesEnvironment{Consumer: "/src/web", Reach: []UsesReach{{Name: "api", Producer: "/src/api", Ports: []UsePort{port}}}}
	links := planUsesLinks(ctx, d, env, "/src/web", nil, ownServe{})
	planned := usesNetworkName("/src/web", "/src/api")
	if len(links.consumes) != 1 || len(links.locks) != 1 {
		t.Fatalf("links = %+v", links)
	}
	inUse := runtime.DockerNetwork{Name: usesNetworkName("/src/web", "/src/db"), Driver: "bridge", Labels: usesLabels("/src/web", "/src/db")}
	other := runtime.DockerNetwork{Name: usesNetworkName("/src/docs", "/src/api"), Driver: "bridge", Labels: usesLabels("/src/docs", "/src/api")}
	leftover := runtime.DockerNetwork{Name: usesProbePrefix + "0123456789abcdef", Driver: "bridge", Labels: map[string]string{labelUsesProbe: "1"}}
	d.networks = append(d.networks, inUse, other, leftover)
	d.members = map[string]map[string]netip.Addr{inUse.Name: {strings.Repeat("a", 64): netip.MustParseAddr("172.30.5.2")}}

	removeUsesNetworks(ctx, d, "/src/web")
	if !reflect.DeepEqual(d.removed, []string{strings.Fields(d.created[0])[0], leftover.Name}) {
		t.Fatalf("with the launch holding its network, removed %q", d.removed)
	}
	links.release()
	removeUsesNetworks(ctx, d, "/src/web")
	if got := d.removed[len(d.removed)-1]; got != planned || len(d.removed) != 3 {
		t.Fatalf("after the box ended, removed %q", d.removed)
	}
}

// A filtered box's gateway admits the uses: addresses ahead of its protected drop, so its join is
// confirmed on the network as planned: the box at an address of the planned subnet (the producer's
// fixed one when it serves), on a network that still has that subnet and no IPv6.
func TestUsesLinksVerifyJoined(t *testing.T) {
	ctx := context.Background()
	id := strings.Repeat("c", 64)
	api := usesNetwork{name: "coop-uses-api", subnet: netip.MustParsePrefix("172.30.1.0/24")}
	web := usesNetwork{name: "coop-uses-web", subnet: netip.MustParsePrefix("172.30.2.0/24")}
	links := usesLinks{consumes: []usesConsumerLink{{name: "api", network: api}}, serves: []usesServedLink{{network: web, ports: []int{5173}}}}
	daemon := func() *usesDaemon {
		return &usesDaemon{
			networks: []runtime.DockerNetwork{{Name: api.name, Subnets: []netip.Prefix{api.subnet}}, {Name: web.name, Subnets: []netip.Prefix{web.subnet}}},
			members:  map[string]map[string]netip.Addr{api.name: {id: netip.MustParseAddr("172.30.1.2")}, web.name: {id: web.producer()}},
		}
	}
	if err := links.verifyJoined(ctx, daemon(), id); err != nil {
		t.Fatalf("a box on both networks as planned: %v", err)
	}
	if err := (usesLinks{}).verifyJoined(ctx, &usesDaemon{}, id); err != nil {
		t.Fatalf("a box with no uses: networks: %v", err)
	}
	for what, change := range map[string]func(*usesDaemon){
		"the network was removed":           func(d *usesDaemon) { d.networks = d.networks[1:] },
		"the box is not on it":              func(d *usesDaemon) { delete(d.members[api.name], id) },
		"it was made again, another subnet": func(d *usesDaemon) { d.networks[0].Subnets = []netip.Prefix{netip.MustParsePrefix("172.30.1.0/25")} },
		"the box sits outside the subnet":   func(d *usesDaemon) { d.members[api.name][id] = netip.MustParseAddr("172.30.7.2") },
		"the producer is off its address":   func(d *usesDaemon) { d.members[web.name][id] = netip.MustParseAddr("172.30.2.3") },
		"it has IPv6 on":                    func(d *usesDaemon) { d.networks[1].IPv6 = true },
	} {
		d := daemon()
		change(d)
		if err := links.verifyJoined(ctx, d, id); err == nil {
			t.Errorf("%s, and the join was confirmed", what)
		}
	}
}

// A box `docker run` starts joins its networks once Docker reports it running. One that never runs
// within the wait is named in a warning; a box that ends before then, which stops the wait, is not.
func TestUsesAttachWhenRunningWarnsWhenTheBoxNeverRuns(t *testing.T) {
	wait := usesStartWait
	t.Cleanup(func() { usesStartWait = wait })
	usesStartWait = 300 * time.Millisecond
	links := usesLinks{consumes: []usesConsumerLink{{name: "api", network: usesNetwork{name: "coop-uses-api", subnet: netip.MustParsePrefix("172.30.1.0/24")}}}}
	ref := runtime.DockerRef{Name: "coop-uses-box-1"}

	// The fake answers whatever the context, so the box joins even if stop came first.
	running := &usesDaemon{running: true}
	if out := captureStderr(t, func() { links.attachWhenRunning(t.Context(), running, ref)() }); out != "" ||
		!reflect.DeepEqual(running.joins, []string{"coop-uses-api " + strings.Repeat("c", 64) + " invalid IP"}) {
		t.Fatalf("a running box: joins %q, stderr %q", running.joins, out)
	}
	never := &usesDaemon{}
	out := captureStderr(t, func() {
		stop := links.attachWhenRunning(t.Context(), never, ref)
		time.Sleep(usesStartWait + 500*time.Millisecond)
		stop()
	})
	if len(never.joins) != 0 || !strings.Contains(out, "did not report the box running") {
		t.Fatalf("a box that never ran: joins %q, stderr %q", never.joins, out)
	}
	stopped := &usesDaemon{}
	if out := captureStderr(t, func() { links.attachWhenRunning(t.Context(), stopped, ref)() }); out != "" {
		t.Fatalf("a box that ended at once was warned about: %q", out)
	}
}

// The gateway gets one route per producer address with every mapped port but 53, up to the
// gateway's bound, and one per consumer network's lower half; the forwards name exactly the routed
// ports. Each network is joined once, the served ones at the fixed address, and every failed join
// is returned.
func TestUsesLinksRoutesAndAttach(t *testing.T) {
	api := usesNetwork{name: "coop-uses-api", subnet: netip.MustParsePrefix("172.30.1.0/24")}
	consumer := usesNetwork{name: "coop-uses-web", subnet: netip.MustParsePrefix("172.30.2.0/24")}
	port := func(container, host int) UsePort {
		return UsePort{ServePort: project.ServePort{Port: container}, HostPort: host}
	}
	links := usesLinks{
		consumes: []usesConsumerLink{
			{name: "api", network: api, ports: []UsePort{port(8000, 24000), port(53, 24001)}},
			{name: "admin", network: api, ports: []UsePort{port(9000, 24002), port(8000, 24000)}},
		},
		serves: []usesServedLink{{network: consumer, ports: []int{5173}}},
	}
	producers, consumers := links.routes()
	wantProducers := []networkgateway.UsesRoute{{Network: netip.MustParsePrefix("172.30.1.254/32"), Ports: []int{8000, 9000}}}
	wantConsumers := []networkgateway.UsesRoute{{Network: netip.MustParsePrefix("172.30.2.0/25"), Ports: []int{5173}}}
	if !reflect.DeepEqual(producers, wantProducers) || !reflect.DeepEqual(consumers, wantConsumers) {
		t.Fatalf("routes = %+v, %+v", producers, consumers)
	}
	// Port 53 goes to the gateway's resolver, so no forward names it.
	if got := links.forwards(); !reflect.DeepEqual(got, []string{"24000:172.30.1.254:8000", "24002:172.30.1.254:9000"}) {
		t.Errorf("forwards = %q", got)
	}
	// Past the gateway's bound of ports per route, neither a route nor a forward names the rest.
	var wide []UsePort
	for i := range egress.MaxConstraints + 1 {
		wide = append(wide, port(8000+i, 25000+i))
	}
	bounded := usesLinks{consumes: []usesConsumerLink{{name: "api", network: api, ports: wide}}}
	if routes, _ := bounded.routes(); len(routes) != 1 || len(routes[0].Ports) != egress.MaxConstraints || len(bounded.forwards()) != egress.MaxConstraints ||
		slices.ContainsFunc(bounded.forwards(), func(forward string) bool {
			return strings.HasSuffix(forward, ":"+strconv.Itoa(8000+egress.MaxConstraints))
		}) {
		t.Errorf("bounded routes %+v, forwards %q", routes, bounded.forwards())
	}
	joins := func(links usesLinks) ([]string, []error) {
		var joins []string
		failed := links.attach(func(network string, address netip.Addr, aliases ...string) error {
			joins = append(joins, strings.Join(append([]string{network, address.String()}, aliases...), " "))
			return errors.New("refused") // a refused join is returned, and the next one still runs
		}, nil)
		return joins, failed
	}
	// Two dependencies on one producer join its network once, at an address Docker picks.
	got, failed := joins(links)
	if want := []string{"coop-uses-web 172.30.2.254 " + usesProducerAlias, "coop-uses-api invalid IP"}; !reflect.DeepEqual(got, want) {
		t.Errorf("joins = %q, want %q", got, want)
	}
	if len(failed) != 2 || !strings.Contains(failed[0].Error(), "can't reach this box: network coop-uses-web: refused") ||
		!strings.Contains(failed[1].Error(), "uses.api: this box can't reach its dev server: network coop-uses-api: refused") {
		t.Errorf("failed joins = %v", failed)
	}
	// A project that uses itself joins that network once, at the producer's address.
	links.serves = append(links.serves, usesServedLink{network: api, ports: []int{5173}})
	if got, _ := joins(links); !reflect.DeepEqual(got, []string{"coop-uses-web 172.30.2.254 " + usesProducerAlias, "coop-uses-api 172.30.1.254 " + usesProducerAlias}) {
		t.Errorf("joins = %q", got)
	}
}

// A filtered box's gateway admits its uses: routes ahead of the protected drop, so the controller
// joins the networks once its rules are ready, and a join that fails, or that lands anywhere but the
// planned network, ends the launch before the agent's box exists. Its packets to a producer's
// address never leave by the default route.
func TestFilteredUsesJoinFailsClosed(t *testing.T) {
	network := usesNetwork{name: "coop-uses-api", subnet: netip.MustParsePrefix("172.30.1.0/24")}
	pair := func(subnet string) []runtime.DockerNetwork {
		return []runtime.DockerNetwork{{Name: network.name, Driver: "bridge", Internal: true, IsolatedGateway: true, Subnets: []netip.Prefix{netip.MustParsePrefix(subnet)}}}
	}
	for name, tc := range map[string]struct {
		connectErr error
		networks   []runtime.DockerNetwork
		address    string
		ok         bool
	}{
		"joined as planned":                    {networks: pair("172.30.1.0/24"), address: "172.30.1.2", ok: true},
		"Docker refused the join":              {networks: pair("172.30.1.0/24"), connectErr: errors.New("network coop-uses-api not found")},
		"the network was removed meanwhile":    {address: "172.30.1.2"},
		"the network was made again elsewhere": {networks: pair("172.30.9.0/24"), address: "172.30.9.2"},
	} {
		t.Run(name, func(t *testing.T) {
			f, d := filteredFixture(t)
			f.uses = usesLinks{consumes: []usesConsumerLink{{name: "api", network: network,
				ports: []UsePort{{ServePort: project.ServePort{Port: 8000}, HostPort: 24000}}}}}
			d.extraNetworks, d.connectAtErr = tc.networks, tc.connectErr
			if tc.address != "" {
				d.joinedAddress = netip.MustParseAddr(tc.address)
			}
			code, err := f.launch(t.Context(), RunSpec{Cmd: []string{"fixture"}}, nil, nil, io.Discard, io.Discard)
			_, _ = f.cleanup("exited")
			if tc.ok {
				if err != nil || code != 7 {
					t.Fatalf("launch = (%d, %v)", code, err)
				}
				if !slices.Contains(d.connected, network.name+"/"+f.ref("controller").ID+"/172.30.1.2/") {
					t.Errorf("joins = %q", d.connected)
				}
				if join, ready, agent := slices.Index(d.log, "connect-at:controller"), slices.Index(d.log, "start:guard"), slices.Index(d.log, "create:agent"); join < ready || join > agent {
					t.Errorf("the controller joined outside its window between readiness and the agent: %v", d.log)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "could not join them") {
				t.Fatalf("launch = (%d, %v), want it refused", code, err)
			}
			if slices.Contains(d.log, "create:agent") {
				t.Fatalf("the agent's box was created after a failed join: %v", d.log)
			}
		})
	}
}
