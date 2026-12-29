// Package runtime locates and drives the container runtime — Docker or Apple's
// container — behind a small surface the rest of the tool talks to.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
)

// killGrace is how long a canceled RunInterruptible waits after SIGTERM for the box to exit
// before escalating to SIGKILL — matches `coop fork stop`'s grace.
const killGrace = 3 * time.Second

// leaderReapTimeout bounds cancellation even if the runtime leader cannot be reaped after KILL.
const leaderReapTimeout = time.Second

// Runtime is a resolved container CLI (e.g. "docker").
type Runtime struct {
	appleReady, appleStopped       bool
	appleRefusal                   string // why the status command of an Apple Container failed without a status
	appleUnsupported               string // why a running Apple Container cannot do what needs a supported one (AppleUnsupported)
	Name                           string
	composeEndpoint, composeDaemon string    // frozen local Docker target for one service operation
	composeVersion                 string    // that daemon's engine version, as it reported it
	approvedBuild                  bool      // ForApprovedBuild: a project build no person started
	helperDocker                   *Docker   // a helper and its volume on the admitted daemon
	answered                       time.Time // when DetectContext's own probe found the daemon up
}

// answeredFor is how long the daemon that answered detection counts as up without a second probe:
// long enough for the command's first check, which follows at once, and no later one.
const answeredFor = 2 * time.Second

type runtimeKind int

const (
	runtimeUnknown runtimeKind = iota
	runtimeDocker
	runtimeAppleContainer
)

// fakeRuntimes lets a test drive a scripted stand-in for the runtime. It is true only inside a Go
// test binary and in a coop built with the fakeruntime tag, which the scripted suites build and no
// release does. No environment value or flag reaches it, so a person cannot point the released
// binary at an arbitrary program.
var fakeRuntimes = fakeRuntimeBuild || testing.Testing()

// daemonProbeTimeout bounds every "is this runtime actually usable?" question. A wedged daemon is
// a broken machine, not a reason for coop to hang: the probe is how detection and every launch
// preflight tell "installed" apart from "working", so it must always come back.
var daemonProbeTimeout = 10 * time.Second

// Detect picks the runtime: an explicit override wins; otherwise Docker when it can serve the run,
// and Apple's container only when Docker cannot.
//
// Docker first, because every Coop feature is qualified on it — restricted filesystems, filtered
// networking, Compose services, the resource and privilege caps. Selecting the narrower runtime
// just because it sorted earlier handed those launches a refusal on a machine that had Docker
// installed all along. The daemon is probed ONLY to choose between two installed runtimes: with
// Docker alone, a stopped daemon must still select Docker so the person is told to start it
// instead of being told they have no runtime.
func Detect(override string) (Runtime, error) {
	return DetectContext(context.Background(), override)
}

// DetectContext applies a caller's deadline to runtime probes during a bounded operation.
func DetectContext(ctx context.Context, override string) (Runtime, error) {
	if err := ctx.Err(); err != nil {
		return Runtime{}, err
	}
	if override != "" {
		// Refused by name before the PATH and --version checks: podman and other Docker look-alikes
		// pass both, and Coop would then drive them with Docker's flags.
		if !isKnownRuntime(override) && !fakeRuntimes {
			return Runtime{}, fmt.Errorf("COOP_RUNTIME=%q is not a runtime co:op supports: choose docker or container, or unset COOP_RUNTIME to auto-detect", override)
		}
		// Validate the COOP_RUNTIME override here, not later with a misleading "image not built":
		// it must resolve on PATH, and an UNRECOGNIZED override (a typo'd path, /bin/false) must
		// also answer `--version`, so a non-runtime fails clearly. A known runtime (docker or
		// container) is trusted on PATH alone, matching the auto-detect path below. Only a known
		// one is worth installing: any other missing name is most likely a typo.
		if _, err := exec.LookPath(override); err != nil {
			if !isKnownRuntime(override) {
				return Runtime{}, fmt.Errorf("runtime %q not found (from COOP_RUNTIME) — choose docker or container, or unset COOP_RUNTIME to auto-detect", override)
			}
			return Runtime{}, fmt.Errorf("runtime %q not found (from COOP_RUNTIME) — install it, or unset COOP_RUNTIME to auto-detect", override)
		}
		if !isKnownRuntime(override) {
			if err := contextCommand(ctx, override, "--version").Run(); err != nil {
				if ctx.Err() != nil {
					return Runtime{}, ctx.Err()
				}
				return Runtime{}, fmt.Errorf("COOP_RUNTIME=%q isn't a usable container runtime (it didn't answer --version) — set docker or container", override)
			}
		}
		rt := detectApple(ctx, override)
		return rt, ctx.Err()
	}
	_, dockerErr := exec.LookPath("docker")
	_, appleErr := exec.LookPath("container")
	if dockerErr == nil {
		docker := Runtime{Name: "docker"}
		if appleErr != nil {
			return docker, nil
		}
		// A Docker daemon that is still starting must leave time for the
		// installed Apple runtime, even on a short desktop status read.
		budget := 2 * time.Second
		if until, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(until)/2)
		}
		probe, cancel := context.WithTimeout(ctx, budget)
		err := docker.EnsureDaemonContext(probe)
		cancel()
		if err == nil {
			docker.answered = time.Now()
			return docker, nil
		}
	}
	if appleErr == nil {
		if err := ctx.Err(); err != nil {
			return Runtime{}, err
		}
		rt := detectApple(ctx, "container")
		return rt, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return Runtime{}, err
	}
	return Runtime{}, errors.New("no container runtime found — install Docker or Apple 'container' (macOS 26)")
}

