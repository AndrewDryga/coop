package box

import (
	"context"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
)

// A loop or editor session shares the dev server a person runs, and leaves out one that asks for
// its own per run.
func TestUsesEnvironmentInLoops(t *testing.T) {
	uses := []ResolvedUse{
		{Name: "shared", From: UseFromPath, Path: "/p", Use: project.Use{InLoops: project.LoopsShared}, Env: map[string]string{"A": "1"}},
		{Name: "own", From: UseFromPath, Path: "/q", Use: project.Use{InLoops: project.LoopsPrivate}, Env: map[string]string{"B": "2"}},
	}
	env := usesEnvironment(uses, true)
	if _, ok := env.Env["B"]; ok || env.Env["A"] != "1" || !reflect.DeepEqual(env.Private, []string{"own"}) {
		t.Fatalf("loop environment = %+v", env)
	}
	if note := usesNote(env, usesLinks{}); !strings.Contains(note, "in_loops: private") || !strings.Contains(note, "own") {
		t.Errorf("the run is not told: %q", note)
	}
	for kind, want := range map[forkspace.ExecutionKind]bool{
		"": false, forkspace.ExecutionInteractive: false, forkspace.ExecutionForkInteractive: false,
		forkspace.ExecutionLocalLoop: true, forkspace.ExecutionForkLoop: true, forkspace.ExecutionACP: true,
		forkspace.ExecutionForkACP: true, forkspace.ExecutionRemoteSession: true, forkspace.ExecutionReview: true, forkspace.ExecutionGate: true,
	} {
		if got := loopOrSession(kind); got != want {
			t.Errorf("loopOrSession(%q) = %v, want %v", kind, got, want)
		}
	}
}

func TestUsesEnvironmentNamesEachVariableTwice(t *testing.T) {
	api := UsePort{ServePort: project.ServePort{Port: 5173, Name: "api"}, HostPort: 1} // port 1 never answers
	env := usesEnvironment([]ResolvedUse{
		{Name: "server", From: UseFromPath, Path: "/p", Env: map[string]string{"API_URL": "http://localhost:1"}, Ports: []UsePort{api, api}},
		{Name: "remote", From: UseFromOverride, URL: "https://x", Env: map[string]string{"X": "https://x"}},
		{Name: "gone", Use: project.Use{Optional: true}},
		{Name: "own", From: UseFromPath, Path: "/q", Use: project.Use{InLoops: project.LoopsPrivate}, Env: map[string]string{"OWN": "1"}},
	}, false)
	want := map[string]string{
		"API_URL": "http://localhost:1", "COOP_USES_SERVER_API_URL": "http://localhost:1",
		"X": "https://x", "COOP_USES_REMOTE_X": "https://x", "OWN": "1", "COOP_USES_OWN_OWN": "1",
	}
	reach := []UsesReach{{Name: "server", Producer: "/p", Ports: []UsePort{api, api}}}
	if !reflect.DeepEqual(env.Env, want) || !reflect.DeepEqual(env.Reach, reach) || !reflect.DeepEqual(env.Down, []string{"server"}) {
		t.Fatalf("environment = %+v", env)
	}
}

// Every box gets the variables; the forwarders, and silence about reach, come only with a network
// it joins to reach that producer.
func TestUsesRunArgsForwardOverThePairNetwork(t *testing.T) {
	api := UsePort{ServePort: project.ServePort{Port: 8000, Name: "api"}, HostPort: 24000}
	env := UsesEnvironment{Env: map[string]string{"B": "2", "A": "1"}, Reach: []UsesReach{{Name: "server", Producer: "/p", Ports: []UsePort{api}}}}
	links := usesLinks{consumes: []usesConsumerLink{{name: "server", network: usesNetwork{name: "coop-uses-x", subnet: netip.MustParsePrefix("172.30.0.0/24")}, ports: []UsePort{api}}}}
	args, forwards := usesRunArgs(env, links)
	if want := []string{"-e", "A=1", "-e", "B=2"}; !reflect.DeepEqual(args, want) {
		t.Errorf("args = %q", args)
	}
	if want := []string{"24000:172.30.0.254:8000"}; !reflect.DeepEqual(forwards, want) {
		t.Errorf("forwards = %q", forwards)
	}
	if note := usesNote(env, links); note != "" {
		t.Errorf("a box that reaches everything up gets %q", note)
	}
	args, forwards = usesRunArgs(env, usesLinks{})
	if want := []string{"-e", "A=1", "-e", "B=2"}; !reflect.DeepEqual(args, want) || forwards != nil {
		t.Errorf("without a network = %q, %q", args, forwards)
	}
	if note := usesNote(env, usesLinks{}); !strings.Contains(note, "can't reach these projects' dev servers") || !strings.Contains(note, "server") {
		t.Errorf("a box that can't reach its dependency is not told: %q", note)
	}
	if note := usesNote(UsesEnvironment{Down: []string{"api"}}, links); !strings.Contains(note, "not running: api") {
		t.Errorf("a down dependency is not told: %q", note)
	}
}

func TestUsesServiceOverrideKeepsAServicesOwnValue(t *testing.T) {
	workspace := t.TempDir()
	compose := []byte("services:\n  db:\n    image: postgres\n    environment:\n      API_URL: mine\n  worker:\n    image: x\n    environment: [OTHER=1, COOP_USES_SERVER_API_URL]\n  web:\n    image: y\n")
	ctx := WithUsesEnvironment(context.Background(), UsesEnvironment{Env: map[string]string{"API_URL": "http://localhost:1/$x", "COOP_USES_SERVER_API_URL": "http://localhost:1/$x"}})
	path, cleanup, err := writeUsesServiceOverride(ctx, compose, []string{"db", "worker", "web"}, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `services:
  "db":
    environment:
      COOP_USES_SERVER_API_URL: "http://localhost:1/$$x"
  "worker":
    environment:
      API_URL: "http://localhost:1/$$x"
  "web":
    environment:
      API_URL: "http://localhost:1/$$x"
      COOP_USES_SERVER_API_URL: "http://localhost:1/$$x"
`
	if string(body) != want {
		t.Errorf("override =\n%s\nwant\n%s", body, want)
	}
	if path, _, err := writeUsesServiceOverride(context.Background(), compose, []string{"db"}, workspace); path != "" || err != nil {
		t.Errorf("no uses environment wrote %q, %v", path, err)
	}
}
