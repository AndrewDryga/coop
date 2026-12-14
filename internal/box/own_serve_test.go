package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// stablePlan is the serve plan of a box that published ports on their stable host ports.
func stablePlan(ports []int) []servePublication {
	var plan []servePublication
	for _, port := range ports {
		plan = append(plan, servePublication{Port: port, Published: true})
	}
	return plan
}

// pairsRemoved is the pair networks d removed, without the throwaway probes every new network leaves.
func pairsRemoved(d *usesDaemon) []string {
	return slices.DeleteFunc(slices.Clone(d.removed), func(name string) bool { return strings.HasPrefix(name, usesProbePrefix) })
}

// quietHost makes nothing on the host answer at a dev server's URL, unless a test says otherwise.
func quietHost(t *testing.T, answers bool) {
	t.Helper()
	was := ownServeAnswers
	t.Cleanup(func() { ownServeAnswers = was })
	ownServeAnswers = func(int) bool { return answers }
}

// ownServeBox plans the links of a box of repo that holds its serve ports, as coop up --serve's
// does, and puts it on its networks at the fixed address, as its join would.
func ownServeBox(t *testing.T, d *usesDaemon, repo string, ports []int, filtered bool) usesLinks {
	t.Helper()
	links := planUsesLinks(context.Background(), d, UsesEnvironment{}, repo, ports, ownServeFor(repo, ports, stablePlan(ports), filtered, true))
	t.Cleanup(func() { links.locksOnly().release() })
	if d.members == nil {
		d.members = map[string]map[string]netip.Addr{}
	}
	for _, link := range links.serves {
		d.members[link.network.name] = map[string]netip.Addr{"serve-" + repo: link.network.producer()}
	}
	return links
}

// locksOnly is the links with no own-serve network to remove, for a test that ends a box but
// inspects its networks afterwards.
func (l usesLinks) locksOnly() usesLinks {
	l.ownNetworks = nil
	return l
}

// A project's other boxes reach its own dev server in the box that holds its serve ports, at the
// host URL, over a network only that checkout's boxes join, for exactly the project's serve ports.
// Another project's serve box, even one serving the same port, is never the one they reach.
func TestOwnServeReachesOnlyThisCheckoutsServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	other := ownServeBox(t, d, "/src/api", []int{3000}, false) // another project, the same box port
	serve := ownServeBox(t, d, "/src/web", []int{3000, 4000}, false)
	if len(serve.consumes) != 0 || len(serve.serves) != 1 || !reflect.DeepEqual(serve.serves[0].ports, []int{3000, 4000}) ||
		serve.serves[0].network.name != usesNetworkName(ownServeConsumer("/src/web", false), "/src/web") ||
		other.serves[0].network.name == serve.serves[0].network.name {
		t.Fatalf("serve box links = %+v", serve)
	}

	links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000, 4000}, nil, false, false))
	defer links.locksOnly().release()
	address := serve.serves[0].network.producer()
	if len(links.consumes) != 1 || links.consumes[0].network.name != serve.serves[0].network.name || len(links.serves) != 0 {
		t.Fatalf("other box links = %+v", links)
	}
	web3000, web4000 := project.HostPort("/src/web", 3000), project.HostPort("/src/web", 4000)
	want := []string{fmt.Sprintf("%d:%s:3000", web3000, address), fmt.Sprintf("%d:%s:4000", web4000, address)}
	if got := links.forwards(); !reflect.DeepEqual(got, want) {
		t.Errorf("forwards = %q, want %q (the serve box of /src/api is at %s)", got, want, other.serves[0].network.producer())
	}
	if producers, _ := links.routes(); !reflect.DeepEqual(producers, []networkgateway.UsesRoute{{Network: netip.PrefixFrom(address, 32), Ports: []int{3000, 4000}}}) {
		t.Errorf("routes = %+v", producers)
	}
	args, _ := usesRunArgs(UsesEnvironment{}, links)
	if want := []string{"-e", fmt.Sprintf("COOP_SERVE_URL_3000=http://localhost:%d", web3000), "-e", fmt.Sprintf("COOP_SERVE_URL_4000=http://localhost:%d", web4000)}; !reflect.DeepEqual(args, want) {
		t.Errorf("args = %q", args)
	}
	note := usesNote(UsesEnvironment{}, links)
	if want := fmt.Sprintf("\nThis project's dev server runs in another box. This box reaches it at the URL a browser on the host uses: "+
		"http://localhost:%d (its port 3000, in COOP_SERVE_URL_3000), http://localhost:%d (its port 4000, in COOP_SERVE_URL_4000). "+
		"Check your changes there instead of starting a second dev server.\n", web3000, web4000); note != want {
		t.Errorf("note = %q\nwant %q", note, want)
	}

	// A fork is a checkout of its own: it reaches its own serve box, never its parent's.
	fork := planUsesLinks(ctx, d, UsesEnvironment{}, "/forks/web-1", nil, ownServeFor("/forks/web-1", []int{3000}, nil, false, false))
	defer fork.locksOnly().release()
	if len(fork.consumes) != 1 || fork.consumes[0].network.name == serve.serves[0].network.name || fork.own.running {
		t.Errorf("fork links = %+v", fork)
	}
}

