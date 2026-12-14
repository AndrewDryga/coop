package box

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
)

// ownServeBox plans the links of a box of repo that holds its serve ports, as coop up --serve's
// does, and puts it on its networks at the fixed address, as its join would.
func ownServeBox(t *testing.T, d *usesDaemon, repo string, ports []int, filtered bool) usesLinks {
	t.Helper()
	links := planUsesLinks(context.Background(), d, UsesEnvironment{}, repo, ports, ownServeFor(repo, ports, ports, filtered, true))
	t.Cleanup(links.release)
	if d.members == nil {
		d.members = map[string]map[string]netip.Addr{}
	}
	for _, link := range links.serves {
		d.members[link.network.name] = map[string]netip.Addr{"serve-" + repo: link.network.producer()}
	}
	return links
}

// A project's other boxes reach its own dev server in the box that holds its serve ports, at the
// host URL, over a network only that checkout's boxes join, for exactly the project's serve ports.
// Another project's serve box, even one serving the same port, is never the one they reach.
func TestOwnServeReachesOnlyThisCheckoutsServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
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
	defer links.release()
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
	if !strings.Contains(note, "runs in another box") || !strings.Contains(note, fmt.Sprintf("http://localhost:%d (its port 3000, in COOP_SERVE_URL_3000)", web3000)) {
		t.Errorf("note = %q", note)
	}

	// A fork is a checkout of its own: it reaches its own serve box, never its parent's.
	fork := planUsesLinks(ctx, d, UsesEnvironment{}, "/forks/web-1", nil, ownServeFor("/forks/web-1", []int{3000}, nil, false, false))
	defer fork.release()
	if len(fork.consumes) != 1 || fork.consumes[0].network.name == serve.serves[0].network.name || fork.own.running {
		t.Errorf("fork links = %+v", fork)
	}
}

// A box that holds any of the serve ports is the serve box and reaches none; one whose serve plan
// sets the URLs gets no second copy; with no serve box running, the URLs are still set and the note
// says the dev server is not running.
func TestOwnServeWithoutAServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if own := ownServeFor("/src/web", []int{3000, 4000}, []int{3000}, false, true); len(own.reach) != 0 || own.note() != "" {
		t.Errorf("a box holding a serve port reaches its own project: %+v", own)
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

	// On a Docker older than 28 the box can't reach it: the note says so, and nothing is warned.
	old := &usesDaemon{version: "27.5.1"}
	var unreached usesLinks
	if out := captureStderr(t, func() {
		unreached = planUsesLinks(context.Background(), old, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, false, false))
	}); out != "" {
		t.Errorf("stderr = %q", out)
	}
	if note := usesNote(UsesEnvironment{}, unreached); len(unreached.consumes) != 0 || !strings.Contains(note, "can't reach this project's dev server") {
		t.Errorf("unreached links %+v, note %q", unreached, note)
	}
}

// A filtered box reaches only a serve box that runs filtered too: an open one runs the agent's code
// with no network limits. A filtered serve box serves both kinds of box.
func TestOwnServeFilteredReachesOnlyAFilteredServeBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	d := &usesDaemon{version: "29.1.0"}
	ownServeBox(t, d, "/src/web", []int{3000}, false)
	filtered := planUsesLinks(ctx, d, UsesEnvironment{}, "/src/web", nil, ownServeFor("/src/web", []int{3000}, nil, true, false))
	defer filtered.release()
	if filtered.own.running || !strings.Contains(filtered.own.note(), "not running in a filtered box") {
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
		defer links.release()
		if !links.own.running || !slices.ContainsFunc(consumers, func(route networkgateway.UsesRoute) bool {
			return route.Network == usesIPRange(links.consumes[0].network.subnet) && reflect.DeepEqual(route.Ports, []int{3000})
		}) {
			t.Errorf("filtered=%v: links %+v, serve box routes %+v", filtered, links, consumers)
		}
	}
}
