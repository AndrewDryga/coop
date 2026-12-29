package box

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

// ServiceStart is what one start produced: the resolved service names in Compose order and the
// host ports Compose published for them.
type ServiceStart struct {
	Names []string
	Ports []ServicePort
}

type startedServices struct {
	names  []string
	ports  []ServicePort
	hidden []string
}

func safeServicePaths(paths []string) string {
	safe := make([]string, len(paths))
	for i, path := range paths {
		safe[i] = ui.SafeInline(path)
	}
	return strings.Join(safe, ", ")
}

func startServicesFileContext(ctx context.Context, rt runtime.Runtime, workspace, file, owner, network string, labels map[string]string, stdout, stderr io.Writer, repoReadOnly, noticeHidden bool, review *ServiceStartReview, selected []string, exposedRoots ...string) (startedServices, error) {
	var out startedServices
	err := runServiceStart(ctx, rt, workspace, ComposeProjectFor(workspace, owner), func(ctx context.Context) error {
		var err error
		out, err = startServicesFileOnce(ctx, rt, workspace, file, owner, network, labels, stdout, stderr, repoReadOnly, noticeHidden, review, selected, exposedRoots...)
		return err
	})
	return out, err
}

// beforeComposeSnapshot is where a test swaps a checked path, after validation and before the snapshot.
var beforeComposeSnapshot = func() {}

// serviceFilesystemPrepare is prepareServiceFilesystemStart, unless a test stands in for a start that
// keeps kernel filesystem protection, which needs a real Docker.
var serviceFilesystemPrepare = prepareServiceFilesystemStart

