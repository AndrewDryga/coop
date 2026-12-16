package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

// serveProject is a project folder with this project.yaml and, when compose is set, a Compose file
// with one service, app.
func serveProject(t *testing.T, projectYAML string, compose bool) string {
	t.Helper()
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(projectYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if compose {
		if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  app:\n    image: alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

// upServe runs coop up --serve in repo against a stand-in Docker, with the box launch replaced: it
// returns the exit status, the output, the runtime's calls and the words the launch got (nil when
// none started).
func upServe(t *testing.T, repo string, args ...string) (int, string, string, []string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "runtime.log")
	a := &app{cfg: &config.Config{RepoOverride: repo, AutoUp: true}, rt: composeShim{services: []string{"app"}, log: log}.build(t), rtSet: true}
	var launched []string
	t.Cleanup(stub(&serveLaunch, func(_ *app, argv []string) (int, error) {
		launched = slices.Clone(argv)
		return 7, nil
	}))
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(append([]string{"--serve"}, args...)) })
	calls, _ := os.ReadFile(log)
	return code, out, string(calls), launched
}

const devServer = "serve:\n  ports: [5173]\n  command: npm run dev -- --host 0.0.0.0 'a b'\n"

// In an open project coop up --serve starts the services first, then hands serve.command, split
// like gate:, to coop run's launch, and exits with the launch's status.
func TestUpServeStartsTheServicesThenTheCommand(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: open\n"+devServer, true)
	code, out, calls, launched := upServe(t, repo)
	want := []string{"npm", "run", "dev", "--", "--host", "0.0.0.0", "a b"}
	if code != 7 || !slices.Equal(launched, want) {
		t.Fatalf("coop up --serve = %d, launched %q, want 7 and %q:\n%s", code, launched, want, out)
	}
	if !strings.Contains(calls, " up ") {
		t.Errorf("coop up --serve started no services:\n%s", calls)
	}
	if !strings.Contains(out, "✓ Services ready: app\n\nDev server\n  npm run dev -- --host 0.0.0.0 'a b'\n\n") {
		t.Errorf("output does not report the services, then the dev server:\n%s", out)
	}
}

// A filtered box starts the services its approved rules name on its own network, and an offline one
// reaches none, so coop up --serve leaves the services to the launch there.
func TestUpServeLeavesAFilteredProjectsServicesToTheBox(t *testing.T) {
	for _, mode := range []string{"filtered", "offline"} {
		t.Run(mode, func(t *testing.T) {
			repo := serveProject(t, "box:\n  egress: "+mode+"\n"+devServer, true)
			code, out, calls, launched := upServe(t, repo)
			if code != 7 || len(launched) == 0 {
				t.Fatalf("coop up --serve = %d, launched %q:\n%s", code, launched, out)
			}
			if strings.Contains(calls, "compose") || strings.Contains(out, "Starting services") {
				t.Errorf("coop up --serve started services itself in a %s project:\n%s\n%s", mode, out, calls)
			}
		})
	}
}

// A project without a Compose file has no services, which is no reason to refuse the dev server.
// Plain coop up still refuses it.
func TestUpServeRunsWithoutServices(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: open\n"+devServer, false)
	code, out, calls, launched := upServe(t, repo)
	if code != 7 || len(launched) == 0 || strings.Contains(calls, "compose") {
		t.Fatalf("coop up --serve without services = %d, launched %q:\n%s\n%s", code, launched, out, calls)
	}
	if !strings.HasPrefix(out, "Dev server\n  npm run dev -- --host 0.0.0.0 'a b'\n\n") {
		t.Errorf("dev server heading without Compose: %q", out)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{}.build(t), rtSet: true}
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || !strings.Contains(out, "No services are configured") {
		t.Errorf("coop up without services = %d:\n%s", code, out)
	}
}

// Without serve.command there is nothing to run: coop up --serve says so before it starts anything.
func TestUpServeRefusesWithoutACommand(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: open\nserve:\n  ports: [5173]\n", true)
	code, out, calls, launched := upServe(t, repo)
	if code != 1 || launched != nil || strings.Contains(calls, "compose") {
		t.Fatalf("coop up --serve without a command = %d, launched %q:\n%s\n%s", code, launched, out, calls)
	}
	for _, want := range []string{"No dev server is configured", "serve.command is not set in .agent/project.yaml.", "then run coop up --serve again."} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal lacks %q:\n%s", want, out)
		}
	}
}

// The dev server runs in a box, and a box never starts in the home folder, as coop run refuses it.
func TestUpServeRefusesTheHomeFolder(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: open\n"+devServer, true)
	t.Setenv("HOME", repo)
	code, out, calls, launched := upServe(t, repo)
	if code == 0 || code == 7 || launched != nil || strings.Contains(calls, "compose") {
		t.Fatalf("coop up --serve in the home folder = %d, launched %q:\n%s\n%s", code, launched, out, calls)
	}
}

// Services that do not start stop coop up --serve before any box: the dev server would start
// against services that are not there.
func TestUpServeStopsWhenTheServicesFail(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: open\n"+devServer, false)
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  app:\n    image: alpine\n    privileged: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _, launched := upServe(t, repo)
	if code != 1 || launched != nil || !strings.Contains(out, "privileged is not allowed") {
		t.Fatalf("coop up --serve with refused services = %d, launched %q:\n%s", code, launched, out)
	}
}
