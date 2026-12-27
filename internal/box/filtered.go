package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// CapturedEgress is trusted host-selected authority, never a remote request DTO.
// The loop owner retains one frozen capture across provider rotation.
type CapturedEgress struct {
	appleSmoke                            bool
	Store                                 *networkstate.Store
	Project, Fingerprint, QualificationID string
	// Secrets is networkstate.SecretsDigest of the box.secrets this capture was admitted with. The
	// policy fingerprint does not cover them, so a supervisor compares both.
	Secrets string
	// SSH is networkstate.SSHDigest of the approved box.ssh grants this capture was admitted with,
	// for the same reason: a box.ssh change, or a new client key or pin, leaves the fingerprint alone.
	SSH                  string
	SessionID, AttemptID string
	JobDigest            string
	controllerModels     bool
	// ApprovalGeneration is the host's approval generation read just before this capture's
	// approval was: a later change advances past it. Zero when it could not be read, which a
	// supervisor treats as "check again".
	ApprovalGeneration uint64
	// Default records that nothing chose filtered for this launch — no flag, COOP_EGRESS, project
	// setting, rule or approval — so the built-in default did, and the launch says so. It is
	// presentation only and grants nothing; a child proving a reference never carries it.
	Default bool
	// For narration only. This launch already announced building this image.
	reportedBuild string
	// Pending says an editor session was admitted while its project asks for access nobody approved
	// (NetworkAdmission.HoldPending). This capture has none of what the project's file asks for, and
	// serves only children that hold prompts. A child proving a reference never carries it.
	Pending *networkstate.PendingApproval
	// BrokenFile says an editor session was admitted while its project's file did not load
	// (NetworkAdmission.HoldPending). This capture has nothing of that file's, and serves only children
	// that hold prompts, until an admission of the fixed file replaces it. A child proving a reference
	// never carries it.
	BrokenFile bool
	// NoDestinations says the capture grants nothing and its box may reach nothing (AdmitNoDestinations).
	// The launch then adds none of the project's box.ssh, box.secrets or uses:, and refuses a gateway
	// configuration that would let the box reach anything.
	NoDestinations bool
}

// reachesNothing reports a capture whose box may reach no destination at all.
func (c *CapturedEgress) reachesNothing() bool { return c != nil && c.NoDestinations }

// HoldsOnly reports that no real box may start under this capture: only a child that holds prompts.
func (c *CapturedEgress) HoldsOnly() bool { return c != nil && (c.Pending != nil || c.BrokenFile) }

// Close releases the authority handle a capture holds. A nil capture closes
// nothing, so a caller can defer it unconditionally after admission.
func (c *CapturedEgress) Close() error {
	if c == nil || c.Store == nil {
		return nil
	}
	return c.Store.Close()
}

// Policy reads the frozen rules this capture admitted, the same snapshot prepareFilteredExecution
// loads for each box, so what a supervisor reports is what its boxes enforce.
func (c *CapturedEgress) Policy() (egress.Snapshot, error) {
	if c == nil || c.Store == nil {
		return egress.Snapshot{}, errors.New("no network capture")
	}
	if c.JobDigest != "" {
		return c.Store.LoadJobSnapshot(networkstate.JobSnapshotRef{JobDigest: c.JobDigest, SessionID: c.SessionID}, c.Fingerprint)
	}
	return c.Store.LoadSnapshot(c.Project, c.Fingerprint)
}

// GrantsServices reports whether the frozen rules reach a service of the project's Compose file. A
// box with no project, such as a review format repair, cannot start one and needs another capture.
// A nil capture, an open or offline run's, has no rules.
func (c *CapturedEgress) GrantsServices() (bool, error) {
	if c == nil {
		return false, nil
	}
	policy, err := c.Policy()
	return len(serviceGrants(policy)) > 0, err
}

// capturedSessionWorkspace reports whether this run's checkout is exactly the
// fork workspace the captured project would give this run's fork name. Only a
// remote session's capture carries a session identity, and only the fork the
// daemon named resolves to that path, so a capture from another project — or a
// launch that simply claims a fork name — cannot satisfy it.
func capturedSessionWorkspace(capture *CapturedEgress, spec RunSpec, runRepo string) bool {
	if capture.SessionID == "" || spec.ForkName == "" {
		return false
	}
	workspace, err := filepath.EvalSymlinks(forkspace.Workspace(capture.Project, spec.ForkName))
	return err == nil && workspace == runRepo
}

