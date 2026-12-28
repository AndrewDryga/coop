package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/fsimage"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/systemdbus"
	"github.com/AndrewDryga/coop/internal/ui"
)

const filesystemLabel = "coop.filesystem.parent"

var errFilesystemUnsupported = errors.New("this Docker setup does not support kernel filesystem protection")
var errFilesystemCustodyPending = errors.New("filesystem cleanup requires reconciliation")

// errFilesystemRecordNoController refuses a custody record that names a helper image but no
// controller, a shape this build never writes. Its retirement needs the controller, so the record
// stays on disk and its protection keeps holding.
var errFilesystemRecordNoController = errors.New("filesystem custody record names a helper image but no controller, which this build does not read; it is left as it is")

type filesystemRecord struct {
	Controller                        *filesystemControllerRecord `json:",omitempty"`
	Version                           int                         `json:"version"`
	Parent, Endpoint, DaemonID, Image string
	Helper                            runtime.DockerRef
	Consumers                         []runtime.DockerRef
	Ready                             *fsfilter.Ready
	Pending                           string
	Supervisor, Workspace             string
	Services                          bool
	// Only set for services whose resolved mounts cannot write the checkout.
	ReadOnlyService                       bool `json:",omitempty"`
	Project, Service, WorkingDir          string
	HealthTest                            []string
	ServiceConfigDigest, ProtectionDigest string
	Profile                               fsfilter.Profile
	WorkloadImage                         string
	HelperStartedAt                       time.Time

	// PendingSince dates Pending's create; a later write of the record must not move it.
	PendingSince *time.Time `json:",omitempty"`
}

type filesystemAdmission struct {
	controller        *filesystemController
	docker            *runtime.Docker
	dir               string
	record            filesystemRecord
	snapshots         []*filesystemSnapshot
	workloadImage     string
	workloadExecution *runtime.DockerImageExecution
	lease             *os.File
	reused            bool
	uses              usesLinks // the uses: networks an open box joins between its create and its start
}

func filesystemRef(parent, role string) runtime.DockerRef {
	return runtime.DockerRef{Name: parent + "-" + role, Labels: map[string]string{LabelKey: "filesystem", filesystemLabel: parent, "coop.filesystem.role": role}}
}

func filesystemJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := config.WriteFileAtomicMode(path, data, 0600); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (a *filesystemAdmission) persist() error {
	if err := filesystemJSON(filepath.Join(a.dir, "record.json"), a.record); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(a.dir))
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

// Only reuse a qualified daemon and an already installed helper. A miss
// leaves building, diagnostics and every readiness check to normal admission.
func warmFilesystemController(ctx context.Context, rt runtime.Runtime, root string, capture *CapturedEgress) {
	if !filesystemProfileCandidate(root) || filesystemKernelReady() != nil {
		return
	}
	q, err := capture.Store.Qualification(capture.QualificationID)
	if err != nil {
		return
	}
	binding := q.Candidate.Runtime
	docker, err := runtime.BindDockerForSetup(ctx, rt, binding.Endpoint, binding.DaemonID)
	if err != nil {
		return
	}
	defer docker.Close()
	image, labels, err := docker.Image(ctx, fsimage.Tag())
	if err != nil || labels[fsimage.BuildLabel] != fsimage.Fingerprint() {
		return
	}
	if controller, err := acquireFilesystemController(ctx, docker, image, []string{root}); err == nil {
		controller.closeLease()
	}
}

// prepareFilesystemAdmission is shared by agents and services. No workload is
// created until every hook is attached and the complete policy is published.
func (scope snapshotScope) prepareFilesystemAdmission(ctx context.Context, rt runtime.Runtime, roots []string, grants [][]string, binding *runtime.Docker) (_ *filesystemAdmission, result error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !rt.IsDocker() {
		return nil, errFilesystemUnsupported
	}
	endpoint, daemon := rt.ComposeBinding()
	if binding != nil {
		endpoint, daemon = binding.Endpoint(), binding.Info().ID
	}
	docker, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		return nil, errors.Join(errFilesystemUnsupported, err)
	}
	return prepareBoundFilesystemAdmission(ctx, roots, grants, docker, scope, nil)
}

