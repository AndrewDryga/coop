package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func startAutomaticTestServices(rt runtime.Runtime, workspace, file string, stdout, stderr io.Writer, exposedRoots ...string) (startedServices, error) {
	return startServicesFileContext(context.Background(), rt, workspace, file, "", "", nil, stdout, stderr, false, true, nil, nil, exposedRoots...)
}

func startDefaultTestServices(rt runtime.Runtime, repo string, stdout, stderr io.Writer) (startedServices, error) {
	return startAutomaticTestServices(rt, repo, ComposeFileAt(repo, filepath.Join(".agent", "compose.yml")), stdout, stderr)
}

// UpServicesReviewed starts file's services the way ComposeStart.Up does, without its locks.
func UpServicesReviewed(rt runtime.Runtime, workspace, file string, review *ServiceStartReview, stdout, stderr io.Writer, exposedRoots ...string) (ServiceStart, error) {
	started, err := startServicesFileContext(context.Background(), rt, workspace, file, "", "", nil, stdout, stderr, false, false, review, nil, exposedRoots...)
	return ServiceStart{Names: started.names, Ports: started.ports}, err
}

// TestAutoUpServices: box.Run auto-starts sibling services only when enabled (COOP_AUTO_UP),
// the box is on the services network, it's online, and the runtime has compose — Apple
// `container` does not.
func TestAutoUpServices(t *testing.T) {
	cases := []struct {
		name    string
		autoUp  bool
		network bool
		egress  string
		rtName  string
		reuse   bool
		review  bool
		probe   bool
		want    bool
	}{
		{"defaults: on, networked, online, docker", true, true, "open", "docker", false, false, false, true},
		{"COOP_AUTO_UP=0 opts out", false, true, "open", "docker", false, false, false, false},
		{"no services network (COOP_NETWORK=0)", true, false, "open", "docker", false, false, false, false},
		{"offline box (COOP_EGRESS=offline)", true, true, "none", "docker", false, false, false, false},
		{"Apple container has no compose", true, true, "open", "container", false, false, false, false},
		{"read-only retry reuses prepared services", true, true, "open", "docker", true, false, false, false},
		{"reviewer inspects worker evidence without starting services", true, true, "open", "docker", false, true, false, false},
		{"a model probe only lists models", true, true, "open", "docker", false, false, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &config.Config{AutoUp: c.autoUp, Egress: c.egress}
			spec := RunSpec{Network: c.network, ReuseServices: c.reuse, Review: c.review}
			if c.probe {
				spec.ActivityRole = forkspace.ExecutionRoleProbe
			}
			if got := autoUpServices(cfg, spec, runtime.Runtime{Name: c.rtName}); got != c.want {
				t.Errorf("autoUpServices = %v, want %v", got, c.want)
			}
		})
	}
}

// recorderRuntime returns a runtime whose binary is a shim that appends its args to a recorder
// file and exits 0 — so a test can assert whether `compose up` was actually invoked.
func recorderRuntime(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "rt")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in\n" +
		"  *\"config --services\"*) printf '%s\\n' db ;;\n" +
		"esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