type filteredExecution struct {
	daemonMemory        int64        // same bound daemon that will create and inspect the agent
	finishPersonal      func() error // saves edits only after removal of every consumer
	agentIdentity       agentIdentity
	store               *networkstate.Store
	docker              filteredDocker
	filesystem          *filesystemAdmission
	policy              egress.Snapshot
	image               string
	config              string
	runfiles            string
	identity            networkgateway.Identity
	protected           []netip.Prefix
	hostAddresses       func() ([]netip.Prefix, error) // nil uses live host inventory; fixtures own their topology
	mu                  sync.Mutex                     // host callbacks serialize registry CAS, never runtime I/O
	record              networkstate.Execution
	ids                 map[string]string // role → the container ID this supervisor created
	unfinished          map[string]bool   // roles whose create reached the daemon with no answer (markUnfinished)
	runtimePrepared     bool              // trusted helpers are ready; no workload has started
	startAttempted      bool              // monotonic host launch boundary, independent of registry publication
	mainStarted         bool              // the daemon reported the workload running: teardown may then speak of its main process
	bindSources         map[string]os.FileInfo
	unsafeRoots         []string
	publish             []string           // -p options the controller carries for serve.ports
	serveEnv            []string           // COOP_SERVE_URL_* the agent container still gets
	serviceEnv          []string           // COOP_SERVICE_<NAME>_URL for the approved services (filteredServiceEnv)
	servePlan           []servePublication // each serve port's outcome behind publish, for the agent's note
	releasePublish      func()             // gives up the workspace's publish claim (claimedPortFree); nil when none was asked for
	servicesNet         string             // the Compose network the controller joins, if any
	services            []networkgateway.ServiceBinding
	serviceProxyClients []networkgateway.ServiceProxyClient
	preparedServices    *preparedFilteredServices
	sections            *launchSections // the launch's narration, for a wait on the service launch lock
	uses                usesLinks       // the uses: networks the controller joins (uses_network.go)
	usesEnv             []string        // the uses: variables and their COOP_FORWARD for the agent container
	// taskVolume is the run-private task-channel volume coop created THIS run (taskchannel.go).
	// It is coop-owned, holds only the coop socket, and is mounted read-only, so it is exempt from
	// the workload volume-exposure check the same way this run's generated files are — its backing
	// mountpoint lives inside the daemon VM and is not a host path an agent could redirect.
	taskVolume string
	// sshVolume is this run's SSH agent channel volume (ssh_channel.go), exempt the same way and for the same
	// reasons. It is the only coop-ssh- volume this box may mount.
	sshVolume string
	// sshDestinations are the hosts this run's SSH access names; the gateway's SSH route reaches
	// only these (networkgateway.LaunchConfig.SSHDestinations).
	sshDestinations []networkgateway.SSHDestination
	// wallClock is Unix nanoseconds, never a time.Time: Sub on two time.Now readings uses the monotonic
	// clock, which stops while the host sleeps. nil reads the host's; a test moves it alone for a sleep.
	wallClock func() int64
	// builtTags are the per-definition tags of the images Coop built for this filtered host. The
	// box runs them by ID, so these are the only names a later build can weigh (reclaim.go).
	builtTags       []string
	broker          *credentialBrokerRun
	native          *nativeRun
	mcpScrub        []string        // the configured MCP file's token variables, kept out of the box env
	authMarkers     map[string]bool // frozen before admission; agent-writable profile state cannot widen env authority
	authoritySpec   RunSpec         // final mount guard for project/fork hardlink anchors
	authorityConfig *config.Config  // original host config; generated MCP snapshots never replace its privacy boundary
	mountRevalidate func() error    // rerun under the shared launch window immediately before agent creation
}

func (f *filteredExecution) workloadOutcome(code int, err error, cancelled bool) string {
	// A Ctrl-C the daemon recorded as ending the start is a cancellation like one coop heard.
	if cancelled || errors.Is(err, runtime.ErrDockerStartInterrupted) {
		return "cancelled"
	}
	if err == nil && code >= 0 {
		return "exited"
	}
	if f.startAttempted {
		return "runtime_failed"
	}
	return "launch_failed"
}

