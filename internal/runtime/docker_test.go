package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	coopconfig "github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestDockerWorkloadKeepsOwnerBindingAndPrivateConfig(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{Container: dockerFixtureContainer()})
	docker, err := BindDocker(t.Context(), rt, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	poisoned := t.TempDir()
	if err := os.WriteFile(filepath.Join(poisoned, "config.json"), []byte(`{"proxies":{"default":{"allProxy":"https://user:inert-secret@proxy.invalid"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", poisoned)
	t.Setenv("DOCKER_CONTEXT", "different")
	t.Setenv("DOCKER_HOST", "unix:///unrelated/daemon.sock")
	for _, run := range []func(context.Context, io.Reader, io.Writer, io.Writer, ...string) (int, error){docker.RunWorkload, docker.RunWorkloadInterruptible} {
		var output bytes.Buffer
		if code, err := run(t.Context(), nil, &output, &output, "run", "--ordinary-binding-test"); err != nil || code != 0 || output.String() != "ordinary workload\n" {
			t.Fatalf("bound launch = %d, %v, %q", code, err, output.String())
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if count, err := docker.RemoveByLabels(ctx, dockerFixtureRef().Labels); err != nil || count != 1 {
		t.Fatalf("bound cleanup = %d, %v", count, err)
	}
	writeDockerFixture(t, file, dockerFixture{ID: "replacement-daemon"})
	if _, err := docker.RunWorkload(t.Context(), nil, io.Discard, io.Discard, "run", "--ordinary-binding-test"); err == nil {
		t.Fatal("daemon identity changed but workload launched")
	}
	if _, err := docker.RemoveByLabels(ctx, dockerFixtureRef().Labels); err == nil {
		t.Fatal("cleanup followed replacement daemon")
	}
}

func TestFrozenDockerLabelCleanupConfirmsConcurrentRemoval(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{Mode: "lost-remove-reply", Container: dockerFixtureContainer()})
	rt, err := rt.FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if n, err := rt.RemoveByLabel(ctx, "coop.network.run", "fixture"); err != nil || n != 1 {
		t.Fatalf("concurrent removal = %d, %v", n, err)
	}
	writeDockerFixture(t, file, dockerFixture{ID: "replacement-daemon"})
	if _, err := rt.RemoveByLabel(t.Context(), "coop.network.run", "fixture"); err == nil || !strings.Contains(err.Error(), "daemon identity changed") {
		t.Fatalf("cleanup on a replacement daemon = %v", err)
	}
}

type dockerFixture struct {
	Mode, ID, Kernel, Context string
	Container                 *DockerContainer
	Volume                    *DockerVolume
	Mutations                 int
	ClientPID                 int
	ClientToken               string
	SharedVolume              *volumeDefinition
	AfterVolumeID             string
	Layers                    []string
	Copy                      string
	CopyBody                  string
	Logs                      string
	ErrorLogs                 string
	Execution                 *DockerImageExecution
	CgroupParents             map[string]string
	SettleAt                  time.Time
	CreateDelay               time.Duration // how long the "slow-create" client takes to answer; slowCreateDelay when zero
}

func fixtureDocker(t *testing.T, value dockerFixture) (Runtime, string) {
	t.Helper()
	root := t.TempDir()
	file := filepath.Join(root, "fixture.json")
	writeDockerFixture(t, file, value)
	t.Setenv("COOP_DOCKER_FIXTURE", file)
	t.Setenv("COOP_DOCKER_FIXTURE_ENDPOINT", dockersock.ServeHandler(t, fixtureDockerAPI(file)))
	t.Setenv("COOP_DOCKER_TEST_BINARY", os.Args[0])
	// Each fixture CLI is this race-instrumented test executable. Remove only
	// the race runtime's one-second exit sleep; otherwise two completed fake
	// commands consume the entire real startup observation deadline.
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		t.Setenv(key, "")
	}
	binary := filepath.Join(root, "docker")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexec \"$COOP_DOCKER_TEST_BINARY\" -test.run=^TestDockerFixtureProcess$ -- \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return Runtime{Name: binary}, file
}

// fixtureSock is the fixture daemon's socket, served by fixtureDocker.
func fixtureSock() string { return os.Getenv("COOP_DOCKER_FIXTURE_ENDPOINT") }

// fixtureDaemonInfo is the fixture daemon's answer to GET /info, read from its file at each request
// so a test can replace the daemon mid-run. A transient start fails its first probe once.
func fixtureDaemonInfo(file string) (dockersock.Info, error) {
	var fixture dockerFixture
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &fixture) != nil {
		return dockersock.Info{}, dockersock.ErrUnavailable
	}
	if (fixture.Mode == "transient-start" || fixture.Mode == "transient-fast-exit") && fixture.ClientPID != 0 {
		marker, err := os.OpenFile(file+".probe-failed", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_ = marker.Close()
			return dockersock.Info{}, dockersock.ErrUnavailable
		}
	}
	id, kernel := fixture.ID, fixture.Kernel
	if id == "" {
		id = "fixture-daemon"
	}
	if kernel == "" {
		kernel = "fixture-kernel"
	}
	info := dockersock.Info{ID: id, OSType: "linux", Architecture: "amd64", ServerVersion: "29.4.0", KernelVersion: kernel}
	if fixture.Mode == "rootless" {
		info.SecurityOptions = []string{"name=rootless"}
	}
	return info, nil
}

func writeDockerFixture(t *testing.T, file string, value dockerFixture) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func dockerFixtureContainer() *DockerContainer {
	return &DockerContainer{ID: strings.Repeat("a", 64), Name: "/coop-test", Image: "sha256:" + strings.Repeat("b", 64),
		User: "1000:1000", Labels: map[string]string{"coop.network.run": "fixture"}, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges"},
		RestartPolicy: "no", State: DockerContainerState{Status: "created"}}
}

func dockerFixtureRef() DockerRef {
	return DockerRef{Name: "coop-test", ID: strings.Repeat("a", 64), Labels: map[string]string{"coop.network.run": "fixture"}}
}

// Separate processes exercise the actual exec/copy and attached-start paths.
// The fixture owns only its test-local JSON file; it never contacts a daemon.
func TestDockerFixtureProcess(t *testing.T) {
	file := os.Getenv("COOP_DOCKER_FIXTURE")
	if file == "" {
		return
	}
	index := slices.Index(os.Args, "--")
	if index < 0 {
		os.Exit(91)
	}
	args := os.Args[index+1:]
	data, err := os.ReadFile(file)
	var fixture dockerFixture
	if err != nil || json.Unmarshal(data, &fixture) != nil {
		os.Exit(92)
	}
	if len(args) >= 2 && args[0] == "--config" {
		entries, err := os.ReadDir(args[1])
		if err != nil || len(entries) != 0 {
			os.Exit(102)
		}
		args = args[2:]
	}
	bound := len(args) >= 2 && args[0] == "--host"
	if bound {
		if args[1] != fixtureSock() {
			os.Exit(93)
		}
		for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
			if _, exists := os.LookupEnv(key); exists {
				os.Exit(94)
			}
		}
		args = args[2:]
	}
	emit := func(value any) { _ = json.NewEncoder(os.Stdout).Encode(value) }
	store := func() {
		data, _ := json.Marshal(fixture)
		tmp := fmt.Sprintf("%s.%d", file, os.Getpid())
		if os.WriteFile(tmp, data, 0o600) != nil || os.Rename(tmp, file) != nil {
			os.Exit(95)
		}
	}
	if len(args) == 0 {
		os.Exit(96)
	}
	// A slow create says its client is running before it waits, so a test can cancel mid-request.
	slowCreate := func() {
		if fixture.Mode != "slow-create" {
			return
		}
		_ = os.WriteFile(file+".creating", nil, 0o600)
		delay := slowCreateDelay
		if fixture.CreateDelay > 0 {
			delay = fixture.CreateDelay
		}
		time.Sleep(delay)
	}
	switch args[0] {
	case "run":
		if bound && slices.Equal(args, []string{"run", "--pull=never", "--channel-binding-test"}) {
			fmt.Println("bound helper")
			os.Exit(0)
		}
		if !bound || len(args) != 2 || args[1] != "--ordinary-binding-test" {
			os.Exit(106)
		}
		fmt.Println("ordinary workload")
	case "ps":
		if !bound {
			os.Exit(106)
		}
		if fixture.Mode == "lost-remove-reply" && fixture.Container != nil {
			fmt.Println(fixture.Container.ID[:12])
		}
	case "context":
		if args[1] == "show" {
			fmt.Println("chosen")
		} else {
			if fixture.Context != "" && args[len(args)-1] != fixture.Context {
				os.Exit(97)
			}
			emit(map[string]any{"Host": fixtureSock(), "SkipTLSVerify": false})
		}
	case "container":
		switch args[1] {
		case "create":
			if fixture.Mode == "create-fail" {
				os.Exit(1)
			}
			// What docker 29 prints when it refuses: the daemon's error reply, and the client
			// rejecting an argument before it sends anything.
			if fixture.Mode == "create-refused" {
				fmt.Fprintln(os.Stderr, "Error response from daemon: range of CPUs is from 0.01 to 12.00, as there are only 12 CPUs available (fixture-daemon-secret)")
				os.Exit(1)
			}
			if fixture.Mode == "create-image-gone" {
				fmt.Fprintln(os.Stderr, "Error response from daemon: No such image: sha256:fixture-daemon-secret")
				os.Exit(1)
			}
			if fixture.Mode == "create-rejected" {
				fmt.Fprintln(os.Stderr, `invalid argument "lots" for "-m, --memory" flag: invalid size: 'lots'`)
				os.Exit(125)
			}
			slowCreate()
			fixture.Container = dockerFixtureContainer()
			for i := 2; i+1 < len(args); i++ {
				if args[i] == "-v" {
					parts := strings.Split(args[i+1], ":")
					fixture.Container.Mounts = append(fixture.Container.Mounts, DockerMount{Type: "bind", Source: parts[0], Destination: parts[1], RW: parts[2] != "ro"})
				}
			}
			fixture.Mutations++
			if fixture.Mode == "create-post-fail" {
				fixture.Mode = "inspect-fail"
			}
			store()
			fmt.Println(fixture.Container.ID)
		case "inspect":
			if fixture.CgroupParents != nil && slices.Contains(args, dockerCgroupFormat) {
				switch fixture.Mode {
				case "cgroup-disappear", "cgroup-new-consumer", "cgroup-add-only", "cgroup-churn":
					mode := fixture.Mode
					if mode != "cgroup-add-only" {
						delete(fixture.CgroupParents, args[4])
					}
					if mode != "cgroup-churn" {
						fixture.Mode = ""
					}
					if mode != "cgroup-disappear" {
						fixture.Mutations++
						fixture.CgroupParents[fmt.Sprintf("%064x", 1000+fixture.Mutations)] = "/coop-fs-" + strings.Repeat("c", 32)
					}
					store()
					os.Exit(1)
				case "cgroup-stable-fail":
					os.Exit(1)
				case "cgroup-relist-fail":
					fixture.Mode = "list-fail"
					store()
					os.Exit(1)
				case "cgroup-daemon-replaced":
					fixture.ID = "another-daemon"
					store()
					os.Exit(1)
				}
				for _, id := range args[4:] {
					parent, ok := fixture.CgroupParents[id]
					if !ok {
						os.Exit(1)
					}
					emit(map[string]string{"ID": id, "Parent": parent})
				}
				break
			}
			if fixture.Mode == "overflow" {
				fmt.Print(strings.Repeat("x", maxDockerContainerObservation+1))
				break
			}
			if fixture.Container == nil || fixture.Mode == "inspect-fail" || fixture.Mode == "list-fail" {
				os.Exit(1)
			}
			if fixture.Mode == "settling" && !fixture.SettleAt.IsZero() && time.Now().After(fixture.SettleAt) {
				fixture.Container.State = DockerContainerState{Status: "exited", StartedAt: fixture.Container.State.StartedAt, FinishedAt: time.Now().UTC(), ExitCode: settlingExitCode}
				store()
			}
			if slices.Contains(args, dockerCgroupFormat) {
				emit(map[string]string{"ID": fixture.Container.ID, "Parent": fixture.Container.CgroupParent})
			} else {
				emit(fixture.Container)
			}
		case "logs":
			if !bound || len(args) != 5 || args[2] != "--tail" || args[4] != dockerFixtureRef().ID {
				os.Exit(111)
			}
			fmt.Print(fixture.Logs)
			fmt.Fprint(os.Stderr, fixture.ErrorLogs)
		case "ls":
			if fixture.Mode == "list-fail" {
				os.Exit(1)
			}
			if fixture.CgroupParents != nil {
				ids := make([]string, 0, len(fixture.CgroupParents))
				for id := range fixture.CgroupParents {
					ids = append(ids, id)
				}
				slices.Sort(ids)
				for _, id := range ids {
					fmt.Println(id)
				}
				break
			}
			if fixture.Container != nil {
				if slices.Contains(args, "{{.ID}}") {
					fmt.Println(fixture.Container.ID)
				} else {
					emit(map[string]string{"name": strings.TrimPrefix(fixture.Container.Name, "/"), "id": fixture.Container.ID})
				}
			}
		case "start":
			if fixture.Container == nil {
				os.Exit(1)
			}
			if fixture.Mode == "no-start" {
				os.Exit(1)
			}
			if fixture.Mode == "pgid" {
				// The client reports the process group it was started in: coop's own when it
				// drives the terminal, a group of its own otherwise.
				fmt.Fprintf(os.Stdout, "PGID=%d\n", syscall.Getpgrp())
			}
			if fixture.Mode == "refused-start" || fixture.Mode == "interrupted-start" || fixture.Mode == "held-start" {
				// The workload never starts, and the client says why in Docker's own words: the
				// daemon refused a command that does not exist, or it records a Ctrl-C that ended
				// the box's first process (exit status 130) before it ran. A held start keeps
				// talking until its caller cancels it.
				text, status := "Error response from daemon: OCI runtime create failed: exec: \"nope\": executable file not found in $PATH\n", 127
				if fixture.Mode != "refused-start" {
					text, status = "Error response from daemon: cannot start a stopped process\n", 130
				}
				fixture.Container.State = DockerContainerState{Status: "created", ExitCode: status}
				store()
				fmt.Fprint(os.Stderr, text)
				if fixture.Mode == "held-start" {
					time.Sleep(200 * time.Millisecond) // the words reach coop before the marker does
					_ = os.WriteFile(file+".said", nil, 0o600)
					time.Sleep(time.Minute) // cancellation must reap this exact client
				}
				os.Exit(1)
			}
			if fixture.Mode == "late-start" {
				// The daemon accepted the attach but has not started the workload
				// yet: every inspection in this window reads the created state the
				// test wrote, with no StartedAt.
				time.Sleep(300 * time.Millisecond)
			}
			fixture.Container.State = DockerContainerState{Status: "exited", StartedAt: time.Now().UTC(), FinishedAt: time.Now().UTC(), ExitCode: 7}
			if fixture.Mode == "detach" || fixture.Mode == "hold" || fixture.Mode == "hold-noisy" {
				fixture.Container.State.Status, fixture.Container.State.Running = "running", true
			}
			if fixture.Mode == "settling" {
				// The client returns, but the daemon reports the container as still running for a
				// short window before it settles to exited — the reported flake, reproduced. Every
				// inspect in that window reads running; after it, the settled exit.
				fixture.Container.State = DockerContainerState{Status: "running", Running: true, StartedAt: time.Now().UTC()}
				fixture.SettleAt = time.Now().Add(300 * time.Millisecond)
			}
			fixture.Mutations++
			fixture.ClientPID = os.Getpid()
			fixture.ClientToken = processidentity.StartToken(os.Getpid())
			store()
			fmt.Fprint(os.Stdout, "first provider output\n")
			if fixture.Mode == "hold-noisy" {
				fmt.Fprint(os.Stderr, "workload note\n")
			}
			if fixture.Mode == "hold" || fixture.Mode == "hold-noisy" {
				time.Sleep(time.Minute) // cancellation must reap this exact client group
			}
			if fixture.Mode == "queued-cancel" || fixture.Mode == "transient-start" {
				deadline := time.Now().Add(30 * time.Second)
				for {
					if _, err := os.Stat(file + ".release"); err == nil {
						break
					}
					if time.Now().After(deadline) {
						os.Exit(103)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			os.Exit(0) // deliberately differs from the workload's daemon exit code
		case "cp":
			if len(args) != 4 || args[3] != "-" || !strings.HasPrefix(args[2], strings.Repeat("a", 64)+":/") {
				os.Exit(107)
			}
			writeCopyArchive(fixture)
		case "rm":
			if args[len(args)-1] != strings.Repeat("a", 64) {
				os.Exit(98)
			}
			fixture.Container = nil
			fixture.Mutations++
			store()
			if fixture.Mode == "lost-remove-reply" {
				os.Exit(1)
			}
		case "prune":
			// Only ever all three filters: one coop label, never a Compose service's, and the age the
			// daemon judges by.
			if !bound || !slices.Equal(args[2:], []string{"--force", "--filter", "label=coop.image.proof",
				"--filter", "label!=com.docker.compose.project", "--filter", "until=1h0m0s"}) {
				os.Exit(110)
			}
			fixture.Mutations++
			store()
			fmt.Println("Total reclaimed space: 0B")
		default:
			os.Exit(99)
		}
	case "volume":
		if fixture.Mode == "private-setup" {
			if !bound {
				os.Exit(104)
			}
			switch args[1] {
			case "create":
				if !slices.Contains(args, "coop.private.checkout=/private/project café") || !slices.Contains(args, "coop.private.setup=one") {
					os.Exit(109)
				}
				fixture.Volume = &DockerVolume{Name: args[len(args)-1], Driver: "local", Scope: "local", CreatedAt: "fixture-time", Labels: map[string]string{"coop": "private-folder", "coop.private.setup": "one", "coop.private.checkout": "/private/project café"}}
				store()
				fmt.Println(fixture.Volume.Name)
				os.Exit(0)
			}
		}
		if fixture.Mode == "shared-volume" {
			if !bound {
				os.Exit(104)
			}
			switch args[1] {
			case "ls":
				if fixture.SharedVolume != nil {
					fmt.Println(fixture.SharedVolume.Name)
				}
			case "inspect":
				if fixture.SharedVolume == nil {
					os.Exit(1)
				}
				emit(fixture.SharedVolume)
				if fixture.AfterVolumeID != "" {
					fixture.ID = fixture.AfterVolumeID
					store()
				}
			default:
				os.Exit(105)
			}
			os.Exit(0)
		}
		switch args[1] {
		case "create":
			if fixture.Mode == "create-fail" {
				os.Exit(1)
			}
			slowCreate()
			fixture.Volume = &DockerVolume{Name: "coop-test", Driver: "local", Scope: "local", CreatedAt: "fixture-time", Labels: dockerFixtureRef().Labels}
			fixture.Mutations++
			store()
			fmt.Println(fixture.Volume.Name)
		case "inspect":
			if fixture.Volume == nil {
				os.Exit(1)
			}
			emit(fixture.Volume)
		case "ls":
			if fixture.Volume != nil {
				emit(fixture.Volume.Name)
			}
		case "rm":
			fixture.Volume = nil
			fixture.Mutations++
			store()
		default:
			os.Exit(100)
		}
	default:
		os.Exit(101)
	}
	os.Exit(0)
}

func TestDockerStopPreservesGraceAndConfirmsTerminalState(t *testing.T) {
	for _, grace := range []int{0, 10} {
		t.Run(strconv.Itoa(grace), func(t *testing.T) {
			container := dockerFixtureContainer()
			container.State = DockerContainerState{Status: "running", Running: true}
			rt, file := fixtureDocker(t, dockerFixture{Container: container})
			ordinary := fixtureDockerAPI(file)
			endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/stop") && r.URL.RawQuery != "t="+strconv.Itoa(grace) {
					t.Errorf("stop grace changed: %s", r.URL.RawQuery)
				}
				ordinary.ServeHTTP(w, r)
			}))
			d, err := BindDocker(t.Context(), rt, endpoint, "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			d.binary = "/unavailable-docker"
			if err := d.StopContainer(t.Context(), dockerFixtureRef(), grace); err != nil {
				t.Fatal("bound exact stop failed", err)
			}
			value, present, err := d.InspectContainer(t.Context(), dockerFixtureRef())
			if err != nil || !present || value.State.Running || value.State.Status != "exited" {
				t.Fatal("stop returned without a confirmed terminal state", value, present, err)
			}
		})
	}
}

func TestHelperUsesQualifiedDaemonAndNeverPulls(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	d, err := BindDocker(t.Context(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	runner, err := d.HelperRuntime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONTEXT", "changed")
	h, err := runner.StartHelper(io.Discard, "run", "--channel-binding-test")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Stdout.Close()
	defer h.Close()
	if line, err := io.ReadAll(h.Stdout); err != nil || string(line) != "bound helper\n" {
		t.Fatalf("helper output %q, err %v", line, err)
	}
	d.launchAllowed = false
	if _, err := d.HelperRuntime(t.Context()); err == nil {
		t.Fatal("recovery binding authorized a helper")
	}
}

// A prune of stale containers is the bound daemon's own `container prune`, always with its three
// filters (never a Compose service), and a malformed request never reaches a daemon at all — nor
// does any request from a recovery binding or once the daemon behind the endpoint has been replaced.
func TestDockerPruneContainersSendsBothFiltersToTheBoundDaemon(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{})
	d, err := BindDocker(t.Context(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mutations := func() int {
		t.Helper()
		data, err := os.ReadFile(file)
		var fixture dockerFixture
		if err != nil || json.Unmarshal(data, &fixture) != nil {
			t.Fatal("unreadable fixture", err)
		}
		return fixture.Mutations
	}
	for _, bad := range []struct {
		key string
		age time.Duration
	}{{"", time.Hour}, {"coop.image.proof=sha256:x", time.Hour}, {"coop.image.proof", 0}} {
		if err := d.PruneContainers(t.Context(), bad.key, bad.age); err == nil {
			t.Errorf("PruneContainers(%q, %s) was accepted", bad.key, bad.age)
		}
	}
	if got := mutations(); got != 0 {
		t.Fatalf("an invalid prune reached the daemon: %d mutations", got)
	}
	if err := d.PruneContainers(t.Context(), "coop.image.proof", time.Hour); err != nil {
		t.Fatal("prune with both filters failed", err)
	}
	if got := mutations(); got != 1 {
		t.Fatalf("prune made %d daemon mutations, want 1", got)
	}
	// A recovery binding, bound to a recorded daemon, may inspect but never remove what it finds.
	recovery, err := BindDocker(t.Context(), rt, d.Endpoint(), d.Info().ID)
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()
	if err := recovery.PruneContainers(t.Context(), "coop.image.proof", time.Hour); err == nil || mutations() != 1 {
		t.Fatal("a recovery binding pruned", err)
	}
	writeDockerFixture(t, file, dockerFixture{ID: "replacement-daemon", Mutations: 1})
	if err := d.PruneContainers(t.Context(), "coop.image.proof", time.Hour); err == nil || mutations() != 1 {
		t.Fatal("a prune followed a replaced daemon", err)
	}
}

func TestDockerStopRefusesUnconfirmedCleanup(t *testing.T) {
	for _, mode := range []string{"stop-fail", "stop-ineffective"} {
		t.Run(mode, func(t *testing.T) {
			container := dockerFixtureContainer()
			container.State = DockerContainerState{Status: "running", Running: true}
			rt, _ := fixtureDocker(t, dockerFixture{Mode: mode, Container: container})
			d, err := BindDocker(t.Context(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if err := d.StopContainer(t.Context(), dockerFixtureRef(), 0); err == nil || !strings.Contains(err.Error(), "stop remains unconfirmed") {
				t.Fatal("unconfirmed stop claimed cleanup", err)
			}
			value, present, err := d.InspectContainer(t.Context(), dockerFixtureRef())
			if err != nil || !present || !value.State.Running {
				t.Fatal("failure fixture no longer represents a running workload", value, present, err)
			}
		})
	}
}

func TestDockerBindingFreezesEndpointEnvironmentAndFencesDaemon(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{Context: "explicit"})
	t.Setenv("DOCKER_CONTEXT", "explicit")
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	t.Setenv("DOCKER_API_VERSION", "invalid")
	d, err := BindDocker(context.Background(), rt, "", "")
	if err != nil || d.Endpoint() != fixtureSock() {
		t.Fatal("explicit context was not captured", err)
	}
	defer d.Close()
	t.Setenv("DOCKER_HOST", "tcp://later.invalid:2375")
	if err := d.Verify(context.Background()); err != nil {
		t.Fatal("ambient mutation changed bound endpoint", err)
	}
	if _, _, err := d.InspectContainer(context.Background(), dockerFixtureRef()); err != nil {
		t.Fatal("ambient mutation changed the endpoint the Docker CLI uses", err)
	}
	writeDockerFixture(t, file, dockerFixture{ID: "another-daemon"})
	if err := d.Verify(context.Background()); err == nil {
		t.Fatal("replacement daemon retained custody")
	}
}

// Coop reads the daemon the docker CLI would ask (resolveContextName in docker/cli's
// cli/command/cli.go): a set DOCKER_HOST wins, even when DOCKER_CONTEXT is set too; then
// DOCKER_CONTEXT, "default" included; then the configured context. An empty variable counts as unset.
func TestDockerEndpointIsTheOneTheDockerCLIPicks(t *testing.T) {
	client := filepath.Join(t.TempDir(), "docker")
	// The configured context is "desktop", and a context's endpoint names it; the default context's
	// is the platform socket, as the CLI's is with no DOCKER_HOST.
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$CALLS"
for last; do :; done
case "$1 $2:$last" in
"context show:show") echo desktop ;;
"context inspect:default") echo '{"Host":"unix:///var/run/docker.sock","SkipTLSVerify":false}' ;;
"context inspect:"*) echo "{\"Host\":\"unix:///contexts/$last.sock\",\"SkipTLSVerify\":false}" ;;
*) exit 64 ;;
esac
`
	if err := os.WriteFile(client, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	const inspect = "context inspect --format {{json .Endpoints.docker}} "
	for _, tc := range []struct {
		name  string
		env   []string
		want  string
		calls []string
	}{
		{"neither set", nil, "unix:///contexts/desktop.sock", []string{"context show", inspect + "desktop"}},
		{"only DOCKER_HOST", []string{"DOCKER_HOST=unix:///host.sock"}, "unix:///host.sock", nil},
		{"only DOCKER_CONTEXT", []string{"DOCKER_CONTEXT=remote"}, "unix:///contexts/remote.sock", []string{inspect + "remote"}},
		{"both set", []string{"DOCKER_CONTEXT=remote", "DOCKER_HOST=unix:///host.sock"}, "unix:///host.sock", nil},
		{"the default context", []string{"DOCKER_CONTEXT=default"}, "unix:///var/run/docker.sock", []string{inspect + "default"}},
		{"an empty DOCKER_HOST", []string{"DOCKER_HOST=", "DOCKER_CONTEXT=remote"}, "unix:///contexts/remote.sock", []string{inspect + "remote"}},
		{"an empty DOCKER_CONTEXT", []string{"DOCKER_CONTEXT="}, "unix:///contexts/desktop.sock", []string{"context show", inspect + "desktop"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			got, err := discoverDockerEndpoint(t.Context(), client, append([]string{"CALLS=" + calls}, tc.env...))
			if err != nil || got != tc.want {
				t.Errorf("endpoint = %q, %v; want %q", got, err, tc.want)
			}
			data, err := os.ReadFile(calls)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			var ran []string
			if len(data) > 0 {
				ran = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			}
			if !slices.Equal(ran, tc.calls) {
				t.Errorf("docker ran %q, want %q", ran, tc.calls)
			}
		})
	}
}

// A filtered launch binds the daemon before any other probe, so a Docker that is stopped, or that
// never answers, has to be told to the person here: what is wrong and what to start.
func TestBindDockerSaysWhenTheDaemonDoesNotAnswer(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	stopped := "unix://" + filepath.Join(t.TempDir(), "docker.sock")
	_, err := BindDocker(context.Background(), rt, stopped, "")
	if !errors.Is(err, ErrDaemonUnavailable) || !strings.Contains(err.Error(), "start it") {
		t.Errorf("a stopped daemon = %v, want ErrDaemonUnavailable with its fix", err)
	}

	if os.Getuid() != 0 { // root may open any socket
		refused := dockersock.ServeHandler(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		if err := os.Chmod(strings.TrimPrefix(refused, "unix://"), 0); err != nil {
			t.Fatal(err)
		}
		if _, err = BindDocker(context.Background(), rt, refused, ""); !errors.Is(err, ErrDaemonDenied) {
			t.Errorf("a socket this user may not open = %v, want ErrDaemonDenied", err)
		}
	}

	old := daemonInfoTimeout
	daemonInfoTimeout = 50 * time.Millisecond
	t.Cleanup(func() { daemonInfoTimeout = old })
	silent := dockersock.ServeHandler(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	_, err = BindDocker(context.Background(), rt, silent, "")
	if !errors.Is(err, ErrDaemonSlow) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a silent daemon = %v, want ErrDaemonSlow and its deadline", err)
	}
	// The caller's own end is the caller's, not the daemon's.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = BindDocker(ended, rt, silent, ""); !errors.Is(err, context.Canceled) || errors.Is(err, ErrDaemonUnavailable) {
		t.Errorf("a cancelled bind = %v, want the cancellation alone", err)
	}
}

func TestDockerInfoNamesTheDataFolder(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	d, err := BindDocker(t.Context(), rt, dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ID":"daemon","OSType":"linux","Architecture":"amd64","ServerVersion":"29","KernelVersion":"k","DockerRootDir":"/data/docker"}`)
	})), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := d.Info().DockerRootDir; got != "/data/docker" {
		t.Fatalf("DockerRootDir = %q", got)
	}
}

// The daemon's identity is GET /info on the bound socket, not a docker process. A daemon that
// cannot say who it is, or answers with something that is not an identity, binds nothing.
func TestDockerIdentityRequestRefusesBadAnswers(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	// each answer is a valid identity but for the one thing wrong with it
	const valid = `{"ID":"daemon","OSType":"linux","Architecture":"amd64","ServerVersion":"29","KernelVersion":"k","SecurityOptions":[]`
	write := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}
	for name, bad := range map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"unavailable": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusInternalServerError) }, "Docker is unavailable"},
		"not JSON":    {write(valid), "observation is invalid"},
		"no identity": {write(strings.Replace(valid, `"ID":"daemon",`, "", 1) + "}"), "observation is invalid"},
		"over bound":  {write(valid + `,"Pad":"` + strings.Repeat("x", 1<<20) + `"}`), "exceeded its bound"},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := BindDocker(context.Background(), rt, dockersock.ServeHandler(t, bad.answer), "")
			if err == nil {
				d.Close()
				t.Fatal("bound a daemon that did not say who it is")
			}
			if !strings.Contains(err.Error(), bad.want) {
				t.Fatalf("refused for the wrong reason: %v, want %q", err, bad.want)
			}
		})
	}
	// a redirect is refused, not followed: its target would have answered with a valid identity
	t.Run("redirected", func(t *testing.T) {
		var followed atomic.Bool
		endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				followed.Store(true)
				_, _ = io.WriteString(w, valid+"}")
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}))
		if d, err := BindDocker(context.Background(), rt, endpoint, ""); err == nil {
			d.Close()
			t.Fatal("bound the daemon a redirect pointed at")
		}
		if followed.Load() {
			t.Fatal("the identity request followed a redirect")
		}
	})
}