// dockerRecorder is a runtime whose binary is named docker, so Docker-only support resolves as it
// does on the qualified runtime, and records every invocation's exact argv: one line per
// invocation with NUL-separated arguments, so an empty argument survives.
func dockerRecorder(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\n{ printf '%s\\0' \"$@\"; printf '\\n'; } >> " + strconv.Quote(recorder) + "\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

// recordedRun returns the argv of the one `run` invocation the recorder saw.
func recordedRun(t *testing.T, recorder string) []string {
	t.Helper()
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	var runs [][]string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		args := strings.Split(strings.TrimSuffix(line, "\x00"), "\x00")
		if len(args) > 0 && args[0] == "run" {
			runs = append(runs, args)
		}
	}
	if len(runs) != 1 {
		t.Fatalf("recorded %d run invocations, want 1:\n%q", len(runs), data)
	}
	return runs[0]
}

func TestStopSessionServicesUsesImmutableOwnershipLabels(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	shim := filepath.Join(t.TempDir(), "runtime")
	// One owned sidecar on the project's network; once the sidecar is gone the network is unused.
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in *label=*) [ \"$1\" = ps ] && echo owned-sidecar ;; esac\n" +
		"if [ \"$1\" = network ] && [ \"$2\" = ls ]; then echo '[\"net-1\",\"net-1-name\"]'; fi\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Cleanup must not depend on an agent-controlled file remaining present or valid.
	if err := os.Remove(compose); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := StopSessionServices(context.Background(), runtime.Runtime{Name: shim}, repo, repo); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	want := "ps -q -a --filter label=com.docker.compose.project=" + ComposeProject(repo) +
		" --filter label=com.docker.compose.project.working_dir=" + filepath.Join(repo, ".agent") + "\n" +
		"rm -f owned-sidecar\n" +
		"network ls --no-trunc --filter label=com.docker.compose.project=" + ComposeProject(repo) + " --format [{{json .ID}},{{json .Name}}]\n" +
		"ps -q -a --filter network=net-1 --filter network=net-1-name\n" +
		"network rm net-1\n" +
		workspaceVolumeListing(ComposeProject(repo)) + "\n"
	if got := string(data); got != want {
		t.Fatalf("service cleanup calls = %q, want %q", got, want)
	}
}

func TestStopServicesForOwnerRemovesOnlyThatRunsData(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := "loop-one"
	projectName := ComposeProjectFor(repo, owner)
	volume := projectName + "_pgdata"
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	shim := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"if [ \"$1 $2\" = \"volume ls\" ]; then echo " + strconv.Quote(volume) + "; fi\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StopServicesForOwner(context.Background(), runtime.Runtime{Name: shim}, repo, repo, owner, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"label=com.docker.compose.project=" + projectName,
		"volume rm " + volume,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("owner cleanup missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "label=com.docker.compose.project="+ComposeProject(repo)+" ") {
		t.Fatalf("owner cleanup selected the development project:\n%s", got)
	}
}

// The volumes go even when the project's networks could not: once its containers are gone no
// sweep finds the project again, so a volume left behind stays for good.
func TestStopServicesForOwnerRemovesVolumesPastANetworkFailure(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	volume := ComposeProjectFor(repo, "loop-one") + "_pgdata"
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	shim := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"if [ \"$1 $2\" = \"network ls\" ]; then exit 1; fi\n" +
		"if [ \"$1 $2\" = \"volume ls\" ]; then echo " + strconv.Quote(volume) + "; fi\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StopServicesForOwner(context.Background(), runtime.Runtime{Name: shim}, repo, repo, "loop-one", true); err == nil {
		t.Fatal("a failed network listing was not reported")
	}
	if data, err := os.ReadFile(recorder); err != nil || !strings.Contains(string(data), "volume rm "+volume) {
		t.Fatalf("the volume stayed after a network failure:\n%s", data)
	}
}

// Automatic service start validates the compose file before running it: a valid file reaches `compose up`,
// an unsafe one is refused with a naming error and NO compose command is ever run.
func TestAutomaticServiceStartValidates(t *testing.T) {
	t.Run("valid file runs compose up", func(t *testing.T) {
		repo := t.TempDir()
		os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
		os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
			[]byte("services:\n  db:\n    image: postgres:18\n"), 0o644)
		rec := filepath.Join(t.TempDir(), "rec")
		if _, err := startDefaultTestServices(recorderRuntime(t, rec), repo, io.Discard, io.Discard); err != nil {
			t.Fatalf("valid file should run: %v", err)
		}
		out, _ := os.ReadFile(rec)
		if !strings.Contains(string(out), "compose") || !strings.Contains(string(out), "up -d --wait --remove-orphans") {
			t.Errorf("expected `compose ... up` to run, recorder has: %q", out)
		}
	})

	t.Run("unsafe file is refused, compose never runs", func(t *testing.T) {
		repo := t.TempDir()
		os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
		os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
			[]byte("services:\n  x:\n    image: a\n    privileged: true\n"), 0o644)
		rec := filepath.Join(t.TempDir(), "rec")
		_, err := startDefaultTestServices(recorderRuntime(t, rec), repo, io.Discard, io.Discard)
		if err == nil {
			t.Fatal("an unsafe compose file must be refused")
		}
		if !strings.Contains(err.Error(), "refusing to run compose.yml") {
			t.Errorf("error should name the refused file, got: %v", err)
		}
		if out, readErr := os.ReadFile(rec); readErr == nil && strings.Contains(string(out), " up ") {
			t.Errorf("compose must NOT start for a refused file, but recorder has: %q", out)
		} else if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
	})

	t.Run("no compose file is a no-op", func(t *testing.T) {
		rec := filepath.Join(t.TempDir(), "rec")
		dir := t.TempDir()
		services, err := startDefaultTestServices(recorderRuntime(t, rec), dir, io.Discard, io.Discard)
		if err != nil {
			t.Fatalf("no compose file should be a nil no-op: %v", err)
		}
		if len(services.names) != 0 {
			t.Fatalf("no compose file services = %v, want none", services)
		}
		if _, statErr := os.Stat(rec); statErr == nil {
			t.Error("compose must not run when there's no file")
		}
	})
}

