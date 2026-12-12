package box

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

func TestUsesEnvironmentNamesEachVariableTwice(t *testing.T) {
	api := UsePort{ServePort: project.ServePort{Port: 5173, Name: "api"}, HostPort: 1} // port 1 never answers
	env := usesEnvironment([]ResolvedUse{
		{Name: "server", From: UseFromPath, Path: "/p", Env: map[string]string{"API_URL": "http://localhost:1"}, Ports: []UsePort{api, api}},
		{Name: "remote", From: UseFromOverride, URL: "https://x", Env: map[string]string{"X": "https://x"}},
		{Name: "gone", Use: project.Use{Optional: true}},
	})
	want := map[string]string{
		"API_URL": "http://localhost:1", "COOP_USES_SERVER_API_URL": "http://localhost:1",
		"X": "https://x", "COOP_USES_REMOTE_X": "https://x",
	}
	if !reflect.DeepEqual(env.Env, want) || !reflect.DeepEqual(env.Ports, []int{1}) || !reflect.DeepEqual(env.Down, []string{"server"}) {
		t.Fatalf("environment = %+v", env)
	}
}

func TestUsesRunArgsForwardOnlyInAnOpenBox(t *testing.T) {
	env := UsesEnvironment{Env: map[string]string{"B": "2", "A": "1"}, Ports: []int{24000}}
	args, forwards := usesRunArgs(env, true)
	if want := []string{"-e", "A=1", "-e", "B=2", "--add-host", "host.docker.internal:host-gateway"}; !reflect.DeepEqual(args, want) {
		t.Errorf("open args = %q", args)
	}
	if want := []string{"24000:host.docker.internal:24000"}; !reflect.DeepEqual(forwards, want) {
		t.Errorf("open forwards = %q", forwards)
	}
	args, forwards = usesRunArgs(env, false)
	if want := []string{"-e", "A=1", "-e", "B=2"}; !reflect.DeepEqual(args, want) || forwards != nil {
		t.Errorf("filtered = %q, %q", args, forwards)
	}
	if note := usesNote(env, false); !strings.Contains(note, "filtered networking") {
		t.Errorf("a filtered box is not told: %q", note)
	}
	if note := usesNote(UsesEnvironment{Down: []string{"api"}}, true); !strings.Contains(note, "not running: api") {
		t.Errorf("a down dependency is not told: %q", note)
	}
	if note := usesNote(env, true); note != "" {
		t.Errorf("an open box with everything up gets %q", note)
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
