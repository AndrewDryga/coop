package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"text/template"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// Detect validates a COOP_RUNTIME override up front, so a bogus value fails clearly here instead
// of later as a misleading "image not built".
func TestDetectOverride(t *testing.T) {
	// Selection does not need a real daemon: every acceptance/refusal runs on any host.
	dir := t.TempDir()
	for _, name := range []string{"docker", "container", "false"} {
		body := "#!/bin/sh\nexit 0\n"
		if name == "false" {
			body = "#!/bin/sh\nexit 1\n"
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	for _, rt := range []string{"docker", "container"} {
		if got, err := Detect(rt); err != nil || got.Name != rt {
			t.Errorf("Detect(%q) = (%+v, %v), want it accepted", rt, got, err)
		}
	}
	// A name that doesn't resolve on PATH → a clear "not found".
	if _, err := Detect("definitely-not-a-runtime-xyz"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a bogus override should be 'not found', got %v", err)
	}
	// An executable that resolves but isn't a runtime (fails --version) → "not usable".
	if _, err := exec.LookPath("false"); err == nil {
		if _, err := Detect("false"); err == nil || !strings.Contains(err.Error(), "usable") {
			t.Errorf("a non-runtime override (`false`) should be 'not usable', got %v", err)
		}
	}

	// A compatible wrapper may be selected explicitly, but its unknown executable name must
	// not opt it into Docker-only flags without a verified dialect.
	wrapper := filepath.Join(t.TempDir(), "runtime-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n[ \"$1\" = --version ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := Detect(wrapper)
	if err != nil || got.Name != wrapper {
		t.Fatalf("Detect(wrapper) = (%+v, %v), want accepted wrapper", got, err)
	}
	if got.SupportsInit() || got.SupportsRunLimits() || got.SupportsCIDFile() {
		t.Fatal("an unknown-name runtime wrapper gained unverified Docker capabilities")
	}
}

// Only a missing runtime Coop knows is worth installing. Any other missing name is most likely a
// typo, so its refusal names the two runtimes instead of advising to install the typo.
func TestDetectNamesTheRuntimesForAMissingUnknownName(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for override, want := range map[string]string{
		"dokcer":              "choose docker or container, or unset COOP_RUNTIME",
		"bogus":               "choose docker or container, or unset COOP_RUNTIME",
		"docker":              "install it, or unset COOP_RUNTIME",
		"container":           "install it, or unset COOP_RUNTIME",
		"/opt/missing/docker": "install it, or unset COOP_RUNTIME",
	} {
		_, err := Detect(override)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("runtime %q not found (from COOP_RUNTIME)", override)) || !strings.Contains(err.Error(), want) {
			t.Errorf("Detect(%q) = %v, want it not found and %q", override, err, want)
		}
	}
}

func TestDetectContextStopsRuntimeProbeAtCallerDeadline(t *testing.T) {
	wrapper := filepath.Join(t.TempDir(), "runtime-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := DetectContext(ctx, wrapper)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DetectContext = %v, want caller deadline", err)
	}
}

func TestEnsureDaemonContextReturnsCallerDeadline(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := (Runtime{Name: docker}).EnsureDaemonContext(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EnsureDaemonContext = %v, want caller deadline", err)
	}
}

// A DOCKER_CONTEXT or DOCKER_HOST that names the wrong daemon makes a running Docker look stopped,
// so a probe that fails with one set names it as the likely cause. Without one the advice is still
// to start Docker.
func TestEnsureDaemonNamesTheDockerSelectionWhenItFails(t *testing.T) {
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ host, context, want string }{
		{want: "Docker is unavailable — start it (Docker Desktop, or `systemctl start docker` on Linux) and retry"},
		{context: "nope", want: `Docker is unavailable — DOCKER_CONTEXT="nope" may point at a Docker that is not running; fix or unset it, or start that Docker, and retry`},
		{host: "unix:///tmp/none.sock", want: `Docker is unavailable — DOCKER_HOST="unix:///tmp/none.sock" may point at a Docker that is not running; fix or unset it, or start that Docker, and retry`},
	} {
		t.Setenv("DOCKER_HOST", tc.host)
		t.Setenv("DOCKER_CONTEXT", tc.context)
		err := (Runtime{Name: docker}).EnsureDaemon()
		if !errors.Is(err, ErrDaemonUnavailable) || err.Error() != tc.want {
			t.Errorf("EnsureDaemon = %v, want %q", err, tc.want)
		}
	}
}

// Starting Docker does not help a user the socket refuses (Linux outside the docker group) or a
// daemon that takes the whole probe without answering, so both probes say which of these it was.
// Both stay ErrDaemonUnavailable, which is what a loop retries on.
func TestDaemonProbeTellsDeniedAndSlowFromStopped(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	limit := daemonProbeTimeout
	t.Cleanup(func() { daemonProbeTimeout = limit })
	for _, tc := range []struct {
		name, script, says string
		is, not            error
	}{
		{"denied, to Docker 28", "echo 'permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock' >&2; exit 1", "docker group", ErrDaemonDenied, ErrDaemonSlow},
		{"denied, since Docker 29", "echo 'permission denied while trying to connect to the docker API at unix:///var/run/docker.sock' >&2; exit 1", "docker group", ErrDaemonDenied, ErrDaemonSlow},
		{"slow", "exec sleep 10", "did not answer in time", ErrDaemonSlow, ErrDaemonDenied},
	} {
		docker := filepath.Join(t.TempDir(), "docker")
		if err := os.WriteFile(docker, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		daemonProbeTimeout = limit
		if tc.is == ErrDaemonSlow {
			daemonProbeTimeout = 300 * time.Millisecond
		}
		rt := Runtime{Name: docker}
		_, identify := rt.DaemonID(t.Context())
		for probe, err := range map[string]error{"EnsureDaemon": rt.EnsureDaemon(), "DaemonID": identify} {
			if !errors.Is(err, tc.is) || !errors.Is(err, ErrDaemonUnavailable) || errors.Is(err, tc.not) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%s: %s = %v, want %v saying %q", tc.name, probe, err, tc.is, tc.says)
			}
		}
	}
}

