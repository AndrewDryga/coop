package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsimage"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runfiles"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/taskchannel"
	"github.com/AndrewDryga/coop/internal/ui"
	"github.com/AndrewDryga/coop/internal/workerproto"
	"golang.org/x/sys/unix"
)

// Container labels coop stamps on its boxes so it can find and tear them down later. The SET
// sites (assembleArgs, below) and the cleanup queries/removals MUST agree —
// a label renamed on only one side would orphan running containers — so both reference these.
const (
	LabelKey            = "coop"                 // every coop box: coop=box
	LabelBox            = "box"                  //   (its value)
	LabelSupervised     = "coop.supervised"      // a supervised inner box (build/update restart it): =1
	LabelOn             = "1"                    //   (its value)
	LabelSupervisor     = "coop.sup"             // value=<supervisor id>, so a supervisor kills only its own
	LabelFork           = "coop.fork"            // readable value=<fork name> for runtime diagnostics
	LabelForkOwner      = "coop.fork-owner"      // repo-scoped value, so stop never reaps another repo's namesake
	LabelForkGeneration = "coop.fork-generation" // immutable workspace incarnation; fences reused names
	LabelForkWorker     = "coop.fork-worker"     // detached loop only; foreground/ACP boxes are never stopped with it
	LabelRun            = "coop.run"             // value=<loop run id>, so cancellation reaps the daemon-owned box
	LabelExecution      = "coop.execution"       // exact host activity record; runtime cleanup never guesses by kind/name
	LabelNetworkRun     = "coop.network.run"     // a filtered run's gateway containers and volumes: value=<network run id>
	// LabelServes is the execution ID of the box a helper serves, so a reader can pair the two. It is
	// its own key because cleanup reads LabelExecution and LabelNetworkRun: a helper carrying either
	// would be removed or matched as the box itself.
	LabelServes = "coop.serves"
	// LabelNetworkSupervisor names the coop process that runs a filtered run's gateway resources:
	// <pid>:<start token>:<host>, as its execution record does.
	LabelNetworkSupervisor = "coop.network.supervisor"
	// LabelHost records the HOST PROCESS supervising this box, as
	// v2:<workspace-scope>:<host>:<pid>:<start-token> — the versioned form parseSupervisorLabel reads
	// back. Every other label above names a LOGICAL owner (a run, a supervisor id, a fork); none of
	// them says which process would have removed the box, so nothing could decide whether a box left
	// behind by a SIGKILLed coop is an orphan. Cleanup is pull-only (--rm never fires on SIGKILL),
	// and this is what a later invocation in the SAME workspace pulls on: see SurveyOrphanBoxes.
	LabelHost = "coop.host"
	// DescendantsDrainedExit and DescendantsTimedOutExit are emitted only by coop-entry in an
	// opted-in supervised run. Keep them outside ordinary provider conventions and remap raw
	// provider use in the entrypoint before the host sees it.
	DescendantsDrainedExit  = 190
	DescendantsTimedOutExit = 191
)

// RunSpec describes a single container run.
type RunSpec struct {
	appleNIC      string
	appleUses     []appleUse
	appleMeter    *networkgateway.AppleMeter
	appleServices *appleServiceScope
	// ServeBinds maps a serve port to the host port this box publishes it on, when an editor session
	// forwards the stable port to whichever of its boxes is live. Empty publishes on the stable port,
	// except in a box beside the project's dev server, which Run gives private ports of its own.
	ServeBinds map[int]int
	ServeTaken map[int]bool // the serve ports whose stable port something else holds, for the agent's note
	Image      string
	// ExpectedImageID binds a host-preflighted workload to its immutable image, even when
	// filtered preparation resolves the image again from explicit project-build approval.
	ExpectedImageID string   `json:"-"`
	Repo            string   // host repo to mount
	Workdir         string   // where Repo mounts; empty defers to resolveWorkdir (the repo's real host path)
	Cmd             []string // command + args to run in the box
	// PolicyRepo is the trusted source for .agent/project.yaml box policy. Empty uses Repo.
	PolicyRepo string
	// IsolatedParent carries the trusted publication boundary into disposable gate
	// clones, which have no persistent fork generation. Remote/model input cannot set it.
	IsolatedParent string `json:"-"`
	// Only the host preparing a pinned publication candidate can supply its
	// generation and tree. Rechecking that tree may reuse the same downloads.
	IsolatedFork forkspace.Identity `json:"-"`
	IsolatedTree string             `json:"-"`
	// ControllerJob suppresses repository-authored settings outside its frozen runtime grant.
	// The host child sets this only from the daemon's session environment, never from a box.
	ControllerJob     bool               `json:"-"`
	ControllerRuntime *ControllerRuntime `json:"-"`
	// Only a daemon planning a controller job can select this credential source.
	ControllerModels bool `json:"-"`
	// GradeSnapshot marks this launch as `coop eval`'s grader running against a trial snapshot, and
	// turns OFF secret shadowing of the mounted tree — a grader must see what the candidate actually
	// wrote, including a file named like a secret. It is refused together with Homes, so it can never
	// be the reason an unshadowed tree is mounted beside model credentials.
	GradeSnapshot bool
	// EvalVerifier names the one hidden shipped verifier selected by the host grader.
	// It is never candidate authority; the mount guard admits it only read-only.
	EvalVerifier string `json:"-"`
	// RepoReadOnly mounts Repo read-only. Maintenance checks can inspect an isolated candidate
	// without letting the command alter even that disposable tree.
	RepoReadOnly bool
	// LoopQueues names only the queues selected by the host loop. Reviewers
	// and custom commands may have no worker output lease.
	LoopQueues []string `json:"-"`
	// RepoReadOnlyPaths remounts real descendant directories read-only after a writable Repo bind.
	// Review stages use it for task queues so source-fixing access never grants lifecycle access.
	RepoReadOnlyPaths []string
	// ReviewSubjects are the exact completed task IDs whose durable evidence a review needs.
	// The host sets them; a remote run cannot expand what the private queue snapshot includes.
	ReviewSubjects []string `json:"-"`
	// Review selects the trusted review-only compose file and literal environment. The disposable
	// candidate remains writable for ignored build output; callers verify source identity afterward.
	Review bool
	// FormatCorrection is the one exact-session review-envelope repair. It keeps the selected
	// provider credential and native session under the same in-box cwd, but overlays that cwd with
	// an empty read-only directory and omits project MCP, preset peers, and sibling services.
	FormatCorrection bool `json:"-"`
	// ReuseServices is set after the same logical run prepared an unchanged sibling stack, including
	// read-only review and credential/rate-limit retries. The new box still joins and inspects it.
	ReuseServices bool `json:"-"`
	// CompanionRepositories are policy-pinned snapshots mounted read-only at
	// /coop/repositories/<name>. The remote request surface cannot populate this field.
	CompanionRepositories []CompanionRepository

	Homes   bool // mount per-agent home dirs, env-file, INSTRUCTIONS, and MCP configs
	Network bool // join the sibling-services network if `coop up` created one
	Cache   bool // mount the shared dependency cache volume

	// Agent names the launched registered agent whose credential home and
	// env-file API key this run may mount — so a plain `coop claude` box can't read the
	// other providers' credentials. Empty for a raw/maintenance run (no agent session), which
	// mounts no agent credentials at all. ConsultLead (below) widens the scope to the
	// EXPLICIT peers in Peers, since the lead is told to invoke them. See
	// credentialScope. Ignored when Homes is false.
	Agent string
	// AgentCommand says Cmd is this registered agent's ordinary interactive/headless/session CLI,
	// so box.Run may apply adapter-owned command wiring from the validated MCP snapshot. ACP and
	// maintenance commands leave it false even when Agent scopes their credential home.
	AgentCommand bool
	// Login runs only the selected provider's sign-in flow. Project service/tool setup is not
	// part of authentication; network policy and secret-shadowing protections still apply.
	Login bool
	// HandshakeOnly runs Coop's locked client image without the project's layers or its project file,
	// and with the project read-only, so an editor can connect while the project's own box is not
	// ready. No agent turn runs in it: the proxy holds every prompt (acpproxy.Child.HoldPrompts). Its
	// policy holds none of the project's rules (AdmitHoldingNetwork), so it needs no project build,
	// starts no service and grants nothing. Only a host supervisor sets it.
	HandshakeOnly bool

	deferProjectBuild bool // admission only: NetworkAdmission.ProjectBuild said an editor session asks for itself

	ForceNoTTY      bool               // ACP: attach stdin (-i) but never allocate a tty
	ForwardStdin    bool               // coop run/shell: attach a piped or redirected stdin (-i) for the command to read
	Serve           bool               // publish .agent/project.yaml serve.ports so a dev server in the box is reachable from the host
	servePorts      []int              // validated project policy carried into argument assembly by Run
	serveBeside     bool               // ServeBinds are this box's own, beside the project's dev server (besideDevServer)
	servePlan       []servePublication // each serve port's outcome, decided once by Run for the note and the publish args
	usesEnv         UsesEnvironment    // what this run's approved uses: give it, resolved once by Run
	native          *nativeRun         // host-only canonical account broker for this exact run
	missingSecrets  []missingSecret    // optional box.secrets not saved on this machine, which this run goes without
	nativeNamespace string             // full inspected open namespace-owner ID
	SupervisorID    string             // non-empty for a supervised inner box: tags it coop.supervised=1
	// (build/update restart it) + coop.sup=<id> (its supervisor kills exactly its boxes)
	sessionSupervisor string // a supervised box's service label, read once as the run starts (rememberSessionSupervisor)
	lifeline          *lifeline
	ShareACPSessions  bool   // mount the primary's per-repository ACP home, so a session survives an account switch
	ForkName          string // non-empty for a detached fork loop's box: readable runtime label
	ForkOwner         string // repo-scoped label used by `coop fork stop`; required with ForkName
	ForkGeneration    string // immutable host-owned generation; empty for every non-fork run
	ForkWorker        bool   // this box belongs to the detached worker stopped by `coop fork stop`
	// ActivityRepo is the canonical project whose host-owned execution registry receives this
	// sandbox. ActivityKind empty preserves the ordinary unregistered maintenance-box behavior.
	ActivityRepo             string
	ActivityKind             forkspace.ExecutionKind
	ActivityRole             forkspace.ExecutionRole
	ActivityTask             *forkspace.ExecutionTaskRef
	ActivitySource           string
	ActivityStage            string              // a loop's box: work or review, for coop status (forkspace.ExecutionFacts)
	ActivityUsage            *forkspace.RunUsage // a loop's box: the run's usage before it, for coop status
	ActivitySession          string              // an editor session's box: the session's id, for coop status
	ActivityLabel            string              // the editor session's --label or a name for a command such as the dev server
	ActivityReservationOwner string
	SessionStoreID           string // authenticated session daemon's stable owner namespace
	activityID               string
	RunID                    string // the loop run's or remote session turn's id: labels the containers and owns the run's services
	Batch                    bool   // loop/doctor: no tty, stdin from /dev/null
	// LoopPresentation opts a batch loop attempt into the loop-owned grouped setup narration.
	// Batch keeps its execution meaning; other batch/quiet/ACP callers remain silent.
	LoopPresentation bool `json:"-"`
	// SuperviseDescendants keeps coop-entry alive after a successful provider exit long enough to
	// drain agent-owned background jobs. It is intentionally opt-in: an interactive box retains
	// the ordinary exec contract and never waits for a shell job the user started.
	SuperviseDescendants bool
	Quiet                bool      // suppress the "shadowed N secret path(s)" line (doctor)
	Stdout               io.Writer // capture output (doctor); nil means inherit os.Stdout
	Stderr               io.Writer // capture/discard the container's stderr; nil means inherit os.Stderr
	ExtraArgs            []string  // extra runtime args for this run (e.g. doctor's probe mount)
	// GitChangesByCaller leaves the list of Git state that changed while the box ran to a caller
	// that compares a longer span and prints it in its own report (the loop, under its task).
	GitChangesByCaller bool `json:"-"`
	// SessionOutputRoot is the one host-owned writable subtree a read-only remote session mounts
	// beside its checkout. It is never request data; mount validation exact-allows this
	// source while protecting the rest of the session daemon's state.
	SessionOutputRoot string `json:"-"`
	// ControllerReviewRoot/ID identify the daemon-created disposable review checkout. Only that
	// exact checkout may be mounted from private session state for a controller-job gate.
	ControllerReviewRoot string `json:"-"`
	ControllerReviewID   string `json:"-"`

	// CapturedEgress is host-owned frozen network authority, produced by
	// AdmitNetwork before launch. It is never populated from a request or a
	// serialized spec: a box cannot grant itself network access.
	CapturedEgress *CapturedEgress `json:"-"`
	// OnNetworkReport, when set, receives this run's filtered-networking summary
	// once cleanup sealed the receipt — in EVERY mode, including the batch and
	// quiet ones this package prints nothing for. A caller that owns its own
	// output (the loop) surfaces the refusals there; a nil hook is the ordinary
	// run. Host-side only, like the capture it reports on.
	OnNetworkReport func(NetworkReport) `json:"-"`
	// Host-only diagnostic; quiet callers such as doctor still receive selection.
	OnFilesystemReport func(FilesystemReport) `json:"-"`
	// NetworkClient is the client kind this run launches, so filtered admission
	// asks each provider for the endpoints that client actually needs. Empty is
	// the ordinary CLI; an ACP launch sets it explicitly.
	NetworkClient egress.Client
	// NetworkAdmission marks the synthetic whole-loop spec used only to freeze one
	// policy before any iteration starts.
	NetworkAdmission bool `json:"-"`
	projectEnv       map[string]string
	filesystem       *filesystemAdmission
	allowCaseExposed bool
	// mcpSnapshot is the validated MCP configuration as CONFIGURED, if any: what a filtered run
	// brokers bearer servers from, and what an offline run reads the token names to scrub from — so
	// it deliberately keeps the servers an offline run then leaves out (mcpScrubNames). Reassigning
	// it after that rewrite would silently stop scrubbing the omitted servers' tokens.
	// claudeMCPFile is claude's own view of it, mounted for --mcp-config.
	mcpSnapshot   []byte
	claudeMCPFile string
	// hiddenMCPTokens are the variables read only by shared servers this project does not get
	// (hiddenMCPTokens). No box of the project gets them, whatever its network.
	hiddenMCPTokens []string
	// projectMCPNames are the snapshot's servers that came from the project's mcp:, for an editor
	// session to let its own server of the same name win.
	projectMCPNames []string
	// DesktopBrief is set by the desktop project agent with a live host publisher.
	DesktopBrief bool `json:"-"`
	briefSource  string
	// editableHomes replaces the selected settings root with a private copy
	// while keeping only the adapter's history folder persistent.
	editableHomes map[string]editableHome

	// hostFilesDir is this box's folder for host file proposals, mounted writable at HostFilesPath,
	// and hostFilesGit the paths Git's settings on the host lead to, which the box's note lists.
	hostFilesDir string
	hostFilesGit []hostGitPath
	// gateSlotFile is this run's generated coop-gate-slot helper, mounted at GateSlotPath.
	gateSlotFile string
	// gitSettingsDir is this box's private Git folder on the host, mounted writable at
	// GitSettingsPath; empty when the box gets none. gitLauncherFile is this run's git launcher,
	// mounted at GitLauncherPath (gitsettings.go).
	gitSettingsDir, gitLauncherFile string
	gateCheckout                    *GateCheckout
	workerShell                     bool
	devStack                        bool
	devDefinition                   []byte
	// hookFolders are this box's copies of the hooks folders Git tracks nothing in, each mounted
	// writable over the project's folder (hookfolder.go).
	hookFolders []hookFolderCopy

	appleGateCache string // set only for shared caches on managed Apple images
	// gateTmpfs is the --tmpfs value for GateTmpPath, where that helper puts a gate's temp files;
	// empty where the runtime does not take Docker's flags.
	gateTmpfs string
	// MCPHandoffID binds an editor's tool handoff to one child generation without changing
	// RunID's runtime and service ownership. Remote sessions use their existing RunID instead.
	MCPHandoffID string
	// ExpectedShares binds a parked editor child to its supervisor's file approvals.
	ExpectedShares string `json:"-"`
	// OnParkedMounts supplies the host with the same check used at
	// mount admission, for the one handoff from idle to active.
	OnParkedMounts func(func(context.Context) error) `json:"-"`
	// networkSmoke is the host preflight permit. Unexported on purpose: only the
	// in-package setup workflow can drive a smoke through this same engine, so
	// what it proves is exactly what a workload later gets.
	networkSmoke *networkSmokeLaunch

	// Ctx, when non-nil, makes the run cancelable: the container runs in its own process group
	// and canceling Ctx tears it down (SIGTERM→SIGKILL). The loop sets it so a second Ctrl-C stops
	// the current iteration now; ACP and fork sessions, evals, builds and fork merge gates set it too.
	// A nil Ctx is a plain run (a filtered one still makes its own, to tear down on a signal).
	Ctx context.Context

	// OnRuntimeLaunch, when set, is called exactly once at the runtime-launch boundary: after
	// every host-side step (filesystem projection, sibling services, network inspection, argument
	// assembly) and immediately before the container starts. The loop arms its provider-attempt
	// watchdog here, so a slow host setup is never charged to the provider as silence — and a
	// deadline can only cancel work Ctx can actually reach. It must return promptly: the launch
	// waits on it. A nil hook is the ordinary run, signaling nothing.
	OnRuntimeLaunch func()
	// OnSetupStep lets the desktop distinguish helper startup from the
	// workload itself. It carries fixed progress labels only.
	OnSetupStep func(string) `json:"-"`
	// OnServiceLaunchWait, when set, hears that this box started waiting for the other boxes in its
	// project to let it start its services (true), and that the wait ended (false). A supervisor with
	// no terminal tells its threads; everyone else reads the launch's own narration.
	OnServiceLaunchWait func(waiting bool)
	// OnOwnBoxesHoldLaunch, when set, hears that only this session's parked boxes keep its own box from
	// starting services. They never stop by themselves, so its supervisor has to stop them.
	OnOwnBoxesHoldLaunch func()

	// StartingNotice is optional interactive guidance directly below the Starting heading.
	// It is presentation only, never a runtime callback or serialized launch authority.
	StartingNotice string `json:"-"`
	// Subject, when set, is what the Starting and Stopping lines name instead of the agent: a
	// command run with an agent's account that is not the agent, such as the loop's debug shell.
	// It is presentation only, like StartingNotice.
	Subject string `json:"-"`
	// CommandStarted is when the command that asked for this launch started. The Starting line says
	// how long the launch took from it, so work the command did before Run, such as rebuilding
	// Coop's box, counts. Zero counts from the launch itself. Presentation only.
	CommandStarted time.Time `json:"-"`

	// ConsultLead names the lead agent of a consult-capable run: it gets a
	// light, optional "second opinion" directive merged into its instruction file,
	// naming the EXPLICIT peers (Peers) it may consult read-only on hard calls. Scoped
	// to the lead so peers it spawns don't recurse. Empty = no consult directive.
	ConsultLead string

	// AssignedTask is the loop task this iteration owns. The box's prepare-commit-msg hook stamps
	// its Coop-Task trailer, so an agent that forgets one does not lose the whole completion.
	// Empty outside a loop work iteration — nothing is assigned, so nothing is stamped — and under
	// review rework, whose repair commit must stay unbound: the task's binding is already in history.
	AssignedTask string

	// TaskTools, when set, gives the box coop's task tools: a run-private channel (taskchannel.go)
	// serves this server — internal/taskmcp's, built by the caller from the queue it owns — the
	// box mounts the channel's socket read-only, and, with Homes, the `coop-tasks` MCP server is
	// bound into every provider projection. The loop sets it for a work iteration; nil everywhere
	// else means nothing is mounted or bound.
	TaskTools TaskToolServer
	// TaskChannelVolume, when set, names the channel's volume instead of a fresh one: an editor's
	// supervisor names each child's, so it can remove the volume of a child it had to kill, which
	// could not close its own channel. It must be a name NewTaskChannelVolume makes.
	TaskChannelVolume string
	taskVolume        string // the channel's run-private volume name, chosen by Run
	// OneRunSSH is the SSH hosts the person allowed for this run alone (coop run, shell and agent
	// --ssh), host keys read and confirmed on the host terminal before launch. Host-side only: never
	// serialized, never from a request.
	OneRunSSH []networkstate.SSHGrant `json:"-"`
	// SSHAgentProbe, when set, gives the box the SSH agent channel served by this server instead of
	// box.ssh's: no grants, files or log. Only coop doctor sets it, with an agent it made itself, to
	// prove the channel from inside a box.
	SSHAgentProbe SSHAgentServer `json:"-"`
	ssh           *sshAccess     // the run's SSH access, decided by attachProjectSSH
	// cachePrivate maps each cache subdirectory this run does not share (cachePrivateDirs) to its
	// empty stand-in; Run creates them.
	cachePrivate  map[string]string
	ownDownloads  string // why this box does not get the project's shared lockedDownloads; "" when it does (leaseAppleDownloads)
	leasedCache   string // the cache whose shared lockedDownloads this box has, by name; "" for none
	cacheVolume   string // the project's ~/.cache volume (projectCacheVolume); Run sets it
	cacheOwner    string // the checkout the cache volume belongs to, its label's value
	isolatedSlots string // host directory with two read-only locks, shared only for scheduling
	isolatedPool  string // common slot key for isolated checkouts of a project
	// privateVolumes are the checkout's box.private volumes this box mounts (privateFolderMounts);
	// Run sets them before any mount check reads the spec.
	privateVolumes []string

	// Peers is the EXPLICIT peer set for this run — the targets named by repeatable
	// --peer (a normal run, ACP, or a loop run), each provider[:model] (no
	// account: a same-provider peer shares the lead account; others use their default).
	// Only these providers' credentials mount as peers, only they are named in the consult
	// directive, and the in-box coop-consult refuses any other (COOP_PEERS). A preset's own
	// consult/delegate roles join separately (their role agents also mount + become
	// consultable). Empty = the lead consults no ad-hoc peer.
	Peers []agents.Target

	// Preset, when set, is the loaded orchestration preset for this run: the lead's
	// instruction file gets the generated routing block (roles, modes, exact consult/
	// delegate invocations) instead of the generic consult directive, consult/delegate
	// role agents join the credential scope, and a delegate role mounts coop-delegate
	// plus its per-role contracts and env. The cli loads and applies the preset's
	// model/credential selections before calling Run.
	Preset            *preset.Preset
	configPublication string // host-prepared startup witness, never controller input
}

func runServiceOwner(spec RunSpec) string {
	// A remote session already owns a dedicated reserved fork workspace. Its workspace-scoped
	// project is therefore private and, unlike the per-turn RunID, stable across the session.
	if spec.ActivityKind == forkspace.ExecutionRemoteSession {
		return ""
	}
	if spec.RunID != "" {
		return spec.RunID
	}
	return spec.ActivitySource
}

type CompanionRepository struct {
	Name       string `json:"name"`
	HostPath   string `json:"-"`
	BaseCommit string `json:"base_commit"`
}

type companionRepositoryEnvironment struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	BaseCommit string `json:"base_commit"`
}

// ttyMode is how stdin and the tty are wired for a run.
type ttyMode int

const (
	ttyNone        ttyMode = iota // no -i/-t; stdin not attached (batch, agent sessions, /dev/null)
	ttyInteractive                // -it; an interactive terminal
	ttyStdinOnly                  // -i; stdin attached without a tty (ACP, input piped into coop run/shell)
)

// stdinKind is what the launching process was handed as stdin.
type stdinKind int

const (
	stdinEmpty    stdinKind = iota // /dev/null or a closed descriptor: nothing to read
	stdinTerminal                  // an interactive terminal
	stdinInput                     // anything else: a pipe, a redirected file, a socket
)

// classifyStdin reports what f carries. /dev/null counts as empty, so a script or harness that
// gives coop no input keeps the plain runtime argv instead of attaching a stream nobody writes.
func classifyStdin(f *os.File) stdinKind {
	if ui.IsTerminal(f) {
		return stdinTerminal
	}
	info, err := f.Stat()
	if err != nil {
		return stdinEmpty
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return stdinEmpty
	}
	return stdinInput
}

// extraMount is a generated host file mounted read-only at a box path.
type extraMount struct{ host, box string }

// instructionFile is the agent's native global instruction filename — where coop
// mounts the shared INSTRUCTIONS.md or the lead's augmented instructions — or ""
// for an unknown agent. Owned by each adapter.
func instructionFile(name string) string {
	if ag, ok := agents.Get(name); ok {
		return ag.InstructionFile()
	}
	return ""
}

type compositionArtifactOps struct {
	// parent is the directory generated artifacts are created in. A filtered run points it at the
	// execution's private artifact directory. An ordinary run replaces empty with one owner-private
	// per-run directory before producing anything a box could use.
	parent string
	// runDir is that per-run directory when this run made it, where the launch records the daemon
	// its box starts on for the daily sweep (recordRunDaemon).
	runDir            string
	writeFile         func(parent, content string) (string, error)
	chmod             func(string, os.FileMode) error
	assembleAgentsDir func(parent string, files []genFile) (string, error)
	gitHookDir        func(parent string) (string, error)
	prepareFiltered   func(context.Context, *config.Config, runtime.Runtime, RunSpec, *CapturedEgress, string, *networkSmokeLaunch, *launchSections) (*filteredExecution, error)
}

const coopIgnoreSnapshotLimit = 1 << 20

// snapshotPolicyMounts freezes ignore rules and worktree pointers into the run-private artifact
// directory. Mounting the live descendant directly both races repository mutation and violates an
// anchored project's rule that no independently mounted descendant may reach the box.
func snapshotPolicyMounts(repo string, mounts []Mount, artifacts compositionArtifactOps) ([]string, error) {
	hasPolicy := false
	for _, mount := range mounts {
		if mount.Kind == Policy {
			hasPolicy = true
			break
		}
	}
	if !hasPolicy {
		return nil, nil
	}
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, fmt.Errorf("open repository policy sources: %w", err)
	}
	defer sources.Close()
	var snapshots []string
	for i := range mounts {
		if mounts[i].Kind != Policy {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(repo), filepath.Clean(mounts[i].Source))
		if err != nil || !filepath.IsLocal(rel) {
			return snapshots, fmt.Errorf("snapshot %s: policy source is outside the repository", CoopIgnoreFile)
		}
		data, executable, err := sources.policySnapshot(rel)
		if err != nil {
			return snapshots, fmt.Errorf("snapshot %s: %w", rel, err)
		}
		if mounts[i].Sum != "" && composeDigest(data) != mounts[i].Sum {
			return snapshots, fmt.Errorf("%s changed while the box was starting, so it is hidden again. Start the box again", rel)
		}
		path, err := artifacts.writeFile(artifacts.parent, string(data))
		if err != nil {
			return snapshots, fmt.Errorf("snapshot %s: %w", rel, err)
		}
		snapshots = append(snapshots, path)
		if executable {
			if err := artifacts.chmod(path, 0700); err != nil {
				return snapshots, err
			}
		}
		mounts[i].Source = path
	}
	return snapshots, nil
}

// composedCopyDir allocates a writable copy directory the box will mount. Every generated mount lands
// in compositionArtifactOps.parent, the run's private artifact directory: a filtered run's is its
// execution's, where the launch proves each mount is an owned descendant and exact-owned cleanup
// reaches it. An empty parent is refused (privateTempDirUnder), never read as TMPDIR: a filtered box
// refuses a mount from there, and no sweep removes a copy a test lost there.
func composedCopyDir(repo, artifactParent, pattern string, exposedRoots ...string) (string, error) {
	// The artifact parent is already proven outside every mount when it is prepared; the same check
	// runs here anyway, so a future caller cannot hand this an exposed parent.
	return privateTempDirUnder(artifactParent, repo, pattern, exposedRoots...)
}

func defaultCompositionArtifactOps() compositionArtifactOps {
	return compositionArtifactOps{
		writeFile: writeTempFile, chmod: os.Chmod, assembleAgentsDir: assembleAgentsDir,
		gitHookDir: gitHookDir, prepareFiltered: prepareFilteredExecution,
	}
}

func prepareCompositionArtifactParent(artifacts *compositionArtifactOps, cfg *config.Config, spec RunSpec) (func(), error) {
	if artifacts.parent != "" {
		return func() {}, nil
	}
	base, err := config.PrivateRunfiles(cfg)
	if err != nil {
		return nil, fmt.Errorf("prepare private run artifact root: %w", err)
	}
	exposed := compositionArtifactExposureRoots(cfg, spec)
	dir, err := privateTempDirUnder(base, spec.Repo, "coop-run-", exposed...)
	if err != nil {
		return nil, fmt.Errorf("create private run artifact directory: %w", err)
	}
	// Named before anything is written there, so a run killed during setup leaves a folder the
	// daily sweep can attribute to a process it can prove gone.
	recordRunOwner(dir, supervisorLabelValue(supervisorScope(spec), os.Getpid()))
	artifacts.parent, artifacts.runDir = dir, dir
	return func() { _ = removeRunFolder(dir) }, nil
}

// compositionArtifactExposureRoots is what a box can actually reach through ordinary generated
// mounts. The stable runfiles parent deliberately lives below BoxHome; ConfigDir and BoxHome are
// protected control-plane ancestors, not broad mounts, so treating them as exposed would reject
// every private artifact. Exact credential homes and other mounted writables remain exposure roots.
func compositionArtifactExposureRoots(cfg *config.Config, spec RunSpec) []string {
	roots := []string{projectPolicyRepo(spec)}
	for _, companion := range spec.CompanionRepositories {
		roots = append(roots, companion.HostPath)
	}
	if cfg == nil || cfg.ConfigDir == "" {
		return roots
	}
	for _, root := range ConfigExposureRoots(cfg) {
		if root != cfg.ConfigDir && root != cfg.BoxHome && root != cfg.RunfilesHome() {
			roots = append(roots, root)
		}
	}
	for _, m := range mountedWritables(cfg, spec) {
		roots = append(roots, m.Host)
	}
	return roots
}