func TestAutomaticServiceStartRefusesExternalVolumes(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	rt := recorderRuntime(t, recorder)
	if _, err := startAutomaticTestServices(rt, repo, compose, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "coop up") {
		t.Fatalf("automatic external-volume start = %v, want explicit host startup refusal", err)
	}
	if data, err := os.ReadFile(recorder); err == nil && strings.Contains(string(data), " up ") {
		t.Fatalf("Compose ran before external-volume refusal:\n%s", data)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := UpServicesReviewed(rt, repo, compose, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("an unreviewed direct start accepted an external volume")
	}
	reviewRT := serviceReviewRuntime(t, recorder)
	review, err := ReviewServiceStart(repo, compose, reviewRT, true)
	if err != nil || review == nil || !review.VolumeApprovalNeeded {
		t.Fatalf("external volume review = %v, %v", review, err)
	}
	if err := review.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	if _, err := UpServicesReviewed(reviewRT, repo, compose, review, io.Discard, io.Discard); err != nil {
		t.Fatalf("reviewed coop up path refused the external volume: %v", err)
	}
	local := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data]\nvolumes:\n  customer: {}\n"
	if err := os.WriteFile(compose, []byte(local), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := startAutomaticTestServices(rt, repo, compose, io.Discard, io.Discard); err != nil {
		t.Fatalf("automatic startup refused ordinary project-owned storage: %v", err)
	}
}

func TestServiceLaunchRevalidatesBindAfterSandboxWindow(t *testing.T) {
	t.Setenv(forkspace.TestExecutionRegistryRootEnv, t.TempDir())
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	live := filepath.Join(repo, "live.txt")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(live, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  app:\n    image: alpine\n    volumes: [\"./live.txt:/app/live.txt:ro\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sandbox, err := forkspace.LockServiceLaunch(context.Background(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	rt := recorderRuntime(t, recorder)
	done := make(chan error, 1)
	go func() {
		// The start takes the launch lock itself, so it waits for the sandbox window to close.
		_, err := startServicesFileContext(context.Background(), rt, repo, compose, "loop-one", "", nil, io.Discard, io.Discard, false, false, nil, nil)
		done <- err
	}()
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, live); err != nil {
		sandbox()
		<-done
		t.Skipf("symlink unsupported: %v", err)
	}
	sandbox()

	err = <-done
	if err == nil || !strings.Contains(err.Error(), "outside the repo") {
		t.Fatalf("replaced bind source reached service launch: %v", err)
	}
	if data, readErr := os.ReadFile(recorder); readErr == nil && strings.Contains(string(data), " up ") {
		t.Fatalf("Compose ran after bind source escaped:\n%s", data)
	} else if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
}

func TestServiceLaunchRefusesRunningWritableComposeBind(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	shim := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$1\" in ps) echo sidecar ;; inspect) echo '{\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"" + repo + "\",\"RW\":true}],\"Requested\":null}' ;; esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := startAutomaticTestServices(runtime.Runtime{Name: shim}, repo, compose, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "running Compose service") {
		t.Fatalf("live writable sidecar = %v, want actionable refusal", err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), " up ") {
		t.Fatalf("Compose started after live writable bind refusal:\n%s", data)
	}
}

func TestServiceLaunchRefusesCaseAliasedRunningWritableBind(t *testing.T) {
	// t.TempDir itself ends in digits, so uppercasing its basename
	// would skip even on a case-insensitive filesystem.
	dir := t.TempDir()
	repo, alias := filepath.Join(dir, "project"), filepath.Join(dir, "PROJECT")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	left, leftErr := os.Stat(repo)
	right, rightErr := os.Stat(alias)
	if leftErr != nil || rightErr != nil || !os.SameFile(left, right) {
		t.Skip("host filesystem does not provide a case alias")
	}
	shim := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$1\" in ps) echo sidecar ;; inspect) echo '{\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"" + alias + "\",\"RW\":true}],\"Requested\":null}' ;; esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := refuseRunningServiceWriters(t.Context(), runtime.Runtime{Name: shim}, repo); err == nil || !strings.Contains(err.Error(), "running Compose service") {
		t.Fatalf("case-aliased writable sidecar was missed: %v", err)
	}
}