// DaemonID is the launch's daemon probe, so a stopped daemon still fails it with the same advice.
// What it adds is the daemon's own ID, the proof the daily sweep needs; an answer that is no ID is
// no proof, and then the plain probe says whether the daemon is up (a CLI may print a blank answer
// for one it cannot reach). A runtime with no daemon is not asked at all.
func TestDaemonIDNamesTheDaemonThatAnswered(t *testing.T) {
	for _, tc := range []struct {
		name, formatted, plain, want string
		down                         bool
	}{
		{name: "Docker's ID", formatted: "echo 33c3ed04-1aa3-402f-93a3-a02050f6f1b8", plain: "exit 98", want: "33c3ed04-1aa3-402f-93a3-a02050f6f1b8"},
		{name: "an answer that is no ID", formatted: "echo 'no value'", plain: "exit 0"},
		{name: "a stopped daemon", formatted: "echo 'failed to connect to the docker API' >&2; exit 1", plain: "exit 98", down: true},
		{name: "a blank answer from a stopped daemon", formatted: "echo", plain: "exit 1", down: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docker := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\ncase \"$*\" in\n'info --format {{.ID}}') " + tc.formatted + " ;;\ninfo) " + tc.plain + " ;;\n*) exit 99 ;;\nesac\n"
			if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			got, err := (Runtime{Name: docker}).DaemonID(context.Background())
			if tc.down {
				if !errors.Is(err, ErrDaemonUnavailable) || got != "" {
					t.Fatalf("DaemonID = %q, %v; want ErrDaemonUnavailable", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("DaemonID = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	// Apple's container has no daemon to ask; its CLI is never run for one.
	container := filepath.Join(t.TempDir(), "container")
	if err := os.WriteFile(container, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := (Runtime{Name: container}).DaemonID(context.Background()); got != "" || err != nil {
		t.Fatalf("Apple container DaemonID = %q, %v; want no ID and no probe", got, err)
	}
}

// The docker command may be Podman's under any name it prints, or Docker's client on Podman's engine.
// Docker itself, a Docker context that happens to be named podman included, is not.
func TestPodmanBehindDocker(t *testing.T) {
	docker := filepath.Join(t.TempDir(), "docker")
	for _, tc := range []struct {
		name, version, listing string
		code                   int
		want                   bool
	}{
		{"the podman-docker package", "podman version 5.2.1", "", 0, true},
		{"a link that prints its own name", "docker version 5.2.1", "Client:       Podman Engine\nVersion:      5.2.1", 0, true},
		{"the same with no engine running", "docker version 5.2.1", "Client:       Podman Engine", 125, true},
		{"Docker's client on Podman's API", "Docker version 28.0.1, build 068a01e", "Client:\n Version: 28.0.1\nServer: linux/arm64/fedora-41\n Podman Engine:\n  Version: 5.2.1", 0, true},
		{"Docker", "Docker version 28.0.1, build 068a01e", "Client:\n Context: podman\nServer: Docker Engine - Community", 0, false},
		{"Docker, stopped", "Docker version 28.0.1, build 068a01e", "Client:\n Context: default", 1, false},
	} {
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '%s'; exit 0; fi\nprintf '%%b\\n' '%s'\nexit %d\n", tc.version, strings.ReplaceAll(tc.listing, "\n", "\\n"), tc.code)
		if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := (Runtime{Name: docker}).PodmanBehindDocker(t.Context()); got != tc.want {
			t.Errorf("%s: PodmanBehindDocker = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (Runtime{Name: filepath.Join(t.TempDir(), "container")}).PodmanBehindDocker(t.Context()) {
		t.Error("Apple Container reads as Podman")
	}
}

// Only docker and container are runtimes. Podman and other look-alikes answer `--version`, so a
// name check is the only thing that stops coop driving one with Docker's flags.
func TestDetectRefusesEveryOtherRuntimeName(t *testing.T) {
	fakeRuntimes = false // a test binary may otherwise name a scripted stand-in
	t.Cleanup(func() { fakeRuntimes = true })
	dir := t.TempDir()
	podman := filepath.Join(dir, "podman")
	for _, name := range []string{"podman", "nerdctl", "runtime-wrapper"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	for _, override := range []string{"podman", "Podman", "podman-remote", podman, "nerdctl", "Docker", "missing-name", filepath.Join(dir, "runtime-wrapper")} {
		got, err := Detect(override)
		if err == nil {
			t.Fatalf("Detect(%q) = %+v, want a refusal", override, got)
		}
		if want := fmt.Sprintf("COOP_RUNTIME=%q is not a runtime co:op supports: choose docker or container", override); !strings.Contains(err.Error(), want) {
			t.Errorf("Detect(%q) error %q does not say %q", override, err, want)
		}
	}
	// Auto-detection must not pick it up either: with only podman on PATH there is no runtime.
	if got, err := Detect(""); err == nil || !strings.Contains(err.Error(), "no container runtime found") {
		t.Fatalf("auto-detect with only podman on PATH = (%+v, %v), want no runtime found", got, err)
	}
	// And it never gains a capability, however it was constructed.
	refused := Runtime{Name: podman}
	if refused.SupportsInit() || refused.SupportsRunLimits() || refused.SupportsCIDFile() || refused.SupportsRestrictedFilesystem() {
		t.Fatal("podman gained Docker capabilities")
	}
}

// Automatic selection is the one place Coop chooses FOR the person, so it has to choose the
// runtime that can serve the launch. Docker wins when it can; Apple's container is picked up only
// when Docker cannot serve, and a lone stopped Docker still wins so the advice is "start it".
func TestDetectPrefersUsableDocker(t *testing.T) {
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const usable = "#!/bin/sh\nexit 0\n"
	const deadDaemon = "#!/bin/sh\n[ \"$1\" = info ] && exit 1\nexit 0\n"

	for _, tc := range []struct {
		name          string
		docker, apple string // "" means not installed
		want          string
	}{
		{"docker only", usable, "", "docker"},
		{"apple only", "", usable, "container"},
		{"both, docker usable", usable, usable, "docker"},
		{"both, docker daemon down", deadDaemon, usable, "container"},
		// Alone and stopped, Docker is still the answer: EnsureDaemon then says to start it, which
		// is the truth, instead of "no container runtime found", which is not.
		{"docker only, daemon down", deadDaemon, "", "docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.docker != "" {
				write(dir, "docker", tc.docker)
			}
			if tc.apple != "" {
				write(dir, "container", tc.apple)
			}
			t.Setenv("PATH", dir)
			got, err := Detect("")
			if err != nil || got.Name != tc.want {
				t.Fatalf("Detect(\"\") = (%+v, %v), want %q", got, err, tc.want)
			}
		})
	}

	t.Setenv("PATH", t.TempDir())
	if got, err := Detect(""); err == nil || !strings.Contains(err.Error(), "no container runtime found") {
		t.Fatalf("Detect with an empty PATH = (%+v, %v), want no runtime found", got, err)
	}
}

// The launch features each runtime can actually serve. Apple's container keeps compose refused and
// filtered networking refused; an unknown docker-compatible wrapper keeps compose, because compose
// is a Docker CLI plugin and the wrapper may carry it — but never the gateway, which is qualified.
func TestLaunchFeatureCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name              string
		filtered, compose bool
	}{
		{"docker", true, true},
		{"/usr/local/bin/docker", true, true},
		{"container", false, false},
		{"runtime-wrapper", false, true},
		{"", false, true},
	} {
		rt := Runtime{Name: tc.name}
		if rt.SupportsFilteredNetwork() != tc.filtered {
			t.Errorf("%q SupportsFilteredNetwork = %t, want %t", tc.name, rt.SupportsFilteredNetwork(), tc.filtered)
		}
		if rt.SupportsCompose() != tc.compose {
			t.Errorf("%q SupportsCompose = %t, want %t", tc.name, rt.SupportsCompose(), tc.compose)
		}
	}
}

// COOP_RUNTIME may name Docker by path; the box's Docker-only features must still see Docker.
func TestIsDockerFollowsTheBaseName(t *testing.T) {
	for _, name := range []string{"docker", "/usr/local/bin/docker", "/opt/homebrew/bin/docker"} {
		if !(Runtime{Name: name}).IsDocker() {
			t.Errorf("%q should read as Docker", name)
		}
	}
	for _, name := range []string{"container", "/usr/local/bin/container", "podman", "/usr/bin/docker-wrapper", ""} {
		if (Runtime{Name: name}).IsDocker() {
			t.Errorf("%q should not read as Docker", name)
		}
	}
}

func TestSupportsInit(t *testing.T) {
	for _, name := range []string{"docker", "/usr/local/bin/docker", "/opt/homebrew/bin/docker"} {
		if !(Runtime{Name: name}).SupportsInit() {
			t.Errorf("%q should support the container init contract", name)
		}
	}
	for _, name := range []string{"container", "/usr/local/bin/container", "providerfixture", ""} {
		if (Runtime{Name: name}).SupportsInit() {
			t.Errorf("%q should not receive an unverified --init flag", name)
		}
	}
}

func TestAppleBuildColorEnvironment(t *testing.T) {
	t.Setenv("NO_COLOR", "") // Even an empty value configures the Apple builder.
	t.Setenv("BUILDKIT_COLORS", "warning=yellow")
	t.Setenv("NO_COLOR_TEST", "keep")
	dir := t.TempDir()
	for _, name := range []string{"container", "docker"} {
		script := `#!/bin/sh
printf '%s' "${NO_COLOR+set}:${BUILDKIT_COLORS-unset}:$NO_COLOR_TEST"
`
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, arg, want string }{
		{"container", "build", ":unset:keep"},
		{"container", "run", "set:warning=yellow:keep"},
		{"docker", "build", "set:warning=yellow:keep"},
	} {
		rt := Runtime{Name: filepath.Join(dir, tc.name)}
		for _, method := range []string{"Run", "RunContext", "RunInterruptible"} {
			var out strings.Builder
			var code int
			var err error
			switch method {
			case "Run":
				code, err = rt.Run(nil, &out, nil, tc.arg)
			case "RunContext":
				code, err = rt.RunContext(t.Context(), nil, &out, nil, tc.arg)
			case "RunInterruptible":
				code, err = rt.RunInterruptible(t.Context(), nil, &out, nil, tc.arg)
			}
			if code != 0 || err != nil || out.String() != tc.want {
				t.Errorf("%s %s %s: got %q, code %d, err %v, want %q", method, tc.name, tc.arg, out.String(), code, err, tc.want)
			}
		}
	}
}

func TestRunExitCodes(t *testing.T) {
	// Use coreutils true/false as stand-in runtimes to exercise exit handling
	// without needing a real container daemon.
	if code, err := (Runtime{Name: "true"}).Run(nil, nil, nil); err != nil || code != 0 {
		t.Errorf("true -> code=%d err=%v, want 0,nil", code, err)
	}
	if code, err := (Runtime{Name: "false"}).Run(nil, nil, nil); err != nil || code != 1 {
		t.Errorf("false -> code=%d err=%v, want 1,nil", code, err)
	}
	if _, err := (Runtime{Name: "agent-no-such-binary-xyz"}).Run(nil, nil, nil); err == nil {
		t.Error("missing binary should return a start error")
	}
}

func TestRunInterruptible(t *testing.T) {
	// Exit-code parity with Run, using a shell as a stand-in runtime (no daemon needed).
	if code, err := (Runtime{Name: "sh"}).RunInterruptible(context.Background(), nil, nil, nil, "-c", "exit 7"); err != nil || code != 7 {
		t.Fatalf("sh -c 'exit 7' -> code=%d err=%v, want 7,nil", code, err)
	}
}

// A canceled caller must not launch the process at all; a kill right after Start lost the race
// to a fake `compose up` that recorded itself. A missing binary makes "never started" observable:
// had Start run, the error would name the binary instead of the cancellation.
func TestRunInterruptibleRefusesToStartWhenAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	code, err := (Runtime{Name: filepath.Join(t.TempDir(), "missing")}).RunInterruptible(ctx, nil, nil, nil)
	if code != -1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RunInterruptible -> code=%d err=%v, want -1 and context.Canceled before Start", code, err)
	}
}

func TestRunInterruptibleCancelKillsGroup(t *testing.T) {
	// Canceling the context must tear down the WHOLE process group, not just the direct child:
	// sh backgrounds `sleep 30` (a grandchild), records its pid, then waits. A child-only kill
	// would orphan the sleep; a group kill (what Setpgid + kill(-pid) buys) reaps it too.
	pidfile := filepath.Join(t.TempDir(), "gpid")
	script := "sleep 30 & echo $! > " + pidfile + "; wait"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		(Runtime{Name: "sh"}).RunInterruptible(ctx, nil, nil, nil, "-c", script)
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(killGrace + 5*time.Second):
			t.Errorf("RunInterruptible cleanup did not finish")
		}
	}()

	gpid := 0
	for i := 0; i < 300 && gpid == 0; i++ {
		if b, err := os.ReadFile(pidfile); err == nil {
			gpid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if gpid == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if gpid == 0 {
		t.Fatal("grandchild pid never recorded — script didn't start")
	}
	if err := syscall.Kill(gpid, 0); err != nil {
		t.Fatalf("grandchild %d should be alive before cancel: %v", gpid, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(killGrace + 5*time.Second):
		t.Fatal("RunInterruptible did not return after cancel")
	}
	if elapsed := time.Since(start); elapsed > killGrace+5*time.Second {
		t.Fatalf("cancel took %v — the 30s sleep wasn't cut short", elapsed)
	}
	// The grandchild must be gone — proof the process group was signaled, not just the child.
	if err := waitGone(gpid, 3*time.Second); err != nil {
		t.Fatalf("grandchild %d survived cancel (process group not torn down): %v", gpid, err)
	}
}

func TestRunInterruptibleCancelKillsDescendantAfterLeaderExits(t *testing.T) {
	// The runtime leader exits promptly on TERM while its child ignores TERM. Cleanup must keep
	// owning the process group after cmd.Wait returns and escalate the surviving child to KILL.
	pidfile := filepath.Join(t.TempDir(), "leader-first-gpid")
	childScript := "trap '' TERM; printf '%s\\n' $$ > " + shellQuote(pidfile+".tmp") + "; mv " + shellQuote(pidfile+".tmp") + " " + shellQuote(pidfile) + "; while :; do sleep 1; done"
	script := "trap 'exit 0' TERM; sh -c " + shellQuote(childScript) + " & while :; do sleep 1; done"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_, _ = (Runtime{Name: "sh"}).RunInterruptible(ctx, nil, nil, nil, "-c", script)
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(killGrace + 5*time.Second):
			t.Errorf("leader-first RunInterruptible cleanup did not finish")
		}
	}()

	gpid := 0
	for i := 0; i < 300 && gpid == 0; i++ {
		if b, err := os.ReadFile(pidfile); err == nil {
			gpid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if gpid == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if gpid == 0 {
		t.Fatal("TERM-resistant descendant pid was not recorded")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(killGrace + 5*time.Second):
		t.Fatal("RunInterruptible did not finish leader-first cancellation")
	}
	if err := waitGone(gpid, 3*time.Second); err != nil {
		_ = syscall.Kill(gpid, syscall.SIGKILL)
		t.Fatalf("TERM-resistant descendant %d survived leader exit: %v", gpid, err)
	}
}

func TestWaitLeaderDoneIsBounded(t *testing.T) {
	done := make(chan error, 1)
	if waitLeaderDone(done, 10*time.Millisecond) {
		t.Fatal("waitLeaderDone reported a completion that never arrived")
	}
	done <- nil
	if !waitLeaderDone(done, time.Second) {
		t.Fatal("waitLeaderDone missed a buffered completion")
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// waitGone polls until pid is no longer running or the deadline passes.
func waitGone(pid int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if processGoneOrZombie(pid) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("process still running")
}

func processGoneOrZombie(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	state, ok := procState(pid)
	return ok && state == 'Z'
}

func procState(pid int) (byte, bool) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "State:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] != "" {
				return fields[1][0], true
			}
			return 0, false
		}
	}
	return 0, false
}

func TestSilent(t *testing.T) {
	if !(Runtime{Name: "true"}).Silent() {
		t.Error("true should be silent-success")
	}
	if (Runtime{Name: "false"}).Silent() {
		t.Error("false should be silent-failure")
	}
}

// A daemon that takes a request and never answers must not hang a launch at `image inspect`: the
// probe ends by itself, as a failure, and takes the helpers its client started with it.
func TestSilentEndsWhenTheRuntimeHangs(t *testing.T) {
	limit := silentTimeout
	silentTimeout = 500 * time.Millisecond
	t.Cleanup(func() { silentTimeout = limit })
	dir := t.TempDir()
	docker, pidFile := filepath.Join(dir, "docker"), filepath.Join(dir, "pid")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nsleep 5 &\necho $! > '"+pidFile+"'\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if (Runtime{Name: docker}).Silent("image", "inspect", "coop") {
		t.Error("a runtime that never answered counted as success")
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Silent took %s, past its limit of %s", took, silentTimeout)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	wait.For(t, "the client's helper to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}

// Canceling an error-reporting label reap kills the runtime CLI's whole process group, including
// helpers it spawned. This keeps `fork stop` bounded without leaking a child behind its deadline.
func TestRemoveByLabelCancellationKillsRuntimeGroup(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	childPIDFile := filepath.Join(dir, "child-pid")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
if [ "$1" = ps ]; then
	sleep 30 &
	child=$!
	printf '%s\n' "$child" > "$COOP_TEST_CHILD_PID_FILE.tmp"
	mv "$COOP_TEST_CHILD_PID_FILE.tmp" "$COOP_TEST_CHILD_PID_FILE"
	wait "$child"
fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_CHILD_PID_FILE", childPIDFile)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := (Runtime{Name: runtimeCLI}).RemoveByLabel(ctx, "coop.fork", "perf")
		done <- err
	}()

	var data []byte
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		var err error
		data, err = os.ReadFile(childPIDFile)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read runtime helper pid: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("runtime helper pid was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelStarted := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RemoveByLabel cancellation error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveByLabel did not return after cancellation")
	}
	if elapsed := time.Since(cancelStarted); elapsed > 2*time.Second {
		t.Fatalf("RemoveByLabel returned after %v, want a bounded cancellation", elapsed)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse runtime helper pid: %v", err)
	}
	if err := waitGone(childPID, 2*time.Second); err != nil {
		t.Fatalf("runtime helper %d survived context cancellation: %v", childPID, err)
	}
}

// Apple container has no Docker-style `ps --filter`; list all resources as JSON, then match labels
// locally so stopped boxes are reaped without removing another fork's box.
func TestRemoveByLabelAppleContainerExactMatch(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "container")
	events := filepath.Join(dir, "events")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = list ]; then
	printf '%s\n' '[{"id":"box-perf","status":"stopped","configuration":{"labels":{"coop.fork":"perf"}}},{"id":"box-other","configuration":{"labels":{"coop.fork":"other"}}}]'
fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_EVENTS", events)

	// This deadline only guards a broken fixture; timing is not the behavior under test, and the
	// race suite may run beside the full gate on a loaded host.
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	if n, err := (Runtime{Name: runtimeCLI}).RemoveByLabel(ctx, "coop.fork", "perf"); err != nil || n != 1 {
		t.Fatalf("RemoveByLabel(Apple, perf) = (%d, %v), want (1, nil)", n, err)
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "list --format json --all\nrm -f box-perf\n"; got != want {
		t.Errorf("Apple runtime calls = %q, want %q", got, want)
	}
}

func TestRemoveByLabelIncludesStoppedContainers(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	events := filepath.Join(dir, "events")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = ps ]; then echo stopped-box; fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_EVENTS", events)
	if n, err := (Runtime{Name: runtimeCLI}).RemoveByLabel(context.Background(), "coop.sup", "live"); err != nil || n != 1 {
		t.Fatalf("RemoveByLabel = (%d, %v), want (1, nil)", n, err)
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "ps -q -a --filter label=coop.sup=live\nrm -f stopped-box\n"; got != want {
		t.Errorf("runtime calls = %q, want %q", got, want)
	}
}

func TestRemoveByLabelsRequiresEveryLabel(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	events := filepath.Join(dir, "events")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = ps ]; then echo owned-sidecar; fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_EVENTS", events)
	labels := map[string]string{
		"com.docker.compose.project.working_dir": "/repo/.agent",
		"com.docker.compose.project":             "coop-repo-12345678",
	}
	if n, err := (Runtime{Name: runtimeCLI}).RemoveByLabels(context.Background(), labels); err != nil || n != 1 {
		t.Fatalf("RemoveByLabels = (%d, %v), want (1, nil)", n, err)
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	want := "ps -q -a --filter label=com.docker.compose.project=coop-repo-12345678 --filter label=com.docker.compose.project.working_dir=/repo/.agent\n" +
		"rm -f owned-sidecar\n"
	if got := string(data); got != want {
		t.Errorf("runtime calls = %q, want %q", got, want)
	}
	if _, err := (Runtime{Name: runtimeCLI}).RemoveByLabels(context.Background(), nil); err == nil {
		t.Fatal("empty label ownership unexpectedly removed containers")
	}
}

// One listing answers for every kind of container a label marks: a bare key matches any value of
// it, each value comes back on its own container's line, and a line no runtime would print fails
// the whole listing rather than reading as fewer containers.
func TestContainerLabelsListsEveryValueOfABareKey(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	events := filepath.Join(dir, "events")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ -n "$COOP_TEST_GARBLED" ]; then echo 'not a listing'; exit 0; fi
case "$*" in *"label=coop --format"*) printf '%s\n' '["box-id","box","v1:scope:2:token"]' '["broker-id","broker",""]' ;; esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_EVENTS", events)
	rt := Runtime{Name: runtimeCLI}
	got, err := rt.ContainerLabels(context.Background(), "coop", "", "coop", "coop.host")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "box-id" || got[0].Labels["coop"] != "box" || got[0].Labels["coop.host"] != "v1:scope:2:token" ||
		got[1].ID != "broker-id" || got[1].Labels["coop"] != "broker" || len(got[1].Labels) != 1 {
		t.Fatalf("ContainerLabels = %#v, want the box with both labels and the broker with its kind only", got)
	}
	if _, err := rt.ContainerLabels(context.Background(), "coop", "service", "coop.host"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	want := `ps -a --no-trunc --filter label=coop --format [{{json .ID}},{{json (.Label "coop")}},{{json (.Label "coop.host")}}]` + "\n" +
		`ps -a --no-trunc --filter label=coop=service --format [{{json .ID}},{{json (.Label "coop.host")}}]` + "\n"
	if string(data) != want {
		t.Errorf("runtime calls = %q, want %q", data, want)
	}
	t.Setenv("COOP_TEST_GARBLED", "1")
	if got, err := rt.ContainerLabels(context.Background(), "coop", "", "coop"); err == nil || got != nil {
		t.Fatalf("an unreadable listing read as %#v, %v", got, err)
	}
}

// `docker inspect --format` runs over decoded JSON and fails on a key that is missing, and a container
// with no healthcheck has neither Config.Healthcheck nor State.Health. Measured on Docker 29.8: the
// observation of any such service failed, whatever it was doing.
func TestServiceContainerFormatReadsAContainerWithNoHealthcheck(t *testing.T) {
	tmpl, err := template.New("").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		data, err := json.Marshal(v)
		return string(data), err
	}}).Option("missingkey=error").Parse(serviceContainerFormat)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		config     map[string]any
		state      map[string]any
	}{
		{name: "none", want: `"Healthcheck":false,"Health":""`, config: map[string]any{}, state: map[string]any{}},
		{name: "turned off", want: `"Healthcheck":false,"Health":""`,
			config: map[string]any{"Healthcheck": map[string]any{"Test": []any{"NONE"}}}, state: map[string]any{}},
		{name: "one", want: `"Healthcheck":true,"Health":"healthy"`,
			config: map[string]any{"Healthcheck": map[string]any{"Test": []any{"CMD", "true"}}},
			state:  map[string]any{"Health": map[string]any{"Status": "healthy"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.config["Labels"] = map[string]any{}
			tc.state["Status"], tc.state["ExitCode"], tc.state["Running"], tc.state["Paused"] = "running", 0, true, false
			tc.state["StartedAt"] = "2026-12-15T12:00:00Z"
			var out strings.Builder
			err := tmpl.Execute(&out, map[string]any{"Id": "x", "Config": tc.config, "State": tc.state,
				"NetworkSettings": map[string]any{"Ports": map[string]any{}, "Networks": map[string]any{}}})
			if err != nil || !strings.Contains(out.String(), tc.want) || !json.Valid([]byte(out.String())) {
				t.Fatalf("%v\n%s", err, out.String())
			}
		})
	}
}