func startServicesFileOnce(ctx context.Context, rt runtime.Runtime, workspace, file, owner, network string, labels map[string]string, stdout, stderr io.Writer, repoReadOnly, noticeHidden bool, review *ServiceStartReview, selected []string, exposedRoots ...string) (out startedServices, result error) {
	if file == "" {
		return startedServices{}, nil
	}
	ctx = withShadowPlans(ctx) // every step of this start reads one shadow plan
	bound, err := rt.FreezeCompose(ctx)
	if err != nil {
		return startedServices{}, fmt.Errorf("bind service launch to Docker daemon: %w", err)
	}
	if review != nil && len(review.Volumes) > 0 {
		endpoint, daemon := bound.ComposeBinding()
		if endpoint != review.Endpoint() || daemon != review.DaemonID() {
			return startedServices{}, errors.New("docker daemon changed after volume review — run 'coop up' again")
		}
	}
	rt = bound
	gate, _ := ctx.Value(gateServiceKey{}).(*GateCheckout)
	if g := gate; g != nil {
		if err := g.bindServices(rt, workspace, owner); err != nil {
			return startedServices{}, err
		}
		if g.stack != nil {
			return g.reuseStack(ctx, rt, file, network)
		}
	}
	if err := refuseRunningServiceWriters(ctx, rt, workspace); err != nil {
		return startedServices{}, &ComposeRefused{Verb: "run", File: filepath.Base(file), Err: err}
	}
	if !repoReadOnly {
		if err := forkspace.PrepareForkObjects(workspace); err != nil {
			return startedServices{}, err
		}
	}
	// coop runs this file on the HOST daemon, so validate it first: an in-box agent may author it
	// (the compose path is not shadowed), but the host refuses anything that reaches outside a
	// repo-scoped, loopback-only container. The specific violation rides out to `coop up` / the
	// auto-up warning, so a refused file names exactly why.
	ctx = context.WithValue(ctx, deferServiceShadowsKey{}, rt.IsDocker() && filesystemProfileCandidate(workspace))
	checkout, err := identifyServiceCheckout(workspace)
	if err != nil {
		return startedServices{}, err
	}
	data, err := serviceComposeDefinition(ctx, file, workspace, repoReadOnly)
	controller, _ := ctx.Value(controllerServicesKey{}).(*config.Config)
	if err == nil && controller != nil {
		err = validateControllerServices(data)
	}
	if err == nil && review != nil {
		err = review.verify(ctx, rt, workspace, file, data)
	}
	if err != nil {
		return startedServices{}, &ComposeRefused{Verb: "run", File: filepath.Base(file), Err: err}
	}
	if gate != nil && gate.mergeSource != nil && len(selected) == 0 && !repoReadOnly && review == nil {
		digest := composeDigest(data)
		defer func() {
			if result != nil || len(out.names) == 0 {
				return
			}
			instances, err := gate.observeStack(ctx, rt, file, out.names)
			if err != nil {
				result = err
				return
			}
			gate.stack = &mergeStack{file: file, digest: digest, network: network, started: out, instances: instances}
		}()
	}
	if rt.AppleReady() {
		return startAppleServices(ctx, rt, checkout, workspace, file, owner, network, labels, stderr, review, selected, data, exposedRoots...)
	}
	args, cleanup, hidden, err := snapshotComposeArgsForStartPinned(ctx, rt, workspace, file, owner, data, selected, review != nil, exposedRoots...)
	if err != nil {
		return startedServices{}, &ComposeRefused{Verb: "run", File: filepath.Base(file), Err: err}
	}
	defer cleanup()
	started := startedServices{hidden: hidden}
	if len(hidden) > 0 && noticeHidden {
		// coop's own channel, NOT the compose writer the caller passed: a box start hands that one a
		// buffer it reads only when compose FAILS, so this notice would be discarded on the very path
		// that needs it. Say it on every start, not just the first — the service that needed the file
		// fails in its own way ("missing BEGIN PRIVATE KEY"), and this is the only line that names the
		// cause and the fix.
		ui.Note("")
		ui.Warn("Services cannot read %s because it looks like a secret. Run `coop up` in a terminal to review eligible read-only files; secret directories and writable binds remain hidden",
			safeServicePaths(hidden))
	}
	// Publish each `expose`d sidecar port to its stable per-workspace host port via a merged
	// override (the base file's `expose` publishes nothing, so this adds the only host mapping).
	var ports []ServicePort
	var services []string
	if controller == nil {
		ports, services = servicePortsWithArgs(ctx, rt, servicePortScope(workspace, owner), args)
	}
	if sp := ports; len(sp) > 0 {
		override, cleanup, err := writeServiceOverride(sp, workspace, exposedRoots...)
		if err != nil {
			return started, err
		}
		defer cleanup()
		args = append(args, "-f", override)
	}
	if len(services) > 0 {
		inFileOrder(services, data)
	} else if services, err = resolvedComposeServices(ctx, rt, args, data, stderr); err != nil {
		return started, err // with Compose's own reason, which the best-effort port reading drops
	}
	if limit, _ := ctx.Value(controllerServiceBudgetKey{}).(int); limit > 0 && len(services) > limit {
		return started, fmt.Errorf("project defines %d Compose services but the job reserved %d", len(services), limit)
	}
	if controller == nil {
		override, cleanup, err := writeUsesServiceOverride(ctx, data, services, workspace, exposedRoots...)
		if err != nil {
			return started, err
		}
		defer cleanup()
		if override != "" {
			args = append(args, "-f", override)
		}
	}
	// A loop's or session's own project names the process whose exit ends it (runServiceLabels).
	if len(labels) > 0 {
		if mark, _ := ctx.Value(markServiceDefinitionKey{}).(bool); mark {
			labels = maps.Clone(labels)
			labels[serviceDefinitionLabel], err = checkout.dockerDefinition(shadowPlansFrom(ctx), workspace, file, data, services)
			if err != nil {
				return started, err
			}
		}
		override, cleanup, err := writeServiceLabelOverride(services, labels, workspace, exposedRoots...)
		if err != nil {
			return started, err
		}
		defer cleanup()
		args = append(args, "-f", override)
	}
	if controller != nil {
		jobDigest, _ := ctx.Value(controllerServiceJobKey{}).(string)
		_, daemon := rt.ComposeBinding()
		override, cleanup, err := controllerServiceOverride(controller, services, workspace, jobDigest, daemon, exposedRoots...)
		if err != nil {
			return started, err
		}
		defer cleanup()
		args = append(args, "-f", override)
	}
	started.names = services
	if len(selected) > 0 {
		started.names = append([]string(nil), selected...)
	}
	defer trackServiceStarts(ctx, rt, workspace, file, started.names)()
	allowCases, _ := ctx.Value(serviceCaseExposureKey{}).(bool)
	if review != nil {
		allowCases = review.AllowCaseExposedSecrets
	}
	if controller == nil && len(selected) == 0 && owner == "" && len(labels) == 0 {
		ctx = context.WithValue(ctx, gitUpKey{}, gitUp{file, ports})
	}
	filesystem, err := serviceFilesystemPrepare(ctx, rt, workspace, file, data, args, selected, allowCases, true)
	if errors.As(err, new(*ServicesNotStarted)) {
		return started, err // the file is accepted, and the next attempt may start it
	}
	if err != nil {
		return started, &ComposeRefused{Verb: "run", File: filepath.Base(file), Err: err}
	}
	defer func() { result = errors.Join(result, filesystem.abort()) }()
	if filesystem.git != nil && filesystem.git.matched {
		started.ports = ports
		return started, checkout.check(workspace)
	}
	args = filesystem.args
	if err := filesystem.create(ctx, rt, selected, false, stdout, stderr); err != nil {
		return started, err
	}
	upArgs := append(append([]string(nil), args...), "up", "-d", "--wait")
	if len(selected) == 0 {
		upArgs = append(upArgs, "--remove-orphans")
	}
	upArgs = append(upArgs, selected...)
	if err := checkout.check(workspace); err != nil {
		return started, err
	}
	if err := shadowPlansFrom(ctx).checkOpened(workspace, file, data); err != nil {
		return started, err
	}
	failed, err := upAndWait(ctx, rt, ComposeProjectFor(workspace, owner), services, upArgs, stdout, stderr)
	if err != nil && len(failed) == 0 && composeConfigInvalid(ctx, rt, args) {
		return started, err // Compose never got to the services, and a retry reads the same files
	}
	if err != nil {
		observed, observeErr := observedServicePorts(ctx, rt, workspace, file, owner, network, ports)
		started.ports = observed
		return started, &ServicesNotStarted{Err: errors.Join(err, observeErr), Failed: failed}
	}
	if err := shadowPlansFrom(ctx).checkOpened(workspace, file, data); err != nil {
		return started, err
	}
	if err := filesystem.retain(); err != nil {
		return started, err
	}
	if len(filesystem.admissions) > 0 {
		cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, cleanupErr := RecoverFilesystemAdmissions(cleanupCtx, rt, workspace)
		cancel()
		if cleanupErr != nil {
			return started, cleanupErr
		}
	}
	started.ports = ports
	return started, nil
}

// composeConfigInvalid reports whether Compose cannot read the files args name, after a `compose up`
// failed: the validated file, or an override coop generated for it. Only Compose's own verdict
// counts. A runtime that does not answer in time says nothing about the files.
func composeConfigInvalid(ctx context.Context, rt runtime.Runtime, args []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	code, err := rt.RunComposeContext(ctx, nil, io.Discard, io.Discard, append(slices.Clone(args), "config", "--quiet")...)
	return err == nil && code != 0
}

// serviceReadyLimit is how long a box launch waits for the services it starts to become ready.
// Without it, a service that restarts forever, or whose healthcheck stays in its start period, holds
// a loop for as long. Real services can need several minutes. A person's coop up has no limit: they
// see it wait and can stop it.
var serviceReadyLimit = 15 * time.Minute

// boxLaunchStartKey marks a start made by a box launch, interactive or not, rather than by coop up.
type boxLaunchStartKey struct{}