// preflightCompositionArtifactExposure runs before any generated env, MCP, instruction, broker or
// policy file is written. A prior long-lived box may still see a broad operator bind (for example
// TMPDIR itself); final launch validation would reject that bind, but doing so after secrets were
// staged lets the older box read them in the meantime.
func preflightCompositionArtifactExposure(cfg *config.Config, rt runtime.Runtime, spec RunSpec, artifactParent string) error {
	options := append([]string(nil), cfg.ExtraRunArgs...)
	options = append(options, spec.ExtraArgs...)
	private := []string{artifactParent}
	if rt.AppleReady() {
		root, err := appleCacheRoot(cfg, options)
		if err != nil {
			return err
		}
		private = append(private, root)
	}
	if err := validateAuthorityMounts(spec.Ctx, spec, options, "", rt.ExistingNamedVolumeExposure,
		authorityMountAllowlist{privateRoots: private}); err != nil {
		return fmt.Errorf("protect private run artifacts before generating credentials: %w", err)
	}
	return nil
}

// ctxStep is the step-boundary Ctx check threaded between runWithCompositionArtifacts' discrete
// setup phases (filesystem projection, sibling services, network inspection, argument assembly —
// see the OnRuntimeLaunch boundary these same names describe). A canceled Ctx aborts HERE, at the
// next boundary, naming the phase it would have started. A step that runs Compose stops early on its
// own; a `network inspect` runs without a context, so it finishes first. A nil Ctx or a live,
// uncanceled one always returns nil: zero behavior change unless a caller both sets Ctx AND cancels it.
func ctxStep(ctx context.Context, step string) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return setupCanceled{step: step, cause: err}
	}
	return nil
}

// LaunchRefused is a launch that stopped before the runtime was asked to start the box: a host
// check refused it or its setup failed, so no agent ran. A retry repeats the same host setup with
// nothing changed in between, so a caller that retries attempts (the loop) stops at the first one
// and shows the cause instead. A canceled setup is never one, and neither is a container runtime
// that did not answer, nor services that did not start: those keep their own errors.
type LaunchRefused struct{ Err error }

func (e *LaunchRefused) Error() string { return e.Err.Error() }
func (e *LaunchRefused) Unwrap() error { return e.Err }

// ServicesNotStarted is a launch whose project services did not start: compose up failed, often
// on a health check a loaded host misses. Like a daemon that did not answer, the next attempt may
// start them, so it is not a LaunchRefused and a caller that retries attempts retries it. Failed
// names the services that exited or turned unhealthy, with their last output, when coop could read
// them before cleanup.
type ServicesNotStarted struct {
	Err    error
	Failed []runtime.FailedService
}

// failedServiceTail is how many of a failed service's last output lines coop up shows.
const failedServiceTail = 20

func (e *ServicesNotStarted) Error() string { return e.Err.Error() }
func (e *ServicesNotStarted) Unwrap() error { return e.Err }

// setupCanceled is ctxStep's refusal: the phase it would have started, and why it did not.
type setupCanceled struct {
	step  string
	cause error
}

func (e setupCanceled) Error() string {
	return "box setup canceled before " + e.step + ": " + e.cause.Error()
}
func (e setupCanceled) Unwrap() error { return e.cause }

// Run assembles and executes one container run, shadowing secrets and wiring up
// agent homes + MCP. It returns the container's exit code (with a nil error when
// the container merely exited non-zero). An error from before the runtime launch
// boundary (OnRuntimeLaunch) is a *LaunchRefused, except a cancellation, a
// runtime.ErrDaemonUnavailable or a *ServicesNotStarted: a daemon that did not
// answer, or services that did not start, may do so on the next attempt, so a
// caller keeps retrying them.
func Run(cfg *config.Config, rt runtime.Runtime, spec RunSpec) (int, error) {
	var launched atomic.Bool
	onLaunch := spec.OnRuntimeLaunch
	spec.OnRuntimeLaunch = func() {
		launched.Store(true)
		if onLaunch != nil {
			onLaunch()
		}
	}
	code, err := runChecked(cfg, rt, spec)
	if err != nil && !launched.Load() && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, runtime.ErrDaemonUnavailable) && !errors.As(err, new(*ServicesNotStarted)) {
		err = &LaunchRefused{Err: err}
	}
	return code, err
}

func runChecked(cfg *config.Config, rt runtime.Runtime, spec RunSpec) (int, error) {
	if !boxAgentIdentity().valid() {
		return -1, fmt.Errorf("this Linux user ID cannot run co:op boxes: the box user must be non-root and distinct from the gateway user 65532")
	}
	if err := CheckArguments(spec.Cmd); err != nil {
		return -1, err
	}
	// The one rail on GradeSnapshot: it disables secret shadowing, so it must never be combined with
	// a box that carries model credentials. Enforced here, at the single public entry point, rather
	// than trusted to every caller.
	if spec.GradeSnapshot && spec.Homes {
		return -1, fmt.Errorf("a grading box must not carry agent credentials; refusing to mount an unshadowed tree beside them")
	}
	rememberSessionSupervisor(&spec)
	return runWithCompositionArtifacts(cfg, rt, spec, defaultCompositionArtifactOps())
}

// runWithNetworkSmoke is the private preflight entry point. The setup workflow
// drives the ordinary launch engine with a smoke permit; nothing outside this
// package can construct one, and RunSpec exposes no bypass.
func runWithNetworkSmoke(cfg *config.Config, rt runtime.Runtime, spec RunSpec, artifacts compositionArtifactOps, smoke *networkSmokeLaunch) (int, error) {
	spec.networkSmoke = smoke
	return runWithCompositionArtifacts(cfg, rt, spec, artifacts)
}