// PodmanBehindDocker reports whether the docker command is Podman's, or is Docker's own client
// talking to Podman's Docker API. Coop drives it with Docker's flags and is not tested on it. The
// name the command prints can follow the file it was started as, so the engine is what decides.
func (r Runtime) PodmanBehindDocker(ctx context.Context) bool {
	if r.kind() != runtimeDocker {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	for _, arg := range []string{"--version", "version"} {
		// version exits non-zero when no engine answers, and still prints what the client is.
		out, _ := contextCommand(ctx, r.Name, arg).CombinedOutput()
		if podmanVersion.Match(out) {
			return true
		}
	}
	return false
}

// podmanVersion matches "podman version 5.2.1", the "Podman Engine" of a version listing and the
// podman-docker package's "Emulate Docker CLI using podman". A Docker context named podman is none.
var podmanVersion = regexp.MustCompile(`(?im)^podman version |\bpodman engine\b|\bdocker cli using podman\b`)

// isKnownRuntime reports whether name is one of the container runtimes coop drives, by its base
// name (so an absolute path like /usr/bin/docker still counts).
func isKnownRuntime(name string) bool {
	return runtimeKindOf(name) != runtimeUnknown
}

func runtimeKindOf(name string) runtimeKind {
	switch filepath.Base(name) {
	case "docker":
		return runtimeDocker
	case "container":
		return runtimeAppleContainer
	}
	return runtimeUnknown
}

func (r Runtime) kind() runtimeKind {
	return runtimeKindOf(r.Name)
}

// ErrDaemonUnavailable is a container runtime that is installed but not answering. Every command
// that needs one says the same thing about it, so they share this marker rather than each
// matching on message text.
var ErrDaemonUnavailable = errors.New("Docker is unavailable")

// Two ways a daemon is unavailable that starting Docker does not fix, each an ErrDaemonUnavailable
// too: Docker refuses this user its socket, as on Linux outside the docker group, or it took the
// probe's whole time without an answer.
var (
	ErrDaemonDenied = fmt.Errorf("%w to this user", ErrDaemonUnavailable)
	ErrDaemonSlow   = fmt.Errorf("%w: it did not answer in time", ErrDaemonUnavailable)
)

// ErrAppleStatus is an Apple Container whose status command failed without giving a status, as a
// release too old for coop does.
var ErrAppleStatus = errors.New("the Apple Container status command failed")

// EnsureDaemon verifies the daemon is reachable. Only Docker exposes a daemon we
// probe up front; Apple's container is checked lazily by its commands.
func (r Runtime) EnsureDaemon() error {
	return r.EnsureDaemonContext(context.Background())
}

// EnsureDaemonContext bounds the daemon probe by both its own limit and the caller's deadline.
func (r Runtime) EnsureDaemonContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.appleRefusal != "" {
		return fmt.Errorf("%w (%s) — use a 1.x release from 1.7.1, start it with 'container system start' and retry", ErrAppleStatus, r.appleRefusal)
	}
	if r.appleStopped {
		return errors.New("start Apple Container with 'container system start'")
	}
	if r.kind() != runtimeDocker || !r.answered.IsZero() && time.Since(r.answered) < answeredFor {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	if out, err := contextCommand(probeCtx, r.Name, "info").CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return daemonDown(probeCtx, clientDenied(out))
	}
	return ctx.Err()
}

// daemonDown is what a daemon probe says of a Docker that is installed but not answering, given
// the context that bounded the probe and whether Docker refused this user. A DOCKER_HOST or DOCKER_CONTEXT that names the wrong daemon
// makes a running Docker look stopped, so a set one is named as the likely cause rather than sending
// the reader to restart Docker.
func daemonDown(probe context.Context, denied bool) error {
	if denied {
		return fmt.Errorf("%w — add yourself to the docker group (`sudo usermod -aG docker $USER` on Linux), sign out and in again, and retry", ErrDaemonDenied)
	}
	if selection := DaemonSelection(); selection != "" {
		return fmt.Errorf("%w — %s may point at a Docker that is not running; fix or unset it, or start that Docker, and retry", ErrDaemonUnavailable, selection)
	}
	if probe.Err() != nil {
		return fmt.Errorf("%w — retry once it has started, or restart it if it hangs", ErrDaemonSlow)
	}
	return fmt.Errorf("%w — start it (Docker Desktop, or `systemctl start docker` on Linux) and retry", ErrDaemonUnavailable)
}

// clientDenied reports whether a failed client's output says that Docker's socket refuses this user:
// "... the Docker daemon socket at" up to Docker 28, "... the docker API at" since.
func clientDenied(output []byte) bool {
	return bytes.Contains(bytes.ToLower(output), []byte("permission denied while trying to connect to the docker"))
}

// daemonSelectionNote is the same hint for the filtered launch's own Docker errors, which carry
// none of the client's output: with DOCKER_HOST or DOCKER_CONTEXT set, a wrong value is the likely
// cause, and these messages named nothing a person could fix. Empty when neither is set.
func daemonSelectionNote() string {
	if selection := DaemonSelection(); selection != "" {
		return " (" + selection + " is set: it may name a Docker that is not running or does not exist)"
	}
	return ""
}

// DaemonSelection names the environment variables that point Docker away from its default daemon,
// as NAME="value" joined by " and ", or "" when neither DOCKER_HOST nor DOCKER_CONTEXT is set.
func DaemonSelection() string {
	var set []string
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT"} {
		if value := os.Getenv(key); value != "" {
			set = append(set, key+"="+strconv.Quote(value))
		}
	}
	return strings.Join(set, " and ")
}

// DaemonID is the daemon probe that also says which daemon answered. The ID names the daemon
// itself: every context or socket path that reaches one daemon gets the same ID, and a socket path
// another daemon takes over gets that daemon's, so it proves which daemon a listing came from where
// an endpoint cannot. It is "" for a runtime with no daemon to probe (Apple's container), or for a
// daemon that is up and gives no ID.
func (r Runtime) DaemonID(ctx context.Context) (string, error) {
	m, err := r.daemonInfo(ctx, false)
	return m.ID, err
}

// LaunchMachine asks for the selected daemon's capacity in the same
// probe that identifies it for cleanup. A bound Docker client's own
// inventory takes precedence over this CLI observation.
func (r Runtime) LaunchMachine(ctx context.Context) (Machine, error) {
	return r.daemonInfo(ctx, true)
}