func TestReviewedServiceStartRefusesChangedComposeBeforeRuntime(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	rt := serviceReviewRuntime(t, recorder)
	review, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := review.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte(strings.Replace(body, "customer-data", "other-data", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = UpServicesReviewed(rt, repo, compose, review, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "changed after review") {
		t.Fatalf("swapped Compose review = %v, want refusal", err)
	}
	if data, readErr := os.ReadFile(recorder); readErr == nil && strings.Contains(string(data), " up ") {
		t.Fatalf("Compose started after review swap:\n%s", data)
	}
}

func TestDownServicesRejectsInvalidProjectBeforeRuntime(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box:\n  egres: none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	err := DownServices(recorderRuntime(t, recorder), repo, repo, false, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), project.File) {
		t.Fatalf("service teardown = %v, want policy error", err)
	}
	if _, statErr := os.Stat(recorder); !os.IsNotExist(statErr) {
		t.Fatalf("runtime was invoked before policy validation: %v", statErr)
	}
}

func composeRuntimeWithServices(t *testing.T, recorder string, services []string, serviceExit int) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "rt")
	var script strings.Builder
	script.WriteString("#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n")
	script.WriteString("case \"$*\" in\n  *\"config --services\"*)\n")
	for _, service := range services {
		script.WriteString("    printf '%s\\n' " + strconv.Quote(service) + "\n")
	}
	if serviceExit != 0 {
		script.WriteString("    exit " + strconv.Itoa(serviceExit) + "\n")
	}
	script.WriteString("    ;;\nesac\n")
	if err := os.WriteFile(shim, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

func composeOverrideRuntime(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "rt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in\n" +
		"  *\"config --format json\"*) printf '%s\\n' " + strconv.Quote(`{"services":{"keycloak":{"expose":["8443"]}}}`) + " ;;\n" +
		"  *\"config --services\"*) printf '%s\\n' keycloak ;;\n" +
		"esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

func testComposeRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
		[]byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func testComposeRepoWithServices(t *testing.T, services ...string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	var compose strings.Builder
	compose.WriteString("services:\n")
	for _, service := range services {
		compose.WriteString("  " + service + ":\n    image: example/" + service + "\n")
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(compose.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

// Compose prints `config --services` in an order that changes between runs, so the ready line
// follows the file instead.
func TestServiceStartNamesServicesInFileOrder(t *testing.T) {
	repo := testComposeRepoWithServices(t, "web", "db", "api")
	rt := composeRuntimeWithServices(t, filepath.Join(t.TempDir(), "rec"), []string{"api", "db", "web"}, 0)

	got, err := startDefaultTestServices(rt, repo, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web", "db", "api"}; !slices.Equal(got.names, want) {
		t.Fatalf("services = %v, want file order %v", got.names, want)
	}
}

func TestInFileOrderPutsUndeclaredNamesLast(t *testing.T) {
	services := []string{"zeta", "extra", "db", "web"}
	inFileOrder(services, []byte("x-base: &all\n  web: {image: a}\n  db: {image: b}\nservices: *all\n"))
	if want := []string{"web", "db", "extra", "zeta"}; !slices.Equal(services, want) {
		t.Fatalf("services = %v, want %v", services, want)
	}
}

func TestAutomaticServiceStartReturnsResolvedServiceNames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		services []string
	}{
		{name: "db and keycloak", services: []string{"db", "keycloak"}},
		{name: "different names", services: []string{"api", "worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testComposeRepoWithServices(t, tc.services...)
			rec := filepath.Join(t.TempDir(), "rec")
			rt := composeRuntimeWithServices(t, rec, tc.services, 0)

			got, err := startDefaultTestServices(rt, repo, io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.names, tc.services) {
				t.Fatalf("services = %v, want Compose order %v", got, tc.services)
			}
			data, err := os.ReadFile(rec)
			if err != nil {
				t.Fatal(err)
			}
			calls := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(data)), "\n"), func(call string) bool { return strings.HasPrefix(call, "ps ") })
			if len(calls) != 3 {
				t.Fatalf("expected port discovery, service discovery and up: %s", data)
			}
			ports := assertComposeSnapshotCall(t, calls[0], repo, "config --format json")
			config := assertComposeSnapshotCall(t, calls[1], repo, "config --services")
			up := assertComposeSnapshotCall(t, calls[2], repo, "up -d --wait --remove-orphans")
			if ports != config || config != up {
				t.Fatalf("discovery/startup did not use one approved snapshot:\n%s", data)
			}
		})
	}
}