// runWithCompositionArtifacts keeps failure injection local to composition tests. Declared
// orchestration files are part of the requested program, so any assembly error must surface before
// the box and provider start.
func runWithCompositionArtifacts(cfg *config.Config, rt runtime.Runtime, spec RunSpec, artifacts compositionArtifactOps) (exitCode int, result error) {
	spec.allowCaseExposed = cfg.AllowCaseExposedSecrets
	// Checked before any host work, not just between later phases: an already-canceled Ctx (the
	// loop's second Ctrl-C landing between iterations) must never begin projecting a box it would
	// only have to tear down.
	if err := ctxStep(spec.Ctx, "filesystem projection"); err != nil {
		return -1, err
	}
	if err := admitIsolatedOptions(cfg, spec, rt.IsApple()); err != nil {
		return -1, err
	}
	if id := spec.ExpectedImageID; id != "" {
		if !strings.HasPrefix(id, "sha256:") || len(id) != 71 || strings.Trim(id[7:], "0123456789abcdef") != "" {
			return -1, errors.New("expected image must be an immutable image ID (sha256 and 64 lowercase hex digits)")
		}
		if spec.CapturedEgress == nil && spec.Image != id {
			return -1, errors.New("the workload image no longer matches the image selected for this run")
		}
	}
	// Every launcher checks its leads before it starts; a box whose lead cannot host a native role
	// still refuses rather than run that role as something else.
	if spec.Preset != nil {
		if err := spec.Preset.CheckLeads(spec.ConsultLead); err != nil {
			return -1, err
		}
		selected, err := helperConfig(cfg, spec)
		if err != nil {
			return -1, err
		}
		cfg = selected
	}
	if !spec.Homes {
		if spec.Preset != nil {
			return -1, ui.CommandFailed(fmt.Sprintf("Preset %q needs agent homes", spec.Preset.Name),
				"Its instructions, wrappers and roles mount in the agents' homes, and COOP_HOMES=0 keeps them out.", homesFix)
		}
		if len(spec.Peers) > 0 {
			return -1, ui.CommandFailed("Peers need agent homes",
				"A peer's instructions, wrapper and sign-in mount in the agents' homes, and COOP_HOMES=0 keeps them out.", homesFix)
		}
		if spec.ConsultLead != "" { // a fork's agent leads without peers
			title := spec.ConsultLead
			if ag, ok := agents.Get(title); ok {
				title = ag.DisplayName()
			}
			return -1, ui.CommandFailed(title+" needs its home for this run",
				"Its consult instructions and wrapper mount in its home, and COOP_HOMES=0 keeps it out.", homesFix)
		}
	}
	if spec.Login {
		if !spec.Homes || !agents.Valid(spec.Agent) {
			return -1, errors.New("sign-in requires the selected provider's writable credential home")
		}
		spec.Preset, spec.Peers, spec.ConsultLead = nil, nil, ""
		spec.TaskTools, spec.AssignedTask, spec.CompanionRepositories = nil, "", nil
		spec.AgentCommand, spec.ShareACPSessions = false, false
		spec.Workdir = "/tmp" // native login must not load project config or warn about running in HOME
	}
	if (spec.ForkName == "") != (spec.ForkOwner == "") {
		return -1, errors.New("fork box requires both name and scoped owner")
	}
	if spec.ForkGeneration != "" && spec.ForkName == "" {
		return -1, errors.New("fork generation requires a fork name")
	}
	if spec.ForkWorker && spec.ForkGeneration == "" {
		return -1, errors.New("detached fork worker label requires a fork generation")
	}
	if spec.networkSmoke != nil && spec.CapturedEgress == nil {
		return -1, errors.New("network preflight requires a filtered capture")
	}
	if spec.ControllerJob && !spec.FormatCorrection && !spec.HandshakeOnly {
		if spec.ControllerRuntime == nil {
			var err error
			spec.ControllerRuntime, err = ControllerRuntimeFromEnvironment()
			if err != nil {
				return -1, err
			}
		}
		if spec.ControllerRuntime != nil {
			var err error
			spec.Image, err = prepareControllerImage(cfg, rt, spec.ControllerRuntime, spec.Stderr)
			if err != nil {
				return -1, err
			}
		}
	} else if spec.ControllerRuntime != nil {
		return -1, errors.New("project runtime requires a controller job")
	}
	// Before the first container of the run (services, task channel, broker, box), so a coop killed
	// from here on takes them with it.
	spec.lifeline = startLifeline(rt, spec)
	defer spec.lifeline.stop()
	policyRepo := projectPolicyRepo(spec)
	var p *project.Project
	var err error
	var usesEnv UsesEnvironment
	if spec.ControllerJob {
		p = &project.Project{}
		if spec.Review && !spec.FormatCorrection {
			// A controller review runs the candidate's own gate, so it also gets the review stack the
			// candidate declares, and nothing else from its project file. The stack's Compose file is
			// validated before anything starts, as any agent-written one is (ValidateComposeFile).
			if p.Review, err = project.LoadReview(spec.Repo); err != nil {
				return -1, fmt.Errorf("read the candidate's review stack: %w", err)
			}
		}
		local := *cfg
		local.AutoUp = false
		cfg = &local
		spec.Network, spec.Serve, spec.Cache = false, false, false
	} else if spec.HandshakeOnly {
		// Nothing here comes from the project's file: no agent turn runs to need it, an agent can edit
		// it, and this box has to start when the file no longer parses, to say so.
		p = &project.Project{}
		local := *cfg
		local.AutoUp = false
		cfg = &local
	} else {
		p, err = project.Load(policyRepo)
		if err != nil {
			return -1, err
		}
		noticeIgnoredProjectPids(cfg, p, spec)
		cfg = applyProjectPolicy(cfg, p, &spec)
		if spec.CapturedEgress == nil || rt.IsApple() {
			cfg = fitProjectLimits(cfg, p.Box, spec, rt.Capacity)
		}
		// A box admitted to reach nothing reaches no other project's dev server either.
		if !spec.CapturedEgress.reachesNothing() {
			usesCtx := spec.Ctx
			if usesCtx == nil {
				usesCtx = context.Background()
			}
			usesEnv = ResolveUsesEnvironment(usesCtx, policyRepo, p, spec.ActivityKind)
			spec.usesEnv = usesEnv
		}
	}
	// MCP assembly may replace cfg with a generated snapshot later. Mount authority still protects
	// the operator's original config and MCP source, not merely that disposable copy.
	authorityConfig := cfg
	projectEnv := p.Box.Env
	if spec.ControllerRuntime != nil {
		projectEnv = spec.ControllerRuntime.Runtime.Environment
	}
	spec.projectEnv = projectEnv
	composeFile := spec.sessionCompose(ComposeFileAt(spec.Repo, p.ComposeRel()))
	if spec.ControllerJob || spec.HandshakeOnly {
		composeFile = ""
	}
	var grantedCompose []byte
	if grant := spec.ControllerRuntime; grant != nil && !spec.HandshakeOnly && !spec.FormatCorrection && !(spec.Review && p.Review.Compose != "") {
		if name := grant.Runtime.Compose; name != "" {
			grantedCompose, err = readRepositoryRegularFileNoFollow(grant.Repository, name, maxComposeFileBytes)
			if err != nil {
				return -1, fmt.Errorf("read required project Compose file: %w", err)
			}
			if len(grantedCompose) == 0 {
				return -1, errors.New("required project Compose file is empty")
			}
			// Compose resolves binds in the job workspace. Only the definition comes from the grant.
			composeFile = filepath.Join(spec.Repo, name)
		}
	}
	serviceOwner := runServiceOwner(spec)
	// A box that runs the project's checks serves nothing and checks a copy of the work, so it
	// neither publishes serve.ports nor reaches a dev server running from the project's checkout.
	if spec.ActivityKind != forkspace.ExecutionGate && spec.ActivityKind != forkspace.ExecutionReview {
		spec.servePorts = p.Serve.Ports
	}
	if spec.Login {
		// Apply after project policy so a project's network toggle cannot turn services back on.
		spec.Network, spec.Serve = false, false
		projectEnv, composeFile, spec.servePorts = nil, "", nil
	}
	spec = spec.forHandshake()
	if spec.CapturedEgress.reachesNothing() {
		// After project policy, so box.network cannot join the services network or start services.
		spec.Network, spec.Serve, spec.servePorts, composeFile = false, false, nil, ""
	}
	if spec.FormatCorrection {
		if !spec.AgentCommand || !spec.Batch || !spec.RepoReadOnly {
			return -1, errors.New("review format correction requires a read-only batch agent command")
		}
		spec.Preset, spec.Peers, spec.ConsultLead = nil, nil, ""
		spec.TaskTools, spec.AssignedTask, spec.CompanionRepositories = nil, "", nil
		projectEnv, composeFile, spec.servePorts = nil, "", nil
		spec.projectEnv = nil
		spec.Network, spec.Serve, spec.Cache = false, false, false
		spec.LoopPresentation, spec.Quiet = false, true
	}
	if spec.besideDevServer(p.Serve) {
		if spec.ServeBinds, err = privateServeBinds(spec.serveWorkspace(), spec.servePorts); err != nil {
			return -1, err
		}
		spec.serveBeside = true
	}
	// Apply project policy before this last fail-closed check. Callers normally
	// admit first (which marks the resolved mode explicit), but a missed caller
	// must not turn a project's filtered request into an ordinary offline box.
	if cfg.Egress == "filtered" && spec.CapturedEgress == nil {
		return -1, errors.New("filtered networking requires host policy capture before box launch")
	}
	noticeUnappliedLimits(cfg, rt, spec)
	noticeKeptNoNewPrivileges(cfg, spec)
	workdir := resolveWorkdir(spec, cfg)
	if spec.Homes {
		if !spec.Login { // sign-in runs no model, so no effort can stand in its way
			if err := checkEfforts(cfg, spec); err != nil {
				return -1, err
			}
		}
		homes := map[string]string{}
		for _, name := range credentialScope(cfg, spec) {
			var home string
			if spec.Login {
				// The credential CLI supplies its private sign-in staging config.
				home = cfg.AgentDir(name)
				if err := config.EnsurePrivateDir(home); err != nil {
					return -1, err
				}
			} else {
				homeCtx := spec.Ctx
				if homeCtx == nil {
					homeCtx = context.Background()
				}
				home, err = PrepareNativeHome(homeCtx, cfg, name, cfg.ActiveProfile(name), spec.executionWorkspace(),
					spec.ShareACPSessions && name == runPrimary(spec))
				if err != nil {
					return -1, err
				}
			}
			homes[name] = home
		}
		cfg = cfg.WithNativeHomes(homes)
		authorityConfig = authorityConfig.WithNativeHomes(homes)
	}
	nativeCtx := spec.Ctx
	if nativeCtx == nil {
		nativeCtx = context.Background()
	}
	spec.native, err = planNativeRun(nativeCtx, cfg, rt, spec)
	if err != nil {
		return -1, err
	}
	if spec.native, spec.missingSecrets, err = attachProjectSecrets(cfg, spec, p, policyRepo); err != nil {
		return -1, err
	}
	if spec.ssh, err = attachProjectSSH(cfg, rt, spec, p, policyRepo); err != nil {
		return -1, err
	}
	if spec.Review && !spec.FormatCorrection {
		if p.Review.Compose != "" {
			composeFile = ComposeFileAt(spec.Repo, p.Review.Compose)
			if spec.ControllerJob && composeFile == "" {
				return -1, errors.New("required review Compose file is missing or empty")
			}
		}
		review := []string{"-e", "COOP_REVIEW=1"}
		keys := make([]string, 0, len(p.Review.Env))
		for key := range p.Review.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			// Explicit -e arguments follow --env-file, so trusted review policy cannot be
			// weakened by an operator's ordinary agent environment.
			review = append(review, "-e", key+"="+p.Review.Env[key])
		}
		if spec.ControllerJob {
			// The job's environment, already in ExtraArgs, is the controller's: it comes after the
			// candidate's, so Docker keeps the job's value wherever both name a variable.
			spec.ExtraArgs = append(review, spec.ExtraArgs...)
		} else {
			spec.ExtraArgs = append(spec.ExtraArgs, review...)
		}
	}
	if spec.ControllerRuntime != nil && composeFile != "" && (cfg.Egress != "open" || !rt.SupportsCompose()) {
		return -1, errors.New("required project services need an open Compose-capable runtime")
	}
	if spec.hiddenMCPTokens, err = hiddenMCPTokens(cfg, spec, policyRepo); err != nil {
		return -1, fmt.Errorf("keep other projects' MCP tokens out: %w", err)
	}
	var mcpSnapshot []byte
	if spec.Homes && !spec.Login && !spec.FormatCorrection {
		mcpSource := cfg.MCPFile
		if cfg.MCPFile != "" {
			var err error
			mcpSource, err = loadedMCPSource(cfg, spec)
			if err != nil {
				return -1, err
			}
		}
		var err error
		mcpSnapshot, _, err = mcp.ReadValidatedSnapshot(mcpSource)
		if err != nil {
			return -1, fmt.Errorf("mcp.json: %w", err)
		}
		if mcpSnapshot, err = mcpForProject(cfg, spec, policyRepo, mcpSnapshot); err != nil {
			return -1, fmt.Errorf("choose the project's MCP servers: %w", err)
		}
	}
	launchSettings := make(map[string]personalSnapshot)
	if spec.Homes && !spec.Login {
		for _, name := range credentialScope(cfg, spec) {
			provider, _ := agents.Get(name)
			if settings, ok := provider.(agents.ReviewedSettings); ok {
				cfg, launchSettings[name], err = selectNativeSettings(cfg, spec, name, settings, len(mcpSnapshot) > 0)
				if err != nil {
					return -1, fmt.Errorf("assemble MCP config for %s: %w", name, err)
				}
			}
		}
	}
	if spec.Homes && !spec.Login && !spec.FormatCorrection {
		// Merged before every projection, so each agent gets them.
		if mcpSnapshot, spec.projectMCPNames, err = projectMCPForRun(cfg, spec, policyRepo, p, mcpSnapshot); err != nil {
			return -1, fmt.Errorf("mcp: in %s: %w", project.File, err)
		}
	}
	if spec.TaskTools != nil {
		volume := NewTaskChannelVolume()
		if spec.TaskChannelVolume != "" {
			if !ValidTaskChannelVolume(spec.TaskChannelVolume) {
				return -1, fmt.Errorf("task channel: %q is not a task-channel volume name", spec.TaskChannelVolume)
			}
			volume = spec.TaskChannelVolume
		}
		spec.taskVolume = volume
		if spec.Homes {
			// Bound before the snapshot artifact is written below, so every provider projection —
			// claude's --mcp-config, codex TOML, agy's mcp_config.json, ACP — carries the server unchanged.
			mcpSnapshot, err = mcp.BindTaskTools(mcpSnapshot, taskchannel.BoxSocketPath)
			if err != nil {
				return -1, fmt.Errorf("task channel: %w", err)
			}
		}
	}
	mcpPresent := len(mcpSnapshot) > 0
	spec.mcpSnapshot = mcpSnapshot
	// Before secret protection reads the checkout, which then holds any private folder Coop made.
	var shares *sessionShares
	editorRepo := spec.Repo
	editorDraft := spec.gateCheckout != nil && spec.gateCheckout.draft != nil && spec.gateCheckout.draft.borrowed
	if editorDraft {
		editorRepo = spec.executionWorkspace()
	}
	if spec.ExpectedShares != "" {
		// Bind the supervisor's original approval identity to the actual
		// covers in this child. Companion snapshots must never satisfy it.
		shares = newSessionShares(editorRepo)
		if shares != nil {
			shares.source = spec.Repo
		}
	}
	privateMounts, err := privateFolderMounts(spec, p.Box.Private, workdir)
	if err != nil {
		return -1, err
	}
	var mounts []Mount
	var caseExposed []string
	switch {
	case spec.Login:
		// no repo mounts at all
	case spec.GradeSnapshot:
		// Grading an eval snapshot: bind the tree as it actually is. Secret shadowing exists to keep
		// a MODEL from seeing a credential someone left in a repo; a grader is trusted code that has
		// to see exactly what the candidate produced, and a decoy here would silently fail any case
		// whose answer is a file named like a secret (.env, a key, a cert). The rail below keeps this
		// from ever being a way to expose a real repository to something that can talk to a model.
		mounts = []Mount{{Kind: Bind, Source: spec.Repo, Target: workdir}}
	default:
		// Kernel admission inventories and remembers these roots itself. Build
		// the spelling-mount plan only if that backend cannot protect this run.
		mounts = []Mount{{Kind: Bind, Source: spec.Repo, Target: workdir}}
	}
	if spec.FormatCorrection {
		mounts = []Mount{{Kind: DirDecoy, Target: workdir, RO: true}}
	} else if spec.RepoReadOnly && len(mounts) > 0 {
		mounts[0].RO = true // ComputeMounts guarantees the primary repo bind is first
	}
	if !spec.Login && !spec.RepoReadOnly && !spec.GradeSnapshot && !spec.FormatCorrection {
		// The same box can move refs and leave a rebase behind in the project's .git, which stays
		// writable so commits are shared live. Recorded here and compared once the box is gone; a
		// repository Git cannot read gets no report, and the launch goes on.
		if !spec.GitChangesByCaller && !(spec.Batch && spec.Quiet) {
			if before, _ := forkspace.CaptureGitFacts(spec.Repo); before != nil {
				defer func() { NoteGitChanges("", before.Changes()) }()
			}
		}
		// Before the launch reads the project, so its rules and the box's copy cover the folder.
		if err := makeHuskyHooksFolder(spec.Repo); err != nil {
			ui.Warning("Could not prepare a private Husky folder", ui.SafeInline(err.Error()), "")
		}
	}
	companionMounts, companionEnvironment, err := companionRepositoryMounts(
		spec.CompanionRepositories,
	)
	if err != nil {
		return -1, err
	}
	mounts = append(mounts, companionMounts...)
	if len(companionEnvironment) > 0 {
		data, err := json.Marshal(companionEnvironment)
		if err != nil {
			return -1, fmt.Errorf("encode companion repository environment: %w", err)
		}
		spec.ExtraArgs = append(
			spec.ExtraArgs,
			"-e", "COOP_COMPANION_REPOSITORIES_JSON="+string(data),
		)
	}
	// Interactive launches and loop attempts are narrated in sections (launch_sections.go); other
	// embeddings keep their one-line log. A filtered run launches the qualified client image, not this
	// repo's — so a stale-image nudge would point at a rebuild that changes nothing about it.
	sections := newLaunchSections(spec)
	var nudges []string
	if !spec.Batch && !spec.Quiet && spec.CapturedEgress == nil {
		nudges = StalenessNudges(cfg, spec.Repo, spec.Image)
	}
	sections.box(nudges)
	sections.coopignoreComments(shadowpath.RepoCommentedEntries(spec.Repo), spec.Quiet)
	// The sibling-services compose file is NOT shadowed: an in-box agent may author it, but coop
	// validates it host-side before auto-running it (ValidateComposeFile), so
	// it can only ever declare a repo-scoped, loopback-only container — never host root.
	if !sections.on {
		for _, nudge := range nudges {
			ui.Note("%s", nudge)
		}
	}

	// Registered before a filtered run's exact-owned cleanup so it runs AFTER it: the channel's
	// volume can only go once the box that mounted it is gone, and a filtered workload is removed
	// by that cleanup, not by --rm.
	var channel *helperChannel
	defer func() {
		if channel != nil {
			if err := channel.close(); err != nil {
				ui.Warning("co:op could not close the box channel", err.Error(), "")
			}
		}
	}()
	// The SSH channel the same way: its helper and volume go once the box is gone, then its log
	// closes, after the last decision the proxy could record.
	var sshChannel *helperChannel
	var sshLog *sshagent.RunLog
	defer func() {
		if sshChannel != nil {
			if err := sshChannel.close(); err != nil {
				ui.Warning("co:op could not remove the box's SSH agent socket", err.Error(), "")
			}
		}
		if sshLog != nil {
			_ = sshLog.Close()
		}
	}()

	var filtered *filteredExecution
	filteredTornDown := false
	var execution forkspace.ExecutionRecord
	var interrupt *hostInterrupt // the host signal that cancelled this run, if one did
	// A failure from here to the main process is rendered once, under the section in progress,
	// after every cleanup below has said its piece — so the reason names all of it — and comes
	// back marked reported. A failure AFTER the main process started is the run's own; only a
	// cancellation the stop line already explained is marked, and only when teardown added
	// nothing a person still has to read.
	started := false
	var teardownErr error
	// The truthful teardown reason, taken where the main process returns and printed by the
	// filtered cleanup or the filesystem retirement below — "has stopped" is a claim about the box,
	// so it waits until the removal that backs it is confirmed. Empty while the box runs, and for
	// one that never started.
	stopped := ""
	defer func() {
		exitCode, result = sections.ended(started, interrupt, teardownErr, exitCode, result)
	}()
	if rt.IsApple() && !rt.AppleReady() && (spec.CapturedEgress != nil || spec.native != nil || spec.TaskTools != nil) {
		if err := rt.AppleUnsupported(); err != nil {
			return -1, err
		}
		return -1, errors.New("start Apple Container 1.7.1 or newer in the 1.x series for protected workloads")
	}
	var appleNetwork *egress.Snapshot
	if rt.IsApple() && spec.CapturedEgress != nil {
		appleNetwork, err = applePolicy(cfg, spec.CapturedEgress, spec)
		if err != nil {
			return -1, err
		}
		cfg = cfg.Clone()
		cfg.SetEgress("filtered")
		spec.ExtraArgs, err = appleExtraArgs(cfg.ExtraRunArgs, spec.ExtraArgs)
		cfg.ExtraRunArgs = nil
		if err != nil {
			return -1, err
		}
		if err = checkBindSources(spec.ExtraArgs, ""); err != nil {
			return -1, err
		}
		if spec.native == nil {
			for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
				spec.ExtraArgs = append(spec.ExtraArgs, "-e", k+"=http://"+networkgateway.NativeProxyAddress)
			}
		}
	} else if spec.CapturedEgress != nil {
		// COOP_RUN_ARGS and this run's own extra arguments are reduced to bind
		// mounts, environment assignments, labels and a layer size, checked by the filtered
		// exposure rules as every other bind. Everything else is refused: an
		// unqualified runtime argument can undo the boundary the capture was
		// frozen for.
		extra, argErr := filteredExtraArgs(cfg.ExtraRunArgs, spec.ExtraArgs)
		if argErr != nil {
			return -1, argErr
		}
		spec.ExtraArgs = extra
		if spec.Ctx == nil {
			// A filtered box is torn down by THIS process, so an interrupt has to arrive
			// as a cancellation the cleanup below can act on — and teardown names the
			// signal it was (hostInterrupt).
			var stopInterrupt func()
			spec.Ctx, interrupt, stopInterrupt = listenForInterrupt(context.Background())
			// Deferred before the teardown below, so it runs after it: a signal during teardown is
			// still caught once, and the next one after this run takes its default action again.
			defer stopInterrupt()
		}
		filtered, err = artifacts.prepareFiltered(spec.Ctx, cfg, rt, spec, spec.CapturedEgress, composeFile, spec.networkSmoke, sections)
		if filtered != nil {
			// One implementation, called from every path that starts a filtered launch — see
			// filteredExecution.teardown for why it must not be copied into a second launcher.
			defer func() {
				if !filteredTornDown {
					filteredTornDown = true
					result, teardownErr = filtered.teardown(spec, sections, execution, exitCode, result, stopped)
				}
			}()
		}
		if err != nil {
			return -1, err
		}
		// The workload runs the qualified client image, never a repo image.
		spec.Image = filtered.image
		artifacts.parent = filtered.runfiles
		if err := filtered.prepareCredentialBroker(artifacts); err != nil {
			return -1, err
		}
		if err := filtered.broker.startUsage(spec, filtered.record.ID, filtered.runfiles); err != nil {
			return -1, err
		}
		defer filtered.broker.closeUsage() // a run whose cleanup did not reach the guard's last counts
	}
	if spec.Ctx != nil {
		nativeCtx = spec.Ctx
	}
	cleanupArtifacts, err := prepareCompositionArtifactParent(&artifacts, cfg, spec)
	if err != nil {
		return -1, err
	}
	retainArtifacts := false
	defer func() {
		if spec.gateCheckout != nil && (retainArtifacts || teardownErr != nil) {
			spec.gateCheckout.retain = true
		}
		if !retainArtifacts {
			cleanupArtifacts()
		}
	}()
	if err := preflightCompositionArtifactExposure(cfg, rt, spec, artifacts.parent); err != nil {
		return -1, err
	}
	if rt.AppleReady() && spec.native != nil && spec.native.source != nil {
		spec.native.appleRelay = newAppleListener(nativeCtx)
		defer spec.native.appleRelay.Close()
	}
	if err := spec.native.prepare(nativeCtx, artifacts.parent); err != nil {
		return -1, err
	}
	// An account on this computer's own inference server gets its relay now, before the trusted hop
	// that mounts the relay's socket starts. This defer runs after the ones registered below, so
	// the relay and its volume go once that hop is gone.
	var localInference func() error
	defer func() {
		if localInference != nil {
			if err := localInference(); err != nil {
				ui.Warning("co:op could not remove the box's local inference relay", err.Error(), "")
			}
		}
	}()
	if _, local := spec.native.localBackend(); local {
		image := ""
		if filtered != nil {
			image = filtered.record.GatewayImage
		} else if !rt.AppleReady() {
			if image, err = ensureOpenBrokerImage(nativeCtx, cfg, rt, sections.brokerImage); err != nil {
				return -1, err
			}
		}
		localInference, err = spec.native.startLocalInference(nativeCtx, rt, image, spec.RunID, supervisorLabelValue(supervisorScope(spec), os.Getpid()))
		if err != nil {
			return -1, err
		}
	}
	var filesystemBinding *runtime.Docker
	if filtered != nil {
		filesystemBinding, _ = filtered.docker.(*runtime.Docker)
		if filesystemBinding != nil {
			cfg = fitProjectLimits(cfg, p.Box, spec, filesystemBinding.Capacity)
		}
	}
	// A filesystem-protected box is torn down by THIS process too: its owner container, which the
	// admission below starts, goes only when it is retired, by finish or by the deferred close
	// below. So a host signal has to arrive as a cancellation here as well (hostInterrupt), or it
	// kills coop where it stands and the owner keeps running. Deferred before that close, so it
	// runs after it: the signals keep waking this process until the owner is gone. A launch that
	// turns out to start a plain --rm box has no owner to retire, and gets the signals' default
	// action back before it starts.
	var stopFilesystemInterrupt func()
	if spec.Ctx == nil && filtered == nil {
		nativeCtx, interrupt, stopFilesystemInterrupt = listenForInterrupt(context.Background())
		defer stopFilesystemInterrupt()
	}
	// Resolve legacy shared objects before filesystem admission pins inodes.
	if !spec.Login && !spec.RepoReadOnly && !spec.GradeSnapshot {
		if err := forkspace.PrepareForkObjects(spec.Repo); err != nil {
			return -1, err
		}
	}
	var admission *filesystemAdmission
	// If retirement is uncertain, leave the Git folder for the next
	// launch to reconcile after checking the runtime's mounts.
	var settings *gitSettings
	defer func() {
		if settings != nil {
			settings.lock.Close()
		}
	}()
	var personalSaves []func() error
	finishPersonal := func() error {
		var err error
		for _, save := range personalSaves {
			err = errors.Join(err, save())
		}
		personalSaves = nil
		return err
	}
	filesystemClosed := false
	// Register before the join: together also waits for peers before rethrowing
	// a panic, and a successful admission still needs cleanup on that path.
	defer func() {
		if filtered != nil {
			// Retire before composition artifacts, after native credential revocation.
			// The local admission also survives a panic before normal assignment.
			filtered.filesystem = admission
			filtered.finishPersonal = finishPersonal
			filteredTornDown = true
			result, teardownErr = filtered.teardown(spec, sections, execution, exitCode, result, stopped)
		} else if admission != nil && !filesystemClosed {
			// A box that could not be removed did not stop cleanly, whatever stopped the launch.
			teardownErr = admission.close()
			result = errors.Join(result, teardownErr)
			if teardownErr != nil {
				retainArtifacts = true
			}
		}
		if filtered == nil && !retainArtifacts {
			result = errors.Join(result, finishPersonal())
		}
	}()
	// Revoke credentials before filesystem reconciliation can wait on Docker.
	defer func() { result = errors.Join(result, spec.native.close()) }()
	sections.prepareSecrets()
	var filesystemReport FilesystemReport
	var appleGuard *appleAdmission
	defer func() {
		if appleGuard != nil {
			result = errors.Join(result, appleGuard.release(), os.RemoveAll(appleGuard.dir))
		}
	}()
	prepareFilesystem := func() error {
		if filtered != nil && filesystemBinding == nil {
			return nil
		}
		filesystemCtx := nativeCtx
		if spec.gateCheckout != nil {
			if err := spec.gateCheckout.checkRoots(); err != nil {
				return err
			}
			filesystemCtx = context.WithValue(nativeCtx, gateCheckoutKey{}, spec.gateCheckout)
		}
		filesystemSpec := spec
		filesystemSpec.OnFilesystemReport = func(report FilesystemReport) {
			filesystemReport = report
			if spec.OnFilesystemReport != nil {
				spec.OnFilesystemReport(report)
			}
		}
		var admissionErr error
		if guard, folders := appleGuardPlan(spec, appleNetwork != nil, mounts); rt.AppleReady() && guard {
			networkOnly := spec.appleNetworkOnly()
			appleGuard, admissionErr = prepareAppleGuest(filesystemCtx, rt, cfg, artifacts.parent, folders, sections.filesystemProgress, "", snapshotScope{service: networkOnly}, nil, assignedTaskViews(spec)...)
			if admissionErr == nil && !networkOnly {
				filesystemSpec.OnFilesystemReport(FilesystemReport{Backend: "bpf"})
			}
			return admissionErr
		}
		admission, admissionErr = selectFilesystemAdmission(filesystemCtx, rt, cfg, filesystemSpec, mounts, filesystemBinding, sections.filesystemProgress)
		return admissionErr
	}
	beginActivity := func() error {
		if !filepath.IsAbs(spec.ActivityRepo) || filepath.Clean(spec.ActivityRepo) != spec.ActivityRepo {
			return errors.New("sandbox activity requires a clean absolute canonical project repo")
		}
		activity := forkspace.ExecutionSpec{
			Kind: spec.ActivityKind, Role: spec.ActivityRole, Workspace: spec.executionWorkspace(),
			Task: spec.ActivityTask, SourceID: spec.ActivitySource,
			ReservationOwner:   spec.ActivityReservationOwner,
			ReservationStoreID: spec.SessionStoreID,
		}
		if spec.ForkName != "" {
			activity.Fork = &forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
		}
		var err error
		execution, err = forkspace.BeginExecution(spec.ActivityRepo, activity)
		if err != nil {
			return fmt.Errorf("publish sandbox activity: %w", err)
		}
		spec.activityID = execution.ID
		return nil
	}
	var tmpFiles []string
	var tmpDirs []string
	// Personal copies are still needed until teardown proves the writer has stopped.
	pendingPersonal := map[string]bool{}
	defer func() {
		for _, f := range tmpFiles {
			_ = os.Remove(f)
		}
		for _, d := range tmpDirs {
			if pendingPersonal[d] {
				continue
			}
			_ = os.RemoveAll(d)
		}
	}()
	if spec.Cache {
		if spec.cacheVolume, spec.cacheOwner, spec.isolatedPool, err = projectCachePlan(spec); err != nil {
			return -1, err
		}
	}
	// The relay runs in a separate container. Only managed clients and
	// launches already using the task socket are known to have Node.
	// Use the same size for the mount and the host lease. Only a bound
	// daemon supplies a trustworthy capacity without another probe.
	var daemonMemory int64
	if filtered != nil {
		daemonMemory = filtered.daemonMemory
	}
	scratchBytes := gateTmpfsBytes(cfg.Memory, daemonMemory)
	var dockerGate *projectGate
	if spec.Cache && !spec.Login && rt.IsDocker() && !spec.ControllerJob && cfg.ImageOverride == "" &&
		(spec.TaskTools != nil || IsManagedBase(spec.Image) || IsToolchainImage(spec.Image) && IsManagedBase(cfg.BaseImage) || filtered != nil && filtered.record.ClientImage != "") {
		base, err := config.PrivateRunfiles(cfg)
		if err != nil {
			return -1, err
		}
		if err := networkstate.CheckPathExposure(base, compositionArtifactExposureRoots(cfg, spec)); err != nil {
			return -1, err
		}
		pool := spec.cacheVolume
		if spec.isolatedPool != "" {
			pool = spec.isolatedPool
		}
		dockerGate = newProjectGate(filepath.Join(base, pool))
		dockerGate.directGate = requiresGateRelay(spec)
		if filesystemBinding != nil {
			// The filtered helper may start alongside admission.
			dockerGate.planScratch(nativeCtx, scratchBytes, filesystemBinding.Capacity)
		}
		if spec.taskVolume == "" {
			spec.taskVolume = NewTaskChannelVolume()
			if filtered != nil {
				filtered.taskVolume = spec.taskVolume
			}
		}
	}
	startTasks := func(ctx context.Context, runner runtime.Runtime, server TaskToolServer) error {
		owner := supervisorLabelValue(supervisorScope(spec), os.Getpid())
		client := ""
		if filtered != nil {
			client = filtered.record.ClientImage
		}
		var err error
		channel, err = startTaskChannel(ctx, runner, spec.helperImage(client), spec.taskVolume, spec.RunID, spec.activityID, owner, server, dockerGate)
		return err
	}
	var taskInputs *taskSnapshot
	snapshotTasks := func() error {
		inputs, err := snapshotWorkerTasks(nativeCtx, spec, workdir, artifacts.parent, privateMounts)
		if err != nil {
			return fmt.Errorf("prepare assigned task files: %w", err)
		}
		taskInputs = inputs
		if inputs != nil {
			tmpDirs = append(tmpDirs, inputs.paths...)
		}
		return nil
	}
	var earlyTasks *preparingTasks
	if filtered != nil {
		if spec.OnSetupStep != nil {
			spec.OnSetupStep("helpers")
		}
		steps := []func() error{prepareFilesystem, func() error { return filtered.prepareRuntime(nativeCtx) }}
		// Only the qualified stock image can start the isolated task socket
		// alongside the other trusted helpers. No task is served until the
		// normal channel start point, after admission and volume setup.
		if filesystemBinding != nil && canPrepareTaskChannel(spec, filtered.record.ClientImage) {
			if err := beginActivity(); err != nil {
				return -1, err
			}
			earlyTasks = &preparingTasks{server: spec.TaskTools}
			steps = append(steps, func() error {
				runner, err := filesystemBinding.HelperRuntime(nativeCtx)
				if err != nil {
					return err
				}
				return startTasks(nativeCtx, runner, earlyTasks)
			})
		}
		err = together(nativeCtx, append(steps, snapshotTasks)...)
		if err == nil && spec.OnSetupStep != nil {
			spec.OnSetupStep("mounts")
		}
	} else {
		err = together(nativeCtx, prepareFilesystem, snapshotTasks)
	}
	spec.filesystem = admission
	if stopFilesystemInterrupt != nil {
		if admission != nil || rt.AppleReady() {
			spec.Ctx = nativeCtx
		} else {
			stopFilesystemInterrupt()
			if err == nil && interrupt.exitCode() != 0 {
				err = setupCanceled{step: "filesystem protection", cause: context.Canceled}
			}
			nativeCtx = context.Background()
		}
	}
	if filtered != nil {
		filtered.filesystem = admission
	}
	if err != nil {
		return -1, err
	}
	if filtered == nil && admission != nil && admission.docker != nil {
		cfg = fitProjectLimits(cfg, p.Box, spec, admission.docker.Capacity)
		daemonMemory = admission.docker.Info().MemTotal
		scratchBytes = gateTmpfsBytes(cfg.Memory, daemonMemory)
	}
	if dockerGate != nil && filesystemBinding == nil && admission != nil && admission.docker != nil {
		dockerGate.planScratch(nativeCtx, scratchBytes, admission.docker.Capacity)
	}
	var fallback *mountAdmission
	secretCount, mountProtected := 0, false
	var private []string
	for _, m := range privateMounts {
		private = append(private, strings.TrimPrefix(m.Target, workdir+"/"))
	}
	warnSkipped := func(root string, folders, files []string) {
		if !spec.Quiet && !editorKind(spec.ActivityKind) { // an editor's thread names them
			if root == spec.Repo {
				folders, files = outsideFolders(folders, private), outsideFolders(files, private)
			}
			warnSkippedFiles(root, folders, files)
		}
	}
	var hiddenPaths []string // what this box hides in the repository, for hiddenTrackedNote
	showKernelApproved := func(a *filesystemAdmission) {
		rules, approved := spec.gateMounts().shares.approvedFor(spec.Repo)
		shares.recordApproved(spec.Repo, approved)
		before := len(hiddenPaths)
		mounts = a.withApprovedFiles(mounts, spec.Repo, visibleShares(spec.Repo, rules, approved))
		hiddenPaths = withoutApproved(hiddenPaths, mounts, workdir)
		secretCount -= before - len(hiddenPaths)
	}
	if spec.filesystem != nil {
		for _, snapshot := range spec.filesystem.snapshots {
			shares.record(snapshot.root, snapshot.shared)
			secretCount += snapshot.secretCount()
			warnSkipped(snapshot.root, snapshot.unreadable, snapshot.unlinked)
		}
		if filtered == nil {
			// Use the normalized options admission checked, including --env=value
			// and --volume=value spellings accepted by ordinary Docker launches.
			extra, normalizeErr := filteredExtraArgs(cfg.ExtraRunArgs, spec.ExtraArgs)
			if normalizeErr != nil {
				return -1, normalizeErr
			}
			cfg = cfg.Clone()
			cfg.ExtraRunArgs = nil
			spec.ExtraArgs = extra
		}
		hiddenPaths = spec.filesystem.hiddenPaths(spec.Repo)
		mounts = spec.filesystem.withHiddenFileCovers(slices.DeleteFunc(mounts, func(m Mount) bool { return m.Kind != Bind }))
		showKernelApproved(spec.filesystem)
	} else if appleGuard != nil {
		for _, s := range appleGuard.snapshots {
			shares.record(s.root, s.shared)
			secretCount += s.secretCount()
			warnSkipped(s.root, s.unreadable, s.unlinked)
		}
		hiddenPaths = appleGuard.hiddenPaths(spec.Repo)
		mounts = appleGuard.withHiddenFileCovers(mounts)
		showKernelApproved(&appleGuard.filesystemAdmission)
	} else if !spec.Login && !spec.GradeSnapshot && !spec.FormatCorrection {
		// launchMounts remembers what it hid before spelling expansion can refuse the launch.
		fallback = &mountAdmission{shares: spec.gateMounts().shares, private: private}
		mounts, caseExposed, err = fallback.prepare(cfg, spec.Repo, workdir, shares, assignedTaskViews(spec)...)
		if err != nil {
			return -1, filesystemReport.fallbackError(err)
		}
		if spec.RepoReadOnly && len(mounts) > 0 {
			mounts[0].RO = true
		}
		hiddenPaths = mountHiddenPaths(mounts, workdir)
		mounts = append(mounts, companionMounts...)
		secretCount = ShadowCount(mounts)
		mountProtected = true
		warnSkipped(spec.Repo, fallback.unreadable, fallback.unlinked)
	}
	if mountProtected && spec.Repo != "" && !spec.RepoReadOnly && !spec.Login {
		writer, err := registerMountWriter(nativeCtx, spec.Repo)
		if err != nil {
			return -1, fmt.Errorf("register checkout writer: %w", err)
		}
		defer writer.Close()
	}
	// A box that cannot write the files Claude Code runs on the host gets a folder to propose
	// changes in. Mount protection leaves those files writable, so it needs none.
	var repoSnapshots []*filesystemSnapshot
	if spec.filesystem != nil {
		repoSnapshots = spec.filesystem.snapshots
	} else if appleGuard != nil {
		repoSnapshots = appleGuard.snapshots
	}
	// A box that can write the checkout gets its own copy of each hooks folder Git tracks nothing
	// in. The kernel rules froze the host's folder for the folders in the snapshot, so the copy
	// covers exactly those; mount protection has no snapshot and asks the disk.
	if !spec.Login && !spec.RepoReadOnly && !spec.GradeSnapshot && !spec.FormatCorrection {
		var folders []string
		hidden := map[string]bool{}
		if spec.filesystem != nil || appleGuard != nil {
			for _, snapshot := range repoSnapshots {
				if snapshot.root != spec.Repo {
					continue
				}
				folders = snapshot.hookFolders
				hidden = snapshot.secretPaths()
			}
		} else {
			var unread []string
			folders = mountHookFolders(spec.Repo, &unread)
			for _, row := range unread {
				ui.Note("Could not check all Git settings: %s", ui.SafeInline(row))
			}
			for _, m := range mounts {
				if rel, inside := strings.CutPrefix(m.Target, workdir+"/"); inside && m.Kind != Bind {
					hidden[rel] = true
				}
			}
		}
		// Git LFS can install hooks as a side effect of ordinary work.
		// Keep those writes in the box, as with generated project hooks.
		var shadowed func(string) (bool, error)
		if fallback != nil && spec.gateCheckout == nil {
			view := gitConfigView{workdir: workdir, mounts: mounts}
			if fallback.git.hooks.id != (fileIdentity{}) && view.visible(spec.Repo, resolved{final: ".git/hooks"}) {
				folders = append(folders, ".git/hooks")
				shadowed = NewShadowDecider(spec.Repo)
			}
		}
		copies, failed, err := copyHookFolders(spec.Repo, artifacts.parent, folders, func(rel string) bool {
			if shadowed != nil && strings.HasPrefix(rel, ".git/hooks/") {
				hide, err := shadowed(rel)
				if err != nil || hide {
					return true
				}
			}
			return hidden[rel]
		})
		for _, c := range copies {
			// Listed with the launch's other folders, which a filtered launch checks its mounts
			// against. Removed here, before that list is cleared, because the box wrote in it.
			tmpDirs = append(tmpDirs, c.dir)
			defer removeBoxFolder(c.dir)
		}
		if err != nil {
			return -1, fmt.Errorf("copy the Git hooks folder for the box: %w", err)
		}
		for _, row := range failed {
			ui.Warning("The box starts with an empty Git hooks folder", "Could not copy "+ui.SafeInline(row), "")
		}
		for _, c := range copies {
			if c.rel != ".git/hooks" {
				spec.hookFolders = append(spec.hookFolders, c)
				continue
			}
			fallback.hookSeed = &c.seed
			targets, err := fallback.gitTargets(c.dir, "hooks")
			if err != nil {
				return -1, err
			}
			for _, rel := range targets {
				spec.hookFolders = append(spec.hookFolders, hookFolderCopy{rel: rel, dir: c.dir})
			}
		}
	}
	for _, snapshot := range repoSnapshots {
		if snapshot.root != spec.Repo || spec.RepoReadOnly {
			continue
		}
		task := ""
		if spec.ActivityTask != nil {
			task = spec.ActivityTask.ID
		}
		proposals, err := prepareHostFiles(nativeCtx, spec.Repo, snapshot, runPrimary(spec), task)
		if err != nil {
			return -1, err
		}
		if !spec.Quiet {
			// A command co:op could not read may run a project file that is then not protected.
			for _, command := range snapshot.claudeUnread {
				ui.Note("Claude settings command not read, its scripts stay writable: %s", ui.SafeInline(command))
			}
			for _, command := range snapshot.codexUnread {
				ui.Note("Codex settings command not read, its scripts stay writable: %s", ui.SafeInline(command))
			}
			// The same for Git's settings: a file that a part co:op could not read includes.
			for _, row := range snapshot.gitUnread {
				ui.Note("Git settings not read, what they name stays writable: %s", ui.SafeInline(row))
			}
		}
		if proposals != nil {
			defer proposals.close()
			spec.hostFilesDir, spec.hostFilesGit = proposals.Source(), snapshot.gitPaths
			if filtered != nil {
				filtered.authoritySpec.hostFilesDir = spec.hostFilesDir
			}
		}
	}
	// Read on the host, where the hidden files are readable. A list Git cannot give is said in the
	// agents' note (hiddenTrackedNote); it never stops a launch that protection already admitted.
	if g := spec.gateCheckout; g != nil && len(g.withheld) != 0 {
		hiddenPaths = append(hiddenPaths, g.withheld...)
	}
	hiddenTracked, hiddenTrackedErr := trackedHiddenPaths(spec.Repo, hiddenPaths)
	if env := hiddenTrackedEnv(hiddenTracked, hiddenTrackedErr); env != "" {
		spec.ExtraArgs = append(spec.ExtraArgs, "-e", env)
	}
	if sections.on {
		sections.secrets(secretCount, len(hiddenTracked))
		if mountProtected {
			sections.mountProtection()
		}
	} else if secretCount > 0 && !spec.Quiet {
		ui.Note("Hidden secret paths: %d", secretCount)
	}
	if !spec.Login && !spec.GradeSnapshot && !spec.FormatCorrection && !spec.Quiet {
		source, _ := spec.gateMounts().shares.approvedFor(spec.Repo)
		for _, f := range ChangedTrackedFiles(source) {
			ui.Note("Hidden because it changed after you approved it: %s. Review it: coop approve", ui.SafeInline(f.Path))
		}
	}
	sections.caseExposed(caseExposed, spec.Quiet)
	policySnapshots, err := snapshotPolicyMounts(spec.Repo, mounts, artifacts)
	if err != nil {
		return -1, err
	}
	if fallback != nil {
		fallback.policies = policySnapshots
	}
	tmpFiles = append(tmpFiles, policySnapshots...)
	if g := spec.gateCheckout; g != nil && g.draft != nil && fallback != nil {
		if err := g.draft.pinPolicies(mounts); err != nil {
			return -1, err
		}
	}
	if taskInputs != nil {
		worker, err := taskInputs.activate(mounts)
		if err != nil {
			return -1, fmt.Errorf("prepare assigned task files: %w", err)
		}
		mounts = append(withoutAbsentCovers(mounts, worker.mounts), worker.mounts...)
		tmpDirs = append(tmpDirs, worker.draft)
		pendingPersonal[worker.draft] = true
		for _, m := range worker.mounts {
			if !m.RO {
				tmpDirs = append(tmpDirs, m.Source)
				pendingPersonal[m.Source] = true
			}
		}
		personalSaves = append(personalSaves, func() error {
			if err := worker.finish(); err != nil {
				retainArtifacts = true
				return fmt.Errorf("task outputs retained in %s: %w", worker.draft, err)
			}
			return runfiles.RemoveAfterUnmount(context.Background(), func() error { return os.RemoveAll(worker.draft) })
		})
	}
	if !spec.Login && !spec.RepoReadOnly && len(spec.RepoReadOnlyPaths) > 0 {
		var protected []Mount
		var snapshots []string
		if spec.workerShell {
			active := filepath.Join(activeTaskState, spec.ActivityTask.ID)
			protected, snapshots, err = snapshotRepositoryPaths(nativeCtx, spec.executionWorkspace(), workdir, spec.RepoReadOnlyPaths, artifacts.parent, func(queue, rel string) bool {
				if queue == spec.gateCheckout.worker.queue && strings.HasPrefix(rel, active+"/") {
					return false
				}
				return skipReviewTaskBulk(rel, nil)
			})
		} else {
			protected, snapshots, err = repoReadOnlyPathMounts(nativeCtx, spec.executionWorkspace(), workdir, spec.RepoReadOnlyPaths, artifacts.parent, spec.ReviewSubjects)
		}
		if err != nil {
			return -1, err
		}
		mounts = append(withoutAbsentCovers(mounts, protected), protected...)
		tmpDirs = append(tmpDirs, snapshots...)
	}
	if rt.AppleReady() {
		if err := applePrivateFolders(cfg.LocalDir, spec.executionWorkspace(), privateMounts); err != nil {
			return -1, err
		}
	}
	for _, m := range privateMounts {
		spec.privateVolumes = append(spec.privateVolumes, m.Source)
	}
	if err := shares.checkMounts(spec.ExpectedShares, privateMounts, workdir); err != nil {
		return -1, err
	}
	mounts = withPrivateFolders(mounts, privateMounts)
	if (mountProtected || editorDraft) && spec.DesktopBrief {
		brief, run, err := desktopBriefMount(editorRepo, workdir, mounts)
		if err != nil {
			return -1, err
		}
		if run != "" {
			defer os.RemoveAll(run) // outside the network session's generated runfiles
			// A crashed launcher must never keep receiving new conversations.
			publisher, err := os.Open(run)
			if err != nil {
				return -1, err
			}
			defer publisher.Close()
			if err := syscall.Flock(int(publisher.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				return -1, err
			}
			mounts = append(mounts, brief)
			spec.briefSource = brief.Source
			if filtered != nil {
				filtered.authoritySpec.briefSource = brief.Source
			}
		}
	}
	// A linked config can point at a file covered by the launch's
	// private volumes or snapshots. Only copy it once those are known.
	if spec.gateCheckout == nil && !spec.Login && !spec.RepoReadOnly && !spec.GradeSnapshot && !spec.FormatCorrection {
		view := gitConfigView{workdir: workdir, mounts: mounts, hooks: spec.hookFolders}
		for _, snapshot := range repoSnapshots {
			if snapshot.root == spec.Repo {
				view.snapshot = snapshot
				break
			}
		}
		var settingsErr error
		settings, settingsErr = prepareGitSettings(spec.Repo, view, gitSettingsMounted(spec.Ctx, rt))
		if settingsErr != nil {
			ui.Warning("Git commands that save a setting will fail in this box", settingsErr.Error(), "")
		}
		if settings != nil {
			personalSaves = append(personalSaves, func() error {
				settings.close()
				settings = nil
				return nil
			})
			spec.gitSettingsDir = settings.dir
			if filtered != nil {
				filtered.authoritySpec.gitSettingsDir = settings.dir
			}
		}
		if fallback != nil {
			extra, file, err := fallback.coverConfig(view, settings, artifacts)
			if err != nil {
				return -1, fmt.Errorf("protect Git config: %w", err)
			}
			if file != "" {
				tmpFiles = append(tmpFiles, file)
				mounts = append(mounts, extra...)
			}
		}
	}
	if fallback != nil && spec.OnParkedMounts != nil {
		// Capture the mount policy now. A later Docker binding can replace cfg.
		admitted := cfg
		spec.OnParkedMounts(func(ctx context.Context) error {
			return fallback.revalidate(ctx, admitted)
		})
	}
	if appleGuard != nil {
		// A private directory already shadows everything below it. Require
		// the guest to verify exactly the covers in the final mount plan.
		for _, m := range mounts {
			switch m.Kind {
			case Decoy, Policy:
				appleGuard.policy.Covers = append(appleGuard.policy.Covers, m.Target)
			case Private, DirDecoy:
				appleGuard.policy.PrivateFolders = append(appleGuard.policy.PrivateFolders, m.Target)
			}
		}
	}
	if spec.Cache {
		if rt.AppleReady() {
			if spec.isolatedPool != "" {
				spec.cacheVolume, err = appleIsolatedCacheDir(cfg, spec.cacheVolume, spec.cacheOwner)
			} else {
				spec.cacheVolume, err = appleCacheDir(cfg, spec.cacheVolume)
			}
			if err != nil {
				return -1, err
			}
			if spec.isolatedPool == "" {
				recordAppleOwner(filepath.Dir(spec.cacheVolume), filepath.Base(spec.cacheVolume), spec.cacheOwner)
			}
			spec.ExtraArgs = append(slices.Clone(spec.ExtraArgs), "--label", appleCacheLabel+"="+filepath.Base(spec.cacheVolume))
			defer spec.leaseAppleDownloads(nativeCtx, rt)()
		} else if spec.isolatedPool != "" {
			spec.isolatedSlots, err = prepareIsolatedSlots(cfg, spec.isolatedPool)
			if err != nil {
				return -1, err
			}
			if filtered != nil {
				filtered.authoritySpec.isolatedSlots = spec.isolatedSlots
			}
		}
		spec.cachePrivate, err = makeCachePrivate(artifacts.parent, cachePrivateDirs(cfg, spec))
		tmpDirs = slices.AppendSeq(tmpDirs, maps.Values(spec.cachePrivate))
		if err != nil {
			return -1, err
		}
	}
	policy := appleNetwork
	if filtered != nil {
		policy = &filtered.policy
	}
	var brokerPlan *credentialPlan
	if filtered != nil && filtered.broker != nil {
		brokerPlan = filtered.broker.plan
	}
	if filtered == nil {
		// Only the filtered gateway keeps a key outside the box, so an open or offline run holding
		// one stops here: before the launch names an account it will not connect, the runtime
		// starts, or a broken selected-provider file leaves a provider home half initialized.
		plan, err := selectCredentialPlan(nativeCtx, cfg, spec)
		if err == nil {
			err = plan.requireFiltered()
		}
		if err != nil {
			return -1, err
		}
	}
	// An offline box cannot reach a remote MCP server, so it gets none: every projection below loses
	// them, their tokens stay out of its env, and the launch says why. Local servers stay.
	var offlineScrub, offlineOmitted []string
	if filtered == nil && cfg.Egress != "open" {
		if offlineScrub, err = mcpScrub(cfg, spec); err != nil {
			return -1, err
		}
		if mcpPresent && appleNetwork == nil {
			if mcpSnapshot, offlineOmitted, err = mcp.WithoutRemoteServers(mcpSnapshot); err != nil {
				return -1, err
			}
		}
	}
	// An open box reaches the internet directly, so its secret-bearing MCP servers go through a helper
	// beside it instead, and their secrets stay out of it (openBroker). A raw box loads no MCP.
	var open *openBroker
	var openKept []string
	if filtered == nil && (cfg.Egress == "open" || appleNetwork != nil) && mcpPresent && len(credentialScope(cfg, spec)) != 0 {
		if open, openKept, err = planOpenBroker(cfg, rt, spec, mcpSnapshot); err != nil {
			return -1, err
		}
	}
	accounts := launchAccounts(cfg, spec, brokerPlan)
	sections.accounts(accounts)
	// A filtered run reaches each account's provider: through Coop's broker, which the policy holds
	// no grant for, or through the provider's own bundle.
	var providers []string
	for _, account := range accounts {
		if !slices.Contains(providers, account.provider) {
			providers = append(providers, account.provider)
		}
	}
	sections.internet(cfg, spec, policy, providers, brokerPlan.mcpServerNames()...)
	if policy == nil {
		sections.projectRulesSetAside(len(p.Box.EgressRules))
	}
	sections.offlineMCP(offlineOmitted)
	sections.openMCP(open.servers(), openKept)
	sections.gitCredential(spec.ssh.launchNotes()) // the same cautions: what a box asked for and will not get
	sections.legacyMCP(append(brokerPlan.legacySSEServers(), open.legacySSEServers()...))
	// Whatever a box may reach is fully known before it starts, so the launch
	// instructions say it. An agent that learns its own boundary by being
	// refused burns a turn and reports policy as a broken tool or a dead host.
	boxNotes := ""
	if policy != nil {
		boxNotes = networkInstructionNote(*policy, spec.ControllerJob)
		if len(brokerPlan.routesOrNil()) != 0 {
			boxNotes += "\nYour provider API keys stay outside this box: each provider's API is reachable only through co:op's session-bound credential broker."
		}
	}
	boxNotes += awaitingApprovalNote(awaitingAccess(cfg, spec, p, policyRepo))
	if spec.TaskTools != nil {
		boxNotes += taskToolsInstructionNote
	}
	boxNotes += missingSecretsNote(spec.missingSecrets)
	boxNotes += hiddenTrackedNote(hiddenTracked, mountProtected, hiddenTrackedErr)
	if spec.hostFilesDir != "" {
		boxNotes += hostFilesNoteFor(spec.hostFilesGit)
	}

	// A single empty read-only file shadows every secret file; a single empty read-only
	// dir shadows every secret directory (an RO bind, not --tmpfs, so ordering cannot re-expose it).
	decoy, err := os.CreateTemp(artifacts.parent, "coop-decoy-")
	if err != nil {
		return -1, err
	}
	decoy.Close()
	defer os.Remove(decoy.Name())
	decoyDir, err := os.MkdirTemp(artifacts.parent, "coop-decoy-dir-")
	if err != nil {
		return -1, err
	}
	defer os.RemoveAll(decoyDir)

	mode := decideTTY(spec, classifyStdin(os.Stdin))
	var stdin io.Reader
	if mode == ttyInteractive || mode == ttyStdinOnly {
		stdin = os.Stdin
	}
	stdout := spec.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := spec.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	// Generate agent configs into temp files that live for the container's run.
	var mcpMounts []extraMount
	if filtered != nil {
		mounts, paths, err := filtered.credentialBrokerMounts(artifacts, cfg.HomeInBox)
		tmpFiles = append(tmpFiles, paths...)
		if err != nil {
			return -1, err
		}
		mcpMounts = append(mcpMounts, mounts...)
	}
	rawMCP := false
	if mcpPresent {
		var brokered map[string]mcp.BrokeredServer
		switch {
		case filtered != nil && filtered.broker != nil:
			brokered = filtered.broker.plan.brokeredServers(networkgateway.CredentialBrokerAddress)
		case open != nil && rt.AppleReady():
			brokered = open.plan.brokeredServers(networkgateway.CredentialBrokerAddress)
		case open != nil:
			brokered = open.plan.brokeredServers(openBrokerListener)
		}
		path, claudePath, written, err := writeMCPSnapshots(artifacts, mcpSnapshot, brokered)
		tmpFiles = append(tmpFiles, written...)
		if err != nil {
			return -1, err
		}
		spec.claudeMCPFile = claudePath
		snapshotConfig := *cfg
		snapshotConfig.MCPFile = path
		cfg = &snapshotConfig
	}
	snapshotPath := ""
	if mcpPresent {
		snapshotPath = cfg.MCPFile
	}
	standIns := filtered.mcpStandIns()
	switch {
	case open != nil:
		standIns = open.mcpStandIns(cfg, spec)
	case filtered == nil:
		// Without a broker the box carries its MCP environment itself, and its list reads it the same way.
		standIns = mcpStandIns{kept: effectiveMCPEnv(cfg, spec)}
	}
	configAgents := credentialScope(cfg, spec)
	configForAgent := cfg
	if !mcpPresent {
		// Without shared MCP, ask only adapters whose homes this box mounts. Most return
		// nothing (or require MCP); an adapter may still supply an always-on box config.
		withoutMCP := *cfg
		withoutMCP.MCPFile = ""
		configForAgent = &withoutMCP
	}
	type generatedMCP struct {
		name   string
		wiring agents.MCPConfig
	}
	generated := make([]generatedMCP, 0, len(configAgents))
	var leadWiring agents.MCPConfig
	var requiredMCPEnv []string
	for _, name := range configAgents {
		ag, _ := agents.Get(name)
		var wiring agents.MCPConfig
		var genErr error
		controllerJob, isControllerJobConfig := ag.(agents.ControllerJobConfig)
		switch {
		case spec.Login:
			wiring, genErr = ag.LoginConfig(configForAgent)
		case spec.ControllerJob && isControllerJobConfig:
			wiring, genErr = controllerJob.ControllerJobMCP(configForAgent, workdir)
		default:
			wiring, genErr = ag.MCP(configForAgent, workdir)
		}
		if genErr != nil {
			return -1, fmt.Errorf("assemble MCP config for %s: %w", name, genErr)
		}
		if name == agents.ServerProvider && spec.native != nil && !spec.Login {
			wiring.Mounts, genErr = spec.native.codexMounts(wiring.Mounts, cfg.HomeInBox)
			if genErr != nil {
				return -1, genErr
			}
		}
		if name == spec.Agent {
			leadWiring = wiring
		}
		generated = append(generated, generatedMCP{name: name, wiring: wiring})
		requiredMCPEnv = append(requiredMCPEnv, wiring.RequiredEnv...)
	}

	if err := handOffSessionMCP(spec, os.Getenv(SessionMCPHandoffEnv), snapshotPath, leadWiring, standIns); err != nil {
		return -1, err
	}

	var resolveMounts []resolvedMCPMount
	for _, item := range generated {
		name, wiring := item.name, item.wiring
		if spec.Login && name == spec.Agent {
			spec.Cmd = append(spec.Cmd, wiring.CommandArgs...)
		}
		for _, env := range wiring.Env {
			spec.ExtraArgs = append(spec.ExtraArgs, "-e", env)
		}
		if mcpPresent && spec.AgentCommand && name == spec.Agent && len(wiring.CommandArgs) > 0 {
			spec.Cmd = append(spec.Cmd, wiring.CommandArgs...)
			rawMCP = true
		}
		if mcpPresent && nestedAgentCommand(spec, name) && len(wiring.NestedCommandEnv) > 0 {
			for _, env := range wiring.NestedCommandEnv {
				spec.ExtraArgs = append(spec.ExtraArgs, "-e", env)
			}
			rawMCP = true
		}
		for _, m := range wiring.Mounts {
			p, err := artifacts.writeFile(artifacts.parent, m.Content)
			if err != nil {
				// Without MCP the file still carries the adapter's managed defaults (Codex's turn
				// off its update check and telemetry export), so a box never starts without it.
				return -1, fmt.Errorf("write MCP config for %s: %w", name, err)
			}
			tmpFiles = append(tmpFiles, p)
			mcpMounts = append(mcpMounts, extraMount{p, m.BoxPath})
			if m.ResolveEnv {
				// Filled once the box's own environment is captured, from exactly what the box carries.
				resolveMounts = append(resolveMounts, resolvedMCPMount{path: p, content: m.Content})
			}
		}
	}

	// Second opinions: a normal lead may consult its authenticated peers read-only
	// on hard calls. The directive is merged into the lead's instruction file only
	// (so peers it spawns read their normal instructions and never recurse), and
	// only when a peer is actually authenticated. With NO authed peer the lead still
	// gets its base instructions mounted here (the box env note + the user's) — it is
	// excluded from instructionPlan as the lead, so mounting nothing would leave it
	// running with no instructions at all.
	var consultMounts []extraMount
	var leadInstruction []extraMount // the lead's instruction file, which instructionPlan skips
	consultWired := false
	if spec.Homes && spec.ConsultLead != "" {
		content, file, wired, ok, err := leadInstructionMount(cfg, spec.ConsultLead, spec.Preset, peerProviders(spec.Peers), boxNotes, policy != nil)
		if err != nil {
			return -1, fmt.Errorf("assemble lead instruction for %s: %w", spec.ConsultLead, err)
		}
		if ok {
			p, err := artifacts.writeFile(artifacts.parent, content)
			if err != nil {
				return -1, fmt.Errorf("assemble lead instruction for %s: %w", spec.ConsultLead, err)
			}
			tmpFiles = append(tmpFiles, p)
			leadInstruction = []extraMount{{p, cfg.HomeInBox + "/" + agents.HomeDir(spec.ConsultLead) + "/" + file}}
			consultMounts = append(consultMounts, leadInstruction...)
			consultWired = wired
		} else {
			return -1, fmt.Errorf("assemble lead instruction: provider %q has no instruction file", spec.ConsultLead)
		}
	}

	// coop-consult: mount the read-only wrapper whenever a consult directive was injected, so the
	// lead's `coop-consult <peer|role>` calls resolve.
	// It carries the per-agent session-id mechanics for cross-turn continuity.
	if consultWired {
		p, err := artifacts.writeFile(artifacts.parent, consult.ConsultWrapper())
		if err != nil {
			return -1, fmt.Errorf("assemble consult wrapper: %w", err)
		}
		tmpFiles = append(tmpFiles, p)
		if err := artifacts.chmod(p, 0o755); err != nil {
			return -1, fmt.Errorf("make consult wrapper executable: %w", err)
		}
		consultMounts = append(consultMounts, extraMount{p, consult.ConsultWrapperPath})
	}

	// Preset roles — the coop-delegate wrapper + delegate role env, generated native
	// subagents, and each consult-wired role's persona + env — are wired in one
	// place; fold what it produced into this run's mounts, args, and cleanup lists.
	proleMounts, proleArgs, proleFiles, proleDirs, err := presetRoleMounts(cfg, spec, artifacts)
	if err != nil {
		return -1, err
	}
	consultMounts = append(consultMounts, proleMounts...)
	spec.ExtraArgs = append(spec.ExtraArgs, proleArgs...)
	tmpFiles = append(tmpFiles, proleFiles...)
	tmpDirs = append(tmpDirs, proleDirs...)

	// coop-gate-slot goes in every box but a sign-in one, so any project's full gate can take one of
	// its project's gate slots by running under it (GateSlotScript). Mounted, not baked into the image: it
	// needs no rebuild and always matches this coop.
	if !spec.Login {
		helper := GateSlotScript()
		if dockerGate != nil {
			helper = DockerGateSlotScript()
		}
		// Bare controller and override images need not contain the socket bridge's Node runtime.
		if rt.AppleReady() && spec.cacheVolume != "" && !spec.ControllerJob && cfg.ImageOverride == "" &&
			(spec.Image == appleBase() || appleNetwork != nil || spec.native != nil || spec.TaskTools != nil ||
				IsToolchainImage(spec.Image) && cfg.BaseImage == appleBase()) {
			spec.appleGateCache = spec.cacheVolume
			if spec.isolatedPool != "" {
				spec.appleGateCache = filepath.Join(cfg.LocalDir, "apple-cache", spec.isolatedPool)
			}
			helper = appleGateScript
		}
		slot, err := artifacts.writeFile(artifacts.parent, helper)
		if err != nil {
			return -1, fmt.Errorf("assemble gate slot helper: %w", err)
		}
		tmpFiles = append(tmpFiles, slot)
		if err := artifacts.chmod(slot, 0o755); err != nil {
			return -1, fmt.Errorf("make gate slot helper executable: %w", err)
		}
		spec.gateSlotFile = slot
		if rt.SupportsRunLimits() {
			spec.gateTmpfs = gateTmpfsOption(scratchBytes)
		}
	}
	var script string
	switch {
	case spec.gitSettingsDir != "":
		script = GitLauncherScript()
	case spec.gateCheckout != nil && rt.IsApple():
		script = appleCheckoutGitScript()
	case spec.gateCheckout != nil && rt.IsDocker():
		script = spec.gateCheckout.rebaseGit
	}
	if script != "" {
		launcher, err := artifacts.writeFile(artifacts.parent, script)
		if err != nil {
			return -1, fmt.Errorf("assemble git launcher: %w", err)
		}
		tmpFiles = append(tmpFiles, launcher)
		if err := artifacts.chmod(launcher, 0o755); err != nil {
			return -1, fmt.Errorf("make git launcher executable: %w", err)
		}
		spec.gitLauncherFile = launcher
	}

	// Every agent gets the box environment note, then the user's instructions (a per-agent
	// override if present, else the shared INSTRUCTIONS.md), mounted at its native global path
	// — so it never burns a turn rediscovering the box. The consult lead is handled above, with its
	// augmented file.
	plan, err := instructionPlan(cfg, spec, boxNotes, policy != nil)
	if err != nil {
		return -1, err
	}
	var instructionMounts []extraMount
	for _, it := range plan {
		p, err := artifacts.writeFile(artifacts.parent, it.content)
		if err != nil {
			return -1, fmt.Errorf("assemble instruction for %s: %w", it.agent, err)
		}
		tmpFiles = append(tmpFiles, p)
		instructionMounts = append(instructionMounts, extraMount{p, cfg.HomeInBox + "/" + agents.HomeDir(it.agent) + "/" + it.file})
	}
	// Every agent's instruction file, the lead's included, takes the launch-time services note.
	noteMounts := append(slices.Clone(instructionMounts), leadInstruction...)
	// Synthesize workflow skills from the repo's shared source when it has no per-agent skills dir —
	// so a repo can omit committed adapter directories and still give each agent its skills, mounted
	// USER-level at ~/.<agent>/skills (writable copy, dies with the box). A project skills dir wins,
	// like the subagents mount.
	privateRoots := compositionArtifactExposureRoots(cfg, spec)
	workflowAgents := configAgents
	if spec.Login || spec.FormatCorrection {
		workflowAgents = nil
	}
	synthMounts, synthDirs, err := synthSkillsMounts(spec.Repo, cfg.HomeInBox, artifacts.parent, workflowAgents, privateRoots...)
	if err != nil {
		return -1, err
	}
	tmpDirs = append(tmpDirs, synthDirs...)
	library := librarySkills(cfg, spec, policyRepo)
	for _, mount := range synthMounts {
		library.add(mount.host, "")
	}
	if spec.Homes {
		homeMounts, homeDirs, err := synthHomeFallbackMounts(spec.Repo, cfg.HomeInBox, artifacts.parent, workflowAgents, privateRoots...)
		if err != nil {
			return -1, err
		}
		synthMounts = append(synthMounts, homeMounts...)
		tmpDirs = append(tmpDirs, homeDirs...)
	}

	if !spec.Login {
		for _, name := range configAgents {
			selected, err := selectedPersonalFolder(cfg, spec, name)
			if err != nil {
				return -1, err
			}
			client, _ := agents.Get(name)
			if adapter, ok := client.(agents.ConversationSettings); ok {
				dir, err := composedCopyDir(spec.Repo, artifacts.parent, runfiles.DraftPrefix("settings", name), privateRoots...)
				if err != nil {
					return -1, err
				}
				tmpDirs = append(tmpDirs, dir)
				preferences := selected.preferences(adapter)
				launch, err := preferences.prepareConversations(&spec, adapter, dir)
				if err != nil {
					return -1, err
				}
				if filtered != nil {
					filtered.useEditableHomes(cfg, spec)
				}
				store := path.Join(cfg.HomeInBox, agents.HomeDir(name), conversationStore)
				instructionMounts = append(instructionMounts, extraMount{decoyDir, path.Join(store, "cache")})
				for _, file := range launch.masked {
					instructionMounts = append(instructionMounts, extraMount{decoy.Name(), path.Join(store, file)})
				}
				pendingPersonal[dir] = true
				personalSaves = append(personalSaves, func() error {
					err := errors.Join(preferences.checkEditableAuth(spec.native, dir), launch.save(preferences, dir))
					return preferences.cleanupPersonal(dir, &retainArtifacts, err)
				})
			}
			if adapter, ok := client.(agents.ReviewedSettings); ok && path.Dir(adapter.SettingsFile()) != "." {
				// The provider keeps settings in their own folder with the
				// independently reviewed agents directory mounted below it.
				settings := selected.settings()
				before := launchSettings[name]
				dir, err := composedCopyDir(spec.Repo, artifacts.parent, runfiles.DraftPrefix("settings", name), privateRoots...)
				if err != nil {
					return -1, err
				}
				tmpDirs = append(tmpDirs, dir)
				if err := seedPersonalFiles(dir, before.Files); err != nil {
					return -1, err
				}
				target := path.Join(cfg.HomeInBox, agents.HomeDir(name), path.Dir(adapter.SettingsFile()))
				synthMounts = append(synthMounts, extraMount{dir, target})
				pendingPersonal[dir] = true
				var generated string
				if mcpPresent {
					generated = path.Base(adapter.SettingsFile())
				}
				personalSaves = append(personalSaves, func() error {
					err := settings.saveInputs(context.Background(), before, dir, generated)
					return settings.cleanupPersonal(dir, &retainArtifacts, err)
				})
			} else if adapter, ok := client.(agents.EditableSettings); ok {
				dir, err := composedCopyDir(spec.Repo, artifacts.parent, runfiles.DraftPrefix("settings", name), privateRoots...)
				if err != nil {
					return -1, err
				}
				tmpDirs = append(tmpDirs, dir)
				settings := selected.settings()
				before := launchSettings[name]
				if err := settings.prepareEditable(&spec, adapter, dir, before); err != nil {
					return -1, err
				}
				if filtered != nil {
					filtered.useEditableHomes(cfg, spec)
				}
				pendingPersonal[dir] = true
				_, nativeMCP := client.(agents.NativeMCPFiler)
				target := path.Join(cfg.HomeInBox, agents.HomeDir(name), adapter.SettingsFile())
				generated := nativeMCP && mcpPresent || slices.ContainsFunc(synthMounts, func(m extraMount) bool { return m.box == target })
				personalSaves = append(personalSaves, func() error {
					return settings.finishEditable(spec.native, before, spec.editableHomes[name], generated, &retainArtifacts)
				})
			}
			for _, folder := range selected.folders() {
				target := path.Join(cfg.HomeInBox, agents.HomeDir(name), folder.sub)
				// A project fallback already owns the whole skills folder. Never
				// treat project content as an edit to the user's personal files.
				covers := func(m extraMount) bool { return m.box == target }
				if slices.ContainsFunc(proleMounts, covers) || slices.ContainsFunc(synthMounts, covers) {
					continue
				}
				if folder.hasFallback() {
					if err := folder.checkTarget(); err != nil {
						return -1, err
					}
				}
				snapshot, err := folder.read()
				if err != nil {
					return -1, err
				}
				dir, err := composedCopyDir(spec.Repo, artifacts.parent, runfiles.DraftPrefix(folder.kind, name), privateRoots...)
				if err != nil {
					return -1, err
				}
				tmpDirs = append(tmpDirs, dir)
				if err := seedPersonalFiles(dir, snapshot.Files); err != nil {
					return -1, err
				}
				var shared []string
				if folder.kind == "skills" {
					shared = library.add(dir, name)
				}
				synthMounts = append(synthMounts, extraMount{dir, target})
				pendingPersonal[dir] = true
				personalSaves = append(personalSaves, func() error {
					// The library's copies are not the person's edits of this account's skills.
					var left error
					for _, name := range shared {
						left = errors.Join(left, removeSkillCopy(filepath.Join(dir, name)))
					}
					return errors.Join(left, folder.finish(snapshot, dir, &retainArtifacts))
				})
			}
		}

	}

	// Shell snapshots and model catalogs can supply commands and instructions.
	// Keep history and credentials, including for peers and format correction.
	if !spec.Login {
		for _, name := range configAgents {
			client, _ := agents.Get(name)
			if catalog, ok := client.(agents.ModelCacheProvider); ok {
				files, expired := catalog.ModelCacheFiles()
				for _, leaf := range files {
					if err := checkModelCacheTarget(cfg, name, leaf); err != nil {
						return -1, err
					}
					file, err := artifacts.writeFile(artifacts.parent, expired)
					if err != nil {
						return -1, fmt.Errorf("prepare model cache for %s: %w", name, err)
					}
					tmpFiles = append(tmpFiles, file)
					synthMounts = append(synthMounts, extraMount{file, path.Join(cfg.HomeInBox, agents.HomeDir(name), leaf)})
				}
			}
			snapshotter, ok := client.(agents.ShellSnapshotter)
			if !ok {
				continue
			}
			leaf := snapshotter.ShellSnapshotDir()
			if err := checkSnapshotFolder(cfg, name, leaf); err != nil {
				return -1, err
			}
			dir, err := composedCopyDir(spec.Repo, artifacts.parent, "coop-shell-"+name+"-", privateRoots...)
			if err != nil {
				return -1, fmt.Errorf("prepare shell snapshots for %s: %w", name, err)
			}
			tmpDirs = append(tmpDirs, dir)
			synthMounts = append(synthMounts, extraMount{dir, path.Join(cfg.HomeInBox, agents.HomeDir(name), leaf)})
		}
	}

	// Git environment: a curated ~/.gitconfig (your identity + signing off, since the
	// box holds no key) and your global gitignore, mounted into every box run. Without
	// it the agent would commit with no author and ignore none of your global patterns.
	var gitMounts []extraMount
	if spec.Homes && !spec.Login {
		// coop's own co-author trailer, applied by a prepare-commit-msg hook mounted into the box —
		// so a box commit is attributed to coop and its target, replacing whatever the agent CLI
		// stamps. Empty for a raw run (no agent), which then gets no hook and no trailer.
		coAuthor := boxCommitTrailer(cfg, spec)
		hooksPath := ""
		if coAuthor != "" || spec.AssignedTask != "" {
			dir, err := artifacts.gitHookDir(artifacts.parent)
			if err != nil {
				return -1, fmt.Errorf("prepare box Git hook: %w", err)
			}
			tmpDirs = append(tmpDirs, dir)
			hooksPath = filepath.Join(cfg.HomeInBox, boxGitHooksName)
			gitMounts = append(gitMounts, extraMount{dir, hooksPath})
		}
		excludesPath := ""
		if gi := hostGlobalGitignore(); gi != "" {
			if p, err := artifacts.writeFile(artifacts.parent, gi); err == nil {
				tmpFiles = append(tmpFiles, p)
				excludesPath = filepath.Join(cfg.HomeInBox, boxGitIgnoreName)
				gitMounts = append(gitMounts, extraMount{p, excludesPath})
			} else {
				ui.Warning("The box could not use your global Git ignore file", err.Error(), "")
			}
		}
		rewrites := brokerPlan.gitRewrites()
		if rewrites == nil {
			rewrites = map[string]string{}
		}
		for source, target := range spec.native.gitRewrites() {
			rewrites[source] = target
		}
		credentialSecret, credentialNotes := spec.native.gitHubCredential(rewrites)
		gitConfig := gitConfigForBox(coAuthor, hooksPath, excludesPath, spec.AssignedTask, rewrites, credentialSecret)
		sections.gitCredential(credentialNotes)
		p, err := artifacts.writeFile(artifacts.parent, gitConfig)
		if err != nil {
			return -1, fmt.Errorf("prepare box Git config: %w", err)
		}
		tmpFiles = append(tmpFiles, p)
		gitMounts = append(gitMounts, extraMount{p, cfg.HomeInBox + "/.gitconfig"})
	}
	sshFiles, err := spec.ssh.writeFiles(artifacts)
	tmpFiles = append(tmpFiles, sshFiles...)
	if err != nil {
		return -1, err
	}

	// All required host artifacts now exist. Workload-side setup and first-run
	// defaults follow; the trusted protection helpers are already prepared.
	daemon, err := rt.DaemonID(context.Background())
	if err != nil {
		return -1, err
	}
	if rt.AppleReady() {
		daemon = appleInstallation(nativeCtx, rt)
	}
	// Recorded before any service, broker or box of this run can start, and on Docker again as the box
	// starts.
	if err := recordRunDaemon(artifacts.runDir, daemon); err != nil {
		return -1, err
	}
	// Every image Coop built that this launch rests on counts as used, not just the one the box
	// runs: a filtered box runs its client image by ID, and a project image's own base is the
	// managed one. A later build of each family keeps what was recorded here (reclaim.go).
	launchImages := append([]string{spec.Image, cfg.BaseImage}, filtered.builtImageTags()...)
	if spec.filesystem != nil {
		launchImages = append(launchImages, fsimage.Tag())
	}
	markLaunchImages(cfg, launchImages...)
	if spec.Homes {
		if spec.Login {
			if err := ensureAgentDefaults(cfg, spec, workdir); err != nil {
				return -1, err
			}
		}
		spec.configPublication, err = prepareConfigPublication(cfg, spec)
		if err != nil {
			return -1, err
		}
	}

	// The SSH channel is a runtime side effect too, so it starts only now. Its helper runs coop's own relay from the gateway image: a filtered
	// run's qualified one, or the one an open run's brokers use. Its log is named for the filtered
	// run's record, so the two are read and removed together.
	if spec.ssh.active() {
		channelCtx := spec.Ctx
		if channelCtx == nil {
			channelCtx = context.Background()
		}
		image, logID := "", ""
		if filtered != nil {
			image, logID = filtered.record.GatewayImage, filtered.record.ID
		} else if !rt.AppleReady() {
			if image, err = ensureOpenBrokerImage(channelCtx, cfg, rt, sections.brokerImage); err != nil {
				return -1, err
			}
		}
		owner := supervisorLabelValue(supervisorScope(spec), os.Getpid())
		sshChannel, sshLog, err = spec.ssh.start(channelCtx, rt, image, spec.RunID, owner, logID, policyRepo)
		if err != nil {
			return -1, err
		}
	}

	var authMarkers map[string]bool
	if filtered != nil {
		authMarkers = filtered.authMarkers
	}
	envFile, envTmp, err := prepareBoxEnvFileWithMarkers(cfg, spec, artifacts, projectEnv, authMarkers)
	if err != nil {
		return -1, err
	}
	if envTmp != "" {
		tmpFiles = append(tmpFiles, envTmp)
	}
	if kept, err := dropEnvNames(artifacts, envFile, offlineScrub); err != nil {
		return -1, err
	} else if kept != envFile {
		envFile = kept
		tmpFiles = append(tmpFiles, kept)
	}
	if open != nil {
		brokerEnv, err := open.env(artifacts, envFile)
		if err != nil {
			return -1, err
		}
		envFile = brokerEnv
		tmpFiles = append(tmpFiles, brokerEnv)
	}
	if filtered != nil {
		brokerEnv, err := filtered.credentialBrokerEnv(artifacts, envFile)
		if err != nil {
			return -1, err
		}
		// Only a file the step wrote is this run's to mount and remove; with nothing to drop or add
		// it hands back its input, which may be no file at all.
		if brokerEnv != envFile {
			envFile = brokerEnv
			tmpFiles = append(tmpFiles, brokerEnv)
		}
	}
	if spec.native != nil {
		var scrub []string
		for _, account := range spec.native.accounts {
			scrub = append(scrub, account.agent.CredentialEnvKeys()...)
			for key := range account.seed.Env {
				scrub = append(scrub, key)
			}
		}
		for _, secret := range spec.native.secrets {
			scrub = append(scrub, secret.name) // the box gets the decoy below, never a real value from agents/env
		}
		clean, err := dropEnvNames(artifacts, envFile, scrub)
		if err != nil {
			return -1, err
		}
		if clean != envFile {
			tmpFiles = append(tmpFiles, clean)
			envFile = clean
		}
		if composeFile != "" {
			spec.native.services = composeServiceNames(composeFile)
		}
		nativeArgs, err := spec.native.agentArgs(artifacts, rt.IsApple())
		if err != nil {
			return -1, err
		}
		spec.ExtraArgs = append(spec.ExtraArgs, nativeArgs...)
		tmpFiles = append(tmpFiles, spec.native.publicFiles...)
		// SSL_CERT_FILE replaces Rust/OpenSSL's system roots. Compose the
		// run-local public CA with the image's normal trust store instead.
		spec.Cmd = nativeCACommand(spec.Cmd, len(spec.native.secrets) != 0)
	}

	if err := ctxStep(spec.Ctx, "sibling services"); err != nil {
		return -1, err
	}
	// Publish before starting sibling services or the workload. Fork-bound publication takes the
	// same lifecycle lock as rm/fresh/merge and validates the exact workspace generation, so either
	// the reservation wins and mutation refuses, or mutation wins and this launch fails closed.
	reviewServicesAttempted := false
	controllerServicesAttempted := false
	finish := func(code int, runErr error) (int, error) {
		var filesystemCleanup error
		if spec.filesystem != nil && filtered == nil && !filesystemClosed {
			var failure error
			filesystemCleanup, failure = retireFilesystem(spec.filesystem.close, sections, stopped)
			filesystemClosed = true
			if filesystemCleanup != nil {
				retainArtifacts = true
				runErr = errors.Join(runErr, failure)
				// Not a clean stop: a signalled run must not end as "stopped" with the box still there.
				teardownErr = filesystemCleanup
			}
		}
		// A review's stack is as disposable as its candidate: containers, network and volumes. It is
		// removed by its project label, because the gate under review may have deleted or broken the
		// compose file that `compose down` would have to read again.
		if reviewServicesAttempted {
			runErr = errors.Join(runErr, StopControllerServices(context.Background(), rt, spec.Repo, true))
		} else if controllerServicesAttempted && runErr != nil {
			runErr = errors.Join(runErr, StopControllerServices(context.Background(), rt, spec.Repo, false))
		}
		// A filtered run ends its activity only after exact runtime cleanup has
		// confirmed the workload is gone.
		if execution.ID != "" && filtered == nil && filesystemCleanup == nil {
			if cleanupErr := forkspace.EndExecution(spec.ActivityRepo, execution); cleanupErr != nil {
				ui.Warning("co:op could not finish recording this box's activity", cleanupErr.Error(),
					"Inspect what was recorded with coop tasks watch --json.")
			}
			execution = forkspace.ExecutionRecord{}
		}
		return code, runErr
	}
	if spec.ActivityKind != "" {
		if execution.ID == "" {
			if err := beginActivity(); err != nil {
				return finish(-1, err)
			}
		}
		if spec.Agent != "" || spec.ActivityLabel != "" {
			// Who works in the box, for coop status. It describes and decides nothing, so a box
			// whose facts could not be written still runs.
			_ = forkspace.WriteExecutionFacts(spec.ActivityRepo, executionFacts(cfg, spec, execution.ID))
			facts := execution.ID
			defer forkspace.RemoveExecutionFacts(spec.ActivityRepo, facts)
		}
		if filtered == nil {
			// As finish ends it: a filtered run's record ends only in its own teardown, once the
			// network cleanup has confirmed the workload gone.
			spec.lifeline.execution(spec.ActivityRepo, execution.ID)
		}
	}
	stepCtx := spec.Ctx
	if stepCtx == nil {
		stepCtx = context.Background()
	}
	// The filtered binding also covers a mount-only workload. Otherwise
	// use the daemon that admitted the kernel-protected box.
	helperDocker := filesystemBinding
	if helperDocker == nil && admission != nil {
		helperDocker = admission.docker
	}
	helperRT := rt
	if helperDocker != nil && (spec.Cache || earlyTasks == nil && spec.TaskTools != nil) {
		helperRT, err = helperDocker.HelperRuntime(stepCtx)
		if err != nil {
			return finish(-1, err)
		}
	}
	if !rt.AppleReady() {
		if err := ensurePrivateVolumes(stepCtx, rt, helperDocker, spec.helperImage(""), spec.executionWorkspace(), workdir, privateMounts); err != nil {
			return finish(-1, err)
		}
	}
	prepareCache := func() error {
		if spec.Cache && !rt.IsApple() {
			ensureCacheVolume(stepCtx, helperRT, spec.cacheVolume, spec.cacheOwner, spec.isolatedPool != "")
		}
		return nil
	}
	if dockerGate != nil && spec.TaskTools == nil {
		// Overlap the relay with cache setup. A raw shell should still be
		// usable if the optional relay is unavailable. Explicit checks require it.
		if relayErr := together(stepCtx, prepareCache, func() error { return startTasks(stepCtx, helperRT, nil) }); relayErr != nil {
			if stepCtx.Err() != nil || requiresGateRelay(spec) {
				return finish(-1, relayErr)
			}
			ui.Warning("The host gate queue is unavailable", relayErr.Error(), "This box will use the project's gate lock files.")
			spec.taskVolume = ""
			if filtered != nil {
				filtered.taskVolume = ""
			}
			if err := os.WriteFile(spec.gateSlotFile, []byte(GateSlotScript()), 0755); err != nil {
				return finish(-1, err)
			}
		}
	} else {
		_ = prepareCache()
	}
	// The socket must be listening before the workload starts. Every channel
	// helper is labeled with the already published execution it serves.
	if earlyTasks != nil {
		if err := earlyTasks.admit(channel); err != nil {
			return finish(-1, err)
		}
	} else if spec.TaskTools != nil && !rt.IsApple() {
		if err := startTasks(stepCtx, helperRT, spec.TaskTools); err != nil {
			return finish(-1, err)
		}
	}
	// Keep the original command visible to the gate relay and leave
	// explicitly supplied images in charge of their own command line.
	if sections.on && cfg.ImageOverride == "" {
		spec.Cmd = gitIdentityCommand(spec, cfg.BaseImage)
	}
	if filtered != nil {
		// Publication and the services were decided when the launch was prepared, so the agent's
		// note is written now, before its files are mounted.
		if err := appendInstructionNote(noteMounts, filteredServicesNote(filtered.preparedServices, launchServePlan(cfg, spec, filtered, hostPortFree))); err != nil {
			return finish(-1, err)
		}
		if err := appendInstructionNote(noteMounts, usesNote(usesEnv, filtered.uses)); err != nil {
			return finish(-1, err)
		}
		noticeProjectLimits(cfg, p.Box, spec)
		options := assembleOptions(cfg, rt.SupportsInit(), spec, mounts, decoy.Name(), decoyDir, workdir, mode, rawMCP,
			mcpMounts, consultMounts, gitMounts, instructionMounts, synthMounts, "", envFile, boxLimits(cfg, rt, daemonMemory)...)
		options, capturedEnv, err := captureRequiredMCPEnv(options, requiredMCPEnv, artifacts)
		if err != nil {
			return finish(-1, err)
		}
		if capturedEnv != "" {
			tmpFiles = append(tmpFiles, capturedEnv)
		}
		if err := resolveMCPMounts(resolveMounts, capturedEnv); err != nil {
			return finish(-1, err)
		}
		generated := append([]string{decoy.Name()}, tmpFiles...)
		for _, mount := range synthMounts {
			generated = append(generated, mount.host) // includes exact fallback-file leaves
		}
		generatedDirs := append([]string{decoyDir}, tmpDirs...)
		revalidateMounts := func() error {
			return filtered.validateMountsContext(spec.Ctx, options, generated, generatedDirs)
		}
		if err := revalidateMounts(); err != nil {
			return finish(-1, err)
		}
		filtered.mountRevalidate = func() error {
			if err := revalidateMounts(); err != nil {
				return err
			}
			return fallback.revalidate(stepCtx, cfg)
		}
		// The launch starts the approved services once its gateway runs, just before the box, so
		// they are named here, ahead of the box, as an open launch names the ones it starts.
		if prepared := filtered.preparedServices; prepared != nil && prepared.joinedIDs == nil {
			sections.servicesWithBox(prepared.names)
			if !sections.on && !spec.Quiet {
				ui.Note("Starting project services (%s)", filepath.Base(composeFile))
			}
		}
		sections.announceServePlan(filtered.servePlan, p.Serve)
		sections.starting()
		code, launchErr := filtered.launch(spec.Ctx, spec, options, stdin, stdout, stderr)
		if started = filtered.started(); started {
			// The reason is only knowable here; the sentence it feeds prints from the teardown
			// above, once the box this process owns is actually gone.
			stopped = stopReason(code, launchErr, interrupt)
			// Announce before deferred credential revocation and owned resource cleanup.
			sections.stopping()
		}
		return finish(code, launchErr)
	}
	// Bring sibling services up first, so the box can reach them by name. Every launch path —
	// agent, ACP, loop, and fork — funnels through box.Run, so this one call covers
	// them all. Gated like the network join below (on the services net, online, compose-capable
	// runtime) plus COOP_AUTO_UP. Idempotent; progress goes to stderr (never stdout, which may
	// carry ACP/JSON) and only when not Quiet. A failure warns and the session continues, except a
	// loop's refused file and a review or controller stack, which stop the launch.
	var servicePorts []ServicePort
	serviceCtx := spec.Ctx
	if serviceCtx == nil {
		serviceCtx = context.Background()
	}
	if grantedCompose != nil {
		serviceCtx = context.WithValue(serviceCtx, controllerComposeDefinitionKey{}, grantedCompose)
	}
	if spec.ControllerRuntime != nil {
		serviceCtx = context.WithValue(serviceCtx, controllerServiceJobKey{}, spec.ControllerRuntime.JobDigest)
	}
	serviceCtx = context.WithValue(WithUsesEnvironment(serviceCtx, usesEnv), boxLaunchStartKey{}, true)
	stackSpec := spec.serviceLaunchSpec()
	serviceCtx = context.WithValue(stackSpec.serviceDefinitionContext(serviceCtx), isolatedServiceParentKey{}, stackSpec.gateMounts())
	services := serviceLaunchOutcome{state: servicesNotConfigured}
	if composeFile != "" {
		services.state = servicesUnknown
	}
	serviceNetwork := cfg.ServicesNet
	if spec.ControllerJob || serviceNetwork == "" || serviceOwner != "" || spec.Review && composeFile != "" {
		serviceNetwork = ComposeProjectFor(stackSpec.Repo, serviceOwner) + "_default"
	}
	servicesInspected := false
	// A controller review starts the review stack its candidate declares; ordinary auto-start leaves
	// reviews alone. Egress must be open: the stack's network carries the box's own traffic.
	reviewStack := spec.ControllerJob && spec.Review && p.Review.Compose != "" && composeFile != "" &&
		cfg.Egress == "open" && rt.SupportsCompose()
	controllerStack := spec.ControllerRuntime != nil && composeFile != "" && cfg.Egress == "open" && rt.SupportsCompose()
	if composeFile != "" && (autoUpServices(cfg, spec, rt) || reviewStack || controllerStack) {
		projectRepo := spec.ActivityRepo
		if projectRepo == "" {
			projectRepo = spec.Repo
		}
		if cf := composeFile; cf != "" {
			sections.servicesPreparing()
			if !sections.on && !spec.Quiet {
				ui.Note("Starting project services (%s)", filepath.Base(cf))
			}
			// Discard compose's own progress UI — it repaints with carriage returns and would overprint
			// the loop's live bar. coop's status line says what happened; `coop up` shows the live
			// output (and the real error) when you need to diagnose a failure. Service start validates
			// the file first, so a refusal (an unsafe compose an agent wrote) surfaces here without
			// running anything host-dangerous. Loop launches stop; direct launches keep their existing
			// continue-without-services behavior.
			var composeStderr bytes.Buffer
			servicesInspected = true
			reviewServicesAttempted = reviewStack || controllerStack && spec.Review
			controllerServicesAttempted = controllerStack
			var err error
			started, joined := joinOpenSessionServices(serviceCtx, rt, stackSpec, projectRepo, cf, serviceOwner, sections, privateRoots...)
			if !joined {
				startCtx, unlock, lockErr := beginServiceStart(serviceCtx, rt, serviceStartRepo(stackSpec, projectRepo), ComposeProjectFor(stackSpec.Repo, serviceOwner), stackSpec, sections)
				if lockErr != nil {
					return finish(-1, lockErr)
				}
				serviceCtx = startCtx
				if stackSpec.gateCheckout != nil {
					serviceCtx = context.WithValue(serviceCtx, gateServiceKey{}, stackSpec.gateCheckout)
				}
				serviceCtx = context.WithValue(serviceCtx, serviceCaseExposureKey{}, cfg.AllowCaseExposedSecrets)
				serviceCtx = context.WithValue(serviceCtx, markServiceDefinitionKey{}, spec.SupervisorID != "")
				if spec.ControllerRuntime != nil {
					serviceCtx = context.WithValue(serviceCtx, controllerServicesKey{}, spec.ControllerRuntime.serviceConfig(cfg))
					serviceCtx = context.WithValue(serviceCtx, controllerServiceBudgetKey{}, spec.ControllerRuntime.Runtime.MaxServices)
				}
				started, err = startServicesFileContext(serviceCtx, rt, stackSpec.Repo, cf, serviceOwner, serviceNetwork, runServiceLabels(stackSpec, serviceOwner), io.Discard, &composeStderr, spec.RepoReadOnly, !sections.loop, nil, nil, privateRoots...)
				unlock()
			}
			sections.serviceSecrets(started.hidden, cf)
			servicePorts = started.ports
			if stopped := ctxStep(serviceCtx, "the services were ready"); stopped != nil {
				return finish(-1, stopped) // stopping the wait is not a service that failed
			}
			if err != nil {
				var refused *ComposeRefused
				if sections.loop && errors.As(err, &refused) {
					sections.servicesRefused(err.Error())
					return finish(-1, ui.Reported(err))
				}
				if spec.Review || controllerStack || stackSpec.gateCheckout != nil && stackSpec.gateCheckout.stack != nil {
					detail := strings.TrimSpace(composeStderr.String())
					if detail != "" {
						err = fmt.Errorf("%w: %s", err, detail)
					}
					return finish(-1, fmt.Errorf("start required project services: %w", err))
				}
				sections.servicesFailed(boundedCause(composeStderr.String(), err), started.ports...)
				if !sections.on {
					if len(started.ports) > 0 {
						ui.Note("services: %v — continuing with observed service(s) %s (run 'coop up' to retry)", err, strings.Join(servicePortNames(started.ports), ", "))
					} else {
						ui.Note("services: %v — continuing without them (run 'coop up' to retry)", err)
					}
				}
				services = serviceLaunchOutcome{state: servicesFailed, err: err}
			} else {
				sections.services(started.names)
				services = serviceLaunchOutcome{state: servicesRunning}
			}
		}
	}

	if err := ctxStep(spec.Ctx, "network inspection"); err != nil {
		return finish(-1, err)
	}
	var appleServices *appleServiceScope
	networkName := ""
	if appleNetwork != nil {
		grants := serviceGrants(*appleNetwork)
		if err := checkServicesHaveRules(cfg, stackSpec, composeFile, grants); err != nil {
			return finish(-1, err)
		}
		if len(grants) > 0 {
			if spec.Login || composeFile == "" {
				return finish(-1, errors.New("approved services need a project Compose file"))
			}
			if !spec.ControllerJob && !spec.HandshakeOnly {
				if err := checkFilteredAutoUp(cfg, grants); err != nil {
					return finish(-1, err)
				}
			}
			approval, err := spec.CapturedEgress.Store.ServiceApproval(spec.CapturedEgress.Project, grants)
			if err != nil {
				return finish(-1, err)
			}
			disposable := serviceOwner == "" || stackSpec.gateCheckout != nil && !editorDraft
			if serviceOwner == "" {
				serviceOwner = "filtered-" + newAppleLaunchID()
			}
			projectName := ComposeProjectFor(stackSpec.Repo, serviceOwner)
			bound, err := rt.FreezeCompose(stepCtx)
			if err != nil {
				return finish(-1, err)
			}
			extra, err := appleProtected(stepCtx, bound)
			if err != nil {
				return finish(-1, err)
			}
			spec.appleMeter, err = networkgateway.NewAppleMeter(networkview.Snapshot{}, *appleNetwork, extra...)
			if err != nil {
				return finish(-1, err)
			}
			appleServices = &appleServiceScope{protected: extra, approval: approval, policy: *appleNetwork, meter: spec.appleMeter}
			appleServices.own(bound, projectName, disposable)
			spec.appleServices = appleServices
			if spec.lifeline != nil {
				_, daemon := bound.ComposeBinding()
				spec.lifeline.send("apple-stack " + daemon + " " + projectName + " " + appleServices.launch)
			}
			networkName = projectName + "_" + appleServices.launch[:12]
			defer func() {
				if appleServices != nil {
					cleanupErr := appleServices.cleanup()
					if cleanupErr != nil && stackSpec.gateCheckout != nil {
						stackSpec.gateCheckout.retain = true
					}
					teardownErr = errors.Join(teardownErr, cleanupErr)
					result = errors.Join(result, cleanupErr, appleServices.meter.Close())
				}
			}()
			ctx := context.WithValue(serviceCtx, appleFilteredStack{}, appleServices)
			start, err := startServicesFileContext(ctx, bound, stackSpec.Repo, composeFile, serviceOwner, networkName, runServiceLabels(stackSpec, serviceOwner), io.Discard, stderr, spec.RepoReadOnly, false, nil, grantedServices(grants), privateRoots...)
			if err != nil {
				return finish(-1, err)
			}
			sections.services(start.names)
			services.state = servicesRunning
			spec.ExtraArgs = append(spec.ExtraArgs, filteredServiceEnv(composeFile, stackSpec, grants)...)
		}
	}
	if cfg.Egress == "open" && (spec.Network || reviewStack || controllerStack) && rt.Silent("network", "inspect", serviceNetwork) {
		networkName = serviceNetwork
	}
	if controllerStack && networkName == "" {
		return finish(-1, errors.New("required project services network is unavailable"))
	}
	if open != nil && !rt.AppleReady() {
		// Its address exists only once it runs, so the helper starts here — on the box's own network,
		// after every host artifact — and the box finds it through a hosts entry.
		defer func() {
			if err := open.stop(rt); err != nil {
				ui.Warning("co:op could not remove this box's MCP credential broker", err.Error(),
					"It holds this run's MCP secrets; remove it with: docker rm -f "+open.name())
			}
		}()
		brokerCtx := spec.Ctx
		if brokerCtx == nil {
			brokerCtx = context.Background()
		}
		network := openBrokerNetwork(networkName, cfg.ExtraRunArgs, spec.ExtraArgs)
		if err := open.start(brokerCtx, cfg, rt, spec.Repo, artifacts.parent, network, ownerLabels(spec), sections.brokerImage, privateRoots...); err != nil {
			return finish(-1, err)
		}
		spec.ExtraArgs = append(spec.ExtraArgs, open.hostArgs()...)
	}

	var forwards []string
	// Sidecar discovery + same-URL forwarders: whenever the box will join the services network,
	// tell it each expose'd sidecar's stable per-workspace host URL (COOP_SERVICE_<NAME>_URL) and
	// hand coop-entry the mappings (COOP_FORWARD) so localhost:<hostport> reaches the sidecar from
	// inside the box identically to the host browser. Gated like the network join, not on auto-up —
	// the services may already be running from `coop up`. A skipped start gets a fresh bounded
	// ownership/state/health/binding observation; config alone never becomes an advertised URL.
	if networkName != "" && (!rt.IsApple() || appleNetwork == nil && !controllerStack) {
		if cf := composeFile; cf != "" {
			if !servicesInspected {
				var observeErr error
				servicePorts, observeErr = discoverObservedServicePorts(serviceCtx, rt, stackSpec.Repo, cf, serviceOwner, serviceNetwork, spec.RepoReadOnly, privateRoots...)
				if observeErr != nil {
					services.err = errors.Join(services.err, observeErr)
				}
				if len(servicePorts) > 0 {
					services.state = servicesObserved
					sections.servicesObserved(servicePorts)
				}
			}
			if svc := servicePorts; len(svc) > 0 {
				forwards = append(forwards, forwardEnv(svc))
				spec.ExtraArgs = append(spec.ExtraArgs, serviceURLEnv(svc)...)
			}
		}
	}
	// Decide each serve port ONCE, so the note below and the publish arguments agree, then tell the
	// agent what this box actually got. The instruction files exist but are not mounted yet; the
	// sidecars simply start after they are assembled, so their facts are appended here.
	var releaseServePublish func()
	publishConfig := cfg
	if appleNetwork != nil && appleGuard != nil && spec.Serve {
		if err = checkFilteredServePorts(spec.servePorts, appleNetwork.TLSPorts()); err != nil {
			return finish(-1, err)
		}
		publishConfig = cfg.Clone()
		publishConfig.Egress = "open" // Only the port reservation needs the open-box planner. The VM stays filtered.
	}
	spec.servePlan, releaseServePublish = claimedLaunchServePlan(publishConfig, spec, filtered, hostPortFree, forkspace.ClaimServePublish)
	defer releaseServePublish() // after the box is gone, and with it the host ports it bound
	// uses: variables, and a forwarder per producer port over the pair networks (uses_network.go), so
	// the box reaches another project's dev server at the localhost URL the host browser uses. The box
	// joins them below, where each kind of open launch can. The same networks reach this project's
	// own dev server in the box that holds its serve ports (own_serve.go).
	var uses usesLinks
	var usesBinding *runtime.Docker
	if cfg.Egress == "open" && !spec.HandshakeOnly && !spec.ControllerJob {
		uses.own = ownServeFor(spec.serveWorkspace(), spec.servePorts, spec.servePlan, false, spec.Serve)
		uses.own.session = spec.SupervisorID
	}
	if cfg.Egress == "open" && rt.IsDocker() && !spec.HandshakeOnly && !spec.ControllerJob &&
		(len(usesEnv.Reach) > 0 || len(stableServePorts(spec.servePlan)) > 0 || len(uses.own.reach) > 0 || len(uses.own.standby) > 0) {
		planCtx, stopPlan := context.WithTimeout(serviceCtx, time.Minute)
		endpoint, daemon := rt.ComposeBinding()
		if usesBinding, err = runtime.BindDockerForSetup(planCtx, rt, endpoint, daemon); err != nil {
			ui.Warn("uses: this box can't reach other projects' dev servers, or serve the projects that use it: %s", ui.SafeInline(firstErrorLine(err)))
		} else {
			defer usesBinding.Close()
			uses = planUsesLinks(planCtx, usesBinding, usesEnv, spec.serveWorkspace(), stableServePorts(spec.servePlan), uses.own)
			defer uses.release() // once the box has ended, so coop down can remove the networks
		}
		stopPlan()
	}
	if rt.AppleReady() && (cfg.Egress == "open" || appleNetwork != nil) && !spec.ControllerJob && !spec.HandshakeOnly {
		uses.own = ownServeFor(spec.serveWorkspace(), spec.servePorts, spec.servePlan, appleNetwork != nil, spec.Serve)
		spec.appleUses, err = planAppleUses(stepCtx, rt, usesEnv, spec.serveWorkspace(), &uses)
		if err != nil {
			return finish(-1, err)
		}
	}
	usesArgs, usesForwards := usesRunArgs(usesEnv, uses)
	spec.ExtraArgs = append(spec.ExtraArgs, usesArgs...)
	if forwards = append(forwards, usesForwards...); len(forwards) > 0 {
		spec.ExtraArgs = append(spec.ExtraArgs, "-e", "COOP_FORWARD="+strings.Join(forwards, ","))
	}
	if err := appendInstructionNote(noteMounts, usesNote(usesEnv, uses)); err != nil {
		return finish(-1, err)
	}
	// A box `docker run` starts is named, so the uses: networks join that box and no other.
	var usesBox runtime.DockerRef
	if !uses.empty() && spec.native == nil && spec.filesystem == nil {
		var named []string
		usesBox, named = usesBoxRef()
		spec.ExtraArgs = append(spec.ExtraArgs, named...)
	}
	joined := networkName != ""
	if err := appendInstructionNote(noteMounts, servicesNote(services, servicePorts, joined, spec.servePlan)); err != nil {
		return finish(-1, err)
	}
	runPlain, runCancelable, removeCanceled := rt.Run, rt.RunInterruptible, rt.RemoveByLabel
	volumeReader := volumeExposureReader(rt.ExistingNamedVolumeExposure)
	var draftDocker *runtime.Docker
	if spec.filesystem != nil {
		volumeReader = spec.filesystem.docker.ExistingNamedVolumeExposure
	} else if g := spec.gateCheckout; g != nil && g.draft != nil && rt.IsDocker() && spec.native == nil {
		// This launch has no namespace owner to bind the Docker client.
		// Use the daemon recorded before the draft was made available.
		owner := g.draft.record.Owner
		draftDocker, err = runtime.BindDockerForSetup(nativeCtx, rt, owner[0], owner[1])
		if err != nil {
			return finish(-1, err)
		}
		defer draftDocker.Close()
		runPlain = func(in io.Reader, out, errOut io.Writer, args ...string) (int, error) {
			return draftDocker.RunWorkload(context.Background(), in, out, errOut, args...)
		}
		runCancelable = draftDocker.RunWorkloadInterruptible
		removeCanceled = func(ctx context.Context, key, value string) (int, error) {
			return draftDocker.RemoveByLabels(ctx, map[string]string{LabelKey: LabelBox, key: value})
		}
		volumeReader = draftDocker.ExistingNamedVolumeExposure
	}
	var appleDir, appleLaunch string
	if rt.AppleReady() {
		// A run that skips Apple admission has no guard to hold its network rules. Refuse it
		// here: the steps below would otherwise use the missing guard and crash.
		if appleNetwork != nil && appleGuard == nil {
			return finish(-1, errors.New("this run cannot use restricted networking with Apple's container runtime"))
		}
		appleLaunch = newAppleLaunchID()
		if networkName != "" || needsAppleIP(appleNetwork) {
			var hosts map[string]string
			if networkName != "" {
				hosts, err = appleServiceHosts(stepCtx, rt, stackSpec.Repo, composeFile, serviceOwner, networkName)
				if err != nil {
					return finish(-1, err)
				}
			}
			if appleNetwork != nil {
				var concrete map[string]string
				if appleServices != nil {
					concrete = appleServices.addresses
					for name, expected := range concrete {
						if hosts[name] != expected {
							return finish(-1, errors.New("approved service address changed before network admission"))
						}
					}
				}
				if err = appleGuard.firewall(stepCtx, rt, *appleNetwork, networkName, concrete); err != nil {
					return finish(-1, err)
				}
				spec.appleNIC = networkName
				if spec.appleNIC == "" {
					spec.appleNIC = "default"
				}
			}
			path, e := appendAppleHosts(&spec, artifacts.parent, hosts)
			if e != nil {
				return finish(-1, e)
			}
			if path != "" {
				tmpFiles = append(tmpFiles, path)
			}
		}
		if spec.Serve && appleGuard != nil {
			var mappings []applePort
			for _, port := range spec.servePlan {
				spec.ExtraArgs = append(spec.ExtraArgs, "-e", fmt.Sprintf("COOP_SERVE_URL_%d=http://localhost:%d", port.Port, port.Host))
				if port.Published {
					mappings = append(mappings, applePort{host: port.bound(), guest: port.Port})
				}
			}
			if len(mappings) > 0 {
				publisher, e := appleGuard.publisher(mappings)
				if e != nil {
					return finish(-1, e)
				}
				defer publisher.close()
				if err := publisher.grantUses(appleGuard, spec.serveWorkspace(), appleNetwork != nil); err != nil {
					return finish(-1, err)
				}
				life, stop := context.WithCancel(stepCtx)
				defer stop()
				go publisher.serve(life)
			}
			spec.Serve = false // Apple owns the loopback listeners.
		}
		if rt.AppleReady() && spec.ssh.active() {
			if appleGuard == nil {
				return finish(-1, errors.New("SSH needs Apple VM admission"))
			}
			appleGuard.policy.SSH = true
		}
		if appleGuard != nil {
			if appleNetwork != nil {
				// Even a VM with only loopback needs to account for denied lookups.
				// No network interface or TLS grant is added for DNS.
				spec.ExtraArgs = append(spec.ExtraArgs, "--dns", "127.0.0.53")
				if spec.appleNIC == "" {
					rules, e := networkgateway.AppleRules(*appleNetwork, nil, nil)
					if e != nil {
						return finish(-1, e)
					}
					appleGuard.policy.Rules = rules
				}
				appleGuard.policy.Direct = true
				appleGuard.policy.Observe = !spec.CapturedEgress.appleSmoke && !spec.HandshakeOnly
			}
			options, err := appleGuard.launchOptions()
			if err != nil {
				return finish(-1, err)
			}
			spec.ExtraArgs = append(spec.ExtraArgs, options...)
			tmpDirs = append(tmpDirs, appleGuard.dir)
		}
		if appleNetwork != nil {
			spec.ExtraArgs = append(spec.ExtraArgs, "--user", boxAgentIdentity().user())
			remove, err := pinAppleImage(stepCtx, rt, &spec, appleLaunch)
			if err != nil {
				return finish(-1, err)
			}
			appleGuard.releaseClient = remove
			if spec.CapturedEgress.appleSmoke || spec.HandshakeOnly {
				spec.appleMeter, err = networkgateway.NewAppleMeter(networkview.Snapshot{}, *appleNetwork, appleGuard.protected...)
				if err != nil {
					return finish(-1, err)
				}
				defer func() { result = errors.Join(result, spec.appleMeter.Close()) }()
			} else {
				execution, err := appleGuard.observe(stepCtx, rt, &spec, *appleNetwork)
				if err != nil {
					return finish(-1, err)
				}
				defer func() {
					// Settlement owns the stack now. Do not retire a service
					// until the agent with access to its address is gone.
					appleServices = nil
					cleanupErr := execution.finish(rt, stepCtx.Err() != nil, result)
					if cleanupErr != nil {
						result = errors.Join(result, cleanupErr)
						teardownErr = errors.Join(teardownErr, cleanupErr)
						return
					}
					sections.networkResult(execution.record, *appleNetwork, spec.OnNetworkReport, execution.record.WorkloadStarted, stopped)
				}()
			}
		}
		if len(privateMounts) > 0 || spec.isolatedPool != "" {
			owner := spec.executionWorkspace()
			if spec.isolatedPool != "" {
				owner = spec.cacheOwner
			}
			spec.ExtraArgs = append(spec.ExtraArgs, "--label", LabelPrivateCheckout+"="+applePrivateName(owner))
		}
		spec.ExtraArgs = append(spec.ExtraArgs, appleRunArgs(spec, appleLaunch)...)
	}
	if rt.IsApple() && (spec.appleGateCache != "" || len(spec.appleUses) > 0 || spec.native != nil || spec.TaskTools != nil || spec.ssh.active() || open != nil || appleNetwork != nil) {
		var cleanup func()
		appleDir, cleanup, err = startAppleBridge(stepCtx, &spec, appleNetwork, open, artifacts.parent)
		if err != nil {
			return finish(-1, err)
		}
		defer cleanup()
	} else if spec.native != nil && filtered == nil {
		cfg = cfg.Clone()
		var ownerOptions, extraOwner []string
		var configuredNetwork, requestedNetwork string
		cfg.ExtraRunArgs, ownerOptions, configuredNetwork, err = nativeNetworkOptions(cfg.ExtraRunArgs)
		if err != nil {
			return finish(-1, err)
		}
		spec.ExtraArgs, extraOwner, requestedNetwork, err = nativeNetworkOptions(spec.ExtraArgs)
		if err != nil {
			return finish(-1, err)
		}
		ownerOptions = append(ownerOptions, extraOwner...)
		ownerOptions = append(ownerOptions, spec.native.pinArgs()...)
		ownerNetwork := configuredNetwork
		if requestedNetwork != "" {
			ownerNetwork = requestedNetwork
		}
		if networkName != "" {
			ownerNetwork = networkName
		}
		for _, port := range spec.servePlan {
			if port.Published {
				ownerOptions = append(ownerOptions, "-p", fmt.Sprintf("127.0.0.1:%d:%d", port.bound(), port.Port))
			}
		}
		owner, startErr := startNativeOpen(nativeCtx, cfg, rt, spec.native, ownerNetwork, ownerOptions, ownerLabels(spec), sections.brokerImage)
		if owner != nil {
			defer func() {
				if err := owner.close(); err != nil {
					retainArtifacts = true
					result = errors.Join(result, fmt.Errorf("native broker cleanup unconfirmed; retained private run state at %s (owner %s): %w", artifacts.parent, owner.ref.ID, err))
				}
			}()
		}
		if startErr != nil {
			return finish(-1, startErr)
		}
		// On the mount backend the namespace owner may be the first
		// bound client. Size both mounts and the relay for that daemon.
		machine := owner.docker.Capacity(nativeCtx)
		daemonMemory = machine.Memory
		cfg = spec.bindDockerLimits(nativeCtx, cfg, p.Box, dockerGate, machine)
		spec.nativeNamespace = owner.ref.ID
		// The broker owns the box's network, so the ports were published on it, not by appendPublish,
		// and it joins the uses: networks.
		uses.join(nativeCtx, owner.docker, owner.ref)
		if spec.filesystem != nil && (spec.filesystem.docker.Endpoint() != owner.docker.Endpoint() || spec.filesystem.docker.Info().ID != owner.docker.Info().ID) {
			return finish(-1, errors.New("docker daemon changed after filesystem admission"))
		}
		// The box starts on the owner's bound daemon, which need not be the one probed above.
		if err := recordRunDaemon(artifacts.runDir, owner.docker.Info().ID); err != nil {
			return finish(-1, err)
		}
		runPlain = func(in io.Reader, out, errOut io.Writer, args ...string) (int, error) {
			return owner.docker.RunWorkload(context.Background(), in, out, errOut, args...)
		}
		runCancelable = owner.docker.RunWorkloadInterruptible
		removeCanceled = func(ctx context.Context, key, value string) (int, error) {
			return owner.docker.RemoveByLabels(ctx, map[string]string{LabelKey: LabelBox, key: value})
		}
		volumeReader = owner.docker.ExistingNamedVolumeExposure
	}

	// networkName is the exact service network already inspected above. An unavailable network
	// withholds both the join and every in-box service URL/forwarder derived from it.

	if err := ctxStep(spec.Ctx, "argument assembly"); err != nil {
		return finish(-1, err)
	}
	if rt.AppleReady() && (cfg.NoNewPrivileges || appleNetwork != nil) {
		spec.Cmd = append([]string{"/usr/bin/setpriv", "--no-new-privs", "--"}, spec.Cmd...)
	}
	if appleDir != "" && spec.SuperviseDescendants {
		// Start the bridge outside provider supervision. Apply setpriv first
		// when required, without giving a project-selected launcher control.
		spec.ExtraArgs = append(spec.ExtraArgs, "--entrypoint", spec.Cmd[0])
		spec.Cmd = spec.Cmd[1:]
	}
	limits := boxLimits(cfg, rt, daemonMemory)
	args := assembleArgs(cfg, rt.SupportsInit(), spec, mounts, decoy.Name(), decoyDir, workdir, mode, rawMCP, mcpMounts, consultMounts, gitMounts, instructionMounts, synthMounts, networkName, envFile, limits...)
	optionEnd := len(args) - len(spec.Cmd) - 1
	options, capturedEnv, err := captureRequiredMCPEnv(args[:optionEnd], requiredMCPEnv, artifacts)
	if err != nil {
		return finish(-1, err)
	}
	if capturedEnv != "" {
		tmpFiles = append(tmpFiles, capturedEnv)
	}
	if err := resolveMCPMounts(resolveMounts, capturedEnv); err != nil {
		return finish(-1, err)
	}
	args = append(options, args[optionEnd:]...)
	networkState, err := NetworkStatePath()
	if err != nil {
		return finish(-1, err)
	}
	finalOptions := args[2 : len(args)-len(spec.Cmd)-1]
	allowedSources := make(map[string]bool, 2+len(tmpFiles)+len(tmpDirs))
	for _, source := range append(append([]string{decoy.Name(), decoyDir}, tmpFiles...), tmpDirs...) {
		allowedSources[source] = true
	}
	allowedEnvFiles := map[string]bool{}
	for _, source := range []string{envFile, capturedEnv} {
		if source != "" {
			allowedEnvFiles[source] = true
		}
	}
	authorityAllow := authorityMountAllowlist{
		sources: allowedSources, envFiles: allowedEnvFiles, sourceTrees: tmpDirs,
		privateRoots: []string{artifacts.parent}, volumes: spec.ssh.ownVolumes(),
	}
	if channel != nil && spec.taskVolume != "" {
		if authorityAllow.volumes == nil {
			authorityAllow.volumes = map[string]bool{}
		}
		authorityAllow.volumes[spec.taskVolume] = true
	}
	if appleDir != "" {
		authorityAllow.privateRoots = append(authorityAllow.privateRoots, appleDir)
	}
	authorityAllow, err = protectRunPrivateState(authorityConfig, spec, authorityAllow)
	if err != nil {
		return finish(-1, err)
	}
	activityRepo := spec.ActivityRepo
	if activityRepo == "" {
		activityRepo = spec.Repo
	}
	unlockMounts, err := enterAuthorityMountWindow(spec.Ctx, activityRepo, spec.serviceLaunchSpec().Repo, sections, func() error {
		if err := validateAuthorityMounts(spec.Ctx, spec, finalOptions, networkState, volumeReader, authorityAllow); err != nil {
			return err
		}
		return fallback.revalidate(stepCtx, cfg)
	})
	if err != nil {
		return finish(-1, err)
	}
	if spec.HandshakeOnly {
		// As in a filtered launch: this box can replace no project path, and what it holds prompts
		// for may be this window closing.
		unlockMounts()
	} else {
		defer spec.noteLaunchHeld(activityRepo, unlockMounts)()
	}
	if spec.filesystem != nil {
		if err := recordRunDaemon(artifacts.runDir, spec.filesystem.docker.Info().ID); err != nil {
			return finish(-1, err)
		}
	} else if spec.native == nil {
		// A native box starts on its owner's bound daemon, recorded above; this one starts through
		// the runtime CLI, on whichever daemon the current Docker context selects by now.
		var machine runtime.Machine
		if draftDocker != nil {
			machine = draftDocker.Capacity(nativeCtx)
			err = recordRunDaemon(artifacts.runDir, draftDocker.Info().ID)
		} else {
			machine, err = recordDaemonAtStart(spec.Ctx, rt, artifacts.runDir)
		}
		if err != nil {
			return finish(-1, err)
		}
		if rt.IsDocker() {
			before := appendGateTmpfs(limits, spec.gateTmpfs)
			cfg = spec.bindDockerLimits(nativeCtx, cfg, p.Box, dockerGate, machine)
			after := appendGateTmpfs(boxLimits(cfg, rt, machine.Memory), spec.gateTmpfs)
			if err := replaceDockerLimits(finalOptions, before, after); err != nil {
				return finish(-1, err)
			}
		}
	}
	noticeProjectLimits(cfg, p.Box, spec)
	if spec.ownDownloads != "" {
		sections.ownDownloads(usedDownloads(spec.cacheVolume), spec.ownDownloads, spec.Quiet || spec.Batch)
	}
	// The launch boundary: everything above is host work, everything below is the provider's.
	// A caller that clocks the provider starts counting HERE, never from Run's entry — an early
	// return above launched nothing, so it signals nothing.
	if spec.OnRuntimeLaunch != nil {
		spec.OnRuntimeLaunch()
	}
	sections.announceServePlan(spec.servePlan, p.Serve)
	sections.starting()
	if spec.filesystem != nil {
		if spec.native == nil { // a native box shares its owner's namespace, which joined above
			spec.filesystem.uses = uses
		}
		code, runErr := spec.filesystem.run(spec.Ctx, spec.filesystem.workloadImage, spec.Cmd, finalOptions, stdin, stdout, stderr, func() error { started = true; return nil })
		if interrupt.exitCode() != 0 && errors.Is(runErr, context.Canceled) {
			runErr = interruptedRun{} // the stop line names the signal; the cancellation is not a second fault
		}
		if started {
			// Coop removes this box itself, as it does a filtered one: cleanup is announced now, and
			// finish names the stop once the removal is confirmed.
			stopped = stopReason(code, runErr, interrupt)
			sections.stopping()
		}
		return finish(code, runErr)
	}
	if usesBox.Name != "" {
		defer uses.attachWhenRunning(serviceCtx, usesBinding, usesBox)()
	}
	if appleLaunch != "" {
		// Keep the controlling terminal for interactive prompts but own cleanup
		// when only the parent receives SIGTERM or the CLI exits first.
		code, runErr := appleGuard.run(stepCtx, func(ctx context.Context) (int, error) { return rt.RunContext(ctx, stdin, stdout, stderr, args...) })
		started = runErr == nil || stepCtx.Err() != nil
		if started {
			sections.stopping()
		}
		if stepCtx.Err() != nil || runErr != nil || code != 0 {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, cleanupErr := rt.RemoveByLabel(cleanupCtx, appleLaunchLabel, appleLaunch)
			if cleanupErr != nil {
				retainArtifacts = true
			}
			// Preserve any second error, including failure to reap the client.
			if joined, ok := runErr.(interface{ Unwrap() []error }); ok && stepCtx.Err() == context.Canceled && len(joined.Unwrap()) == 1 && joined.Unwrap()[0] == context.Canceled {
				runErr = interruptedRun{}
			}
			runErr = errors.Join(runErr, cleanupErr)
		}
		if started {
			stopped = stopReason(code, runErr, interrupt)
			if appleGuard == nil || appleGuard.execution == nil {
				sections.stopped(stopped)
			}
		}
		return finish(code, runErr)
	}
	// Both clients wait for --rm on a normal exit. A launch failure
	// has no stop to announce. Cancellation needs separate cleanup.
	finishClient := func(code int, runErr error) (int, error) {
		if started = runErr == nil; started {
			sections.stopped(stopReason(code, nil, nil))
		}
		return finish(code, runErr)
	}
	if spec.Ctx != nil {
		code, runErr := runCancelable(spec.Ctx, stdin, stdout, stderr, args...)
		if spec.Ctx.Err() == nil {
			return finishClient(code, runErr)
		}
		if spec.RunID == "" {
			// There is no exact box identity to remove. Leave the copies for
			// the orphan sweep once the daemon confirms no consumer remains.
			retainArtifacts = len(personalSaves) > 0
			return finish(code, runErr)
		}
		// Killing a Docker client does not guarantee its daemon-owned container exits.
		// The loop run id owns one box at a time, so remove that exact canceled box as a backstop.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, cleanupErr := removeCanceled(cleanupCtx, LabelRun, spec.RunID)
		if cleanupErr != nil {
			retainArtifacts = true
		}
		return finish(code, errors.Join(runErr, cleanupErr))
	}
	return finishClient(runPlain(stdin, stdout, stderr, args...))
}