func (r Runtime) daemonInfo(ctx context.Context, capacity bool) (Machine, error) {
	if err := ctx.Err(); err != nil {
		return Machine{}, err
	}
	if r.kind() != runtimeDocker {
		return Machine{}, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	format := "{{.ID}}"
	if capacity {
		format += " {{.NCPU}} {{.MemTotal}}"
	}
	out, err := contextCommand(probeCtx, r.Name, "info", "--format", format).Output()
	if err != nil {
		if ctx.Err() != nil {
			return Machine{}, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			out = exit.Stderr
		}
		return Machine{}, daemonDown(probeCtx, clientDenied(out))
	}
	id := strings.TrimSpace(string(out))
	if capacity {
		if fields := strings.Split(id, " "); len(fields) == 3 && dockerToken(fields[0], 128) {
			m := Machine{ID: fields[0]}
			if n, err := strconv.ParseUint(fields[1], 10, 31); err == nil {
				m.CPUs = int(n)
			}
			if n, err := strconv.ParseUint(fields[2], 10, 63); err == nil {
				m.Memory = int64(n)
			}
			return m, ctx.Err()
		}
	}
	if dockerToken(id, 128) {
		return Machine{ID: id}, ctx.Err()
	}
	// A CLI may format the info of a daemon it cannot reach as a blank line and exit 0, so without an
	// ID the plain probe decides whether the daemon is up.
	return Machine{}, r.EnsureDaemonContext(ctx)
}

// IsDocker reports whether this runtime is Docker's own CLI, named or given as a path such as
// /usr/local/bin/docker. Features built on Docker's API (kernel file protection, deferred service
// shadows) ask this rather than comparing Name, which holds whatever COOP_RUNTIME said.
func (r Runtime) IsDocker() bool {
	return r.kind() == runtimeDocker
}

// IsApple reports whether the selected binary is Apple Container, including an absolute path.
func (r Runtime) IsApple() bool { return r.kind() == runtimeAppleContainer }

// AppleReady reports that the running API and CLI support the launch contract.
func (r Runtime) AppleReady() bool { return r.IsApple() && r.appleReady }

// SupportsFilteredNetwork reports whether this runtime can enforce a policy.
// Apple enforces rules inside each VM. Docker uses a qualified gateway.
func (r Runtime) SupportsFilteredNetwork() bool {
	return r.kind() == runtimeDocker || r.AppleReady()
}

// SupportsCompose covers Coop project services. Apple executes the validated
// plan with native operations. Docker delegates it to the Compose plugin.
func (r Runtime) SupportsCompose() bool {
	return r.kind() != runtimeAppleContainer || r.AppleReady()
}

// SupportsInit reports whether the runtime's run command has Docker's --init contract: install a
// PID 1 that forwards signals and reaps orphaned descendants.
func (r Runtime) SupportsInit() bool {
	return r.kind() == runtimeDocker || r.AppleReady()
}

// SupportsRunLimits reports whether the runtime accepts Coop's Docker resource and privilege flags.
func (r Runtime) SupportsRunLimits() bool {
	return r.kind() == runtimeDocker
}

// SupportsRestrictedFilesystem reports whether a box with a read-only root and owned tmpfs scratch,
// the shape of the native quota helper, is qualified on this runtime. Docker documents both
// primitives and is the one proven live; Apple's container CLI takes different flags — inferred
// parity is not qualification.
func (r Runtime) SupportsRestrictedFilesystem() bool {
	return r.kind() == runtimeDocker
}

// Architecture names a machine the way image platforms do: Docker reports uname's aarch64 and
// x86_64, a platform says arm64 and amd64.
func Architecture(machine string) string {
	switch machine {
	case "aarch64":
		return "arm64"
	case "x86_64":
		return "amd64"
	}
	return machine
}

// BuildPlatform is the platform this runtime builds Coop's base image for ("linux/arm64"), and the
// build flags that hold a build there. Apple's container builds for this Mac. Docker — or a
// docker-compatible CLI selected through COOP_RUNTIME — answers for its daemon, which need not
// share this host's architecture, and the flag keeps DOCKER_DEFAULT_PLATFORM from building another.
func (r Runtime) BuildPlatform() (platform string, flags []string, err error) {
	if r.kind() == runtimeAppleContainer {
		return "linux/" + goruntime.GOARCH, nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := contextCommand(ctx, r.Name, "info", "--format", "{{.OSType}}/{{.Architecture}}").Output()
	if err != nil {
		return "", nil, fmt.Errorf("%s did not say which platform it builds for: %w", filepath.Base(r.Name), clientError(ctx, err))
	}
	system, machine, ok := strings.Cut(strings.TrimSpace(string(out)), "/")
	if !ok || system == "" || machine == "" || strings.ContainsAny(machine, "/ \n") {
		return "", nil, fmt.Errorf("%s did not say which platform it builds for", filepath.Base(r.Name))
	}
	platform = system + "/" + Architecture(machine)
	return platform, []string{"--platform", platform}, nil
}

// Apple replaces its shared builder when color settings differ, aborting other
// builds. Use the same builder defaults in the desktop app and the terminal.
func (r Runtime) commandEnv(args []string) []string {
	if len(args) == 0 || args[0] != "build" || !r.IsApple() {
		return nil // inherit the caller's environment
	}
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "NO_COLOR=") || strings.HasPrefix(entry, "BUILDKIT_COLORS=")
	})
}

// Run executes the runtime with the given stdio and returns its exit code. A
// non-zero exit code comes back with a nil error (the command ran to
// completion); err is non-nil only when the process could not be started.
// A nil stream is treated as /dev/null by os/exec.
func (r Runtime) Run(stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	args = withSELinuxLabel(r.selinuxFor(args), args)
	cmd := exec.Command(r.Name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Env = r.commandEnv(args)
	return exitCode(r.Name, cmd.Run())
}

// RunContext is Run that a canceled ctx ends: TERM to the runtime client, then KILL. The client
// stays in coop's process group, so a terminal Ctrl-C still reaches it directly, and a SIGTERM sent
// to coop alone still stops it — either way the caller returns and its deferred cleanup runs.
func (r Runtime) RunContext(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	args = withSELinuxLabel(r.selinuxFor(args), args)
	cmd := exec.Command(r.Name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Env = r.commandEnv(args)
	return runForegroundCommand(ctx, cmd)
}

// runForegroundCommand runs a client that shares coop's controlling terminal, in coop's OWN
// process group. It must not get a group of its own: a background process group is SUSPENDED the
// moment it configures or reads the terminal (SIGTTOU/SIGTTIN), so an interactive box would hang
// before the daemon was ever told to start it. Cancellation therefore signals this exact process
// — the caller owns its containers by ID and removes them itself.
func runForegroundCommand(ctx context.Context, cmd *exec.Cmd) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err // a stop that came first must not start a container only to end it
	}
	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("%s: %w", cmd.Path, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		cleanupErr := killProcess(cmd.Process, done)
		return -1, errors.Join(ctx.Err(), cleanupErr)
	case err := <-done:
		return exitCode(cmd.Path, err)
	}
}

// killProcess ends one client: TERM, then KILL after the same grace a group gets. It never signals
// a group, because this process shares coop's own.
func killProcess(process *os.Process, done <-chan error) error {
	if process == nil {
		return nil
	}
	_ = process.Signal(syscall.SIGTERM)
	if waitLeaderDone(done, killGrace) {
		return nil
	}
	_ = process.Kill()
	if !waitLeaderDone(done, leaderReapTimeout) {
		return fmt.Errorf("runtime client %d did not reap after SIGKILL", process.Pid)
	}
	return nil
}

// contextCommand makes a context deadline tear down the runtime CLI's whole process group, not
// just its direct process. Runtime wrappers may spawn helpers; leaving one alive would turn a
// bounded cleanup into a process leak. WaitDelay is the final backstop if a killed child wedges.
func contextCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd
}

// clientError is why a client command that ran under ctx failed, for its caller to show: the end of
// ctx, which reads as "signal: killed" otherwise, or the failure with what the client wrote to stderr.
func clientError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return commandOutputError(err, nil)
}

func commandOutputError(err error, output []byte) error {
	if len(output) == 0 {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			output = exitErr.Stderr
		}
	}
	if detail := strings.TrimSpace(string(output)); detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

// RunInterruptible is Run for a cancelable box. The child runs in its OWN process group, so a
// Ctrl-C the terminal delivers to coop's foreground group does NOT reach it — that's what lets
// the loop's first Ctrl-C be a soft stop that finishes the current iteration. Canceling ctx (the
// second Ctrl-C) tears the box down: SIGTERM first — which a runtime forwards to the container so
// `--rm` removes it (a bare SIGKILL would orphan it, see box.assembleArgs) — a short grace, then
// SIGKILL. The signal targets the whole group (-pid) so no runtime helper is left behind.
func (r Runtime) RunInterruptible(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	args = withSELinuxLabel(r.selinuxFor(args), args)
	cmd := exec.Command(r.Name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Env = r.commandEnv(args)
	return runInterruptibleCommand(ctx, cmd)
}

// Helper is a long-lived runtime process whose stdin and stdout the caller owns — a `docker run
// -i` helper container that talks to coop over its own stdio. It runs in its own process group,
// like an interruptible box, so a terminal Ctrl-C reaches coop and not the helper; the owner
// stops it (Close) and is the only thing that does.
type Helper struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	cmd    *exec.Cmd
	done   chan error    // the Wait result, consumed only by Close's teardown
	exited chan struct{} // closed once the process has exited, for anyone watching
}