// A box that holds any of the serve ports, on its stable host port or as the box an editor session
// forwards that port to, is a dev server and reaches none: no forward of its own URL to an empty
// address, no note. An editor box whose session could not take the stable port reaches it. One
// whose serve plan sets the URLs gets no second copy; with no serve box running, the URLs are still
// set and the note says the dev server is not running.
func TestOwnServeWithoutAServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	for what, plan := range map[string][]servePublication{
		"stable":         {{Port: 3000, Published: true}, {Port: 4000}},
		"editor session": {{Port: 3000, Published: true, Bind: 41000}},
	} {
		if own := ownServeFor("/src/web", []int{3000, 4000}, plan, false, true); len(own.reach) != 0 || (usesLinks{own: own}).ownNote() != "" {
			t.Errorf("a box holding a serve port (%s) reaches its own project: %+v", what, own)
		}
	}
	taken := []servePublication{{Port: 3000, Published: true, Bind: 41000, HostTaken: true}}
	if own := ownServeFor("/src/web", []int{3000}, taken, false, true); len(own.reach) != 1 {
		t.Errorf("an editor box whose session lost the stable port does not reach the one that holds it: %+v", own)
	}

	d := &usesDaemon{version: "29.1.0"}
	links := planUsesLinks(context.Background(), d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, true))
	defer links.release()
	if args, forwards := usesRunArgs(UsesEnvironment{}, links); len(args) != 0 || len(forwards) != 1 {
		t.Errorf("a box with a serve plan: args %q, forwards %q", args, forwards)
	}
	if note := usesNote(UsesEnvironment{}, links); links.own.running || !strings.Contains(note, "dev server is not running") || !strings.Contains(note, "no restart of this box") {
		t.Errorf("note = %q", note)
	}

	// On a Docker older than 28 neither side can make the network: the note says so, and nothing is
	// warned at either side.
	old := &usesDaemon{version: "27.5.1"}
	var unreached, serving usesLinks
	if out := captureStderr(t, func() {
		unreached = planUsesLinks(context.Background(), old, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
		serving = planUsesLinks(context.Background(), old, UsesEnvironment{}, "/src/web", []int{3000}, ownServeFor("/src/web", []int{3000}, stablePlan([]int{3000}), true, true))
	}); out != "" {
		t.Errorf("stderr = %q", out)
	}
	if note := usesNote(UsesEnvironment{}, unreached); len(unreached.consumes) != 0 || len(serving.serves) != 0 || !strings.Contains(note, "can't reach this project's dev server") {
		t.Errorf("unreached links %+v, serving %+v, note %q", unreached, serving, note)
	}
}

// A dev server that answers on the host but is on no network this box joins, such as one an older
// Coop started, is not reachable here, which the note says rather than "not running"; the person is
// told to restart it once.
func TestOwnServeAnsweringButUnreachable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, true)
	var links usesLinks
	out := captureStderr(t, func() {
		links = planUsesLinks(context.Background(), &usesDaemon{version: "29.1.0"}, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	})
	defer links.release()
	if note := usesNote(UsesEnvironment{}, links); !strings.Contains(note, "answers on the host at") || !strings.Contains(note, "this box can't reach it") || strings.Contains(note, "not running") {
		t.Errorf("note = %q", note)
	}
	if !strings.Contains(out, "restart it once: coop up --serve") {
		t.Errorf("stderr = %q", out)
	}
}