func boxLaunchStart(ctx context.Context) bool {
	launch, _ := ctx.Value(boxLaunchStartKey{}).(bool)
	return launch
}

func servicesNotReady(names ...string) error {
	return fmt.Errorf("not ready after %s: %s", ui.Duration(serviceReadyLimit), safeServicePaths(names))
}

// upAndWait runs one `compose up --wait` of project's services names. A box launch gives up
// at serviceReadyLimit, which Compose counts from when the images are there and the containers run.
// failed is what stopped the start, read before a caller's cleanup can remove a protected service's
// container and with it the only copy of its output.
func upAndWait(ctx context.Context, rt runtime.Runtime, project string, names, args []string, stdout, stderr io.Writer) (failed []runtime.FailedService, err error) {
	limited := boxLaunchStart(ctx)
	if limited {
		args = append(args, "--wait-timeout", strconv.Itoa(int(serviceReadyLimit/time.Second)))
	}
	began := time.Now()
	err = runCompose(ctx, rt, stdout, stderr, "up", args)
	// Compose sometimes exits 0 when its limit ends the wait (seen with 5.5.0), so a start that
	// took that long is believed only once every service got ready.
	expired := limited && time.Since(began) >= serviceReadyLimit
	if err == nil && !expired {
		return nil, nil
	}
	observeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	failed, unready, observeErr := rt.FailedServices(observeCtx, project, failedServiceTail)
	if err == nil { // Compose said ready, so nothing else tells the caller about these
		for _, service := range failed {
			unready = append(unready, service.Service)
		}
	}
	unready = slices.DeleteFunc(unready, func(name string) bool { return !slices.Contains(names, name) })
	switch {
	case expired && len(unready) > 0 && (err == nil || len(failed) == 0):
		err = servicesNotReady(unready...)
	case err == nil && observeErr != nil:
		err = fmt.Errorf("confirm that services are ready: %w", observeErr)
	}
	return failed, err
}

// checkVolumeSubpaths refuses a start on a Docker that cannot mount a volume subpath, which every
// repository bind of a start is (composeSourceSnapshot). Engine 26 is the first. Falling back to plain binds
// would bring back the swap of a checked folder for a link, so there is no fallback.
func checkVolumeSubpaths(rt runtime.Runtime) error {
	if !rt.IsDocker() {
		return nil // nothing to ask; such a runtime has refused services before this
	}
	return volumeSubpathSupport(rt.ComposeEngineVersion())
}

func volumeSubpathSupport(version string) error {
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err == nil && n >= 26 {
		return nil
	}
	if version == "" {
		version = "of an unknown version"
	}
	return fmt.Errorf("services need Docker Engine 26 or later, which mounts each project folder safely on every start; this Docker is %s. Update Docker, then start the services again", version)
}

// A running Compose sidecar with a writable bind can replace a source after Coop checked it.
// The caller holds the exclusive launch lock; do not kill an existing service automatically.
// Where a start does not wait for boxes (it holds no barrier, serviceStartLocks), a sidecar is no worse than a box:
// Docker refuses the subpath a link sends outside the workspace, and kernel protection the file a link
// inside reaches. Refusing there would refuse every second session of a project with a writable bind.
func refuseRunningServiceWriters(ctx context.Context, rt runtime.Runtime, workspace string) error {
	if locks := serviceStartFrom(ctx); locks != nil && !locks.workspace || locks == nil && !serviceStartsNeedBarrier(rt, workspace) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	repo, err := resolveExisting(workspace)
	if err != nil {
		return err
	}
	sources, err := rt.RunningWritableBindSourcesByLabels(ctx, map[string]string{composeProjectLabel: ""})
	if err != nil {
		return fmt.Errorf("inspect running service mounts: %w", err)
	}
	for _, source := range sources {
		resolved, err := resolveExisting(source)
		if err != nil {
			return fmt.Errorf("inspect running service bind %q: %w", source, err)
		}
		inside, _, err := authorityContains(repo, resolved)
		if err != nil {
			return err
		}
		ancestor, _, err := authorityContains(resolved, repo)
		if err != nil {
			return err
		}
		if inside || ancestor {
			return fmt.Errorf("a running Compose service can write this repository through %q — stop it with 'coop down' (or stop the container), then retry", source)
		}
	}
	return nil
}

// Snapshot approved bytes outside the writable workspace. All commands in one operation use
// this file; the explicit project directory preserves relative binds and ownership labels.
// hidden names the repo-relative secret-looking bind sources the services get decoys for — empty
// when there are none or when a human approved this exact file (ReviewServiceSecrets).
//
// For inspection and teardown only (ports, down): it leaves out a bind a start refuses. Nothing
// that starts or recreates a container may take its arguments from here; a start uses
// snapshotComposeArgsForStartPinned, and the running check snapshotComposeArgsForStartData.
func snapshotComposeArgs(workspace, file string, repoReadOnly bool, exposedRoots ...string) (args []string, cleanup func(), hidden []string, err error) {
	return snapshotComposeArgsForInspect(workspace, file, "", repoReadOnly, exposedRoots...)
}

// Inspection and teardown need the same Compose project definition, but never start containers, so
// they leave out a bind a start would refuse for its spelling (composeSourceSnapshot) instead of failing.
func snapshotComposeArgsForInspect(workspace, file, owner string, repoReadOnly bool, exposedRoots ...string) (args []string, cleanup func(), hidden []string, err error) {
	data, err := readValidatedCompose(file, workspace, repoReadOnly)
	if err != nil {
		return nil, nil, nil, err
	}
	return snapshotComposeArgsForStartDataMode(nil, nil, workspace, file, owner, data, true, true, true, exposedRoots...)
}