func TestDockerSharedVolumeInventoryUsesBoundEndpointAndNeverCreates(t *testing.T) {
	definition := &volumeDefinition{Name: "coop-cache", Driver: "local", Scope: "local", Mountpoint: t.TempDir()}
	fixture := dockerFixture{Mode: "shared-volume", SharedVolume: definition}
	rt, file := fixtureDocker(t, fixture)
	docker, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	t.Setenv("DOCKER_HOST", "unix:///other.sock")
	t.Setenv("DOCKER_CONTEXT", "other")
	if _, err := rt.ExistingNamedVolumeExposure(context.Background(), []string{"coop-cache"}); err == nil {
		t.Fatal("fixture did not distinguish ambient from bound inventory")
	}
	exposure, err := docker.ExistingNamedVolumeExposure(context.Background(), []string{"coop-cache", "coop-asdf"})
	if err != nil || !slices.Equal(exposure.Sources, []string{definition.Mountpoint}) {
		t.Fatal("bound inventory followed ambient context or lost its volume", exposure, err)
	}
	fixture.SharedVolume = nil
	writeDockerFixture(t, file, fixture)
	exposure, err = docker.ExistingNamedVolumeExposure(context.Background(), []string{"coop-cache"})
	if err != nil || len(exposure.Sources) != 0 {
		t.Fatal("confirmed absence attempted volume creation", exposure, err)
	}
	fixture.SharedVolume, fixture.AfterVolumeID = definition, "replacement-during-inventory"
	writeDockerFixture(t, file, fixture)
	if _, err := docker.ExistingNamedVolumeExposure(context.Background(), []string{"coop-cache"}); err == nil {
		t.Fatal("inventory returned paths after its daemon changed")
	}
	fixture.AfterVolumeID = ""
	fixture.ID = "replacement-daemon"
	writeDockerFixture(t, file, fixture)
	if _, err := docker.ExistingNamedVolumeExposure(context.Background(), []string{"coop-cache"}); err == nil {
		t.Fatal("inventory accepted replacement daemon")
	}
}