// Only this bounded, exact-owner runtime surface is available to the launch
// supervisor. Tests replace the daemon, not the policy or custody checks.
type filteredDocker interface {
	Close() error
	CreateVolume(context.Context, runtime.DockerRef) (runtime.DockerVolume, error)
	InspectVolume(context.Context, runtime.DockerRef) (runtime.DockerVolume, bool, error)
	RemoveVolume(context.Context, runtime.DockerRef) error
	CreateContainer(context.Context, runtime.DockerCreate) (string, error)
	InspectContainer(context.Context, runtime.DockerRef) (runtime.DockerContainer, bool, error)
	StartContainer(context.Context, runtime.DockerRef) error
	StartAttached(context.Context, runtime.DockerRef, io.Reader, io.Writer, io.Writer, func() error) (int, error)
	StopContainer(context.Context, runtime.DockerRef, int) error
	RemoveContainer(context.Context, runtime.DockerRef) error
	PruneContainers(context.Context, string, time.Duration) error
	ExecRead(context.Context, runtime.DockerRef, int, ...string) ([]byte, error)
	ExecApply(context.Context, runtime.DockerRef, ...string) error
	CopyArchive(context.Context, runtime.DockerRef, string, int) ([]byte, error)
	Image(context.Context, string) (string, map[string]string, error)
	ImageLayers(context.Context, string) (string, []string, error)
	TagImage(context.Context, string, string) error
	FileDigest(context.Context, runtime.DockerRef, string, int64) (runtime.DockerFile, error)
	TreeDigest(context.Context, runtime.DockerRef, string, int64) (runtime.DockerTree, error)
	ExistingNamedVolumeExposure(context.Context, []string) (runtime.VolumeExposure, error)
	ConnectNetwork(context.Context, string, runtime.DockerRef, ...string) error
	ConnectNetworkAt(context.Context, string, runtime.DockerRef, netip.Addr, ...string) error
	DisconnectNetwork(context.Context, string, runtime.DockerRef) error
	NetworkMembers(context.Context, string) (map[string]netip.Addr, error)
	Networks(context.Context) ([]runtime.DockerNetwork, error)
	ComposeServiceID(context.Context, string, string) (string, error)
	LabeledComposeServiceID(context.Context, string, string, string, string) (string, error)
}