// The note names only the ports the box forwards: never 53, which the gateway sends to its resolver.
func TestOwnServeNoteNamesForwardedPorts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	links := planUsesLinks(context.Background(), &usesDaemon{version: "29.1.0"}, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{53, 3000}, nil, false, false))
	defer links.release()
	note := usesNote(UsesEnvironment{}, links)
	if strings.Contains(note, "its port 53") || !strings.Contains(note, "its port 3000") || len(links.forwards()) != 1 {
		t.Errorf("note = %q, forwards %q", note, links.forwards())
	}
}

// A filtered box reaches only a serve box that runs filtered too: an open one runs the agent's code
// with no network limits. A filtered serve box serves both kinds of box.
func TestOwnServeFilteredReachesOnlyAFilteredServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	ownServeBox(t, d, "/src/web", []int{3000}, false)
	filtered := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, true, false))
	defer filtered.locksOnly().release()
	if filtered.own.running {
		t.Fatalf("a filtered box found an open serve box: %+v", filtered)
	}

	d = &usesDaemon{version: "29.1.0"}
	serve := ownServeBox(t, d, "/src/web", []int{3000}, true)
	if len(serve.serves) != 2 {
		t.Fatalf("filtered serve box links = %+v", serve)
	}
	_, consumers := serve.routes()
	for _, filtered := range []bool{false, true} {
		links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, filtered, false))
		defer links.locksOnly().release()
		if !links.own.running || !slices.ContainsFunc(consumers, func(route networkgateway.UsesRoute) bool {
			return route.Network == usesIPRange(links.consumes[0].network.subnet) && reflect.DeepEqual(route.Ports, []int{3000})
		}) {
			t.Errorf("filtered=%v: links %+v, serve box routes %+v", filtered, links, consumers)
		}
	}
}

// failingDaemon refuses to create one network, as a full address pool would.
type failingDaemon struct {
	*usesDaemon
	refuse string
}

func (d failingDaemon) CreateIsolatedNetwork(ctx context.Context, name string, subnet, ipRange netip.Prefix, labels map[string]string) error {
	if name == d.refuse {
		return errors.New("all predefined address pools have been fully subnetted")
	}
	return d.usesDaemon.CreateIsolatedNetwork(ctx, name, subnet, ipRange, labels)
}

// A filtered serve box whose network for open boxes can't be made still serves filtered boxes.
func TestOwnServeOneFailedNetworkKeepsTheOther(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	d := failingDaemon{usesDaemon: &usesDaemon{version: "29.1.0"}, refuse: usesNetworkName(ownServeConsumer("/src/web", false), "/src/web")}
	var links usesLinks
	out := captureStderr(t, func() {
		links = planUsesLinks(context.Background(), d, UsesEnvironment{}, "/src/web", []int{3000}, ownServeFor("/src/web", []int{3000}, stablePlan([]int{3000}), true, true))
	})
	defer links.release()
	if len(links.serves) != 1 || links.serves[0].network.name != usesNetworkName(ownServeConsumer("/src/web", true), "/src/web") || !strings.Contains(out, "other boxes can't reach this box") {
		t.Errorf("links %+v, stderr %q", links, out)
	}
}

// Once its box has ended, a box's own-serve networks go when no other box is on them and no launch
// holds them; one with a member stays, and so does a uses: pair network, which coop down removes.
func TestOwnServeReleaseRemovesEmptyNetworks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	port := UsePort{ServePort: project.ServePort{Port: 8000}, HostPort: 24000}
	env := UsesEnvironment{Consumer: "/src/web", Reach: []UsesReach{{Name: "api", Producer: "/src/api", Ports: []UsePort{port}}}}
	links := planUsesLinks(ctx, d, env, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	own, pair := links.consumes[0].network.name, links.consumes[1].network.name
	// Another launch is planning the same network: it holds the lock, so release keeps it.
	held := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	links.release()
	if len(pairsRemoved(d)) != 0 {
		t.Fatalf("removed %q while another launch held the network", d.removed)
	}
	// A box is on it.
	d.members = map[string]map[string]netip.Addr{own: {"other-box": netip.MustParseAddr("172.30.1.2")}}
	held.release()
	if len(pairsRemoved(d)) != 0 {
		t.Fatalf("removed %q while a box was on the network", d.removed)
	}
	d.members = nil
	again := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	again.release()
	if !reflect.DeepEqual(pairsRemoved(d), []string{own}) || slices.Contains(d.removed, pair) {
		t.Fatalf("removed %q, want only %s", d.removed, own)
	}
}

