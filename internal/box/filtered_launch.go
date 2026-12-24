package box

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// filteredControlTimeout bounds one exact-owned runtime control call (create,
// start, inspect). It is generous on purpose: these calls carry a box's whole
// mount set, and a loaded host makes a slow create look like a broken one. It is
// the runtime's own bound on a create, so that bound can never cut this one short.
const filteredControlTimeout = runtime.DockerCreateTimeout

func networkMount(kind, source, target string, readonly bool) string {
	fields := []string{"type=" + kind, "source=" + source, "target=" + target}
	if readonly {
		fields = append(fields, "readonly")
	}
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	_ = writer.Write(fields)
	writer.Flush()
	return strings.TrimSuffix(buffer.String(), "\n")
}

// together runs launch steps that do not depend on each other at once, and returns only when every
// one has: a step that fails does not abandon its sibling mid-request, because a runtime call already
// sent must settle before cleanup can know what the daemon holds.
func together(ctx context.Context, steps ...func() error) error {
	errs, panics := make([]error, len(steps)), make([]any, len(steps))
	var running sync.WaitGroup
	for i, step := range steps {
		running.Go(func() {
			// A panic belongs to the launch: raised again there, it still unwinds through the run's
			// deferred teardown instead of ending the process with the gateway left running.
			defer func() {
				if r := recover(); r != nil {
					panics[i] = fmt.Sprintf("%v\n\n%s", r, debug.Stack())
				}
			}()
			errs[i] = step()
		})
	}
	running.Wait()
	for _, p := range panics {
		if p != nil {
			panic(p)
		}
	}
	// One interrupt, or one daemon fault, can fail every step the same way: name it once, and keep
	// every failure that differs.
	var kept []error
	for _, err := range errs {
		if err != nil && !slices.ContainsFunc(kept, func(prior error) bool { return sameFailure(ctx, prior, err) }) {
			kept = append(kept, err)
		}
	}
	return errors.Join(kept...)
}

// sameFailure reports whether two step errors say the same thing: the same text, or both the launch's
// own interrupt.
func sameFailure(ctx context.Context, a, b error) bool {
	if a.Error() == b.Error() {
		return true
	}
	interrupted := ctx.Err()
	return interrupted != nil && errors.Is(a, interrupted) && errors.Is(b, interrupted)
}

// markUnfinished records that role's create request may have reached the daemon without an answer,
// as when its client timed out under load. Docker can still finish such a create afterwards, so until
// cleanup or recovery finds the resource by name and removes it, not finding it proves nothing. The
// run's record carries the mark past this process: recovery runs after it has exited, possibly while
// Docker is still finishing the create.
func (f *filteredExecution) markUnfinished(role string) error {
	f.mu.Lock()
	if f.unfinished == nil {
		f.unfinished = map[string]bool{}
	}
	f.unfinished[role] = true
	f.mu.Unlock()
	// The create's own context has usually run out by now.
	ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
	defer cancel()
	return f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
		return f.store.RecordUnfinishedCreate(ctx, r.ID, r.Revision, role, time.Now())
	})
}

// runID is this run's ID. Launch steps run side by side, and one whose create lost its answer rewrites
// f.record through markUnfinished, so even this unchanging field is read under the lock.
func (f *filteredExecution) runID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.record.ID
}

func (f *filteredExecution) createUnfinished(role string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unfinished[role]
}

func (f *filteredExecution) createVolume(ctx context.Context, role string) error {
	ctx, cancel := context.WithTimeout(ctx, filteredControlTimeout)
	defer cancel()
	if err := f.store.AuthorizeLaunch(ctx, f.runID(), role); err != nil {
		return err
	}
	if _, err := f.docker.CreateVolume(ctx, f.createRef(role)); err != nil {
		if !errors.Is(err, runtime.ErrDockerCreateNotAttempted) {
			err = errors.Join(err, f.markUnfinished(role))
		}
		return err
	}
	// A volume made just as the caller gave up still stops the launch; cleanup finds it by name.
	return ctx.Err()
}