func snapshotComposeArgsForStartPinned(ctx context.Context, rt runtime.Runtime, workspace, file, owner string, data []byte, selected []string, allowOutsideData bool, exposedRoots ...string) (args []string, cleanup func(), hidden []string, err error) {
	if err := checkVolumeSubpaths(rt); err != nil {
		return nil, nil, nil, err
	}
	if err := checkServiceBindSources(workspace, file, data, selected); err != nil {
		return nil, nil, nil, err
	}
	if err := validateIsolatedServiceVolumes(ctx, rt, workspace, file, owner, data); err != nil {
		return nil, nil, nil, err
	}
	deferred, _ := ctx.Value(deferServiceShadowsKey{}).(bool)
	view, err := prepareServiceView(ctx, rt, workspace, file, owner, data, selected)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		if err != nil {
			view.close()
		}
	}()
	if plans := shadowPlansFrom(ctx); plans != nil {
		if view != nil && view.dir != "" {
			plans.view = view
		}
	} else if view != nil {
		return nil, nil, nil, errors.New("missing service source plan")
	}
	args, cleanup, hidden, err = snapshotComposeArgsForStartDataMode(shadowPlansFrom(ctx), view, workspace, file, owner, data, allowOutsideData, !deferred, false, exposedRoots...)
	if err != nil {
		return nil, nil, nil, err
	}
	args, cleanupPins, err := pinServiceStart(ctx, rt, workspace, file, data, args, exposedRoots...)
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	baseCleanup := cleanup
	return args, func() { cleanupPins(); baseCleanup(); view.close() }, hidden, nil
}

func snapshotComposeArgsForStartDataMode(plans *shadowPlans, view *serviceView, workspace, file, owner string, data []byte, allowOutsideData, shadows, inspect bool, exposedRoots ...string) (args []string, cleanup func(), hidden []string, err error) {
	if !allowOutsideData {
		volumes, err := outsideServiceVolumes(data)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(volumes) > 0 {
			return nil, nil, nil, fmt.Errorf("automatic service startup cannot use outside project-owned Docker volume(s) %s — run 'coop up' explicitly", strings.Join(volumes, ", "))
		}
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, nil, nil, err
	}
	dir, err := privateWorkspaceTempDir(workspace, "coop-compose-", exposedRoots...)
	if err != nil {
		return nil, nil, nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "compose.yml")
	beforeComposeSnapshot()
	snapshot, err := composeSourceSnapshot(workspace, abs, data, inspect, view)
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	if err := os.WriteFile(path, snapshot, 0o400); err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	args = []string{"compose", "-p", ComposeProjectFor(workspace, owner),
		"--project-directory", filepath.Dir(abs), "--env-file", os.DevNull, "-f", path}
	if !shadows {
		return args, cleanup, nil, nil
	}
	// The sidecars get the box's secret shadowing too: a decoy over every hidden path a repo bind
	// would otherwise hand them raw (see serviceShadowOverride) — unless a human approved this
	// exact file's content on this host, which is the one way a service legitimately reads a
	// secret-looking file (a generated dev TLS key). Every compose invocation — start, port
	// discovery, teardown — carries the same decision, so the project definition is one and the same.
	// A name too long to cover under every spelling is refused before services start: by the box's
	// launch, which covers the same repository, or by coop up's review (ServiceStartReview).
	decoys, hidden, _, err := plans.plan(workspace, abs, data)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("project secret shadowing into sibling services: %w", err)
	}
	if len(hidden) > 0 {
		if approval := plans.approval(workspace, abs, data); approval.uncovers() {
			// Only the files the human actually saw and approved come out from behind a decoy.
			decoys, hidden = keepDecoysOutside(decoys, approval)
		}
	}
	shadow, needed, err := writeServiceShadowOverride(plans, workspace, decoys, dir)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("project secret shadowing into sibling services: %w", err)
	}
	if needed {
		args = append(args, "-f", shadow)
	}
	return args, cleanup, hidden, nil
}

// ComposeRefused is a Compose file coop would not hand the host daemon: the validation found a
// bind, a path, or a shape it refuses to run. It carries the violation itself so a caller can
// render the cause without the wrapper sentence around it.
type ComposeRefused struct {
	Verb string // what coop was asked to do with the file: "run" or "stop"
	File string // the Compose file's base name
	Err  error  // the specific violation
}

func (e *ComposeRefused) Error() string {
	return "refusing to " + e.Verb + " " + e.File + ": " + e.Err.Error()
}

func (e *ComposeRefused) Unwrap() error { return e.Err }

// ErrNoComposeServices is a Compose file that parses but declares nothing to start. It is a
// distinct outcome from a broken file: the fix is adding a service, not repairing one.
var ErrNoComposeServices = errors.New("compose config --services returned no services")

// ErrExposedTempDir is the one snapshot refusal a person fixes in their environment rather than
// in the Compose file: TMPDIR resolves inside a directory an agent can see, so the validated copy
// coop is about to run would be writable by the very agent it is protecting the host from.
var ErrExposedTempDir = errors.New("temporary directory must resolve outside agent-exposed directories — choose an external TMPDIR")

// ExposedTempDirError is ErrExposedTempDir for one folder: the one Coop refused to allocate under,
// and whether TMPDIR chose it. Only then is TMPDIR the setting to change; a run folder Coop derives
// from the project is moved by moving the project or its state, not by TMPDIR.
type ExposedTempDirError struct {
	Dir        string
	FromTMPDIR bool
}

func (e *ExposedTempDirError) Error() string {
	if e.FromTMPDIR {
		return fmt.Sprintf("temporary directory %s must resolve outside agent-exposed directories — choose an external TMPDIR", e.Dir)
	}
	return fmt.Sprintf("private folder %s must resolve outside agent-exposed directories", e.Dir)
}

func (e *ExposedTempDirError) Is(target error) bool { return target == ErrExposedTempDir }