// A one-shot step ended on its own with status 0. Any other ending is a service that went down, and an
// inspection that does not say counts as one.
func TestObserveServiceContainerTellsAFinishedStepFromAFailedOne(t *testing.T) {
	id := strings.Repeat("a", 64)
	labels := map[string]string{"com.docker.compose.service": "migrate"}
	runtimeCLI := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
if [ "$1" = ps ]; then printf '%s\n' "$COOP_TEST_ID"; exit 0; fi
printf '%s\n' "$COOP_TEST_INSPECT"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_ID", id)
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{`"Status":"exited","ExitCode":0`, true},
		{`"Status":"exited","ExitCode":1`, false},
		{`"Status":"exited"`, false},
		{`"Status":"running","ExitCode":0`, false},
	} {
		t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+id+`","Labels":{"com.docker.compose.service":"migrate"},`+tc.state+`,"Running":false,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}`)
		got, found, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(t.Context(), labels)
		if err != nil || !found || got.Completed != tc.want {
			t.Errorf("%s: completed=%v found=%v err=%v, want completed=%v", tc.state, got.Completed, found, err, tc.want)
		}
	}
}

func TestObserveServiceContainerRequiresOneExactOwnedObservation(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	events := filepath.Join(dir, "events")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = ps ]; then
  if [ -n "$COOP_TEST_BLOCK" ]; then sleep 30; fi
  if [ -n "$COOP_TEST_PS_FAIL" ]; then exit 7; fi
  printf '%s\n' "$COOP_TEST_IDS"; exit 0