// coop down in a checkout removes its own-serve networks too: they carry its digest as producer.
func TestRemoveUsesNetworksTakesOwnServeNetworks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	d := &usesDaemon{version: "29.1.0"}
	for _, filtered := range []bool{false, true} {
		if _, err := ensureUsesNetwork(context.Background(), d, ownServeConsumer("/src/web", filtered), "/src/web"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ensureUsesNetwork(context.Background(), d, ownServeConsumer("/src/api", false), "/src/api"); err != nil {
		t.Fatal(err)
	}
	if n := removeUsesNetworks(context.Background(), d, "/src/web"); n != 2 || slices.Contains(d.removed, usesNetworkName(ownServeConsumer("/src/api", false), "/src/api")) {
		t.Fatalf("removed %d: %q", n, d.removed)
	}
}

// The daily pass removes the empty uses: networks of a checkout gone for 30 days, found by the
// digest of a path it knows from its records: one with a member stays, and so do a recently missing
// checkout's and a present one's.
func TestReapGoneCheckoutsRemovesEmptyUsesNetworks(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	live, recent, old, busy := filepath.Join(base, "live"), filepath.Join(base, "recent"), filepath.Join(base, "old"), filepath.Join(base, "busy")
	if err := os.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	stampGoneCheckout(t, records, recent, goneCheckoutKept-24*time.Hour)
	stampGoneCheckout(t, records, old, goneCheckoutKept+24*time.Hour)
	stampGoneCheckout(t, records, busy, goneCheckoutKept+24*time.Hour)
	d := &usesDaemon{version: "29.1.0"}
	name := map[string]string{}
	for _, checkout := range []string{live, recent, old, busy} {
		network, err := ensureUsesNetwork(context.Background(), d, ownServeConsumer(checkout, false), checkout)
		if err != nil {
			t.Fatal(err)
		}
		name[checkout] = network.name
	}
	d.members = map[string]map[string]netip.Addr{name[busy]: {"a-box": netip.MustParseAddr("172.30.4.2")}}
	was := goneUsesDocker
	t.Cleanup(func() { goneUsesDocker = was })
	goneUsesDocker = func(context.Context, runtime.Runtime) (usesDocker, func(), error) { return d, func() {}, nil }
	rt, _ := imageAnswersRuntime(t, map[string]string{})
	removed, err := ReapGoneCheckouts(t.Context(), rt)
	if err != nil || removed != 1 || !reflect.DeepEqual(pairsRemoved(d), []string{name[old]}) {
		t.Fatalf("ReapGoneCheckouts = %d, %v; removed %q, want only %s", removed, err, d.removed, name[old])
	}
}

// The own dev server's join is a consumer's: at an address Docker picks, named in its failure, and
// confirmed on the planned subnet at any address, unlike a serving join's fixed one.
func TestOwnServeJoin(t *testing.T) {
	own := usesNetwork{name: "coop-uses-own", subnet: netip.MustParsePrefix("172.30.3.0/24")}
	links := usesLinks{consumes: []usesConsumerLink{{network: own, ports: []UsePort{{ServePort: project.ServePort{Port: 3000}, HostPort: 24000}}}}}
	if joins := links.joins(); len(joins) != 1 || joins[0].serve || joins[0].dependency != "" {
		t.Fatalf("joins = %+v", joins)
	}
	var got []string
	failed := links.attach(func(network string, address netip.Addr, aliases ...string) error {
		got = append(got, strings.Join(append([]string{network, address.String()}, aliases...), " "))
		return errors.New("refused")
	}, nil)
	if !reflect.DeepEqual(got, []string{"coop-uses-own invalid IP"}) || len(failed) != 1 ||
		!strings.Contains(failed[0].Error(), "serve: this box can't reach this project's dev server: network coop-uses-own: refused") {
		t.Fatalf("joins %q, failed %v", got, failed)
	}
	id := strings.Repeat("c", 64)
	d := &usesDaemon{
		networks: []runtime.DockerNetwork{{Name: own.name, Subnets: []netip.Prefix{own.subnet}}},
		members:  map[string]map[string]netip.Addr{own.name: {id: netip.MustParseAddr("172.30.3.2")}},
	}
	if err := links.verifyJoined(context.Background(), d, id); err != nil {
		t.Fatalf("a consumer join at a Docker-picked address: %v", err)
	}
	// The same network as a serving join needs the fixed address.
	serving := usesLinks{serves: []usesServedLink{{network: own, ports: []int{3000}}}}
	if err := serving.verifyJoined(context.Background(), d, id); err == nil {
		t.Fatal("a serving join off the fixed address was confirmed")
	}
}

// The own dev server counts against the gateway's bound on each side: planned first, it leaves one
// route fewer for uses: dependencies, and in the serve box one fewer for consuming projects.
func TestOwnServeCountsAgainstMaxUsesRoutes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	var reach []UsesReach
	for i := range networkgateway.MaxUsesRoutes {
		producer := fmt.Sprintf("/src/dep%d", i)
		reach = append(reach, UsesReach{Name: fmt.Sprintf("dep%d", i), Producer: producer, Ports: []UsePort{{ServePort: project.ServePort{Port: 8000}, HostPort: project.HostPort(producer, 8000)}}})
	}
	var links usesLinks
	captureStderr(t, func() {
		links = planUsesLinks(ctx, d, UsesEnvironment{Consumer: "/src/web", Reach: reach}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	})
	defer links.release()
	if producers, _ := links.routes(); len(links.consumes) != networkgateway.MaxUsesRoutes || links.consumes[0].name != "" || len(producers) != networkgateway.MaxUsesRoutes {
		t.Fatalf("consumer side: %d links, first %q, %d routes", len(links.consumes), links.consumes[0].name, len(producers))
	}

	mapped := project.HostPort("/src/web", 3000)
	for i := range networkgateway.MaxUsesRoutes {
		state := usesState{Path: fmt.Sprintf("/src/user%d", i), Approved: &[]UseGrant{{Name: "web", Location: "/src/web", Ports: []int{mapped}, ServePorts: []int{3000}}}}
		if err := saveUsesState(state); err != nil {
			t.Fatal(err)
		}
	}
	var serving usesLinks
	captureStderr(t, func() {
		serving = planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", []int{3000}, ownServeFor("/src/web", []int{3000}, stablePlan([]int{3000}), false, true))
	})
	defer serving.release()
	if _, consumers := serving.routes(); len(serving.serves) != networkgateway.MaxUsesRoutes || len(consumers) != networkgateway.MaxUsesRoutes {
		t.Fatalf("serve side: %d links, %d routes", len(serving.serves), len(consumers))
	}
}

// editorPlan is the serve plan of an editor session's box: private binds the session forwards to.
func editorPlan(ports ...int) []servePublication {
	var plan []servePublication
	for i, port := range ports {
		plan = append(plan, servePublication{Port: port, Published: true, Bind: 41000 + i})
	}
	return plan
}

// An editor session's box plans its own-serve networks as a serve box does, with the gateway's
// routes for a filtered one, but waits on them at an address Docker picks, and a join that fails
// only warns, so each of the session's warm boxes starts, open or filtered, while another box holds
// the fixed address.
func TestOwnServeEditorBoxWaitsOnStandby(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	quietHost(t, false)
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	ownServeBox(t, d, "/src/web", []int{3000}, true) // coop up --serve's box holds the address
	for _, filtered := range []bool{false, true} {
		own := ownServeFor("/src/web", []int{3000}, editorPlan(3000), filtered, true)
		own.session = "sup1"
		links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, own)
		defer links.locksOnly().release()
		if len(links.consumes) != 0 || len(links.serves) != len(ownServeModes(filtered)) || links.hold == nil || len(links.hold.networks) != len(links.serves) {
			t.Fatalf("filtered=%v: links %+v", filtered, links)
		}
		if _, consumers := links.routes(); len(consumers) != len(links.serves) {
			t.Errorf("filtered=%v: a standby box's gateway admits %+v", filtered, consumers)
		}
		var joined []string
		var failed []error
		out := captureStderr(t, func() {
			failed = links.attach(func(network string, address netip.Addr, aliases ...string) error {
				joined = append(joined, address.String())
				return errors.New("address already in use")
			}, nil)
		})
		if len(failed) != 0 || !slices.Equal(joined, slices.Repeat([]string{"invalid IP"}, len(links.serves))) || !strings.Contains(out, "other boxes can't reach this box") {
			t.Errorf("filtered=%v: joins at %q, failed %v, stderr %q", filtered, joined, failed, out)
		}
		if err := links.verifyJoined(ctx, d, strings.Repeat("c", 64)); err != nil {
			t.Errorf("filtered=%v: a standby join that failed stopped the box: %v", filtered, err)
		}
	}
	// A box no session supervises has no one to name it, so it waits on nothing.
	if links := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, editorPlan(3000), false, true)); len(links.serves) != 0 {
		t.Errorf("an unsupervised editor box planned %+v", links.serves)
	}
}