// All policy and exposure checks precede runtime mutation. A returned execution
// on error still owns any published intent; the caller must run its cleanup.
func prepareFilteredExecution(ctx context.Context, cfg *config.Config, rt runtime.Runtime, spec RunSpec, capture *CapturedEgress, composeFile string, smoke *networkSmokeLaunch, sections *launchSections) (*filteredExecution, error) {
	var servePorts []int
	if capture == nil || capture.Store == nil || ctx == nil {
		return nil, errors.New("a filtered launch needs the rules admission froze for it")
	}
	if cfg.Egress != "open" && cfg.Egress != "filtered" {
		return nil, errors.New("this box was started with networking off, so filtered egress cannot apply — turn networking on, or run with --egress offline")
	}
	runRepo, err := filepath.Abs(projectPolicyRepo(spec))
	if err == nil {
		runRepo, err = filepath.EvalSymlinks(runRepo)
	}
	// The capture stays bound to the project whose approval and remembered
	// posture it was admitted against. A direct or loop launch runs IN that
	// project; a remote session's box mounts a fork workspace of it, so the two
	// paths differ there and the fork identity is what ties them together.
	project := capture.Project
	if err != nil || runRepo != project && !capturedSessionWorkspace(capture, spec, runRepo) {
		return nil, errors.New("these rules were approved for a different project directory")
	}
	var policy egress.Snapshot
	if capture.JobDigest != "" {
		if !spec.ControllerJob {
			return nil, errors.New("controller job capture requires controller job execution")
		}
		policy, err = capture.Store.LoadJobSnapshot(networkstate.JobSnapshotRef{JobDigest: capture.JobDigest, SessionID: capture.SessionID}, capture.Fingerprint)
	} else {
		if spec.ControllerJob {
			return nil, errors.New("controller job execution lacks job-scoped network capture")
		}
		policy, err = capture.Store.LoadSnapshot(project, capture.Fingerprint)
	}
	if err != nil {
		return nil, err
	}
	if policy.Mode != egress.Filtered {
		return nil, errors.New("a filtered launch needs filtered rules; these are not")
	}
	if err := policy.RequireSupported(); err != nil {
		return nil, err
	}
	// Asked before Docker does any work; the gateway configuration is checked again once it is whole.
	if capture.controllerModels {
		if spec.native == nil || spec.native.source == nil || spec.native.source.JobDigest != capture.JobDigest || spec.native.source.Session != capture.SessionID {
			return nil, errors.New("filtered controller job lacks its model relay")
		}
		for _, host := range spec.native.origins() {
			if policy.Domain(host, 443).Allowed {
				return nil, errors.New("controller model origin must not be directly accessible")
			}
		}
	}
	if capture.reachesNothing() && asksToReach(cfg, spec, policy) {
		return nil, errReachesSomething
	}
	authMarkers := profileMarkerSnapshot(cfg)
	brokerPlan, err := selectCredentialPlanWithMarkers(ctx, cfg, spec, authMarkers)
	if err != nil {
		return nil, err
	}
	for _, route := range brokerPlan.routesOrNil() {
		if policy.Domain(route.spec.Upstream, route.spec.Port).Allowed {
			return nil, fmt.Errorf("%s's API is also granted to the agent directly by this network policy; remove that grant so its key stays outside the box", credentialBrokerAgentName(route.provider))
		}
	}
	// Bearer MCP servers ride the same broker — for a box whose agents load the file; a raw box
	// consumes none, so a route there would only be a capability nobody needs. A direct grant of a
	// brokered host needs no refusal: the box never holds the token.
	if len(credentialScope(cfg, spec)) != 0 {
		if brokerPlan, err = planMCPRoutes(cfg, spec, spec.mcpSnapshot, brokerPlan); err != nil {
			return nil, err
		}
	}
	scrub, err := mcpScrub(cfg, spec)
	if err != nil {
		return nil, err
	}
	// Every route this run would hand the gateway, judged the gateway's way, here: one it would
	// refuse fails the launch configuration whole, with a reason naming nothing.
	if err := networkgateway.CheckBrokerRoutes(brokerPlan.gatewayRoutes()); err != nil {
		return nil, err
	}
	if spec.Serve {
		if err := brokerPlan.checkBrokerServePorts(spec.servePorts); err != nil {
			return nil, err
		}
	}
	// The captured policy decides which ports this run captures, so the serve
	// check needs it — and it still runs before anything is created.
	if spec.Serve {
		if err := checkFilteredServePorts(spec.servePorts, policy.TLSPorts()); err != nil {
			return nil, err
		}
	}
	approvedServices := serviceGrants(policy)
	if spec.Login && len(approvedServices) != 0 {
		// Every captured service grant requires a runtime binding. Do not start sidecars for
		// login, or silently strip grants and launch a different policy from the one admitted.
		return nil, errors.New("sign-in does not start project services; this filtered policy includes service grants — sign in from a project with a service-free network policy")
	}
	// box.network joins the whole sibling-services network on an open box; in
	// filtered mode a sidecar is reached through an approved `to: {service: <name>}`
	// grant, one exact container at a time, never by joining a shared network.
	stackSpec := spec.serviceLaunchSpec()
	if err := checkServicesHaveRules(cfg, stackSpec, composeFile, approvedServices); err != nil {
		return nil, err
	}
	// A controller job or a box that only holds prompts turns auto-up off itself; neither is the
	// person's choice to refuse.
	if !spec.ControllerJob && !spec.HandshakeOnly {
		if err := checkFilteredAutoUp(cfg, approvedServices); err != nil {
			return nil, err
		}
	}
	// A file a granted service needs is named here, before Docker does any work for the run. An editor
	// session's box may join running services, which opens no bind source: the session asks early with
	// the daemon at hand (EditorBoxReadiness), and the start itself still checks.
	if !sessionMayJoinServices(stackSpec) {
		if err := checkServiceFilesExist(stackSpec, composeFile, approvedServices); err != nil {
			return nil, err
		}
	}
	exposed := []string{spec.Repo, project}
	exposed = append(exposed, ConfigExposureRoots(cfg)...)
	for _, companion := range spec.CompanionRepositories {
		exposed = append(exposed, companion.HostPath)
	}
	for _, m := range mountedWritables(cfg, spec) {
		exposed = append(exposed, m.Host)
	}
	if err := capture.Store.CheckExposure(exposed); err != nil {
		return nil, err
	}
	candidate, err := capturedNetworkCandidate(capture, policy, smoke)
	if err != nil {
		return nil, err
	}
	if g := spec.gateCheckout; g != nil && g.draft != nil && g.draft.record.Owner != [2]string{candidate.Runtime.Endpoint, candidate.Runtime.DaemonID} {
		return nil, errors.New("filtered runtime changed during worker admission")
	}
	// A bind this box cannot take is named here, before Docker does any work for the run.
	if err := checkBindSources(spec.ExtraArgs, candidate.Runtime.Endpoint); err != nil {
		return nil, err
	}
	// The qualified candidate owns the endpoint. Replaying an admitted launch
	// must not rediscover a later ambient Docker context. An empty daemon
	// argument permits launch; the full candidate tuple is checked below.
	docker, err := runtime.BindDocker(ctx, rt, candidate.Runtime.Endpoint, "")
	if err != nil {
		return nil, err
	}
	if !spec.Quiet {
		// One line, once: a filtered launch waiting on a busy daemon should say
		// so rather than look hung.
		docker.OnSlowStart = func(elapsed time.Duration) {
			ui.Detail("waiting for Docker to start this box (%s so far)", elapsed.Round(time.Second))
		}
	}
	f := &filteredExecution{daemonMemory: docker.Info().MemTotal, store: capture.Store, docker: docker, policy: policy, agentIdentity: boxAgentIdentity(), ids: map[string]string{}, taskVolume: spec.taskVolume, sshVolume: spec.ssh.volumeName(), sshDestinations: spec.ssh.destinations(), authMarkers: authMarkers, authoritySpec: spec, authorityConfig: cfg, sections: sections}
	f.native = spec.native
	if brokerPlan != nil {
		f.broker = &credentialBrokerRun{plan: brokerPlan}
	}
	f.mcpScrub = scrub
	f.unsafeRoots = filteredWritableRoots(cfg, spec)
	qualificationID := capture.QualificationID
	if smoke == nil && capture.SessionID != "" {
		candidate, qualificationID, err = sessionLaunchQualification(ctx, docker, capture, policy, candidate, cfg.ImageOverride)
		if err != nil {
			return f, err
		}
	}
	if err := verifyNetworkCandidate(candidate, networkRuntimeBinding(docker.Info(), docker.Endpoint()), cfg.ImageOverride); err != nil {
		return f, err
	}
	if !qualifiedImagesPresent(ctx, docker, candidate) {
		return f, errors.New("the images this host was set up with disappeared while the box was starting — run it again")
	}
	f.builtTags = []string{clientImageTag(candidate.ClientDefinition), gatewayImageTag(candidate.GatewaySource)}
	// A project that ships its own box Dockerfile runs its own image, built on
	// the locked client image and proven derived from it with its clients intact
	// (derived_image.go) — before any container of this run exists. The preflight
	// smoke is deliberately excluded: it qualifies the locked image itself, and
	// what it proves must be that image, not a project's layers on top of it.
	if err := f.selectImage(ctx, rt, cfg, spec, candidate, smoke == nil); err != nil {
		return f, err
	}
	// The claim outlives the probe: the ports are bound only when the controller starts, well after
	// this, and a second box started in between would find them free too. Cleanup gives it up.
	var free func(int) bool
	free, f.releasePublish = claimedPortFree(spec, hostPortFree, forkspace.ClaimServePublish)
	f.publish, f.servePlan, f.serveEnv = filteredPublish(cfg, spec, free)
	if len(f.publish) == 0 {
		f.releasePublish() // this box binds no host port, so it keeps none from the next one
	}
	servePorts = publishedServePorts(f.servePlan)
	if len(approvedServices) != 0 {
		privateRoots := append(ConfigExposureRoots(cfg), project)
		for _, companion := range spec.CompanionRepositories {
			privateRoots = append(privateRoots, companion.HostPath)
		}
		// The remembered approval, not the snapshot, carries what each service
		// was approved to BE. A capture cannot answer that: it froze the rules.
		approval, err := capture.Store.ServiceApproval(project, approvedServices)
		if err != nil {
			return f, err
		}
		f.servicesNet, f.services, f.serviceProxyClients, f.preparedServices, err = resolveServiceBindings(stackSpec.serviceDefinitionContext(ctx), docker, rt, stackSpec, composeFile, approval, approvedServices, sections, privateRoots)
		if err != nil {
			return f, err
		}
		f.serviceEnv = filteredServiceEnv(composeFile, stackSpec, approvedServices)
	}
	// The uses: networks exist before the envelope below is read, so their subnets are protected and
	// the gateway's uses: routes are the only way across them.
	if !spec.HandshakeOnly && !spec.ControllerJob && !capture.reachesNothing() {
		served := stableServePorts(f.servePlan)
		own := ownServeFor(spec.serveWorkspace(), spec.servePorts, f.servePlan, true, spec.Serve)
		own.session = spec.SupervisorID
		f.uses = planUsesLinks(ctx, docker, spec.usesEnv, spec.serveWorkspace(), served, own)
		var forwards []string
		f.usesEnv, forwards = usesRunArgs(spec.usesEnv, f.uses)
		if len(forwards) > 0 {
			f.usesEnv = append(f.usesEnv, "-e", "COOP_FORWARD="+strings.Join(forwards, ","))
		}
	}
	// The protection envelope is inventoried AFTER Compose creates the approved
	// sidecars and their stopped internal network. Preparing them can add a
	// runtime network, and this run must protect the
	// host topology it will actually launch into, not the one before it.
	networks, err := docker.Networks(ctx)
	if err != nil {
		return f, err
	}
	protected, ingress, err := filteredProtectedAddresses(networks, f.hostAddresses)
	if err != nil {
		return f, err
	}
	f.protected = protected
	if len(servePorts) != 0 && !ingress.IsValid() {
		return f, errors.New("this Docker has no bridge gateway address, so a published serve port could not be limited to your host — drop serve.ports, or run with --egress open")
	}
	// The record stays bound to the QUALIFIED client image; a project image the
	// two proofs accepted is recorded beside it as what the workload actually
	// ran, never as what this run was qualified for.
	projectImage := ""
	if f.image != candidate.ClientImage {
		projectImage = f.image
	}
	host, _ := thisHost() // "" when this coop cannot name its host; then no other coop judges the run
	executionSpec := networkstate.ExecutionSpec{Host: host, Project: project, PolicyFingerprint: policy.Fingerprint,
		QualificationID: qualificationID, ClientImage: candidate.ClientImage, ProjectImage: projectImage,
		Runtime: "docker", DaemonID: docker.Info().ID, Endpoint: docker.Endpoint(), GatewayImage: candidate.GatewayImage,
		SessionID: capture.SessionID, AttemptID: capture.AttemptID, JobDigest: capture.JobDigest, Protected: protected}
	if f.native != nil && f.native.source != nil {
		executionSpec.PlannedID = f.native.plannedID
	}
	// A `service:` rule names no address, so the record keeps the one each was
	// bound to: a later `coop net check` answers what the gateway granted.
	for _, binding := range f.services {
		executionSpec.Services = append(executionSpec.Services, networkstate.ServiceAddress{Name: binding.Name, RuleID: binding.RuleID, Address: binding.Address})
	}
	if smoke == nil {
		executionSpec.LaunchAgent = spec.Agent
		f.record, err = f.store.CreateExecution(ctx, executionSpec)
	} else {
		f.record, err = smoke.authority.CreateExecution(ctx, executionSpec)
	}
	if err != nil {
		return f, err
	}
	spec.lifeline.network(f.record.ID) // before the gateway pair exists, so a kill from here on settles it
	if smoke != nil && smoke.registered != nil {
		smoke.registered(f.record)
	}
	if f.native != nil {
		if f.native.source != nil && f.native.runID != f.record.ID {
			return f, errors.New("controller model grant does not match filtered execution")
		}
		f.native.runID = f.record.ID
	}
	usesProducers, usesConsumers := f.uses.routes()
	launch := networkgateway.LaunchConfig{Version: 1, RunID: f.record.ID, Epoch: f.record.Epoch, AgentUID: uint32(f.agentIdentity.uid), Policy: policy, Protected: protected,
		Services: f.services, ServiceProxyClients: f.serviceProxyClients, Serve: servePorts, Ingress: ingress, Brokers: f.broker.gatewayRoutes(), NativeOrigins: f.native.origins(),
		SecretOrigins: f.native.secretOrigins(), SSHDestinations: f.sshDestinations, UsesProducers: usesProducers, UsesConsumers: usesConsumers}
	if err := launch.Validate(); err != nil {
		return f, err
	}
	if capture.reachesNothing() && reachableFrom(launch) {
		return f, errReachesSomething
	}
	data, err := json.Marshal(launch)
	if err != nil {
		return f, err
	}
	f.record, err = f.store.PrepareArtifacts(ctx, f.record.ID, f.record.Revision, data)
	if err != nil {
		return f, err
	}
	if f.config, err = f.store.LaunchConfigPath(f.record.ID); err != nil {
		return f, err
	}
	f.runfiles, err = f.store.RunFilesPath(f.record.ID)
	return f, err
}