fi
if [ "$1" = inspect ]; then
  if [ -n "$COOP_TEST_INSPECT_FILE" ]; then exec cat "$COOP_TEST_INSPECT_FILE"; fi
  printf '%s\n' "$COOP_TEST_INSPECT"; exit 0
fi
exit 9
`), 0o755); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	labels := map[string]string{
		"com.docker.compose.project":             "coop-repo-12345678",
		"com.docker.compose.project.working_dir": "/repo with space/dev",
		"com.docker.compose.service":             "db",
		"com.docker.compose.oneoff":              "False",
	}
	t.Setenv("COOP_TEST_EVENTS", events)
	t.Setenv("COOP_TEST_IDS", id)
	t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+id+`","Labels":{"com.docker.compose.project":"coop-repo-12345678","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Paused":false,"Healthcheck":true,"Health":"healthy","Ports":{"5432/tcp":[{"HostIp":"127.0.0.1","HostPort":"25432"}]},"Networks":{"coop-repo-12345678_default":{}}}`)
	got, found, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels)
	if err != nil || !found || got.ID != id || !got.Running || got.Health != "healthy" || len(got.Ports["5432/tcp"]) != 1 || !got.Networks["coop-repo-12345678_default"] {
		t.Fatalf("service observation = (%+v, %v, %v)", got, found, err)
	}
	eventBytes, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	eventText := string(eventBytes)
	if !strings.Contains(eventText, "ps -q -a --no-trunc") || !strings.Contains(eventText, "label=com.docker.compose.project.working_dir=/repo with space/dev") ||
		!strings.Contains(eventText, "inspect --format") || !strings.HasSuffix(eventText, id+"\n") {
		t.Fatalf("bounded observation calls = %q", eventText)
	}

	t.Setenv("COOP_TEST_IDS", id+"\n"+strings.Repeat("b", 64))
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("duplicate service containers were accepted")
	}
	t.Setenv("COOP_TEST_IDS", id)
	t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+id+`","Labels":{"com.docker.compose.project":"wrong","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}`)
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("changed service ownership was accepted")
	}
	replacement := strings.Repeat("b", 64)
	t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+replacement+`","Labels":{"com.docker.compose.project":"coop-repo-12345678","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}`)
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("replaced service identity was accepted")
	}

	t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+id+`","Labels":{"com.docker.compose.project":"coop-repo-12345678","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}`)
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("observation with missing Paused field was accepted")
	}

	t.Setenv("COOP_TEST_INSPECT", `{"ID":"`+id+`","Labels":{"com.docker.compose.project":"coop-repo-12345678","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{"bad network":{}}}`)
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("malformed service network name was accepted")
	}

	t.Setenv("COOP_TEST_IDS", "")
	if _, found, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err != nil || found {
		t.Fatalf("missing service observation = (%v, %v), want false without error", found, err)
	}

	t.Setenv("COOP_TEST_IDS", id)
	oversized := filepath.Join(dir, "oversized-inspect")
	oversizedJSON := `{"ID":"` + id + `","Labels":{"com.docker.compose.project":"coop-repo-12345678","com.docker.compose.project.working_dir":"/repo with space/dev","com.docker.compose.service":"db","com.docker.compose.oneoff":"False"},"Status":"running","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{},"Padding":"` + strings.Repeat("x", 300<<10) + `"}`
	if err := os.WriteFile(oversized, []byte(oversizedJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_INSPECT_FILE", oversized)
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(context.Background(), labels); err == nil {
		t.Fatal("oversized service inspection was accepted")
	}
	t.Setenv("COOP_TEST_INSPECT_FILE", "")

	t.Setenv("COOP_TEST_BLOCK", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, _, err := (Runtime{Name: runtimeCLI}).ObserveServiceContainer(ctx, labels); err == nil || time.Since(started) > 2*time.Second {
		t.Fatalf("canceled service observation did not stop promptly: %v", err)
	}
}

func TestAbsoluteRuntimePathsKeepDockerCapabilities(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n[ \"$1\" = info ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{Name: docker}
	if err := rt.EnsureDaemon(); err != nil {
		t.Fatalf("absolute Docker daemon probe failed: %v", err)
	}
	if !rt.SupportsCIDFile() {
		t.Fatal("absolute Docker path lost cidfile support")
	}
	if !rt.SupportsInit() || !rt.SupportsRunLimits() {
		t.Fatal("absolute Docker path lost run capabilities")
	}
	container := Runtime{Name: filepath.Join(dir, "container")}
	if container.SupportsCIDFile() || container.SupportsInit() || container.SupportsRunLimits() {
		t.Fatal("Apple container path gained unsupported run capabilities")
	}
}

func TestRunningContainerIDsByLabelDistinguishesNoMatchFromFailure(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
if [ "$COOP_TEST_QUERY_FAILURE" = 1 ]; then
	echo 'daemon query broke' >&2
	exit 42
fi
if [ "$COOP_TEST_QUERY_MATCH" = 1 ]; then
	printf 'box-one\nbox-two\n'
fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{Name: runtimeCLI}

	ids, err := rt.RunningContainerIDsByLabel(context.Background(), "coop", "box")
	if err != nil || len(ids) != 0 {
		t.Fatalf("no-match query = (%v, %v), want empty success", ids, err)
	}
	t.Setenv("COOP_TEST_QUERY_MATCH", "1")
	ids, err = rt.RunningContainerIDsByLabel(context.Background(), "coop", "box")
	if err != nil || !slices.Equal(ids, []string{"box-one", "box-two"}) {
		t.Fatalf("matching query = (%v, %v), want two ids", ids, err)
	}
	t.Setenv("COOP_TEST_QUERY_FAILURE", "1")
	_, err = rt.RunningContainerIDsByLabel(context.Background(), "coop", "box")
	if err == nil || !strings.Contains(err.Error(), "daemon query broke") {
		t.Fatalf("failed query = %v, want runtime diagnostic", err)
	}
	if _, err := rt.RunningContainerIDsByLabel(context.Background(), "", "box"); err == nil {
		t.Fatal("empty label key unexpectedly queried the runtime")
	}
}

// A rebuild restarts a box by the image it really runs, which only an inspect says: a listing names
// the image a box started from, and the rebuild has just moved that name. A box that stops between
// the listing and its inspect is skipped once the same listing no longer shows it; a box still
// listed, or a re-listing that fails, keeps the inspect's error.
func TestRunningContainerImagesSkipsOnlyABoxProvablyGone(t *testing.T) {
	for _, tc := range []struct {
		name, relist, detail string
		skipped              bool
	}{
		{name: "provably gone", relist: "echo live", skipped: true},
		{name: "re-listing failed", relist: "echo 'daemon query broke' >&2; exit 42", detail: "daemon query broke"},
		{name: "still listed", relist: "printf 'live\\ngone\\n'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "docker")
			script := `#!/bin/sh
for last; do :; done
case "$*" in
"ps -q --filter label=coop=box")
	if [ -e "$COOP_TEST_LISTED" ]; then eval "$COOP_TEST_RELIST"; else : > "$COOP_TEST_LISTED"; printf 'live\ngone\n'; fi ;;
"container inspect --format "*)
	case "$last" in
	live) printf '%s\n' '["live-full-id","sha256:live-image","1"]' ;;
	*) echo "Error response from daemon: No such container: $last" >&2; exit 1 ;;
	esac ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_TEST_LISTED", filepath.Join(dir, "listed"))
			t.Setenv("COOP_TEST_RELIST", tc.relist)

			containers, err := (Runtime{Name: cli}).RunningContainerImages(context.Background(), "coop", "box", "coop.supervised")
			if tc.skipped {
				if err != nil || len(containers) != 1 || containers[0].ID != "live-full-id" ||
					containers[0].Image != "sha256:live-image" || containers[0].Labels["coop.supervised"] != "1" {
					t.Fatalf("running images = %+v, %v; want the live box's image and the vanished box skipped", containers, err)
				}
				return
			}
			if err == nil || containers != nil || !strings.Contains(err.Error(), "No such container") || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("an unproven disappearance = %+v, %v; want the inspect failure and no listing", containers, err)
			}
		})
	}
}

// An image deleted between the listing and its inspect fails the whole inspect. The sweep of removed
// checkouts' images skipped its pass over that; now only images a second listing no longer shows are
// left out, and any other failure still is one.
func TestImagesLabeledLeavesOutOnlyADeletedImage(t *testing.T) {
	for _, tc := range []struct {
		name, relist, detail string
		want                 int
	}{
		{name: "deleted", relist: "echo sha256:live", want: 1},
		{name: "all deleted", relist: ":"},
		{name: "still listed", relist: "printf 'sha256:live\\nsha256:gone\\n'", detail: "No such image"},
		{name: "second listing failed", relist: "echo 'daemon query broke' >&2; exit 42", detail: "daemon query broke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli, listed := filepath.Join(dir, "docker"), filepath.Join(dir, "listed")
			script := `#!/bin/sh
case "$*" in
"image ls -q --no-trunc --filter label=coop.checkout")
	if [ -e ` + strconv.Quote(listed) + ` ]; then ` + tc.relist + `; else : > ` + strconv.Quote(listed) + `; printf 'sha256:live\nsha256:gone\nsha256:live\n'; fi ;;
"image inspect --format "*" sha256:live") echo '["sha256:live",["demo:latest"],"/repo"]' ;;
"image inspect --format "*) echo '["sha256:live",["demo:latest"],"/repo"]'; echo 'Error: No such image: sha256:gone' >&2; exit 1 ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			images, err := (Runtime{Name: cli}).ImagesLabeled(t.Context(), "coop.checkout")
			if tc.detail != "" {
				if err == nil || images != nil || !strings.Contains(err.Error(), tc.detail) {
					t.Fatalf("images = %+v, %v; want the failure and no listing", images, err)
				}
				return
			}
			if err != nil || len(images) != tc.want || tc.want == 1 && (images[0].ID != "sha256:live" || images[0].Value != "/repo") {
				t.Fatalf("images = %+v, %v; want %d", images, err, tc.want)
			}
		})
	}
}

func TestRemoveByLabelPreservesRuntimeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, failure, command, detail string
	}{
		{name: "query", failure: "ps", command: "ps -q -a --filter label=coop.fork=perf", detail: "daemon query broke"},
		{name: "remove", failure: "rm", command: "rm -f box-perf", detail: "container remove broke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runtimeCLI := filepath.Join(dir, "runtime")
			if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
if [ "$1" = ps ]; then
	if [ "$COOP_TEST_FAILURE" = ps ]; then echo 'daemon query broke' >&2; exit 42; fi
	echo box-perf
fi
if [ "$1" = rm ] && [ "$COOP_TEST_FAILURE" = rm ]; then
	echo 'container remove broke' >&2
	exit 43
fi
`), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_TEST_FAILURE", tc.failure)
			_, err := (Runtime{Name: runtimeCLI}).RemoveByLabel(context.Background(), "coop.fork", "perf")
			if err == nil || !strings.Contains(err.Error(), "run: "+runtimeCLI+" "+tc.command) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("RemoveByLabel diagnostic = %v, want command %q and stderr %q", err, tc.command, tc.detail)
			}
		})
	}
}

// "exit status 1" tells nobody what to fix. These calls keep what the client said, and name the
// deadline when that is what ended them.
func TestRuntimeCallsKeepTheClientsOwnWords(t *testing.T) {
	dir := t.TempDir()
	status := `{"paths":{"appRoot":"/store","installRoot":"/usr/local"},"server":{"version":"1.8.0","commit":"x"}}`
	owned := `[{"id":"owned","configuration":{"labels":{"k":"v"}}}]`
	script := "#!/bin/sh\ncase \"$*\" in\n'system status '*) echo '" + status + "' ;;\n'network list '*) echo '" + owned + "' ;;\n" +
		"*) [ -z \"$COOP_TEST_HANG\" ] || exec sleep 10; echo 'XPC connection broke' >&2; exit 1 ;;\nesac\n"
	for _, name := range []string{"docker", "container"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	docker := Runtime{Name: filepath.Join(dir, "docker")}
	apple, err := (Runtime{Name: filepath.Join(dir, "container"), appleReady: true}).FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{"k": "v"}
	for name, call := range map[string]func(context.Context) error{
		"running box": func(ctx context.Context) error { _, err := docker.AgentContainerByLabel(ctx, "k", "v"); return err },
		"images":      func(ctx context.Context) error { _, err := apple.LocalImageTags(ctx); return err },
		"volumes":     func(ctx context.Context) error { _, err := apple.AppleResources(ctx, "volume", true, nil); return err },
		"network rm": func(ctx context.Context) error {
			_, err := apple.RemoveAppleResources(ctx, "network", owner)
			return err
		},
		"volume":       func(ctx context.Context) error { return apple.CreateAppleVolume(ctx, "data") },
		"resource use": func(ctx context.Context) error { _, err := apple.ContainersUse(ctx, []string{"one"}); return err },
	} {
		if err := call(t.Context()); err == nil || !strings.Contains(err.Error(), "XPC connection broke") {
			t.Errorf("%s = %v, want the client's own words", name, err)
		}
	}
	if _, _, err := docker.BuildPlatform(); err == nil || !strings.Contains(err.Error(), "XPC connection broke") {
		t.Errorf("BuildPlatform = %v, want the client's own words", err)
	}
	t.Setenv("COOP_TEST_HANG", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := docker.AgentContainerByLabel(ctx, "k", "v"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a hung client = %v, want the deadline", err)
	}
}

// A Ctrl-C that came before the client started must not start it: a `docker run` sent and killed at
// once can leave its container behind.
func TestRunContextStartsNothingOnceCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := exec.Command("true")
	if code, err := runForegroundCommand(ctx, cmd); code != -1 || !errors.Is(err, context.Canceled) || cmd.Process != nil {
		t.Errorf("run = %d, %v, process %v; want a cancellation and no process", code, err, cmd.Process)
	}
}

// Two live Responder turns rotated onto a healthy credential, then stopped
// before launching it because Docker's --rm teardown and Coop's explicit reap
// overlapped. "Removal already in progress" is ambiguous until a fresh owned
// query proves the selected container has actually disappeared.
func TestRemoveByLabelWaitsForAnAlreadyRemovingContainer(t *testing.T) {
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	state := filepath.Join(dir, "state")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
if [ "$1" = ps ]; then
	state=$(cat "$COOP_TEST_REMOVE_STATE" 2>/dev/null || true)
	if [ "$state" != gone ]; then echo box-perf; fi
	if [ "$state" = removing ]; then echo gone > "$COOP_TEST_REMOVE_STATE"; fi
	exit 0
fi
if [ "$1" = rm ]; then
	echo removing > "$COOP_TEST_REMOVE_STATE"
	echo 'Error response from daemon: removal of container box-perf is already in progress' >&2
	exit 1
fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_REMOVE_STATE", state)
	removed, err := (Runtime{Name: runtimeCLI}).RemoveByLabel(
		context.Background(), "coop.run", "session-turn",
	)
	if err != nil || removed != 1 {
		t.Fatalf("in-progress removal = %d, %v; want one proven-absent container", removed, err)
	}
}

// A --rm container that exits between the listing and the remove makes the remove fail with nothing
// left to remove, which stopped the containers after it from being removed at all. Only a listing
// that worked and no longer shows it proves that; a frozen daemon's client hides its reason, so
// there an ordinary refusal and a removal under way look the same.
func TestRemoveByLabelsPassesAContainerThatIsAlreadyGone(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, after string // after is what a listing prints once a's remove failed
		frozen      bool
		removed     int
		detail      string
	}{
		{name: "gone", after: "echo " + b, removed: 2},
		{name: "gone from a frozen daemon", after: "echo " + b, frozen: true, removed: 2},
		{name: "still listed", after: "echo " + a + " " + b, detail: "No such container"},
		{name: "the listing failed", after: "echo 'daemon query broke' >&2; exit 42", detail: "daemon query broke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOCKER_CONTEXT", "")
			t.Setenv("DOCKER_HOST", composeFixtureDaemon(t))
			dir := t.TempDir()
			docker, tried := filepath.Join(dir, "docker"), filepath.Join(dir, "tried")
			script := "#!/bin/sh\ncase \"$*\" in\n" +
				"*'ps -q -a '*) if [ -e '" + tried + "' ]; then " + tc.after + "; else echo " + a + " " + b + "; fi ;;\n" +
				"*'rm -f " + a + "') : > '" + tried + "'; echo 'Error response from daemon: No such container: " + a + "' >&2; exit 1 ;;\n" +
				"*'rm -f " + b + "') ;;\n*) exit 99 ;;\nesac\n"
			if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			rt := Runtime{Name: docker}
			if tc.frozen {
				var err error
				if rt, err = rt.FreezeCompose(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			removed, err := rt.RemoveByLabels(t.Context(), map[string]string{"coop.fork": "perf"})
			if removed != tc.removed || (err == nil) != (tc.detail == "") || err != nil && !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("RemoveByLabels = %d, %v; want %d and %q", removed, err, tc.removed, tc.detail)
			}
		})
	}
}

// A box started with --rm is reaped by the runtime itself, so coop's explicit `rm -f` routinely
// loses that race and exits non-zero with "No such container" — reporting a teardown that fully
// succeeded as a failure to fork stop, supervisor cleanup and the ACP reaper. Only an exact-id
// query that SUCCEEDED and came back empty proves the container is gone; a broken daemon must
// never read as absence.
func TestRemoveContainerContextTreatsAProvenLostRaceAsSuccess(t *testing.T) {
	id := strings.Repeat("ab", 32) // a complete 64-hex immutable id
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{name: "provably gone", query: "exit 0"},
		{
			name:  "query itself failed",
			query: "echo 'daemon query broke' >&2; exit 42",
			want:  []string{"No such container", "daemon query broke"},
		},
		{name: "still listed", query: "echo " + id + "; exit 0", want: []string{"No such container"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// Named `docker` so the executable-name dialect check opts this fake into the re-check.
			runtimeCLI := filepath.Join(dir, "docker")
			events := filepath.Join(dir, "events")
			if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = rm ]; then
	echo "Error response from daemon: No such container: $3" >&2
	exit 1
fi
if [ "$1" = ps ]; then
	eval "$COOP_TEST_QUERY"
fi
`), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_TEST_EVENTS", events)
			t.Setenv("COOP_TEST_QUERY", tc.query)

			err := (Runtime{Name: runtimeCLI}).RemoveContainerContext(context.Background(), id)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("a lost race against --rm = %v, want nil: the container is provably gone", err)
				}
			} else {
				if err == nil {
					t.Fatalf("removal error was swallowed; only an empty successful query proves absence")
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %v does not carry %q", err, want)
					}
				}
			}
			// The re-check must filter on the COMPLETE id, so it can never match another container.
			calls, readErr := os.ReadFile(events)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.Contains(string(calls), "ps -q -a --filter id="+id) {
				t.Errorf("runtime calls = %q, want an exact-id re-check after the failed remove", calls)
			}
		})
	}
}

