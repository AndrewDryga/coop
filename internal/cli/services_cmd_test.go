package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The refusal names the folder Coop would not use, and tells the person to change TMPDIR only when
// TMPDIR chose that folder.
func TestComposeRefusalNamesTheExposedFolder(t *testing.T) {
	for _, tc := range []struct {
		fromTMPDIR bool
		want, not  string
	}{
		{true, "The temporary directory /work/tmp is inside a folder exposed to an agent.", "Keep that folder"},
		{false, "co:op's private folder /work/run is inside a folder exposed to an agent.", "TMPDIR"},
	} {
		dir := "/work/run"
		if tc.fromTMPDIR {
			dir = "/work/tmp"
		}
		err := &box.ExposedTempDirError{Dir: dir, FromTMPDIR: tc.fromTMPDIR}
		out := captureStderr(t, func() { reportExit(-1, composeRefusal("Could not start services", "compose.yml", err, "coop up")) })
		if !strings.Contains(out, tc.want) || strings.Contains(out, tc.not) {
			t.Errorf("TMPDIR=%v refusal:\n%s\nwant %q and no %q", tc.fromTMPDIR, out, tc.want, tc.not)
		}
	}
}

// coop up names every setting it refuses on a line of its own, with the service and line, and runs
// nothing.
func TestUpNamesEveryRefusedComposeSetting(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  app:\n    image: alpine\n    privileged: true\n    cap_add: [NET_ADMIN]\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"app"}}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	want := "✗ Could not start services from .agent/compose.yml\n\n" +
		"      Service \"app\": privileged is not allowed (line 4).\n" +
		"      Service \"app\": cap_add is not allowed (line 5).\n\n" +
		"  Fix .agent/compose.yml, then run coop up again.\n"
	if code != 1 || !strings.Contains(out, want) || strings.Contains(out, "unmarshal") || strings.Contains(out, "[Compose output]") {
		t.Fatalf("refused settings = %d:\n%s\nwant:\n%s", code, out, want)
	}
}

// coop up names every file its services bind and the host lacks, each on its own line by service and
// repository path, and says to create them: the Compose file is not what to fix. It starts nothing.
func TestUpNamesEveryMissingServiceFile(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  keycloak:\n    image: example/keycloak:1\n    volumes:\n" +
		"      - \"../dev/certs/tls.crt:/certs/tls.crt:ro\"\n      - \"../dev/certs/tls.key:/certs/tls.key:ro\"\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "runtime.log")
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"keycloak"}, log: log}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	want := "✗ Could not start services from .agent/compose.yml\n\n" +
		"      Service keycloak needs dev/certs/tls.crt, which does not exist.\n" +
		"      Service keycloak needs dev/certs/tls.key, which does not exist.\n\n" +
		"  Create them on the host, then run coop up again.\n"
	if code != 1 || !strings.Contains(out, want) || strings.Contains(out, repo) || strings.Contains(out, "Starting services") {
		t.Fatalf("missing files = %d:\n%s\nwant, with no absolute path:\n%s", code, out, want)
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "compose ") {
		t.Fatalf("coop up ran Compose with files missing:\n%s", calls)
	}
}

