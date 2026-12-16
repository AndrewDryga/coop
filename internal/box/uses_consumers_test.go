package box

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

// consumerCheckout is a folder at parent/name whose project serves body's serve: block.
func consumerCheckout(t *testing.T, parent, name, serve string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(filepath.Join(dir, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, project.File), []byte(serve), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func localURL(repo string, port int) string {
	return "http://localhost:" + strconv.Itoa(project.HostPort(repo, port))
}

func TestShutdownReadsLiteralConsumerDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state[1]")
	t.Setenv("XDG_STATE_HOME", root)
	if err := saveUsesState(usesState{Path: "/web", Approved: &[]UseGrant{{Name: "api", Location: "/api"}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := readUsesConsumers("/api", true); err != nil || len(got) != 1 || got[0].path != "/web" {
		t.Fatalf("consumer missing: %+v, %v", got, err)
	}
	bad := filepath.Join(root, "file")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", bad)
	if _, err := readUsesConsumers("/api", true); err == nil {
		t.Fatal("a failed directory read must prevent shutdown")
	}
}

// A producer's boxes get the URLs of the checkouts whose approved uses: resolve to it, and of no
// other: not one whose uses: name it but nobody approved, nor one approved for another checkout.
// Two checkouts with one folder name that serve one port give one variable to the path that sorts
// first; every URL stays in COOP_CONSUMER_URLS.
func TestConsumerEnvironmentListsApprovedConsumers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	producer := consumerCheckout(t, root, "api", "serve:\n  ports: [8000]\n")
	mapped := project.HostPort(producer, 8000)
	web := consumerCheckout(t, root, "immersive-web", "serve:\n  ports: [3000, {port: 5173, scheme: https}]\n")
	twin := consumerCheckout(t, filepath.Join(root, "zz"), "immersive.web", "serve:\n  ports: [3000, 4000]\n")
	pending := consumerCheckout(t, root, "pending", "serve:\n  ports: [3000]\n")
	other := consumerCheckout(t, root, "other", "serve:\n  ports: [3000]\n")
	grant := []UseGrant{{Name: "api", Location: producer, Ports: []int{mapped}, ServePorts: []int{8000}}}
	for _, state := range []usesState{
		{Path: web, Approved: &grant},
		{Path: twin, Approved: &grant},
		{Path: pending, Overrides: map[string]UsesOverride{"api": {Target: producer}}}, // never approved
		{Path: other, Approved: &[]UseGrant{{Name: "api", Location: filepath.Join(root, "elsewhere"), Ports: []int{mapped}, ServePorts: []int{8000}}}},
	} {
		if err := saveUsesState(state); err != nil {
			t.Fatal(err)
		}
	}
	p, err := project.Load(producer)
	if err != nil {
		t.Fatal(err)
	}
	env := ResolveUsesEnvironment(context.Background(), producer, p, "").Env
	webSecure := "https://localhost:" + strconv.Itoa(project.HostPort(web, 5173))
	want := map[string]string{
		"COOP_CONSUMER_URLS":                   localURL(web, 3000) + "," + webSecure + "," + localURL(twin, 3000) + "," + localURL(twin, 4000),
		"COOP_CONSUMER_IMMERSIVE_WEB_3000_URL": localURL(web, 3000),
		"COOP_CONSUMER_IMMERSIVE_WEB_5173_URL": webSecure,
		"COOP_CONSUMER_IMMERSIVE_WEB_4000_URL": localURL(twin, 4000),
	}
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("producer environment = %v\nwant %v", env, want)
	}
}

// A producer nobody uses gets COOP_CONSUMER_URLS empty, so its dev server reads it without a check;
// a project that serves nothing has no consumers and gets no such variable.
func TestConsumerEnvironmentEmptyAndAbsent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	env := ResolveUsesEnvironment(context.Background(), root, &project.Project{Serve: project.Serve{Ports: []int{8000}}}, "").Env
	if got, ok := env["COOP_CONSUMER_URLS"]; !ok || got != "" || len(env) != 1 {
		t.Fatalf("a producer with no consumers = %v", env)
	}
	if env := ResolveUsesEnvironment(context.Background(), root, &project.Project{}, "").Env; len(env) != 0 {
		t.Fatalf("a project that serves nothing = %v", env)
	}
}

func TestConsumerName(t *testing.T) {
	for path, want := range map[string]string{
		"/src/immersive-web": "IMMERSIVE_WEB",
		"/src/Web.v2":        "WEB_V2",
		"/src/café":          "CAF_", // one underscore per character, not per byte
	} {
		if got := consumerName(path); got != want {
			t.Errorf("consumerName(%q) = %q, want %q", path, got, want)
		}
	}
}