// createContainer creates role's container under the run's fixed name and labels. Cleanup and
// recovery find it by that name whatever this call's outcome, so nothing is recorded first; a create
// with no outcome is marked unfinished, so neither takes its absence as proof.
func (f *filteredExecution) createContainer(ctx context.Context, role, image string, options, command []string) error {
	ctx, cancel := context.WithTimeout(ctx, filteredControlTimeout)
	defer cancel()
	if err := f.store.AuthorizeLaunch(ctx, f.runID(), role); err != nil {
		return err
	}
	create := f.docker.CreateContainer
	if role == "agent" && f.filesystem != nil {
		if err := f.filesystem.consumer(f.createRef(role)); err != nil {
			return err
		}
		create = f.filesystem.create
	}
	id, createErr := create(ctx, runtime.DockerCreate{Ref: f.createRef(role), Image: image, Options: options, Command: command})
	if id == "" {
		if runtime.DockerCreateLeftNothing(createErr) {
			return createErr
		}
		return errors.Join(createErr, errors.New("network container creation outcome is unknown"), f.markUnfinished(role))
	}
	f.mu.Lock()
	f.ids[role] = id
	f.mu.Unlock()
	if createErr != nil {
		return createErr
	}
	// A stop that landed while the create ran lets the create finish (runtime.settleCreate), so the
	// container is known by its ID and cleanup removes exactly it. Checking it now would only fail on
	// the cancelled context, and read as a fault of the container.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.verifyContainer(ctx, role, image, options); err != nil {
		return err
	}
	return nil
}

// refusedBoxCreate says which settings to check when Docker refused to create the run's own
// container. Docker's reason stays out: a daemon error can hold secrets, and this text is saved
// where the agent can read it.
func refusedBoxCreate(err error) error {
	if !errors.Is(err, runtime.ErrDockerCreateRefused) {
		return err
	}
	if errors.Is(err, runtime.ErrDockerImageMissing) {
		return fmt.Errorf("%w: the image this run uses was removed while the box was starting — run it again", runtime.ErrDockerCreateRefused)
	}
	return fmt.Errorf("%w for this run. Check COOP_MEMORY, COOP_CPUS, COOP_PIDS and COOP_RUN_ARGS, and the box section of .agent/project.yaml", runtime.ErrDockerCreateRefused)
}

func (f *filteredExecution) verifyContainer(ctx context.Context, role, image string, options []string) error {
	value, present, err := f.docker.InspectContainer(ctx, f.ref(role))
	if err != nil || !present {
		return errors.Join(errors.New("restricted workload security state unavailable"), err)
	}
	user, network := f.agentIdentity.user(), "container:"+f.ref("controller").ID
	if role == "guard" {
		user = "65532:65532"
	} else if role == "controller" {
		user, network = "0:65532", "bridge"
	}
	capabilities := len(value.CapAdd) == 0
	if role == "controller" {
		if hostname := f.native.hostname(); hostname != "" {
			options = append(options, "--hostname", hostname)
		}
		capabilities = len(value.CapAdd) == 1 && strings.TrimPrefix(value.CapAdd[0], "CAP_") == "NET_ADMIN"
	}
	nnp := slices.Contains(value.SecurityOpt, "no-new-privileges") || slices.Contains(value.SecurityOpt, "no-new-privileges=true")
	if value.Image != image || value.User != user || value.NetworkMode != network || value.Privileged || value.AutoRemove ||
		value.RestartPolicy != "no" || value.RestartCount != 0 || value.PidMode != "" || value.UsernsMode != "" ||
		value.IpcMode != "" && value.IpcMode != "private" || value.CgroupnsMode != "" && value.CgroupnsMode != "private" ||
		len(value.CapDrop) == 0 || slices.ContainsFunc(value.CapDrop, func(cap string) bool { return cap != "ALL" }) ||
		!capabilities || !nnp || role != "agent" && !value.ReadonlyRootfs ||
		value.State.Status != "created" || !value.State.StartedAt.IsZero() {
		return errors.New("restricted workload security state does not match its launch contract")
	}
	if err := verifyFilteredLimits(value, options); err != nil {
		return err
	}
	return verifyNetworkMounts(value.Mounts, value.Tmpfs, options)
}

// Check the daemon's created container before starting it. Only compare limits
// Coop set. A runtime may supply defaults when an option was omitted.
func verifyFilteredLimits(value runtime.DockerContainer, options []string) error {
	for i := 0; i < len(options); i++ {
		flag := options[i]
		switch flag {
		case "--init", "-i", "-t", "-it", "--read-only", "--no-healthcheck":
			continue
		}
		// Other options in runtime.validDockerCreateOptions take one
		// value, which can itself look like a flag.
		i++
		if i == len(options) {
			return errors.New("incomplete restricted workload option")
		}
		switch flag {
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
		case "--shm-size":
			if value.ShmSize <= 0 || fmt.Sprint(value.ShmSize) != options[i] {
				return errors.New("restricted workload /dev/shm size differs from the plan")
			}
		}
	}
	return nil
}

