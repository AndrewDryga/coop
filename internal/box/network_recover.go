package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// NetworkRecovery is what one pass could settle for one interrupted run: the
// exact resources it proved gone, what remains pending and why, and whether the
// receipt became final. A run nobody could touch reports Skipped instead.
type NetworkRecovery struct {
	RunID    string
	Removed  []string
	Pending  []string
	Skipped  string
	Failures []error
	// Sealed is set when this pass wrote the run's final receipt. One sealed
	// earlier is not this pass's doing, so a report never claims it.
	Sealed bool
	// Live is set with Skipped when the run's supervisor is still running or
	// its identity could not be proved: nothing was touched because cleanup is
	// that process's job, not because anything external is in the way.
	Live bool
	// Elsewhere is set with Live when the supervisor ran on another computer or
	// in another container, where only that host's coop can check it.
	Elsewhere bool
	// The counts a report may state as fact, by the kind the record itself
	// names. Removed counts only what this pass actually removed — a resource
	// observed already absent was settled, not cleaned up — so a report can
	// never claim a container it never touched.
	RemovedContainers, RemovedVolumes int
	PendingContainers, PendingVolumes int
	// Unverified names the kind, container or volume, of what was left in place
	// because coop could not prove it the run's to remove: a consumer not proved
	// gone, or a holder of the run's name with labels the run did not set.
	// Ownership coop will not guess at is a different thing from a removal that
	// failed.
	Unverified string
	// StillCreating names the kind of what was left in place because Docker may still be creating
	// it: a create Coop stopped waiting for, too recent for its absence to prove anything.
	StillCreating string
}

// recoverDocker is the bounded exact-owner surface recovery needs. It removes
// by recorded identity and ownership labels only: never a name prefix, never a
// prune, and nothing a live supervisor still owns.
type recoverDocker interface {
	Close() error
	InspectContainer(context.Context, runtime.DockerRef) (runtime.DockerContainer, bool, error)
	StopContainer(context.Context, runtime.DockerRef, int) error
	RemoveContainer(context.Context, runtime.DockerRef) error
	InspectVolume(context.Context, runtime.DockerRef) (runtime.DockerVolume, bool, error)
	RemoveVolume(context.Context, runtime.DockerRef) error
}

// recoverConnect binds the daemon one interrupted run recorded. The returned
// id is that daemon's identity, so a recovery can refuse to touch resources
// belonging to a different daemon that happens to answer the same endpoint.
type recoverConnect func(ctx context.Context, endpoint string) (recoverDocker, string, error)

// RecoverNetworkRuns settles the filtered runs whose supervising process died
// before it could clean up: it removes exactly the resources that run recorded,
// then seals an honest `supervisor_lost` receipt. It is the only path that
// finishes an interrupted run's custody, and it never touches a live one.
//
// runID selects one run; empty means every run this host kept that is still owed
// cleanup or a sealed receipt, and that pass also removes the records
// networkstate.ExecutionRetention lets go and the policy snapshots nothing uses
// any more.
func RecoverNetworkRuns(ctx context.Context, rt runtime.Runtime, runID string) ([]NetworkRecovery, error) {
	return recoverWithCache(ctx, rt, runID, nil)
}

// RecoverDesktopRuns shares only decoding of unchanged, finished records.
// Each request reopens the current store and proves ownership of any cleanup.
func RecoverDesktopRuns(ctx context.Context, rt runtime.Runtime, cache *networkstate.CompletedRuns) error {
	_, err := recoverWithCache(ctx, rt, "", cache)
	return err
}

func recoverWithCache(ctx context.Context, rt runtime.Runtime, runID string, cache *networkstate.CompletedRuns) ([]NetworkRecovery, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return nil, err
	}
	evidence, err := cache.OpenEvidence(root)
	if err != nil {
		return nil, err
	}
	defer evidence.Close()
	return recoverNetworkRuns(ctx, evidence, runID, bindRecoveryDocker(rt))
}

// bindRecoveryDocker reaches the daemon a run recorded, for the recoveries that remove what it left.
func bindRecoveryDocker(rt runtime.Runtime) recoverConnect {
	return func(ctx context.Context, endpoint string) (recoverDocker, string, error) {
		docker, err := runtime.BindDocker(ctx, rt, endpoint, "")
		if err != nil {
			return nil, "", err
		}
		return docker, docker.Info().ID, nil
	}
}

