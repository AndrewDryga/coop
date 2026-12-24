package runtime

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"golang.org/x/sys/unix"
)

type DockerCreate struct {
	Ref              DockerRef
	Image            string // immutable local sha256 ID; never pull during launch
	Options, Command []string
}

// ErrDockerCreateNotAttempted proves this create call submitted no daemon request.
// Only creation methods produce it; a failed post-create inspection never does.
var ErrDockerCreateNotAttempted = errors.New("Docker creation was not attempted")

// ErrDockerCreateRefused is a container create Docker answered with a refusal: the client rejected
// the arguments, or the daemon replied with an error. Docker's reason stays out, since a daemon
// error can hold secrets.
var ErrDockerCreateRefused = errors.New("Docker refused to create the container")

// DockerCreateLeftNothing reports whether a failed create is known to have made nothing, so the
// name's absence afterwards is proof: it was never submitted, or Docker refused it. Docker can still
// finish a create that failed any other way.
func DockerCreateLeftNothing(err error) bool {
	return errors.Is(err, ErrDockerCreateNotAttempted) || errors.Is(err, ErrDockerCreateRefused)
}

// settleCreate is the context a create runs under from the moment its request goes out. A caller
// cancelled before that sends nothing. One cancelled after it, a Ctrl-C while the client runs, does
// not end the request: killing the client leaves Docker finishing the create anyway, and then nobody
// knows whether the container exists, so a launch's cleanup could neither remove it nor prove it
// absent. A create normally answers in a fraction of a second, so the client is left to answer. The
// caller's deadline and DockerCreateTimeout still end it.
func settleCreate(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Join(ErrDockerCreateNotAttempted, err)
	}
	settled, release := context.WithoutCancel(ctx), func() {}
	if deadline, ok := ctx.Deadline(); ok {
		settled, release = context.WithDeadline(settled, deadline)
	}
	return settled, release, nil
}

// ErrDockerOwnership is a container or volume under an exact reference's name whose labels are
// not the reference's: another process's, which coop never touches.
var ErrDockerOwnership = errors.New("Docker resource ownership conflict")

var errDockerStartupProbe = errors.New("attached Docker startup observation unavailable")

// ErrDockerStartInterrupted is a start the daemon records as ended by Ctrl-C before it began: the
// container never started and its exit status is 130. The attached client holds the terminal raw
// from the moment it attaches, so a Ctrl-C typed while the daemon starts the box is a byte for the
// box's own terminal, not a signal to coop: it ends the box's first process, and Docker answers
// with whatever step it had reached ("cannot start a stopped process" and others).
var ErrDockerStartInterrupted = errors.New("the box was stopped by Ctrl-C before it started")

// startInterruptedStatus is the exit status of a process SIGINT ended: 128 plus its number.
const startInterruptedStatus = 130

// ErrDockerImageMissing is proven absence on the bound daemon, not an inspection failure.
var ErrDockerImageMissing = errors.New("Docker image is missing")

func (d *Docker) Image(ctx context.Context, name string) (string, map[string]string, error) {
	image, err := d.inspectImageJSON(ctx, name)
	if err != nil {
		return "", nil, err
	}
	projection := struct {
		ID     string
		Labels map[string]string
	}{image.ID, image.Config.Labels}
	if len(projection.Labels) > 256 || !dockerImageProjectionFits(projection) {
		return "", nil, errors.New("invalid Docker image observation")
	}
	return image.ID, projection.Labels, nil
}