// CheckServiceTempDir reports whether the private snapshot area the service commands need can be
// created outside every directory an agent can see. It is the same resolution the snapshot makes,
// run BEFORE a caller announces that it is starting anything: a refusal that arrives under
// "Starting services…" reads as if the start had begun, and it had not.
func CheckServiceTempDir(workspace string, exposedRoots ...string) error {
	dir, err := privateWorkspaceTempDir(workspace, "coop-compose-", exposedRoots...)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// PrivateReviewDir keeps a gate's temporary checkout outside both of
// its sources, including when TMPDIR names a symlink into a fork.
func PrivateReviewDir(cfg *config.Config, repo, fork string, sources ...string) (string, error) {
	roots := append(ConfigExposureRoots(cfg), fork)
	return privateWorkspaceTempDir(repo, "coop-fork-review-", append(roots, sources...)...)
}

func privateWorkspaceTempDir(workspace, pattern string, exposedRoots ...string) (string, error) {
	return privateTempDirUnder(os.TempDir(), workspace, pattern, exposedRoots...)
}

// privateTempDirUnder allocates under base after proving base is not inside the workspace or any
// other exposed root. The check is the point: a copy the box mounts must not also be reachable, and
// rewritable, through a mount the agent already holds.
func privateTempDirUnder(base, workspace, pattern string, exposedRoots ...string) (string, error) {
	// An empty base would resolve to the working directory; every caller that passes a run's
	// artifact parent wants a refusal instead, never a copy beside wherever coop was started.
	if base == "" {
		return "", errors.New("private run artifact directory is unavailable")
	}
	absParent, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(absParent)
	if err != nil {
		return "", err
	}
	for _, root := range append([]string{workspace}, exposedRoots...) {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		inside, err := futurePathWithin(abs, parent)
		if err != nil {
			return "", err
		}
		if inside {
			return "", &ExposedTempDirError{Dir: parent, FromTMPDIR: filepath.Clean(base) == filepath.Clean(os.TempDir())}
		}
	}
	// Resolve before allocating: a TMPDIR alias inside the repo must not remain in any
	// later write/read/cleanup path, even when its current target is outside the repo.
	return os.MkdirTemp(parent, pattern)
}

// resolvedComposeServices lists the services Compose resolves, in the order data, the Compose
// file, declares them: `config --services` prints them in an order that changes between runs.
func resolvedComposeServices(ctx context.Context, rt runtime.Runtime, args []string, data []byte, stderr io.Writer) ([]string, error) {
	var stdout bytes.Buffer
	configArgs := append(append([]string(nil), args...), "config", "--services")
	if err := runCompose(ctx, rt, &stdout, stderr, "config --services", configArgs); err != nil {
		return nil, err
	}
	var services []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			services = append(services, name)
		}
	}
	if len(services) == 0 {
		return nil, ErrNoComposeServices
	}
	inFileOrder(services, data)
	return services, nil
}

// inFileOrder sorts services by where data's top-level services mapping declares them. A name the
// file does not spell out goes last, by name.
func inFileOrder(services []string, data []byte) {
	position := map[string]int{}
	var root yaml.Node
	if yaml.Unmarshal(data, &root) == nil && len(root.Content) == 1 {
		doc := root.Content[0]
		for i := 0; doc.Kind == yaml.MappingNode && i+1 < len(doc.Content); i += 2 {
			if doc.Content[i].Value != "services" {
				continue
			}
			list := doc.Content[i+1]
			if list.Kind == yaml.AliasNode {
				list = list.Alias
			}
			for j := 0; list.Kind == yaml.MappingNode && j+1 < len(list.Content); j += 2 {
				if _, seen := position[list.Content[j].Value]; !seen {
					position[list.Content[j].Value] = j
				}
			}
		}
	}
	slices.SortStableFunc(services, func(a, b string) int {
		pa, okA := position[a]
		pb, okB := position[b]
		switch {
		case okA && okB:
			return cmp.Compare(pa, pb)
		case okA:
			return -1
		case okB:
			return 1
		}
		return strings.Compare(a, b)
	})
}

// DownServices stops the current workspace's hashed Compose project. Volumes are optional.
func DownServices(rt runtime.Runtime, workspace, policyRepo string, volumes bool, stdout, stderr io.Writer, exposedRoots ...string) error {
	p, err := project.Load(policyRepo)
	if err != nil {
		return err
	}
	file := ComposeFileAt(workspace, p.ComposeRel())
	if file == "" {
		return nil
	}
	return DownServicesFile(rt, workspace, file, volumes, stdout, stderr, append([]string{policyRepo}, exposedRoots...)...)
}

// serviceTeardownTimeout bounds removing a stopped project's networks and its workspace volume.
var serviceTeardownTimeout = 15 * time.Second