func (f *filteredExecution) startHelper(ctx context.Context, role string) error {
	if role == "guard" {
		if err := f.checkCredentialBrokerBinding(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, filteredControlTimeout)
	defer cancel()
	if err := f.store.AuthorizeLaunch(ctx, f.runID(), role); err != nil {
		return err
	}
	var ports []int
	if role == "controller" {
		for _, s := range f.servePlan {
			if s.Published {
				ports = append(ports, s.bound())
			}
		}
	}
	return refusedHelperStart("the network "+role, ports, f.docker.StartContainer(ctx, f.ref(role)))
}

// helperStartFailure is a failed start of a container coop runs beside the box, said as the
// operation that failed and what to run next. The cause stays reachable for errors.Is.
type helperStartFailure struct {
	text  string
	cause error
}

func (e *helperStartFailure) Error() string { return e.text }
func (e *helperStartFailure) Unwrap() error { return e.cause }

// refusedHelperStart names the helper whose start failed and says which of three things happened:
// Docker refused it over a host port (ports are the ones this helper publishes, from coop's own
// plan), Docker refused it for a reason coop does not repeat, or Docker never confirmed it. Docker's
// own words stay out: a daemon error can hold secrets, and this text is saved where the agent can
// read it. A stop by the person keeps its own error, and so does anything that failed before Docker
// was asked, with the helper's name in front.
func refusedHelperStart(what string, ports []int, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	var lines []string
	switch {
	case errors.Is(err, runtime.ErrDockerStartRefused) && errors.Is(err, runtime.ErrDockerPortTaken) && len(ports) > 0:
		names, check := make([]string, len(ports)), "lsof"
		for i, port := range ports {
			names[i] = fmt.Sprint(port)
			check += fmt.Sprintf(" -iTCP:%d", port)
		}
		held := "Host port " + names[0] + " is already in use."
		if len(names) > 1 {
			held = "One of host ports " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1] + " is already in use."
		}
		lines = []string{"Docker refused to start " + what + ".", held + " Nothing started.",
			"See what uses it: " + check + " -sTCP:LISTEN", "Then run the command again."}
	case errors.Is(err, runtime.ErrDockerStartRefused):
		lines = []string{"Docker refused to start " + what + ". Nothing started.", "Run the command again."}
	case errors.Is(err, runtime.ErrDockerOutcomeUnknown):
		lines = []string{"Docker did not confirm the start of " + what + ".",
			"See what is running: coop net runs", "Remove what it left: coop net recover"}
	default:
		return fmt.Errorf("start %s: %w", what, err)
	}
	return &helperStartFailure{text: strings.Join(lines, "\n"), cause: err}
}

func (f *filteredExecution) helperOptions(role string) []string {
	options := []string{"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--memory", "256m", "--pids-limit", "64", "--log-driver", "local", "--log-opt", "max-size=1m", "--log-opt", "max-file=2",
		"--mount", networkMount("bind", f.config, networkgateway.LaunchConfigPath, true)}
	if role == "controller" {
		// The controller owns the namespace the agent runs in, so a published
		// serve port has to be published HERE. The agent still has no runtime
		// authority of its own; it only inherits the namespace.
		options = append(options, "--user", "0:65532", "--cap-add", "NET_ADMIN", "--network", "bridge",
			"--mount", networkMount("volume", f.ref("ipc").Name, "/ipc", false))
		options = append(options, f.native.pinArgs()...) // the agent shares this namespace's /etc/hosts
		return append(options, f.publish...)
	}
	options = append(options, "--user", "65532:65532", "--network", "container:"+f.ref("controller").ID,
		"--mount", networkMount("volume", f.ref("ipc").Name, "/ipc", true),
		"--mount", networkMount("volume", f.ref("observations").Name, networkgateway.ObservationDirectory, false),
		"--tmpfs", "/private:rw,nosuid,nodev,noexec,uid=65532,gid=65532,mode=0700,size=16m")
	if f.broker != nil {
		options = append(options, "--mount", networkMount("bind", f.broker.configPath, networkgateway.CredentialBrokerPath, true))
		options = append(options, f.broker.usageMount...)
	}
	if f.native != nil {
		options = append(options, "--mount", networkMount("bind", f.native.dir, networkgateway.NativePrivateDirectory, true))
		options = append(options, f.native.usageMount()...)
		options = append(options, f.native.localMount()...)
	}
	return options
}