// RecoverWorkspaceRuns settles what a coop that died left running for one workspace: the filtered runs
// it supervised (their gateway pair, volumes and receipt) and the filesystem helper of its admissions.
// It is RecoverNetworkRuns and RecoverFilesystemAdmissions narrowed to that workspace, for a command that
// has just proved the workspace's coop gone, such as coop fork stop after a worker was killed: the
// worker's agent box carries the fork's labels, but its gateway pair and helper carry the run's own,
// so nothing else removes them until the next launch. The proof is the same as theirs. A supervisor
// that still runs, or whose identity cannot be read, keeps its run, and so does a run of another
// workspace. It returns how many runs it settled whole and what stopped a run it reached from being
// settled. A run it could not reach (another computer, another Docker daemon, a daemon that is not
// running) is no failure of this pass: a later launch or coop net recover settles it. The filesystem
// helper is best effort, as a launch treats it: its recovery reads every workspace's custody records,
// so an error there may be another workspace's.
func RecoverWorkspaceRuns(ctx context.Context, rt runtime.Runtime, workspace string) (int, error) {
	if workspace == "" {
		return 0, nil // an empty workspace would mean every workspace to the filesystem recovery
	}
	_, _ = RecoverFilesystemAdmissions(ctx, rt, workspace)
	root, err := NetworkStatePath()
	if err != nil {
		return 0, nil // a host with no usable state folder has recorded no filtered run
	}
	evidence, err := networkstate.OpenEvidence(root, nil)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // no filtered run was ever recorded on this host
	}
	if err != nil {
		return 0, err
	}
	defer evidence.Close()
	return recoverWorkspaceNetworkRuns(ctx, evidence, workspace, bindRecoveryDocker(rt))
}

func recoverWorkspaceNetworkRuns(ctx context.Context, evidence *networkstate.Evidence, workspace string, connect recoverConnect) (int, error) {
	now := time.Now()
	runs, err := pendingNetworkRuns(evidence, "", now)
	var unreadable *UnreadableNetworkRuns
	if err != nil && !errors.As(err, &unreadable) {
		return 0, err // an unread record is never a reason to touch the others
	}
	want, settled := canonicalWorkspace(workspace), 0
	var failures []error
	for _, record := range runs.pending {
		if canonicalWorkspace(record.Project) != want {
			continue
		}
		result := recoverNetworkRun(ctx, evidence, record, connect, now)
		failures = append(failures, result.Failures...)
		if result.Skipped == "" && len(result.Pending) == 0 && len(result.Failures) == 0 {
			settled++
		}
	}
	return settled, errors.Join(failures...)
}

func recoverNetworkRuns(ctx context.Context, evidence *networkstate.Evidence, runID string, connect recoverConnect) ([]NetworkRecovery, error) {
	return recoverNetworkRunsAt(ctx, evidence, runID, connect, time.Now())
}

// recoverNetworkRunsAt is recoverNetworkRuns at a given time, so a test can age a record past
// retention without waiting 90 days.
func recoverNetworkRunsAt(ctx context.Context, evidence *networkstate.Evidence, runID string, connect recoverConnect, now time.Time) ([]NetworkRecovery, error) {
	// A record it cannot read leaves the others to settle: the pass reports it with the runs.
	runs, err := pendingNetworkRuns(evidence, runID, now)
	// Retention rides this pass because it already read every record, and a record it could not
	// read does not make removing a finished one unsafe: RemoveExpired re-reads each under its lock.
	// It goes last so owed cleanup gets the time budget first; a record it could not remove stays
	// for the next pass, so a failure here is not worth reporting.
	defer func() {
		for _, id := range runs.expired {
			_, _ = evidence.RemoveExpired(ctx, id, now)
		}
		// Snapshots go after the records, and only when every record was read: an unread one may
		// be the run that still names a snapshot. The records just removed still count, so a
		// snapshot outlives its last run by one pass.
		if runs.policies != nil {
			_, _ = evidence.RemoveUnusedSnapshots(ctx, runs.policies, now)
		}
		// SSH logs sit beside the network state (SSHRunLogDir). A filtered run's goes with its
		// record; an open run's, which has none, once it is as old as a record would be.
		if runID == "" {
			pruneSSHRunLogs(filepath.Join(filepath.Dir(evidence.Path()), "ssh-runs"), now, func(id string) bool {
				_, err := evidence.Execution(id)
				return !errors.Is(err, networkstate.ErrEvidenceUnavailable)
			})
		}
	}()
	var unreadable *UnreadableNetworkRuns
	if err != nil && !errors.As(err, &unreadable) {
		return nil, err
	}
	out := make([]NetworkRecovery, 0, len(runs.pending))
	for _, record := range runs.pending {
		out = append(out, recoverNetworkRun(ctx, evidence, record, connect, now))
	}
	return out, err
}