// prepareBoxEnvFileWithMarkers picks the env file a run passes to the runtime. Credential scope: the
// shared env file is passed in, but a scoped run strips token keys for agents it has no business
// reading and for a provider whose selected named account must not be shadowed by its global env
// token (markers is profileMarkerSnapshot's answer for this run). Non-agent runtime vars always pass
// through; assembleArgs computes the same provider scope for the home mounts. tmp is the generated
// file the caller removes after the run ("" when the shared file is used as is, or none applies).
func prepareBoxEnvFileWithMarkers(cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps, projectEnv map[string]string, markers map[string]bool) (envFile, tmp string, err error) {
	userEnvFile := ""
	drop := envKeysOutsideScopeWithMarkers(cfg, credentialScope(cfg, spec), markers)
	if spec.native != nil {
		for _, account := range spec.native.accounts {
			for _, key := range account.agent.CredentialEnvKeys() {
				drop[key] = true
			}
		}
	}
	for _, name := range spec.hiddenMCPTokens {
		drop[name] = true
	}
	if spec.Homes && fileExists(cfg.EnvFile()) {
		userEnvFile = cfg.EnvFile()
	}
	if spec.Login || cfg.Egress == "none" {
		for _, name := range agents.Names() {
			if agent, ok := agents.Get(name); ok {
				for _, key := range agent.CredentialEnvKeys() {
					drop[key] = true
				}
			}
		}
	}
	switch {
	case len(projectEnv) > 0:
		p, err := writeComposedEnvFile(artifacts.parent, projectEnv, userEnvFile, drop)
		if err != nil {
			return "", "", fmt.Errorf("prepare project box env: %w", err)
		}
		return p, p, nil
	case userEnvFile != "" && len(drop) == 0:
		return userEnvFile, "", nil
	case userEnvFile != "":
		p, err := writeFilteredEnvFile(artifacts.parent, userEnvFile, drop)
		if err != nil {
			// Fail closed: if the peer keys can't be stripped, omit the env file
			// entirely rather than leak them into a scoped box.
			// Values are never echoed: the cause names the failure, not the keys it was filtering.
			ui.Warning("co:op's env file was not loaded", err.Error(), "")
			return "", "", nil
		}
		return p, p, nil
	}
	return "", "", nil
}