// DownServicesFile stops services from an explicit Compose file. Review runs use it to
// remove their short-lived project, network, and volumes before the disposable candidate goes away.
func DownServicesFile(rt runtime.Runtime, workspace, file string, volumes bool, stdout, stderr io.Writer, exposedRoots ...string) error {
	if rt.AppleReady() {
		var vs []ServiceVolume
		var err error
		if volumes {
			vs, err = ServiceVolumes(rt, workspace, stderr)
			if err != nil {
				return err
			}
		}
		return StopDevelopmentServices(context.Background(), rt, workspace, vs, stdout, stderr)
	}
	if file == "" {
		return nil
	}
	args, cleanup, _, err := snapshotComposeArgs(workspace, file, false, exposedRoots...)
	if err != nil {
		return &ComposeRefused{Verb: "stop", File: filepath.Base(file), Err: err}
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	bound, err := rt.FreezeCompose(ctx)
	cancel()
	if err != nil {
		return fmt.Errorf("bind service teardown to Docker daemon: %w", err)
	}
	args = append(args, "down", "--remove-orphans")
	if volumes {
		args = append(args, "--volumes")
	}
	if err := runCompose(context.Background(), bound, stdout, stderr, "down", args); err != nil {
		return err
	}
	// The original file does not declare networks added by the filtered-service override.
	ctx, cancel = context.WithTimeout(context.Background(), serviceTeardownTimeout)
	defer cancel()
	_, err = RemoveProjectNetworks(ctx, bound, ComposeProject(workspace))
	volumeErr := removeWorkspaceVolume(ctx, bound, ComposeProject(workspace))
	// Releasing the filesystem custody is the work closing an admission does, a dozen Docker calls
	// and an exec into the controller, so it has that budget of its own. On what the steps above left
	// of theirs, a loaded host kept the custody with "context deadline exceeded".
	release, cancelRelease := context.WithTimeout(context.Background(), filesystemCloseTimeout)
	defer cancelRelease()
	_, filesystemErr := RecoverFilesystemAdmissions(release, bound, workspace)
	return errors.Join(err, volumeErr, filesystemErr)
}

// DownServicesFileVolumes stops the Compose project, then deletes exactly the volumes the caller
// already reviewed. It deliberately does not pass --volumes to Compose: the file may have changed
// since the review, but the confirmed runtime volume names have not.
func DownServicesFileVolumes(rt runtime.Runtime, workspace, file string, volumes []ServiceVolume, stdout, stderr io.Writer, exposedRoots ...string) error {
	if err := DownServicesFile(rt, workspace, file, false, stdout, stderr, exposedRoots...); err != nil {
		return err
	}
	return removeServiceVolumes(rt, volumes, stdout, stderr)
}

// StopDevelopmentServices removes the workspace's development stack by the Compose project label
// coop derives from the workspace path, the same set `compose down -p` removes, and then exactly
// the volumes the caller already reviewed. coop down uses it when the Compose file is gone or
// fails validation: an agent can break or delete that file, and stopping must not depend on it,
// so nothing from the file is read or run here.
func StopDevelopmentServices(ctx context.Context, rt runtime.Runtime, workspace string, volumes []ServiceVolume, stdout, stderr io.Writer) error {
	project := ComposeProject(workspace)
	if _, err := rt.RemoveByLabels(ctx, map[string]string{composeProjectLabel: project}); err != nil {
		return fmt.Errorf("remove the project's service containers: %w", err)
	}
	_, networkErr := RemoveProjectNetworks(ctx, rt, project)
	volumeErr := removeWorkspaceVolume(ctx, rt, project)
	_, filesystemErr := RecoverFilesystemAdmissions(ctx, rt, workspace)
	if err := errors.Join(networkErr, volumeErr, filesystemErr); err != nil {
		return err
	}
	return removeServiceVolumes(rt, volumes, stdout, stderr)
}

// volumeRemovalCheck is how often a volume removal asks whether Docker still answers.
var volumeRemovalCheck = 15 * time.Second

// removeServiceVolumes has no time limit, since deleting a large volume can take minutes. It ends when
// Docker does not answer three probes in a row, more than a loaded one that is still deleting misses, or
// when coop is told to stop, so no runtime client is left behind.
func removeServiceVolumes(rt runtime.Runtime, volumes []ServiceVolume, stdout, stderr io.Writer) error {
	if len(volumes) == 0 {
		return nil
	}
	args := []string{"volume", "rm"}
	for _, volume := range volumes {
		args = append(args, volume.Name)
	}
	signaled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancelCause(signaled)
	var watch sync.WaitGroup
	defer watch.Wait()
	defer cancel(nil)
	watch.Go(func() {
		for silent := 0; ; {
			select {
			case <-ctx.Done():
				return
			case <-time.After(volumeRemovalCheck):
			}
			err := rt.EnsureDaemonContext(ctx)
			if !errors.Is(err, runtime.ErrDaemonUnavailable) {
				silent = 0
			} else if silent++; silent == 3 {
				cancel(err)
			}
		}
	})
	code, err := rt.RunContext(ctx, nil, stdout, stderr, args...)
	switch {
	case signaled.Err() != nil && err != nil:
		return fmt.Errorf("stopped before the volumes were deleted: %w", context.Canceled)
	case ctx.Err() != nil && err != nil:
		return fmt.Errorf("delete the service volumes: %w", context.Cause(ctx))
	case err != nil:
		return err
	}
	if code != 0 {
		return fmt.Errorf("volume rm exited with status %d", code)
	}
	return nil
}

func workspaceVolume(project, name string) bool {
	return name == project+"_"+serviceWorkspaceVolume || name == project+"_"+legacyWorkspaceVolume || privateSourceVolume(project, name)
}

// removeWorkspaceVolume removes a project's workspace volume (serviceWorkspaceVolume) once its containers
// are gone. It holds no data of its own: it is the workspace, and removing a volume never touches the
// folder it is bound to. So it goes with the project's containers, even when the data volumes stay.
func removeWorkspaceVolume(ctx context.Context, rt runtime.Runtime, project string) error {
	if !rt.SupportsCompose() || rt.AppleReady() {
		return nil // no Compose, so no volume of its making
	}
	var out bytes.Buffer
	code, err := rt.RunContext(ctx, nil, &out, io.Discard, "volume", "ls", "-q",
		"--filter", "label="+composeProjectLabel+"="+project, "--filter", "label="+composeVolumeLabel)
	if err == nil && code != 0 {
		err = fmt.Errorf("volume ls exited with status %d", code)
	}
	if err != nil {
		return fmt.Errorf("list the project's workspace volume: %w", err)
	}
	// All spellings are reserved by Compose validation. A volume
	// still mounted by another consumer goes with its last user.
	for _, name := range strings.Fields(out.String()) {
		if !workspaceVolume(project, name) {
			continue
		}
		if err := rt.RemoveVolume(ctx, name); err != nil && !strings.Contains(err.Error(), "volume is in use") {
			return err
		}
	}
	return nil
}

const (
	composeVolumeLabel     = "com.docker.compose.volume"
	composeProjectLabel    = "com.docker.compose.project"
	composeWorkingDirLabel = "com.docker.compose.project.working_dir"
)

// ServiceVolume is one volume `coop down --delete-volumes` would destroy: the runtime's own name
// for it (what the user sees in `docker volume ls`) and what it holds, when coop knows — a volume
// its own scaffold declared. Holds is empty for anything else; naming the target is the promise,
// guessing at its contents is not.
type ServiceVolume struct {
	Name  string
	Holds string
}

// scaffoldVolumeHolds describes the volumes coop's generated Compose file declares. The deletion
// preview is the one place a person decides whether data they care about is about to go, so the
// two volumes coop itself created say what is in them. See internal/scaffold/compose.go.
var scaffoldVolumeHolds = map[string]string{
	"pgdata":    "database data",
	"redisdata": "Redis data",
}

// ErrVolumesUnknown is a runtime that would not say which volumes this project owns. It is a
// refusal, not an empty list: the answer is about to be printed in front of a permanent deletion.
var ErrVolumesUnknown = errors.New("the runtime did not return the project's volume information")

// ServiceVolumes lists the volumes Compose created for this workspace's project — its declared
// named volumes plus the anonymous volumes Compose attached to its services, both of which carry
// the project label. A volume declared `external: true` is NOT created by Compose and carries no
// such label, so it is absent here: `--delete-volumes` deletes this project's data, never a
// volume somebody else owns. Bind mounts are files, not volumes, and never appear.
//
// It reports what the runtime actually answered. An unreadable answer is an error, not an empty
// list: "nothing to delete" has to be evidence, since it is printed right before a deletion.
func ServiceVolumes(rt runtime.Runtime, workspace string, stderr io.Writer) ([]ServiceVolume, error) {
	project := ComposeProject(workspace)
	if rt.AppleReady() {
		rows, err := rt.AppleResources(context.Background(), "volume", true, map[string]string{composeProjectLabel: project})
		if err != nil {
			return nil, ErrVolumesUnknown
		}
		var volumes []ServiceVolume
		for _, r := range rows {
			volumes = append(volumes, ServiceVolume{Name: r.ID, Holds: scaffoldVolumeHolds[strings.TrimPrefix(r.ID, project+"_")]})
		}
		return volumes, nil
	}
	var out bytes.Buffer
	// The runtime's own complaint goes straight to the terminal, where every other runtime
	// diagnostic appears; the error below is what coop can say about it.
	ctx, cancel := context.WithTimeout(context.Background(), runtime.DockerCreateTimeout)
	defer cancel()
	code, err := rt.RunContext(ctx, nil, &out, stderr, "volume", "ls", "--filter", "label="+composeProjectLabel+"="+project, "--format", "{{.Name}}")
	if err != nil || code != 0 {
		return nil, ErrVolumesUnknown
	}
	var volumes []ServiceVolume
	for _, line := range strings.Split(out.String(), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if workspaceVolume(project, name) {
			continue // the workspace itself, which deleting a volume never touches: not data to warn about
		}
		volumes = append(volumes, ServiceVolume{Name: name, Holds: scaffoldVolumeHolds[strings.TrimPrefix(name, project+"_")]})
	}
	return volumes, nil
}

// DevelopmentServicesRunning reports whether a container of the workspace's development stack is
// running, found by its Compose project label rather than its file, so coop down can tell a
// project that never started services from one whose Compose file went missing.
func DevelopmentServicesRunning(ctx context.Context, rt runtime.Runtime, workspace string) (bool, error) {
	ids, err := rt.RunningContainerIDsByLabel(ctx, composeProjectLabel, ComposeProjectFor(workspace, ""))
	return len(ids) > 0, err
}

// StopSessionServices removes only the current workspace's Compose containers while preserving
// its volumes. It uses immutable runtime ownership labels instead of the workspace's mutable
// Compose file, so interrupted agent edits cannot prevent cleanup. The next turn starts services
// again through the ordinary service-start path.
func StopSessionServices(ctx context.Context, rt runtime.Runtime, workspace, policyRepo string) error {
	return StopServicesForOwner(ctx, rt, workspace, policyRepo, "", false)
}

// StopServicesForOwner removes only one Compose owner. Development remains the empty owner and
// cannot be selected by cleanup for a logical run.
func StopServicesForOwner(ctx context.Context, rt runtime.Runtime, workspace, policyRepo, owner string, volumes bool) error {
	// Cleanup must survive a policy typo introduced after the services started. ComposePath's
	// default-on-error behavior preserves the existing immutable-label cleanup path; launch and
	// ordinary service control still reject the invalid policy before touching the runtime.
	composeDir := filepath.Dir(filepath.Join(workspace, filepath.FromSlash(project.ComposePath(policyRepo))))
	project := ComposeProjectFor(workspace, owner)
	_, err := rt.RemoveByLabels(ctx, map[string]string{
		composeProjectLabel:    project,
		composeWorkingDirLabel: filepath.Clean(composeDir),
	})
	if err != nil {
		return fmt.Errorf("stop session services: %w", err)
	}
	// The project's networks go with its containers: Docker hands out about thirty subnets in
	// total, and every session in a fresh worktree gets its own project, so leaving a network
	// behind per session exhausts the pool ("address pools fully subnetted") in a day's work.
	// The volumes go even when a network could not: no sweep finds a project once its containers
	// are gone, so a volume left now stays for good. Both run under ctx's budget.
	_, networkErr := RemoveProjectNetworks(ctx, rt, project)
	var volumeErr error
	if volumes {
		if _, err := rt.RemoveVolumesByLabel(ctx, composeProjectLabel, project); err != nil {
			volumeErr = fmt.Errorf("remove owned volumes: %w", err)
		}
	} else {
		volumeErr = removeWorkspaceVolume(ctx, rt, project)
	}
	_, filesystemErr := RecoverFilesystemAdmissions(ctx, rt, workspace)
	if err := errors.Join(networkErr, volumeErr, filesystemErr); err != nil {
		return fmt.Errorf("stop session services: %w", err)
	}
	return nil
}

// RemoveProjectNetworks removes the compose project's networks that no container — running or
// stopped — is attached to any more, and reports how many it removed. Compose recreates a network
// on the next start, so nothing is lost; a network still in use is left alone.
func RemoveProjectNetworks(ctx context.Context, rt runtime.Runtime, project string) (int, error) {

	networks, err := rt.Networks(ctx, []string{"label=" + composeProjectLabel + "=" + project})
	if err != nil {
		return 0, fmt.Errorf("list %s networks: %w", project, err)
	}
	n, err := removeUnusedNetworks(ctx, rt, networks)
	return n, errors.Join(err, retireServiceGit(ctx, rt, project))
}

func removeUnusedNetworks(ctx context.Context, rt runtime.Runtime, networks []runtime.Network) (int, error) {
	removed := 0
	for _, network := range networks {
		users, err := rt.ContainerIDsOnNetwork(ctx, network)
		if err != nil {
			if networkGone(ctx, rt, network) {
				continue
			}
			return removed, fmt.Errorf("list containers on network %s: %w", network.ID, err)
		}
		if len(users) > 0 {
			continue
		}
		if err := rt.RemoveNetwork(ctx, network.ID); err != nil {
			if networkGone(ctx, rt, network) {
				continue
			}
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// networkGone reports whether a network a call just failed on is no longer there: a compose down or
// another sweep can remove a listed network at any moment. Only a relisting that no longer shows it
// proves it gone; a failed relisting proves nothing, so the caller keeps the original error.
func networkGone(ctx context.Context, rt runtime.Runtime, network runtime.Network) bool {
	still, err := rt.Networks(ctx, []string{"id=" + network.ID})
	return err == nil && !slices.ContainsFunc(still, func(n runtime.Network) bool { return n.ID == network.ID })
}

func runCompose(ctx context.Context, rt runtime.Runtime, stdout, stderr io.Writer, action string, args []string) error {
	if rt.AppleReady() && action == "config --services" {
		data, err := appleResolvedConfig(ctx, args)
		if err != nil {
			return err
		}
		var doc composeDoc
		if err = yaml.Unmarshal(data, &doc); err != nil {
			return err
		}
		names, err := activeServiceNames(doc, nil)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, strings.Join(names, "\n"))
		return err
	}
	if rt.AppleReady() && strings.HasPrefix(action, "config") {
		data, err := appleResolvedConfig(ctx, args)
		if err != nil {
			return err
		}
		_, err = stdout.Write(data)
		return err
	}
	code, err := rt.RunComposeContext(ctx, nil, stdout, stderr, args...)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("compose %s exited with status %d", action, code)
	}
	return nil
}

// LiveBoxes lists the coop boxes running in repo's project right now, other than except (a box
// may pass its own execution id). Sibling services start only when this is empty: a running
// agent can edit the compose file and swap a validated bind source for a link to a host path in
// the moment between coop's check and Docker opening it, and the only launch it could race is one
// that happens while it runs — a peer or consult box mid-iteration, or a `coop up` typed
// alongside it. With no box running there is nothing to race. Live binds stay live.
func LiveBoxes(repo, except string) ([]forkspace.ExecutionObservation, error) {
	authority, _, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return nil, err
	}
	observations, problems := forkspace.Executions(authority)
	if len(problems) > 0 {
		return nil, fmt.Errorf("read the project's sandbox registry: %w", errors.Join(problems...))
	}
	var live []forkspace.ExecutionObservation
	for _, observation := range observations {
		if observation.Running && observation.Record.ID != except {
			live = append(live, observation)
		}
	}
	return live, nil
}

// liveBoxNames names running boxes for a person, in Coop's own words, each kind once. A fork's name is
// validated when its record is read, so it can reach an editor thread.
func liveBoxNames(live []forkspace.ExecutionObservation) []string {
	var names []string
	for _, observation := range live {
		name := "another box"
		switch observation.Record.Kind {
		case forkspace.ExecutionLocalLoop, forkspace.ExecutionForkLoop:
			name = "a loop"
		case forkspace.ExecutionInteractive, forkspace.ExecutionForkInteractive:
			name = "a box in a terminal"
		case forkspace.ExecutionACP, forkspace.ExecutionForkACP:
			name = "an editor session"
		case forkspace.ExecutionRemoteSession:
			name = "a remote session"
		case forkspace.ExecutionReview:
			name = "a review"
		case forkspace.ExecutionGate:
			name = "a gate"
		}
		if observation.Record.Fork != nil {
			name += " in fork " + observation.Record.Fork.Name
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// autoUpServices reports whether box.Run should auto-start sibling services before launching a
// box: the COOP_AUTO_UP toggle is on (default), the box joins the services network (so it could
// reach them), it isn't offline (COOP_EGRESS=offline, where there's nothing to reach), and the
// runtime supports the project's services. Not for a retry reusing its
// already-prepared stack, a reviewer inspecting a worker's evidence, or a model probe, which only
// asks the agent for its model list and whose private project would outlive it. The caller checks
// whether a compose file exists.
func autoUpServices(cfg *config.Config, spec RunSpec, rt runtime.Runtime) bool {
	return cfg.AutoUp && spec.Network && cfg.Egress == "open" && rt.SupportsCompose() && !spec.ReuseServices && !spec.Review &&
		spec.ActivityRole != forkspace.ExecutionRoleProbe
}

// EditorStartsServices reports whether a coop acp session's box starts the project's sibling
// services itself, decided as box.Run decides it: the project's box: section first
// (applyProjectPolicy), then autoUpServices. The editor lists their links only then.
func EditorStartsServices(cfg *config.Config, rt runtime.Runtime, p *project.Project) bool {
	spec := RunSpec{Network: cfg.Network}
	return autoUpServices(applyProjectPolicy(cfg, p, &spec), spec, rt)
}