// One resolved configuration answers both which ports to publish and which services to start: each
// further Compose call costs a good part of a second on a busy host. The generated port override is
// built from that answer, so only startup merges it.
func TestAutomaticServiceStartResolvesTheComposeFileOnce(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  keycloak:\n    image: example/keycloak\n    expose: [8443]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(t.TempDir(), "rec")

	services, err := startDefaultTestServices(composeOverrideRuntime(t, rec), repo, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(services.names, []string{"keycloak"}) {
		t.Fatalf("services = %v, want [keycloak]", services)
	}

	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	calls := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(data)), "\n"), func(call string) bool { return strings.HasPrefix(call, "ps ") })
	if len(calls) != 2 || !strings.HasSuffix(calls[0], " config --format json") || !strings.HasSuffix(calls[1], " up -d --wait --remove-orphans") {
		t.Fatalf("want one configuration read, then up:\n%s", data)
	}
	override := func(call string) (files []string) {
		fields := strings.Fields(call)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "-f" && strings.Contains(filepath.Base(fields[i+1]), "coop-compose-override-") {
				files = append(files, fields[i+1])
			}
		}
		return files
	}
	if got := override(calls[0]); len(got) != 0 {
		t.Fatalf("the configuration read merged an override built from its own answer: %v", got)
	}
	if got := override(calls[1]); len(got) != 1 {
		t.Fatalf("startup merged %d port overrides, want 1:\n%s", len(got), data)
	}
}

func TestAutomaticServiceStartStopsWhenServiceDiscoveryFails(t *testing.T) {
	repo := testComposeRepoWithServices(t, "db", "keycloak")
	rec := filepath.Join(t.TempDir(), "rec")
	rt := composeRuntimeWithServices(t, rec, nil, 23)

	services, err := startDefaultTestServices(rt, repo, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "compose config --services exited with status 23") {
		t.Fatalf("discovery error = %v, want named compose failure", err)
	}
	if len(services.names) != 0 {
		t.Fatalf("failed discovery returned services %v", services)
	}
	data, readErr := os.ReadFile(rec)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(data), " up -d ") {
		t.Fatalf("compose up must not run after discovery fails:\n%s", data)
	}
}