// validateMCPSourceIsolation rejects a configured source that traverses any directory this run
// mounts wholesale, then returns the resolved source the caller must snapshot. Exposing the mutable
// or not-yet-created authority through a repository, companion, or credential home would defeat
// that boundary; reopening the original spelling would reintroduce a parent-symlink race.
func validateMCPSourceIsolation(cfg *config.Config, spec RunSpec) (string, error) {
	return ResolveMCPSource(cfg.MCPFile, mcpSourceRoots(cfg, spec))
}

// mcpSourceRoots are the directories this run mounts wholesale, which no MCP source may traverse.
func mcpSourceRoots(cfg *config.Config, spec RunSpec) []MCPSourceRoot {
	roots := []MCPSourceRoot{{Kind: "mounted repository", Path: spec.Repo}}
	for _, companion := range spec.CompanionRepositories {
		roots = append(roots, MCPSourceRoot{Kind: "mounted companion repository", Path: companion.HostPath})
	}
	for _, m := range mountedWritables(cfg, spec) {
		roots = append(roots, MCPSourceRoot{Kind: "mounted " + m.Kind, Path: m.Host})
	}
	return roots
}

// loadedMCPSource is the configured MCP file a launch that loads it reads, proven isolated. A
// missing default file only means no servers, but a COOP_MCP_FILE that names no file is refused: a
// mistyped path would otherwise start every box without the servers it meant.
func loadedMCPSource(cfg *config.Config, spec RunSpec) (string, error) {
	source, err := validateMCPSourceIsolation(cfg, spec)
	if err != nil {
		return "", err
	}
	if cfg.MCPFileChosen() {
		if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("COOP_MCP_FILE names %q, which does not exist; fix the path or create the file", cfg.MCPFile)
		}
	}
	return source, nil
}