// A filtered editor box whose standby join fails still starts: the join is no route out of it.
func TestFilteredStandbyJoinNeverStopsTheBox(t *testing.T) {
	f, d := filteredFixture(t)
	network := usesNetwork{name: "coop-uses-own", subnet: netip.MustParsePrefix("172.30.3.0/24")}
	f.uses = usesLinks{serves: []usesServedLink{{network: network, ports: []int{3000}, standby: true}}}
	d.connectAtErr = errors.New("network coop-uses-own not found")
	var code int
	var err error
	captureStderr(t, func() {
		code, err = f.launch(t.Context(), RunSpec{Cmd: []string{"fixture"}}, nil, nil, io.Discard, io.Discard)
	})
	_, _ = f.cleanup("exited")
	if err != nil || code != 7 {
		t.Fatalf("launch = (%d, %v), want the box to start", code, err)
	}
}

// holdDaemon is a Docker whose network members follow each join and leave.
type holdDaemon struct {
	mu      sync.Mutex
	members map[string]map[string]netip.Addr
	moves   []string
	refuse  bool // refuse a join at a fixed address
}

func (d *holdDaemon) ConnectNetworkAt(_ context.Context, network string, ref runtime.DockerRef, address netip.Addr, _ ...string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if address.IsValid() && d.refuse {
		return errors.New("address already in use")
	}
	if !address.IsValid() {
		address = netip.MustParseAddr("172.30.3.5")
	}
	d.members[network][ref.ID] = address
	d.moves = append(d.moves, "join "+address.String())
	return nil
}