var errReachesSomething = errors.New("this box was to reach nothing, and its network gateway would let it reach something")

// asksToReach reports a run of a capture that reaches nothing which still asks for a way out: a rule,
// an agent account, services, served ports, SSH hosts, secrets or another project's dev server.
func asksToReach(cfg *config.Config, spec RunSpec, policy egress.Snapshot) bool {
	return len(policy.Grants)+len(policy.Dependencies)+len(credentialScope(cfg, spec))+len(spec.servePorts)+len(spec.usesEnv.Reach) != 0 ||
		spec.Network || spec.Serve || spec.Login || spec.ssh.active() || spec.native != nil
}

// reachableFrom reports a gateway configuration that lets its box reach anything, or be reached: a
// rule, a provider or MCP route, a service, a secret's or SSH host, a uses: route or a served port.
func reachableFrom(launch networkgateway.LaunchConfig) bool {
	return len(launch.Policy.Grants)+len(launch.Policy.Dependencies)+len(launch.Services)+len(launch.ServiceProxyClients)+
		len(launch.Serve)+len(launch.Brokers)+len(launch.NativeOrigins)+len(launch.SecretOrigins)+len(launch.SSHDestinations)+
		len(launch.UsesProducers)+len(launch.UsesConsumers) != 0
}

func (f *filteredExecution) selectImage(ctx context.Context, rt runtime.Runtime, cfg *config.Config, spec RunSpec, candidate networkstate.CandidateSpec, projectImage bool) error {
	f.image = candidate.ClientImage
	if projectImage && !spec.HandshakeOnly {
		derived, tag, err := filteredProjectImage(ctx, cfg, f.docker, f.store, spec, candidate, f.sections)
		if err != nil {
			return err
		}
		if derived != "" {
			f.image = derived
			// The box runs it by ID, so its TAG is what a later build of this project weighs.
			f.builtTags = append(f.builtTags, tag)
		}
	}
	// An explicitly approved rebuild is valid project authority, but not the workload
	// a caller froze before recording its run. Compare only after the normal image proof.
	if spec.ExpectedImageID != "" && f.image != spec.ExpectedImageID {
		return errors.New("the workload image no longer matches the image selected for this run")
	}
	return nil
}