// StartHelper launches the runtime with args, stderr going to stderr, and returns the running
// helper with its stdio pipes attached. The caller closes stdout after its reader finishes.
func (r Runtime) StartHelper(stderr io.Writer, args ...string) (*Helper, error) {
	var cmd *exec.Cmd
	if d := r.helperDocker; d != nil {
		if d.closed.Load() || !d.launchAllowed || len(args) == 0 || args[0] != "run" {
			return nil, errors.New("invalid bound Docker helper launch")
		}
		args = slices.Insert(slices.Clone(args), 1, "--pull=never")
		cmd = d.helperCommand(context.Background(), withSELinuxLabel(selinuxDaemon(d.info.SecurityOptions), args)...)
	} else {
		cmd = exec.Command(r.Name, withSELinuxLabel(r.selinuxFor(args), args)...)
	}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Wait must not own this reader: it can reap before the caller drains final output.
	stdout, output, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		_ = output.Close()
		return nil, err
	}
	cmd.Stdout = output
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = output.Close()
		return nil, fmt.Errorf("%s: %w", cmd.Path, err)
	}
	_ = output.Close() // only the child's write end may keep the reader from seeing EOF
	h := &Helper{Stdin: stdin, Stdout: stdout, cmd: cmd, done: make(chan error, 1), exited: make(chan struct{})}
	go func() {
		h.done <- cmd.Wait()
		close(h.exited)
	}()
	return h, nil
}

// Exited is closed once the helper process has exited, whatever the cause.
func (h *Helper) Exited() <-chan struct{} { return h.exited }

// Close stops the helper: stdin is closed first — a well-behaved helper exits on EOF — then,
// after the interruptible grace, the process group is torn down like a canceled box. It always
// reaps the process.
func (h *Helper) Close() error {
	_ = h.Stdin.Close()
	timer := time.NewTimer(killGrace)
	defer timer.Stop()
	select {
	case <-h.exited:
		return nil
	case <-timer.C:
	}
	return killGroup(h.cmd.Process.Pid, h.done)
}

// runInterruptibleCommand is RunInterruptible's process-group supervision for an
// already assembled command, shared with the exact-owned Docker adapter.
func runInterruptibleCommand(ctx context.Context, cmd *exec.Cmd) (int, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A canceled caller must not launch anything: killing right after Start still lets the child
	// act (a `compose up` can create containers) before SIGTERM lands.
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("%s: %w", cmd.Path, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		cleanupErr := killGroup(cmd.Process.Pid, done)
		return -1, errors.Join(ctx.Err(), cleanupErr)
	case err := <-done:
		return exitCode(cmd.Path, err)
	}
}

// killGroup tears down the process group led by pid: SIGTERM, a short grace to exit, then SIGKILL
// if it's still alive. It signals the whole group (-pid), falling back to the bare pid, and drains
// done so the child is always reaped (no zombie). Mirrors `coop fork stop`.
func killGroup(pid int, done <-chan error) error {
	signalGroup(pid, syscall.SIGTERM)
	leaderDone := false
	timer := time.NewTimer(killGrace)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if leaderDone && !processidentity.GroupAlive(pid) {
			return nil
		}
		select {
		case <-done:
			leaderDone = true
		case <-ticker.C:
		case <-timer.C:
			signalGroup(pid, syscall.SIGKILL)
			if !leaderDone {
				if !waitLeaderDone(done, leaderReapTimeout) {
					return fmt.Errorf("runtime process group leader %d did not reap after SIGKILL", pid)
				}
			}
			if !processidentity.WaitGroupGone(pid, time.Second) {
				return fmt.Errorf("runtime process group %d survived SIGKILL", pid)
			}
			return nil
		}
	}
}

func waitLeaderDone(done <-chan error, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// signalGroup sends sig to the whole process group led by pid (-pid), falling back to the bare
// pid if the group send fails (e.g. the leader already exited).
func signalGroup(pid int, sig syscall.Signal) {
	if syscall.Kill(-pid, sig) != nil {
		_ = syscall.Kill(pid, sig)
	}
}

// exitCode maps a cmd.Run/Wait error to coop's convention: a clean exit is (0, nil), a non-zero
// exit is (code, nil) — the command ran to completion — and a start/other failure is (-1, err).
func exitCode(name string, err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, fmt.Errorf("%s: %w", name, err)
}

// Silent reports whether an invocation succeeds, discarding its output. Used for
// existence probes like `image inspect` and `network inspect`. A runtime that does not answer
// within silentTimeout is a failed invocation.
func (r Runtime) Silent(args ...string) bool {
	return r.SilentContext(context.Background(), args...)
}

// silentTimeout bounds one Silent call. The calls are existence probes and creates or removals of
// small volumes, so it is a create's minute. A var so a test need not wait this long.
var silentTimeout = DockerCreateTimeout

// SilentContext keeps setup commands inside the launch's cancellation boundary.
func (r Runtime) SilentContext(ctx context.Context, args ...string) bool {
	if d := r.helperDocker; d != nil {
		// The channel's private volume outlives the filtered workload binding.
		// Only its removal is allowed after teardown.
		if len(args) < 3 || args[0] != "volume" || !(args[1] == "rm" || (args[1] == "create" || args[1] == "inspect") && !d.closed.Load() && d.launchAllowed) {
			return false
		}
		ctx, cancel := context.WithTimeout(ctx, dockerControlTimeout)
		defer cancel()
		return d.helperCommand(ctx, args...).Run() == nil
	}
	ctx, cancel := context.WithTimeout(ctx, silentTimeout)
	defer cancel()
	return contextCommand(ctx, r.Name, args...).Run() == nil
}

// ImageID is the id of the image a reference names now, or "" when it cannot be told — a missing
// image or a runtime that does not answer.
func (r Runtime) ImageID(image string) string {
	return r.ImageIDContext(context.Background(), image)
}

// ImageIDContext keeps image inspection inside a caller's overall operation deadline.
func (r Runtime) ImageIDContext(parent context.Context, image string) string {
	if r.appleReady && image != "" && !strings.HasPrefix(image, "-") {
		return r.appleImageID(parent, image)
	}
	if r.kind() == runtimeAppleContainer || image == "" || strings.HasPrefix(image, "-") {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	out, err := contextCommand(ctx, r.Name, "image", "inspect", "--format", "{{.Id}}", image).Output()
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(out))
	if !strings.HasPrefix(id, "sha256:") || strings.ContainsAny(id, " \n") {
		return ""
	}
	return id
}

// ImageTags lists every local tag of one repository, as `repository:tag`. A query
// failure is an error. Cleanup must not read a broken runtime as an empty list.
func (r Runtime) ImageTags(ctx context.Context, repository string) ([]string, error) {
	if repository != "" && r.AppleReady() {
		return r.appleTags(ctx, repository)
	}
	if r.kind() == runtimeAppleContainer || repository == "" || strings.HasPrefix(repository, "-") {
		return nil, nil
	}
	out, err := contextCommand(ctx, r.Name, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repository).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s image ls %s: %w", r.Name, repository, commandOutputError(err, nil))
	}
	var tags []string
	for _, line := range strings.Fields(string(out)) {
		if strings.HasPrefix(line, repository+":") && !strings.HasSuffix(line, ":<none>") {
			tags = append(tags, line)
		}
	}
	return tags, nil
}