// An agent can break or delete the Compose file after coop up. coop down still stops the project's
// containers, by the Compose project label coop derived from the workspace path, and runs nothing
// from the file: no Compose command at all. With --delete-volumes it deletes the reviewed volumes.
func TestDownWithoutAValidComposeFile(t *testing.T) {
	for name, tc := range map[string]struct {
		compose string // "" deletes the file
		args    []string
		want    []string
	}{
		"refused setting": {
			compose: "services:\n  app:\n    image: alpine\n    privileged: true\n",
			want:    []string{"Could not use .agent/compose.yml: Service \"app\": privileged is not allowed (line 4).", "✓ Services stopped\n  Stored data was kept."},
		},
		"deleted file": {
			want: []string{".agent/compose.yml does not exist.", "✓ Services stopped\n  Stored data was kept."},
		},
		"deleted file, delete volumes": {
			args: []string{"--delete-volumes", "--yes"},
			want: []string{".agent/compose.yml does not exist.", "✓ Services stopped; 1 volume deleted"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(box.ServiceStateRootEnv, t.TempDir())
			repo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.compose != "" {
				if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(tc.compose), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			project := composeProjectName(t, repo)
			log := filepath.Join(t.TempDir(), "runtime.log")
			shim := composeShim{services: []string{"app"}, running: []string{"0f1e2d3c4b5a"}, volumes: []string{project + "_data"}, log: log}
			a := &app{cfg: &config.Config{RepoOverride: repo}, rt: shim.build(t), rtSet: true}
			var code int
			var err error
			out := captureTerminal(t, func() { code, err = a.cmdDown(tc.args) })
			if code != 0 || err != nil {
				t.Fatalf("coop down = (%d, %v), want success:\n%s", code, err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("output does not say %q:\n%s", want, out)
				}
			}
			data, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			calls := string(data)
			if !strings.Contains(calls, "ps -q -a --filter label=com.docker.compose.project="+project+"\nrm -f 0f1e2d3c4b5a\n") {
				t.Errorf("the project's containers were not removed by their label:\n%s", calls)
			}
			if strings.HasPrefix(calls, "compose ") || strings.Contains(calls, "\ncompose ") {
				t.Errorf("coop down ran Compose with the file it could not trust:\n%s", calls)
			}
			if deleted := strings.Contains(calls, "volume rm "+project+"_data\n"); deleted != (len(tc.args) > 0) {
				t.Errorf("volume deleted = %v, want %v:\n%s", deleted, len(tc.args) > 0, calls)
			}
		})
	}
}

// A bind that reaches the repository through a link to it cannot be mounted by a start. coop up says
// so before it announces a start or asks anything, naming the spelling to use, and coop down still
// stops the services through the same file.
func TestUpRefusesAndDownStopsABindThatReachesTheRepoByAnotherPath(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	for _, dir := range []string{filepath.Join(repo, ".agent"), filepath.Join(repo, "data")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	source := filepath.Join(parent, "link-to-repo", "data")
	if err := os.Symlink(repo, filepath.Dir(source)); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [\"" + source + ":/data\"]\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(command func(*app) (int, error)) (int, string, string) {
		t.Helper()
		log := filepath.Join(t.TempDir(), "runtime.log")
		a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"db"}, log: log}.build(t), rtSet: true}
		var code int
		out := captureTerminal(t, func() { code, _ = command(a) })
		calls, _ := os.ReadFile(log)
		return code, out, string(calls)
	}

	code, out, calls := run(func(a *app) (int, error) { return a.cmdUp(nil) })
	want := "✗ Could not start services from .agent/compose.yml\n\n" +
		"      Service \"db\": bind mount \"" + source + "\" reaches the repo by another path — write it as \"../data\".\n\n" +
		"  Fix .agent/compose.yml, then run coop up again.\n"
	if code != 1 || !strings.Contains(out, want) || strings.Contains(out, "Starting services") {
		t.Errorf("coop up = %d:\n%s\nwant, before any start:\n%s", code, out, want)
	}
	if strings.Contains(calls, "compose ") {
		t.Errorf("coop up ran Compose for a file it refused:\n%s", calls)
	}

	code, out, calls = run(func(a *app) (int, error) { return a.cmdDown(nil) })
	if code != 0 || !strings.Contains(out, "✓ Services stopped") || strings.Contains(out, "Could not use") {
		t.Errorf("coop down = %d:\n%s", code, out)
	}
	if !strings.Contains(calls, " down --remove-orphans\n") {
		t.Errorf("coop down did not stop the services through the Compose file:\n%s", calls)
	}
}

// A failed service's output is its own text: it cannot drive the terminal or forge a line.
func TestFailedServicesReasonKeepsServiceOutputInert(t *testing.T) {
	got := failedServicesReason([]runtime.FailedService{
		{Service: "web", ExitCode: 1, Output: []byte("ok\r\n\x1b[2Jcleared\n")},
		{Service: "db", Unhealthy: true},
	})
	want := "Service \"web\" exited with status 1. Its last output:\n  ok\n  \\u001B[2Jcleared\n" +
		"Service \"db\" failed its healthcheck. It printed nothing.\n"
	if got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// Progress for a wrapper with a hashed name says nothing a person can use; its failure still shows.
func TestDistinctLinesHidesHashedContainerProgress(t *testing.T) {
	var out bytes.Buffer
	d := &distinctLines{w: &out}
	_, _ = d.Write([]byte(" Container coop-fs-438b3f018f2558a35aab-service Running \n" +
		" Container coop-fs-438b3f018f2558a35aab-service Error dependency failed\n" +
		" Container web-1 Running \n"))
	want := " Container coop-fs-438b3f018f2558a35aab-service Error dependency failed\n Container web-1 Running \n"
	if out.String() != want {
		t.Errorf("shown = %q", out.String())
	}
}