// UnreadableNetworkRuns comes back with a pass's recoveries when the listing held run records Coop
// could not read. The pass settled every run it could read; it only cannot say that nothing else is
// pending, and an unread record is never a reason to remove anything. Records are those files'
// paths, for the operator to find.
type UnreadableNetworkRuns struct{ Records []string }

func (e *UnreadableNetworkRuns) Error() string {
	return fmt.Sprintf("%d recorded network runs could not be read", len(e.Records))
}

// networkRunInventory is what one listing of the retained runs found.
type networkRunInventory struct {
	pending []networkstate.Execution
	// expired names the finished runs retention may remove.
	expired []string
	// policies is the snapshot fingerprint of every listed run, or nil when the
	// listing was scoped to one run or could not be read whole.
	policies map[string]bool
}

// pendingNetworkRuns lists the runs recovery may settle: an explicit id, or
// every retained run whose cleanup is still pending or whose receipt was never
// sealed — a supervisor that died between its own cleanup and its seal leaves
// only the receipt, and retention never removes an unsealed run. A record it
// cannot read is skipped and counted (UnreadableNetworkRuns), so one bad record
// does not hold back the others, and recovery never reports "nothing pending"
// from a partial inventory. The unscoped pass also names the finished runs
// retention may remove, and every policy a listed run names, but only from a
// listing read whole.
func pendingNetworkRuns(evidence *networkstate.Evidence, runID string, now time.Time) (networkRunInventory, error) {
	var out networkRunInventory
	if runID != "" {
		record, err := evidence.Execution(runID)
		if err != nil {
			return out, err
		}
		out.pending = []networkstate.Execution{record}
		return out, nil
	}
	policies := map[string]bool{}
	var unreadable []string
	page, err := evidence.ExecutionInventory()
	if err != nil {
		return out, err
	}
	for _, name := range page.UnreadableNames {
		unreadable = append(unreadable, filepath.Join(evidence.Path(), name))
	}
	out.expired = page.Expired(now)
	for _, summary := range page.Executions {
		policies[summary.PolicyFingerprint] = true
		if summary.Final && !summary.CleanupPending {
			continue
		}
		record, err := evidence.Execution(summary.ID)
		if errors.Is(err, networkstate.ErrEvidenceUnavailable) {
			continue // gone since the page was read; only retention removes a record
		}
		if err != nil {
			unreadable = append(unreadable, filepath.Join(evidence.Path(), "execution-"+summary.ID+".json"))
			continue
		}
		out.pending = append(out.pending, record)
	}
	if len(unreadable) > 0 {
		return out, &UnreadableNetworkRuns{Records: unreadable}
	}
	out.policies = policies
	return out, nil
}

// supervisorRecordedHere reports whether supervisor's pid was read where this coop runs, by the
// rule the supervisor labels follow: a record that names a host must name this one, and a record
// without one counts as this host's only for a coop on the host itself, outside any container.
func supervisorRecordedHere(supervisor networkstate.Supervisor) bool {
	if supervisor.Host == "" {
		return hostlessRecordsAreLocal()
	}
	host, err := thisHost()
	return err == nil && supervisor.Host == host
}

// NetworkSupervisorRunning reports whether a run's supervisor is proven to be running: its pid was
// read where this coop runs and still names the same process. A pid from another computer or
// container, or one whose identity cannot be read, proves nothing either way.
func NetworkSupervisorRunning(supervisor networkstate.Supervisor) bool {
	return supervisorRecordedHere(supervisor) && processidentity.Inspect(supervisor.PID, supervisor.StartToken) == processidentity.Match
}

// networkRecoveryOrder is the same order a live cleanup uses: consumers before
// the volumes they mount, so a volume is only ever removed once nothing holds
// it.
var networkRecoveryOrder = []string{"agent", "guard", "controller", "ipc", "observations"}