// useEditableHomes takes in the private home a launch prepared for an agent. The box mounts that
// copy and only the history folders of the agent's own home, so the home itself stops counting as
// a folder the box can write: left in the list, it refuses those history folders as nested in it.
// The copy is one of this run's generated files, whose mounts validateMounts pins by identity
// inside the run's own records, so it is no root of its own.
func (f *filteredExecution) useEditableHomes(cfg *config.Config, spec RunSpec) {
	f.authoritySpec.editableHomes = spec.editableHomes
	f.unsafeRoots = slices.DeleteFunc(filteredWritableRoots(cfg, spec), func(root string) bool {
		for _, home := range spec.editableHomes {
			if root == home.dir {
				return true
			}
		}
		return false
	})
}

func filteredWritableRoots(cfg *config.Config, spec RunSpec) []string {
	roots := []string{spec.Repo, projectPolicyRepo(spec)}
	if configRoots := ConfigExposureRoots(cfg); len(configRoots) > 1 {
		for _, root := range configRoots[1:] {
			// BoxHome is protected host authority, not a directory mounted into the box.
			// Treating it as writable rejects the selected profile beneath the default agents/ tree.
			// What this can still add is the native authority folder when it sits outside ConfigDir.
			// No box mounts it; listing it keeps every bind source out from under it, a second
			// guard beside CheckExposure.
			if root != cfg.BoxHome && root != cfg.RunfilesHome() {
				roots = append(roots, root)
			}
		}
	}
	for _, m := range mountedWritables(cfg, spec) {
		roots = append(roots, m.Host)
	}
	return roots
}