// MCPSourceRoot is a directory exposed wholesale to a less-trusted process. ResolveMCPSource rejects
// a source that starts in or traverses one of these roots, including through symlink and case
// aliases, so the authority can be neither changed nor disclosed through that exposure.
type MCPSourceRoot struct {
	Kind string
	Path string
}

// ResolveMCPSource proves that source does not overlap any exposed root, then returns the canonical
// endpoint that the caller must pass to mcp.ReadValidatedSnapshot. Reopening source itself would
// reintroduce the parent-symlink race this resolution closes.
func ResolveMCPSource(sourcePath string, roots []MCPSourceRoot) (string, error) {
	return resolveMCPSource(sourcePath, roots, false)
}

// resolveMCPSource is ResolveMCPSource that, with followLink, also takes a source whose last
// component is a symbolic link, such as a dotfiles link. That is for a file read only for the token
// names it spells: nothing is loaded from it, and the link's target and every path to it are held
// to the same roots.
func resolveMCPSource(sourcePath string, roots []MCPSourceRoot, followLink bool) (string, error) {
	source, err := resolveHostFileSource(sourcePath, "mcp.json", roots)
	if source.overlap != nil {
		return "", fmt.Errorf("mcp.json source %q is inside %s %q; move the file and set COOP_MCP_FILE to a path outside directories exposed to agents", sourcePath, source.overlap.Kind, source.overlap.Path)
	}
	if err != nil && !(followLink && source.link) {
		return "", err
	}
	return source.path, nil
}

// resolvePathTrace walks one absolute Unix path component by component and records each entry
// before following it. EvalSymlinks exposes only the endpoint; that loses an intermediate symlink
// such as /repo/bridge -> /outside, even though a boxed agent can retarget the bridge. The trace is
// therefore part of the containment proof, and the endpoint from this same walk is the only path
// the caller may reopen.
func resolvePathTrace(value string) (string, []string, error) {
	if !filepath.IsAbs(value) {
		return "", nil, fmt.Errorf("path %q is not absolute", value)
	}
	components := pathComponents(value)
	resolved := filepath.VolumeName(value) + string(filepath.Separator)
	traversed := make([]string, 0, len(components))
	links := 0
	for len(components) > 0 {
		component := components[0]
		components = components[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			traversed = append(traversed, resolved)
			continue
		}

		candidate := filepath.Join(resolved, component)
		traversed = append(traversed, candidate)
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			for _, remaining := range components {
				if remaining == ".." {
					return "", nil, fmt.Errorf("missing path %q is followed by a parent component", candidate)
				}
				if remaining == "" || remaining == "." {
					continue
				}
				candidate = filepath.Join(candidate, remaining)
				traversed = append(traversed, candidate)
			}
			return candidate, traversed, nil
		}
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if len(components) > 0 && !info.IsDir() {
				return "", nil, fmt.Errorf("path component %q is not a directory", candidate)
			}
			resolved = candidate
			continue
		}

		links++
		if links > 255 {
			return "", nil, errors.New("too many symbolic links")
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			resolved = filepath.VolumeName(target) + string(filepath.Separator)
		} else {
			resolved = filepath.Dir(candidate)
		}
		components = append(pathComponents(target), components...)
	}
	return filepath.Clean(resolved), traversed, nil
}

func pathComponents(value string) []string {
	volume := filepath.VolumeName(value)
	return strings.FieldsFunc(value[len(volume):], func(r rune) bool {
		return r == filepath.Separator
	})
}

// futurePathWithin uses inode identity whenever the mounted root exists, so alternate casing on a
// case-insensitive filesystem cannot evade containment. A future root has no inode yet; compare its
// cleaned components case-insensitively, which is conservative on case-sensitive filesystems.
func futurePathWithin(root, candidate string) (bool, error) {
	rootInfo, err := os.Stat(root)
	if errors.Is(err, syscall.ENOTDIR) {
		return false, nil // a non-directory root ancestor cannot expose a subtree
	}
	if errors.Is(err, os.ErrNotExist) {
		return pathComponentPrefix(root, candidate), nil
	}
	if err != nil {
		return false, err
	}
	probe := candidate
	for {
		info, statErr := os.Stat(probe)
		if statErr == nil {
			for {
				if os.SameFile(rootInfo, info) {
					return true, nil
				}
				parent := filepath.Dir(probe)
				if parent == probe {
					return false, nil
				}
				probe = parent
				info, statErr = os.Stat(probe)
				if statErr != nil {
					return false, statErr
				}
			}
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return false, statErr
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return false, statErr
		}
		probe = parent
	}
}

func pathComponentPrefix(root, candidate string) bool {
	rootVolume := filepath.VolumeName(root)
	candidateVolume := filepath.VolumeName(candidate)
	if !strings.EqualFold(rootVolume, candidateVolume) {
		return false
	}
	components := func(value, volume string) []string {
		value = strings.TrimPrefix(filepath.Clean(value)[len(volume):], string(filepath.Separator))
		if value == "" {
			return nil
		}
		return strings.Split(value, string(filepath.Separator))
	}
	rootParts := components(root, rootVolume)
	candidateParts := components(candidate, candidateVolume)
	if len(candidateParts) < len(rootParts) {
		return false
	}
	for index := range rootParts {
		if !strings.EqualFold(rootParts[index], candidateParts[index]) {
			return false
		}
	}
	return true
}

// MaxCompanionRepositories bounds the companion inventory one box may mount. Each entry becomes a
// bind mount and an env pair on the container argv, so the list is a real resource an untrusted
// caller would otherwise set. An inventory over the bound is REFUSED, never shortened to fit: a box
// silently missing repositories its caller believes it has is the worse failure.
const MaxCompanionRepositories = 64

func companionRepositoryMounts(
	repositories []CompanionRepository,
) ([]Mount, []companionRepositoryEnvironment, error) {
	if len(repositories) > MaxCompanionRepositories {
		return nil, nil, fmt.Errorf(
			"%d companion repositories exceeds the limit of %d",
			len(repositories), MaxCompanionRepositories,
		)
	}
	seen := make(map[string]bool, len(repositories))
	mounts := make([]Mount, 0, len(repositories))
	environment := make([]companionRepositoryEnvironment, 0, len(repositories))
	for _, repository := range repositories {
		if !ValidCompanionName(repository.Name) || seen[repository.Name] {
			return nil, nil, fmt.Errorf(
				"invalid or duplicate companion repository name %q",
				repository.Name,
			)
		}
		if repository.HostPath == "" || !filepath.IsAbs(repository.HostPath) ||
			filepath.Clean(repository.HostPath) != repository.HostPath {
			return nil, nil, fmt.Errorf(
				"companion repository %q must use an absolute clean host path",
				repository.Name,
			)
		}
		realPath, err := filepath.EvalSymlinks(repository.HostPath)
		if err != nil || realPath != repository.HostPath {
			return nil, nil, fmt.Errorf(
				"companion repository %q must name a real path",
				repository.Name,
			)
		}
		info, err := os.Stat(realPath)
		if err != nil || !info.IsDir() {
			return nil, nil, fmt.Errorf(
				"companion repository %q is not a directory",
				repository.Name,
			)
		}
		if !forkspace.ValidObjectID(repository.BaseCommit) {
			return nil, nil, fmt.Errorf(
				"companion repository %q has an invalid commit identity",
				repository.Name,
			)
		}
		seen[repository.Name] = true
		target := path.Join("/coop/repositories", repository.Name)
		mounts = append(mounts, Mount{
			Kind: Bind, Source: realPath, Target: target, RO: true,
		})
		environment = append(environment, companionRepositoryEnvironment{
			Name: repository.Name, Path: target,
			BaseCommit: repository.BaseCommit,
		})
	}
	return mounts, environment, nil
}

// ValidCompanionName reports whether a name fits the mounted companion namespace.
func ValidCompanionName(name string) bool {
	if name == "" || name == "primary" || len(name) > 48 {
		return false
	}
	for index, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			(index > 0 && (r == '-' || r == '_')) {
			continue
		}
		return false
	}
	return true
}

// repoReadOnlyPathMounts mounts each path read-only from a private snapshot under artifactParent.
// It also returns every directory it made, each snapshot's temporary parent and the tree inside it:
// Run removes them afterwards and admits them as generated directories in a filtered launch.
func repoReadOnlyPathMounts(ctx context.Context, repo, workdir string, paths []string, artifactParent string, subjectIDs []string) ([]Mount, []string, error) {
	subjects := make(map[string]bool, len(subjectIDs))
	for _, id := range subjectIDs {
		subjects[id] = true
	}
	return snapshotRepositoryPaths(ctx, repo, workdir, paths, artifactParent, func(_, rel string) bool { return skipReviewTaskBulk(rel, subjects) })
}

func snapshotRepositoryPaths(ctx context.Context, repo, workdir string, paths []string, artifactParent string, skip func(string, string) bool) ([]Mount, []string, error) {
	if artifactParent == "" {
		return nil, nil, errors.New("read-only repository paths require a private artifact directory")
	}
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve repository for read-only paths: %w", err)
	}
	repoResolved, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve repository for read-only paths: %w", err)
	}
	sources, err := openRepositorySources(repoResolved)
	if err != nil {
		return nil, nil, fmt.Errorf("open repository for read-only paths: %w", err)
	}
	defer sources.Close()
	seen := map[string]bool{}
	var mounts []Mount
	var snapshots []string
	fail := func(err error) ([]Mount, []string, error) {
		for _, dir := range snapshots {
			_ = os.RemoveAll(dir)
		}
		return nil, nil, err
	}
	for _, path := range paths {
		pathAbs, err := filepath.Abs(path)
		if err != nil {
			return fail(fmt.Errorf("resolve read-only repository path %q: %w", path, err))
		}
		rel, err := filepath.Rel(repoAbs, pathAbs)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return fail(fmt.Errorf("read-only repository path %q is not a real descendant of %q", path, repo))
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true
		current := repoAbs
		for _, component := range strings.Split(rel, string(filepath.Separator)) {
			current = filepath.Join(current, component)
			info, err := os.Lstat(current)
			if errors.Is(err, os.ErrNotExist) {
				return fail(fmt.Errorf(
					"read-only repository path %q does not exist; create the configured task queue before a repository-writable review",
					path,
				))
			}
			if err != nil {
				return fail(fmt.Errorf("inspect read-only repository path %q: %w", path, err))
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fail(fmt.Errorf("read-only repository path %q crosses a non-directory or symlink", path))
			}
		}
		target := filepath.Join(workdir, rel)
		resolved, err := filepath.EvalSymlinks(pathAbs)
		if err != nil {
			return fail(fmt.Errorf("resolve read-only repository path %q: %w", path, err))
		}
		resolvedRel, err := filepath.Rel(repoResolved, resolved)
		if err != nil || !filepath.IsLocal(resolvedRel) ||
			filepath.Clean(filepath.Join(repoResolved, rel)) != resolved {
			return fail(fmt.Errorf("read-only repository path %q escapes through a symlink", path))
		}
		source, policy, err := sources.openTree(rel)
		if err != nil {
			return fail(fmt.Errorf("open read-only repository path %q: %w", path, err))
		}
		snapshotParent, err := os.MkdirTemp(artifactParent, "coop-readonly-")
		if err != nil {
			_ = source.Close()
			return fail(fmt.Errorf("prepare read-only repository snapshot: %w", err))
		}
		snapshots = append(snapshots, snapshotParent)
		snapshot := filepath.Join(snapshotParent, "tree")
		copyErr := copySourceTreeContext(ctx, true, snapshot, source, policy, func(rel string) bool {
			return skip(path, rel)
		})
		copyErr = errors.Join(copyErr, source.Close())
		if errors.Is(copyErr, errSourceCopyEntries) {
			return fail(fmt.Errorf("task queue %s has more than %d files and folders for a review to copy, even without its backlog and the archive's artifacts; "+
				"move bulky files out of its live tasks", path, maxSourceCopyEntries))
		}
		if copyErr != nil {
			return fail(fmt.Errorf("snapshot read-only repository path %q: %w", path, copyErr))
		}
		// The tree is what mounts: unlisted, a filtered launch refuses it as a bind inside coop's
		// network records.
		snapshots = append(snapshots, snapshot)
		mounts = append(mounts, Mount{
			Kind: Bind, Source: snapshot, Target: target, RO: true,
		})
	}
	return mounts, snapshots, nil
}

// A review needs its exact subjects' durable evidence and the live tasks' current evidence, not
// disposable worktrees, the backlog drawer or the archive's bulk: those grow without bound and
// would exhaust the copy budget before the reviewer ever starts. Every archived task keeps its notes.
func skipReviewTaskBulk(rel string, subjects map[string]bool) bool {
	parts := strings.Split(rel, "/")
	if parts[0] == "xx_backlog" {
		return true
	}
	if len(parts) != 3 {
		return false
	}
	switch parts[0] {
	case "00_todo", "10_in_progress", "50_blocked", "99_done":
	default:
		return false
	}
	if parts[2] == "tmp" {
		return true
	}
	return parts[0] == "99_done" && !subjects[parts[1]] && !reviewTaskNotes[parts[2]]
}

// reviewTaskNotes are the small text files of a task folder (.agent/tasks/README.md).
var reviewTaskNotes = map[string]bool{"task.md": true, "spec.md": true, "state.md": true, "log.md": true, "decision.md": true}

func projectPolicyRepo(spec RunSpec) string {
	if spec.PolicyRepo != "" {
		return spec.PolicyRepo
	}
	return spec.Repo
}

// presetRoleMounts wires a preset's roles into the box and returns the mounts to add, the -e args
// to append to spec.ExtraArgs, and the temp files/dirs to clean up: the coop-delegate wrapper plus
// each delegate role's contract and COOP_DELEGATE_<ROLE>_* env; generated coop-<role> native
// subagents (mounted at the lead adapter's own user-level destination); and each consult role's
// persona + COOP_CONSULT_<ROLE>_* env. A run with no preset (or homes off) returns all-nil.
func presetRoleMounts(cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps) (mounts []extraMount, extraArgs, tmpFiles, tmpDirs []string, err error) {
	defer func() {
		if err == nil {
			return
		}
		for _, path := range tmpFiles {
			_ = os.Remove(path)
		}
		for _, path := range tmpDirs {
			_ = os.RemoveAll(path)
		}
	}()
	if !spec.Homes || spec.Preset == nil {
		return
	}
	// coop-delegate: a preset with a write-capable delegate role mounts the wrapper (on
	// PATH), one generated contract file per delegate role, and the COOP_DELEGATE_<ROLE>_*
	// env the wrapper resolves a role's target ladder/contract from — so the box needs no
	// YAML parser and the wrapper enforces commit:never / concurrent:never itself.
	delegates := spec.Preset.Delegates()
	if len(delegates) > 0 {
		p, writeErr := artifacts.writeFile(artifacts.parent, preset.DelegateWrapper())
		if writeErr != nil {
			err = fmt.Errorf("assemble delegate wrapper: %w", writeErr)
			return
		}
		tmpFiles = append(tmpFiles, p)
		if chmodErr := artifacts.chmod(p, 0o755); chmodErr != nil {
			err = fmt.Errorf("make delegate wrapper executable: %w", chmodErr)
			return
		}
		mounts = append(mounts, extraMount{p, preset.DelegateWrapperPath})
		for _, role := range delegates {
			key := preset.EnvKey(role.Name)
			dst := cfg.HomeInBox + "/.coop/delegate/" + role.Name + ".md"
			cp, writeErr := artifacts.writeFile(artifacts.parent, preset.RoleContract(&role))
			if writeErr != nil {
				err = fmt.Errorf("assemble delegate role %q contract: %w", role.Name, writeErr)
				return
			}
			tmpFiles = append(tmpFiles, cp)
			mounts = append(mounts, extraMount{cp, dst})
			extraArgs = append(extraArgs,
				"-e", "COOP_DELEGATE_"+key+"_CONTRACT="+dst,
				"-e", "COOP_DELEGATE_"+key+"_TARGETS="+resolvedRoleTargetList(cfg, &role),
			)
		}
	}

	// Native roles run in the lead's session as generated coop-<role> subagents (Run refused a lead
	// that cannot host them). Consult roles are wired role-addressed so `coop-consult <role>` runs
	// the role's agent on its model, with its persona if any.
	lead := spec.ConsultLead
	if ag, ok := agents.Get(lead); ok {
		support := ag.NativeSubagents()
		// The adapter renders its native-role files and owns their in-home destination. They mount
		// from a disposable read-only directory, separate from the repo's own live artifacts.
		if gen := generatedSubagentFiles(spec.Preset, support); len(gen) > 0 {
			// The mount replaces the lead home's own agents directory in the box, so the definitions
			// the user keeps there ride along — a `subagent:` reference among them — with a generated
			// role winning a name they share.
			home, homeErr := cfg.AgentSettingsDir(lead)
			if homeErr != nil {
				err = homeErr
				return
			}
			var own []genFile
			nested := map[string]personalFile{}
			if selected, e := cfg.NativeHome(lead); e == nil && selected == home {
				h, roleErr := selectedPersonalFolder(cfg, spec, lead)
				if roleErr != nil {
					err = roleErr
					return
				}
				roles, roleErr := h.read()
				if roleErr != nil {
					err = roleErr
					return
				}
				for _, name := range personalNames(roles.Files) {
					if filepath.Base(name) == name {
						own = append(own, genFile{name, string(roles.Files[name].Data)})
					} else {
						nested[name] = roles.Files[name]
					}
				}
			} else {
				own = ownAgentFiles(home, lead, support.HomeDir)
			}
			dir, assembleErr := artifacts.assembleAgentsDir(artifacts.parent, append(own, gen...))
			if assembleErr != nil {
				err = fmt.Errorf("assemble native roles for %s: %w", lead, assembleErr)
				return
			}
			tmpDirs = append(tmpDirs, dir)
			if err = seedPersonalFiles(dir, nested); err != nil {
				return
			}
			dst := strings.TrimRight(cfg.HomeInBox, "/") + "/" + strings.Trim(support.HomeDir, "/")
			mounts = append(mounts, extraMount{dir, dst})
		}
	}
	// Consult-wired roles: persona at ~/.coop/consult/<role>.md + the COOP_CONSULT_<ROLE>_*
	// env the wrapper resolves agent/model/persona from. coop-consult itself is mounted by Run
	// (a preset with consult-wired roles is consult-wired — leadInstructionMount); the roles'
	// agents join the credential scope (credentialScope).
	for _, role := range spec.Preset.ConsultRoles() {
		key := preset.EnvKey(role.Name)
		if body := preset.ConsultBody(&role); body != "" {
			dst := cfg.HomeInBox + "/.coop/consult/" + role.Name + ".md"
			cp, writeErr := artifacts.writeFile(artifacts.parent, body)
			if writeErr != nil {
				err = fmt.Errorf("assemble consult role %q persona: %w", role.Name, writeErr)
				return
			}
			tmpFiles = append(tmpFiles, cp)
			mounts = append(mounts, extraMount{cp, dst})
			extraArgs = append(extraArgs, "-e", "COOP_CONSULT_"+key+"_CONTRACT="+dst)
		}
		extraArgs = append(extraArgs, "-e", "COOP_CONSULT_"+key+"_TARGETS="+resolvedRoleTargetList(cfg, &role))
	}
	return
}