// unfinishedCreateSettle is how long after an unanswered create its resource's absence still proves
// nothing. Docker finishes a create whose client gave up, and a host loaded enough to keep a client
// waiting a minute can take minutes more; a resource still absent ten minutes on was never made.
const unfinishedCreateSettle = 10 * time.Minute

func recoverNetworkRun(ctx context.Context, evidence *networkstate.Evidence, record networkstate.Execution, connect recoverConnect, now time.Time) (out NetworkRecovery) {
	out = NetworkRecovery{RunID: record.ID}
	// A pid read on another host or in another PID namespace looks gone from here while its coop
	// still runs, and that coop's own seal would then fail. Such a run is its own host's to recover.
	if !supervisorRecordedHere(record.Supervisor) {
		out.Live, out.Elsewhere = true, true
		out.Skipped = "it was started on another computer or container, and only the co:op there can tell whether it is still running"
		return out
	}
	if !processidentity.Inspect(record.Supervisor.PID, record.Supervisor.StartToken).ProvesGone() {
		out.Live = true
		out.Skipped = "its supervisor (pid " + strconv.Itoa(record.Supervisor.PID) + ") is still running or its identity is uncertain"
		return out
	}
	// Only a resource still at the runtime needs its daemon. A supervisor that died after removing
	// its containers and volumes leaves at most its files and its receipt, and neither needs it.
	if slices.ContainsFunc(record.Resources, func(r networkstate.Resource) bool { return r.State != "gone" }) {
		if record.Runtime == "container" {
			record = recoverAppleRun(ctx, evidence, record, &out)
		} else {
			record = recoverLeftovers(ctx, evidence, record, connect, now, &out)
		}
		if out.Skipped != "" {
			return out
		}
	}
	if record.Artifact.State != "gone" && !slices.ContainsFunc(record.Resources, func(r networkstate.Resource) bool {
		return r.Kind == "container" && r.State != "gone"
	}) {
		next, err := evidence.CleanupArtifacts(ctx, record.ID, record.Revision)
		if err != nil {
			out.Failures = appendError(out.Failures, fmt.Errorf("artifacts: %w", err))
		} else {
			record = next
		}
	}
	// The receipt is sealed LAST, so its cleanup outcome describes what this
	// pass actually settled rather than what it was about to attempt.
	sealed, err := evidence.RecoverInterrupted(ctx, record.ID, record.Revision)
	if err != nil {
		out.Failures = appendError(out.Failures, fmt.Errorf("receipt: %w", err))
		return out
	}
	out.Sealed = record.Receipt == nil && sealed.Receipt != nil
	return out
}

// recoverLeftovers removes what the run left at its runtime, on the daemon it
// recorded and only there. A daemon it cannot use is reported as Skipped, with
// nothing touched.
func recoverLeftovers(ctx context.Context, evidence *networkstate.Evidence, record networkstate.Execution, connect recoverConnect, now time.Time, out *NetworkRecovery) networkstate.Execution {
	docker, daemon, err := connect(ctx, record.Endpoint)
	if err != nil {
		out.Skipped = "the runtime it ran on is unavailable: " + err.Error()
		return record
	}
	defer func() { out.Failures = appendError(out.Failures, docker.Close()) }()
	if daemon != record.DaemonID {
		out.Skipped = "the runtime at " + record.Endpoint + " is a different daemon than the one this run used"
		return record
	}
	var lateErr error
	lateChecked := false
	for _, role := range networkRecoveryOrder {
		resource := recoveredResource(record, role)
		if resource.Role == "" || resource.State == "gone" {
			continue
		}
		if !consumersGoneFor(record, role) {
			out.Pending = append(out.Pending, role+" (a container that could still use it is not proved gone)")
			out.Unverified = "container"
			out.countPending(resource.Kind)
			continue
		}
		if resource.Kind == "volume" {
			if !lateChecked {
				lateChecked = true
				lateErr = removeLateContainers(ctx, docker, record, out)
				if lateErr != nil && !errors.Is(lateErr, runtime.ErrDockerOwnership) {
					out.Failures = appendError(out.Failures, lateErr)
				}
			}
			if lateErr != nil {
				if errors.Is(lateErr, runtime.ErrDockerOwnership) {
					// One of the run's container names is held with labels the run did not set.
					out.Unverified = "container"
				}
				out.Pending = append(out.Pending, role+" (a container that could still use it is not proved gone)")
				out.countPending(resource.Kind)
				continue
			}
		}
		next, outcome, err := recoverResource(ctx, evidence, docker, record, resource, now)
		record = next
		switch {
		case errors.Is(err, runtime.ErrDockerOwnership):
			// A resource under the run's name that coop did not label as this run's: not ours to remove.
			out.Pending = append(out.Pending, role+" (what holds its name carries labels this run did not set)")
			out.Unverified = resource.Kind
			out.countPending(resource.Kind)
		case err != nil:
			out.Failures = appendError(out.Failures, fmt.Errorf("%s: %w", role, err))
			out.Pending = append(out.Pending, role)
			out.countPending(resource.Kind)
		case outcome == resourceRemoved:
			out.Removed = append(out.Removed, role)
			out.countRemoved(resource.Kind)
		case outcome == resourceAbsent:
			// Settled without a removal: it was already gone before this pass.
		case outcome == resourceStillCreating:
			// A later pass looks again, and finds it gone or removes what Docker made.
			out.Pending = append(out.Pending, role+" (Docker may still be creating it)")
			out.StillCreating = resource.Kind
		default:
			out.Pending = append(out.Pending, role)
			out.countPending(resource.Kind)
		}
	}
	return record
}