func TestDockerEndpointAndCreationGrammarRefuseEscapes(t *testing.T) {
	for _, endpoint := range []string{"", "tcp://localhost:2375", "ssh://host", "unix://host/path", "unix:relative", "unix:///", "unix:///a/../socket", "unix:///socket?", "unix:///socket#x", "unix:///tmp/dock%65r.sock", "unix:///tmp/docker.sock ", "unix:///tmp/docker.sock\u00a0"} {
		if validDockerEndpoint(endpoint) {
			t.Fatalf("unsafe endpoint accepted: %q", endpoint)
		}
	}
	for _, options := range [][]string{{"--privileged"}, {"--name", "other"}, {"--rm"}, {"--restart", "always"}, {"--pid", "host"}, {"--"}, {"--mount"}, {"alpine"}} {
		if validDockerCreateOptions(options) {
			t.Fatalf("unexpected creation grammar: %q", options)
		}
	}
	if !validDockerCreateOptions([]string{"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--network", "container:" + strings.Repeat("a", 64), "--no-healthcheck", "-i"}) {
		t.Fatal("valid composed options rejected")
	}
}

// A Docker on another machine cannot be bound. The refusal names the endpoint, never its user or
// query, and the setting to change, since the reader may not know which one selected it.
func TestRemoteDockerEndpointNamesItselfAndTheFix(t *testing.T) {
	docker := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$1 $2" in
'context show') echo builder ;;
'context inspect') echo '{"Host":"ssh://me:hunter2@build.example?token=hunter2","SkipTLSVerify":false}' ;;
*) exit 99 ;;
esac
`
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	const required = "an absolute local unix:// Docker endpoint is required and Docker uses "
	for _, tc := range []struct{ host, context, want string }{
		{want: `"ssh://build.example"; choose a local context with 'docker context use'`},
		{context: "builder", want: `"ssh://build.example"; unset DOCKER_CONTEXT or set it to a local context`},
		{host: "tcp://10.0.0.5:2375", context: "builder", want: `"tcp://10.0.0.5:2375"; unset DOCKER_HOST`},
	} {
		t.Setenv("DOCKER_HOST", tc.host)
		t.Setenv("DOCKER_CONTEXT", tc.context)
		if _, err := InspectDocker(t.Context(), Runtime{Name: docker}); err == nil || err.Error() != required+tc.want {
			t.Errorf("DOCKER_HOST=%q DOCKER_CONTEXT=%q: %v, want %q", tc.host, tc.context, err, required+tc.want)
		}
	}
}

func TestDockerRebindUsesCapturedBinaryAndEndpoint(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	binary, endpoint := d.Binary(), d.Endpoint()
	if !filepath.IsAbs(binary) || binary != rt.Name {
		t.Fatal("binding did not retain exact executable", binary)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "must-not-be-discovered")
	t.Setenv("DOCKER_HOST", "tcp://must-not-be-contacted.invalid:2375")
	replayed, err := BindDocker(context.Background(), Runtime{Name: binary}, endpoint, "")
	if err != nil {
		t.Fatal("replay depended on ambient executable or context", err)
	}
	defer replayed.Close()
	if !replayed.launchAllowed || replayed.Endpoint() != endpoint {
		t.Fatal("exact admitted replay lost launch capability")
	}
	// the identity check is a socket request; a container read proves the captured CLI still runs
	if _, _, err := replayed.InspectContainer(context.Background(), dockerFixtureRef()); err != nil {
		t.Fatal("replay's Docker operations depended on the ambient executable or context", err)
	}
}

// A binding's client directory lives in Coop's owner-only runfiles folder, not TMPDIR: the run uses
// it throughout without mounting it, so the daily sweep may remove a live one, and in a shared /tmp
// another user could then recreate it with a Docker config of their own. Close removes it, and a
// daemon that does not qualify leaves nothing behind. The fake daemon gives the test a config root
// of its own, so none of this touches the developer's ~/.config/coop.
func TestDockerClientDirectoryLivesInPrivateRunfiles(t *testing.T) {
	developers := filepath.Join(teststate.DeveloperConfigHome(), "coop")
	rt, file := fixtureDocker(t, dockerFixture{})
	runfiles := filepath.Join(os.Getenv("XDG_STATE_HOME"), "coop", "runfiles")
	if !filepath.IsAbs(runfiles) || pathWithin(developers, runfiles) {
		t.Fatalf("a Docker-binding test would write into the developer's config root %s: %s", developers, runfiles)
	}
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(runfiles); err != nil || filepath.Dir(d.clientConfig) != resolved ||
		!strings.HasPrefix(filepath.Base(d.clientConfig), "coop-docker-client-") {
		t.Fatalf("client directory %s is not in the private runfiles folder %s (%v)", d.clientConfig, runfiles, err)
	}
	for _, path := range []string{runfiles, d.clientConfig} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s is not an owner-only directory: %v, %v", path, info, err)
		}
	}
	if entries, err := os.ReadDir(d.clientConfig); err != nil || len(entries) != 0 {
		t.Fatalf("client directory is not empty: %v, %v", entries, err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(runfiles); err != nil || len(entries) != 0 {
		t.Fatalf("close left the runfiles folder %v, %v; want it empty", entries, err)
	}

	writeDockerFixture(t, file, dockerFixture{Mode: "rootless"})
	if err := os.RemoveAll(filepath.Dir(runfiles)); err != nil {
		t.Fatal(err)
	}
	if _, err := BindDocker(context.Background(), rt, fixtureSock(), ""); err == nil {
		t.Fatal("an unqualified daemon was bound for launch")
	}
	if _, err := os.Lstat(filepath.Dir(runfiles)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused binding created co:op state: %v", err)
	}
}

// Dotfiles setups make Coop's home a link. A Docker binding, which every open run with signed-in
// credentials makes, must still work there, and its client folder must land where the daily sweep
// looks for the loaded Config.
func TestDockerClientDirectoryFollowsALinkedCoopHome(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	target := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.Symlink(target, filepath.Join(os.Getenv("XDG_STATE_HOME"), "coop")); err != nil {
		t.Fatal(err)
	}
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatalf("a linked co:op home broke the Docker binding: %v", err)
	}
	defer d.Close()
	swept, exists, err := coopconfig.ExistingRunfiles(nil)
	if err != nil || !exists || filepath.Dir(d.clientConfig) != swept {
		t.Fatalf("client directory %s is not in the runfiles the sweep visits (%q, %v, %v)", d.clientConfig, swept, exists, err)
	}
	if want, err := filepath.EvalSymlinks(filepath.Join(target, "runfiles")); err != nil || swept != want {
		t.Fatalf("runfiles = %q, want the linked home's %q (%v)", swept, want, err)
	}
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// A run that outlives the daily sweep's hour of grace loses its empty client directory to it, and
// Docker reads a missing one as empty. Its close must not then report a failure: a filtered run
// would call its teardown incomplete, and an open run would retain its private state. A file nobody
// expected in the directory is still preserved and reported.
func TestDockerCloseAcceptsAClientDirectoryTheSweepRemoved(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{Container: dockerFixtureContainer()})
	swept, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(swept.clientConfig); err != nil {
		t.Fatal(err)
	}
	if err := swept.Close(); err != nil {
		t.Fatalf("close after the sweep = %v, want nil", err)
	}

	tampered, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tampered.clientConfig) })
	unexpected := filepath.Join(tampered.clientConfig, "config.json")
	if err := os.WriteFile(unexpected, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tampered.Close(); err == nil {
		t.Fatal("close erased or ignored a file nobody expected in the client directory")
	}
	if _, err := os.Stat(unexpected); err != nil {
		t.Fatalf("the unexpected file was not preserved: %v", err)
	}
}

func TestDockerCopyBoundCannotUsePromotedReadFrom(t *testing.T) {
	output := dockerBoundedOutput{limit: 1024}
	reader := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", 2<<20))}
	if n, err := io.Copy(&output, reader); err != nil || n != 2<<20 || output.Len() != 1024 || !output.overflow {
		t.Fatalf("bounded copy bypassed: n=%d retained=%d overflow=%v err=%v", n, output.Len(), output.overflow, err)
	}
}

func TestDockerInspectionNeverConfusesFailureWithAbsence(t *testing.T) {
	for _, mode := range []string{"absent", "inspect-fail", "list-fail", "overflow", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			fixture := dockerFixture{Mode: mode, Container: dockerFixtureContainer()}
			if mode == "absent" {
				fixture.Container = nil
			}
			if mode == "foreign" {
				fixture.Container.Labels["coop.network.run"] = "foreign"
			}
			rt, _ := fixtureDocker(t, fixture)
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			_, present, err := d.InspectContainer(context.Background(), dockerFixtureRef())
			if present || (err == nil) != (mode == "absent") {
				t.Fatalf("inspection mode=%s present=%v err=%v", mode, present, err)
			}
		})
	}
}

func TestDockerAttachedStartCapturesFirstOutputAndDaemonOutcome(t *testing.T) {
	for _, mode := range []string{"normal", "detach"} {
		t.Run(mode, func(t *testing.T) {
			// A detached client leaves the container running, so confirmation never settles and
			// waits out its whole budget before failing closed — shrink it so the test does not.
			defer swapConfirmExitBudget(200 * time.Millisecond)()
			rt, _ := fixtureDocker(t, dockerFixture{Mode: mode, Container: dockerFixtureContainer()})
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			var output bytes.Buffer
			started := 0
			code, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, &output, io.Discard, func() error { started++; return nil })
			if output.String() != "first provider output\n" || started != 1 {
				t.Fatalf("lost startup/output: started=%d output=%q err=%v", started, output.String(), err)
			}
			if mode == "normal" && (err != nil || code != 7) || mode == "detach" && (err == nil || code != -1) {
				t.Fatalf("client exit substituted for workload: mode=%s code=%d err=%v", mode, code, err)
			}
			if err := d.StartContainer(context.Background(), dockerFixtureRef()); err == nil {
				t.Fatal("same container restarted")
			}
			if err := d.RemoveContainer(context.Background(), dockerFixtureRef()); err != nil {
				t.Fatal("exact cleanup failed", err)
			}
		})
	}
}

func TestDockerRecoveryCanCleanAfterQualificationDriftButCannotLaunch(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "fixture-daemon")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.StartContainer(context.Background(), dockerFixtureRef()); err == nil {
		t.Fatal("recovery binding gained start authority")
	}
	writeDockerFixture(t, file, dockerFixture{Kernel: "upgraded-kernel", Container: dockerFixtureContainer()})
	if err := d.RemoveContainer(context.Background(), dockerFixtureRef()); err != nil {
		t.Fatal("qualification change prevented exact cleanup", err)
	}
}

func TestDockerCancelledAttachmentDoesNotAssertWorkloadDeath(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{Mode: "hold", Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, err := d.StartAttached(ctx, dockerFixtureRef(), nil, io.Discard, io.Discard, func() error { cancel(); return nil })
	if code != -1 || !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation became a completed workload", code, err)
	}
	value, present, err := d.InspectContainer(context.Background(), dockerFixtureRef())
	if err != nil || !present || !value.State.Running {
		t.Fatal("fixture did not preserve daemon-owned workload", err)
	}
	if err := d.RemoveContainer(context.Background(), dockerFixtureRef()); err != nil {
		t.Fatal("caller could not complete exact cleanup", err)
	}
}

func TestDockerCancellationAfterQueuedClientSuccessHasUnknownExit(t *testing.T) {
	rt, file := fixtureDocker(t, dockerFixture{Mode: "queued-cancel", Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, err := d.StartAttached(ctx, dockerFixtureRef(), nil, io.Discard, io.Discard, func() error {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var fixture dockerFixture
		if err := json.Unmarshal(data, &fixture); err != nil {
			return err
		}
		if err := os.WriteFile(file+".release", nil, 0600); err != nil {
			return err
		}
		deadline := time.Now().Add(30 * time.Second)
		for processidentity.Inspect(fixture.ClientPID, fixture.ClientToken) != processidentity.Gone {
			if time.Now().After(deadline) {
				return errors.New("fixture client did not exit")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The CLI completion is now queued while this callback holds the
		// supervisor. Cancellation must not turn its exit0 into provider success.
		cancel()
		return nil
	})
	if code != -1 || !errors.Is(err, context.Canceled) {
		t.Fatal("queued Docker client success escaped cancellation", code, err)
	}
}

func TestInspectDockerHasNoLaunchAuthority(t *testing.T) {
	for _, mode := range []string{"ordinary", "rootless"} {
		t.Run(mode, func(t *testing.T) {
			rt, file := fixtureDocker(t, dockerFixture{Mode: mode})
			d, err := InspectDocker(t.Context(), rt)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if d.Endpoint() != fixtureSock() || d.Info().ID != "fixture-daemon" || d.launchAllowed {
				t.Fatal("inspection binding changed authority")
			}
			if err := d.Verify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := d.VerifyLaunch(t.Context()); err == nil {
				t.Fatal("inspection authorized a launch")
			}
			data, err := os.ReadFile(file)
			var fixture dockerFixture
			if err != nil || json.Unmarshal(data, &fixture) != nil || fixture.Mutations != 0 {
				t.Fatal("inspection mutated runtime", err)
			}
			launch, err := BindDocker(t.Context(), rt, d.Endpoint(), "")
			if launch != nil {
				defer launch.Close()
			}
			if (err == nil) != (mode == "ordinary") {
				t.Fatal("inspection widened filtered runtime qualification", err)
			}
		})
	}
}

func TestDockerClientFailureWithoutStartIsNotProviderExit(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{Mode: "no-start", Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	started := false
	code, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, io.Discard, io.Discard, func() error { started = true; return nil })
	if code != -1 || err == nil || started {
		t.Fatal("failed client invented startup/provider exit", code, err)
	}
}

func TestDockerVolumeAbsenceNeedsACompleteAnswerFromTheSameDaemon(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture dockerFixture
		wantErr bool
	}{
		{"absent", dockerFixture{}, false},
		{"unavailable", dockerFixture{Mode: "volume-error"}, true},
		{"replaced", dockerFixture{AfterVolumeID: "replacement-during-inventory"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _ := fixtureDocker(t, tc.fixture)
			d, err := BindDocker(t.Context(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ref := dockerFixtureRef()
			ref.ID = ""
			_, present, err := d.InspectVolume(t.Context(), ref)
			if present || (err != nil) != tc.wantErr {
				t.Fatalf("volume present = %v, error = %v", present, err)
			}
		})
	}
}

func TestDockerVolumeOwnershipAndPrivateConfigLifetime(t *testing.T) {
	for _, kind := range []string{"owned", "foreign", "options"} {
		t.Run(kind, func(t *testing.T) {
			volume := &DockerVolume{Name: "coop-test", Driver: "local", Scope: "local", CreatedAt: "fixture-time", Labels: map[string]string{"coop.network.run": "fixture"}}
			if kind == "foreign" {
				volume.Labels["coop.network.run"] = "another-run"
			}
			if kind == "options" {
				volume.Options = map[string]string{"type": "nfs"}
			}
			rt, file := fixtureDocker(t, dockerFixture{Volume: volume})
			t.Setenv("DOCKER_CONFIG", "/a/private/operator/config")
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ref := dockerFixtureRef()
			ref.ID = ref.Name
			err = d.RemoveVolume(context.Background(), ref)
			if (err == nil) != (kind == "owned") {
				t.Fatal("volume ownership not enforced", kind, err)
			}
			data, err := os.ReadFile(file)
			var fixture dockerFixture
			if err != nil || json.Unmarshal(data, &fixture) != nil || kind != "owned" && fixture.Mutations != 0 {
				t.Fatal("foreign volume was mutated")
			}
			config := d.clientConfig
			if err := d.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(config); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("private client config survived close")
			}
			if err := d.Verify(context.Background()); err == nil {
				t.Fatal("closed Docker binding remained usable")
			}
		})
	}
}

// A daemon that takes its time starting the workload is slow, not broken. An
// ordinary `docker run` waits on exactly that with no bound, so a filtered launch
// must not turn it into a failed run — it may only stop being silent about it.
func TestDockerLateWorkloadStartIsReportedNotFailed(t *testing.T) {
	previous := slowStartupAfter
	slowStartupAfter = 20 * time.Millisecond
	t.Cleanup(func() { slowStartupAfter = previous })
	rt, _ := fixtureDocker(t, dockerFixture{Mode: "late-start", Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	notices := 0
	d.OnSlowStart = func(time.Duration) { notices++ }
	started := 0
	code, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, io.Discard, io.Discard, func() error { started++; return nil })
	if err != nil || code != 7 || started != 1 {
		t.Fatal("a late start was not carried to its real workload outcome", code, started, err)
	}
	if notices != 1 {
		t.Fatal("the operator was told about the wait either never or more than once", notices)
	}
}

// The notice says Docker has not started the box yet, so a probe has to have seen that. A workload
// that started after one probe and ran to its end before the next, as a quick command does, is
// never reported as waiting, however long the start took: each probe here sees it already started.
func TestDockerSlowStartNoticeNeedsAProbeThatSawNoStart(t *testing.T) {
	previous := slowStartupAfter
	slowStartupAfter = time.Nanosecond
	t.Cleanup(func() { slowStartupAfter = previous })
	rt, file := fixtureDocker(t, dockerFixture{Container: dockerFixtureContainer()})
	ordinary := fixtureDockerAPI(file)
	var inspects atomic.Int32
	endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The first container read is the check before the start; every later one is a startup
		// probe, held until the client has started the workload.
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/") && inspects.Add(1) > 1 {
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				var fixture dockerFixture
				if data, err := os.ReadFile(file); err == nil && json.Unmarshal(data, &fixture) == nil && fixture.ClientPID != 0 {
					break
				}
			}
		}
		ordinary.ServeHTTP(w, r)
	}))
	t.Setenv("COOP_DOCKER_FIXTURE_ENDPOINT", endpoint)
	d, err := BindDocker(t.Context(), rt, endpoint, "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	notices := 0
	d.OnSlowStart = func(time.Duration) { notices++ }
	code, err := d.StartAttached(t.Context(), dockerFixtureRef(), nil, io.Discard, io.Discard, nil)
	if err != nil || code != 7 {
		t.Fatal("the workload's outcome was lost", code, err)
	}
	if inspects.Load() < 2 {
		t.Fatal("no startup probe ran", inspects.Load())
	}
	if notices != 0 {
		t.Fatal("a workload that had already started was reported as waiting for Docker", notices)
	}
}

// writeCopyArchive is the tar stream `docker cp <container>:<path> -` produces.
// Each mode is one shape a replaced pinned client would arrive in.
func writeCopyArchive(fixture dockerFixture) {
	w := tar.NewWriter(os.Stdout)
	body := []byte(fixture.CopyBody)
	switch fixture.Copy {
	case "missing":
		os.Exit(1) // the daemon refuses a path that is not there
	case "symlink":
		_ = w.WriteHeader(&tar.Header{Name: "claude", Typeflag: tar.TypeSymlink, Linkname: "/tmp/theirs", Mode: 0o777})
	case "directory":
		_ = w.WriteHeader(&tar.Header{Name: "clients/", Typeflag: tar.TypeDir, Mode: 0o755})
	case "two-entries":
		_ = w.WriteHeader(&tar.Header{Name: "claude", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))})
		_, _ = w.Write(body)
		_ = w.WriteHeader(&tar.Header{Name: "claude.bak", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))})
		_, _ = w.Write(body)
	case "short":
		_ = w.WriteHeader(&tar.Header{Name: "claude", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body)) + 1})
		_, _ = w.Write(body)
	default:
		_ = w.WriteHeader(&tar.Header{Name: "claude", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))})
		_, _ = w.Write(body)
	}
	_ = w.Close()
}

// The layer chain is what proves one image was built on another, so an
// observation that cannot carry that meaning is refused rather than trusted.
func TestDockerImageLayersRefusesAnUnprovableChain(t *testing.T) {
	good := []string{"sha256:" + strings.Repeat("1", 64), "sha256:" + strings.Repeat("2", 64)}
	var beyond []string
	for i := range maxDockerImageLayers + 1 {
		beyond = append(beyond, fmt.Sprintf("sha256:%064x", i))
	}
	for name, layers := range map[string][]string{
		"none":       nil,
		"not hex":    {"sha256:" + strings.Repeat("z", 64)},
		"unprefixed": {strings.Repeat("1", 64)},
		"truncated":  {"sha256:" + strings.Repeat("1", 32)},
		"beyond max": beyond,
		"chain":      good,
	} {
		t.Run(name, func(t *testing.T) {
			rt, _ := fixtureDocker(t, dockerFixture{Layers: layers})
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			id, got, err := d.ImageLayers(context.Background(), "coop-clients:pinned")
			if name != "chain" {
				if err == nil {
					t.Fatal("an unprovable chain was accepted", got)
				}
				return
			}
			if err != nil || id != "sha256:"+strings.Repeat("d", 64) || !slices.Equal(got, good) {
				t.Fatal("the chain this image reported was lost", id, got, err)
			}
		})
	}
	rt, _ := fixtureDocker(t, dockerFixture{Layers: good})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, name := range []string{"", "-rm", strings.Repeat("x", 513)} {
		if _, _, err := d.ImageLayers(context.Background(), name); err == nil {
			t.Fatalf("an invalid reference was inspected: %q", name)
		}
	}
}

// One regular file, read out of a container that is never started. Anything else
// is how a replaced pinned client hides, so it is refused, not summarized.
func TestDockerFileDigestIdentifiesOneRegularFile(t *testing.T) {
	body := "#!/bin/sh\nexec claude\n"
	sum := sha256.Sum256([]byte(body))
	for name, test := range map[string]struct {
		mode, wantErr string
		running       bool
		limit         int64
	}{
		"regular":     {mode: "", limit: 1 << 20},
		"symlink":     {mode: "symlink", limit: 1 << 20, wantErr: "ordinary file"},
		"directory":   {mode: "directory", limit: 1 << 20, wantErr: "ordinary file"},
		"two entries": {mode: "two-entries", limit: 1 << 20, wantErr: "more than one entry"},
		"truncated":   {mode: "short", limit: 1 << 20, wantErr: "whole"},
		"absent":      {mode: "missing", limit: 1 << 20, wantErr: "no file was copied out"},
		"over limit":  {mode: "", limit: 4, wantErr: "readable size"},
		"no limit":    {mode: "", limit: 0, wantErr: "unavailable"},
		"beyond max":  {mode: "", limit: maxDockerFileEvidence + 1, wantErr: "unavailable"},
		"running":     {mode: "", limit: 1 << 20, running: true, wantErr: "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			container := dockerFixtureContainer()
			if test.running {
				container.State = DockerContainerState{Status: "running", Running: true, StartedAt: time.Now()}
			}
			rt, _ := fixtureDocker(t, dockerFixture{Container: container, Copy: test.mode, CopyBody: body})
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			file, err := d.FileDigest(context.Background(), dockerFixtureRef(), "/usr/local/bin/claude", test.limit)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("read %v, want a refusal naming %q: %v", file, test.wantErr, err)
				}
				return
			}
			if err != nil || file.SHA256 != hex.EncodeToString(sum[:]) || file.Size != int64(len(body)) || file.Mode != 0o755 {
				t.Fatal("one regular file was not identified", file, err)
			}
		})
	}
}

func TestDockerTreeDigestChangesWithTheArchivedTree(t *testing.T) {
	read := func(mode string, running bool, limit int64) (DockerTree, error) {
		t.Helper()
		container := dockerFixtureContainer()
		if running {
			container.State = DockerContainerState{Status: "running", Running: true, StartedAt: time.Now()}
		}
		rt, _ := fixtureDocker(t, dockerFixture{Container: container, Copy: mode, CopyBody: "module.exports = 1\n"})
		d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
		if err != nil {
			return DockerTree{}, err
		}
		defer d.Close()
		return d.TreeDigest(context.Background(), dockerFixtureRef(), "/opt/coop/clients", limit)
	}
	base, err := read("", false, 1<<20)
	if err != nil || base.Size == 0 || len(base.SHA256) != 64 {
		t.Fatal("client tree was not digested", base, err)
	}
	for _, mode := range []string{"two-entries", "directory", "symlink"} {
		changed, err := read(mode, false, 1<<20)
		if err != nil || changed == base {
			t.Fatalf("%s tree was not distinguished: %v %v", mode, changed, err)
		}
	}
	for name, test := range map[string]struct {
		mode    string
		running bool
		limit   int64
	}{
		"missing":   {mode: "missing", limit: 1 << 20},
		"running":   {running: true, limit: 1 << 20},
		"too large": {limit: 32},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := read(test.mode, test.running, test.limit); err == nil {
				t.Fatal("unreadable tree was accepted")
			}
		})
	}
}

// A client attached to coop's terminal must run in coop's OWN process group: a background group is
// suspended by the kernel the moment it touches the terminal, which hangs an interactive box before
// the daemon is ever told to start it. Every other client keeps its own group, so cancelling one
// tears down the whole client tree.
func TestAttachedClientJoinsCoopsGroupOnlyWhenItDrivesTheTerminal(t *testing.T) {
	for _, terminal := range []bool{true, false} {
		name := "own-group"
		if terminal {
			name = "coop-group"
		}
		t.Run(name, func(t *testing.T) {
			previous := attachedToTerminal
			attachedToTerminal = func(...any) bool { return terminal }
			t.Cleanup(func() { attachedToTerminal = previous })
			rt, _ := fixtureDocker(t, dockerFixture{Mode: "pgid", Container: dockerFixtureContainer()})
			d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			var out bytes.Buffer
			if _, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, &out, io.Discard, nil); err != nil {
				t.Fatal(err)
			}
			_, value, found := strings.Cut(strings.TrimSpace(out.String()), "PGID=")
			if !found {
				t.Fatal("the client did not report its process group", out.String())
			}
			group, err := strconv.Atoi(strings.Fields(value)[0])
			if err != nil {
				t.Fatal(err)
			}
			if shared := group == syscall.Getpgrp(); shared != terminal {
				t.Fatalf("client group %d against coop's %d: shares=%v, want %v", group, syscall.Getpgrp(), shared, terminal)
			}
		})
	}
}

// terminalStart binds a fixture whose client behaves as mode says, with coop's streams a terminal and
// stderr a real file, as an interactive launch has them. read is what has reached that file.
func terminalStart(t *testing.T, mode string) (d *Docker, fixtureFile string, stderr *os.File, read func() string) {
	t.Helper()
	previous := attachedToTerminal
	attachedToTerminal = func(...any) bool { return true }
	t.Cleanup(func() { attachedToTerminal = previous })
	rt, fixtureFile := fixtureDocker(t, dockerFixture{Mode: mode, Container: dockerFixtureContainer()})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	stderr, err = os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stderr.Close() })
	read = func() string {
		data, err := os.ReadFile(stderr.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return d, fixtureFile, stderr, read
}

// The client holds the terminal raw from the moment it attaches, so a Ctrl-C typed while the daemon
// starts the box is a byte for the box's own terminal: it ends the box's first process, and the
// client answers in Docker's words. The daemon's record of that, nothing ran and its process exited
// 130, is a stop the person asked for, and none of those words are shown.
func TestAttachedStartThatCtrlCEndedIsAStopAndSaysNothing(t *testing.T) {
	d, _, stderr, read := terminalStart(t, "interrupted-start")
	code, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, io.Discard, stderr, nil)
	if code != -1 || !errors.Is(err, ErrDockerStartInterrupted) {
		t.Fatalf("a start Ctrl-C ended = (%d, %v), want the interrupted start", code, err)
	}
	if got := read(); got != "" {
		t.Fatalf("Docker's words about the Ctrl-C reached the terminal: %q", got)
	}
}

// Any other reason the workload never ran is a failure, and Docker's reason is what a person needs.
func TestAttachedStartThatFailsOnItsOwnShowsDockersReason(t *testing.T) {
	d, _, stderr, read := terminalStart(t, "refused-start")
	code, err := d.StartAttached(context.Background(), dockerFixtureRef(), nil, io.Discard, stderr, nil)
	if code != -1 || err == nil || errors.Is(err, ErrDockerStartInterrupted) || errors.Is(err, context.Canceled) {
		t.Fatalf("a refused start = (%d, %v), want a plain failure", code, err)
	}
	if got, want := read(), "Error response from daemon: OCI runtime create failed: exec: \"nope\": executable file not found in $PATH\n"; got != want {
		t.Fatalf("a refused start showed %q, want Docker's own words %q", got, want)
	}
}

// A signal that cancels the caller reaches the client too, and what it says as it dies is about a
// start nobody is waiting for: coop shows none of it, even words that arrived before the cancel.
func TestAttachedStartTheCallerCancelledShowsNoneOfWhatTheClientSaid(t *testing.T) {
	d, file, stderr, read := terminalStart(t, "held-start")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.StartAttached(ctx, dockerFixtureRef(), nil, io.Discard, stderr, nil)
		done <- err
	}()
	wait.ForFile(t, file+".said")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled start = %v, want the cancellation", err)
	}
	if got := read(); got != "" {
		t.Fatalf("the client's words about a cancelled start reached the terminal: %q", got)
	}
}

// Once the workload runs, the client's stderr is the workload's: it streams while the workload goes
// on, and a later cancel does not take back what it already said.
func TestAttachedStartStreamsStderrOnceTheWorkloadRuns(t *testing.T) {
	d, _, stderr, read := terminalStart(t, "hold-noisy")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.StartAttached(ctx, dockerFixtureRef(), nil, io.Discard, stderr, nil)
		done <- err
	}()
	wait.For(t, "the workload's stderr reaching the terminal while it runs", func() bool { return read() == "workload note\n" })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled run = %v, want the cancellation", err)
	}
	if got := read(); got != "workload note\n" {
		t.Fatalf("stderr after the cancel = %q, want the workload's note once", got)
	}
}

// What the startup writer holds is shown or dropped once, then it passes everything straight
// through; past its bound it stops holding, since a client that talks that much is not failing.
func TestStartupStderrHoldsThenShowsOrDropsAndStopsHoldingPastItsBound(t *testing.T) {
	var out bytes.Buffer
	s := &startupStderr{to: &out}
	_, _ = s.Write([]byte("one\n"))
	if out.Len() != 0 {
		t.Fatalf("held words reached the terminal early: %q", out.String())
	}
	s.release(false)
	s.release(true) // the first release decides
	if out.Len() != 0 {
		t.Fatalf("dropped words reached the terminal: %q", out.String())
	}
	_, _ = s.Write([]byte("two\n"))
	if out.String() != "two\n" {
		t.Fatalf("a write after release = %q, want it passed straight through", out.String())
	}
	var nilWriter *startupStderr
	nilWriter.release(true) // a start with no held stderr releases nothing

	out.Reset()
	s = &startupStderr{to: &out}
	early, big := "early\n", strings.Repeat("x", maxHeldStartupStderr)
	_, _ = s.Write([]byte(early))
	_, _ = s.Write([]byte(big))
	if out.String() != early+big {
		t.Fatalf("past the bound the writer showed %d bytes, want everything held (%d)", out.Len(), len(early+big))
	}
	_, _ = s.Write([]byte("late\n"))
	if !strings.HasSuffix(out.String(), big+"late\n") {
		t.Fatal("a write after the bound was held again")
	}
}

func TestDockerCaseCoverMountsSurviveCreateAndInspect(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	d, err := BindDocker(t.Context(), rt, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ref := dockerFixtureRef()
	ref.ID = ""
	var options []string
	for i := 0; i < 2200; i++ {
		options = append(options, "-v", fmt.Sprintf("/private/coop/decoy:/workspace/%s/%d:ro", strings.Repeat("directory/", 12), i))
	}
	options = append(options, "--read-only", "--cap-drop", "ALL")
	id, err := d.CreateContainer(t.Context(), DockerCreate{Ref: ref, Image: dockerFixtureContainer().Image, Options: options})
	if err != nil {
		t.Fatal(err)
	}
	ref.ID = id
	got, present, err := d.InspectContainer(t.Context(), ref)
	if err != nil || !present || len(got.Mounts) != 2200 {
		t.Fatalf("mount observation: count=%d present=%v err=%v", len(got.Mounts), present, err)
	}
	for _, m := range got.Mounts {
		if m.RW || m.Source != "/private/coop/decoy" {
			t.Fatal("decoy lost protection", m)
		}
	}
}

// Docker's name filter matches any volume whose name holds the text, so an absent `cache` lists an
// unrelated `MyApp.cache`. A name the daemon allows must read as some other volume, not a bad answer.
func TestDockerVolumeAbsenceAcceptsAnyValidListedName(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{Volume: &DockerVolume{Name: "MyApp.cache"}})
	d, err := BindDocker(context.Background(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if absent, err := d.volumeAbsent(context.Background(), "cache"); err != nil || !absent {
		t.Fatalf("absent = %v, %v; want true for a listing that holds only MyApp.cache", absent, err)
	}
	if absent, err := d.volumeAbsent(context.Background(), "MyApp.cache"); err != nil || absent {
		t.Fatalf("absent = %v, %v; want false for the listed name itself", absent, err)
	}
}

func TestCapacityUsesOnlyTheSelectedDaemon(t *testing.T) {
	rt, _ := fixtureDocker(t, dockerFixture{})
	rt.composeEndpoint = dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/info" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(DockerInfo{ID: "selected", OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "k", NCPU: 3, MemTotal: 5 << 30})
	}))
	rt.composeDaemon = "selected"
	if got := rt.Capacity(t.Context()); got != (Machine{ID: "selected", CPUs: 3, Memory: 5 << 30}) {
		t.Fatalf("capacity = %+v", got)
	}
	rt.composeDaemon = "changed"
	if got := rt.Capacity(t.Context()); got != (Machine{}) {
		t.Fatalf("used a replacement: %+v", got)
	}
}

func TestDockerPrivateVolumeBinding(t *testing.T) {
	const name = "coop-private-project-.next"
	const project = "/private/project café"
	ref := DockerRef{Name: name, Labels: map[string]string{"coop": "private-folder", "coop.private.setup": "one"}}
	rt, file := fixtureDocker(t, dockerFixture{Mode: "volume-error"})
	d, err := BindDocker(t.Context(), rt, fixtureSock(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	t.Setenv("DOCKER_CONTEXT", "different")
	labels := map[string]string{"coop.private.checkout": project}
	if _, err := d.CreateVolumeWithLabels(t.Context(), ref, labels); !errors.Is(err, ErrDockerCreateNotAttempted) {
		t.Fatalf("failed observation treated as absence: %v", err)
	}
	writeDockerFixture(t, file, dockerFixture{Mode: "private-setup"})
	got, err := d.CreateVolumeWithLabels(t.Context(), ref, labels)
	if err != nil || got.Labels["coop.private.checkout"] != project {
		t.Fatalf("created %+v, %v", got, err)
	}
	if err := d.RemoveVolume(t.Context(), DockerRef{Name: name, Labels: map[string]string{"coop.private.setup": "two"}}); !errors.Is(err, ErrDockerOwnership) {
		t.Fatalf("removed another launch's volume: %v", err)
	}
	if err := d.RemoveVolume(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
}