// Takes ownership of this binding, including on preparation failure. Services
// retain their independent bindings; only agent selection transfers its own.
func prepareBoundFilesystemAdmission(ctx context.Context, roots []string, grants [][]string, docker *runtime.Docker, scope snapshotScope, progress func(string), taskViews ...string) (_ *filesystemAdmission, result error) {
	if len(roots) == 0 || len(roots) > 32 || len(grants) != len(roots) {
		docker.Close()
		return nil, errFilesystemUnsupported
	}
	if err := nonoverlappingFilesystemRoots(roots); err != nil {
		docker.Close()
		return nil, errors.Join(errFilesystemUnsupported, err)
	}
	for _, root := range roots {
		if !filesystemProfileCandidate(root) {
			docker.Close()
			return nil, errFilesystemUnsupported
		}
	}
	info := docker.Info()
	if _, err := filesystemCgroups(info); err != nil {
		docker.Close()
		return nil, errors.Join(errFilesystemUnsupported, err)
	}
	if err := filesystemKernelReady(); err != nil {
		docker.Close()
		return nil, errors.Join(errFilesystemUnsupported, err)
	}
	state, err := serviceStateRoot("filesystem")
	if err != nil {
		docker.Close()
		return nil, err
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		docker.Close()
		return nil, err
	}
	parent := "coop-fs-" + randid.Hex(16)
	dir, err := privateTempDirUnder(state, roots[0], parent+"-", roots[1:]...)
	if err != nil {
		docker.Close()
		return nil, err
	}
	a := &filesystemAdmission{docker: docker, dir: dir, record: filesystemRecord{Version: 1, Parent: parent, Endpoint: docker.Endpoint(), DaemonID: info.ID, Helper: filesystemRef(parent, "owner"), Workspace: roots[0], Supervisor: supervisorLabelValue(workspaceScope(roots[0]), os.Getpid())}}
	a.lease, err = lockFilesystemAdmission(dir, true)
	if err != nil {
		docker.Close()
		return nil, err
	}
	transferred := false
	defer a.cleanupUntransferred(&result, &transferred)
	if err := a.registerWriter(ctx); err != nil {
		return nil, err
	}
	if err := a.record.validate(); err != nil {
		return nil, err
	}
	// Services without project mounts keep their guard and an empty private
	// policy root. The workload's actual mounts must match before it runs.
	if scope.unmountedService {
		if !scope.service || len(roots) != 1 || len(grants[0]) != 0 {
			return nil, errors.New("invalid unmounted service scope")
		}
		roots = []string{filepath.Join(dir, "empty")}
		if err := os.Mkdir(roots[0], 0700); err != nil {
			return nil, err
		}
	}
	profiles := make([]fsfilter.Profile, len(roots))
	for i, root := range roots {
		if profiles[i], err = filesystemVolumeProfile(root, dir); err != nil {
			return nil, errors.Join(errFilesystemUnsupported, err)
		}
	}
	// Only the owner branch writes custody. Policy publication and cleanup wait
	// for both branches.
	var policies fsfilter.Admission
	prepareOwner := func() error {
		image, labels, err := docker.Image(ctx, fsimage.Tag())
		if errors.Is(err, runtime.ErrDockerImageMissing) {
			if progress != nil {
				progress("Building the filesystem protection helper")
			}
			log, openErr := os.OpenFile(filepath.Join(dir, "build.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if openErr != nil {
				return openErr
			}
			image, err = fsimage.Build(ctx, docker, log)
			err = errors.Join(err, log.Close())
			if err != nil {
				err = filesystemBuildError(err, filepath.Join(dir, "build.log"))
			}
		} else if err == nil && labels[fsimage.BuildLabel] != fsimage.Fingerprint() {
			err = errors.New("filesystem helper image has an unexpected build identity")
		}
		if err != nil {
			return err
		}
		controller, err := acquireFilesystemController(ctx, docker, image, roots)
		if err != nil {
			return err
		}
		a.record.Image = image
		a.controller = controller
		a.record.Controller = &controller.record
		if err := filesystemJSON(filepath.Join(a.dir, "controller.json"), controller.record.Ready); err != nil {
			return err
		}
		if err := a.persist(); err != nil {
			return err
		}
		options := a.helperOptions(false, controller.record)
		for i, root := range roots {
			options = append(options, "--mount", networkMount("bind", root, fmt.Sprintf("/sources/%d", i+1), true))
		}
		id, err := a.create(ctx, runtime.DockerCreate{Ref: a.record.Helper, Image: image, Options: options, Command: []string{"admit", "/sources", "/state/policy.json", parent, "/state/controller.json"}})
		a.record.Helper.ID = id
		if saveErr := a.persist(); err != nil || saveErr != nil {
			return errors.Join(err, saveErr)
		}
		// Named, because this start overlaps the gateway's and a bare Docker error says neither.
		if err = docker.StartContainer(ctx, a.record.Helper); err != nil && !errors.Is(err, context.Canceled) {
			err = fmt.Errorf("start the filesystem protection helper: %w", err)
		}
		return err
	}
	capture := func() error {
		for i, root := range roots {
			// Remember captured identities before publication so a rejected admission
			// retains old aliases across an ordinary host atomic save and fresh retry.
			var snapshot *filesystemSnapshot
			var err error
			if scope.unmountedService {
				snapshot, err = scope.capture(root, profiles[i], nil, nil)
			} else {
				snapshot, err = scope.remembered(ctx, root, profiles[i], grants[i], taskViews...)
			}
			if err != nil {
				return err
			}
			a.snapshots = append(a.snapshots, snapshot)
			policies.Roots = append(policies.Roots, snapshot.policy)
		}
		return nil
	}
	if err := together(ctx, prepareOwner, capture); err != nil {
		return nil, err
	}
	if err := filesystemJSON(filepath.Join(dir, "policy.json"), policies); err != nil {
		return nil, err
	}
	if err := a.waitReady(ctx); err != nil {
		// A qualified controller already exists. Owner publication failure is
		// a launch failure, not permission to replace guarded services with mounts.
		return nil, err
	}
	// Only release-owned helpers have run. The stopped workload's final
	// verification rechecks the complete inventory before its first start.
	transferred = true
	return a, nil
}

// A preparation panic must release its resources after every parallel branch settles.
func (a *filesystemAdmission) cleanupUntransferred(result *error, transferred *bool) {
	panicked := recover()
	if !*transferred {
		if cleanup := a.close(); cleanup != nil {
			*result = errors.Join(*result, errFilesystemCustodyPending, fmt.Errorf("filesystem custody retained at %s: %w", a.dir, cleanup))
		}
	}
	if panicked != nil {
		if *result != nil {
			panic(fmt.Sprintf("%v\nfilesystem cleanup: %v", panicked, *result))
		}
		panic(panicked)
	}
}

// helperOptions are the release-owned helper's privileges. DAC_OVERRIDE lets root reach a
// project's private folders and make a cgroup under the hierarchy root, which systemd hosts
// keep read-only (0555); Docker Desktop's VM shares neither restriction. On systemd slices the
// helper also gets the system bus, which it uses only to start and stop Coop's own slices.
// Docker's default AppArmor profile refuses every system bus message, so that helper runs under
// the profile its controller started under, Coop's own once `coop setup apparmor` loaded it, and
// unconfined otherwise. Every helper of a controller uses that one, and Docker refuses it if the
// profile was unloaded since, rather than run that helper unconfined.
func (a *filesystemAdmission) helperOptions(readonlyState bool, controller filesystemControllerRecord) []string {
	// Every admitted object stays open; leave room for maps, programs and roots.
	descriptors := fsfilter.MaxPaths + 128
	options := []string{"--network", "none", "--user", "0", "--read-only", "--no-healthcheck", "--cap-drop", "ALL", "--cap-add", "SYS_ADMIN", "--cap-add", "DAC_OVERRIDE", "--security-opt", "seccomp=unconfined", "--cgroupns", "host", "--tmpfs", "/tmp:exec,nosuid,nodev,size=16m", "--pids-limit", "32", "--memory", "512m",
		"--ulimit", fmt.Sprintf("nofile=%d:%d", descriptors, descriptors),
		"--mount", networkMount("bind", "/sys/fs/cgroup", "/host-cgroup", false), "--mount", networkMount("bind", "/sys/fs/bpf", "/host-bpf", false)}
	// A controller whose state folder is gone is retired with no state to bind (abandonControllerPins).
	if a.dir != "" {
		options = append(options, "--mount", networkMount("bind", a.dir, "/state", readonlyState))
	}
	if controller.systemd() {
		options = append(options, "--security-opt", controller.appArmorOption(), "-e", fsfilter.SystemdCgroups, "--mount", networkMount("bind", systemdbus.Socket, systemdbus.Socket, false))
	}
	return options
}

func (a *filesystemAdmission) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		value, data, err := a.docker.ObserveContainerLogs(ctx, a.record.Helper, 30, 1<<20)
		if err != nil {
			return err
		}
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			var ready fsfilter.Ready
			if json.Unmarshal(line, &ready) == nil && ready.Validate(a.record.Parent) == nil && a.record.matchesController(ready) {
				a.record.Ready = &ready
				return a.persist()
			}
		}
		if !value.State.Running {
			// Logs and state are observed separately. Fetch once more after the
			// terminal state so a fast failure cannot lose its final diagnostic.
			final, logErr := a.docker.ContainerLogs(ctx, a.record.Helper, 30, 1<<20)
			return errors.Join(fmt.Errorf("filesystem helper exited with status %d before readiness: %s", value.State.ExitCode, strings.TrimSpace(string(final))), logErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *filesystemAdmission) consumer(ref runtime.DockerRef) error {
	for i, existing := range a.record.Consumers {
		if existing.Name == ref.Name {
			a.record.Consumers[i] = ref
			return a.persist()
		}
	}
	a.record.Consumers = append(a.record.Consumers, ref)
	return a.persist()
}

func (a *filesystemAdmission) revalidate() error {
	for _, s := range a.snapshots {
		if err := s.revalidate(); err != nil {
			return err
		}
	}
	return nil
}

func (a *filesystemAdmission) create(ctx context.Context, spec runtime.DockerCreate) (string, error) {
	if a.record.Pending != "" {
		return "", errors.New("filesystem resource creation needs reconciliation")
	}
	a.record.Pending, a.record.PendingSince = spec.Ref.Name, pendingNow()
	if err := a.persist(); err != nil {
		return "", err
	}
	id, err := a.docker.CreateContainer(ctx, spec)
	if id != "" || runtime.DockerCreateLeftNothing(err) {
		a.record.Pending, a.record.PendingSince = "", nil
		// Save the immutable ID together with clearing the pending intention.
		if spec.Ref.Name == a.record.Helper.Name {
			a.record.Helper.ID = id
		}
		for i, ref := range a.record.Consumers {
			if ref.Name == spec.Ref.Name {
				a.record.Consumers[i].ID = id
			}
		}
		err = errors.Join(err, a.persist())
	}
	return id, err
}

func (a *filesystemAdmission) remove(ctx context.Context, ref runtime.DockerRef) error {
	value, present, err := a.docker.InspectContainer(ctx, ref)
	if err != nil {
		return err
	}
	if !present {
		if a.record.Pending != ref.Name {
			return nil
		}
		if !pendingCreateSettled(a.dir, a.record.PendingSince) {
			return pendingCreateUnknown("filesystem resource", a.dir, a.record.PendingSince)
		}
		a.record.Pending, a.record.PendingSince = "", nil
		return a.persist()
	}
	ref.ID = value.ID
	if a.record.Pending == ref.Name {
		// Observation resolves creation before removal. A crash after removal
		// must not turn its now-absent name back into an unknown create.
		a.record.Pending, a.record.PendingSince = "", nil
		if ref.Name == a.record.Helper.Name {
			a.record.Helper.ID = ref.ID
		}
		for i, existing := range a.record.Consumers {
			if existing.Name == ref.Name {
				a.record.Consumers[i].ID = ref.ID
			}
		}
		if err := a.persist(); err != nil {
			return err
		}
	}
	if err := a.docker.RemoveContainer(ctx, ref); err != nil {
		return err
	}
	return nil
}

// Guard files are copied from the release-owned helper, never the workload
// image. The containing directory stays outside every exposed source tree.
func (a *filesystemAdmission) writeGuard(ctx context.Context, manifest fsfilter.ExecutionManifest) (string, error) {
	dir := filepath.Join(a.dir, "control")
	if err := os.Mkdir(dir, 0755); err != nil {
		return "", err
	}
	file, err := os.OpenFile(filepath.Join(dir, "guard"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
	if err != nil {
		return "", err
	}
	err = a.docker.CopyFile(ctx, a.record.Helper, "/usr/local/bin/coop-fs", file, 8<<20)
	if err := errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	manifest.BootID = a.record.Ready.BootID
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0444); err != nil {
		return "", err
	}
	// Private host umasks must not make the mounted guard unreadable to the
	// unprivileged workload. Only these public control leaves gain access.
	for name, mode := range map[string]os.FileMode{dir: 0755, filepath.Join(dir, "guard"): 0555, filepath.Join(dir, "manifest.json"): 0444} {
		if err := os.Chmod(name, mode); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// keptFileProtection is a run's filesystem retirement, judged once its command has finished. One
// that ran out of time checking the host's other containers kept the protection and its record,
// which the next run's sweep in this project retires (RecoverFilesystemAdmissions), so it is said in
// one line and the run keeps the status its command returned. Any other failure is the run's.
func keptFileProtection(err error) error {
	if !errors.Is(err, runtime.ErrConsumerInventoryUnfinished) {
		return err
	}
	ui.Warn("co:op could not check every Docker container in time, so this box's filesystem protection stays until the next run in this project removes it")
	return nil
}

// retireFilesystem ends the kernel filesystem protection of an open or offline run and, once its
// removal confirms the box is gone, says the box has stopped. The run held that sentence back
// (launchSections.stopped) because a box coop removes itself has not stopped until then. close takes
// the box out first, so the protection a run keeps because Docker's inventory timed out says so in
// its own line and leaves the stop true; any other failure is the run's and leaves the stop unsaid.
// It returns what close returned, which decides what the run keeps, and the part that is a failure.
func retireFilesystem(closeFilesystem func() error, sections *launchSections, stopped string) (closed, failure error) {
	closed = closeFilesystem()
	failure = keptFileProtection(closed)
	if failure == nil {
		sections.stopped(stopped)
	}
	return closed, failure
}

// filesystemCloseTimeout bounds releasing one admission's custody: its Docker calls, slow on a
// loaded host. A release that does not finish in it keeps the custody, as any uncertain step does.
const filesystemCloseTimeout = 60 * time.Second

// close retains both enforcement and records whenever a consumer's removal or
// daemon observation is uncertain. It is safe to retry after any completed step.
func (a *filesystemAdmission) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), filesystemCloseTimeout)
	defer cancel()
	return a.closeContext(ctx)
}

func (a *filesystemAdmission) closeContext(ctx context.Context) error {
	defer a.docker.Close()
	defer a.releaseLease()
	for _, ref := range a.record.Consumers {
		if err := a.remove(ctx, ref); err != nil {
			return err
		}
	}
	if err := a.docker.CgroupParentUnused(ctx, a.record.cgroupParent()); err != nil {
		return err
	}
	if err := a.remove(ctx, a.record.Helper); err != nil {
		return err
	}
	if a.record.Image != "" {
		// Never reached for a record read from disk (validate refuses it first); this keeps the
		// record, and so the protection, if a record built in memory ever gets here.
		if a.record.Controller == nil {
			return errFilesystemRecordNoController
		}
		if err := a.retireSharedPolicy(ctx); err != nil {
			return err
		}
	}
	return os.RemoveAll(a.dir)
}