func (f *filteredExecution) observe(ctx context.Context) (networkview.Snapshot, error) {
	data, err := f.docker.ExecRead(ctx, f.ref("guard"), networkgateway.MaxSnapshotBytes, "/usr/local/bin/coop-net", "snapshot")
	if err != nil {
		return networkview.Snapshot{}, err
	}
	return f.readObservation(data)
}

func (f *filteredExecution) readObservation(data []byte) (networkview.Snapshot, error) {
	if len(data) > networkgateway.MaxSnapshotBytes || bytes.Count(data, []byte{'\n'}) != 1 || !bytes.HasSuffix(data, []byte{'\n'}) {
		return networkview.Snapshot{}, errors.New("network observation framing is invalid")
	}
	identity := f.identity
	if !identity.Valid() {
		// The first clock identity comes from our exact trusted guard, not the
		// host kernel (Docker Desktop has a separate boot clock).
		var first networkgateway.RuntimeObservation
		f.mu.Lock()
		runID, epoch := f.record.ID, f.record.Epoch
		f.mu.Unlock()
		if json.Unmarshal(data, &first) != nil || !first.Identity.Valid() || first.Identity.RunID != runID ||
			first.Identity.Epoch != epoch || first.Identity.PolicyFingerprint != f.policy.Fingerprint {
			return networkview.Snapshot{}, errors.New("network observation identity is invalid")
		}
		identity = first.Identity
	}
	value, err := networkgateway.ReadObservation(bytes.NewReader(data), identity)
	if err != nil || value.Network.Sequence == 0 || value.Network.Mode != f.policy.Mode {
		return networkview.Snapshot{}, errors.New("network observation identity is invalid")
	}
	f.identity = identity
	return value.Network, nil
}

func (f *filteredExecution) ready(ctx context.Context) error {
	if _, err := f.docker.ExecRead(ctx, f.ref("guard"), 4096, "/usr/local/bin/coop-net", "probe"); err != nil {
		return err
	}
	snapshot, err := f.observe(ctx)
	if err != nil {
		return err
	}
	if snapshot.Terminal || snapshot.Availability != "available" || snapshot.Health.Enforcer.Status != "ready" ||
		snapshot.Health.Gateway.Status != "ready" || snapshot.Health.Collector.Status != "ready" || snapshot.Health.Resolver.Status != "ready" {
		return errors.New("network enforcement or observation is not ready")
	}
	return f.accept(ctx, snapshot)
}

func (f *filteredExecution) waitReady(caller context.Context) error {
	ctx, cancel := context.WithTimeout(caller, filteredControlTimeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		probe, stop := context.WithTimeout(ctx, 3*time.Second)
		err := f.ready(probe)
		stop()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			// A caller that stopped the run (an editor session retiring a warm box) cut the wait
			// short: that is an interruption, not a gateway that failed to start.
			if errors.Is(caller.Err(), context.Canceled) {
				return setupCanceled{step: "the network gateway was ready", cause: caller.Err()}
			}
			return errors.Join(errors.New("network gateway did not become ready; no agent started"), ctx.Err())
		case <-ticker.C:
		}
	}
}