// resolvedRoleTargetList is the role's wrapper ladder: its resolved targets in wire form.
func resolvedRoleTargetList(cfg *config.Config, role *preset.Role) string {
	targets := resolvedRoleTargets(cfg, role)
	parts := make([]string, len(targets))
	for i, target := range targets {
		// Only explicit pins need a selector. An unpinned role always
		// uses this box's primary account and keeps its usual target.
		if target.Provider == agents.ServerProvider && target.Account() != "" {
			target.Accounts = []string{codexSlot(target.Account())}
		} else {
			target.Accounts = nil
		}
		parts[i] = target.String()
	}
	return strings.Join(parts, " ")
}

// resolvedRoleTargets materializes each blank role model/effort from that provider's run config —
// what the wrapper will run each rung at. Provider-scoped COOP_PEER_MODEL_* may carry an ad-hoc
// peer's explicit override; a blank role target must not inherit that unrelated pin.
func resolvedRoleTargets(cfg *config.Config, role *preset.Role) []agents.Target {
	targets := slices.Clone(role.Targets)
	for i := range targets {
		t := &targets[i]
		model, effort := cfg.ModelFor, cfg.EffortFor
		if t.Provider == agents.ServerProvider && t.Account() != "" && t.Account() != cfg.ActiveProfile(t.Provider) {
			model, effort = cfg.AgentModelDefault, cfg.AgentEffortDefault
		}
		if t.Model == "" {
			t.Model = model(t.Provider)
		}
		if t.Effort == "" {
			t.Effort = effort(t.Provider)
		}
	}
	return targets
}

// ensureAgentDefaults writes provider-owned defaults only for the agents this run mounts, after every
// required input has validated. A read, parse or write error stops the launch rather than treating
// broken user state as empty.
func ensureAgentDefaults(cfg *config.Config, spec RunSpec, workdir string) error {
	for _, name := range credentialScope(cfg, spec) {
		if ag, ok := agents.Get(name); ok {
			if draft, ok := spec.editableHomes[name]; ok && draft.store != "" {
				continue // prepareConversations already generated defaults in the private root
			}
			if err := ag.EnsureDefaults(cfg, workdir); err != nil {
				return fmt.Errorf("prepare %s defaults: %w", name, err)
			}
		}
	}
	return nil
}

// resolveWorkdir picks where the repo mounts inside the box — and thus the
// agent's cwd. The default is the repo's real host path, so an ACP editor's
// absolute paths resolve in the box, and `coop` and `coop loop` file their
// per-project session history (~/.<agent>/projects/<cwd>) under the same key.
// Editor threads live in the repository's ACP home, apart from both. An
// explicit spec.Workdir (doctor's self-contained fixture) or COOP_WORKDIR
// (cfg.Workdir) overrides it, in that order.
func resolveWorkdir(spec RunSpec, cfg *config.Config) string {
	if spec.Workdir != "" {
		return spec.Workdir
	}
	return Workdir(cfg, spec.Repo)
}

// Workdir reports where a repo mounts inside the box for a normal run (the agent's cwd):
// the COOP_WORKDIR override if set, else the repo's own host path. It is the single source
// of truth for that decision so callers outside box — the loop's stream decoder, which
// shows tool-call paths relative to this root — stay in step with the real mount. The
// doctor's spec.Workdir fixture override isn't a normal-run concern, so it's not reflected.
func Workdir(cfg *config.Config, repo string) string {
	if cfg != nil && cfg.Workdir != "" {
		return cfg.Workdir
	}
	return repo
}

// boxEnvNote is the always-present environment briefing every agent receives up front, so it
// doesn't burn a turn rediscovering the box (the user's INSTRUCTIONS.md, if any, follows it).
// It states the ground truth the agents most often probe or trip over: the missing OS sandbox,
// what's installed (bare python/pip included), where it may write, and that
// secrets are read-only decoys.
//
// Where other toolchains come from depends on the image. An open box of a repo that pins tools runs
// its toolchain image, built from .tool-versions before the box starts. A filtered box runs the
// locked client image or a project image built on it; both carry the asdf binary but install
// nothing on start and keep its shims off PATH (lockedPath), so only the project's
// .agent/Dockerfile can put a toolchain there.
func boxEnvNote(filtered bool) string {
	toolchains := "Other toolchains (go, ruby, erlang, …) exist only if the repo pins\n" +
		"  them in .tool-versions; they are built into this box's image before it starts,\n" +
		"  so a change to .tool-versions takes effect in the next box, not this one."
	if filtered {
		toolchains = "Other toolchains (go, ruby, erlang, …) exist only if the project's\n" +
			"  .agent/Dockerfile installs them (\"coop init --stack asdf\" writes one from\n" +
			"  .tool-versions). Nothing is installed when this box starts."
	}
	return fmt.Sprintf(boxEnvNoteFormat, toolchains)
}

const boxEnvNoteFormat = `# Environment (coop box) — ground truth, don't reprobe it
You run inside a coop container: a Debian box that IS your sandbox and security boundary.
- OS-level sandboxing (bubblewrap) is intentionally absent. A "bubblewrap is required" notice
  is expected, not a bug — don't investigate or work around it, just proceed.
- Installed and ready: node, npm, python (= python3), pip, git, gcc/make, jq, rg, fd,
  curl, perl, psql. %s
- Playwright's Chromium system libraries are preinstalled. The browser binary downloads on
  first use (cached in ~/.cache, so once per project): run "npx playwright install chromium"
  if it's missing. Launch headless and pass args: ['--no-sandbox'] — Chromium's own sandbox
  can't run here (the box already is the sandbox), so without it the launch fails.
- Write inside the repo (your working directory) — that's where your changes belong and your
  file-write tools work. Paths outside the repo may be refused; for scratch, write in-repo or
  use a shell command.
- Files that look like secrets (.env*, *.key, *.pem, id_rsa*, .ssh, …) are shadowed with empty
  read-only decoys. You can't read or write them, by design — don't try to bypass it. A shadowed
  path that is TRACKED therefore shows as modified in git status — that is the decoy, not your
  work. Never stage, commit, check out, or git restore those paths: it would replace real
  repository content with an empty file. Leave them untouched and unstaged, and don't reach for a
  blanket "git add -A" / "git commit -a" that would sweep them in. Where the box is denied the
  file instead of given a decoy, Git cannot read it and stops. When this box hides tracked paths,
  the section "Hidden tracked files" below names them.
- You can't create a dot folder or dotfile that Git ignores: "Permission denied" on .venv is that
  rule. List such a folder under box.private in .agent/project.yaml and the next box can write it.
  In this one, put it in /tmp.
- Sibling services (.agent/compose.yml) get those same decoys for any secret-looking file they
  bind. A service that dies reading a key or certificate it mounts from the repo ("missing BEGIN
  PRIVATE KEY" and the like) is hitting the decoy, not a broken file: say so and ask the human to
  run "coop up" outside the box and approve that file — no change you make in here can grant it.
`

// agentBaseInstructions is what an agent receives as its global instructions: the always-on
// box environment note, followed by the user's instructions — a per-agent override if present,
// else the shared INSTRUCTIONS.md. Consult and preset routing augment this; they do not replace it.
func agentBaseInstructions(cfg *config.Config, agent, file, notes string, filtered bool) (string, error) {
	user := ""
	home, err := cfg.AgentSettingsDir(agent)
	if err != nil {
		return "", err
	}
	data, present, err := readOptionalRegularFile(home, file)
	if err != nil {
		return "", fmt.Errorf("read %s instructions: %w", agent, err)
	}
	// Each run mounts the composed instructions over this path, so the runtime leaves an empty file
	// there after the first one. Only a file with text in it is the repository's own.
	if present && strings.TrimSpace(string(data)) != "" {
		user = string(data)
	} else {
		data, present, err = readOptionalRegularFile(cfg.ConfigDir, filepath.Base(cfg.Instructions()))
		if err != nil {
			return "", fmt.Errorf("read shared instructions: %w", err)
		}
		if present {
			user = string(data)
		}
	}
	if strings.TrimSpace(user) == "" {
		return boxEnvNote(filtered) + notes, nil
	}
	return boxEnvNote(filtered) + notes + "\n" + user, nil
}

const maxInstructionFileBytes = 1 << 20

// readOptionalRegularFile distinguishes a missing instruction from one that cannot be safely
// read. The descriptor-rooted lookup preserves links within the configured instruction directory
// while refusing links that escape it; O_NONBLOCK and a byte limit prevent a writable provider
// profile from turning the next host launch into a FIFO hang or unbounded allocation.
func readOptionalRegularFile(rootPath, name string) ([]byte, bool, error) {
	if !filepath.IsLocal(name) {
		return nil, false, errors.New("instruction filename is not local")
	}
	root, err := os.OpenRoot(rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		if _, linkErr := root.Lstat(name); errors.Is(linkErr, os.ErrNotExist) {
			return nil, false, nil
		} else if linkErr != nil {
			return nil, false, linkErr
		}
	}
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", filepath.Join(rootPath, name))
	}
	if info.Size() < 0 || info.Size() > maxInstructionFileBytes {
		return nil, false, fmt.Errorf("%s exceeds %d bytes", filepath.Join(rootPath, name), maxInstructionFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInstructionFileBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxInstructionFileBytes {
		return nil, false, fmt.Errorf("%s exceeds %d bytes", filepath.Join(rootPath, name), maxInstructionFileBytes)
	}
	return data, true, nil
}

// instructionItem is one agent's global instruction file and the content it should hold.
type instructionItem struct{ agent, file, content string }

// synthSkillsMounts returns the user-level <agent home>/skills mounts to synthesize from the repo's
// shared skills source — .agent/skills, or an established .claude/skills fallback — one per
// skills-capable agent whose repo has NO per-agent skills dir of its own. Each mount is a WRITABLE
// COPY, not a read-only bind of the host dir:
// some CLIs (codex) install their own system skills INTO the skills dir, which a :ro mount breaks —
// and the copy keeps the host's source pristine. The copies die with the box.
func synthSkillsMounts(repo, homeInBox, artifactParent string, agentNames []string, exposedRoots ...string) (mounts []extraMount, tmpdirs []string, retErr error) {
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, nil, err
	}
	defer sources.Close()
	seen := map[string]bool{}
	var selected []string
	for _, ag := range agentNames {
		adapter, ok := agents.Get(ag)
		if seen[ag] || !ok || !adapter.SkillsCapable() {
			continue
		}
		seen[ag] = true
		present, err := sources.exists(filepath.Join(agents.ProjectDir(ag), "skills"), true)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect project skills for %s: %w", ag, err)
		}
		if present {
			continue // the repo's own skills dir wins — synthesize nothing
		}
		selected = append(selected, ag)
	}
	if len(selected) == 0 {
		return nil, nil, nil
	}

	src := filepath.Join(".agent", "skills")
	present, err := sources.exists(src, true)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect shared skills source: %w", err)
	}
	if !present {
		// A project with no .agent/skills may keep a real .claude/skills. Invalid links and other
		// unusable shapes count as absent.
		for _, candidate := range agents.EstablishedSkillsSources() {
			info, lstatErr := os.Lstat(filepath.Join(sources.path, candidate))
			if lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("inspect legacy skills source %s: %w", candidate, lstatErr)
			}
			candidatePresent, legacyErr := sources.exists(candidate, true)
			if legacyErr != nil {
				return nil, nil, fmt.Errorf("inspect legacy skills source %s: %w", candidate, legacyErr)
			}
			if candidatePresent {
				src, present = candidate, true
				break
			}
		}
		if !present {
			return nil, nil, nil
		}
	}
	source, policy, err := sources.openTree(src)
	if err != nil {
		return nil, nil, fmt.Errorf("open shared skills source: %w", err)
	}
	defer source.Close()
	var preparedDirs []string
	defer func() {
		if retErr != nil {
			for _, dir := range preparedDirs {
				_ = os.RemoveAll(dir)
			}
			mounts, tmpdirs = nil, nil
		}
	}()
	for _, ag := range selected {
		dst, err := composedCopyDir(repo, artifactParent, "coop-skills-"+ag+"-", exposedRoots...)
		if err != nil {
			return nil, nil, fmt.Errorf("prepare skills for %s: %w", ag, err)
		}
		if err := copySourceTree(dst, source, policy, nil); err != nil {
			_ = os.RemoveAll(dst)
			return nil, nil, fmt.Errorf("copy skills for %s from %s: %w", ag, src, err)
		}
		preparedDirs = append(preparedDirs, dst)
		mounts = append(mounts, extraMount{dst, homeInBox + "/" + agents.HomeDir(ag) + "/skills"})
	}
	return mounts, preparedDirs, nil
}

// synthHomeFallbackMounts copies each active adapter's declared fallback artifacts into
// ephemeral user-level mounts. Project artifacts suppress matching fallbacks independently;
// writable copies keep both the committed source and host credential profile untouched. A file the
// adapter fills (HomeFallback.Fill) is copied with the agent's first-run answers added: the copy
// stands in for the agent's own settings.json, which held them.
func synthHomeFallbackMounts(repo, homeInBox, artifactParent string, agentNames []string, exposedRoots ...string) (mounts []extraMount, tmpdirs []string, retErr error) {
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, nil, err
	}
	defer sources.Close()
	var preparedDirs []string
	defer func() {
		if retErr != nil {
			for _, dir := range preparedDirs {
				_ = os.RemoveAll(dir)
			}
			mounts, tmpdirs = nil, nil
		}
	}()
	seen := map[string]bool{}
	for _, name := range agentNames {
		ag, ok := agents.Get(name)
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		for _, artifact := range ag.HomeFallbacks() {
			source := filepath.FromSlash(artifact.Source)
			projectArtifact := filepath.FromSlash(artifact.Project)
			projectPresent, err := sources.exists(projectArtifact, artifact.Dir)
			if err != nil {
				return nil, nil, fmt.Errorf("inspect project %s artifact for %s: %w", artifact.Project, name, err)
			}
			if projectPresent {
				continue
			}
			sourcePresent, err := sources.exists(source, artifact.Dir)
			if err != nil {
				return nil, nil, fmt.Errorf("inspect fallback %s for %s: %w", artifact.Source, name, err)
			}
			if !sourcePresent {
				continue
			}

			dst, err := composedCopyDir(repo, artifactParent, "coop-home-"+name+"-", exposedRoots...)
			if err != nil {
				return nil, nil, fmt.Errorf("prepare fallback %s for %s: %w", artifact.Source, name, err)
			}
			host := dst
			if artifact.Dir {
				var tree *os.File
				var policy *sourceVisibility
				tree, policy, err = sources.openTree(source)
				if err == nil {
					err = copySourceTree(dst, tree, policy, nil)
					_ = tree.Close()
				}
			} else {
				host = filepath.Join(dst, filepath.Base(source))
				var data []byte
				data, err = sources.readFile(source)
				if err == nil && artifact.Fill != nil {
					data = artifact.Fill(data) // the copy only: the committed file is never written
				}
				if err == nil {
					err = os.WriteFile(host, data, 0o600)
				}
			}
			if err != nil {
				_ = os.RemoveAll(dst)
				return nil, nil, fmt.Errorf("copy fallback %s for %s: %w", artifact.Source, name, err)
			}
			preparedDirs = append(preparedDirs, dst)
			mounts = append(mounts, extraMount{host, filepath.Join(homeInBox, filepath.FromSlash(artifact.Target))})
		}
	}
	return mounts, preparedDirs, nil
}

// instructionPlan is the global instruction each non-lead agent should receive: the box env
// note plus the user's instructions (per agentBaseInstructions). The consult lead is excluded —
// it gets its augmented file instead. Pure (no temp files / mounts),
// so the selection and content are unit-testable; Run writes + mounts the result.
func instructionPlan(cfg *config.Config, spec RunSpec, notes string, filtered bool) ([]instructionItem, error) {
	if !spec.Homes || spec.Login {
		return nil, nil
	}
	var out []instructionItem
	for _, agent := range credentialScope(cfg, spec) {
		if agent == spec.ConsultLead {
			continue
		}
		if file := instructionFile(agent); file != "" {
			content, err := agentBaseInstructions(cfg, agent, file, notes, filtered)
			if err != nil {
				return nil, err
			}
			out = append(out, instructionItem{agent, file, content})
		}
	}
	return out, nil
}

// genFile is a coop-generated file: its base name and content.
type genFile struct{ name, content string }

// generatedSubagentFiles asks the active lead adapter to render each generated native role.
// Empty means no preset, no native roles, or no adapter capability.
func generatedSubagentFiles(p *preset.Preset, support agents.NativeSubagentSupport) []genFile {
	if p == nil || support.Render == nil {
		return nil
	}
	var out []genFile
	for _, role := range p.GeneratedNativeRoles() {
		primary := role.Primary()
		fname, content := support.Render(agents.NativeSubagent{
			Name: preset.SubagentName(&role), Description: preset.NativeDescription(&role),
			Model: primary.Model, Effort: primary.Effort, Prompt: preset.NativeBody(&role),
		})
		out = append(out, genFile{fname, content})
	}
	return out
}

// Bounds on the user's own agent definitions carried into a preset box (ownAgentFiles).
const (
	maxOwnAgentFiles     = 256
	maxOwnAgentFileBytes = 1 << 20
)

// ownAgentFiles reads the definitions the lead's home holds at homeDir (an adapter's in-home agents
// directory, below agents.HomeDir(lead)), which the generated roles are mounted over. The box writes that home but
// sees it only through its own mounts — an auth file the credential broker covers, the shared ACP
// directories — so nothing it plants there may redirect the read: each directory below the home is
// opened relative to its parent, as a directory and never through a link, and so is each entry the
// listing types a regular file (readOwnAgentFile). A link or FIFO put in place of either is refused
// instead of reaching a file the box is not shown or blocking the launch. Anything unreadable
// is left out: a missing helper is the worst that follows, which is what the mount did to all of
// them before.
func ownAgentFiles(home, lead, homeDir string) []genFile {
	sub, ok := strings.CutPrefix(homeDir, agents.HomeDir(lead)+"/")
	if !ok {
		return nil
	}
	dir, err := os.OpenFile(home, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	for _, name := range strings.Split(sub, "/") {
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		dir.Close()
		if err != nil {
			return nil
		}
		dir = os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxOwnAgentFiles + 1)
	if err != nil || len(entries) > maxOwnAgentFiles {
		return nil
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	var own []genFile
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if data, ok := readOwnAgentFile(dir, entry.Name()); ok {
			own = append(own, genFile{entry.Name(), string(data)})
		}
	}
	return own
}

// readOwnAgentFile reads one entry of the agents directory while it is still a regular file within
// the bound, checked before a byte is read: Go waits in a read from a FIFO a writer holds open, so one
// swapped in since the listing would otherwise stall the launch for good.
func readOwnAgentFile(dir *os.File, name string) ([]byte, bool) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	file := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > maxOwnAgentFileBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxOwnAgentFileBytes+1))
	return data, err == nil && len(data) <= maxOwnAgentFileBytes
}