// Only the already-composed workload arguments cross this finite grammar. The
// box layer separately validates mounts and verifies its role's security
// contract before start. Name, image, restart and auto-remove are never options.
func validDockerCreateOptions(options []string) bool {
	if len(options) > 2*maxDockerMounts+256 {
		return false
	}
	var layer bool
	for i := 0; i < len(options); i++ {
		switch options[i] {
		case "--storage-opt":
			i++
			if i >= len(options) || layer {
				return false
			}
			n, ok := boxlimit.LayerSize(options[i])
			if !ok || options[i] != "size="+strconv.FormatInt(n, 10) {
				return false
			}
			layer = true
		case "--init", "--read-only", "--no-healthcheck", "-i", "-t", "-it":
		case "--mount", "-v", "-e", "--env-file", "-w", "--workdir", "--memory", "--shm-size", "--cpus", "--pids-limit", "--ulimit", "--cap-drop", "--cap-add", "--security-opt", "--network", "--user", "--log-driver", "--log-opt", "--tmpfs", "--entrypoint", "--label", "-p", "--add-host", "--hostname", "--dns", "--dns-search", "--dns-option", "--cgroup-parent", "--cgroupns":
			i++
			if i >= len(options) || len(options[i]) > 64<<10 || strings.ContainsRune(options[i], '\x00') {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// CheckLimits compares only the limits Coop requested at creation.
// A runtime may supply defaults when an option was omitted.
func (value DockerContainer) CheckLimits(options []string) error {
	var layer bool
	for i := 0; i < len(options); i++ {
		flag := options[i]
		switch flag {
		case "--init", "-i", "-t", "-it", "--read-only", "--no-healthcheck":
			continue
		}
		// Other options in validDockerCreateOptions take one
		// value, which can itself look like a flag.
		i++
		if i == len(options) {
			return errors.New("incomplete restricted workload option")
		}
		switch flag {
		case "--storage-opt":
			if n, ok := boxlimit.LayerSize(options[i]); !ok || layer || n != value.WritableLayerBytes {
				return errors.New("restricted workload writable layer size differs from the plan")
			}
			layer = true
		case "--memory":
			if n, ok := boxlimit.MemoryBytes(options[i]); !ok || n != value.Memory {
				return errors.New("restricted workload memory limit differs from the plan")
			}
		case "--cpus":
			if n, ok := boxlimit.NanoCPUs(options[i]); !ok || n != value.NanoCpus {
				return errors.New("restricted workload --cpus differs from the plan")
			}
		case "--pids-limit":
			if n, err := strconv.ParseInt(options[i], 10, 64); err != nil || n <= 0 || n != value.PidsLimit {
				return errors.New("restricted workload --pids-limit differs from the plan")
			}
		case "--tmpfs":
			dest, constraints, ok := strings.Cut(options[i], ":")
			if !ok || constraints == "" || value.Tmpfs[dest] != constraints {
				return errors.New("restricted workload tmpfs differs from the plan")
			}
		case "--shm-size":
			if value.ShmSize <= 0 || strconv.FormatInt(value.ShmSize, 10) != options[i] {
				return errors.New("restricted workload /dev/shm size differs from the plan")
			}
		}
	}
	return nil
}

func (d *Docker) CreateContainer(ctx context.Context, spec DockerCreate) (string, error) {
	if !spec.Ref.valid(false) || spec.Ref.ID != "" || !strings.HasPrefix(spec.Image, "sha256:") || !dockerHexID(strings.TrimPrefix(spec.Image, "sha256:")) || !validDockerCreateOptions(spec.Options) {
		return "", errors.Join(ErrDockerCreateNotAttempted, errors.New("invalid Docker creation intention"))
	}
	if err := d.VerifyLaunch(ctx); err != nil {
		return "", errors.Join(ErrDockerCreateNotAttempted, err)
	}
	_, present, err := d.InspectContainer(ctx, spec.Ref)
	if err != nil || present {
		return "", errors.Join(ErrDockerCreateNotAttempted, errors.New("Docker container creation requires a fresh intention"), err)
	}
	args := withSELinuxLabel(selinuxDaemon(d.info.SecurityOptions), append([]string{"container", "create", "--pull", "never", "--restart", "no", "--name", spec.Ref.Name}, spec.Options...))
	args = append(args, dockerLabelArgs(spec.Ref.Labels)...)
	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	settled, release, err := settleCreate(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	data, err := d.outputWithin(settled, DockerCreateTimeout, 1024, args...)
	if err != nil {
		var failure dockerFailure
		if errors.Is(err, errDockerCommandNotStarted) {
			err = errors.Join(ErrDockerCreateNotAttempted, err)
		} else if errors.As(err, &failure) && failure.refused {
			err = ErrDockerCreateRefused
			// An image removed or replaced while the run started is refused too, and the run's
			// settings are not why. Ask Docker for the image itself rather than read its words.
			if _, imageErr := d.inspectImageJSON(settled, spec.Image); errors.Is(imageErr, ErrDockerImageMissing) {
				err = errors.Join(ErrDockerCreateRefused, ErrDockerImageMissing)
			}
		}
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !dockerHexID(id) {
		return "", errors.New("Docker container create outcome is invalid")
	}
	ref := spec.Ref
	ref.ID = id
	value, present, err := d.InspectContainer(settled, ref)
	if err != nil || !present || value.Image != spec.Image || value.AutoRemove || value.RestartPolicy != "no" || value.State.Status != "created" || !value.State.StartedAt.IsZero() {
		return id, errors.Join(errors.New("Docker container create outcome requires reconciliation"), err)
	}
	// A mismatch leaves a real, stopped container. Its owner needs the
	// exact ID even on failure so cleanup can remove it.
	return id, value.CheckLimits(spec.Options)
}

func (d *Docker) beforeStart(ctx context.Context, ref DockerRef) error {
	if err := d.VerifyLaunch(ctx); err != nil {
		return err
	}
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil {
		return err
	}
	if ref.ID == "" || !present || value.State.Status != "created" || value.State.Running || value.State.Paused || !value.State.StartedAt.IsZero() || value.RestartCount != 0 || value.AutoRemove || value.RestartPolicy != "no" {
		return errors.New("Docker start requires an exact never-started container")
	}
	return nil
}

// ErrDockerStartRefused is a start Docker answered with an error while the container is observed
// never to have run: nothing started. Docker's reason stays out, since a daemon error can hold
// secrets. ErrDockerPortTaken is joined to it when that reason was a published host port already in
// use, the one cause a person can act on.
var (
	ErrDockerStartRefused = errors.New("Docker refused to start the container")
	ErrDockerPortTaken    = errors.New("a host port the container publishes is already in use")
)

// StartContainer starts a never-started container. Its failures are of three kinds: an error from
// before the request (nothing was asked of Docker), ErrDockerStartRefused (Docker answered no and
// the container never ran), or ErrDockerOutcomeUnknown (the container may be running). It never
// sends the start a second time.
func (d *Docker) StartContainer(ctx context.Context, ref DockerRef) error {
	if err := d.beforeStart(ctx, ref); err != nil {
		return err
	}
	if err := d.containerMutation(ctx, http.MethodPost, ref.ID, "/start"); err != nil {
		var unknown *dockerMutationUnknown
		if !errors.As(err, &unknown) || !unknown.rejected {
			return err
		}
		// An error reply alone does not say the container stayed down. Its state does.
		value, present, inspectErr := d.InspectContainer(ctx, ref)
		if inspectErr != nil || !present || value.State.Status != "created" || value.State.Running || !value.State.StartedAt.IsZero() || value.RestartCount != 0 {
			return err
		}
		if unknown.portTaken {
			return errors.Join(ErrDockerStartRefused, ErrDockerPortTaken)
		}
		return ErrDockerStartRefused
	}
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil || !present || value.State.StartedAt.IsZero() || value.RestartCount != 0 {
		return errors.Join(&dockerMutationUnknown{text: "Docker startup observation unavailable"}, err)
	}
	return nil
}

// attachedToTerminal reports whether this attach shares coop's controlling terminal. A var so a
// test can drive both branches without a pseudo-terminal.
var attachedToTerminal = func(streams ...any) bool {
	for _, stream := range streams {
		if file, ok := stream.(*os.File); ok && fileIsTerminal(file) {
			return true
		}
	}
	return false
}

func fileIsTerminal(file *os.File) bool {
	if file == nil {
		return false
	}
	_, err := unix.IoctlGetTermios(int(file.Fd()), ioctlReadTermios)
	return err == nil
}

// slowStartupAfter is when an unwitnessed start stops being silent, not when it
// becomes an error. Overridden in tests.
var slowStartupAfter = 15 * time.Second

// confirmExitBudget bounds how long, after the client returns, coop waits for the daemon to
// settle the container into a terminal state. It is the difference between "the answer is
// slow" (retry within this) and "there is no answer" (fail closed after it). confirmExitPollInterval
// is how often the terminal truth is re-read inside that budget.
var (
	confirmExitBudget       = 5 * time.Second
	confirmExitPollInterval = 100 * time.Millisecond
)

// terminalVerdict is what one inspect of a finished workload's container says: its exit is
// confirmed, the state has not settled yet (retry), or it is a state no wait can fix (fail closed).
type terminalVerdict int

const (
	terminalConfirmed terminalVerdict = iota
	terminalTransient
	terminalUnrecoverable
)

// classifyTerminal maps one inspect result to a verdict and names the condition it saw. A container
// created and started by coop (never `--rm`; teardown is explicit) settles into exited/dead a beat
// after the client returns, so a still-running, paused, unsettled or slow-to-answer probe is
// transient and worth another read; a container that is GONE or has RESTARTED is a truth no retry
// changes. The reason travels into the error so "unconfirmed" always says which of the seven it was.
func classifyTerminal(value DockerContainer, present bool, err error) (terminalVerdict, string) {
	switch {
	case err != nil:
		return terminalTransient, "the inspect did not answer (" + err.Error() + ")"
	case !present:
		return terminalUnrecoverable, "the container is gone — it was removed before its exit could be read"
	case value.RestartCount != 0:
		return terminalUnrecoverable, "the container restarted outside its epoch"
	case value.State.Running:
		return terminalTransient, "the container is still running"
	case value.State.Paused:
		return terminalTransient, "the container is paused"
	case value.State.StartedAt.IsZero():
		// The client's `start --attach` has already returned, and coop runs its boxes with
		// `--restart no`; a zero start time now means the daemon never ran the workload, and
		// nothing will set it later. The healthy race this retries is running→exited, which
		// always has a start time — so a missing one is a truth, not a slow answer.
		return terminalUnrecoverable, "the container never started"
	case !slices.Contains([]string{"exited", "dead"}, value.State.Status):
		return terminalTransient, "the container status is " + value.State.Status + ", not yet exited"
	default:
		return terminalConfirmed, ""
	}
}

// confirmWorkloadExit polls a finished workload's container for a confirmed terminal state,
// retrying a transient one on tick until deadline. It returns the last inspected container either
// way; on failure the error names the condition that persisted AND joins the raw inspect error, so
// a caller's errors.Is (context.Canceled, a docker error) still matches. Pure over its inputs —
// inspect, tick and deadline are all injected — so every branch is exercised without a real daemon.
func confirmWorkloadExit(inspect func() (DockerContainer, bool, error), tick <-chan time.Time, deadline <-chan struct{}) (DockerContainer, error) {
	var lastErr error
	unconfirmed := func(reason string) error {
		return errors.Join(fmt.Errorf("Docker attachment ended without a confirmed workload outcome (%s); cleanup remains required", reason), lastErr)
	}
	for {
		value, present, err := inspect()
		lastErr = err
		verdict, reason := classifyTerminal(value, present, err)
		switch verdict {
		case terminalConfirmed:
			return value, nil
		case terminalUnrecoverable:
			return value, unconfirmed(reason)
		}
		select {
		case <-deadline:
			return value, unconfirmed(reason)
		case <-tick:
		}
	}
}

// StartAttached attaches before the daemon starts the workload. onStarted is
// called once, only after daemon evidence, including a fast-exited workload. A
// client error/cancel is not proof of container death: caller owns exact teardown.
func (d *Docker) StartAttached(ctx context.Context, ref DockerRef, stdin io.Reader, stdout, stderr io.Writer, onStarted func() error) (int, error) {
	if err := d.beforeStart(ctx, ref); err != nil {
		return -1, err
	}
	caller := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := []string{"--config", d.clientConfig, "--host", d.endpoint, "container", "start", "--attach"}
	if stdin != nil {
		args = append(args, "--interactive")
	}
	cmd := exec.Command(d.binary, append(args, ref.ID)...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = slices.Clone(d.env), stdin, stdout, stderr
	type result struct {
		code int
		err  error
	}
	// A client attached to coop's terminal drives that terminal: it must run in coop's own
	// foreground process group or the kernel suspends it (SIGTTOU) before it starts anything.
	run := runInterruptibleCommand
	var held *startupStderr
	if attachedToTerminal(stdin, stdout, stderr) {
		run = runForegroundCommand
		// Sharing the terminal, the client hears a Ctrl-C too, and answers the start it then never
		// makes in Docker's own words. What it says waits until the workload runs: a start the
		// caller cancelled shows none of it, and any other failure shows all of it.
		if file, ok := stderr.(*os.File); ok {
			held = &startupStderr{to: file}
			cmd.Stderr = held
			defer func() { held.release(caller.Err() == nil) }()
		}
	}
	done := make(chan result, 1)
	go func() {
		code, err := run(ctx, cmd)
		done <- result{code, err}
	}()
	started, noticed := false, false
	attachedAt := time.Now()
	// A daemon that has not started the workload yet is slow, not broken: an
	// ordinary `docker run` waits on exactly this with no bound, and a
	// loaded host, a cold bind mount or a busy VM routinely take longer than
	// any number picked here. The caller's context is the bound; all this
	// does is stop the wait from being silent. It speaks only after a probe
	// that did not see the start, while the client still runs: a workload that
	// started between two probes, or has already run to its end, is not waiting.
	noticeSlowStart := func() {
		if elapsed := time.Since(attachedAt); !started && !noticed && elapsed >= slowStartupAfter {
			noticed = true
			if d.OnSlowStart != nil {
				d.OnSlowStart(elapsed)
			}
		}
	}
	observe := func() error {
		if started {
			return nil
		}
		probe, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		value, present, err := d.InspectContainer(probe, ref)
		if err != nil {
			return errors.Join(errDockerStartupProbe, err)
		}
		if !present {
			return errors.New("attached Docker container is confirmed absent")
		}
		if value.RestartCount != 0 {
			return errors.New("attached Docker container restarted outside its epoch")
		}
		if !value.State.StartedAt.IsZero() {
			started = true
			held.release(caller.Err() == nil)
			if onStarted != nil {
				return onStarted()
			}
		}
		return nil
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case outcome := <-done:
			if ctx.Err() != nil {
				return -1, errors.Join(ctx.Err(), outcome.err)
			}
			startupErr := observe()
			if ctx.Err() != nil {
				return -1, errors.Join(ctx.Err(), outcome.err, startupErr)
			}
			// The client returned, so the workload has finished — but on a loaded host the
			// daemon takes a moment to settle the container from running to exited, and a
			// single probe that catches it mid-transition, times out, or loses a race is a
			// slow answer, not a failed run. Poll the terminal truth within a bounded budget:
			// retry a transient state, fail closed only on a definitive one (gone, restarted)
			// or the deadline, and name which condition persisted so this is never a mystery.
			confirm := time.NewTicker(confirmExitPollInterval)
			budget, cancelBudget := context.WithTimeout(ctx, confirmExitBudget)
			value, confirmErr := confirmWorkloadExit(
				func() (DockerContainer, bool, error) {
					probe, stop := context.WithTimeout(ctx, 2*time.Second)
					defer stop()
					return d.InspectContainer(probe, ref)
				},
				confirm.C, budget.Done(),
			)
			confirm.Stop()
			cancelBudget()
			if confirmErr != nil {
				// The daemon's own record of a start Ctrl-C ended: nothing ran, and its first process
				// exited 130. Docker's words about it, held back above, say nothing a person needs.
				if ctx.Err() == nil && value.State.StartedAt.IsZero() && value.State.ExitCode == startInterruptedStatus {
					held.release(false)
					return -1, ErrDockerStartInterrupted
				}
				// A cancel that landed mid-confirmation reads as a run of unanswered inspects; join
				// ctx.Err() so the caller still sees context.Canceled, not only "unconfirmed".
				return -1, errors.Join(ctx.Err(), outcome.err, startupErr, confirmErr)
			}
			if ctx.Err() != nil {
				return -1, errors.Join(ctx.Err(), outcome.err, startupErr)
			}
			// This exact terminal observation supersedes only a transient probe
			// failure, never a callback failure or a confirmed invalid transition.
			if !started && errors.Is(startupErr, errDockerStartupProbe) {
				started, startupErr = true, nil
				if onStarted != nil {
					startupErr = onStarted()
				}
			}
			if !started {
				startupErr = errors.Join(startupErr, errors.New("Docker client exited without workload startup evidence"))
			}
			outcome.err = errors.Join(outcome.err, startupErr)
			if ctx.Err() != nil {
				return -1, errors.Join(ctx.Err(), outcome.err)
			}
			// A detached/failed client is not the workload. Only the daemon's
			// terminal state supplies the provider exit code.
			outcome.code = value.State.ExitCode
			return outcome.code, outcome.err
		case <-ticker.C:
			if err := observe(); err != nil {
				if errors.Is(err, errDockerStartupProbe) && ctx.Err() == nil {
					noticeSlowStart()
					continue // a failed observation is not workload failure; the context bounds the wait
				}
				cancel()
				outcome := <-done
				return -1, errors.Join(err, outcome.err)
			}
			noticeSlowStart()
		}
	}
}

// maxHeldStartupStderr bounds what startupStderr holds. Past it the client is plainly talking, not
// failing, so everything held is shown and nothing is held again.
const maxHeldStartupStderr = 64 << 10

// startupStderr is the attached client's stderr while the workload has not started. It holds what
// the client writes, and release says whether to show it or drop it; every write after that passes
// straight through, so a workload that writes to stderr is never delayed past its start.
type startupStderr struct {
	mu   sync.Mutex
	to   io.Writer
	held []byte
	open bool
}

func (s *startupStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.open && len(s.held)+len(p) <= maxHeldStartupStderr {
		s.held = append(s.held, p...)
		return len(p), nil
	}
	s.openLocked(true)
	return s.to.Write(p)
}

// release stops holding, once: it shows what was held when show is true and drops it otherwise.
// A nil receiver holds nothing.
func (s *startupStderr) release(show bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openLocked(show)
}

func (s *startupStderr) openLocked(show bool) {
	if s.open {
		return
	}
	s.open = true
	if show && len(s.held) > 0 {
		_, _ = s.to.Write(s.held)
	}
	s.held = nil
}

func (d *Docker) StopContainer(ctx context.Context, ref DockerRef, graceSeconds int) error {
	if ref.ID == "" || graceSeconds < 0 || graceSeconds > 10 {
		return errors.New("invalid exact Docker stop")
	}
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil || !present {
		return err
	}
	if !value.State.Running && !value.State.Paused && !slices.Contains([]string{"restarting", "removing"}, value.State.Status) {
		return nil
	}
	stopErr := d.containerMutation(ctx, http.MethodPost, ref.ID, "/stop?t="+strconv.Itoa(graceSeconds))
	value, present, err = d.InspectContainer(ctx, ref)
	if err == nil && (!present || !value.State.Running && !value.State.Paused && slices.Contains([]string{"exited", "dead"}, value.State.Status)) {
		return nil
	}
	return errors.Join(errors.New("Docker workload stop remains unconfirmed"), stopErr, err)
}

func (d *Docker) RemoveContainer(ctx context.Context, ref DockerRef) error {
	if ref.ID == "" {
		return errors.New("Docker removal requires immutable container ID")
	}
	_, present, err := d.InspectContainer(ctx, ref)
	if err != nil || !present {
		return err
	}
	removeErr := d.containerMutation(ctx, http.MethodDelete, ref.ID, "?force=true")
	_, present, err = d.InspectContainer(ctx, ref)
	if err == nil && !present {
		return nil
	}
	return errors.Join(errors.New("Docker container cleanup remains pending"), removeErr, err)
}

// ExecRead and CopyArchive return bounded private evidence. Callers supply a
// release-owned command/path, never a request's executable or extraction target.
func (d *Docker) ExecRead(ctx context.Context, ref DockerRef, limit int, command ...string) ([]byte, error) {
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil {
		return nil, dockerUnanswered{errors.Join(errors.New("Docker evidence source unavailable"), err)}
	}
	if ref.ID == "" || !present || !value.State.Running || value.State.Paused || len(command) == 0 {
		return nil, errors.New("Docker evidence source unavailable")
	}
	return d.output(ctx, limit, append([]string{"container", "exec", ref.ID}, command...)...)
}

// ErrDockerUnanswered marks a call that failed because Docker itself did not answer, not because
// of anything Docker reported about the container. A caller that polls may wait such a miss out.
// A call that ran out of time carries context.DeadlineExceeded instead.
var ErrDockerUnanswered = errors.New("Docker did not answer")

// dockerUnanswered keeps its error's text and adds ErrDockerUnanswered to its chain.
type dockerUnanswered struct{ error }

func (e dockerUnanswered) Unwrap() []error { return []error{e.error, ErrDockerUnanswered} }

// ExecApply runs one release-owned, fixed-argv command in a running helper
// container for its effect rather than its output. Network topology updates
// and filesystem retirement use it with exact custody receipts. It carries
// ExecRead's guards: an immutable container, running and unpaused, never an argv
// a request supplied. A non-zero exit retains custody for reconciliation.
func (d *Docker) ExecApply(ctx context.Context, ref DockerRef, command ...string) error {
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil || ref.ID == "" || !present || !value.State.Running || value.State.Paused || len(command) == 0 {
		return errors.Join(errors.New("Docker helper unavailable for a host mutation"), err)
	}
	_, err = d.output(ctx, 4096, append([]string{"container", "exec", ref.ID}, command...)...)
	return err
}

func (d *Docker) CopyArchive(ctx context.Context, ref DockerRef, source string, limit int) ([]byte, error) {
	if ctx == nil || limit <= 0 || limit > 4<<20 {
		return nil, errors.New("invalid bounded Docker archive read")
	}
	ctx, cancel := context.WithTimeout(ctx, dockerArchiveTimeout)
	defer cancel()
	_, present, err := d.InspectContainer(ctx, ref)
	if err != nil || !dockerHexID(ref.ID) || !present || !strings.HasPrefix(source, "/") || strings.ContainsAny(source, "\x00\r\n") {
		return nil, errors.Join(errors.New("Docker retained evidence source unavailable"), err)
	}
	// docker cp CONTAINER:path - streams this same tar response. Keep it bounded
	// and private; the caller validates its release-owned archive contents.
	response, err := d.daemonRequest(ctx, http.MethodGet, "/containers/"+ref.ID+"/archive?path="+url.QueryEscape(source))
	if err != nil {
		return nil, errors.Join(errors.New("Docker archive read failed"), ctx.Err())
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("Docker archive unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errors.Join(errors.New("Docker archive exceeded its bound or was incomplete"), ctx.Err())
	}
	if err := d.Verify(ctx); err != nil {
		return nil, err
	}
	return data, nil
}

// DockerFile is one regular file's identity inside an image: what the runtime
// reports for it plus the SHA-256 of its bytes. Only these facts survive the
// read, so comparing two of them compares the files themselves.
type DockerFile struct {
	Mode   int64
	Size   int64
	SHA256 string
}

// maxDockerFileEvidence bounds ONE file read. The pinned client entry points are
// large native binaries, so the bound is the file's size, not a retained buffer.
const maxDockerFileEvidence = 1 << 30

// fileEvidenceTimeout covers copying one such binary out of a cold image.
const fileEvidenceTimeout = 5 * time.Minute

// FileDigest identifies one regular file inside a container that was created and
// NEVER started: `container cp` streams that one path's tar entry out, and only
// its mode, size and digest are kept. Nothing in the image runs — a tampered
// image must never be the thing asked to describe itself. Anything but a single
// regular file (a symlink, a directory, a hard link, a second entry) is refused
// rather than summarized: those are exactly how a replaced file hides.
func (d *Docker) FileDigest(ctx context.Context, ref DockerRef, source string, limit int64) (DockerFile, error) {
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil || ref.ID == "" || !present || value.State.Running || !strings.HasPrefix(source, "/") ||
		strings.ContainsAny(source, "\x00\r\n") || limit <= 0 || limit > maxDockerFileEvidence {
		return DockerFile{}, errors.Join(errors.New("Docker file evidence source unavailable"), err)
	}
	var file DockerFile
	err = d.read(ctx, fileEvidenceTimeout, func(stream io.Reader) error {
		reader := tar.NewReader(stream)
		header, err := reader.Next()
		if err != nil {
			return errors.New("no file was copied out")
		}
		if header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > limit {
			return errors.New("the path is not one ordinary file of a readable size")
		}
		digest := sha256.New()
		copied, err := io.Copy(digest, reader)
		if err != nil || copied != header.Size {
			return errors.New("the file could not be read whole")
		}
		if _, err := reader.Next(); !errors.Is(err, io.EOF) {
			return errors.New("the path copied out more than one entry")
		}
		file = DockerFile{Mode: header.Mode, Size: header.Size, SHA256: hex.EncodeToString(digest.Sum(nil))}
		return nil
	}, "container", "cp", ref.ID+":"+source, "-")
	if err != nil {
		return DockerFile{}, err
	}
	return file, nil
}

// DockerTree is the digest of the exact archive Docker returns for one image
// directory. The archive includes paths, metadata, links and file bytes, so any
// change below the directory changes this value without running the image.
type DockerTree struct {
	Size   int64
	SHA256 string
}

const maxDockerTreeEvidence = 4 << 30

func (d *Docker) TreeDigest(ctx context.Context, ref DockerRef, source string, limit int64) (DockerTree, error) {
	value, present, err := d.InspectContainer(ctx, ref)
	if err != nil || ref.ID == "" || !present || value.State.Running || !strings.HasPrefix(source, "/") ||
		strings.ContainsAny(source, "\x00\r\n") || limit <= 0 || limit > maxDockerTreeEvidence {
		return DockerTree{}, errors.Join(errors.New("Docker tree evidence source unavailable"), err)
	}
	var tree DockerTree
	err = d.read(ctx, 10*time.Minute, func(stream io.Reader) error {
		digest := sha256.New()
		size, copyErr := io.Copy(digest, io.LimitReader(stream, limit+1))
		if copyErr != nil || size == 0 || size > limit {
			return errors.New("the directory could not be read within its size limit")
		}
		tree = DockerTree{Size: size, SHA256: hex.EncodeToString(digest.Sum(nil))}
		return nil
	}, "container", "cp", ref.ID+":"+source, "-")
	return tree, err
}

// maxDockerImageLayers bounds one chain. Docker's own limit is far lower; an
// image claiming more is not one this host built.
const maxDockerImageLayers = 256

// ImageLayers returns an image's ID and its ordered rootfs layer chain. The
// chain is the only proof of derivation the runtime can give: a derived image's
// chain STARTS with its base's, and a `FROM` line is a claim, not evidence.
func (d *Docker) ImageLayers(ctx context.Context, name string) (string, []string, error) {
	value, err := d.inspectImageJSON(ctx, name)
	if err != nil {
		return "", nil, err
	}
	image := struct {
		ID     string
		Layers []string
	}{value.ID, value.RootFS.Layers}
	if len(image.Layers) == 0 || len(image.Layers) > maxDockerImageLayers || !dockerImageProjectionFits(image) {
		return "", nil, errors.New("invalid Docker image observation")
	}
	for _, layer := range image.Layers {
		if !strings.HasPrefix(layer, "sha256:") || !dockerHexID(strings.TrimPrefix(layer, "sha256:")) {
			return "", nil, errors.New("invalid Docker image observation")
		}
	}
	return image.ID, image.Layers, nil
}