// prepareRuntime starts only release-owned network helpers. It can overlap
// filesystem admission; services and workload execution remain behind both checks.
func (f *filteredExecution) prepareRuntime(ctx context.Context) error {
	if f.runtimePrepared {
		return nil
	}
	gateway := f.record.GatewayImage
	if err := together(ctx,
		func() error { return f.createVolume(ctx, "ipc") },
		func() error { return f.createVolume(ctx, "observations") },
	); err != nil {
		return err
	}
	if err := f.createContainer(ctx, "controller", gateway, f.helperOptions("controller"), []string{"controller"}); err != nil {
		return err
	}
	// The guard joins the controller's network namespace, which must exist when the guard is created
	// but run only when the guard starts — so the guard's creation overlaps the controller's start.
	guardOptions := f.helperOptions("guard")
	if err := together(ctx,
		func() error {
			// The internal service network is attached before the controller runs.
			// Its fixed alias is the only route prepared services get to approved TLS.
			if f.servicesNet != "" {
				attach, stop := context.WithTimeout(ctx, filteredControlTimeout)
				err := f.docker.ConnectNetwork(attach, f.servicesNet, f.ref("controller"), filteredServiceProxyAlias)
				stop()
				if err != nil {
					return err
				}
			}
			return f.startHelper(ctx, "controller")
		},
		func() error { return f.createContainer(ctx, "guard", gateway, guardOptions, []string{"guard"}) },
	); err != nil {
		return err
	}
	if err := f.startHelper(ctx, "guard"); err != nil {
		return err
	}
	if err := f.waitReady(ctx); err != nil {
		return err
	}
	// The uses: networks join only now, with the gateway's rules in force: from its first packet
	// on a pair network, the namespace admits only the uses: routes there. Those routes sit ahead of
	// the protected drop, so the box starts only once every network they name is joined as planned:
	// without one, the agent's packets to a producer's address would leave by the default route.
	controller := f.ref("controller")
	failed := f.uses.attach(func(network string, address netip.Addr, aliases ...string) error {
		attach, stop := context.WithTimeout(ctx, filteredControlTimeout)
		defer stop()
		return f.docker.ConnectNetworkAt(attach, network, controller, address, aliases...)
	}, func(network usesNetwork) bool {
		read, stop := context.WithTimeout(ctx, filteredControlTimeout)
		defer stop()
		return ownServeAddressHeld(read, f.docker, network)
	})
	if len(failed) == 0 {
		verify, stop := context.WithTimeout(ctx, filteredControlTimeout)
		if err := f.uses.verifyJoined(verify, f.docker, controller.ID); err != nil {
			failed = append(failed, err)
		}
		stop()
	}
	if len(failed) > 0 {
		return errors.Join(append([]error{errors.New("a filtered box starts only on every uses: network its gateway admits, and this one could not join them")}, failed...)...)
	}
	f.uses.hold.start(f.docker, controller)
	f.runtimePrepared = true
	return nil
}

// launch never returns with a running observation goroutine. Its caller always
// performs exact daemon cleanup, including when attachment or setup was canceled.
func (f *filteredExecution) launch(ctx context.Context, spec RunSpec, options []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := f.prepareRuntime(ctx); err != nil {
		return -1, err
	}
	projectRepo := spec.ActivityRepo
	if projectRepo == "" {
		projectRepo = spec.Repo
	}
	if projectRepo == "" {
		projectRepo = f.record.Project // trusted execution record; synthetic/recovery launches may omit RunSpec.Repo
	}
	if f.preparedServices != nil && !f.preparedServices.joined {
		startCtx, unlock, err := beginServiceStart(ctx, f.preparedServices.runtime, serviceStartRepo(spec, projectRepo), ComposeProjectFor(spec.Repo, runServiceOwner(spec)), spec, f.sections)
		if err != nil {
			return -1, err
		}
		err = f.preparedServices.start(startCtx)
		unlock()
		if err != nil {
			return -1, err
		}
	}
	if err := f.preparedServices.check(ctx, f.docker, f.servicesNet, ComposeProjectFor(spec.Repo, runServiceOwner(spec))); err != nil {
		return -1, err
	}
	if err := f.reconcileTopology(ctx); err != nil {
		return -1, err
	}
	if err := f.checkBindings(); err != nil {
		return -1, err
	}
	revalidate := f.mountRevalidate
	if revalidate == nil {
		revalidate = func() error { return nil }
	}
	unlockMounts, err := enterAuthorityMountWindow(ctx, projectRepo, spec.Repo, f.sections, revalidate)
	if err != nil {
		return -1, err
	}
	if spec.HandshakeOnly {
		// The window keeps out a first approval while a box can replace project paths, and this one
		// can replace none. It stays open: that approval may be the very thing this box waits for.
		unlockMounts()
	} else {
		defer spec.noteLaunchHeld(projectRepo, unlockMounts)()
	}
	options = append(slices.Clone(options), "--user", f.agentIdentity.user(), "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--network", "container:"+f.ref("controller").ID)
	options = append(options, f.serveEnv...)
	options = append(options, f.serviceEnv...)
	options = append(options, f.usesEnv...)
	command := spec.Cmd
	if f.filesystem != nil {
		options, command, err = f.filesystem.guarded(ctx, f.image, command, options)
		if err != nil {
			return -1, err
		}
	}
	if spec.OnSetupStep != nil {
		spec.OnSetupStep("container")
	}
	if err := f.createContainer(ctx, "agent", f.image, options, command); err != nil {
		return -1, refusedBoxCreate(err)
	}
	// Both final checks observe the same stopped workload. Join them before
	// granting execution; neither successful check can start it on its own.
	if err := together(ctx, func() error {
		if f.filesystem != nil {
			return f.filesystem.verify(ctx, f.ref("agent"), f.image)
		}
		return nil
	}, func() error {
		if err := f.waitReady(ctx); err != nil {
			return err
		}
		if err := f.reconcileTopology(ctx); err != nil {
			return err
		}
		return f.checkBindings()
	}); err != nil {
		return -1, err
	}
	if err := f.store.AuthorizeLaunch(ctx, f.record.ID, "agent"); err != nil {
		return -1, err
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- f.watch(run, cancel)
	}()
	if spec.OnRuntimeLaunch != nil {
		spec.OnRuntimeLaunch()
	}
	f.startAttempted = true
	code, runErr := f.docker.StartAttached(run, f.ref("agent"), stdin, stdout, stderr, func() error {
		f.mu.Lock()
		f.mainStarted = true
		f.mu.Unlock()
		return f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
			return f.store.RecordWorkloadStarted(run, r.ID, r.Revision)
		})
	})
	cancel()
	watchErr := <-watchDone
	if watchErr != nil && errors.Is(runErr, context.Canceled) {
		// The watch stopped the workload, so its cancellation is a consequence. Leading with it
		// made a loop attempt read only "context canceled" when the gateway had failed closed.
		runErr = nil
	}
	outcome := errors.Join(watchErr, runErr)
	// An interrupt is not a fault to describe twice: the workload and the watcher both stop on the
	// same cancellation, and "context canceled context canceled" tells a person nothing. Cleanup
	// still runs after this returns, so the box and its gateway are gone either way.
	if ctx.Err() != nil && errors.Is(outcome, context.Canceled) {
		return code, interruptedRun{}
	}
	return code, outcome
}