// The re-check is gated: it runs only for a Docker dialect AND a complete immutable id. An
// abbreviated id or a container NAME could match a different container through `--filter id=`, and
// an unknown runtime has no verified `ps --filter` dialect at all — neither may be re-checked, so
// both keep failing loudly.
func TestRemoveContainerContextDoesNotRecheckAnUnprovableTarget(t *testing.T) {
	full := strings.Repeat("ab", 32)
	for _, tc := range []struct{ name, cli, id string }{
		{name: "container name", cli: "docker", id: "coop-box-perf"},
		{name: "abbreviated id", cli: "docker", id: full[:12]},
		{name: "unknown runtime dialect", cli: "runtime-wrapper", id: full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runtimeCLI := filepath.Join(dir, tc.cli)
			events := filepath.Join(dir, "events")
			if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = rm ]; then
	echo "Error response from daemon: No such container: $3" >&2
	exit 1
fi
`), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_TEST_EVENTS", events)

			if err := (Runtime{Name: runtimeCLI}).RemoveContainerContext(context.Background(), tc.id); err == nil {
				t.Fatalf("%s: a target coop cannot prove absent must keep reporting the failure", tc.name)
			}
			calls, readErr := os.ReadFile(events)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(calls), "ps ") {
				t.Errorf("runtime calls = %q, want no re-check for an unprovable target", calls)
			}
		})
	}
}

func TestForegroundClientCancellationKeepsControllerAlive(t *testing.T) {
	const roleEnv = "COOP_TEST_FOREGROUND_ROLE"
	const modeEnv = "COOP_TEST_FOREGROUND_MODE"
	const testArg = "-test.run=^TestForegroundClientCancellationKeepsControllerAlive$"
	mode := os.Getenv(modeEnv)
	switch os.Getenv(roleEnv) {
	case "client":
		signal.Reset(syscall.SIGTERM)
		if mode == "ignore-term" {
			signal.Ignore(syscall.SIGTERM)
		}
		ready := os.NewFile(3, "foreground-ready")
		if _, err := fmt.Fprintf(ready, "%d %d\n", os.Getpid(), syscall.Getpgrp()); err != nil {
			t.Fatal(err)
		}
		_ = ready.Close()
		for {
			time.Sleep(time.Hour)
		}
	case "controller":
		if syscall.Getpgrp() != os.Getpid() {
			t.Fatal("controller not isolated in own process group")
		}
		signal.Reset(syscall.SIGTERM)
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		defer writer.Close()
		ctx, cancel := context.WithTimeout(context.Background(), killGrace+leaderReapTimeout+4*time.Second)
		defer cancel()
		cmd := exec.Command(os.Args[0], testArg, "-test.timeout=15s")
		cmd.Env = append(os.Environ(), roleEnv+"=client")
		cmd.ExtraFiles = []*os.File{writer}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		type readyResult struct {
			pid, group int
			err        error
		}
		ready := make(chan readyResult, 1)
		go func() {
			var value readyResult
			_, value.err = fmt.Fscan(reader, &value.pid, &value.group)
			ready <- value
			cancel()
		}()
		started := time.Now()
		code, runErr := runForegroundCommand(ctx, cmd)
		_ = writer.Close()
		_ = reader.Close()
		value := <-ready
		if value.err != nil {
			t.Fatalf("client readiness: %v", value.err)
		}
		if value.pid <= 1 || value.group != os.Getpid() {
			t.Fatalf("client pid/group=%d/%d controller=%d", value.pid, value.group, os.Getpid())
		}
		if code != -1 || !errors.Is(runErr, context.Canceled) || runErr.Error() != context.Canceled.Error() {
			t.Fatalf("cancellation=%d %v", code, runErr)
		}
		if cmd.ProcessState == nil {
			t.Fatal("returned without reaped process state")
		}
		status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
		wantSignal := syscall.SIGTERM
		if mode == "ignore-term" {
			wantSignal = syscall.SIGKILL
			if time.Since(started) < killGrace {
				t.Fatal("TERM-resistant client lost grace period")
			}
		}
		if !ok || !status.Signaled() || status.Signal() != wantSignal {
			t.Fatalf("status=%v want signal %v", status, wantSignal)
		}
		if _, err := syscall.Wait4(value.pid, nil, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
			t.Fatalf("client not already reaped: %v", err)
		}
		if syscall.Getpgrp() != os.Getpid() {
			t.Fatal("controller group changed")
		}
		fmt.Println("FOREGROUND_CONTROLLER_SURVIVED")
		return
	}
	for _, mode := range []string{"term", "ignore-term"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), killGrace+leaderReapTimeout+8*time.Second)
			defer cancel()
			cmd := contextCommand(ctx, os.Args[0], testArg, "-test.timeout=15s")
			cmd.Env = append(os.Environ(), roleEnv+"=controller", modeEnv+"="+mode)
			defer func() {
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}()
			output, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(output), "FOREGROUND_CONTROLLER_SURVIVED") {
				t.Fatalf("isolated %s controller: %v\n%s", mode, err, output)
			}
		})
	}
}

// Per-turn cleanup must remove image-declared or explicit anonymous volumes while keeping
// named database volumes, which final workspace discard owns separately.
func TestOwnedContainerCleanupRemovesAnonymousVolumes(t *testing.T) {
	runtimeCLI := filepath.Join(t.TempDir(), "runtime")
	events := filepath.Join(t.TempDir(), "events")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(events) + "\nif [ \"$1\" = ps ]; then echo owned-sidecar; fi\n"
	if err := os.WriteFile(runtimeCLI, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := (Runtime{Name: runtimeCLI}).RemoveByLabelsWithAnonymousVolumes(context.Background(), map[string]string{"com.docker.compose.project": "private-job"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "rm -f --volumes owned-sidecar") || strings.Contains(string(data), "volume rm") {
		t.Fatalf("cleanup did not preserve named data while removing anonymous data: %s", data)
	}
}

// The filtered launch reports Docker failures in its own words, without the client's output. With
// DOCKER_CONTEXT or DOCKER_HOST set they name it; a manual re-test found only the open path did.
func TestFilteredDockerErrorsNameTheDockerSelection(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	if got := (dockerFailure{}).Error(); got != "Docker operation failed; outcome unknown" {
		t.Errorf("plain failure = %q", got)
	}
	t.Setenv("DOCKER_CONTEXT", "nope")
	want := `Docker operation failed; outcome unknown (DOCKER_CONTEXT="nope" is set: it may name a Docker that is not running or does not exist)`
	if got := (dockerFailure{}).Error(); got != want {
		t.Errorf("failure with a context set = %q, want %q", got, want)
	}
}

func TestDetectLeavesTimeForAppleWhileDockerStarts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for name, script := range map[string]string{
		"docker":    "exec /bin/sleep 10",
		"container": `echo '{"status":"running","client":{"version":"1.7.1"},"server":{"version":"1.7.1"},"host":{"architecture":"arm64"}}'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got, err := DetectContext(ctx, "")
	if err != nil || !got.IsApple() || ctx.Err() != nil || (goruntime.GOOS == "darwin" && !got.SupportsFilteredNetwork()) {
		t.Fatalf("detection: %v, %v, deadline %v", got, err, ctx.Err())
	}
	if rt, err := Detect("docker"); err != nil || !rt.IsDocker() {
		t.Fatalf("override: %v, %v", rt, err)
	}
}

// With both runtimes installed, detection asks Docker whether it is up. The command's own check right
// after does not ask again; one made later does, and says when Docker has stopped since.
func TestDetectionAnswersTheFirstDaemonCheck(t *testing.T) {
	dir := t.TempDir()
	log, down := filepath.Join(dir, "runs.log"), filepath.Join(dir, "down")
	for name, script := range map[string]string{
		"docker":    fmt.Sprintf("echo \"$1\" >> %q\n[ ! -e %q ]", log, down),
		"container": "exit 1",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	rt, err := Detect("")
	if err != nil || rt.Name != "docker" {
		t.Fatal(rt, err)
	}
	if err := rt.EnsureDaemon(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(log); err != nil || string(data) != "info\n" {
		t.Fatalf("docker ran %q, %v; want one info", data, err)
	}
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rt.answered = rt.answered.Add(-answeredFor)
	if err := rt.EnsureDaemon(); !errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("a later check of a stopped Docker = %v", err)
	}
	// A runtime the person named is not probed by detection, so its first check asks.
	named, err := Detect("docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := named.EnsureDaemon(); !errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("a named, stopped Docker = %v", err)
	}
}

func TestLaunchMachine(t *testing.T) {
	for _, tc := range []struct {
		line string
		want Machine
	}{
		{"small 1 1073741824", Machine{ID: "small", CPUs: 1, Memory: 1 << 30}},
		{"partial x 1073741824", Machine{ID: "partial", Memory: 1 << 30}},
		{"partial 12 -1", Machine{ID: "partial", CPUs: 12}},
		{"huge 18446744073709551615 18446744073709551615", Machine{ID: "huge"}},
		{"id-only", Machine{ID: "id-only"}},
		{"no value", Machine{}},
		{"", Machine{}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			docker := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\ncase \"$*\" in\n'info --format {{.ID}} {{.NCPU}} {{.MemTotal}}') echo '" + tc.line + "' ;;\ninfo) exit 0 ;;\n*) exit 99 ;;\nesac\n"
			if err := os.WriteFile(docker, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			got, err := (Runtime{Name: docker}).LaunchMachine(t.Context())
			if err != nil || got != tc.want {
				t.Fatalf("launch probe = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
