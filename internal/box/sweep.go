package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// supervisorLabelVersion prefixes every LabelHost value coop writes. The label is a contract between
// a coop that launched a box and a LATER, possibly different, coop that decides whether to remove it,
// so the shape it was written in has to be readable from the value itself. An unrecognized version
// reads as unattributable — reported, never reaped.
//
// v2 added the host field (thisHost). A v1 label, written before it and naming no host, reads as
// unknown: reported, never removed (row "Box supervisor label" of
// .agent/kb/rules/one-upgrade-for-old-state.md).
const supervisorLabelVersion = "v2"

// OrphanBox is one coop box, or a box's broker helper, whose supervising host process is provably
// gone: the pid it recorded is dead, or that pid now belongs to a different process than the one
// that launched it.
type OrphanBox struct {
	ID       string // container id
	PID      int    // the supervisor it recorded
	Evidence string // its LabelHost value — what the finding rests on
}

// OrphanSurvey is one scan of the coop boxes a runtime can see, classified for a single workspace.
type OrphanSurvey struct {
	Checked      int         // every coop box seen, running or stopped
	Orphans      []OrphanBox // in THIS workspace's scope (or a session-service run's) AND provably dead: the only reapable boxes
	Brokers      []OrphanBox // credential broker helpers orphaned the same way, with or without their box
	Unattributed []string    // box ids coop cannot attribute (no supervisor label, or one it can't read)
	// OtherHost lists this workspace's containers (boxes, their brokers and its runs' services) that
	// a coop on another host, or in another PID namespace, supervises. Their pids mean nothing here,
	// so no sweep ever judges or removes them; doctor lists them for a person to remove by hand.
	// OtherHostProjects names those services' per-run Compose projects, whose volumes go with them.
	OtherHost         []string
	OtherHostProjects []string
	// HostError is why this coop cannot name its host, when it cannot: a *HostIDError (thisHost).
	// It then judges no v2 label, so its own boxes count as unattributed and none of them is removed.
	HostError error
}

// SurveyOrphanBoxes classifies every coop box, and every broker helper, for workspace without
// touching any of them.
//
// The judgment is the fork lifecycle's (internal/forkspace.OwnerProvablyDead), applied to an identity
// carried by the container instead of a pidfile: a box is an orphan only when its recorded
// supervisor's pid is gone, or that pid has been reused by a different process. Everything else is
// left alone — a live supervisor, an identity the kernel won't confirm, a box from another workspace
// or from another host or PID namespace sharing the runtime, and a box launched before this label
// existed. Never age, never image, never name. The one exception to the workspace scope is a
// session-service run's box or broker: its remote fork's workspace is often gone before any sweep,
// so it is judged from any workspace, by the same proof.
//
// A broker is judged the same way, on its own label, because it can outlive its box: when its coop
// is killed the box goes with --rm, while the native broker has no --rm and stays, stopped and
// holding its image. One listing of every container carrying LabelKey answers for both, so a
// survey that finds nothing still costs exactly one runtime call.
//
// A query failure is an error, never an empty survey: a runtime that cannot be asked what is
// running must not read as "nothing is running" to a caller that removes what it doesn't see.
func SurveyOrphanBoxes(ctx context.Context, rt runtime.Runtime, workspace string) (OrphanSurvey, error) {
	survey, _, err := surveyThisHost(ctx, rt, workspace)
	return survey, err
}

// surveyThisHost is SurveyOrphanBoxes with the listing it judged.
func surveyThisHost(ctx context.Context, rt runtime.Runtime, workspace string) (OrphanSurvey, []runtime.Container, error) {
	host, hostErr := thisHost()
	containers, err := listCoopContainers(ctx, rt)
	if err != nil {
		return OrphanSurvey{}, nil, err
	}
	survey := judgeOrphanBoxes(containers, workspace, host)
	survey.HostError = hostErr
	return survey, containers, nil
}

// listCoopContainers lists every container coop labeled, with the labels the sweeps judge by.
func listCoopContainers(ctx context.Context, rt runtime.Runtime) ([]runtime.Container, error) {
	return rt.ContainerLabels(ctx, LabelKey, "", LabelKey, LabelHost, composeProjectLabel, LabelRun)
}