// LocalImageTags lists every tag the daemon holds, as `repository:tag`. Unlike ImageTags, Apple
// container is an error: a caller that drops what is not listed must not read "cannot list" as none.
func (r Runtime) LocalImageTags(ctx context.Context) ([]string, error) {
	if r.AppleReady() {
		return r.appleTags(ctx, "")
	}
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("image listing is unsupported by Apple container")
	}
	out, err := contextCommand(ctx, r.Name, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s image ls: %w", r.Name, commandOutputError(err, nil))
	}
	var tags []string
	for _, line := range strings.Fields(string(out)) {
		if !strings.HasSuffix(line, ":<none>") {
			tags = append(tags, line)
		}
	}
	return tags, nil
}

// LocalImageIDs lists the id of every image the daemon holds, untagged ones too, each as sha256: and
// its 64 hex digits. Like LocalImageTags, a runtime that cannot answer is an error, never an empty
// list. So is an id spelled any other way: a caller that looks for an image would find it missing.
func (r Runtime) LocalImageIDs(ctx context.Context) ([]string, error) {
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("image id listing is unsupported by Apple container")
	}
	out, err := contextCommand(ctx, r.Name, "image", "ls", "--all", "--quiet", "--no-trunc").Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s image ls: %w", r.Name, commandOutputError(err, nil))
	}
	ids := strings.Fields(string(out))
	for _, id := range ids {
		if digest, ok := strings.CutPrefix(id, "sha256:"); !ok || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			return nil, fmt.Errorf("%s image ls printed %q, not a full image id", r.Name, id)
		}
	}
	return ids, nil
}

// LabeledImage is one image carrying a label: its ID, its tags and that label's value.
type LabeledImage struct {
	ID    string
	Tags  []string
	Value string
}

// ImagesLabeled lists every image carrying key, with its tags and key's value, in two runtime calls:
// `image ls` cannot print a label. An image deleted between them is left out. A listing it cannot read
// is an error, never an empty list.
func (r Runtime) ImagesLabeled(ctx context.Context, key string) ([]LabeledImage, error) {
	if key != "" && r.AppleReady() {
		return r.appleImages(ctx, key)
	}
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("label inspection is unsupported by Apple container")
	}
	if key == "" || strings.ContainsAny(key, "=\"{}") {
		return nil, errors.New("an image label key is required")
	}
	list := func() ([]string, error) {
		out, err := contextCommand(ctx, r.Name, "image", "ls", "-q", "--no-trunc", "--filter", "label="+key).Output()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("run: %s image ls: %w", r.Name, commandOutputError(err, nil))
		}
		var ids []string
		for _, id := range strings.Fields(string(out)) {
			if !slices.Contains(ids, id) { // an image with several tags is listed once for each
				ids = append(ids, id)
			}
		}
		return ids, nil
	}
	ids, err := list()
	if err != nil {
		return nil, err
	}
	format := `[{{json .Id}},{{json .RepoTags}},{{json (index .Config.Labels "` + key + `")}}]`
	var out []byte
	for attempt := 0; len(ids) > 0; attempt++ {
		out, err = contextCommand(ctx, r.Name, append([]string{"image", "inspect", "--format", format}, ids...)...).Output()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// One image deleted since the listing fails the whole call. Leave out only those the same
		// listing, run again, no longer shows; with none gone, the failure stands.
		present, listErr := list()
		remaining := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !slices.Contains(present, id) })
		if listErr != nil || len(remaining) == len(ids) || attempt == 2 {
			return nil, fmt.Errorf("run: %s image inspect: %w", r.Name, errors.Join(commandOutputError(err, nil), listErr))
		}
		ids = remaining
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var images []LabeledImage
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var image LabeledImage
		var fields []json.RawMessage
		if json.Unmarshal([]byte(line), &fields) != nil || len(fields) != 3 || json.Unmarshal(fields[0], &image.ID) != nil ||
			json.Unmarshal(fields[1], &image.Tags) != nil || json.Unmarshal(fields[2], &image.Value) != nil || image.ID == "" {
			return nil, fmt.Errorf("unreadable image listing from %s image inspect", r.Name)
		}
		images = append(images, image)
	}
	return images, nil
}

// ImageTagsLabeled is ImageTags narrowed to the images carrying one exact `key=value` label. A
// repository name alone says nothing about who built an image — a project's own `<name>-filtered`
// could be anyone's — so a caller that removes by family asks this instead.
func (r Runtime) ImageTagsLabeled(ctx context.Context, repository, label string) ([]string, error) {
	if r.kind() == runtimeAppleContainer || repository == "" || label == "" ||
		strings.HasPrefix(repository, "-") || strings.HasPrefix(label, "-") || !strings.Contains(label, "=") {
		return nil, nil
	}
	out, err := contextCommand(ctx, r.Name, "image", "ls", "--filter", "label="+label,
		"--format", "{{.Repository}}:{{.Tag}}", repository).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s image ls %s: %w", r.Name, repository, commandOutputError(err, nil))
	}
	var tags []string
	for _, line := range strings.Fields(string(out)) {
		if strings.HasPrefix(line, repository+":") && !strings.HasSuffix(line, ":<none>") {
			tags = append(tags, line)
		}
	}
	return tags, nil
}

// ImageInUse reports whether any container — running or stopped — was created from image. An
// ambiguous answer is an error: removing an image a stopped container still needs would break the
// run that made it.
func (r Runtime) ImageInUse(ctx context.Context, image string) (bool, error) {
	if r.kind() == runtimeAppleContainer || image == "" || strings.HasPrefix(image, "-") {
		return true, nil // unknown reads as in use: never remove on a guess
	}
	ids, err := r.containerIDsContext(ctx, true, "ancestor="+image)
	if err != nil {
		return true, err
	}
	return len(ids) != 0, nil
}

// ImageUntagged reports whether an image, named by its ID, has no tag left. A rebuild leaves the
// image it replaced so, while one that anybody has tagged since is theirs to keep. Removing an ID
// that still has a tag would remove that tag with it, so an unknown answer reads as tagged.
func (r Runtime) ImageUntagged(ctx context.Context, image string) (bool, error) {
	if r.kind() == runtimeAppleContainer || image == "" || strings.HasPrefix(image, "-") {
		return false, nil
	}
	out, err := contextCommand(ctx, r.Name, "image", "inspect", "--format", "{{len .RepoTags}}", image).Output()
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, fmt.Errorf("run: %s image inspect %s: %w", r.Name, image, commandOutputError(err, nil))
	}
	return strings.TrimSpace(string(out)) == "0", nil
}

// RemoveImage removes one image by tag or ID. It never forces: an image a container still references
// stays, and the caller has already proven none does.
func (r Runtime) RemoveImage(ctx context.Context, image string) error {
	if image == "" || strings.HasPrefix(image, "-") {
		return errors.New("image reference is empty")
	}
	out, err := contextCommand(ctx, r.Name, "image", "rm", image).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("run: %s image rm %s: %w", r.Name, image, commandOutputError(err, out))
	}
	return nil
}