func TestDownServicesUsesCurrentProjectAndVolumePolicy(t *testing.T) {
	repo := testComposeRepo(t)
	rec := filepath.Join(t.TempDir(), "rec")
	if err := DownServices(recorderRuntime(t, rec), repo, repo, true, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(calls) != 3 || calls[2] != workspaceVolumeListing(ComposeProject(repo)) {
		t.Fatalf("runtime calls = %q, want Compose down, project network inventory and the workspace volume", calls)
	}
	assertComposeSnapshotCall(t, calls[0], repo, "down --remove-orphans --volumes")
	if calls[1] != "network ls --no-trunc --filter label=com.docker.compose.project="+ComposeProject(repo)+" --format [{{json .ID}},{{json .Name}}]" {
		t.Fatalf("network inventory = %q, want the current project", calls[1])
	}
}

func TestDownServicesCleansOnlyUnusedProjectNetworks(t *testing.T) {
	for _, tc := range []struct {
		name, failure, wantErr string
	}{
		{"unused and attached", "", ""},
		{"inventory fails", "network ls", "list "},
		{"attachment inspection fails", "ps", "list containers on network unused"},
		{"removal fails", "network rm", "network rm unused"},
		{"compose fails", "compose", "compose down exited with status 23"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testComposeRepo(t)
			recorder := filepath.Join(t.TempDir(), "calls")
			shim := filepath.Join(t.TempDir(), "rt")
			script := "#!/bin/sh\n" +
				"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
				"case \"$*\" in\n" +
				"  " + strconv.Quote(tc.failure) + "*) "
			if tc.failure != "" {
				script += "exit 23"
			} else {
				script += ":"
			}
			script += " ;;\nesac\n" +
				"case \"$*\" in\n" +
				"  'network ls '*) printf '%s\\n' '[\"unused\",\"unused-name\"]' '[\"running\",\"running-name\"]' '[\"stopped\",\"stopped-name\"]' ;;\n" +
				"  'ps -q -a --filter network=running '*) echo live-container ;;\n" +
				"  'ps -q -a --filter network=stopped '*) echo stopped-container ;;\n" +
				"esac\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			err := DownServices(runtime.Runtime{Name: shim}, repo, repo, false, io.Discard, io.Discard)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("down error = %v, want %q", err, tc.wantErr)
			}
			data, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(strings.TrimSpace(string(data)), "\n")
			assertComposeSnapshotCall(t, calls[0], repo, "down --remove-orphans")
			if tc.failure == "compose" {
				if len(calls) != 1 {
					t.Fatalf("cleanup followed failed Compose down: %s", data)
				}
				return
			}
			want := "network ls --no-trunc --filter label=com.docker.compose.project=" + ComposeProject(repo) + " --format [{{json .ID}},{{json .Name}}]"
			if len(calls) < 2 || calls[1] != want {
				t.Fatalf("missing exact-project network inventory %q: %s", want, data)
			}
			if tc.failure == "" {
				want := []string{want, "ps -q -a --filter network=unused --filter network=unused-name", "network rm unused",
					"ps -q -a --filter network=running --filter network=running-name",
					"ps -q -a --filter network=stopped --filter network=stopped-name", workspaceVolumeListing(ComposeProject(repo))}
				if !slices.Equal(calls[1:], want) {
					t.Fatalf("network cleanup = %q, want %q", calls[1:], want)
				}
			}
			if strings.Contains(string(data), "volume rm") || strings.Contains(string(data), "--volumes") {
				t.Fatalf("ordinary down deleted data: %s", data)
			}
		})
	}
}