// judgeOrphanBoxes sorts containers, listCoopContainers' listing, for a coop on host, which is ""
// when it cannot name it.
func judgeOrphanBoxes(containers []runtime.Container, workspace, host string) OrphanSurvey {
	scope := workspaceScope(workspace)
	var survey OrphanSurvey
	for _, container := range containers {
		kind, label, project := container.Labels[LabelKey], container.Labels[LabelHost], container.Labels[composeProjectLabel]
		ref, ok := parseSupervisorLabel(label)
		// A session-service run works in a remote fork's workspace, which is often gone by the time
		// anything sweeps, so no sweep from its own workspace would ever reach what it left. Its boxes
		// and brokers are judged from any workspace, by the same proof: this host's supervisor, dead.
		ownRun := ok && ref.scope == scope
		sessionRun := strings.HasPrefix(container.Labels[LabelRun], "session-")
		if kind == LabelService {
			// ReapOrphanServices judges this workspace's run services; the survey only notes another
			// host's, which no sweep ever removes.
			if ok && ref.scope == scope && runProject(workspace, project) && ref.origin(host) == originElsewhere {
				survey.OtherHost = append(survey.OtherHost, container.ID)
				if !slices.Contains(survey.OtherHostProjects, project) {
					survey.OtherHostProjects = append(survey.OtherHostProjects, project)
				}
			}
			continue
		}
		if kind != LabelBox && kind != LabelBroker {
			continue // a task channel or another helper: other sweeps judge those
		}
		// Coop never puts a Compose label on a box or a broker. One that carries it is a development
		// service whose file planted coop's labels with a dead supervisor of this workspace, or a box
		// whose image carries the label; either way it is never removed.
		ok = ok && project == ""
		if kind == LabelBox {
			survey.Checked++
			if !ok {
				// No label (launched by a coop that predates it), one this version can't read, or a
				// Compose container. Coop does not know who owns the box, so it says so and keeps its
				// hands off.
				survey.Unattributed = append(survey.Unattributed, container.ID)
				continue
			}
		}
		if !ok || !ownRun && !sessionRun {
			continue
		}
		switch ref.origin(host) {
		case originElsewhere:
			if ownRun {
				survey.OtherHost = append(survey.OtherHost, container.ID)
			}
			continue
		case originUnknown:
			// This coop cannot name its host, so it cannot tell its own boxes from another host's.
			if kind == LabelBox && ownRun {
				survey.Unattributed = append(survey.Unattributed, container.ID)
			}
			continue
		}
		if !supervisorProvablyDead(ref, host) {
			continue
		}
		orphan := OrphanBox{ID: container.ID, PID: ref.pid, Evidence: label}
		if kind == LabelBox {
			survey.Orphans = append(survey.Orphans, orphan)
		} else {
			survey.Brokers = append(survey.Brokers, orphan)
		}
	}
	return survey
}

// ReapOrphanBoxes removes exactly the boxes and broker helpers SurveyOrphanBoxes finds orphaned for
// workspace, and reports how many boxes the runtime removed: a broker is a helper of a box, not one
// the user started, so the line a launch prints counts boxes only.
//
// It removes by the orphan's own LabelHost value — the same exact-label reap `coop fork stop` uses
// — so the removal can only ever reach containers that carry the dead supervisor's identity, and
// with it that supervisor's scope, even if the runtime's view changed since the survey.
//
// It also returns the listing it judged, for ReapListedOrphanServices: nil when the runtime gave none.
func ReapOrphanBoxes(ctx context.Context, rt runtime.Runtime, workspace string) (int, *CoopListing, error) {
	survey, containers, err := surveyThisHost(ctx, rt, workspace)
	if err != nil {
		return 0, nil, err
	}
	listing := &CoopListing{containers}
	removed, err := removeBySupervisor(ctx, rt, LabelBox, survey.Orphans)
	if err != nil {
		return removed, listing, err
	}
	_, err = removeBySupervisor(ctx, rt, LabelBroker, survey.Brokers)
	return removed, listing, err
}

