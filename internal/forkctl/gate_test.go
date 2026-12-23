package forkctl

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// gateFor: an explicit COOP_GATE (env/conf) wins; otherwise the parent checkout supplies gate:.
func TestGateFor(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	load := func(t *testing.T) *config.Config {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	repoWith := func(t *testing.T, body string) string {
		repo := t.TempDir()
		os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
		if body != "" {
			os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(body), 0o644)
		}
		return repo
	}

	t.Run("project gate used when COOP_GATE unset", func(t *testing.T) {
		a := &Control{cfg: load(t)}
		want := []gateCheck{{command: []string{"make", "check"}}}
		if g, err := a.gateFor(repoWith(t, "gate: make check\n")); err != nil || !reflect.DeepEqual(g, want) {
			t.Errorf("project gate = %v, %v; want %v, nil", g, err, want)
		}
	})
	t.Run("named checks keep the file's order", func(t *testing.T) {
		a := &Control{cfg: load(t)}
		want := []gateCheck{{name: "test", command: []string{"go", "test", "./..."}}, {name: "lint", command: []string{"make", "lint"}}}
		if g, err := a.gateFor(repoWith(t, "gate:\n  test: go test ./...\n  lint: make lint\n")); err != nil || !reflect.DeepEqual(g, want) {
			t.Errorf("named checks = %v, %v; want %v, nil", g, err, want)
		}
	})
	t.Run("explicit COOP_GATE beats the file", func(t *testing.T) {
		t.Setenv("COOP_GATE", "go test ./...")
		a := &Control{cfg: load(t)}
		want := []gateCheck{{command: []string{"go", "test", "./..."}}}
		for _, body := range []string{"gate: make check\n", "gate:\n  lint: make lint\n"} {
			if g, err := a.gateFor(repoWith(t, body)); err != nil || !reflect.DeepEqual(g, want) {
				t.Errorf("explicit COOP_GATE must win over %q, got %v, %v", body, g, err)
			}
		}
	})
	t.Run("neither set → no gate", func(t *testing.T) {
		if g, err := (&Control{cfg: load(t)}).gateFor(repoWith(t, "")); err != nil || len(g) != 0 {
			t.Errorf("no gate anywhere → empty, nil; got %v, %v", g, err)
		}
	})
	t.Run("invalid project fails even with an explicit gate", func(t *testing.T) {
		t.Setenv("COOP_GATE", "go test ./...")
		a := &Control{cfg: load(t)}
		if g, err := a.gateFor(repoWith(t, "gate: [\n")); err == nil || len(g) != 0 {
			t.Fatalf("invalid project gate = %v, %v; want error", g, err)
		}
	})
}

// fixtureGate supplies a test image without pulling or building it.
func fixtureGate(t *testing.T, c *Control, repo, image string) gatePlan {
	t.Helper()
	if image == "" {
		return gatePlan{}
	}
	checks, err := c.gateFor(repo)
	if err != nil {
		t.Fatal(err)
	}
	return gatePlan{image: image, checks: checks}
}
