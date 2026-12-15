//go:build boxruntimee2e

package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func composeTestRuntime(t *testing.T) runtime.Runtime {
	t.Helper()
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if rt.AppleReady() {
		PrepareRuntimeState(t, rt, &config.Config{})
		old := lifelineExecutable
		lifelineExecutable = os.Executable
		t.Cleanup(func() { lifelineExecutable = old })
	}
	if err != nil {
		t.Fatal(err)
	}

	if !rt.IsApple() {
		composeDockerTest = true
	}
	return rt
}

// Config resolution does not start a service or publish a port.
func TestRuntimeComposeSnapshot(t *testing.T) {
	t.Setenv("literal", "synthetic-host-value-must-not-be-imported")
	t.Setenv("COOP_AUDIT_UNSET", "")
	rt := composeTestRuntime(t)
	repo, source := writeCompose(t, `services:
  db:
    image: postgres:18
    environment: ["PASSWORD=$$literal", "EMPTY="]
    volumes: ["./data:/data:ro"]
    ports: [{target: 5432, host_ip: 127.0.0.1}]
`)
	args, cleanup, _, err := snapshotComposeArgs(repo, source, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.WriteFile(filepath.Join(filepath.Dir(source), ".env"),
		[]byte("BAD=${COOP_AUDIT_UNSET:?implicit env file must not be read}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if err := runCompose(rt, &out, &stderr, "config", append(args, "config", "--format", "json")); err != nil {
		t.Fatalf("resolve snapshot: %v: %s", err, stderr.String())
	}
	var doc struct {
		Services map[string]struct {
			Environment map[string]string
			Volumes     []struct {
				Type, Source string
				Volume       struct{ Subpath string }
			}
			Ports []struct {
				HostIP string `json:"host_ip"`
			}
		}
		Volumes map[string]struct {
			DriverOpts map[string]string `json:"driver_opts"`
		}
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	db := doc.Services["db"]
	// Compose's rendered model retains the escape for reuse as a Compose input.
	if db.Environment["PASSWORD"] != "$$literal" || db.Environment["EMPTY"] != "" {
		t.Fatalf("literal environment changed: %+v", db.Environment)
	}
	// ./data is the compose file's folder's, a subpath of the volume bound to the canonical workspace.
	realRepo, _ := filepath.EvalSymlinks(repo)
	if len(db.Volumes) != 1 || db.Volumes[0].Type != "volume" || db.Volumes[0].Source != serviceWorkspaceVolume || db.Volumes[0].Volume.Subpath != ".agent/data" {
		t.Fatalf("snapshot changed relative bind anchor: %+v", db.Volumes)
	}
	if device := doc.Volumes[serviceWorkspaceVolume].DriverOpts["device"]; device != realRepo {
		t.Fatalf("workspace volume is bound to %q, want %q", device, realRepo)
	}
	if len(db.Ports) != 1 || db.Ports[0].HostIP != "127.0.0.1" {
		t.Fatalf("automatic publication lost loopback: %+v", db.Ports)
	}
}

// Real Compose merges the shadow override by target: a directory bind of the repo hands the sidecar
// a decoy at .env, and a direct bind of .env is replaced by the decoy — the raw file never reaches it.
func TestRuntimeComposeShadowsRepoSecretsIntoSidecars(t *testing.T) {
	rt := composeTestRuntime(t)
	repo, source := writeCompose(t, `services:
  db:
    image: alpine
    volumes: ["../:/repo:ro", "../.env:/env:ro"]
`)
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("COOP_SYNTHETIC_CANARY=not-a-real-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, cleanup, _, err := snapshotComposeArgs(repo, source, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var out, stderr bytes.Buffer
	if err := runCompose(rt, &out, &stderr, "config", append(args, "config", "--format", "json")); err != nil {
		t.Fatalf("compose config: %v\n%s", err, stderr.String())
	}
	var doc struct {
		Services map[string]struct {
			Volumes []struct {
				Source, Target, Type string
				Volume               struct{ Subpath string }
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	byTarget := map[string]string{}
	for _, v := range doc.Services["db"].Volumes {
		byTarget[v.Target] = v.Source
		if v.Type == "volume" {
			byTarget[v.Target] = v.Source + ":" + v.Volume.Subpath
		}
	}
	realRepo, _ := filepath.EvalSymlinks(repo)
	fromRepo := func(src string) bool { return strings.HasPrefix(src, repo) || strings.HasPrefix(src, realRepo) }
	decoyRoot, err := serviceStateRoot("decoys")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/env", "/repo/.env"} {
		src := byTarget[target]
		if src == "" || fromRepo(src) || filepath.Dir(src) != decoyRoot {
			t.Errorf("%s is bound from %q; want the decoy, never the repo's .env\n%s", target, src, out.String())
		}
	}
	if src := byTarget["/repo"]; src != serviceWorkspaceVolume+":" {
		t.Errorf("/repo is mounted from %q; want the workspace volume's root, the repo itself", src)
	}
}

func TestRuntimeComposeLogicalOwnersShareSourceButNotServices(t *testing.T) {
	rt := composeTestRuntime(t)
	repo, source := writeCompose(t, `services:
  probe:
    image: alpine:3.24.4
    command: ["sh", "-c", "sleep 300"]
    expose: ["8080"]
    volumes:
      - data:/data
      - ../live.txt:/workspace/live.txt:ro
volumes:
  data: {}
`)
	live := filepath.Join(repo, "live.txt")
	if err := os.WriteFile(live, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const loopOwner = "runtime-loop"
	t.Cleanup(func() {
		_ = StopServicesForOwner(context.Background(), rt, repo, repo, loopOwner, true)
		_ = StopServicesForOwner(context.Background(), rt, repo, repo, "", true)
	})

	dev, err := startServicesFileContext(t.Context(), rt, repo, source, "", "", nil, io.Discard, io.Discard, false, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	loop, err := startServicesFileContext(t.Context(), rt, repo, source, loopOwner, "", nil, io.Discard, io.Discard, false, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dev.ports) != 1 || len(loop.ports) != 1 || dev.ports[0].HostPort == loop.ports[0].HostPort {
		t.Fatalf("dev/loop ports are not distinct: dev=%+v loop=%+v", dev.ports, loop.ports)
	}

	composeExec(t, rt, repo, source, "", "echo dev > /data/owner")
	composeExec(t, rt, repo, source, loopOwner, "echo loop > /data/owner")
	if got := composeExec(t, rt, repo, source, "", "cat /data/owner"); got != "dev" {
		t.Fatalf("development data = %q", got)
	}
	if got := composeExec(t, rt, repo, source, loopOwner, "cat /data/owner"); got != "loop" {
		t.Fatalf("loop data = %q", got)
	}
	if err := os.WriteFile(live, []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"", loopOwner} {
		if got := composeExec(t, rt, repo, source, owner, "cat /workspace/live.txt"); got != "two" {
			t.Fatalf("owner %q live source = %q", owner, got)
		}
	}
	if err := StopServicesForOwner(t.Context(), rt, repo, repo, "", true); err != nil {
		t.Fatal(err)
	}
	if got := composeExec(t, rt, repo, source, loopOwner, "cat /data/owner"); got != "loop" {
		t.Fatalf("stopping development disturbed loop data: %q", got)
	}
}

// A killed run's own project goes at the next sweep, containers, volume and network, while the
// development project stays. The project's file plants a live supervisor; only coop's own override,
// naming the dead one, can make the run's services removable.
func TestRuntimeComposeReapOrphanServicesRemovesAKilledRunsProject(t *testing.T) {
	rt := composeTestRuntime(t)
	repo, source := writeCompose(t, "")
	body := `services:
  probe:
    image: alpine:3.24.4
    command: ["sh", "-c", "sleep 300"]
    labels:
      - coop=service
      - coop.host=` + liveSupervisorLabel(t, repo) + `
    volumes:
      - data:/data
volumes:
  data: {}
`
	if err := os.WriteFile(source, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	const runOwner = "killed-loop"
	run := ComposeProjectFor(repo, runOwner)
	t.Cleanup(func() {
		_ = StopServicesForOwner(context.Background(), rt, repo, repo, runOwner, true)
		_ = StopServicesForOwner(context.Background(), rt, repo, repo, "", true)
	})
	if _, err := startServicesFileContext(t.Context(), rt, repo, source, "", "", nil, io.Discard, io.Discard, false, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{LabelKey: LabelService, LabelHost: goneSupervisorLabel(t, repo)}
	if _, err := startServicesFileContext(t.Context(), rt, repo, source, runOwner, "", labels, io.Discard, io.Discard, false, false, nil, nil); err != nil {
		t.Fatal(err)
	}

	removed, err := ReapOrphanServices(t.Context(), rt, repo)
	if err != nil || removed != 1 {
		t.Fatalf("ReapOrphanServices = %d, %v; want the killed run's one container", removed, err)
	}
	// The network sweep spans every workspace; removing just this project's network proves the same:
	// nothing is attached any more.
	if _, err := RemoveProjectNetworks(t.Context(), rt, run); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		args []string
		want string
	}{
		{[]string{"ps", "-aq", "--filter", "label=" + composeProjectLabel + "=" + run}, ""},
		{[]string{"volume", "ls", "-q", "--filter", "label=" + composeProjectLabel + "=" + run}, ""},
		{[]string{"network", "ls", "-q", "--filter", "label=" + composeProjectLabel + "=" + run}, ""},
	} {
		if rt.AppleReady() {
			kind := check.args[0]
			if kind == "ps" {
				kind = "container"
			}
			rows, err := rt.AppleResources(t.Context(), kind, true, map[string]string{composeProjectLabel: run})
			if err != nil || len(rows) != 0 {
				t.Errorf("orphan %s: %d resources remain (%v)", kind, len(rows), err)
			}
			continue
		}
		var out bytes.Buffer
		if code, err := rt.Run(nil, &out, io.Discard, check.args...); err != nil || code != 0 {
			t.Fatalf("%v: %d, %v", check.args, code, err)
		}
		if got := strings.TrimSpace(out.String()); got != check.want {
			t.Errorf("%v left %q", check.args, got)
		}
	}
	if got := composeExec(t, rt, repo, source, "", "echo dev"); got != "dev" {
		t.Fatalf("development project after the sweep = %q", got)
	}
}

// Two forks start their services at once, as two `coop fork <name> -d` started together do. Each
// prepares its services with `compose up --no-start`, as a filtered start does, then sweeps unused
// networks, as every start does. Each then reads its own network, as a filtered start does to address
// its services, and starts them. Docker files a created container under its network's name until it
// starts, so a sweep that counted a network's users by id took the sibling's prepared network, and that
// sibling failed (2026-11-05). Compose's own `up` makes a missing network again, so only the read
// between the steps shows the loss. Each sweeps only its sibling's project here, by the same code as
// the host-wide sweep, so the test leaves other projects' networks alone.
func TestRuntimeComposeTwoWorkspacesStartTheirServicesTogether(t *testing.T) {
	rt := composeTestRuntime(t)
	type workspace struct {
		repo string
		args []string
	}
	var workspaces []workspace
	for range 2 {
		repo, source := writeCompose(t, `services:
  probe:
    image: alpine:3.24.4
    command: ["sh", "-c", "sleep 300"]
`)
		args, cleanup, _, err := snapshotComposeArgs(repo, source, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		t.Cleanup(func() {
			if rt.AppleReady() {
				cleanAppleProbe(t, rt, repo)
				return
			}
			if err := StopServicesForOwner(context.Background(), rt, repo, repo, "", true); err != nil {
				t.Error(err)
			}
		})
		workspaces = append(workspaces, workspace{repo, args})
	}
	var prepared, swept sync.WaitGroup
	prepared.Add(len(workspaces))
	swept.Add(len(workspaces))
	results := make(chan error, len(workspaces))
	for i, w := range workspaces {
		sibling := ComposeProject(workspaces[1-i].repo)
		network := ComposeProject(w.repo) + "_default"
		go func() {
			var stderr bytes.Buffer
			var err error
			if rt.AppleReady() {
				project := ComposeProject(w.repo)
				stack := appleStack{rt: rt, project: project, stderr: &stderr}
				if _, err = stack.resource(t.Context(), "network", network); err == nil {
					err = stack.command(t.Context(), "create", "--network", network, "--name", project+"-probe", "--label", composeProjectLabel+"="+project, "--label", composeServiceLabel+"=probe", "alpine:3.24.4", "sleep", "300")
				}
			} else {
				err = runCompose(rt, io.Discard, &stderr, "up --no-start", append(slices.Clone(w.args), "up", "--no-start"))
			}
			prepared.Done()
			if err == nil {
				// Both are prepared, and neither has started, before either sweeps.
				prepared.Wait()
				_, err = RemoveProjectNetworks(t.Context(), rt, sibling)
			}
			swept.Done()
			if err != nil {
				results <- fmt.Errorf("prepare %s: %w: %s", w.repo, err, stderr.String())
				return
			}
			swept.Wait()
			if code, err := rt.Run(nil, io.Discard, io.Discard, "network", "inspect", network); err != nil || code != 0 {
				results <- fmt.Errorf("a sibling's sweep removed the prepared network %s: %d, %v", network, code, err)
				return
			}
			if rt.AppleReady() {
				code, err := rt.Run(nil, io.Discard, &stderr, "start", ComposeProject(w.repo)+"-probe")
				if code != 0 || err != nil {
					results <- fmt.Errorf("start prepared service: %w (%d): %s", err, code, stderr.String())
					return
				}
				results <- nil
				return
			}
			results <- runCompose(rt, io.Discard, &stderr, "up", append(slices.Clone(w.args), "up", "-d", "--wait"))
		}()
	}
	for range workspaces {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func composeExec(t *testing.T, rt runtime.Runtime, repo, source, owner, command string) string {
	t.Helper()
	if rt.AppleReady() {
		var stdout, stderr bytes.Buffer
		code, err := rt.Run(nil, &stdout, &stderr, "exec", ComposeProjectFor(repo, owner)+"-probe", "sh", "-c", command)
		if err != nil || code != 0 {
			t.Fatalf("Apple service exec: %v (%d) %s", err, code, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	args := []string{
		"compose", "-p", ComposeProjectFor(repo, owner),
		"--project-directory", filepath.Dir(source), "--env-file", os.DevNull, "-f", source,
		"exec", "-T", "probe", "sh", "-c", command,
	}
	var stdout, stderr bytes.Buffer
	if err := runCompose(rt, &stdout, &stderr, "exec", args); err != nil {
		t.Fatalf("compose exec for owner %q: %v: %s", owner, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func TestRuntimeComposeAppleReviewedVolume(t *testing.T) {
	rt := composeTestRuntime(t)
	if !rt.AppleReady() {
		t.Skip("Apple volume generation test")
	}
	name := "coop-reviewed-" + newAppleLaunchID()
	repo, file := writeCompose(t, fmt.Sprintf(`services:
  store:
    image: alpine:3.24.4
    volumes: ["saved:/saved"]
    command: ["sh","-ec","echo first > /saved/marker && exec sleep 300"]
    healthcheck:
      test: ["CMD","test","-s","/saved/marker"]
      interval: 1s
volumes:
  saved:
    name: %s
`, name))
	review, err := ReviewServiceStart(repo, file, rt, true)
	if err != nil {
		t.Fatal(err)
	}
	if !review.VolumeApprovalNeeded || !slices.Equal(review.NewVolumes, []string{name}) {
		t.Fatal("unreviewed volume accepted")
	}
	if err = review.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, os.Stderr); err != nil {
			t.Error(err)
		}
		if !rt.Silent("volume", "rm", name) {
			t.Error("could not release test volume")
		}
	})
	start := func() error {
		_, err := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, os.Stderr, false, false, review, nil)
		return err
	}
	if err = start(); err != nil {
		t.Fatal(err)
	}
	if err = DownServicesFile(rt, repo, file, false, io.Discard, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if !rt.Silent("volume", "rm", name) || !rt.Silent("volume", "create", name) {
		t.Fatal("could not replace fixture volume")
	}
	if err = start(); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("replaced disk did not invalidate approval: %v", err)
	}
}

func TestRuntimeComposeSessionMigration(t *testing.T) {
	rt := composeTestRuntime(t)
	repo, file := writeCompose(t, `services:
  migrate:
    image: alpine:3.24.4
    command: ["sh","-c","exit 0"]
  probe:
    image: alpine:3.24.4
    restart: "on-failure:2"
    stop_grace_period: 4s
    depends_on:
      migrate:
        condition: service_completed_successfully
    command: ["sh","-c","if ! test -f /tmp/tried; then touch /tmp/tried; exit 17; fi; touch /tmp/ready; exec sleep 300"]
    healthcheck:
      test: ["CMD","test","-f","/tmp/ready"]
      interval: 1s
      timeout: 2s
      retries: 12
`)
	const owner = "session-running"
	t.Cleanup(func() {
		if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
			t.Error(err)
		}
	})
	ctx := context.WithValue(t.Context(), markServiceDefinitionKey{}, true)
	var stderr bytes.Buffer
	if _, err := startServicesFileContext(ctx, rt, repo, file, owner, "", runServiceLabels(RunSpec{Repo: repo}, owner), io.Discard, &stderr, false, false, nil, nil); err != nil {
		t.Fatalf("start: %v %s", err, stderr.String())
	}
	if _, ok := stackRunning(ctx, rt, repo, file, owner, false); !ok {
		t.Fatal("did not join after a successful migration and service restart")
	}
	composeExec(t, rt, repo, file, owner, "rm /tmp/ready")
	if rt.AppleReady() {
		if _, ok := stackRunning(ctx, rt, repo, file, owner, false); ok {
			t.Fatal("joined unhealthy session")
		}
	}
}

// These fixtures use a root-level file or a hand-built container. They
// have no session working-directory label to use for owner cleanup.
func cleanAppleProbe(t *testing.T, rt runtime.Runtime, repo string) {
	t.Helper()
	ctx := context.Background()
	if err := StopDevelopmentServices(ctx, rt, repo, nil, io.Discard, io.Discard); err != nil {
		t.Error(err)
	}
	for _, kind := range []string{"container", "network"} {
		rows, err := rt.AppleResources(ctx, kind, true, map[string]string{composeProjectLabel: ComposeProject(repo)})
		if err != nil || len(rows) != 0 {
			t.Errorf("left %d Apple %s resources: %v", len(rows), kind, err)
		}
	}
}

func TestRuntimeComposeDependencyOptions(t *testing.T) {
	rt := composeTestRuntime(t)
	const spec = `services:
  disabled:
    profiles: [extra]
    image: alpine:3.24.4
    command: ["false"]
  db:
    image: alpine:3.24.4
    environment: ["REVISION=%d"]
    command: ["sh","-c","sleep 1; touch /tmp/ready; exec sleep 300"]
    healthcheck:
      test: ["CMD","test","-f","/tmp/ready"]
      start_period: 5s
      start_interval: 250ms
      interval: 10s
      retries: 1
  probe:
    image: alpine:3.24.4
    depends_on:
      disabled: {condition: service_started, required: false}
      db: {condition: service_healthy, restart: true}
    command: ["sh","-c","cat /proc/sys/kernel/random/uuid >/tmp/generation; exec sleep 300"]
    healthcheck: {test: [CMD, test, -s, /tmp/generation], interval: 500ms, retries: 6}
`
	repo, file := writeCompose(t, fmt.Sprintf(spec, 1))
	const owner = "checkout"
	t.Cleanup(func() {
		if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
			t.Error(err)
		}
	})
	up := func() string {
		t.Helper()
		var stderr bytes.Buffer
		result, err := startServicesFileContext(t.Context(), rt, repo, file, owner, "", nil, io.Discard, &stderr, false, false, nil, nil)
		if err != nil || slices.Contains(result.names, "disabled") {
			t.Fatalf("start %v: %v %s", result.names, err, stderr.String())
		}
		generation := composeExec(t, rt, repo, file, owner, "cat /tmp/generation")
		if generation == "" {
			t.Fatal("empty generation")
		}
		return generation
	}
	first := up()
	if up() != first {
		t.Fatal("an unchanged up restarted the dependent")
	}
	if err := os.WriteFile(file, []byte(fmt.Sprintf(spec, 2)), 0600); err != nil {
		t.Fatal(err)
	}
	if up() == first {
		t.Fatal("dependency update did not restart the dependent")
	}
}

func TestRuntimeComposeAppleOptionalFailure(t *testing.T) {
	rt := composeTestRuntime(t)
	if !rt.AppleReady() {
		t.Skip("Apple startup and cleanup")
	}
	for _, tc := range []struct{ condition, command string }{
		{"service_healthy", "command: [sleep, '120']\n    healthcheck: {test: [CMD, 'false'], interval: 200ms, retries: 1}"},
		{"service_completed_successfully", "command: [sh, -c, 'exit 17']\n    mem_limit: 256m"},
	} {
		t.Run(tc.condition, func(t *testing.T) {
			repo, file := writeCompose(t, fmt.Sprintf(`services:
  dep:
    image: alpine:3.24.4
    %s
  probe:
    image: alpine:3.24.4
    depends_on:
      dep: {condition: %s, required: false}
    volumes: ["../out:/out"]
    command: [sh, -c, "touch /out/started; exec sleep 120"]
    healthcheck: {test: [CMD, test, -f, /out/started], interval: 200ms}
`, tc.command, tc.condition))
			if err := os.Mkdir(filepath.Join(repo, "out"), 0755); err != nil {
				t.Fatal(err)
			}
			const owner = "checkout"
			t.Cleanup(func() {
				if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
					t.Error(err)
				}
			})
			var stderr bytes.Buffer
			_, err := startServicesFileContext(t.Context(), rt, repo, file, owner, "", nil, io.Discard, &stderr, false, false, nil, nil)
			if err == nil || !strings.Contains(stderr.String(), "optional dependency dep") {
				t.Fatalf("missing warning or stack failure: %v %s", err, stderr.String())
			}
			if _, statErr := os.Stat(filepath.Join(repo, "out", "started")); statErr != nil {
				t.Fatalf("optional dependent did not run: %v %v %s", statErr, err, stderr.String())
			}
		})
	}
}

func TestRuntimeComposeStartedBeforeHealthy(t *testing.T) {
	rt := composeTestRuntime(t)
	repo, file := writeCompose(t, `services:
  app:
    image: alpine:3.24.4
    depends_on:
      db: {condition: service_healthy}
    command: [sleep, '120']
  db:
    image: alpine:3.24.4
    command: [sleep, '120']
    volumes: ["../out:/out:ro"]
    healthcheck: {test: [CMD, test, -f, /out/started], interval: 1s, retries: 30}
  probe:
    image: alpine:3.24.4
    depends_on:
      db: {condition: service_started}
    volumes: ["../out:/out"]
    command: [sh, -c, "touch /out/started; exec sleep 120"]
`)
	if err := os.Mkdir(filepath.Join(repo, "out"), 0755); err != nil {
		t.Fatal(err)
	}
	const owner = "checkout"
	t.Cleanup(func() {
		if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
			t.Error(err)
		}
	})
	var stderr bytes.Buffer
	if _, err := startServicesFileContext(t.Context(), rt, repo, file, owner, "", nil, io.Discard, &stderr, false, false, nil, nil); err != nil {
		t.Fatalf("service_started waited for health: %v %s", err, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "out", "started")); err != nil {
		t.Fatal(err)
	}
}
func TestRuntimeComposeAppleExitedDuringHealthCheck(t *testing.T) {
	rt := composeTestRuntime(t)
	if !rt.AppleReady() {
		t.Skip("Apple health probe lifecycle")
	}
	repo, file := writeCompose(t, `services:
  dep:
    image: alpine:3.24.4
    command: [sh, -c, "until test -f /tmp/probed; do sleep 0.1; done; exit 17"]
    healthcheck:
      test: [CMD-SHELL, "touch /tmp/probed; exit 1"]
      interval: 300ms
      retries: 900
`)
	const owner = "checkout"
	t.Cleanup(func() {
		if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	_, err := startServicesFileContext(ctx, rt, repo, file, owner, "", nil, io.Discard, io.Discard, false, false, nil, nil)
	var failed appleHealthFailure
	if ctx.Err() != nil || !errors.As(err, &failed) || string(failed) != "dep" {
		t.Fatalf("exited VM did not promptly fail its health check: %v, context %v", err, ctx.Err())
	}
}