func TestDownServicesFileVolumesDeletesOnlyReviewedTargets(t *testing.T) {
	repo := testComposeRepo(t)
	file := filepath.Join(repo, ".agent", "compose.yml")
	// Simulate an edit after the user reviewed the original runtime volume list.
	if err := os.WriteFile(file, []byte("services:\n  db:\n    image: postgres:18\nvolumes:\n  unreviewed:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(t.TempDir(), "rec")
	reviewed := []ServiceVolume{{Name: "reviewed-data"}}
	if err := DownServicesFileVolumes(recorderRuntime(t, rec), repo, file, reviewed, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(calls) != 4 || calls[2] != workspaceVolumeListing(ComposeProject(repo)) {
		t.Fatalf("runtime calls = %q, want Compose down, project network inventory, the workspace volume and one exact volume removal", calls)
	}
	assertComposeSnapshotCall(t, calls[0], repo, "down --remove-orphans")
	if calls[1] != "network ls --no-trunc --filter label=com.docker.compose.project="+ComposeProject(repo)+" --format [{{json .ID}},{{json .Name}}]" {
		t.Fatalf("network inventory = %q, want the current project", calls[1])
	}
	if calls[3] != "volume rm reviewed-data" {
		t.Fatalf("volume removal = %q, want only the reviewed target", calls[2])
	}
}

// workspaceVolumeListing is how a teardown looks for the project's workspace volume (removeWorkspaceVolume).
func workspaceVolumeListing(project string) string {
	return "volume ls -q --filter label=com.docker.compose.project=" + project + " --filter label=com.docker.compose.volume"
}

func assertComposeSnapshotCall(t *testing.T, call, repo, action string) string {
	t.Helper()
	if !strings.HasSuffix(call, " "+action) {
		t.Fatalf("missing action %q: %s", action, call)
	}
	base := strings.TrimSuffix(call, " "+action)
	prefix := "compose -p " + ComposeProject(repo) + " --project-directory " +
		filepath.Join(repo, ".agent") + " --env-file " + os.DevNull + " -f "
	if !strings.HasPrefix(base, prefix) {
		t.Fatalf("snapshot lost project/path/environment authority: %s", call)
	}
	path := strings.TrimPrefix(base, prefix)
	if path == filepath.Join(repo, ".agent", "compose.yml") {
		t.Fatal("runtime used mutable repository source")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("snapshot was not cleaned up: %v", err)
	}
	return base
}

// Sidecars start only when no other box is running in the project: LiveBoxes reports every
// running box except the caller's own execution.
func TestLiveBoxesExcludesOwnExecution(t *testing.T) {
	repo := t.TempDir()
	if live, err := LiveBoxes(repo, ""); err != nil || len(live) != 0 {
		t.Fatalf("empty project = %v, %v; want no live boxes", live, err)
	}
	first, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionInteractive, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, first) })
	if live, err := LiveBoxes(repo, first.ID); err != nil || len(live) != 0 {
		t.Fatalf("own execution counted as another box: %v, %v", live, err)
	}
	live, err := LiveBoxes(repo, "")
	if err != nil || len(live) != 1 || live[0].Record.ID != first.ID {
		t.Fatalf("live boxes = %v, %v; want the one running box", live, err)
	}
	if got := liveBoxNames(live); !slices.Equal(got, []string{"a box in a terminal"}) {
		t.Fatalf("names = %q", got)
	}
	if err := forkspace.EndExecution(repo, first); err != nil {
		t.Fatal(err)
	}
	if live, err := LiveBoxes(repo, ""); err != nil || len(live) != 0 {
		t.Fatalf("ended execution still live: %v, %v", live, err)
	}
}

// The refusal names the folder Coop would not use, and points at TMPDIR only when TMPDIR chose it:
// for a folder derived from the project, changing TMPDIR fixes nothing.
func TestExposedTempDirNamesTheRefusedFolder(t *testing.T) {
	workspace := t.TempDir()
	inside := filepath.Join(workspace, "run")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(inside)
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpdir := range []bool{true, false} {
		t.Run(fmt.Sprintf("TMPDIR=%v", tmpdir), func(t *testing.T) {
			if tmpdir {
				t.Setenv("TMPDIR", inside)
			}
			_, err := privateTempDirUnder(inside, workspace, "coop-test-")
			var exposed *ExposedTempDirError
			if !errors.Is(err, ErrExposedTempDir) || !errors.As(err, &exposed) || exposed.Dir != resolved || exposed.FromTMPDIR != tmpdir {
				t.Fatalf("err = %#v, want the refused folder %s", err, resolved)
			}
			if mentions := strings.Contains(err.Error(), "TMPDIR"); mentions != tmpdir || !strings.Contains(err.Error(), resolved) {
				t.Errorf("message %q names TMPDIR=%v, want %v and the folder", err, mentions, tmpdir)
			}
		})
	}
}