// Network is one network from a Networks listing: its full id, its name, and the labels asked for.
type Network struct {
	ID, Name string
	Labels   map[string]string
}

// Networks lists the networks matching every filter (`label=key`, `label=key=value`, `id=<id>`),
// each with its full id, its name and the values of the named labels, in one runtime call: a sweep
// that inspected each network for its label paid one call per network on the host, other
// projects' included. Each line is a JSON array, so no label value can forge another network; a
// line it cannot read fails the whole listing. A query failure stays an error, never an empty list.
func (r Runtime) Networks(ctx context.Context, filters []string, names ...string) ([]Network, error) {
	if r.AppleReady() {
		return r.appleNetworks(ctx, filters, names)
	}
	if r.kind() == runtimeAppleContainer {
		return nil, nil
	}
	fields := []string{"{{json .ID}}", "{{json .Name}}"}
	for _, name := range names {
		fields = append(fields, `{{json (.Label "`+name+`")}}`)
	}
	args := []string{"network", "ls", "--no-trunc"}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	args = append(args, "--format", "["+strings.Join(fields, ",")+"]")
	out, err := r.serviceOutput(ctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	var networks []Network
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var values []string
		if err := json.Unmarshal([]byte(line), &values); err != nil || len(values) != len(names)+2 || values[0] == "" || values[1] == "" {
			return nil, fmt.Errorf("unreadable network listing from %s network ls", r.Name)
		}
		labels := make(map[string]string, len(names))
		for i, name := range names {
			if values[i+2] != "" {
				labels[name] = values[i+2]
			}
		}
		networks = append(networks, Network{ID: values[0], Name: values[1], Labels: labels})
	}
	return networks, nil
}

// ContainerIDsOnNetwork lists every container attached to the network, stopped ones included —
// a stopped compose service still reconnects to it on the next start — and created ones that never
// started. Docker gives a container its network's id only when it starts, so until then only the
// network's name finds it. By id alone, a sweep removed the network a sibling fork's launch had
// just prepared with `compose up --no-start`, and that launch failed (2026-11-05). The network
// comes from a Networks listing, which already carries its name.
func (r Runtime) ContainerIDsOnNetwork(ctx context.Context, network Network) ([]string, error) {
	if r.AppleReady() {
		return r.appleNetworkUsers(ctx, network)
	}
	// Two filters on one key match either: the id finds a container that ran, the name one that did not.
	filters := []string{"network=" + network.ID, "network=" + network.Name}
	if r.composeEndpoint != "" {
		args := []string{"ps", "-q", "-a"}
		for _, filter := range filters {
			args = append(args, "--filter", filter)
		}
		out, err := r.serviceOutput(ctx, args...)
		return strings.Fields(string(out)), err
	}
	return r.containerIDsContext(ctx, true, filters...)
}

// RemoveNetwork removes one network. The runtime refuses while a container is attached; callers
// check ContainerIDsOnNetwork first and treat that refusal as a real error.
func (r Runtime) RemoveNetwork(ctx context.Context, id string) error {
	out, err := r.serviceOutput(ctx, "network", "rm", id)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("run: %s network rm %s: %w", r.Name, id, commandOutputError(err, out))
	}
	return nil
}

// RemoveVolume removes one named volume. The runtime refuses one a container still mounts, and that
// refusal is returned.
func (r Runtime) RemoveVolume(ctx context.Context, name string) error {
	out, err := contextCommand(ctx, r.Name, "volume", "rm", name).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("run: %s volume rm %s: %w", r.Name, name, commandOutputError(err, out))
	}
	return nil
}

// AgentContainerByLabel names the running container carrying key=value that an agent runs in, or ""
// when there is none yet. A box's helpers carry its label too, under names of their own.
func (r Runtime) AgentContainerByLabel(ctx context.Context, key, value string) (string, error) {
	if r.kind() == runtimeAppleContainer {
		ids, err := r.appleContainerIDsContext(ctx, false, "label="+key+"="+value)
		if err != nil || len(ids) == 0 {
			return "", err
		}
		return ids[0], nil
	}
	out, err := contextCommand(ctx, r.Name, "ps", "--filter", "label="+key+"="+value, "--format", "{{.ID}} {{.Names}}").Output()
	if err != nil {
		return "", fmt.Errorf("list running containers: %w", clientError(ctx, err))
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		id, name, ok := strings.Cut(line, " ")
		if ok && !strings.HasPrefix(name, "coop-native-") && !strings.HasPrefix(name, "coop-broker-") {
			return id, nil
		}
	}
	return "", nil
}

// ExecCommand is a command in a running container, with its stdin kept for the caller: closing it is
// how a long-running script in the box learns the host has gone.
func (r Runtime) ExecCommand(ctx context.Context, container string, argv ...string) *exec.Cmd {
	return contextCommand(ctx, r.Name, append([]string{"exec", "-i", container}, argv...)...)
}

// RunningContainerIDsByLabel returns the ids of running containers carrying key=value. A real
// no-match is an empty slice with a nil error; runtime query failures remain distinguishable.
func (r Runtime) RunningContainerIDsByLabel(ctx context.Context, key, value string) ([]string, error) {
	if key == "" {
		return nil, errors.New("container label key is empty")
	}
	return r.containerIDsContext(ctx, false, "label="+key+"="+value)
}