// assembleAgentsDir builds a host temp dir holding the files the caller hands it — the user's own
// definitions, then the adapter-rendered native roles, a later file replacing an earlier one of the
// same name. The caller mounts it read-only at the adapter-owned user-level destination and cleans
// it up.
func assembleAgentsDir(parent string, gen []genFile) (string, error) {
	dir, err := os.MkdirTemp(parent, "coop-agents-")
	if err != nil {
		return "", err
	}
	for _, g := range gen {
		// A name is data, not a path — a listed entry is always a plain leaf, an adapter's render
		// need not be: anything but a plain local leaf could place a file outside the dir coop
		// mounts. Refuse it rather than clean it into a name that happens to land inside — a
		// rewritten role file is not the role that was asked for.
		if !filepath.IsLocal(g.name) || filepath.Base(g.name) != g.name || g.name == "." {
			os.RemoveAll(dir)
			return "", fmt.Errorf("generated role file %q must be a plain file name", g.name)
		}
		if err := os.WriteFile(filepath.Join(dir, g.name), []byte(g.content), 0o644); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

// leadInstructionMount builds the instruction file a consult lead receives: its base
// instructions (the box env note + the user's), the preset routing contract when selected,
// and the optional second-opinion directive naming explicit peers. content is ALWAYS at least
// the base — the lead is excluded from instructionPlan (it is meant to get this augmented file
// instead), so returning nothing would leave it running with no instructions at all. wired
// reports whether coop-consult is reachable through either a preset role or an explicit peer.
// ok is false only when the agent has no native instruction file. Pure, so the "no named peer
// still mounts the base" invariant is unit-tested without a container.
func leadInstructionMount(cfg *config.Config, lead string, p *preset.Preset, peers []string, notes string, filtered bool) (content, file string, wired, ok bool, err error) {
	file = instructionFile(lead)
	if file == "" {
		return "", "", false, false, nil
	}
	base, err := agentBaseInstructions(cfg, lead, file, notes, filtered)
	if err != nil {
		return "", "", false, false, err
	}
	if p != nil {
		// The preset names its roles and exact invocations; explicit --peer values remain
		// independent optional second opinions and are appended rather than discarded.
		content = preset.LeadContract(p, lead)
		if tail := consult.LeadInstructions(base, peers); tail != "" {
			content += "\n" + tail + "\n"
		}
		return content, file, len(p.ConsultRoles()) > 0 || len(peers) > 0, true, nil
	}
	return consult.LeadInstructions(base, peers), file, len(peers) > 0, true, nil
}

// decideTTY chooses the stdin/tty wiring. A terminal gets -it and ACP gets -i. Input piped or
// redirected into a raw command (coop run/shell) gets -i too, so the command reads it as it would
// on the host. Batch runs and agent sessions never read stdin.
func decideTTY(spec RunSpec, stdin stdinKind) ttyMode {
	switch {
	case spec.ForceNoTTY:
		return ttyStdinOnly
	case spec.Batch:
		return ttyNone
	case stdin == stdinTerminal:
		return ttyInteractive
	case stdin == stdinInput && spec.ForwardStdin:
		return ttyStdinOnly
	default:
		return ttyNone
	}
}

// applyProjectPolicy returns cfg overlaid with the repo's committed .agent/project.yaml box: policy,
// and adjusts spec.Network to match. Each field applies ONLY where the user did not explicitly set
// its COOP_* (env or conf) — an explicit setting always wins. Egress is decided by network admission
// before this runs (AdmitNetwork marks it explicit), where a project's request for open needs a
// human's coop approve. Here the file can only TIGHTEN a launch that skipped admission: its open
// never replaces the filtered default, which then fails closed without a capture. Works on a COPY
// of cfg, so the caller's shared Config — including the per-run model maps the loop mutates — is
// never touched (the maps are shared read-through; only the scalar box knobs are overwritten on
// the copy).
func applyProjectPolicy(cfg *config.Config, p *project.Project, spec *RunSpec) *config.Config {
	b := p.Box
	if boxPolicyEmpty(b) {
		return cfg // no box: section — nothing to overlay (gate: is resolved by fork_merge, not here)
	}
	c := *cfg
	if b.Egress != "" && b.Egress != "open" && !cfg.Explicit("COOP_EGRESS") {
		c.Egress = b.Egress // validated filtered|none by project.Load; AdmitNetwork marks its resolved posture explicit
	}
	if b.AutoUp != nil && !cfg.Explicit("COOP_AUTO_UP") {
		c.AutoUp = *b.AutoUp
	}
	if b.Network != nil && !cfg.Explicit("COOP_NETWORK") {
		spec.Network = *b.Network // the network toggle rides spec, set from cfg.Network by the caller
	}
	if b.Memory != "" && !cfg.Explicit("COOP_MEMORY") {
		c.Memory = b.Memory
	}
	if b.CPUs != "" && !cfg.Explicit("COOP_CPUS") {
		c.CPUs = b.CPUs
	}
	if projectPidsApply(cfg, b.Pids) {
		c.Pids = b.Pids
	}
	return &c
}

// projectPidsApply reports whether the file's box.pids takes effect: only when the person set no
// COOP_PIDS and the file LOWERS the cap. The pids cap is the fork-bomb guard and the one resource
// limit with a default, and a box can edit the committed file, so raising or removing it (0,
// unlimited or a larger number) needs the person's own COOP_PIDS.
func projectPidsApply(cfg *config.Config, file string) bool {
	if file == "" || cfg.Explicit("COOP_PIDS") {
		return false
	}
	asked, err := strconv.Atoi(file)
	if err != nil || asked < 1 {
		return false // 0 or unlimited: removes the cap
	}
	current, err := strconv.Atoi(cfg.Pids)
	return err != nil || current < 1 || asked <= current // no cap in force yet, or a lower one
}

// noticeIgnoredProjectPids says why a project file's box.pids did not apply, so a repo that asks
// for more processes is not silently capped.
func noticeIgnoredProjectPids(cfg *config.Config, p *project.Project, spec RunSpec) {
	if p.Box.Pids == "" || cfg.Explicit("COOP_PIDS") || projectPidsApply(cfg, p.Box.Pids) || spec.Quiet || spec.Batch {
		return
	}
	ui.Note("box.pids %s in %s did not apply: it can only lower the %s-process cap. Set COOP_PIDS yourself to raise or remove it.",
		p.Box.Pids, project.File, cfg.Pids)
}

func boxPolicyEmpty(b project.Box) bool {
	return b.Dockerfile == "" && b.Compose == "" && len(b.Env) == 0 && b.Egress == "" &&
		b.AutoUp == nil && b.Network == nil && b.Memory == "" && b.CPUs == "" && b.Pids == ""
}

// noticeUnappliedLimits says once, before any host artifact exists, that this runtime will not
// apply a cap the person asked for. Refusing the launch would take away Apple `container` runs that
// work today, and staying silent hands back a box with no memory or CPU ceiling while the config
// says there is one — so the third answer is to name it. Only explicit caps qualify: COOP_MEMORY
// and COOP_CPUS are empty until somebody sets them (or a project policy does), unlike the pids cap,
// which always carries a default.
func noticeUnappliedLimits(cfg *config.Config, rt runtime.Runtime, spec RunSpec) {
	if rt.SupportsRunLimits() || rt.AppleReady() || spec.Quiet || spec.Batch {
		return
	}
	var asked []string
	if cfg.Memory != "" {
		asked = append(asked, "memory")
	}
	if cfg.CPUs != "" {
		asked = append(asked, "CPU")
	}
	if len(asked) == 0 {
		return
	}
	ui.Warning(fmt.Sprintf("%s does not apply the %s limit", filepath.Base(rt.Name), strings.Join(asked, " or ")),
		"Those caps are Docker run flags; this runtime takes different ones.", "Run this box on docker to have them enforced.")
}

// noticeKeptNoNewPrivileges says once that a filtered box keeps no-new-privileges whatever
// COOP_NO_NEW_PRIVILEGES says: the filtered launcher always sets it. Keeping it is the safe side,
// but a setting the person chose must not be dropped without a word.
func noticeKeptNoNewPrivileges(cfg *config.Config, spec RunSpec) {
	if spec.CapturedEgress == nil || cfg.NoNewPrivileges || !cfg.Explicit("COOP_NO_NEW_PRIVILEGES") || spec.Quiet || spec.Batch {
		return
	}
	ui.Note("Filtered boxes always keep no-new-privileges on; COOP_NO_NEW_PRIVILEGES=0 applies only with --egress open or offline.")
}

// boxLimits returns the resource + privilege caps that keep a runaway agent from
// harming the host: a pids cap (fork bombs), optional memory/cpu caps,
// no-new-privileges, and dropping all Linux capabilities. These are Docker's OCI-runtime flags;
// Apple's `container` CLI differs, so they're skipped there (its hardening is
// tracked separately). All are config-driven (COOP_PIDS/MEMORY/CPUS,
// COOP_NO_NEW_PRIVILEGES).
func boxLimits(cfg *config.Config, rt runtime.Runtime, daemonMemory int64) []string {
	if !rt.SupportsRunLimits() && !rt.AppleReady() {
		return nil
	}
	var a []string
	if cfg.NoNewPrivileges && !rt.IsApple() {
		a = append(a, "--security-opt", "no-new-privileges")
	}
	// Drop every Linux capability: the agent workloads (node, npm, asdf, git) need none of
	// Docker's default set, and dropping them tightens the posture for a repo .agent/Dockerfile
	// that runs USER root — root-in-container then holds no CAP_DAC_OVERRIDE / CAP_NET_RAW /
	// CAP_MKNOD / CAP_SYS_CHROOT to abuse. Add one back only if a concrete need appears.
	a = append(a, "--cap-drop", "ALL")
	switch cfg.Pids {
	case "", "0", "unlimited": // pids cap off
	default:
		if rt.AppleReady() {
			a = append(a, "--ulimit", "nproc="+cfg.Pids+":"+cfg.Pids)
		} else {
			a = append(a, "--pids-limit", cfg.Pids)
		}
	}
	if rt.AppleReady() {
		return append(a, appleVMResources(cfg.Memory, cfg.CPUs)...)
	}
	if cfg.Memory != "" {
		memory := cfg.Memory
		// Docker can round a decimal fraction up to the next byte. Send
		// the same whole-byte ceiling we use for sizing and inspection.
		if strings.Contains(memory, ".") {
			if size, ok := boxlimit.MemoryBytes(memory); ok {
				memory = strconv.FormatInt(size, 10)
			}
		}
		a = append(a, "--memory", memory)
	}
	a = append(a, "--shm-size", strconv.FormatInt(sharedMemoryBytes(cfg.Memory, daemonMemory), 10))
	if cfg.CPUs != "" {
		a = append(a, "--cpus", cfg.CPUs)
	}
	return a
}

// appendPublish adds `-p 127.0.0.1:<host>:<container>` for each .agent/project.yaml serve.port, so a
// dev server in the box is reachable from the host browser. The host port is a stable function of the
// repo+port (project.HostPort), so it's the same every launch and distinct per project. Best-effort:
// a host port already in use is skipped (a box that can't publish one port still runs), and publishing
// needs egress open (a --network none box has nothing to bind), else all are skipped. Bound to
// localhost, not 0.0.0.0, so the port isn't exposed to the LAN. Mappings/skips are noted on stderr
// (the ACP server log or the terminal) — never stdout, which on ACP is the JSON-RPC wire.
// free reports whether a host port is bindable (hostPortFree in production), injected so the
// publish decision is unit-tested without claiming a real port.
func appendPublish(args []string, cfg *config.Config, spec RunSpec, free func(int) bool) []string {
	if len(spec.servePorts) == 0 {
		return args
	}
	if cfg.Egress != "open" {
		// A box with no network has nothing to bind; saying so is the whole answer.
		ui.Warning("Project ports were not published", "This run has network access turned off.", "")
		return args
	}
	// Run decides publication once (the agent's note reads the same plan); a caller that assembled
	// arguments without going through Run decides here. Host ports come from the WORKSPACE path
	// (serveWorkspace). A fork inherits the parent's serve.ports but hashes to its
	// own host ports, so two forks — or a fork and its parent — never collide on one.
	plan := spec.servePlan
	if plan == nil {
		plan = servePublicationPlan(cfg, spec, free)
	}
	for _, s := range plan {
		// The assigned host-facing URL is stable workspace discovery even when another process from
		// this workspace already owns the port. Only the current box's publish mapping is conditional.
		args = append(args, "-e", fmt.Sprintf("COOP_SERVE_URL_%d=http://localhost:%d", s.Port, s.Host))
		if s.Published {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", s.bound(), s.Port))
		}
	}
	return args
}

// announceServePlan tells the person what each serve port got, on stderr: a warning per port this
// box could not publish, then one section of host links just before the command starts.
func (sections *launchSections) announceServePlan(plan []servePublication, serve project.Serve) {
	if len(plan) == 0 {
		return
	}
	ports := make(map[int]project.ServePort, len(serve.Ports))
	for _, port := range serve.Entries() {
		ports[port.Port] = port
	}
	var published []servePublication
	width := 0
	for _, s := range plan {
		if s.Published {
			published = append(published, s)
			width = max(width, len(ports[s.Port].Name))
			continue
		}
		if sections.interactive {
			if sections.opened {
				ui.Note("")
			}
			sections.opened = true
		}
		if s.Unassigned {
			ui.Warning(fmt.Sprintf("Could not publish box port %d", s.Port),
				"It was added to serve.ports after this editor session started.",
				"Restart the editor session to publish it.")
			continue
		}
		ui.Warning(fmt.Sprintf("Could not publish box port %d", s.Port),
			fmt.Sprintf("Host port %d is already in use.", s.bound()),
			"Free that port, then start the box again.")
	}
	if len(published) > 0 {
		sections.setupHeading("Available on this host")
		for _, s := range published {
			port := ports[s.Port]
			label := ""
			if width > 0 {
				label = fmt.Sprintf("%-*s  ", width, port.Name)
			}
			ui.Note("  %s%s://localhost:%d → box port %d", label, port.URLScheme(), s.browser(), s.Port)
		}
	}
}

// hostPortFree reports whether a TCP host port is bindable right now (best-effort; a race with another
// binder is caught by docker at run time, and in ACP the proxy respawns).
func hostPortFree(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// appendROMounts appends a read-only `-v host:box:ro` bind for each mount.
func appendROMounts(args []string, ms []extraMount) []string {
	for _, m := range ms {
		args = append(args, "-v", m.host+":"+m.box+":ro")
	}
	return args
}

// modelEnvArgs exports each scoped agent's resolved model into the box, two ways: the agent's
// own model env var (ModelEnv, e.g. claude's ANTHROPIC_MODEL) so a flagless adapter binary
// (claude-agent-acp) still honors the choice, and — only on a consult-capable run, where the
// coop-consult wrapper exists — COOP_PEER_MODEL_<AGENT>, which the wrapper expands into each
// peer's --model flag. Agents with no resolved model export nothing (the CLI's own default
// runs); the primary agent's command already carries --model, which beats its env var.
func modelEnvArgs(cfg *config.Config, spec RunSpec, scope []string) []string {
	consults := spec.ConsultLead != "" ||
		(spec.Preset != nil && len(spec.Preset.ConsultRoles()) > 0)
	var args []string
	for _, agent := range scope {
		ag, ok := agents.Get(agent)
		target := scopedTarget(cfg, spec.Peers, agent)
		nativeTarget := target
		if agent == runPrimary(spec) {
			nativeTarget = scopedTarget(cfg, nil, agent)
		}
		if model := nativeTarget.Model; model != "" {
			if ok {
				if env := ag.ModelEnv(); env != "" {
					args = append(args, "-e", env+"="+model)
				}
			}
		}
		if consults && target.Model != "" {
			args = append(args, "-e", "COOP_PEER_MODEL_"+strings.ToUpper(agent)+"="+target.Model)
		}
		// Effort rides the same way but resolves independently — an agent may carry an effort
		// (env or peer flag) even when it takes the CLI's default model.
		if effort := nativeTarget.Effort; effort != "" {
			if ok {
				if env := ag.EffortEnv(); env != "" {
					args = append(args, "-e", env+"="+effort)
				}
			}
		}
		if consults && target.Effort != "" {
			args = append(args, "-e", "COOP_PEER_EFFORT_"+strings.ToUpper(agent)+"="+target.Effort)
		}
	}
	return args
}

// executionFacts says who works in the box id: the lead as agent:model/effort@account, its stage,
// and each role its preset gives it, or each --peer, with the mode the role works in.
func executionFacts(cfg *config.Config, spec RunSpec, id string) forkspace.ExecutionFacts {
	if spec.Agent == "" {
		return forkspace.ExecutionFacts{ID: id, Label: spec.ActivityLabel}
	}
	lead := scopedTarget(cfg, nil, spec.Agent)
	if account := cfg.ActiveProfile(spec.Agent); account != "" {
		lead.Accounts = []string{account}
	}
	facts := forkspace.ExecutionFacts{
		ID: id, Agent: spec.Agent, Target: lead.String(), Stage: spec.ActivityStage,
		Session: spec.ActivitySession, Label: spec.ActivityLabel,
	}
	if usage := spec.ActivityUsage; usage != nil {
		in, out := usage.TokensIn, usage.TokensOut
		facts.TokensIn, facts.TokensOut, facts.ReportedCostUSD = &in, &out, usage.ReportedCostUSD
	}
	if spec.Preset != nil {
		for i := range spec.Preset.Roles {
			role := &spec.Preset.Roles[i]
			target := ""
			if rungs := resolvedRoleTargets(cfg, role); len(rungs) > 0 {
				target = rungs[0].String()
			}
			facts.Roles = append(facts.Roles, forkspace.ExecutionFactsRole{Name: role.Name, Mode: role.Mode, Target: target})
		}
		return facts
	}
	// A --peer is a read-only consult peer, named after its agent.
	for _, peer := range spec.Peers {
		facts.Roles = append(facts.Roles, forkspace.ExecutionFactsRole{Name: peer.Provider, Mode: "consult", Target: scopedTarget(cfg, spec.Peers, peer.Provider).String()})
	}
	return facts
}

// scopedTarget is the model and effort a scoped agent runs at: an explicit peer target's :model
// and /effort (COOP_PEER_MODEL_<X>, COOP_PEER_EFFORT_<X>), else the run config's. Callers resolving
// the lead itself pass no peers, because one provider may be both lead and explicit peer.
func scopedTarget(cfg *config.Config, peers []agents.Target, agent string) agents.Target {
	target := agents.Target{Provider: agent}
	for _, p := range peers {
		if p.Provider != agent {
			continue
		}
		if p.Model != "" {
			target.Model = p.Model
		}
		if p.Effort != "" {
			target.Effort = p.Effort
		}
	}
	if target.Model == "" {
		target.Model = cfg.ModelFor(agent)
	}
	if target.Effort == "" {
		target.Effort = cfg.EffortFor(agent)
	}
	return target
}

// checkEfforts refuses, before the box starts, an effort an agent in it cannot express for the
// model it will run — each scoped agent's resolved target and each role rung that can run here.
// Most agents' own CLI judges the level; one that takes effort from generated settings never sees
// it, so this is where a bad one is caught.
func checkEfforts(cfg *config.Config, spec RunSpec) error {
	scope := credentialScope(cfg, spec)
	if err := checkModelSettings(cfg, spec, scope); err != nil {
		return err
	}
	targets := make([]agents.Target, 0, len(scope))
	if primary := runPrimary(spec); slices.Contains(scope, primary) {
		targets = append(targets, scopedTarget(cfg, nil, primary))
	}
	for _, agent := range scope {
		targets = append(targets, scopedTarget(cfg, spec.Peers, agent))
	}
	if spec.Preset != nil {
		for i := range spec.Preset.Roles {
			for _, target := range resolvedRoleTargets(cfg, &spec.Preset.Roles[i]) {
				if slices.Contains(scope, target.Provider) {
					targets = append(targets, target)
				}
			}
		}
	}
	for _, target := range targets {
		if ag, ok := agents.Get(target.Provider); ok {
			if err := agents.ValidateEffort(ag, target.Model, target.Effort); err != nil {
				return fmt.Errorf("%s: %w", target, err)
			}
		}
	}
	return nil
}

// checkModelSettings refuses a COOP_<AGENT>_MODEL value this box would read: an agent in scope whose
// lead, peer or role target leaves its model or effort to the setting. An agent the box does not
// run, or one whose targets name both, never reads it, so its bad value stops nothing here.
func checkModelSettings(cfg *config.Config, spec RunSpec, scope []string) error {
	uses := map[string]bool{}
	read := func(agent, model, effort string) {
		fallsModel, fallsEffort := cfg.ModelSettingFallback(agent)
		if (model == "" && fallsModel) || (effort == "" && fallsEffort) {
			uses[agent] = true
		}
	}
	if primary := runPrimary(spec); slices.Contains(scope, primary) {
		read(primary, "", "")
	}
	for _, agent := range scope {
		model, effort := "", ""
		for _, p := range spec.Peers { // as scopedTarget merges them
			if p.Provider == agent {
				if p.Model != "" {
					model = p.Model
				}
				if p.Effort != "" {
					effort = p.Effort
				}
			}
		}
		read(agent, model, effort)
	}
	if spec.Preset != nil {
		for _, role := range spec.Preset.Roles {
			for _, target := range role.Targets {
				if slices.Contains(scope, target.Provider) {
					read(target.Provider, target.Model, target.Effort)
				}
			}
		}
	}
	for _, agent := range scope { // scope order, so the same setting is named first every time
		if uses[agent] {
			if err := cfg.CheckModelSetting(agent); err != nil {
				return err
			}
		}
	}
	return nil
}

// assembleArgs builds the full container-runtime argument list without calling a
// container daemon. limits is the runtime's resource/privilege caps (see boxLimits).
func assembleArgs(cfg *config.Config, initProcess bool, spec RunSpec, mounts []Mount, decoy, decoyDir, workdir string, mode ttyMode, rawMCP bool, mcpMounts, consultMounts, gitMounts, instructionMounts, synthMounts []extraMount, networkName, envFile string, limits ...string) []string {
	// Egress fails CLOSED at the box boundary: full/services networking only when COOP_EGRESS is
	// explicitly "open" — any other value (the normalized "none", or a value that somehow skipped
	// config.normalizeEgress) cuts the box off the network entirely (--network none), so a missed
	// normalization can never silently grant outbound. "open" keeps the runtime's bridge (full
	// outbound) plus any services-net join; the agent needs npm/the model API, so it's opt-in.
	// A filtered run never reaches here: its network is the gateway's own namespace.
	network := "none"
	if cfg.Egress == "open" {
		network = networkName // "" → default bridge (full outbound); else the joined services net
	}
	if spec.appleNIC != "" {
		network = spec.appleNIC
	}
	args := append([]string{"run", "--rm"}, assembleOptions(cfg, initProcess, spec, mounts, decoy, decoyDir, workdir,
		mode, rawMCP, mcpMounts, consultMounts, gitMounts, instructionMounts, synthMounts, network, envFile, limits...)...)
	return append(append(args, spec.Image), spec.Cmd...)
}

// assembleOptions composes the workload options without a runtime verb, removal
// policy, image or command, so a filtered launch can create the same container
// inside its gateway namespace. Its networkName is already resolved: filtered
// callers pass "" and attach their controller namespace themselves. Never
// manufacture create arguments by stripping strings out of a run invocation.
func assembleOptions(cfg *config.Config, initProcess bool, spec RunSpec, mounts []Mount, decoy, decoyDir, workdir string, mode ttyMode, rawMCP bool, mcpMounts, consultMounts, gitMounts, instructionMounts, synthMounts []extraMount, networkName, envFile string, limits ...string) []string {
	var args []string
	if initProcess {
		// Docker's runtime-native contract: this PID 1 forwards signals to the workload and
		// reaps descendants orphaned by killed provider processes.
		args = append(args, "--init")
	}
	switch mode {
	case ttyInteractive:
		args = append(args, "-it", "-e", "TERM")
		// TERM can describe a 256-color terminal even when it supports true color.
		if colorTerm := os.Getenv("COLORTERM"); colorTerm != "" {
			args = append(args, "-e", "COLORTERM="+colorTerm)
		}
	case ttyStdinOnly:
		args = append(args, "-i")
	}
	// The image's clock is UTC; hand every box the HOST's timezone so agents render
	// clock times on the user's wall clock, unless the project's box.env, agents/env or a
	// controller job sets TZ. Coop parses that prose back when scheduling a rate-limit
	// wait ("try again at 4:28 PM"), on the same clock (Timezone).
	if _, chosen := EnvFileValues(envFile)["TZ"]; !chosen {
		if tz := hostTimezone(); tz != "" {
			args = append(args, "-e", "TZ="+tz)
		}
	}
	if spec.ControllerJob && spec.Preset != nil && spec.SessionOutputRoot != "" {
		args = append(args, "-e", "COOP_PRESET_REPORT_ROOT="+filepath.Join(workdir, ".coop-output"))
	}
	args = appendGateTmpfs(append(args, limits...), spec.gateTmpfs)
	args = append(args, RenderMounts(mounts, decoy, decoyDir)...)
	if spec.gateSlotFile != "" {
		args = append(args, "-v", spec.gateSlotFile+":"+GateSlotPath+":ro")
	}
	if spec.hostFilesDir != "" {
		args = append(args, "--mount", networkMount("bind", spec.hostFilesDir, HostFilesPath, false))
	}
	if spec.gitLauncherFile != "" {
		if spec.gitSettingsDir != "" {
			args = append(args, gitSettingsArgs(spec.gitSettingsDir, spec.gitLauncherFile, workdir)...)
		} else {
			args = append(args, "-v", spec.gitLauncherFile+":"+GitLauncherPath+":ro")
		}
	}
	args = append(args, hookFolderArgs(spec.hookFolders, workdir)...)

	if spec.Homes {
		// Only the launched agent's credential home plus named consult peers — never every
		// agent's, so a plain run can't read the others'.
		if cfg.EvalDisableWebTools {
			args = append(args, "-e", "COOP_EVAL_DISABLE_WEB_TOOLS=1")
		}
		scope := credentialScope(cfg, spec)
		writables := mountedWritables(cfg, spec)
		for _, m := range writables {
			args = append(args, "--mount", networkMount("bind", m.Host, m.Box, false))
		}
		// These launch-local mounts stay writable so clients can install system skills,
		// generate shell snapshots and update their own copies of workflow files.
		for _, m := range synthMounts {
			args = append(args, "-v", m.host+":"+m.box)
		}
		args = append(args, modelEnvArgs(cfg, spec, scope)...)
		// COOP_PRIMARY plus COOP_PEERS describe the mounted credential scope to role wrappers.
		// Direct consults are still restricted to peers; preset roles may deliberately use the
		// primary provider as one rung, so they validate against both.
		if len(scope) > 0 {
			args = append(args, "-e", "COOP_PRIMARY="+scope[0])
		}
		// Direct peers are a separate projection from deduplicated credential mounts: an explicit
		// same-provider peer uses the lead's route but still needs wrapper authorization.
		if peers := consultPeerProviders(spec, scope); len(peers) > 0 {
			args = append(args, "-e", "COOP_PEERS="+strings.Join(peers, " "))
		}
		// Each agent's own box env (Agent.BoxEnv) — claude points $CLAUDE_CONFIG_DIR at
		// the mounted ~/.claude and disables the bubblewrap env scrub. Exported for every
		// registered agent unconditionally (a var is inert where its agent isn't running),
		// so a new agent's env is a one-file adapter change, never a box.Run edit.
		for _, name := range agents.Names() {
			if a, ok := agents.Get(name); ok {
				for _, kv := range a.BoxEnv(cfg.HomeInBox) {
					args = append(args, "-e", kv)
				}
			}
		}
		// coop-consult reads COOP_CONSULT_TIMEOUT (seconds) for its per-peer timeout. Load has
		// already validated it; empty means the wrapper's unlimited default.
		if cfg.ConsultTimeout != "" {
			args = append(args, "-e", "COOP_CONSULT_TIMEOUT="+cfg.ConsultTimeout)
		}
		// Per-agent global instructions (the box env note + the user's, built in Run) at each
		// agent's native path. The consult lead is excluded there; its augmented file is the
		// consult mount just below.
		args = appendROMounts(args, instructionMounts)
		// The lead's augmented instructions and role wrappers.
		args = appendROMounts(args, consultMounts)
		// Your git environment: identity + signing-off + global gitignore.
		args = appendROMounts(args, gitMounts)
		if rawMCP {
			args = append(args, "-v", spec.claudeMCPFile+":"+cfg.MCPInBox+":ro")
		}
		args = appendROMounts(args, mcpMounts)
	}

	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	if spec.CapturedEgress == nil {
		// A filtered launch already folded COOP_RUN_ARGS into spec.ExtraArgs,
		// including its writable layer size (filteredExtraArgs).
		args = append(args, cfg.ExtraRunArgs...)
	}
	args = append(args, spec.ExtraArgs...)
	args = append(args, "-e", "COOP_CONFIG_PUBLICATION="+spec.configPublication)
	// Docker keeps the last value for a repeated label key. Coop's tracking labels must win over
	// operator extras so cleanup and ownership queries still find this box.
	args = append(args, "--label", LabelKey+"="+LabelBox)
	args = append(args, ownerLabels(spec)...)
	args = append(args, "-e", "COOP_BOX=1")
	if spec.CapturedEgress != nil {
		args = append(args, "-e", "COOP_FILTERED_PATH=1")
	}
	if spec.SuperviseDescendants {
		// The provider cannot spoof these entrypoint-owned exits: coop-entry remaps a raw use
		// of either code to an ordinary failure before it reaches the host classifier.
		args = append(args, "-e", "COOP_SUPERVISE_DESCENDANTS=1")
	}
	// A filtered run publishes on its gateway controller instead: that container
	// owns the network namespace this box runs in (filteredPublish).
	if spec.Serve && spec.CapturedEgress == nil && spec.nativeNamespace == "" {
		args = appendPublish(args, cfg, spec, hostPortFree)
	}
	if spec.nativeNamespace != "" {
		args = append(args, "--network", "container:"+spec.nativeNamespace)
		for _, port := range spec.servePlan {
			args = append(args, "-e", fmt.Sprintf("COOP_SERVE_URL_%d=http://localhost:%d", port.Port, port.Host))
		}
	} else if networkName != "" {
		args = append(args, "--network", networkName)
	}
	if spec.Cache && spec.cacheVolume != "" {
		args = append(args, "-v", spec.cacheVolume+":"+cfg.HomeInBox+"/.cache")
		if spec.isolatedSlots != "" {
			args = append(args, "-v", spec.isolatedSlots+":"+IsolatedSlotsPath+":ro")
		}
		for _, dir := range slices.Sorted(maps.Keys(spec.cachePrivate)) {
			args = append(args, "-v", spec.cachePrivate[dir]+":"+cfg.HomeInBox+"/.cache/"+dir)
		}
	}
	// The task channel's socket, read-only: the box connects to it and can neither replace nor
	// unlink it (connect needs write permission on the socket inode, which the helper set, not
	// on the mount).
	if spec.taskVolume != "" {
		args = append(args, "-v", taskChannelMount(spec.taskVolume))
	}
	// The SSH agent socket the same way, with the run's pinned host keys and SSH settings. After
	// every extra argument, so SSH_AUTH_SOCK is Coop's.
	args = append(args, spec.ssh.boxArgs()...)
	return append(args, "-w", workdir)
}

// projectCacheVolume names the ~/.cache volume of spec's project. Each project has its own, so one
// project's box cannot change the modules and downloads another project's box uses. A fork shares
// its project's, since it already writes the project's .git. Isolated forks keep
// their own cache, distinct from the one used to check a publication candidate.
func projectCacheVolume(spec RunSpec) (name, checkout string, err error) {
	name, checkout, _, err = projectCachePlan(spec)
	return
}

// Keep the host load limit independent of how many private caches a project has.
func projectCachePlan(spec RunSpec) (name, checkout, pool string, err error) {
	isolated := func(parent, dir string, id forkspace.Generation, tree string) (string, string, string, error) {
		name, owner, err := isolatedCacheVolume(parent, dir, id, tree)
		return name, owner, boxAgentIdentity().volume("coop-cache-" + strings.TrimPrefix(ComposeProject(parent), "coop-") + "-isolated"), err
	}
	root := projectPolicyRepo(spec)
	switch {
	case spec.IsolatedParent != "":
		if spec.IsolatedFork.Name != "" || spec.IsolatedFork.Generation != "" || spec.IsolatedTree != "" {
			id := spec.IsolatedFork
			if !forkspace.ValidExistingName(id.Name) || !forkspace.ValidGeneration(id.Generation) || !forkspace.ValidObjectID(spec.IsolatedTree) {
				return "", "", "", errors.New("incomplete isolated check cache identity")
			}
			return isolated(spec.IsolatedParent, forkspace.Workspace(spec.IsolatedParent, id.Name), id.Generation, spec.IsolatedTree)
		}
		return isolated(spec.IsolatedParent, spec.Repo, "", "")
	case spec.Repo != "":
		workspace := spec.executionWorkspace()
		parent, identity, err := storageBinding(workspace, canonicalWorkspace(workspace))
		if err != nil {
			return "", "", "", err
		}
		if identity != nil {
			isIsolated, err := forkspace.IsolatedGeneration(parent, *identity)
			if err != nil {
				return "", "", "", err
			}
			if isIsolated {
				return isolated(parent, workspace, identity.Generation, "")
			}
			if spec.PolicyRepo == "" || SameFolder(spec.PolicyRepo, workspace) {
				root = parent
			}
		}
	}
	if root == "" {
		return "", "", "", errors.New("a box with a cache needs a project")
	}
	return projectCacheName(root), canonicalWorkspace(root), "", nil
}

// cachePrivateDirs lists the ~/.cache subdirectories covered by an empty directory of the run's own,
// because boxes of a project share the cache volume, across accounts: those the run's scoped agents
// keep per-project data in (Claude's MCP logs sat there), and lockedDownloads when another box has them.
func cachePrivateDirs(cfg *config.Config, spec RunSpec) []string {
	var dirs []string
	for _, name := range credentialScope(cfg, spec) {
		if ag, ok := agents.Get(name); ok {
			if private, ok := ag.(agents.CachePrivateDirs); ok {
				for _, dir := range private.CachePrivateDirs() {
					if !slices.Contains(dirs, dir) {
						dirs = append(dirs, dir)
					}
				}
			}
		}
	}
	if spec.ownDownloads != "" {
		for _, download := range lockedDownloads {
			dirs = append(dirs, download.dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// cachePrivatePrefix begins the name of each folder makeCachePrivate makes.
const cachePrivatePrefix = "coop-cache-"

// makeCachePrivate makes one run's empty stand-in for each of dirs, below its artifact directory.
func makeCachePrivate(parent string, dirs []string) (map[string]string, error) {
	made := map[string]string{}
	for _, dir := range dirs {
		private, err := os.MkdirTemp(parent, cachePrivatePrefix+dir+"-")
		if err != nil {
			return made, err
		}
		made[dir] = private
	}
	return made, nil
}

// ownerLabels say who owns a box, for everything that reaps one: its supervisor, run, execution and
// fork. A helper Coop starts beside the box carries them too, so it goes wherever its box goes.
func ownerLabels(spec RunSpec) []string {
	var args []string
	// Who supervises this box: THIS process, on this host, scoped to the workspace it runs for. A
	// host coop killed by SIGKILL never fires --rm and leaves nobody watching, so a later invocation
	// in the same workspace on the same host reaps the box by proving this identity dead. Empty when
	// the host cannot name itself or produce a stable identity — an unverifiable label is worse than
	// none, and an unlabeled box is reported, never reaped. Set even then, as runServiceLabels does:
	// an agent can write .agent/Dockerfile, and a coop.host its image bakes in must not stay.
	args = append(args, "--label", LabelHost+"="+supervisorLabelValue(supervisorScope(spec), os.Getpid()))
	if spec.RunID != "" {
		args = append(args, "--label", LabelRun+"="+spec.RunID)
	}
	if spec.activityID != "" {
		args = append(args, "--label", LabelExecution+"="+spec.activityID)
	}
	if spec.SupervisorID != "" {
		// A supervised inner box: coop.supervised=1 lets build/update restart it (the
		// editor reconnects); coop.sup=<id> lets its own supervisor kill exactly its
		// box(es) on teardown, so nothing is orphaned.
		args = append(args, "--label", LabelSupervised+"="+LabelOn, "--label", LabelSupervisor+"="+spec.SupervisorID)
	}
	if spec.ForkName != "" {
		// Keep the human name inspectable, but reap by the repo-scoped owner. Fork names are local to
		// a repo; using the readable label for cleanup would kill a namesake in another repository.
		args = append(args, "--label", LabelFork+"="+spec.ForkName, "--label", LabelForkOwner+"="+spec.ForkOwner)
		if spec.ForkGeneration != "" {
			args = append(args, "--label", LabelForkGeneration+"="+spec.ForkGeneration)
		}
		if spec.ForkWorker {
			args = append(args, "--label", LabelForkWorker+"="+LabelOn)
		}
	}
	return args
}

// hostTimezone resolves the host's IANA zone name ("America/Merida"): $TZ when set,
// else the /etc/localtime symlink, else Debian-style /etc/timezone. Empty when none
// resolve — the box then keeps the image default (UTC).
func hostTimezone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	if link, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(link, "/zoneinfo/"); i >= 0 {
			return link[i+len("/zoneinfo/"):]
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if tz := strings.TrimSpace(string(b)); tz != "" {
			return tz
		}
	}
	return ""
}

// Timezone is the zone repo's agent boxes run in, to read a clock time one of them printed with no
// zone: the TZ their env file sets, as prepareBoxEnvFile composes it (agents/env, which only a box
// with the agent homes gets, over box.env), else the host's. An unknown name is UTC, as in the box.
func Timezone(cfg *config.Config, repo string) *time.Location {
	var name string
	var chosen bool
	if cfg.Homes {
		name, chosen = EnvFileValues(cfg.EnvFile())["TZ"]
	}
	if !chosen {
		if p, err := project.Load(repo); err == nil {
			name, chosen = p.Box.Env["TZ"]
		}
	}
	if !chosen {
		return time.Local
	}
	return namedZone(name)
}

// JobTimezone is Timezone for a controller job's box, which gets neither agents/env nor box.env: the TZ
// in the job's own environment, else in its project runtime's, else the host's.
func JobTimezone(environment map[string]string, runtime *workerproto.JobRuntime) *time.Location {
	name, chosen := environment["TZ"]
	if !chosen && runtime != nil {
		name, chosen = runtime.Environment["TZ"]
	}
	if !chosen {
		return time.Local
	}
	return namedZone(name)
}

func namedZone(name string) *time.Location {
	zone, err := time.LoadLocation(name)
	if err != nil || zone == time.Local { // "Local" is Go's name for this computer's zone, and no zone in a box
		return time.UTC
	}
	return zone
}

func writeTempFile(parent, content string) (string, error) {
	f, err := os.CreateTemp(parent, "coop-mcp-")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