// filteredProtectedAddresses is the envelope this run's kernel refuses before
// any grant: this host's own interface addresses AND the runtime's networks —
// every subnet it allocates plus the gateway the daemon holds in it. Without
// the second half a granted CIDR that happens to cover a bridge subnet would
// reach every sibling container, another session's box, and the daemon's own
// gateway; none of those is a destination any rule may grant.
//
// It also returns the default bridge's gateway: that is the source address a
// host-published serve port arrives from, and the only ingress a served port
// accepts. An invalid address means this runtime cannot publish one.
func filteredProtectedAddresses(networks []runtime.DockerNetwork, hostAddresses func() ([]netip.Prefix, error)) ([]netip.Prefix, netip.Addr, error) {
	if hostAddresses == nil {
		hostAddresses = filteredHostAddresses
	}
	protected, err := hostAddresses()
	if err != nil {
		return nil, netip.Addr{}, err
	}
	var ingress netip.Addr
	for _, network := range networks {
		for _, subnet := range network.Subnets {
			if subnet.Addr().Is4() && !slices.Contains(protected, subnet) {
				protected = append(protected, subnet)
			}
		}
		for _, gateway := range network.Gateways {
			if !gateway.Is4() {
				continue
			}
			if network.Name == "bridge" && !ingress.IsValid() {
				ingress = gateway
			}
			prefix := netip.PrefixFrom(gateway, gateway.BitLen())
			if !slices.Contains(protected, prefix) {
				protected = append(protected, prefix)
			}
		}
	}
	if len(protected) == 0 || len(protected) > networkgateway.MaxProtectedRanges {
		return nil, netip.Addr{}, fmt.Errorf("a filtered box can protect 1 to %d host and Docker network addresses, and this host has %d", networkgateway.MaxProtectedRanges, len(protected))
	}
	slices.SortFunc(protected, func(a, b netip.Prefix) int { return strings.Compare(a.String(), b.String()) })
	return protected, ingress, nil
}

