package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/secretscan"
)

// Every service setup offers renders, on its own, a Compose file with one service under its own
// name, a pinned major tag of the image it is recognised by, a healthcheck that `coop up` can wait
// on, its named volume declared and mounted, and the ports a filtered box's rule allows. Each
// block was also brought up with docker compose until healthy when it was added; this test keeps
// the shape those runs proved.
func TestComposeCatalogBlocks(t *testing.T) {
	if len(composeCatalog) != len(ComposeServices) {
		t.Fatalf("composeCatalog has %d entries, ComposeServices %d", len(composeCatalog), len(ComposeServices))
	}
	pinned := regexp.MustCompile(`^[a-z0-9./-]+:v?[0-9]+(-[a-z]+)?$`)
	services, volumes := map[string]string{}, map[string]string{}
	for _, name := range ComposeServices {
		t.Run(name, func(t *testing.T) {
			unit, ok := composeCatalog[name]
			if !ok {
				t.Fatal("offered but missing from composeCatalog")
			}
			if other, taken := services[unit.service]; taken {
				t.Errorf("service name %s is also %s's", unit.service, other)
			}
			services[unit.service] = name
			if len(unit.ports) == 0 || slices.ContainsFunc(unit.ports, func(port int) bool { return port < 1 || port > 65535 }) {
				t.Errorf("ports %v: want at least one valid port", unit.ports)
			}
			var doc struct {
				Services map[string]struct {
					Image       string   `yaml:"image"`
					Volumes     []string `yaml:"volumes"`
					Healthcheck struct {
						Test     []string `yaml:"test"`
						Interval string   `yaml:"interval"`
						Retries  int      `yaml:"retries"`
					} `yaml:"healthcheck"`
				} `yaml:"services"`
				Volumes map[string]any `yaml:"volumes"`
			}
			if err := yaml.Unmarshal([]byte(composeFor([]string{name})), &doc); err != nil {
				t.Fatalf("not valid YAML: %v", err)
			}
			svc, ok := doc.Services[unit.service]
			if len(doc.Services) != 1 || !ok {
				t.Fatalf("want only service %s, got %v", unit.service, doc.Services)
			}
			if !pinned.MatchString(svc.Image) || !strings.HasPrefix(svc.Image, unit.image) {
				t.Errorf("image %q: want a pinned major tag starting %q", svc.Image, unit.image)
			}
			if check := svc.Healthcheck; len(check.Test) < 2 || check.Test[0] != "CMD" && check.Test[0] != "CMD-SHELL" ||
				check.Interval == "" || check.Retries < 1 {
				t.Errorf("healthcheck %+v: want a CMD test with an interval and retries", check)
			}
			mounted := slices.ContainsFunc(svc.Volumes, func(v string) bool { return strings.HasPrefix(v, unit.volume+":") })
			if _, declared := doc.Volumes[unit.volume]; unit.volume != "" && (!declared || !mounted) {
				t.Errorf("volume %s: declared %v, mounted %v", unit.volume, declared, mounted)
			}
			if unit.volume == "" && (len(doc.Volumes) != 0 || len(svc.Volumes) != 0) {
				t.Errorf("volumes %v %v used but not named in the catalog", doc.Volumes, svc.Volumes)
			}
			if other, taken := volumes[unit.volume]; unit.volume != "" && taken {
				t.Errorf("volume %s is also %s's", unit.volume, other)
			}
			volumes[unit.volume] = name
			if unit.note == "" {
				t.Error("no connection note")
			}
		})
	}
	// Every service at once is still one valid file.
	var whole map[string]any
	if err := yaml.Unmarshal([]byte(composeFor(ComposeServices)), &whole); err != nil {
		t.Fatalf("all services together: %v", err)
	}
}

func TestComposeFor(t *testing.T) {
	// Nothing chosen → empty (so no .agent/compose.yml is written).
	if got := composeFor(nil); got != "" {
		t.Errorf("composeFor(nil) = %q, want empty", got)
	}
	// redis only → redis service + redisdata volume + the REDIS_URL hint; no db, no DATABASE_URL note.
	r := composeFor([]string{"redis"})
	if !strings.Contains(r, "  redis:") || !strings.Contains(r, "redisdata:") {
		t.Errorf("redis-only compose wrong:\n%s", r)
	}
	if strings.Contains(r, "  db:") || strings.Contains(r, "pgdata") || strings.Contains(r, "DATABASE_URL") {
		t.Errorf("redis-only compose leaked postgres:\n%s", r)
	}
	// postgres only → db + pgdata + the DATABASE_URL hint; no redis.
	p := composeFor([]string{"postgres"})
	if !strings.Contains(p, "  db:") || !strings.Contains(p, "pgdata:") || !strings.Contains(p, "DATABASE_URL") {
		t.Errorf("postgres-only compose wrong:\n%s", p)
	}
	if strings.Contains(p, "  redis:") {
		t.Errorf("postgres-only compose leaked redis:\n%s", p)
	}
	// Both → both services, rendered in ComposeServices order (postgres before redis) regardless
	// of the argument order.
	b := composeFor([]string{"redis", "postgres"})
	if i, j := strings.Index(b, "  db:"), strings.Index(b, "  redis:"); i < 0 || j < 0 || i > j {
		t.Errorf("both-compose: want db then redis:\n%s", b)
	}
	// An unknown service is ignored: the parser refuses it before here, and nothing is written.
	if got := composeFor([]string{"mongo"}); got != "" {
		t.Errorf("unknown service should yield empty: %q", got)
	}
	if got := composeFor([]string{"mongo", "redis"}); got != composeFor([]string{"redis"}) {
		t.Errorf("unknown service beside a known one changed the file:\n%s", got)
	}
}

// The real scaffolded file with every service — coop's own output — lands at .agent/compose.yml (the
// committed location) and passes the secret scanner. box's TestScaffoldedComposeValidates holds
// that it passes the box's compose validation too.
func TestScaffoldedComposeLandsAndPassesTheSecretScanner(t *testing.T) {
	repo := t.TempDir()
	if err := WriteCompose(repo, ComposeServices); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, filepath.FromSlash(project.DefaultCompose))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("WriteCompose must write %s: %v", project.DefaultCompose, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if findings := secretscan.ScanFile(project.DefaultCompose, string(content)); len(findings) != 0 {
		t.Fatalf("coop's own scaffolded compose file must pass its secret scanner: %+v", findings)
	}
}