func (d *holdDaemon) DisconnectNetwork(_ context.Context, network string, ref runtime.DockerRef) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.members[network], ref.ID)
	d.moves = append(d.moves, "leave")
	return nil
}

func (d *holdDaemon) NetworkMembers(_ context.Context, network string) (map[string]netip.Addr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.members[network]), nil
}

func (d *holdDaemon) address(network, id string) netip.Addr {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.members[network][id]
}

// The box the session names moves to the fixed address, and back to one Docker picks once the
// session names another; it never takes the address from a box that holds it, and never moves on a
// network it is not on.
func TestOwnServeHoldFollowsTheSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	was := ownServeHoldPoll
	ownServeHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { ownServeHoldPoll = was })
	network := usesNetwork{name: "coop-uses-own", subnet: netip.MustParsePrefix("172.30.3.0/24")}
	box := runtime.DockerRef{ID: strings.Repeat("c", 64)}
	standby := netip.MustParseAddr("172.30.3.5")
	d := &holdDaemon{members: map[string]map[string]netip.Addr{network.name: {box.ID: standby}}}
	hold := &ownServeHold{session: "sup1", networks: []usesNetwork{network}}
	hold.start(d, box)
	defer hold.end()
	until := func(want netip.Addr) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); d.address(network.name, box.ID) != want; {
			if time.Now().After(deadline) {
				t.Fatalf("the box is at %s, want %s", d.address(network.name, box.ID), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := SetOwnServeHolder("sup1", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	until(network.producer())
	if err := SetOwnServeHolder("sup1", os.Getpid()+1); err != nil {
		t.Fatal(err)
	}
	until(standby)
	hold.end()

	// Another box holds the address: the named box waits and reports the move unfinished, so the
	// next poll tries again; one whose fixed join is refused goes back to standby.
	other := map[string]netip.Addr{box.ID: standby, "serve-box": network.producer()}
	d = &holdDaemon{members: map[string]map[string]netip.Addr{network.name: other}}
	if hold.move(context.Background(), d, box, true, map[string]bool{}) || len(d.moves) != 0 {
		t.Errorf("took the address from another box: %v", d.moves)
	}
	d = &holdDaemon{members: map[string]map[string]netip.Addr{network.name: {box.ID: standby}}, refuse: true}
	if hold.move(context.Background(), d, box, true, map[string]bool{}) || d.address(network.name, box.ID) != standby {
		t.Errorf("a refused move left the box at %s: %v", d.address(network.name, box.ID), d.moves)
	}
	d = &holdDaemon{members: map[string]map[string]netip.Addr{network.name: {}}}
	if !hold.move(context.Background(), d, box, true, map[string]bool{}) || len(d.moves) != 0 {
		t.Errorf("moved a box onto a network it never joined: %v", d.moves)
	}
	// A box that fell off a network it had joined joins it again at standby.
	if hold.move(context.Background(), d, box, false, map[string]bool{network.name: true}); !d.address(network.name, box.ID).IsValid() {
		t.Errorf("a box off a network it joined stayed off: %v", d.moves)
	}
}

// A box on two networks that takes the address on one while the old holder still leaves the other
// keeps trying until it holds both.
func TestOwnServeHoldFinishesAHalfMove(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	was := ownServeHoldPoll
	ownServeHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { ownServeHoldPoll = was })
	open := usesNetwork{name: "coop-serve-open", subnet: netip.MustParsePrefix("172.30.4.0/24")}
	filtered := usesNetwork{name: "coop-serve-filtered", subnet: netip.MustParsePrefix("172.30.5.0/24")}
	box := runtime.DockerRef{ID: strings.Repeat("d", 64)}
	d := &holdDaemon{members: map[string]map[string]netip.Addr{
		open.name:     {box.ID: netip.MustParseAddr("172.30.4.5")},
		filtered.name: {box.ID: netip.MustParseAddr("172.30.5.5"), "old-holder": filtered.producer()},
	}}
	if err := SetOwnServeHolder("sup2", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	hold := &ownServeHold{session: "sup2", networks: []usesNetwork{open, filtered}}
	hold.start(d, box)
	defer hold.end()
	for deadline := time.Now().Add(5 * time.Second); d.address(open.name, box.ID) != open.producer(); {
		if time.Now().After(deadline) {
			t.Fatal("the named box never took the free address")
		}
		time.Sleep(time.Millisecond)
	}
	d.mu.Lock()
	delete(d.members[filtered.name], "old-holder")
	d.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); d.address(filtered.name, box.ID) != filtered.producer(); {
		if time.Now().After(deadline) {
			t.Fatalf("the box never took the address the old holder left: %s", d.address(filtered.name, box.ID))
		}
		time.Sleep(time.Millisecond)
	}
}

// A serving box whose fixed address an editor session's box still holds waits for it to leave, up
// to ownServeHandoffWait; a holder that stays makes the join fail as before.
func TestServeJoinWaitsForASessionBoxToLeave(t *testing.T) {
	was, wasWait := ownServeHoldPoll, ownServeHandoffWait
	ownServeHoldPoll, ownServeHandoffWait = 2*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { ownServeHoldPoll, ownServeHandoffWait = was, wasWait })
	network := usesNetwork{name: "coop-serve-open", subnet: netip.MustParsePrefix("172.30.6.0/24")}
	links := usesLinks{serves: []usesServedLink{{network: network, ports: []int{3000}}}}
	for _, leaves := range []bool{true, false} {
		tries := 0
		failed := links.attach(func(string, netip.Addr, ...string) error {
			if tries++; leaves && tries > 3 {
				return nil
			}
			return errors.New("address already in use")
		}, func(usesNetwork) bool { return !leaves || tries <= 3 })
		if leaves && (len(failed) != 0 || tries != 4) {
			t.Errorf("a box that left: tries=%d failed=%v", tries, failed)
		}
		if !leaves && (len(failed) != 1 || tries < 2) {
			t.Errorf("a box that stays: tries=%d failed=%v", tries, failed)
		}
	}
	// Another failure, with the address free, fails at once.
	tries := 0
	if failed := links.attach(func(string, netip.Addr, ...string) error { tries++; return errors.New("no such network") },
		func(usesNetwork) bool { return false }); len(failed) != 1 || tries != 1 {
		t.Errorf("a join refused for another reason retried: tries=%d failed=%v", tries, failed)
	}
}