// The packet filter stays in force while Coop tolerates a lost gateway probe: the host's watch grants
// nothing, and the kernel refuses whatever the guard has not admitted. A probe that `coop-net watch`
// answered with a failure ends the run after gatewayProbeFailureLimit in a row. A probe Docker did not
// answer (its call timed out, or its daemon did not respond) says nothing about the gateway, and a
// loaded host can leave Docker that slow for a minute or more, so those misses end the run only once
// probes have failed for gatewayDockerPatience of the host's run time. Docker can also leave probes
// unanswered in moments around a sleep, and Go's monotonic clock, which times the patience, stops
// while the host sleeps (mach_absolute_time on darwin, CLOCK_MONOTONIC on linux): those moments
// would add up over a night and end every filtered box just after the wake. So a sleep, seen as more
// wall time between two turns than a turn takes awake, starts Docker's patience again. Vars so a
// test need not wait this long.
var (
	gatewayWatchTick      = time.Second
	gatewayProbeTimeout   = 6 * time.Second
	gatewayDockerPatience = 3 * time.Minute
)

const gatewayProbeFailureLimit = 3

// dockerUnanswered reports whether a probe failed only on Docker's side: it did not answer in time,
// or its client failed without running `coop-net watch` to the end. Only that command's own
// WatchDownStatus, or a guard Docker reports as not running, says the gateway is down.
func dockerUnanswered(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, runtime.ErrDockerUnanswered) {
		return true
	}
	status := runtime.ExitStatus(err)
	return status != 0 && status != networkgateway.WatchDownStatus
}

