package sessionsvc

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// An owner-only init file left a healthy database missing one schema on five launches.
// Isolate the mask from the rest of the test process.
func TestPrivateControllerCheckoutCanInitializeServices(t *testing.T) {
	if os.Getenv("COOP_TEST_PRIVATE_CHECKOUT") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPrivateControllerCheckoutCanInitializeServices$")
		cmd.Env = append(os.Environ(), "COOP_TEST_PRIVATE_CHECKOUT=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	old := syscall.Umask(0077)
	defer syscall.Umask(old)
	repo, git := gitrepo.New(t)
	for name, content := range map[string]string{"compose.test.yml": `services:
  db:
    image: postgres:17-alpine
    volumes:
      - ./init.sql:/docker-entrypoint-initdb.d/bootstrap.sql:ro
      - ./.env:/config/secret:ro
      - ./mutable:/config/mutable:rw
      - ./hidden:/config/hidden:ro
      - type: bind
        source: ./settings
        target: /config/settings
        read_only: true
`, "init.sql": "CREATE DATABASE example;", ".env": "PRIVATE=1", "hidden": "hidden", ".coopignore": "hidden\n", "settings": "ok", "mutable": "rw", "other": "private"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-f", ".")
	git("commit", "-qm", "service files")
	f := newReviewTestService(t, repo, 1<<20, nil)
	defer f.Stop()
	f.Job.Runtime = &workerproto.JobRuntime{Version: 1, Compose: "compose.test.yml", Environment: map[string]string{}}
	bound := createReviewSession(t, f, "private-init")
	for _, name := range []string{"init.sql", "settings", ".env", "hidden", "mutable", "other"} {
		x, err := os.Stat(filepath.Join(bound.Workspace, name))
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0600)
		if name == "init.sql" || name == "settings" {
			want = 0644
		}
		if x.Mode().Perm() != want {
			t.Errorf("workspace %s has mode %o, want %o", name, x.Mode().Perm(), want)
		}
	}
}