// removeLateContainers looks up, by the run's names and labels, each container the record calls gone,
// and removes any that is there anyway. Docker can finish a create after its client gave up: a launch
// whose controller create timed out under load recorded the controller gone, Docker created it a
// moment later, and every pass then failed to remove the ipc volume it held. So a pass checks the
// runtime, not the record, before it removes a volume.
func removeLateContainers(ctx context.Context, docker recoverDocker, record networkstate.Execution, out *NetworkRecovery) error {
	for _, resource := range record.Resources {
		if resource.Kind != "container" || resource.State != "gone" {
			continue
		}
		ref := networkResourceRef(record, resource.Role)
		value, present, err := docker.InspectContainer(ctx, ref)
		if err == nil && present {
			ref.ID = value.ID
			if err = docker.StopContainer(ctx, ref, 0); err == nil {
				err = docker.RemoveContainer(ctx, ref)
			}
			if err == nil {
				out.Removed = append(out.Removed, resource.Role)
				out.countRemoved(resource.Kind)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", resource.Role, err)
		}
	}
	return nil
}

func recoveredResource(record networkstate.Execution, role string) networkstate.Resource {
	for _, resource := range record.Resources {
		if resource.Role == role {
			return resource
		}
	}
	return networkstate.Resource{}
}

// consumersGoneFor keeps the live cleanup's rule: a volume is removed only once
// every container that could mount it is proved gone.
func consumersGoneFor(record networkstate.Execution, role string) bool {
	if role != "ipc" && role != "observations" {
		return true
	}
	for _, resource := range record.Resources {
		if resource.Kind == "container" && resource.State != "gone" {
			return false
		}
	}
	return true
}

// The outcomes one recorded resource can reach in a pass: coop removed it, it was already gone, it
// is still there, or it is not there yet while Docker may still be creating it.
const (
	resourceRemoved       = "removed"
	resourceAbsent        = "absent"
	resourcePending       = "pending"
	resourceStillCreating = "still creating"
)

// countRemoved and countPending tally by the kind the record names, so a report
// can say "2 temporary containers" only where the evidence says container.
func (r *NetworkRecovery) countRemoved(kind string) {
	if kind == "container" {
		r.RemovedContainers++
		return
	}
	r.RemovedVolumes++
}

func (r *NetworkRecovery) countPending(kind string) {
	if kind == "container" {
		r.PendingContainers++
		return
	}
	r.PendingVolumes++
}

// recoverResource removes ONE of the run's resources and records the outcome. It finds it by the
// run's fixed name and labels: one under that name with other labels is not the run's and stays
// (runtime.ErrDockerOwnership). Its absence is what proves it gone, and is reported as absent,
// never as a removal this pass performed. Within unfinishedCreateSettle of a create that went
// unanswered it proves nothing yet: Docker may still be making the resource.
func recoverResource(ctx context.Context, evidence *networkstate.Evidence, docker recoverDocker,
	record networkstate.Execution, resource networkstate.Resource, now time.Time) (networkstate.Execution, string, error) {
	ref := networkResourceRef(record, resource.Role)
	if ref.Name == "" {
		return record, resourcePending, errors.New("this run names no such container or volume, so co:op will not remove anything by guess")
	}
	present := false
	var err error
	if resource.Kind == "container" {
		var value runtime.DockerContainer
		if value, present, err = docker.InspectContainer(ctx, ref); err == nil && present {
			ref.ID = value.ID
		}
	} else {
		_, present, err = docker.InspectVolume(ctx, ref)
	}
	if err != nil {
		return record, resourcePending, err
	}
	if !present && !resource.UnfinishedCreate.IsZero() && now.Before(resource.UnfinishedCreate.Add(unfinishedCreateSettle)) {
		return record, resourceStillCreating, nil
	}
	if present {
		if resource.Kind == "container" {
			if err := docker.StopContainer(ctx, ref, 0); err != nil {
				return record, resourcePending, err
			}
			err = docker.RemoveContainer(ctx, ref)
		} else {
			err = docker.RemoveVolume(ctx, ref)
		}
		if err != nil {
			return record, resourcePending, err
		}
	}
	record, err = evidence.ConfirmResourceGone(ctx, record.ID, record.Revision, record.DaemonID, resource.Role, ref.Name)
	switch {
	case err != nil:
		return record, resourcePending, err
	case present:
		return record, resourceRemoved, nil
	}
	return record, resourceAbsent, nil
}

func appendError(list []error, err error) []error {
	if err == nil {
		return list
	}
	return append(list, err)
}

// ReapRecordlessNetworkHelpers removes the gateway containers of filtered runs that no run record
// names, then those runs' volumes, and reports how many containers went. Recovery removes only what
// a record names, so a helper whose record is gone stayed for good, holding its volume and its
// coop-network image. A run goes only when this host's supervisor of it, named by its own label, is
// provably gone: a live or unreadable supervisor, another host's, a label with no host, a run a
// record still names, and a run with any container still running keep everything. A state folder
// or listing that cannot be read keeps everything too.
func ReapRecordlessNetworkHelpers(ctx context.Context, rt runtime.Runtime) (int, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return 0, err
	}
	evidence, err := networkstate.OpenEvidence(root, nil)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // no filtered run was ever recorded on this host
	}
	if err != nil {
		return 0, err
	}
	defer evidence.Close()
	// The runs a record names, and below the runs a running container belongs to.
	keep, err := evidence.ExecutionIDs()
	if err != nil {
		return 0, err
	}
	host, err := thisHost()
	if err != nil {
		return 0, err
	}
	containers, err := rt.ContainerLabels(ctx, LabelNetworkRun, "", LabelNetworkRun, LabelNetworkSupervisor)
	if err != nil {
		return 0, err
	}
	running, err := rt.RunningContainersLabeled(ctx, []string{LabelNetworkRun}, LabelNetworkRun)
	if err != nil {
		return 0, err
	}
	for _, c := range running {
		keep = append(keep, c.Labels[LabelNetworkRun])
	}
	removed := 0
	var failures []error
	done := map[[2]string]bool{}
	for _, c := range containers {
		run, supervisor := c.Labels[LabelNetworkRun], c.Labels[LabelNetworkSupervisor]
		owner := [2]string{run, supervisor}
		if done[owner] || len(run) != 32 || strings.Trim(run, "0123456789abcdef") != "" || slices.Contains(keep, run) || !networkHelperSupervisorGone(supervisor, host) {
			continue
		}
		done[owner] = true
		n, err := rt.RemoveByLabels(ctx, map[string]string{LabelNetworkRun: run, LabelNetworkSupervisor: supervisor})
		removed += n
		if err != nil {
			failures = append(failures, err)
			continue
		}
		// The runtime refuses a volume a container still mounts, so one another container holds stays.
		if _, err := rt.RemoveVolumesByLabel(ctx, LabelNetworkRun, run); err != nil {
			failures = append(failures, err)
		}
	}
	return removed, errors.Join(failures...)
}

// networkHelperSupervisorGone reads a LabelNetworkSupervisor value, <pid>:<start token>:<host>, and
// reports whether it names a process of this host that provably no longer runs.
func networkHelperSupervisorGone(label, host string) bool {
	pid, rest, ok := strings.Cut(label, ":")
	cut := strings.LastIndex(rest, ":")
	if !ok || cut < 0 || rest[cut+1:] == "" || rest[cut+1:] != host {
		return false
	}
	n, err := strconv.Atoi(pid)
	return err == nil && n > 0 && processidentity.Inspect(n, rest[:cut]).ProvesGone()
}