func (f *filteredExecution) watch(ctx context.Context, cancel context.CancelFunc) error {
	ticker := time.NewTicker(gatewayWatchTick)
	defer ticker.Stop()
	wall := f.wallClock
	if wall == nil {
		wall = func() int64 { return time.Now().UnixNano() }
	}
	// Awake, a turn takes at most its tick, a topology update with its record, and the probe. More than
	// twice that in wall time between two turns, a margin for a loaded host, means the host slept.
	sleepGap := 2 * (gatewayWatchTick + 2*filteredTopologyTimeout + gatewayProbeTimeout)
	var unanswered, reported int // probes failed in a row: Docker did not answer; they said the gateway is down
	var failingSince time.Time   // the start of Docker's patience: the first failure, or the first after a sleep
	turned := wall()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := f.reconcileTopology(ctx); err != nil {
			if ctx.Err() != nil {
				return nil // the run ended during the update; the cancellation is not a protection failure
			}
			cancel()
			return err // an envelope that cannot follow the topology is not a slow probe
		}
		// One exec answers both the liveness probe and the observation: `coop-net watch` exits non-zero
		// only when the probe fails, and prints the snapshot when it could read one.
		probe, stop := context.WithTimeout(ctx, gatewayProbeTimeout)
		data, err := f.docker.ExecRead(probe, f.ref("guard"), networkgateway.MaxSnapshotBytes, "/usr/local/bin/coop-net", "watch")
		prior := turned
		turned = wall()
		if err != nil {
			stop()
			if ctx.Err() != nil {
				return nil
			}
			// A sleep forgives only Docker's silence: a probe that said the gateway is down still counts.
			slept := time.Duration(turned-prior) > sleepGap
			if slept {
				unanswered = 0
			}
			if slept || unanswered+reported == 0 {
				failingSince = time.Now()
			}
			if dockerUnanswered(err) {
				unanswered++
			} else {
				reported++
			}
			if reported < gatewayProbeFailureLimit && time.Since(failingSince) < gatewayDockerPatience {
				continue // nft remains fail-closed while bounded observation retries run
			}
			cancel()
			return gatewayLivenessLost(unanswered+reported, f.record.ID, err)
		}
		unanswered, reported = 0, 0
		// Observation loss is not permission to open networking, nor an
		// implicit stop-on-audit-loss policy. Retain the last producer time so
		// readers can report stale/unavailable evidence without inventing zeros.
		if len(data) > 0 {
			if snapshot, observeErr := f.readObservation(data); observeErr == nil {
				_ = f.accept(probe, snapshot)
			}
		}
		stop()
	}
}

// gatewayLivenessLost is how a run the watch ended reads. The loop shows only the first line, so that
// line names the run's record, which says why the gateway stopped (the guard's own stop reason, such
// as a proxy readiness check that kept timing out); the failed probe follows on the next line.
func gatewayLivenessLost(failed int, run string, err error) error {
	return fmt.Errorf("the network gateway failed %d liveness checks in a row, so co:op ended the attempt; coop net inspect %s shows why.\n%w",
		failed, networkreport.ShortID(run), err)
}

// filteredTopologyTimeout bounds one reconciliation: the daemon's network
// inventory plus one kernel set update in the controller.
const filteredTopologyTimeout = 3 * time.Second