func filteredHostAddresses() ([]netip.Prefix, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil, errors.New("this host's own addresses could not be read, and a filtered box must protect them")
	}
	var protected []netip.Prefix
	for _, value := range addresses {
		prefix, err := netip.ParsePrefix(value.String())
		if err != nil {
			return nil, errors.New("host interface address cannot be protected unambiguously")
		}
		address := prefix.Addr().Unmap()
		prefix = netip.PrefixFrom(address, address.BitLen())
		if !slices.Contains(protected, prefix) {
			protected = append(protected, prefix)
		}
	}
	if len(protected) == 0 || len(protected) > networkgateway.MaxProtectedRanges {
		return nil, fmt.Errorf("a filtered box can protect 1 to %d host addresses, and this host has %d", networkgateway.MaxProtectedRanges, len(protected))
	}
	slices.SortFunc(protected, func(a, b netip.Prefix) int { return strings.Compare(a.String(), b.String()) })
	return protected, nil
}

func (f *filteredExecution) ref(role string) runtime.DockerRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := networkResourceRef(f.record, role)
	ref.ID = f.ids[role]
	return ref
}

// networkResourceRef names one of a run's resources: its fixed name and the run labels only coop
// sets, so neither cleanup nor recovery ever takes a resource another process made under that name
// for the run's. Whether its supervisor is gone is judged from the run's record, never a label.
func networkResourceRef(record networkstate.Execution, role string) runtime.DockerRef {
	for _, resource := range record.Resources {
		if resource.Role == role {
			return runtime.DockerRef{Name: resource.Name, Labels: map[string]string{
				LabelNetworkRun: record.ID, "coop.network.epoch": record.Epoch,
				"coop.network.scope": record.Scope, "coop.network.role": role,
			}}
		}
	}
	return runtime.DockerRef{}
}

// createRef is role's reference as the run creates it: with its supervisor's label too, pid,
// start token and host, so a person reading `docker ps` sees which coop runs it.
func (f *filteredExecution) createRef(role string) runtime.DockerRef {
	ref := f.ref(role)
	f.mu.Lock()
	supervisor := f.record.Supervisor
	f.mu.Unlock()
	ref.Labels[LabelNetworkSupervisor] = fmt.Sprintf("%d:%s:%s", supervisor.PID, supervisor.StartToken, supervisor.Host)
	if role == "agent" && f.filesystem != nil {
		ref.Labels[filesystemLabel] = f.filesystem.record.Parent
	}
	return ref
}

// Reread before each CAS: a failed rename/fsync may have published the previous
// revision. No runtime operation happens while the registry lock is held.
func (f *filteredExecution) update(change func(networkstate.Execution) (networkstate.Execution, error)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.store.Execution(f.record.ID)
	if err != nil {
		return err
	}
	f.record = current
	next, err := change(current)
	if err == nil {
		f.record = next
	}
	return err
}

func (f *filteredExecution) accept(ctx context.Context, snapshot networkview.Snapshot) error {
	return f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
		return f.store.AcceptSnapshot(ctx, r.ID, r.Revision, snapshot)
	})
}

// builtImageTags names the per-definition images this filtered launch rests on, so a later build
// counts them as used. A run that is not filtered rests on none.
func (f *filteredExecution) builtImageTags() []string {
	if f == nil {
		return nil
	}
	return f.builtTags
}