// removeBySupervisor removes the containers of kind that each orphan's dead supervisor labeled, one
// exact-label call per supervisor, and reports how many went.
func removeBySupervisor(ctx context.Context, rt runtime.Runtime, kind string, orphans []OrphanBox) (int, error) {
	removed := 0
	for _, host := range supervisorLabelValues(orphans) {
		n, err := rt.RemoveByLabels(ctx, map[string]string{LabelKey: kind, LabelHost: host})
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// supervisorLabelValues is the orphans' distinct supervisor labels in the order first seen — one
// dead supervisor may own several boxes, and each label removes all of its own in one call.
func supervisorLabelValues(orphans []OrphanBox) []string {
	seen := make(map[string]bool, len(orphans))
	values := make([]string, 0, len(orphans))
	for _, orphan := range orphans {
		if seen[orphan.Evidence] {
			continue
		}
		seen[orphan.Evidence] = true
		values = append(values, orphan.Evidence)
	}
	return values
}

// supervisorLabelValue is the LabelHost value for pid supervising a box in scope:
// v2:<workspace-scope>:<host>:<pid>:<start-token>. It returns "" when this host cannot name itself
// (thisHost) or produce a stable kernel identity for pid: without both, no later run could ever prove
// the process dead, so the box is better left unlabeled (and thus untouchable) than labeled with
// something unverifiable. Callers set the empty value too, which replaces a label the image carries.
func supervisorLabelValue(scope string, pid int) string {
	host, _ := thisHost()
	return supervisorLabelFor(scope, host, pid)
}

// WorkspaceSupervisorLabel is the LabelHost value this process gives the boxes it starts for
// workspace, or "" when it cannot name itself.
func WorkspaceSupervisorLabel(workspace string) string {
	return supervisorLabelValue(workspaceScope(workspace), os.Getpid())
}

// supervisorLabelFor is supervisorLabelValue for a coop on host: "" when host is.
func supervisorLabelFor(scope, host string, pid int) string {
	token := processidentity.StartToken(pid)
	if pid <= 1 || scope == "" || host == "" || !processidentity.Stable(token) {
		return ""
	}
	return fmt.Sprintf("%s:%s:%s:%d:%s", supervisorLabelVersion, scope, host, pid, token)
}

// supervisorRef is a parsed LabelHost value.
type supervisorRef struct {
	scope string
	host  string // the writer's thisHost
	pid   int
	token string
}

// parseSupervisorLabel reads a LabelHost value back. ok is false for anything this version cannot
// fully verify — no label, an unknown version, a malformed field, or a start token whose shape it
// does not recognize — and every such box is reported rather than reaped. The token itself contains
// colons, so it takes the whole remainder of the value.
func parseSupervisorLabel(value string) (supervisorRef, bool) {
	rest, ok := strings.CutPrefix(value, supervisorLabelVersion+":")
	if !ok {
		return supervisorRef{}, false
	}
	parts := strings.SplitN(rest, ":", 4)
	if len(parts) != 4 || !isHostField(parts[1]) {
		return supervisorRef{}, false
	}
	var ref supervisorRef
	pid := parts[2]
	ref.scope, ref.host, ref.token = parts[0], parts[1], parts[3]
	var err error
	ref.pid, err = strconv.Atoi(pid)
	if ref.scope == "" || err != nil || ref.pid <= 1 || !processidentity.Stable(ref.token) {
		return supervisorRef{}, false
	}
	return ref, true
}

// labelOrigin says where a supervisor label's pid was read, as a coop on some host sees it.
type labelOrigin uint8

const (
	originHere      labelOrigin = iota // this host and PID namespace: the pid can be checked
	originElsewhere                    // another host or PID namespace: the pid means nothing here
	originUnknown                      // a label, while this coop cannot name its own host
)

// origin says whether ref's pid names a process a coop on host can check at all. A v2 label must
// come from this host and PID namespace; from any other, a live supervisor's pid would look gone or
// reused. A label whose start token is another platform's is another host's too. A coop with no host
// of its own (host "") cannot tell whose label is.
func (ref supervisorRef) origin(host string) labelOrigin {
	switch {
	case !processidentity.Native(ref.token):
		return originElsewhere
	case ref.host == host:
		return originHere
	case host == "":
		return originUnknown
	default:
		return originElsewhere
	}
}

// hostlessRecordsAreLocal reports whether this coop may judge a network run record that names no
// host, which a filtered run writes when its coop cannot name its host (thisHost). Coop on a host
// (macOS, or Linux in the host's own PID namespace) judges it; a coop inside a container cannot tell
// its own from another container's sharing the Docker daemon.
var hostlessRecordsAreLocal = sync.OnceValue(func() bool {
	namespace, ok := processidentity.PIDNamespace()
	return ok && (namespace == "" || namespace == processidentity.InitialPIDNamespace)
})

// supervisorProvablyDead is the one test that authorizes removing a box or a run's services: the
// label's pid was read on host, and the kernel says it is gone, or that it now belongs to a different
// process than the one that launched the box. A live match, a pid of another host or PID namespace
// and — deliberately — an identity coop could not read are all unproven, so all fail closed.
// Identity is pid + start token or nothing: no container age, no elapsed time.
func supervisorProvablyDead(ref supervisorRef, host string) bool {
	if ref.origin(host) != originHere {
		return false
	}
	return processidentity.Inspect(ref.pid, ref.token).ProvesGone()
}

// supervisorScope is the workspace a box belongs to for sweeping: the trusted policy repo when the
// run has one, else the mounted workspace. A review/gate box mounts a disposable candidate tree that
// no later invocation could ever scan, so its orphan is scoped to the durable repo whose run
// launched it.
func supervisorScope(spec RunSpec) string {
	if spec.PolicyRepo != "" {
		return workspaceScope(spec.PolicyRepo)
	}
	return workspaceScope(spec.Repo)
}

// workspaceScope identifies one checkout, so a sweep can never select a box another checkout owns.
// Canonical (symlinks resolved) like ComposeProject's per-workspace names, so the same physical
// workspace always yields the same scope — a path spelled two ways is still one workspace.
func workspaceScope(workspace string) string {
	if workspace == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(canonicalWorkspace(workspace)))
	return hex.EncodeToString(sum[:12])
}

// runProject reports whether project is one of workspace's per-run projects (ComposeProjectFor with
// an owner). Coop's own override labels only those, so this is never the development project `coop
// up` runs, whose labels the project's file may set, however its checkout happens to be named.
func runProject(workspace, project string) bool {
	suffix, ok := strings.CutPrefix(project, ComposeProject(workspace)+"-run-")
	_, err := hex.DecodeString(suffix)
	return ok && len(suffix) == 8 && err == nil && suffix == strings.ToLower(suffix)
}

// ReapOrphanServices removes the per-run Compose services, and then their networks and volumes, of
// every loop or session in workspace whose supervisor is provably dead, and reports how many containers
// it removed: a killed run leaves them behind, since only a clean exit tears them down. The proof is
// SurveyOrphanBoxes': the supervisor label coop's own override wrote (runServiceLabels), a scope of
// this workspace, a pid of this host and PID namespace, and the kernel's word that the pid is gone or
// reused. The project must also be one of this workspace's per-run ones, whose labels coop's override
// always replaces. A service with no provable label is left alone. A network a box on its way out
// still holds stays too, for ReapOrphanNetworks: only a loop, fork or build start runs that pass.
func ReapOrphanServices(ctx context.Context, rt runtime.Runtime, workspace string) (int, error) {
	host, _ := thisHost()
	return reapOrphanServices(ctx, rt, workspace, host, "")
}

// CoopListing is one listing of coop's containers, for the sweep that follows the one that took it.
type CoopListing struct{ containers []runtime.Container }

// ReapListedOrphanServices is ReapOrphanServices over a listing just taken; nil lists again. Whether
// a supervisor is dead is still asked now, and the removal still goes by the exact labels.
func ReapListedOrphanServices(ctx context.Context, rt runtime.Runtime, workspace string, listing *CoopListing) (int, error) {
	if listing == nil {
		return ReapOrphanServices(ctx, rt, workspace)
	}
	host, _ := thisHost()
	services := slices.DeleteFunc(slices.Clone(listing.containers), func(c runtime.Container) bool { return c.Labels[LabelKey] != LabelService })
	return removeDeadRuns(ctx, rt, services, host, "", ownRuns(workspace))
}

// reapOrphanServices is ReapOrphanServices for a coop on host, which is "" when it cannot name it.
// A non-empty only narrows it to the services that one supervisor label names (a box's lifeline).
func reapOrphanServices(ctx context.Context, rt runtime.Runtime, workspace, host, only string) (int, error) {
	return reapRunServices(ctx, rt, host, only, ownRuns(workspace))
}

// ownRuns says whether a service belongs to a per-run project of workspace.
func ownRuns(workspace string) func(ref supervisorRef, project string) bool {
	scope := workspaceScope(workspace)
	return func(ref supervisorRef, project string) bool {
		return ref.scope == scope && runProject(workspace, project)
	}
}

// reapRunServices removes the per-run services, networks and volumes of every run whose supervisor
// label is provably dead and that belongs says the sweep may take.
func reapRunServices(ctx context.Context, rt runtime.Runtime, host, only string, belongs func(ref supervisorRef, project string) bool) (int, error) {
	containers, err := rt.ContainerLabels(ctx, LabelKey, LabelService, LabelHost, composeProjectLabel)
	if err != nil {
		return 0, err
	}
	return removeDeadRuns(ctx, rt, containers, host, only, belongs)
}

// removeDeadRuns is reapRunServices for the service containers already listed.
func removeDeadRuns(ctx context.Context, rt runtime.Runtime, containers []runtime.Container, host, only string, belongs func(ref supervisorRef, project string) bool) (int, error) {
	type run struct{ project, label string }
	var dead []run
	for _, container := range containers {
		project, label := container.Labels[composeProjectLabel], container.Labels[LabelHost]
		ref, ok := parseSupervisorLabel(label)
		if !ok || only != "" && label != only || !belongs(ref, project) ||
			slices.Contains(dead, run{project, label}) || !supervisorProvablyDead(ref, host) {
			continue
		}
		dead = append(dead, run{project, label})
	}
	removed := 0
	var errs []error
	for _, r := range dead {
		n, err := rt.RemoveByLabels(ctx, map[string]string{LabelKey: LabelService, LabelHost: r.label, composeProjectLabel: r.project})
		removed += n
		if err == nil {
			// Nothing finds this project once its containers are gone, so the rest goes now, as
			// StopServicesForOwner does it: a network that stays must not keep the volumes. Nobody can
			// be starting this project, whose supervisor is dead, so no network here is about to be used.
			_, networkErr := RemoveProjectNetworks(ctx, rt, r.project)
			_, volumeErr := rt.RemoveVolumesByLabel(ctx, composeProjectLabel, r.project)
			err = errors.Join(networkErr, volumeErr)
		}
		errs = append(errs, err)
	}
	return removed, errors.Join(errs...)
}

// coopComposeProjectName matches the compose project names coop itself creates (ComposeProject:
// "coop-<basename>-<8 hex>", optionally with ComposeProjectFor's run suffix), so the network
// sweep can never reach a project a human composed.
var coopComposeProjectName = regexp.MustCompile(`^coop-[a-z0-9_-]*-[0-9a-f]{8}(-run-[0-9a-f]{8})?$`)

// ReapOrphanNetworks removes every network of a coop compose project that no container — running
// or stopped — is attached to, across all workspaces, and reports how many. These are what a
// session leaves behind when its containers were removed without a `compose down`, as in a crash,
// and Docker's default address pool holds only about thirty of them. Anyone else's compose networks
// are never inspected for removal.
func ReapOrphanNetworks(ctx context.Context, rt runtime.Runtime) (int, error) {
	networks, err := rt.Networks(ctx, []string{"label=" + composeProjectLabel}, composeProjectLabel)
	if err != nil {
		return 0, err
	}
	var ours []runtime.Network
	for _, network := range networks {
		if coopComposeProjectName.MatchString(network.Labels[composeProjectLabel]) {
			ours = append(ours, network)
		}
	}
	return removeUnusedNetworks(ctx, rt, ours)
}
