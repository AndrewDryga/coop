package box

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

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
	network := runtime.DockerNetwork{Name: name, Internal: true, IsolatedGateway: true, Subnets: []netip.Prefix{subnet}, Labels: labels}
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
// make, or made differently, is refused rather than joined.
func TestEnsureUsesNetwork(t *testing.T) {
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	network, err := ensureUsesNetwork(ctx, d, "/src/web", "/src/api")
	name := usesNetworkName("/src/web", "/src/api")
	if err != nil || network.name != name || network.subnet != netip.MustParsePrefix("172.30.1.0/24") {
		t.Fatalf("network = %+v, %v", network, err)
	}
	// The probe took the subnet Docker picked and was removed; the pair's network declared it.
	if len(d.created) != 2 || !strings.HasPrefix(d.created[0], "coop-uses-probe-") || d.created[1] != name+" 172.30.1.0/24 172.30.1.0/25" ||
		len(d.removed) != 1 || d.removed[0] != strings.Fields(d.created[0])[0] {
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
	} {
		existing := runtime.DockerNetwork{Name: name, Internal: true, IsolatedGateway: true, Subnets: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/24")},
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
// ports joins one per consumer whose approval maps them, for exactly the ports mapped.
func TestPlanUsesLinks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	mapped := project.HostPort("/src/api", 8000)
	for _, state := range []usesState{
		{Path: "/src/web", Approved: &[]UseGrant{{Name: "api", Location: "/src/api", Ports: []int{mapped}}}},
		{Path: "/src/docs", Approved: &[]UseGrant{{Name: "api", Location: "/src/elsewhere", Ports: []int{mapped}}}},
		{Path: "/src/admin"}, // never approved
	} {
		if err := saveUsesState(state); err != nil {
			t.Fatal(err)
		}
	}
	d := &usesDaemon{version: "29.1.0"}
	links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/api", []int{8000, 8001})
	if len(links.consumes) != 0 || len(links.serves) != 1 || links.serves[0].network.name != usesNetworkName("/src/web", "/src/api") ||
		!reflect.DeepEqual(links.serves[0].ports, []int{8000}) {
		t.Fatalf("producer links = %+v", links)
	}
	if links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/api", nil); !links.empty() {
		t.Errorf("a box that serves nothing on its stable ports serves consumers: %+v", links)
	}

	port := UsePort{ServePort: project.ServePort{Port: 8000, Name: "web"}, HostPort: mapped}
	env := UsesEnvironment{Consumer: "/src/web", Reach: []UsesReach{{Name: "api", Producer: "/src/api", Ports: []UsePort{port}}}}
	links = planUsesLinks(ctx, d, env, "/src/web", nil)
	if len(links.consumes) != 1 || links.consumes[0].network.name != usesNetworkName("/src/web", "/src/api") || len(links.serves) != 0 {
		t.Fatalf("consumer links = %+v", links)
	}
	producer := links.consumes[0].network.producer()
	if got := links.forwards(); !reflect.DeepEqual(got, []string{strconv.Itoa(mapped) + ":" + producer.String() + ":8000"}) {
		t.Errorf("forwards = %q", got)
	}
}

// The gateway gets one route per producer address with every mapped port but 53, and one per
// consumer network; each network is joined once, the served ones at the fixed address.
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
	wantConsumers := []networkgateway.UsesRoute{{Network: consumer.subnet, Ports: []int{5173}}}
	if !reflect.DeepEqual(producers, wantProducers) || !reflect.DeepEqual(consumers, wantConsumers) {
		t.Fatalf("routes = %+v, %+v", producers, consumers)
	}
	if got := links.forwards(); !reflect.DeepEqual(got, []string{"24000:172.30.1.254:8000", "24001:172.30.1.254:53", "24002:172.30.1.254:9000"}) {
		t.Errorf("forwards = %q", got)
	}
	joins := func(links usesLinks) []string {
		var joins []string
		links.attach(func(network string, address netip.Addr, aliases ...string) error {
			joins = append(joins, strings.Join(append([]string{network, address.String()}, aliases...), " "))
			return errors.New("refused") // a refused join is a warning, and the next one still runs
		})
		return joins
	}
	// Two dependencies on one producer join its network once, at an address Docker picks.
	if got, want := joins(links), []string{"coop-uses-web 172.30.2.254 " + usesProducerAlias, "coop-uses-api invalid IP"}; !reflect.DeepEqual(got, want) {
		t.Errorf("joins = %q, want %q", got, want)
	}
	// A project that uses itself joins that network once, at the producer's address.
	links.serves = append(links.serves, usesServedLink{network: api, ports: []int{5173}})
	if got, want := joins(links), []string{"coop-uses-web 172.30.2.254 " + usesProducerAlias, "coop-uses-api 172.30.1.254 " + usesProducerAlias}; !reflect.DeepEqual(got, want) {
		t.Errorf("joins = %q, want %q", got, want)
	}
}