func (r Runtime) containerIDsContext(ctx context.Context, all bool, filters ...string) ([]string, error) {
	if r.kind() == runtimeAppleContainer {
		return r.appleContainerIDsContext(ctx, all, filters...)
	}
	args := []string{"ps", "-q"}
	if all {
		args = append(args, "-a")
	}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := r.serviceOutput(ctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	// Fields (not Split on "\n") so a blank line or a stray CRLF can't yield an empty/`\r`-suffixed
	// id — which would over-count a caller or silently no-op a removal. Ids carry no whitespace.
	return strings.Fields(string(out)), nil
}

func (r Runtime) appleContainers(ctx context.Context, all bool) ([]Container, error) {
	if err := r.checkAppleBinding(ctx); err != nil {
		return nil, err
	}
	type item struct {
		ID            string `json:"id"`
		Configuration struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	args := []string{"list", "--format", "json"}
	if all {
		args = append(args, "--all")
	}
	out, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	var items []item
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("decode Apple container list: %w", err)
	}
	var containers []Container
	for _, item := range items {
		id := item.ID
		if id == "" {
			id = item.Configuration.ID
		}
		if id == "" || strings.HasPrefix(id, "-") {
			return nil, errors.New("invalid Apple Container ID")
		}
		containers = append(containers, Container{ID: id, Labels: item.Configuration.Labels})
	}
	return containers, nil
}

// appleContainerIDsContext applies Docker-style exact label filters to Apple container's JSON
// listing. Its CLI has no `ps --filter`; `list` defaults to running containers, `--all` includes
// stopped resources, and the structured shape stores ids at the top level and labels under config.
func (r Runtime) appleContainerIDsContext(ctx context.Context, all bool, filters ...string) ([]string, error) {
	labels := make(map[string]string, len(filters))
	for _, filter := range filters {
		label, ok := strings.CutPrefix(filter, "label=")
		if !ok {
			return nil, fmt.Errorf("filter %q is unsupported on Apple container", filter)
		}
		key, value, ok := strings.Cut(label, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid label filter %q", filter)
		}
		labels[key] = value
	}
	items, err := r.appleContainers(ctx, all)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, item := range items {
		match := true
		for key, value := range labels {
			if actual, ok := item.Labels[key]; !ok || actual != value {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		ids = append(ids, item.ID)
	}
	return ids, nil
}

// Container is one container's id together with the labels coop stamped on it.
type Container struct {
	ID     string
	Labels map[string]string
	Image  string // the immutable image ID; only RunningContainerImages reads it
}

// ContainerLabels lists every running or stopped container labeled key=value — or carrying key with
// any value, when value is empty — with the values of the named labels, in one runtime call: a sweep
// that inspected each container in turn could run out of time once enough had piled up. Each line is
// a JSON array, so no label value can forge another container; a line it cannot read fails the
// whole listing.
func (r Runtime) ContainerLabels(ctx context.Context, key, value string, names ...string) ([]Container, error) {
	if r.kind() == runtimeAppleContainer {
		rows, err := r.appleContainers(ctx, true)
		if err != nil {
			return nil, err
		}
		var matched []Container
		for _, row := range rows {
			if actual, ok := row.Labels[key]; ok && (value == "" || actual == value) {
				matched = append(matched, Container{ID: row.ID, Labels: appleLabels(row, names)})
			}
		}
		return matched, nil
	}
	fields := []string{"{{json .ID}}"}
	for _, name := range names {
		fields = append(fields, `{{json (.Label "`+name+`")}}`)
	}
	filter := "label=" + key
	if value != "" {
		filter += "=" + value
	}
	args := []string{"ps", "-a", "--no-trunc", "--filter", filter, "--format", "[" + strings.Join(fields, ",") + "]"}
	out, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	var containers []Container
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var values []string
		if err := json.Unmarshal([]byte(line), &values); err != nil || len(values) != len(names)+1 || values[0] == "" {
			return nil, fmt.Errorf("unreadable container listing from %s ps", r.Name)
		}
		labels := make(map[string]string, len(names))
		for i, name := range names {
			if values[i+1] != "" {
				labels[name] = values[i+1]
			}
		}
		containers = append(containers, Container{ID: values[0], Labels: labels})
	}
	return containers, nil
}

// RunningContainerImages lists the running containers labeled key=value, each with its full id,
// the immutable ID of the image it runs and the values of the named labels. A listing shows the
// image name a container started from, and a rebuild moves that name to another image; only the
// ID says which image the container really runs. A container that stops between the listing and
// its inspection is skipped, but only once the same listing, run again, no longer shows it.
func (r Runtime) RunningContainerImages(ctx context.Context, key, value string, names ...string) ([]Container, error) {
	if r.AppleReady() {
		rows, err := r.AppleResources(ctx, "container", false, map[string]string{key: value})
		var out []Container
		for _, row := range rows {
			digest := row.Configuration.Image.Descriptor.Digest
			if len(digest) != 71 || !strings.HasPrefix(digest, "sha256:") {
				return nil, errors.New("unknown Apple Container image identity")
			}
			out = append(out, Container{ID: row.ID, Image: digest, Labels: appleLabels(Container{Labels: row.Configuration.Labels}, names)})
		}
		return out, err
	}
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("image inspection is unsupported by Apple container")
	}
	filter := "label=" + key + "=" + value
	ids, err := r.containerIDsContext(ctx, false, filter)
	if err != nil {
		return nil, fmt.Errorf("list matching containers: %w", err)
	}
	fields := []string{"{{json .Id}}", "{{json .Image}}"}
	for _, name := range names {
		fields = append(fields, `{{json (index .Config.Labels "`+name+`")}}`)
	}
	format := "[" + strings.Join(fields, ",") + "]"
	containers := make([]Container, 0, len(ids))
	add := func(id string, line []byte) error {
		var values []string
		if err := json.Unmarshal(line, &values); err != nil || len(values) != len(names)+2 ||
			values[0] == "" || values[1] == "" {
			return fmt.Errorf("unreadable inspection of container %s from %s", id, r.Name)
		}
		labels := make(map[string]string, len(names))
		for i, name := range names {
			if values[i+2] != "" {
				labels[name] = values[i+2]
			}
		}
		containers = append(containers, Container{ID: values[0], Image: values[1], Labels: labels})
		return nil
	}
	inspect := func(args ...string) ([]byte, error) {
		out, err := contextCommand(ctx, r.Name, args...).Output()
		if err != nil {
			return nil, err // Docker still prints a blank line, which would hide its reason on stderr
		}
		return out, nil
	}
	list := func() ([]string, error) { return r.containerIDsContext(ctx, false, filter) }
	idOf := func(line []byte) string {
		var values []string
		if json.Unmarshal(line, &values) != nil || len(values) == 0 {
			return ""
		}
		return values[0]
	}
	if err := r.inspectListed(ctx, ids, []string{"container", "inspect", "--format", format}, list, inspect, idOf, add); err != nil {
		return nil, err
	}
	return containers, nil
}

// RemoveContainerContext force-removes a container by id (or name) — `rm -f`, which stops it
// first. It is cancelable and diagnostic for cleanup paths that must not hang behind a wedged
// runtime. The caller owns the deadline.
func (r Runtime) RemoveContainerContext(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("container id is empty")
	}
	out, err := contextCommand(ctx, r.Name, "rm", "-f", id).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if r.kind() == runtimeDocker && completeContainerID(id) {
			// A box run with --rm is reaped by the runtime itself, so this remove routinely loses
			// that race: the teardown succeeded and only the bookkeeping failed. Ask once, by the
			// COMPLETE immutable id, and accept only an EMPTY answer from a query that itself
			// succeeded — a failed query proves nothing, so a wedged daemon can never read as gone.
			remaining, queryErr := r.containerIDsContext(ctx, true, "id="+id)
			if queryErr == nil && len(remaining) == 0 {
				return nil
			}
			err = errors.Join(err, queryErr)
		}
		return fmt.Errorf("run: %s rm -f %s: %w", r.Name, id, commandOutputError(err, out))
	}
	return nil
}

// completeContainerID reports whether id is a full 64-hex container id. Only such an id may be fed
// back to `--filter id=`, because that filter answers about IDS and matches on part of one: a
// container NAME matches nothing and would come back empty — reading as "gone" for a container
// that is still there — and an abbreviated id can answer for some other container entirely.
func completeContainerID(id string) bool {
	return len(id) == 64 && strings.Trim(id, "0123456789abcdef") == ""
}

// RemoveByLabel force-removes (`rm -f`: stop then delete) every container whose label
// matches key=value. It distinguishes no-match from query/removal failure so a caller never reports
// successful cleanup while a known container may remain. The caller owns the overall deadline.
func (r Runtime) RemoveByLabel(ctx context.Context, key, value string) (int, error) {
	// A frozen Docker client hides stderr, including a concurrent --rm.
	// Resolve ambiguous removal by full ID on the same daemon.
	if r.composeEndpoint != "" {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		docker, err := InspectDocker(ctx, r)
		if err != nil {
			return 0, err
		}
		defer docker.Close()
		return docker.RemoveByLabels(ctx, map[string]string{key: value})
	}
	return r.RemoveByLabels(ctx, map[string]string{key: value})
}