// reconcileTopology keeps the run's protection envelope equal to the host's live
// topology. The envelope is inventoried at launch — this host's addresses plus
// every subnet and gateway the runtime holds — and rendered into the
// controller's protected4 set, which the kernel refuses before any grant. But
// topology moves while a run lives: every other filtered run creates its own
// Docker network (a subnet, a gateway, on OrbStack a host address too), a VPN
// adds an interface. Ending the run on that, as this once did, made two filtered
// runs kill each other in a loop — each respawn created the network that tripped
// the other's watch. Instead the grown inventory is re-rendered into the live
// kernel set — the one host mutation a run makes after launch — then kept in
// f.protected and the execution record, so the addresses are refused from that
// moment and a later `why` can say so. Growth is monotone: an address that
// disappears keeps its denial. What cannot be reconciled still ends the run: an
// unreadable or empty host inventory, an envelope past the qualified cap, a
// refused kernel update. The message names the address either way, because
// "topology changed" alone leaves an operator with nothing to look at.
func (f *filteredExecution) reconcileTopology(ctx context.Context) error {
	inventory := f.hostAddresses
	if inventory == nil {
		inventory = filteredHostAddresses
	}
	host, err := inventory()
	if err != nil {
		return err
	}
	// Interface GC can remove an address without weakening the original deny
	// set. Keep that set installed; only new addresses need work. Never advance
	// the baseline to a smaller inventory.
	if len(host) == 0 {
		return errors.New("protected host topology is empty; start a new network execution")
	}
	ctx, cancel := context.WithTimeout(ctx, filteredTopologyTimeout)
	defer cancel()
	// A daemon that cannot answer right now is not topology drift: reconcile the
	// host inventory alone — all this watch ever covered — and let the next tick
	// see the runtime's networks.
	networks, _ := f.docker.Networks(ctx)
	protected, _, err := filteredProtectedAddresses(networks, func() ([]netip.Prefix, error) { return host, nil })
	if err != nil {
		return err
	}
	var added []netip.Prefix
	kernel := false
	for _, prefix := range protected {
		if coveredBy(f.protected, prefix) {
			continue
		}
		if !prefix.IsValid() || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return fmt.Errorf("host address %s appeared after this run's protected addresses were set and cannot be protected; start the run again", prefix)
		}
		added = append(added, prefix)
		// The gateway refuses every IPv6 packet outright, so only IPv4 changes the
		// kernel set; a new IPv6 address is recorded and nothing more.
		kernel = kernel || prefix.Addr().Is4()
	}
	if len(added) == 0 {
		return nil
	}
	if len(f.protected)+len(added) > networkgateway.MaxProtectedRanges {
		return fmt.Errorf("host address %s appeared after this run's protected addresses were set, and the envelope cannot grow past %d ranges; start the run again", added[0], networkgateway.MaxProtectedRanges)
	}
	grown := append(slices.Clone(f.protected), added...)
	slices.SortFunc(grown, func(a, b netip.Prefix) int { return strings.Compare(a.String(), b.String()) })
	if kernel {
		if err := f.docker.ExecApply(ctx, f.ref("controller"), "/usr/sbin/nft", protectedSetUpdate(grown)); err != nil {
			return fmt.Errorf("host address %s appeared after this run's protected addresses were set and could not be protected in place (%v); start the run again", added[0], err)
		}
	}
	f.protected = grown
	// Evidence, not enforcement: the kernel already refuses the addresses. Like
	// the periodic snapshot, a failed write leaves the live work alone. The run
	// ending now does not stop it: f.protected covers the addresses from here, so
	// no later tick would record them, and the record would miss what the kernel
	// refuses.
	record, stop := context.WithTimeout(context.WithoutCancel(ctx), filteredTopologyTimeout)
	defer stop()
	_ = f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
		return f.store.RecordProtected(record, r.ID, r.Revision, grown)
	})
	return nil
}

// protectedSetUpdate is the one-transaction nft script that re-renders the
// controller's protected4 set to a grown inventory. Flush and add commit
// together, so the set never has a gap and a refused element leaves it unchanged
// (verified on the pinned nftables 1.0.2). The rendering mirrors initialRules in
// internal/networkgateway/controller.go — the always-refused ranges plus this
// run's inventory, IPv4 only, sorted and deduplicated — and lives HERE because
// that package is embedded in the gateway image: sharing the code would change
// the image every host has qualified, for no change in what runs inside it. nft
// parses its argument as a script, so only canonical prefixes may reach it.
func protectedSetUpdate(protected []netip.Prefix) string {
	var elements []string
	for _, prefix := range egress.ProtectedRanges(protected) {
		if prefix.Addr().Is4() {
			elements = append(elements, prefix.String())
		}
	}
	slices.Sort(elements)
	elements = slices.Compact(elements)
	return "flush set inet coop_net protected4; add element inet coop_net protected4 { " + strings.Join(elements, ", ") + " }"
}

// coveredBy reports whether prefix lies inside one the run already protects; a
// CIDR either nests in another or is disjoint from it, so containment is the
// whole question.
func coveredBy(protected []netip.Prefix, prefix netip.Prefix) bool {
	for _, installed := range protected {
		if installed.Bits() <= prefix.Bits() && installed.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}

// interruptedRun reads as one word to a person and is still a cancellation to code: the loop and
// the session runner both decide what an interrupted attempt means by asking errors.Is.
type interruptedRun struct{}

func (interruptedRun) Error() string { return "interrupted" }

func (interruptedRun) Unwrap() error { return context.Canceled }

// Interrupted reports whether err says only that a run stopped because its context was cancelled:
// the run's own interruption or a setup step the cancellation cut short, alone or joined only with
// each other. Anything else that went wrong, a cleanup on the way out included, makes it false.
func Interrupted(err error) bool {
	switch err := err.(type) {
	case interruptedRun:
		return true
	case setupCanceled:
		return errors.Is(err.cause, context.Canceled)
	case interface{ Unwrap() []error }:
		parts := err.Unwrap()
		return len(parts) > 0 && !slices.ContainsFunc(parts, func(part error) bool { return !Interrupted(part) })
	}
	return false
}
