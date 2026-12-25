package box

import (
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestSessionServiceScope(t *testing.T) {
	const named = "services:\n  db:\n    image: db\n    expose: [5432]\n    labels: [\"coop.service.scheme=postgresql\"]\n    volumes: [data:/var/lib/db]\nvolumes:\n  data: {}\n"
	const bind = "services:\n  db:\n    image: db\n    volumes: ['../src:/code:ro']\n"
	const long = "services:\n  db:\n    image: db\n    volumes:\n      - type: bind\n        source: ../src\n        target: /code\n"
	const rel = ".agent/compose.yml"
	for _, test := range []struct {
		name, host, draft string
		want              bool
	}{
		{"named", named, named, true},
		{"different", named, bind, false},
		{"readonly", bind, bind, true},
		{"long form", long, long, true},
		{"empty", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			if test.host != "" {
				putHostFile(t, host, rel, test.host, 0644)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context(), Serve: true}
			g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			run.gateCheckout = g
			if test.draft != "" {
				putHostFile(t, run.Repo, rel, test.draft, 0644)
			}
			file := run.sessionCompose(ComposeFileAt(run.Repo, rel))
			stack := run.serviceLaunchSpec()
			if (stack.Repo == host) != test.want || (stack.gateCheckout == nil) != test.want || run.gateCheckout != g || run.Repo == host {
				t.Fatalf("wrong scope %s", stack.Repo)
			}
			if test.want && test.host != "" {
				putHostFile(t, host, rel, "services:\n  db:\n    image: db\n    volumes: ['../missing-file:/file:ro']\n", 0644)
				grants := []egress.Grant{{Rule: egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}}}
				if err := checkServiceFilesExist(stack, file, grants); err != nil {
					t.Fatal(err)
				}
				if env := filteredServiceEnv(file, stack, grants); test.host == named && (len(env) != 2 || env[1] != "COOP_SERVICE_DB_URL=postgresql://db:5432") {
					t.Fatalf("changed service URL: %v", env)
				}
				data, err := serviceComposeDefinition(stack.serviceDefinitionContext(t.Context()), file, host, false)
				if err != nil || string(data) != test.host || file != filepath.Join(host, rel) {
					t.Fatalf("definition changed %v %q", err, data)
				}
			}
			run.servePorts = []int{3000}
			var workspace string
			free, release := claimedPortFree(run, func(int) bool { return true }, func(repo string) (func(), bool, error) { workspace = repo; return func() {}, true, nil })
			defer release()
			_, plan, _ := filteredPublish(cfg, run, free)
			if len(plan) != 1 || plan[0].Host != project.HostPort(host, 3000) || workspace != host {
				t.Fatalf("unsteady service URL: %v %s", plan, workspace)
			}
			if name, _, err := projectCacheVolume(run); err != nil {
				t.Fatal(err)
			} else if original, _, err := projectCacheVolume(spec); err != nil || original != name {
				t.Fatalf("cache: %s %s %v", name, original, err)
			}
		})
	}
}

func TestSessionServiceScopeFork(t *testing.T) {
	spec, _ := forkSessionFixture(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	const rel = ".agent/compose.yml"
	putHostFile(t, spec.Repo, rel, "services:\n  db:\n    image: db\n    volumes: ['../src:/code']\n", 0644)
	g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	run.gateCheckout = g
	file := run.sessionCompose(filepath.Join(run.Repo, rel))
	if file != filepath.Join(spec.Repo, rel) || run.serviceLaunchSpec().Repo != spec.Repo || run.serviceLaunchSpec().Repo == spec.ActivityRepo {
		t.Fatalf("fork stack redirected to %q, %q", file, run.serviceLaunchSpec().Repo)
	}
}