// RemoveByLabels force-removes every container matching all supplied labels. Sorting the filters
// keeps runtime calls deterministic while the runtime performs the ownership intersection.
func (r Runtime) RemoveByLabels(ctx context.Context, labels map[string]string) (int, error) {
	return r.removeByLabels(ctx, labels, false)
}

// RemoveByLabelsWithAnonymousVolumes also removes the selected containers' anonymous volumes.
// Named volumes remain available for the next session turn and are retired only on final discard.
func (r Runtime) RemoveByLabelsWithAnonymousVolumes(ctx context.Context, labels map[string]string) (int, error) {
	return r.removeByLabels(ctx, labels, true)
}

func (r Runtime) removeByLabels(ctx context.Context, labels map[string]string, anonymousVolumes bool) (int, error) {
	if len(labels) == 0 {
		return 0, errors.New("at least one container label is required")
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		if key == "" {
			return 0, errors.New("container label key is empty")
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	filters := make([]string, 0, len(keys))
	for _, key := range keys {
		filters = append(filters, "label="+key+"="+labels[key])
	}
	var ids []string
	grace := map[string]string{}
	if r.AppleReady() {
		rows, err := r.AppleResources(ctx, "container", true, labels)
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			ids = append(ids, row.ID)
			if stop := row.Configuration.Labels[AppleStopSeconds]; row.Status.State == "running" && stop != "" && dockerHexID(row.Configuration.Labels[AppleInstance]) {
				if _, err := strconv.ParseUint(stop, 10, 32); err != nil {
					return 0, errors.New("invalid Apple service stop interval")
				}
				grace[row.ID] = stop
			}
		}
	} else {
		var err error
		ids, err = r.containerIDsContext(ctx, true, filters...)
		if err != nil {
			return 0, fmt.Errorf("list matching containers: %w", err)
		}
	}
	n := 0
	for _, id := range ids {
		if seconds, ok := grace[id]; ok {
			if out, err := contextCommand(ctx, r.Name, "stop", "--time", seconds, id).CombinedOutput(); err != nil {
				remaining, e := r.AppleResources(ctx, "container", false, labels)
				if e != nil || slices.ContainsFunc(remaining, func(row AppleResource) bool { return row.ID == id }) {
					return n, errors.Join(commandOutputError(err, out), e)
				}
			}
		}
		args := []string{"rm", "-f"}
		if anonymousVolumes && !r.IsApple() {
			args = append(args, "--volumes")
		}
		args = append(args, id)
		out, err := r.serviceRemovalOutput(ctx, args...)
		if err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			} else if lookupErr := r.containerGone(ctx, id, filters, out); lookupErr == nil {
				// The container's own --rm, or another cleanup, won the race between the
				// listing and this remove. Only a fresh listing without it proves that.
				n++
				continue
			} else if !errors.Is(lookupErr, errContainerRemains) {
				err = errors.Join(err, lookupErr)
			}
			return n, fmt.Errorf("run: %s rm -f %s: %w", r.Name, id, commandOutputError(err, out))
		}
		n++
	}
	return n, nil
}

// RemoveVolumesByLabel removes every volume labeled key=value and reports how many. A volume a
// container still uses is refused by the runtime, and that refusal is returned.
func (r Runtime) RemoveVolumesByLabel(ctx context.Context, key, value string) (int, error) {
	if key == "" || value == "" {
		return 0, errors.New("a volume label key and value are required")
	}
	if r.AppleReady() {
		return r.RemoveAppleResources(ctx, "volume", map[string]string{key: value})
	}
	args := []string{"volume", "ls", "-q", "--filter", "label=" + key + "=" + value}
	out, err := r.serviceOutput(ctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	n := 0
	for _, name := range strings.Fields(string(out)) {
		if out, err := r.serviceRemovalOutput(ctx, "volume", "rm", name); err != nil {
			return n, fmt.Errorf("run: %s volume rm %s: %w", r.Name, name, commandOutputError(err, out))
		}
		n++
	}
	return n, nil
}

// Volume is a named volume with the labels a caller asked for.
type Volume struct {
	Name   string
	Labels map[string]string
}

// VolumeLabels lists every volume labeled key (=value, when value is set), each with the named
// labels it carries — the volume counterpart of ContainerLabels.
func (r Runtime) VolumeLabels(ctx context.Context, key, value string, names ...string) ([]Volume, error) {
	if r.AppleReady() {
		rows, err := r.AppleResources(ctx, "volume", true, map[string]string{key: value})
		var out []Volume
		for _, row := range rows {
			out = append(out, Volume{Name: row.ID, Labels: appleLabels(Container{Labels: row.Configuration.Labels}, names)})
		}
		return out, err
	}
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("label inspection is unsupported by Apple container")
	}
	fields := []string{"{{json .Name}}"}
	for _, name := range names {
		fields = append(fields, `{{json (.Label "`+name+`")}}`)
	}
	filter := "label=" + key
	if value != "" {
		filter += "=" + value
	}
	args := []string{"volume", "ls", "--filter", filter, "--format", "[" + strings.Join(fields, ",") + "]"}
	out, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	var volumes []Volume
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var values []string
		if err := json.Unmarshal([]byte(line), &values); err != nil || len(values) != len(names)+1 || values[0] == "" {
			return nil, fmt.Errorf("unreadable volume listing from %s volume ls", r.Name)
		}
		labels := make(map[string]string, len(names))
		for i, name := range names {
			if values[i+1] != "" {
				labels[name] = values[i+1]
			}
		}
		volumes = append(volumes, Volume{Name: values[0], Labels: labels})
	}
	return volumes, nil
}

var errContainerRemains = errors.New("the container is still listed")

func runtimeRemovalInProgress(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "removal of container") && strings.Contains(text, "already in progress")
}

// frozenRemovalWait is how long containerGone waits for a removal it cannot see the reason of.
const frozenRemovalWait = 5 * time.Second

// containerGone resolves a failed remove against the same ownership filters that selected the
// container. Success means this exact id disappeared; another owned container with the same labels
// remains visible and is not mistaken for the one being removed. It waits only for a removal the
// runtime says is under way, output being what the remove printed, and briefly on a frozen daemon,
// whose client hides that. Otherwise one listing that still shows the container is
// errContainerRemains.
func (r Runtime) containerGone(ctx context.Context, id string, filters []string, output []byte) error {
	wait := runtimeRemovalInProgress(output)
	var expired <-chan time.Time
	if r.composeEndpoint != "" {
		wait, expired = true, time.After(frozenRemovalWait)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		ids, err := r.containerIDsContext(ctx, true, filters...)
		if err != nil {
			return err
		}
		if !slices.Contains(ids, id) {
			return nil
		}
		if !wait {
			return errContainerRemains
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-expired:
			return errContainerRemains
		case <-ticker.C:
		}
	}
}

// SupportsCIDFile reports whether this runtime understands `docker run --cidfile`. Apple's
// `container` CLI differs, so the supervisor falls back to labels there.
func (r Runtime) SupportsCIDFile() bool {
	return r.kind() == runtimeDocker
}
