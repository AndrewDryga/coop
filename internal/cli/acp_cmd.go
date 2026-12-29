package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/ui"
)

// acpPresetNames lists the repo's loadable presets for the ACP selector — ANY lead: switching to
// a different-provider preset is a provider switch, which the proxy now survives (the session is
// re-created and the conversation carried best-effort as a text preamble; see spawnTarget). A
// preset that does not load is left out, and skipped says why, for the session start to report.
func (a *app) acpPresetNames(repo string) (names []string, skipped []presetSkip) {
	globalDir := a.cfg.GlobalPresetsDir()
	for _, name := range preset.List(repo, globalDir) {
		if p, err := preset.Load(repo, globalDir, name); err != nil {
			skipped = append(skipped, presetSkip{name: name, err: err})
		} else if err := checkPresetAccounts(a.cfg, repo, p); err != nil {
			skipped = append(skipped, presetSkip{name: name, err: err, accounts: true})
		} else {
			names = append(names, name)
		}
	}
	return names, skipped
}

// acpHost builds the real acpctl.Host: the rotation and models-cache policy the ACP control needs
// but cannot own itself (see internal/acpctl's Host doc). Called by cmdACP for production, and
// reused by this package's own tests so they construct a control with real behavior.
func acpHost() acpctl.Host {
	return acpctl.Host{
		CheckPresetAccounts: checkPresetAccounts,
		ExpandLadder:        expandLadder,
		AccountsFor:         accountsFor,
		WriteModelsCache:    writeModelsCacheFrom,
		Timezone:            box.Timezone,
	}
}

// acpCommand maps a validated agent to its ACP adapter command inside the box.
func acpCommand(cfg *config.Config, tool string) []string {
	if ag, ok := agents.Get(tool); ok {
		return ag.ACP(cfg)
	}
	return nil
}

// firstSignedInAgent is the provider an editor session starts when nothing names one: the default
// agent when it is signed in, otherwise the first signed-in provider in registry order. Its failure
// tells the editor's log how to sign in.
func (a *app) firstSignedInAgent() (string, error) {
	authed := box.AuthedAgents(a.cfg)
	if len(authed) == 0 {
		return "", ui.CommandFailed("Could not start the editor agent", "No providers are signed in.",
			[2]string{"Sign in:", "coop login <agent>"},
			[2]string{"", "Then reconnect your editor."})
	}
	return agents.FirstChoice(authed), nil
}

// acpOptions are the options coop acp and coop fork <name> acp take, for correcting a near miss.
var acpOptions = []string{"--peer", "--label", "--egress", "--allow-domain", "--egress-rules"}

// acpLabelMax keeps a session's label to one short line of a session list.
const acpLabelMax = 40

// extractACPLabel takes --label out of args: the name a person or an app gives this editor session,
// which coop status --json shows on each of the session's boxes. It goes into a terminal and into
// other programs' lists, so it is one short printable line.
func extractACPLabel(command string, args []string) (label string, rest []string, err error) {
	example := command + ` --label "Zed, coop"`
	seen := false
	for i := 0; i < len(args); i++ {
		v, n, ok, verr := ui.FlagValue(args, i, "--label")
		if !ok {
			rest = append(rest, args[i])
			continue
		}
		if verr != nil {
			return "", nil, ui.MissingOptionValue("--label", command, example)
		}
		if seen {
			return "", nil, ui.RepeatedOption("--label", command)
		}
		if !validACPLabel(v) {
			return "", nil, ui.InvalidOptionValue(v, "--label", command,
				fmt.Sprintf("Use 1 to %d printable characters on one line, with no control characters.", acpLabelMax), example)
		}
		label, seen = v, true
		i += n - 1
	}
	return label, rest, nil
}

func validACPLabel(label string) bool {
	if label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > acpLabelMax {
		return false
	}
	return !strings.ContainsFunc(label, func(r rune) bool { return !unicode.IsPrint(r) })
}

// acpSessionID names the editor session this child's box belongs to, or "" outside one. It is the
// id of the supervisor that started the child, which every box of that supervisor receives
// (spawnBox), in the form coop net runs shows as session_id. A model probe has a supervisor of its
// own and is nobody's editor session.
func acpSessionID() string {
	id := os.Getenv("COOP_ACP_SUPERVISOR")
	if id == "" || forkspace.ExecutionRole(os.Getenv("COOP_ACP_ACTIVITY_ROLE")) == forkspace.ExecutionRoleProbe {
		return ""
	}
	return "acp-" + id
}

// cmdACP runs the box as an ACP agent over stdio: the repo mounts at its real
// host path (so the editor's absolute paths resolve, and the session history
// matches `coop`/`coop loop` — see resolveWorkdir) and no tty is allocated. The
// explicit Workdir forces the real path even if COOP_WORKDIR is set.
func (a *app) cmdACP(args []string) (int, error) {
	code, err := a.cmdACPRun(args)
	acpReportRefusal(err)
	return code, err
}

func (a *app) cmdACPRun(args []string) (int, error) {
	// The ACP proxy is ALWAYS in the path: it's coop's control point for the editor session —
	// restart resilience, plus rewriting the session so coop owns the toolbar (yolo, model default,
	// coop's plain/preset toolbar selectors). The OUTER process validates the args (fail fast), then
	// supervises; the INNER (COOP_ACP_INNER=1) runs the box.
	inner := args // the args the supervisor re-execs as `coop acp <inner>`; the inner re-parses them
	innerProcess := os.Getenv("COOP_ACP_INNER") != ""
	if innerProcess {
		lease, err := inheritedEditorLease()
		if err != nil {
			return 1, err
		}
		if lease != nil {
			a.editorLease = lease
			defer func() { _ = lease.file.Close(); a.editorLease = nil }()
		}
	}
	var parked parkedMounts
	if innerProcess && forkspace.ExecutionRole(os.Getenv("COOP_ACP_ACTIVITY_ROLE")) == forkspace.ExecutionRoleWarm && !acpHoldingChild() {
		closeCheck, err := parked.listen()
		if err != nil {
			return 1, err
		}
		defer closeCheck()
	}
	// The label comes off before every other option, in both processes, so no other parser reads
	// its text. The outer refuses a bad one before anything starts; the inner records it on its box.
	label, args, err := extractACPLabel("coop acp", args)
	if err != nil {
		return 2, err
	}
	// coop's own network flags come off first, in BOTH processes: the outer admits
	// with them, and the inner strips them again so the leftover check below still
	// sees only the who slot. The inner never admits — its authority arrives from
	// the supervisor as a proved reference.
	args, err = a.takeNetworkFlags(args)
	if err != nil {
		return 2, err
	}
	peerVals, args, err := extractPeer("coop acp", args)
	if err != nil {
		return 2, err
	}
	// Validate syntax now; account presence depends on the selected concrete lead below.
	peers, err := resolvePeerTargets("coop acp", peerVals, agents.Names())
	if err != nil {
		return 2, err
	}
	a.acpPeers = slices.Clone(peers)
	// The positional who-runs slot pins the session: a TARGET (provider[:model][/effort][@account],
	// so an editor's agent_servers entry runs ["acp","claude:opus@work"]) OR a PRESET NAME (routing +
	// role wiring; its lead is the agent). Parsed BEFORE the inner
	// env-override block so a preset-rotation rung (COOP_ACP_TARGET) still wins over the launch-time
	// model/account.
	model, profile, effort, fast := "", "", "", false
	tool, toolSet := "", false
	presetName := ""
	consumed := 0
	// takeWho classifies the positional who slot: a target folds its model/effort/account in and
	// sets the provider; a bare word is a preset name resolved below.
	takeWho := func(who string) error {
		if !isTargetHead(who) {
			presetName = who
			return nil
		}
		t, terr := agents.ParseTarget(who)
		if terr != nil {
			return terr
		}
		tool = t.Provider
		toolSet = true
		if terr := foldTarget(t, "coop acp", &model, &profile); terr != nil {
			return terr
		}
		effort, fast = t.Effort, t.Fast
		return nil
	}
	if len(args) > 0 {
		if strings.HasPrefix(args[0], "-") {
			return 2, unknownOptionErr(args[0], "coop acp", acpOptions)
		}
		if terr := takeWho(args[0]); terr != nil {
			return 2, terr
		}
		consumed = 1
	}
	// Reject leftover tokens rather than silently ignore them (loop/fork do the same) — the ACP
	// adapter takes no extra args, so `coop acp claude foo`/`--nope` is a mistake worth surfacing.
	if leftover := args[consumed:]; len(leftover) > 0 {
		return 2, extraArgErr(leftover[0], "coop acp", "coop acp [<target|preset>] [<options>]", acpOptions)
	}
	presetFromEnv := false
	// A running ACP session can switch its credential/preset/provider via coop's selector; the
	// supervisor re-execs the inner box with the resolved spawn target in the env
	// (COOP_ACP_TARGET, wire grammar) plus the preset whose roles mount (COOP_ACP_PRESET). The
	// target is the COMPLETE spawn intent — provider, model, account are taken from it verbatim
	// (empty slots mean the provider's defaults), so a provider switch or a cross-provider preset
	// rung fully replaces the launch identity instead of leaking the old lead's model/account.
	if innerProcess {
		if ps, selected := os.LookupEnv("COOP_ACP_PRESET"); selected {
			presetName, presetFromEnv = ps, true
		}
		if tv := os.Getenv("COOP_ACP_TARGET"); tv != "" {
			t, terr := agents.ParseTarget(tv)
			if terr != nil {
				// The environment can carry tokens, so this states the form and never echoes the value.
				return 2, &ui.UsageError{
					Headline: "Invalid COOP_ACP_TARGET for \"coop acp\"",
					Cause:    "Use an agent, with an optional model, effort and account, such as claude:opus/high@work.",
					Rows:     [][2]string{{"Help:", "coop help acp"}},
				}
			}
			tool, toolSet = t.Provider, true
			model, effort, fast, profile = t.Model, t.Effort, t.Fast, t.Account()
		}
		if os.Getenv(box.SessionNetworkCaptureEnv) != "" {
			bindings, err := applyACPAccountBindings(a.cfg, os.Getenv(acpAccountBindingsEnv))
			if err != nil {
				return 2, err
			}
			a.acpAccountBindings = bindings
		}
	}
	p, err := a.loadRunPreset("coop acp", presetName)
	if err != nil {
		if presetFromEnv {
			// The environment can carry tokens, so this never echoes the value.
			return 2, &ui.UsageError{
				Headline: "Invalid COOP_ACP_PRESET for \"coop acp\"",
				Cause:    "co:op could not load the preset it names.",
				Rows:     [][2]string{{"Help:", "coop help acp"}},
			}
		}
		return refusalExit(err), err
	}
	tool = presetLeadAgent(p, tool, toolSet)
	if tool == "" {
		// The editor cannot select a provider until ACP has started. Keep this choice
		// automatic so the live toolbar and account recovery still own the selection.
		if tool, err = a.firstSignedInAgent(); err != nil {
			return 1, err
		}
	}
	if !agents.Valid(tool) {
		return 2, noProviderErr("acp")
	}
	// Fail a bad credential fast, in the outer process, before spawning anything (the inner's
	// applyOneOff does the real selection).
	if profile != "" {
		if err := a.requireProfile(tool, profile); err != nil {
			return refusalExit(err), err
		}
	}
	// The supervisor's control turns the editor's fast mode on from it, and the inner box's
	// Codex config.toml or Claude command reads it.
	a.selectRunFast(tool, fast)
	if innerProcess && !toolSet {
		a.applyPreset(p, tool)
	} else {
		// The supervisor owns a rotation, not the preset's declared first rung. Keep the config's
		// credential truth intact while validating and expanding reachable targets; each inner
		// child receives and applies the exact concrete target through COOP_ACP_TARGET. Seeding
		// the first rung there would fill a later rung's empty model, effort and +fast with its own.
		a.preset = p
	}
	// The outer process owns the editor stream via the proxy; it builds coop's control layer (the
	// toolbar rewrite + preset/plain selectors) and re-execs `coop acp <inner>` (COOP_ACP_INNER
	// set) to run the box, the current selection carried in the env. The inner falls through to box.Run.
	if !innerProcess {
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return -1, err
		}
		ctrlModel := model
		if ctrlModel == "" {
			ctrlModel = a.cfg.ModelFor(tool)
		}
		ctrlEffort := effort
		if ctrlEffort == "" {
			ctrlEffort = a.cfg.EffortFor(tool)
		}
		// Admission happens ONCE, here, before any child: a toolbar provider switch
		// or a preset rung reuses this exact capture, so every provider this session
		// could spawn has to be in the scope its bundles derive from. Required
		// targets stay intact; optional toolbar choices contribute only complete
		// supported scopes. The control freezes that same scope after admission.
		initial := agents.Target{Provider: tool}
		if profile != "" {
			initial.Accounts = []string{profile}
		}
		if len(peerVals) > 0 {
			rungs := []agents.Target{initial}
			if a.preset != nil && !toolSet {
				rungs = a.preset.LeadTargets
			}
			// A lead or peer with no account to run fails the job, exit 1 as in cmdLoop: -1 lets the
			// error set the code, and refusalExit keeps 2 only for a malformed peer.
			leads, err := expandLadder(a.cfg, tool, rungs)
			if err != nil {
				return -1, err
			}
			peers, err = a.resolvePeersForLeads("coop acp", peerVals, leads)
			if err != nil {
				return refusalExit(err), err
			}
			a.acpPeers = slices.Clone(peers)
		}
		// Each account read waits for another box's renewal (at most 30 s each); the outer process
		// handles no signal yet, so an interrupt still ends that wait.
		scope, err := a.acpNetworkScope(context.Background(), repo, initial, peers, a.preset)
		if err != nil {
			return 1, err
		}
		// Admission marks the posture it resolved on the configuration it is given; a refresh
		// repeats it — this spec, these options — from the configuration as it stood before.
		admissionCfg := a.cfg.Clone()
		spec := box.RunSpec{
			Repo: repo, Workdir: repo, Agent: tool, Peers: scope, Preset: a.preset, NetworkClient: egress.ClientACP, NetworkAdmission: true,
			Homes: a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache,
		}
		options := a.network.admission()
		// An editor connects first: a box that cannot start yet is the session's wait to report
		// (acp_box_wait.go), not a reason to die before the editor gets an answer.
		options.ProjectBuild, options.HoldPending = box.DeferProjectBuild, true
		// The capture belongs to the SUPERVISOR: it lives as long as the editor
		// session, and each child receives a reference to it, never authority.
		a.acpCapture, err = a.admitACPNetwork(a.cfg, spec, options)
		if err != nil {
			return 1, err
		}
		if a.acpCapture != nil {
			a.acpNetworkTargets = slices.Clone(scope)
			// Admission passed, so a snapshot that fails to read here only leaves the names out.
			a.acpBrokeredMCP, _ = box.BrokeredMCPServers(admissionCfg, spec)
			a.acpAdmission = func(ctx context.Context) (*box.CapturedEgress, error) {
				return a.acpReadmit(ctx, admissionCfg, spec, options)
			}
			a.acpHoldAdmission = func(ctx context.Context) (*box.CapturedEgress, error) {
				held := spec
				held.Ctx, held.Peers = ctx, slices.Clone(spec.Peers)
				return box.AdmitHoldingNetwork(admissionCfg.Clone(), a.rt, held, options)
			}
		}
		defer a.acpCapture.Close()
		sel := acpctl.Selection{Account: profile, Preset: presetName}
		if toolSet {
			sel.Provider = tool
		}
		presets, skipped := a.acpPresetNames(repo)
		for _, s := range skipped {
			// The error quotes the preset's folder name, which a box can choose. stderr: stdout carries ACP.
			ui.Warn("%s — left out of the editor's preset list", ui.SafeInline(s.err.Error()))
		}
		// Admission above settled a.cfg.Egress to this session's network mode, and read the project's file.
		// One it found broken names nothing until it is fixed (readFixedProject), and the router has to
		// exist by then, or each of the session's boxes would race for the stable ports itself.
		connectedBroken := a.acpCapture != nil && a.acpCapture.BrokenFile
		var ports []int
		if !connectedBroken {
			pj, err := project.Load(repo)
			if err != nil {
				return -1, err
			}
			ports = pj.Serve.Ports
		}
		serve := editorServePorts(egress.Mode(a.cfg.Egress), repo, ports)
		// The session forwards the stable ports to whichever of its boxes is live, while that box serves.
		a.acpServe = nil
		if (len(serve) > 0 || connectedBroken) && a.acpSupervise == nil {
			a.acpServe = startACPServeRouter(serve)
			a.acpServe.runtime = &a.rt
			defer a.acpServe.Close()
			serve = a.acpServe.Ports()
		}
		ctrl := acpctl.New(a.cfg, tool, ctrlModel, ctrlEffort, repo, sel, presets, serve, acpHost())
		ctrl.DesktopOptions = os.Getenv("COOP_DESKTOP_ACP") == "1"
		a.acpServe.reportTo(ctrl)
		if a.acpCapture != nil {
			ctrl.LimitNetworkTargets(scope)
		}
		// An offline box reaches no provider, so its agent's failed sign-in check reads like a lost
		// sign-in. This session's own --egress offline says so instead; an offline mode from COOP_EGRESS
		// or the project runs as before, as a loop's does.
		if mode := a.network.Mode; mode != nil && *mode == egress.None {
			ctrl.MarkOffline()
		}
		a.startEditorNotice(ctrl, skipped)
		if a.acpSupervise != nil {
			return a.acpSupervise(inner, ctrl)
		}
		return a.cmdACPSupervise(inner, ctrl)
	}
	if err := a.applyOneOff(tool, model, profile, effort); err != nil {
		return refusalExit(err), err
	}
	peers, err = a.resolvePeers("coop acp", peerVals)
	if err != nil {
		return refusalExit(err), err
	}
	a.acpPeers = slices.Clone(peers)
	// Built AFTER the model selection, so an ACP command that is the agent's own binary can carry
	// the resolved model as a flag. tool passed agents.Valid above, so this can't miss.
	cmd := acpCommand(a.cfg, tool)
	repo, img, err := a.resolveLaunchImage()
	if err != nil {
		return -1, err
	}
	lead := "" // named peers (or a preset) opt the session into the second-opinion directive
	if len(peers) > 0 || a.preset != nil {
		lead = tool // a preset's routing contract mounts via ConsultLead too
	}
	var extra []string
	// Under a supervisor, give the box a deterministic identity: --cidfile lets the supervisor
	// tear it down by id even before its labels are queryable (see cmdACPSupervise's stop()).
	// A FILTERED child has no `docker run` to write one: its agent container is created by the
	// gateway engine, which records the exact id itself and refuses every unqualified runtime
	// argument. Its teardown is the cancellation below; after a kill, the next filtered launch
	// settles it (runBox).
	if cid := os.Getenv("COOP_ACP_CIDFILE"); cid != "" && os.Getenv(box.SessionNetworkCaptureEnv) == "" {
		extra = append(extra, "--cidfile", cid)
	}
	activityRepo, forkIdentity, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return 1, err
	}
	var serveBinds map[int]int
	var serveTaken map[int]bool
	if innerProcess {
		if serveBinds, serveTaken, err = decodeServeBinds(os.Getenv(acpServeBindsEnv)); err != nil {
			return 1, err
		}
	}
	spec := box.RunSpec{
		ServeBinds: serveBinds, ServeTaken: serveTaken,
		// A supervisor (which reconnects the box) passes COOP_ACP_SUPERVISOR; that tags
		// the box so build/update can restart it and the supervisor can kill exactly it.
		Image: img, Repo: repo, Workdir: repo, Cmd: cmd, ForceNoTTY: true, Agent: tool, Serve: true, NetworkClient: egress.ClientACP,
		SupervisorID: os.Getenv("COOP_ACP_SUPERVISOR"), ShareACPSessions: true,
		MCPHandoffID: acpMCPIDFromEnv(),
		ConsultLead:  lead, Peers: peers, Preset: a.preset, Quiet: true,
		ExtraArgs:    extra,
		ActivityRepo: activityRepo, ActivityKind: forkspace.ExecutionACP,
		ActivityRole:    forkspace.ExecutionRole(os.Getenv("COOP_ACP_ACTIVITY_ROLE")),
		ActivitySource:  os.Getenv("COOP_ACP_SUPERVISOR"),
		ActivitySession: acpSessionID(), ActivityLabel: label,
		Homes: a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache,
	}
	spec.HandshakeOnly = os.Getenv(acpHandshakeEnv) == "1"
	if innerProcess && spec.ActivityRole == forkspace.ExecutionRoleWarm && !spec.HandshakeOnly {
		spec.OnParkedMounts = parked.register
		spec.ExpectedShares = os.Getenv(acpSharingEnv)
		if spec.ExpectedShares == "" {
			return 1, errors.New("missing file approval identity for the parked editor box")
		}
	}
	spec.OnServiceLaunchWait, spec.OnOwnBoxesHoldLaunch = acpLaunchWaitReporter()
	controllerJob, err := box.ControllerJobFromEnvironment()
	if err != nil {
		return 1, err
	}
	spec.ControllerJob = controllerJob
	if forkIdentity != nil {
		spec.ActivityKind = forkspace.ExecutionForkACP
		spec.ForkName = forkIdentity.Name
		spec.ForkGeneration = string(forkIdentity.Generation)
		spec.ForkOwner = forkctl.ForkContainerOwner(activityRepo, forkIdentity.Name, forkIdentity.Generation)
	}
	// A holding child runs no turn to use them, and listing the queues reads the project's file.
	if claimant, ok := sessionTaskClaimant(spec); ok && !acpHoldingChild() {
		spec.TaskTools = a.sessionTaskTools(repo, tool, claimant)
		// The supervisor named this child's channel volume, so it can remove it if it kills us.
		if name := os.Getenv(acpTaskChannelEnv); spec.TaskTools != nil && box.ValidTaskChannelVolume(name) {
			spec.TaskChannelVolume = name
		}
	}
	// This child's network authority arrives from the supervisor that started it,
	// as a reference it must prove against the owner-private store. A child
	// admits nothing: an approval that lands mid-session cannot widen it — the
	// supervisor replaces the child instead (acp_refresh.go).
	capture, err := box.CapturedEgressFromEnvironment(a.cfg, spec)
	if err != nil {
		return 1, err
	}
	defer capture.Close()
	if capture == nil {
		if err := a.requireLaunchImage(repo, img); err != nil {
			return 1, err
		}
	}
	// Even an open Apple box can be waiting on its host for VM admission.
	// Give it the same chance to cancel as a filtered child's gateway.
	if capture != nil || a.rt.IsApple() {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		spec.Ctx = ctx
	}
	if capture != nil {
		if err := validateACPAccountBindings(a.cfg, spec, a.acpAccountBindings); err != nil {
			return 1, err
		}
		if !spec.ControllerJob {
			a.inheritACPSweep(spec.SupervisorID)
		}
		// Rebuild the concrete credential scope after the child applied its lead
		// target and preset. This is the final boundary before any provider home is
		// mounted, and catches role/default-account drift hidden by a portable sibling.
		if _, err := box.NetworkProviderBundles(spec.Ctx, a.cfg, spec); err != nil {
			return 1, fmt.Errorf("selected ACP scope is no longer available under this session's network rules: %w", err)
		}
		spec.CapturedEgress = capture
	}
	acpReportLaunch(&spec)
	code, err := a.runBox(spec)
	return stoppedQuietly(spec.Ctx, code, err)
}

// stoppedQuietly keeps an editor child's run quiet when its supervisor stopped it. The supervisor
// ends a parked, replaced or retiring child with a signal, which cancels ctx, and that is the end
// of the child's job, not a failure: a bare "✗ interrupted" per parked box ended every clean editor
// disconnect. The exit status and errors.Is still see the cancellation, and anything else that went
// wrong, a cleanup on the way out included, still prints.
func stoppedQuietly(ctx context.Context, code int, err error) (int, error) {
	if ctx != nil && ctx.Err() != nil && box.Interrupted(err) {
		return code, ui.Reported(err)
	}
	return code, err
}

func desktopACPStep(step string) {
	fmt.Fprintln(os.Stderr, "coop-desktop-start", step)
}

// Opening the holding session completes the editor handshake. Its box can
// still be queued or building, so report that wait separately until serving.
func desktopBoxStep(step string) {
	if os.Getenv("COOP_DESKTOP_ACP") == "1" {
		desktopACPStep("hold-" + step)
	}
}

// A desktop session can start several children at once. Read the host's retained
// runs once alongside the repo sweep, before any child can need an old port.
// Check readiness last so a slow sweep cannot age the answer out before spawn.
func (a *app) sweepDesktopACP(repo string) bool {
	if a.acpCapture == nil || os.Getenv("COOP_DESKTOP_ACP") != "1" || a.ensureRuntime() != nil {
		return false
	}
	desktopACPStep("cleanup")
	var recovery sync.WaitGroup
	recovery.Go(a.recoverDesktopACP)
	a.sweepBeforeFirstBox(repo)
	recovery.Wait()
	return true
}

func (a *app) prepareACPBoxes(repo string) error {
	if a.sweepDesktopACP(repo) {
		desktopACPStep("image")
		return a.ensureACPImage()
	}
	if err := a.ensureACPImage(); err != nil {
		return err
	}
	a.sweepBeforeFirstBox(repo)
	return nil
}

// ensureACPImage builds the box image when it is missing, so a pruned or never-built image is a
// slow first connect instead of a dead adapter. A present image is a cheap existence check and no
// build at all — this is not a freshness check, only a "can anything run" one.
//
// The build's own stdout/stdin are redirected: on this path os.Stdout is the JSON-RPC wire to the
// editor and os.Stdin carries its requests, so docker chatter there would corrupt the protocol and
// reading it would swallow the editor's initialize. ui.* already writes only to stderr, so the
// narration lands in the editor's agent log where the user can see why the first connect is slow.
func (a *app) ensureACPImage() error {
	if a.cfg.Egress == "filtered" {
		// Never build the unused ordinary project tag on an editor connect. A box that cannot start
		// yet is not a failure here: the session connects and waits. Nor is failing to look, which
		// proves nothing: the first child's own proofs decide, and the wait takes over if they refuse.
		if a.acpCapture == nil {
			return errors.New("a filtered editor session needs the policy its supervisor admitted")
		}
		if err := a.acpBoxWait.refresh(context.Background()); err != nil {
			acpproxy.Trace("box wait: could not look: %v", err)
		}
		return nil
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return err
	}
	img := box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	if box.ImageExists(a.rt, img) {
		return nil
	}
	// `image inspect` fails the same way whether the image is missing or the daemon is gone, so
	// probe the daemon before blaming the image — otherwise a stopped Docker is reported as a
	// build the editor should wait through.
	if err := a.rt.EnsureDaemon(); err != nil {
		return ui.CommandFailed("Could not prepare the co:op box", runtimeUnavailableReason(a.rt.Name, err),
			[2]string{"", runtimeUnavailableAction(a.rt.Name, err, "reconnect your editor")})
	}
	ui.Heading("Checking the co:op box")
	ui.Note("  The box image is missing.")
	if a.cfg.Egress == "" || a.cfg.Egress == "open" {
		ui.Note("  Building it now…")
	}
	release, err := a.desktopBudget().build(context.Background(), false)
	if err != nil {
		return err
	}
	defer release()
	desktopBoxStep("build")
	if err := box.BuildWith(a.rt, a.cfg, repo, false, resolveVersion(), strings.NewReader(""), os.Stderr); err != nil {
		return ui.CommandFailed("Could not prepare the co:op box", err.Error(),
			[2]string{"", "Fix what the build reported above, then reconnect your editor."})
	}
	desktopBoxStep("ready")
	ui.Pass("Box ready")
	return nil
}

// leadAnswerGrace is how long the warm fan-out waits for the editor's initialize to be answered
// before starting anyway. It is a backstop for a lead that never answers, not a delay anyone should
// feel: a provider switch is a human decision, many seconds away, and the fills take about a second.
const leadAnswerGrace = 3 * time.Second

// acpFanOut keeps the lead's own spawn from starting warm boxes. Editors open the
// gate at initialization or after a grace period. Super Agent waits for a prompt.
type acpFanOut struct {
	lead    func() string                             // the provider the session runs now
	waiting func() bool                               // the session's own box is not up yet (acpBoxWait.waitingNow)
	fill    func(string)                              // re-centre the pool on this provider
	after   func(time.Duration, func()) (stop func()) // schedules the grace start; nil is time.AfterFunc
	open    atomic.Bool
	once    sync.Once
}

func (f *acpFanOut) start() {
	f.once.Do(func() {
		f.open.Store(true)
		f.fillNow(f.lead())
	})
}

func (f *acpFanOut) fillNow(active string) {
	if !f.waiting() { // otherwise the fan-out comes when the session's box can start (boxOpened)
		f.fill(active)
	}
}

// rebalance re-centres the pool after a spawn, once the fan-out has started.
func (f *acpFanOut) rebalance(active string) {
	if f.open.Load() {
		f.fillNow(active)
	}
}

// arm starts the fan-out by itself after grace: a lead that never answers (a box that waits out a
// reset, or fails outright) must still leave the other providers ready. A project with services goes
// without this. Every box takes the service launch lock to start them, so the lead must get there
// first, however long that takes, and a later box then joins what the lead started.
func (f *acpFanOut) arm(hasServices bool, grace time.Duration) (stop func()) {
	if hasServices {
		return func() {}
	}
	if f.after != nil {
		return f.after(grace, f.start)
	}
	timer := time.AfterFunc(grace, f.start)
	return func() { timer.Stop() }
}

// acpProjectHasServices reports whether a box in repo may start project services. A project file that
// does not load ends the session elsewhere, with its reason.
func acpProjectHasServices(repo string) bool {
	pj, err := project.Load(repo)
	return err == nil && box.ComposeFileAt(repo, pj.ComposeRel()) != ""
}

// cmdACPSupervise serves the editor on stdio and runs the real `coop acp <rest>` as a
// child (COOP_ACP_INNER set so the child runs the box, not another supervisor). When
// the child's container dies, acpproxy starts a new child and replays the ACP
// handshake, so the editor never sees a disconnect (see internal/acpproxy).
func (a *app) cmdACPSupervise(rest []string, ctrl *acpctl.Control) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("locate the coop binary: %w", err)
	}
	inner := append([]string{"acp"}, rest...)
	// A per-supervisor id, stamped on this supervisor's boxes (coop.sup=<id>) so it can
	// kill exactly its own box(es) on teardown — not other agents' supervised boxes.
	superID := newSupervisorID()
	a.acpServe.holdFor(superID)

	// SIGHUP → a graceful reload (re-exec the freshly-built binary in place). SIGTERM/SIGINT stay
	// STOP (below), so coop is always stoppable. A reloaded process starts with SIGHUP ignored
	// (execACPReload), so it listens here, before anything slow and before it starts any child.
	reload := make(chan struct{}, 1)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		<-hup
		select {
		case reload <- struct{}{}:
		default:
		}
	}()

	// A SIGHUP re-exec left us its state: restore the controller's selection and hand the proxy
	// snapshot to Run so the editor's live threads are re-established on the first (fresh) box. A
	// missing/corrupt file degrades to a fresh start (new threads still work).
	var resume *acpproxy.Snapshot
	if st := a.acpResume; st != nil {
		ctrl.Restore(st.Ctrl)
		resume = &st.Proxy
		acpproxy.Trace("resumed from re-exec: %d session(s)", len(st.Proxy.Sessions))
		if st.PriorSupervisor != "" { // the previous generation's sweep failed — one retry, still before any box spawns
			if cerr := a.reapACPBoxes(st.PriorSupervisor); cerr != nil {
				ui.Warn("acp reload: previous generation's box cleanup failed again (%v) — a box labelled %s may linger until this supervisor exits", cerr, st.PriorSupervisor)
			}
		}
	}

	// Filtered sessions connect before their project box is ready. rebalance is not armed yet, so the
	// wait reaches it through this name: it fires only once a blocked session clears, long after.
	restarter := &acpproxy.Restarter{}
	var boxOpened func()
	boxYield := func() {} // a first check can come before the pool exists, with nothing parked yet
	boxRepo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	if err := a.prepareEditorSession(boxRepo, superID); err != nil {
		return 1, err
	}
	defer func() { _, _ = a.finishEditor(errors.New("editor startup did not finish"), false) }()
	a.acpBoxWait = a.newACPBoxWait(ctrl, restarter, box.RunSpec{Repo: boxRepo, Workdir: boxRepo, Agent: ctrl.LeadProvider(), Network: a.cfg.Network, SupervisorID: superID},
		func() { boxOpened() }, func() { boxYield() })
	defer a.acpBoxWait.close() // from here on, a rebuild may be running in its own process group

	// The image is the one thing every child needs and no child can create. Build it HERE — once, in
	// the supervisor, before the warm pool fans out and before Run's first factory call — or each
	// spawn fails on a missing image and the proxy burns its rapid-fail cap on a condition that can
	// never succeed by retrying, leaving the editor with "agent exited 5 times" and the real cause
	// buried in its agent log. One supervisor spawns every child, so this is the single-flight point.
	if err := a.prepareACPBoxes(boxRepo); err != nil {
		return 1, err
	}

	// Keep a box warm per OTHER signed-in provider so a provider switch swaps to a hot adapter
	// (proxy replay only) instead of cold-booting one (measured 2026-09-19: ~0.8 s unrestricted, ~5.8 s
	// filtered). Behind the factory: a miss cold-spawns, so correctness is unaffected. COOP_ACP_WARM=0
	// opts out (a low-RAM escape hatch).
	warm := a.cfg.ACPWarm
	// The image a box starts from now. A warm box records it and is reused only while it still is — a
	// `coop build` mid-session must not leave a switch on the old one.
	currentImage := func(ctx context.Context) string {
		if a.acpCapture != nil {
			image, _ := box.FilteredImageIdentity(ctx, a.rt, a.currentACPCapture())
			return image
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return ""
		}
		return a.rt.ImageID(box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride))
	}
	// Stopping cancels warm fills still in flight: one that has not launched launches nothing, so the
	// pool's reap does not wait for a box nobody will use.
	warmFills, cancelWarmFills := context.WithCancel(context.Background())
	var desktop *desktopWarmer
	if budget := a.desktopBudget(); warm && budget != nil && os.Getenv("COOP_DESKTOP_ACP") == "1" {
		desktop = &desktopWarmer{budget: budget, changed: make(chan struct{}, 1)}
	}
	pool := acpctl.NewWarmPool(warm, func(provider string) (parked *acpproxy.Child, err error) {
		if err := warmFills.Err(); err != nil {
			return nil, err
		}
		if a.acpBoxWait.waitingNow() {
			return nil, errACPBoxWaiting
		}
		if desktop != nil {
			lease := desktop.budget.spare()
			if lease == nil {
				desktop.retry.Store(true)
				return nil, nil
			}
			defer func() { lease.track(parked) }()
		}
		// Prove the image in the background. Without its identity no parked box
		// can be lent, so skip this fill and try again on the next rebalance.
		image := currentImage(warmFills)
		if image == "" {
			acpproxy.Trace("warm pool: skipping %s, cannot read the box image's id", provider)
			return nil, nil
		}
		// On the account the selector's Auto would pick, so the switch it serves can match it.
		target := ctrl.ResolveNetworkTarget(agents.Target{Provider: provider})
		launch := warmFills
		if desktop != nil {
			launch = context.WithValue(launch, desktopSpareSlot{}, true)
		}
		child, err := a.spawnBox(launch, self, inner, superID, ctrl, target, "", true, os.Stderr, forkspace.ExecutionRoleWarm)
		if child != nil {
			child.Image = image
		}
		return child, err
	})
	// Once open, the pool follows provider switches and drops any spare of the active one.
	fanOut := &acpFanOut{lead: ctrl.LeadProvider, waiting: a.acpBoxWait.waitingNow, fill: func(active string) {
		if desktop != nil {
			desktop.notify()
			return
		}
		go func() {
			if warmFills.Err() == nil {
				pool.Rebalance(active, ctrl.SpawnableProviders(active))
			}
		}()
	}}
	rebalance := fanOut.rebalance
	// The box moved onto publishes the ports a fixed file names, so they are read before it starts.
	var fixedProject sync.Once
	a.acpBoxWait.unblocked = func() {
		if a.acpCapture != nil && a.acpCapture.BrokenFile {
			fixedProject.Do(func() { a.readFixedProject(ctrl, boxRepo, superID) })
		}
	}
	boxOpened = func() {
		a.acpBoxWait.unblocked()
		rebalance(ctrl.LeadProvider())
	}
	boxYield = pool.Drain
	a.acpBoxWait.served = func() { rebalance(ctrl.LeadProvider()) }
	// A filtered session follows `coop approve` without the editor reconnecting: it admits again when
	// the host's approval generation moves and replaces its boxes between turns (acp_refresh.go). A
	// replacement starts parked, like a warm box, on the selection the next spawn would use; parked
	// boxes of a replaced policy stop at once, and the pool refills from the current one.
	a.acpRefresh = a.newACPNetworkRefresh(ctrl, restarter, func() {
		go func() {
			pool.Drain()
			rebalance(ctrl.LeadProvider())
		}()
	}, func(ctx context.Context, want acpSpawn) (*acpproxy.Child, error) {
		child, err := a.spawnBox(ctx, self, inner, superID, ctrl, want.target, want.preset, want.ok, os.Stderr, forkspace.ExecutionRoleWarm)
		if err == nil && child.SetActive != nil {
			child.SetActive(false)
		}
		return child, err
	})
	// Desktop conversations initialize while the user types. Neither that handshake nor
	// the editor grace timer should let spare boxes race the first message.
	hooks := ctrl.Hooks()
	if desktop != nil {
		go desktop.run(warmFills, pool, ctrl, a.acpBoxWait.waitingNow)
		hooks.PromptWritten = func() {
			desktop.prompted.Store(time.Now().UnixNano())
			go fanOut.start()
			desktop.notify()
		}
	} else if warm && os.Getenv("COOP_DESKTOP_ACP") == "1" {
		hooks.PromptWritten = sync.OnceFunc(func() { go fanOut.start() })
	} else if warm {
		ctrl.OnInitialized(fanOut.start)
		defer fanOut.arm(acpProjectHasServices(boxRepo), leadAnswerGrace)()
	}
	factory := func(ctx context.Context) (*acpproxy.Child, error) {
		if a.editor != nil {
			changed, err := a.editor.policyChanged(ctx)
			if err != nil {
				return nil, restartFailure(acpproxy.ErrEditorSharing, err)
			}
			if a.editor.requested.Swap(false) || changed {
				if err := a.checkpointEditor(pool, ctrl, changed); err != nil {
					return nil, restartFailure(acpproxy.ErrEditorCheckpoint, err)
				}
			}
		}
		t, psName, ok := ctrl.SpawnTarget()
		if err := ctrl.ValidateNetworkTarget(t, psName); err != nil {
			return nil, errors.Join(acpproxy.ErrEditorTarget, err)
		}
		// A box starting anyway starts under the newest approval. Admitting may take a moment, so it
		// comes before the check below.
		a.acpRefresh.adopt()
		if err := ctx.Err(); err != nil {
			return nil, err // a superseded spawn launches nothing — nor takes a parked box it would leak
		}
		spawn := acpSpawn{target: t, preset: psName, ok: ok}
		child, kind := a.acpRefresh.take(spawn), "replacement"
		// A parked box was started for a state of the project's box that may have passed.
		fits := func(child *acpproxy.Child) *acpproxy.Child {
			return checkedParkedChild(child, a.acpBoxWait.blockedNow())
		}
		child = fits(child)
		if child == nil && pool.HasCandidate(t.Provider) &&
			acpctl.WarmSwitch(t, psName, ok, a.cfg.ModelFor(t.Provider), a.cfg.EffortFor(t.Provider)) &&
			a.warmCheckoutProven(ctx, ctrl, t, psName) {
			child, kind = fits(pool.Checkout(t.Provider, t.Account(), currentImage(ctx), acpPolicy(a.currentACPCapture()))), "warm"
		}
		if child == nil {
			// A cold start spends real work, and one that cannot pass its proofs burns the proxy's
			// rapid-fail cap. A failure to look proves nothing, so the child's own proofs decide.
			if err := a.acpBoxWait.refreshStale(ctx); err != nil {
				acpproxy.Trace("box wait: could not look: %v", err)
			}
			var err error
			if child, err = a.spawnBox(ctx, self, inner, superID, ctrl, t, psName, ok, os.Stderr, forkspace.ExecutionRoleActive); err != nil {
				return nil, err
			}
			kind = "cold"
		}
		acpproxy.Trace("spawn: %s box for %s@%s", kind, child.Provider, child.Account)
		a.acpRefresh.started(child)
		a.acpBoxWait.started(child)
		if !child.HoldPrompts && acpProjectHasServices(boxRepo) {
			switch {
			case kind == "cold":
				a.acpBoxWait.awaitAnswer()
			case kind == "warm" && a.acpCapture == nil:
				a.acpBoxWait.warmTaken(child)
			}
		}
		a.acpServe.setLive(child.ServeBinds)
		a.acpServe.setLivePID(child.ServePID)
		a.acpServe.follow(child.ServeContainer)
		rebalance(child.Provider)
		return child, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	reapPool := func() { cancelWarmFills(); pool.Reap() }
	defer reapPool() // Stop held warm boxes on any exit path; the label sweep still reaps their containers
	// Thread bindings outlive this process: a reopened thread's session/load must reach the provider and
	// native session the conversation actually continued on, not the transcript stub its editor id names.
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	// This session's boxes start its project services as superID's own Compose project.
	if a.editor == nil {
		waitServices := a.listEditorServices(ctrl, repo, superID)
		defer waitServices()
	}
	bindingsDir, err := box.ACPThreadBindingsDir(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	bindings := acpctl.OpenThreadBindings(bindingsDir)
	source, imported, err := box.LegacyACPThreads(ctx, a.cfg, repo, bindingsDir, bindings.ForkImported)
	if err != nil {
		return 1, err
	}
	if err := bindings.ImportFork(ctx, source, imported); err != nil {
		return 1, fmt.Errorf("recover isolated editor threads: %w", err)
	}
	// A thread reopened here after its editor restarted keeps the task claims its agent made.
	followThreadClaims(ctx, a.cfg, repo, bindings)
	closeRefresh := a.acpRefresh.start(ctrl)
	defer closeRefresh()
	stopCheckpoints := a.watchEditor(ctx, ctrl, restarter)
	defer stopCheckpoints()
	a.startSavedRetries(ctx)
	a.acpBoxWait.start()
	// The parked boxes — and a replacement still waiting — are independent of the active one, so they
	// stop while it does; the calls after Run then wait for that same teardown to finish.
	stopping := func() { go reapPool(); go closeRefresh(); go a.acpBoxWait.close() }
	if s := a.editor; s != nil && os.Getenv("COOP_DESKTOP_ACP") == "1" {
		hooks.FreshCheckout = func() bool {
			if a.acpBoxWait.blockedNow() {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.closed || s.owner == nil || s.fork != nil || s.requested.Load() || s.review != "" {
				return false
			}
			changed, err := s.owner.PolicyChanged(ctx)
			return err == nil && !changed && !s.owner.CheckpointDue(ctx)
		}
	}
	hooks.HeldCommand = a.acpBoxWait.heldCommand
	err = acpproxy.RunWith(ctx, os.Stdin, os.Stdout, factory, hooks, acpproxy.RunOpts{NoEditorHostAccess: true, RestrictedNetwork: a.acpRestrictedNetwork(), Resume: resume, Reload: reload, Bindings: bindings, Stopping: stopping, Restarter: restarter, ChildFailed: a.acpBoxWait.childFailedHook()})
	// Run stopped the active box. Wait here for the parked boxes and a waiting replacement too: no
	// inner child of this generation may run when its project services go, and a reload's execve
	// would skip the deferred calls.
	stopCheckpoints()
	reapPool()
	closeRefresh()
	a.acpBoxWait.close()
	// A SIGHUP reload: write the combined state to a 0600 temp file and re-exec THIS binary in place —
	// same PID + fd 0/1/2, so the editor's transport never breaks. The re-exec'd process regenerates
	// its own superID and owns the next box.
	if snap, ok := acpproxy.ReloadSnapshot(err); ok {
		// Sweep any box still labelled with THIS superID before exec — a warm spawn that was mid-flight
		// (reap only stops boxes already parked) would otherwise reparent to init and never be reaped
		// (the re-exec'd process uses a fresh superID). Safe here: Run already stopped the active box
		// and no new box is spawned until after exec, so nothing we need is swept. The exec would
		// also end any task-channel removal still running, so it finishes first.
		a.acpTaskChannels.Wait()
		sweepErr := a.reapACPBoxes(superID)
		warning, prior := acpReloadAfterCleanup(superID, sweepErr)
		if warning != "" {
			ui.Warn("%s", warning)
		}
		// The next generation starts its own project under its own id. This one's label names the same
		// pid, so no sweep could take it before the whole supervisor exits. A box the sweep missed
		// may still use the services, so they stay with it; the next generation's sweep and the
		// orphan sweep after the supervisor exits take both.
		if sweepErr == nil {
			sweepErr = a.removeACPServices(repo, superID)
		}
		key, stopErr := a.finishEditor(sweepErr, true)
		if stopErr != nil && a.editor != nil {
			return 1, stopErr
		}
		_ = box.SetOwnServeHolder(superID, 0) // the exec skips the router's Close, and the next generation names its own
		path, werr := acpctl.WriteResumeState(acpctl.ResumeState{CheckoutReview: a.editor.reviewID(), Checkout: key, Proxy: *snap, Ctrl: ctrl.Snapshot(), PriorSupervisor: prior})
		if werr != nil {
			return 1, fmt.Errorf("acp reload: %w", werr)
		}
		if xerr := execACPReload(self, os.Args, append(os.Environ(), "COOP_ACP_RESUME_STATE="+path)); xerr != nil {
			os.Remove(path)
			return 1, fmt.Errorf("acp reload: exec %s: %w", self, xerr)
		}
		return 0, nil // unreachable — execve replaced the process on success
	}
	// Final teardown sweep, once, when the whole supervised session ends: a per-generation Stop
	// removes only its own box (by cidfile), so the last live generation — or a box orphaned by a
	// swap — is cleaned up here by this supervisor's id. (Doing this per-generation would kill the
	// just-spawned next box, which shares the id, fork-bombing the supervisor on the first resume.)
	// The session's project services go after its boxes, which hold their network, and stay when a
	// box could not be removed: the start sweep takes them once this supervisor is gone.
	// A child stopped just now may still be removing its task-channel volume; exiting would orphan
	// it, so wait (each removal is bounded) before the final sweep.
	a.acpTaskChannels.Wait()
	cleanupErr := a.reapACPBoxes(superID)
	if cleanupErr == nil {
		if serviceErr := a.removeACPServices(repo, superID); a.editor != nil {
			cleanupErr = serviceErr
		}
	}
	key, cleanupErr := a.finishEditor(cleanupErr, false)
	if s := a.editor; s != nil && s.fork == nil && cleanupErr == nil {
		ctx, cancel := context.WithTimeout(context.Background(), savedSessionLimit)
		a.retrySavedSessions(ctx, s.project, func(saved string) bool { return saved == key })
		cancel()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return 1, errors.Join(err, cleanupErr)
	}
	return 0, cleanupErr
}

// execACPReload replaces this supervisor with a fresh run of itself in the same process. A caught
// signal goes back to its default across exec, and for SIGHUP that is to kill: a second SIGHUP
// before the new process listened would end the session and its threads instead of reloading it.
// An ignored signal stays ignored across exec, and signal.Notify takes it back, so the new process
// is deaf to SIGHUP until it listens. One that arrives in between asks for the reload already under
// way.
func execACPReload(self string, args, env []string) error {
	signal.Ignore(syscall.SIGHUP)
	return syscall.Exec(self, args, env)
}

// readFixedProject gives a session that connected while the project's file did not load what that file
// says for the session as a whole, now that it does and a real box can start: the stable ports its
// boxes publish, and the project services new threads hear about.
func (a *app) readFixedProject(ctrl *acpctl.Control, repo, superID string) {
	pj, err := project.Load(repo)
	if err != nil {
		return // broken again: the next box refuses, and the wait says so
	}
	a.acpServe.add(editorServePorts(egress.Mode(a.cfg.Egress), repo, pj.Serve.Ports))
	a.listEditorServices(ctrl, a.editor.workspace(repo), superID)()
}

// acpReloadAfterCleanup decides what a failed pre-exec box sweep means for a SIGHUP reload: the
// reload goes ahead. A SIGHUP reload is the person's way to put an editor session on a fresh box
// (coop help acp), so one transient `docker ps` / `rm -f` failure must not end it; Run already stopped the
// active box, and anything the sweep missed still carries this supervisor's label, so the next
// generation retries the sweep (PriorSupervisor) and the orphan sweep reaps it once the supervisor
// is gone. Only the reload path is this lenient — the final teardown sweep returns its error.
func acpReloadAfterCleanup(superID string, sweepErr error) (warning, priorSupervisor string) {
	if sweepErr == nil {
		return "", ""
	}
	return fmt.Sprintf("acp reload: box cleanup failed (%v) — reloading anyway; the next generation retries the sweep", sweepErr), superID
}

func (a *app) reapACPBoxes(superID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), acpCleanupTimeout)
	defer cancel()
	rt := a.editorRuntime()
	if _, err := rt.RemoveByLabel(ctx, box.LabelSupervisor, superID); err != nil {
		return err
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return err
	}
	authorityRepo, _, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return err
	}
	// Best effort, like the per-child sweep: a volume still mounted waits for the next one.
	_, _ = box.ReapOrphanChannels(ctx, rt, repo)
	return forkspace.RemoveDeadExecutionsBySource(authorityRepo, superID)
}

// removeACPServices removes the private Compose project the inner children of superID started in
// workspace, with its networks and volumes, as a loop removes its own at a clean exit: by the labels
// Compose wrote, so a missing or broken Compose file cannot keep it. Never while an inner child of
// superID still runs, since that child may be using the services or starting them, and never for an
// empty id, which names the development project. The services are the session's scratch, so a
// project that stays only warns; the start sweep takes it once the supervisor is gone.
func (a *app) removeACPServices(project, superID string) error {
	return a.retireACPServices(project, superID, true)
}
func (a *app) retireACPServices(project, superID string, volumes bool) error {
	rt := a.editorRuntime()
	if superID == "" || !rt.SupportsCompose() {
		return nil
	}
	workspace := a.editor.workspace(project)
	var err error
	if a.acpChildren.running(superID) {
		err = errors.New("one of its boxes is still running")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), acpServicesCleanupTimeout)
		err = box.StopServicesForOwner(ctx, rt, workspace, project, superID, volumes)
		cancel()
	}
	if err != nil {
		ui.Warn("could not remove this editor session's services (Compose project %s): %v", box.ComposeProjectFor(workspace, superID), err)
	}
	return err
}

// acpChildGroups are the process groups of the inner children each supervisor id started, kept until
// each is seen gone: the proof removeACPServices needs that none of a session's children still runs.
type acpChildGroups struct {
	mu     sync.Mutex
	groups map[int]*acpChildGroup // process group → the child leading it
}

// acpChildGroup is one inner child's entry, so a child that stops removes its own entry and never one
// a later child with a reused pid added.
type acpChildGroup struct{ superID string }

func (g *acpChildGroups) add(superID string, pgid int) *acpChildGroup {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.groups == nil {
		g.groups = map[int]*acpChildGroup{}
	}
	child := &acpChildGroup{superID}
	g.groups[pgid] = child
	return child
}

func (g *acpChildGroups) remove(pgid int, child *acpChildGroup) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.groups[pgid] == child {
		delete(g.groups, pgid)
	}
}

// running reports whether a process group superID started still runs (processidentity.GroupAlive).
func (g *acpChildGroups) running(superID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for pgid, child := range g.groups {
		if child.superID != superID {
			continue
		}
		if processidentity.GroupAlive(pgid) {
			return true
		}
		delete(g.groups, pgid)
	}
	return false
}

// acpChildCapture renders a supervisor's network authority as the reference ONE
// child launch proves. Each child gets its own attempt identity, so `coop net
// runs` relates a run to the child that produced it; the session identity is the
// supervisor's, which is what the editor session is.
func acpChildCapture(capture *box.CapturedEgress, superID string) (string, error) {
	if capture == nil {
		return "", nil
	}
	attempt := newSupervisorID()
	return box.SessionNetworkCapture{
		Project: capture.Project, Fingerprint: capture.Fingerprint,
		Qualification: capture.QualificationID,
		SessionID:     "acp-" + superID, AttemptID: "acp-" + attempt,
	}.Encode()
}

// errACPAccountCooling refuses a parked box — warm or a network refresh's replacement — on an account
// waiting out a rate limit: it would only sleep until the reset, and its slot can wait instead.
var errACPAccountCooling = errors.New("waiting out a rate limit")

// acpRestrictedNetwork reports a session whose box may not reach the internet: filtered (its capture)
// or offline. Its editor then fetches no image and opens no link the box chose.
func (a *app) acpRestrictedNetwork() bool {
	return a.acpCapture != nil || egress.Mode(a.cfg.Egress) == egress.None
}

// currentACPCapture is the capture a child started now proves: the one a refresh adopted after
// `coop approve`, else the one admitted at startup. A box keeps the capture it started with.
func (a *app) currentACPCapture() *box.CapturedEgress {
	if a.acpRefresh != nil {
		return a.acpRefresh.current()
	}
	return a.acpCapture
}

// Both a network replacement and a warm spare have left their pools here.
// A holding child runs no turns and needs no file grants.
func checkedParkedChild(child *acpproxy.Child, holding bool) *acpproxy.Child {
	if child == nil {
		return nil
	}
	if child.HoldPrompts != holding || !holding && (child.SharesCurrent == nil || !child.SharesCurrent()) {
		child.Stop()
		return nil
	}
	return child
}

// acpPolicy is the network policy fingerprint a child started under capture proves: "" when the
// session is open or offline. A warm box is lent only under the policy a cold start would prove now.
func acpPolicy(capture *box.CapturedEgress) string {
	if capture == nil {
		return ""
	}
	return capture.Fingerprint
}

func newSupervisorID() string { return randid.Hex(8) }

const acpCleanupTimeout = 5 * time.Second

// acpServicesCleanupTimeout bounds removing a session's project services, as long as a loop's own
// teardown of its project gets.
const acpServicesCleanupTimeout = 30 * time.Second

// acpChildStopGrace bounds Apple VM cancellation and filtered teardown — agent absence, the gateway's final
// observation, then its guard, controller and volumes — before its process group is killed. It takes
// under two seconds. A single runtime call may take up to its own minute (box.filteredControlTimeout),
// so a wedged daemon is killed mid-teardown here; the next filtered launch's recovery settles the rest.
const acpChildStopGrace = 30 * time.Second
const acpAccountBindingsEnv = "COOP_ACP_ACCOUNTS"

type acpAccountBinding struct {
	Helpers []string `json:"helpers,omitempty"`
	Account string   `json:"account"`
	Default string   `json:"default"`
}

// applyACPAccountBindings restores the supervisor's exact provider/account
// choices before the child builds credential mounts. The host parent is the
// sole writer of this scrubbed variable; a captured child missing it refuses.
func applyACPAccountBindings(cfg *config.Config, raw string) (map[string]acpAccountBinding, error) {
	if raw == "" {
		return nil, errors.New("filtered ACP account bindings are missing")
	}
	var bindings map[string]acpAccountBinding
	if err := json.Unmarshal([]byte(raw), &bindings); err != nil || len(bindings) == 0 {
		return nil, errors.New("filtered ACP account bindings are malformed")
	}
	for provider, binding := range bindings {
		target, err := agents.ParseTarget(provider + "@" + binding.Account)
		if err != nil || target.Provider != provider || target.Account() != binding.Account || binding.Default == "" {
			return nil, errors.New("filtered ACP account bindings are malformed")
		}
		// The default decides whether provider-wide env authority applies, and the supervisor
		// admitted the session's network under the default it started with. A default marked
		// since then (another terminal, `coop credentials ... default`) must not end the session
		// or widen it, so the child keeps the admitted one.
		cfg.PinDefaultProfile(provider, binding.Default)
		cfg.SetActiveProfile(provider, binding.Account)
	}
	return bindings, nil
}

// validateACPAccountBindings closes the tiny parent-load/child-load race: a
// preset edited to add a role after the supervisor's final check cannot fall
// back to that provider's current default. Every provider the child can mount
// must name exactly the account the parent handed it.
func validateACPAccountBindings(cfg *config.Config, spec box.RunSpec, bindings map[string]acpAccountBinding) error {
	need := map[string]string{}
	add := func(provider string) error {
		if provider == "" {
			return nil
		}
		account := cfg.ActiveProfile(provider)
		bound, ok := bindings[provider]
		if !ok || bound.Account != account || bound.Default != cfg.DefaultProfileOf(provider) {
			return fmt.Errorf("filtered ACP has no supervisor-approved binding for %s account %q", provider, account)
		}
		need[provider] = account
		return nil
	}
	if err := add(spec.Agent); err != nil {
		return err
	}
	for _, peer := range spec.Peers {
		if err := add(peer.Provider); err != nil {
			return err
		}
	}
	if spec.Preset != nil {
		for _, pin := range spec.Preset.HelperPins() {
			binding := bindings[pin.Provider]
			if pin.Account() != binding.Account && !slices.Contains(binding.Helpers, pin.Account()) {
				return errors.New("the preset's helper account changed after ACP approval")
			}
		}
		for _, provider := range spec.Preset.RunnableRoleAgents() {
			if err := add(provider); err != nil {
				return err
			}
		}
	}
	if len(need) == 0 {
		return errors.New("filtered ACP has no supervisor-approved credential scope")
	}
	return nil
}

// acpFilteredSpawnScope returns both the complete preset closure that must
// still be qualified after a reset wait and the exact account each provider in
// this child will mount. The latter is passed to the re-exec so a changed host
// default cannot widen the frozen supervisor session.
func (a *app) acpFilteredSpawnScope(lead agents.Target, presetName string) ([]agents.Target, map[string]acpAccountBinding, error) {
	if lead.Provider == "" {
		return nil, nil, errors.New("filtered ACP needs a concrete provider")
	}
	if lead.Account() == "" {
		lead.Accounts = []string{a.cfg.ActiveProfile(lead.Provider)}
	}
	var targets []agents.Target
	bindings := map[string]acpAccountBinding{}
	addTarget := func(target agents.Target) {
		if target.Account() == "" {
			target.Accounts = []string{a.cfg.ActiveProfile(target.Provider)}
		}
		targets = append(targets, target)
	}
	bind := func(provider, account string) error {
		binding := acpAccountBinding{Account: account, Default: a.cfg.DefaultProfileOf(provider)}
		if existing, ok := bindings[provider]; ok {
			if existing.Account == account {
				return nil
			}
			return fmt.Errorf("filtered ACP selected two %s accounts (%q and %q) for one child", provider, existing.Account, account)
		}
		bindings[provider] = binding
		return nil
	}
	addTarget(lead)
	if err := bind(lead.Provider, lead.Account()); err != nil {
		return nil, nil, err
	}
	for _, peer := range a.acpPeers {
		if peer.Provider == lead.Provider {
			peer.Accounts = slices.Clone(lead.Accounts)
		} else if peer.Account() == "" {
			peer.Accounts = []string{a.cfg.ActiveProfile(peer.Provider)}
		}
		addTarget(peer)
		if err := bind(peer.Provider, peer.Account()); err != nil {
			return nil, nil, err
		}
	}
	if presetName == "" {
		return targets, bindings, nil
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return nil, nil, err
	}
	p, err := preset.Load(repo, a.cfg.GlobalPresetsDir(), presetName)
	if err != nil {
		return nil, nil, err
	}
	if err := checkPresetAccounts(a.cfg, repo, p); err != nil {
		return nil, nil, err
	}
	targets = append(targets, a.acpPresetNetworkTargets(p)...)
	for _, provider := range p.RunnableRoleAgents() {
		for _, account := range p.RoleAccounts(provider, a.cfg.ActiveProfile(provider), lead) {
			if b, ok := bindings[provider]; ok && b.Account != account && provider == agents.ServerProvider && slices.ContainsFunc(p.HelperPins(), func(t agents.Target) bool {
				return t.Provider == provider && t.Account() == account
			}) {
				b.Helpers = append(b.Helpers, account)
				bindings[provider] = b
			} else if err := bind(provider, account); err != nil {
				return nil, nil, err
			}
		}
	}
	return targets, bindings, nil
}

// This only covers best-effort orphan cleanup. Every child still proves its
// own network capture, filesystem admission and launch identity.
const acpSweptEnv = "COOP_ACP_SWEPT_SUPERVISOR"

func (a *app) inheritACPSweep(superID string) {
	if superID != "" && os.Getenv(acpSweptEnv) == superID {
		a.settledNetworkRuns = true
	}
}

func (a *app) acpChildEnv(superID string, role forkspace.ExecutionRole, taskVolume string) []string {
	env := append(cleanACPChildEnv(os.Environ()), "COOP_ACP_INNER=1", "COOP_ACP_SUPERVISOR="+superID,
		"COOP_ACP_ACTIVITY_ROLE="+string(role), acpTaskChannelEnv+"="+taskVolume)
	// All children must use the engine the supervisor admitted, even if a
	// second runtime finishes starting between the probe and the agent.
	if a.rt.Name != "" {
		env = append(env, "COOP_RUNTIME="+a.rt.Name)
	}
	if a.settledNetworkRuns && a.acpCapture != nil && role != forkspace.ExecutionRoleProbe {
		env = append(env, acpSweptEnv+"="+superID)
	}
	return env
}

func cleanACPChildEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		switch key {
		// The network capture is minted per child by this supervisor. An inherited
		// one names a snapshot this session never admitted, so it never rides in.
		case editorLeaseEnv, "COOP_RUNTIME", "COOP_EGRESS", "COOP_ACP_INNER", "COOP_ACP_SUPERVISOR", acpServeBindsEnv, "COOP_ACP_TARGET", "COOP_ACP_PRESET", "COOP_ACP_CIDFILE", "COOP_ACP_RESUME_STATE", "COOP_ACP_ACTIVITY_ROLE", "COOP_ACP_MCP_ID", acpTaskChannelEnv, acpSharingEnv, acpMountCheckEnv, acpHandshakeEnv, acpLaunchedEnv, acpLaunchWaitEnv, box.SessionMCPHandoffEnv, acpAccountBindingsEnv,
			box.SessionNetworkCaptureEnv, acpSweptEnv, desktopRecoveryFD, desktopSlotEnv:
			continue
		}
		out = append(out, item)
	}
	return out
}

// warmCheckoutProven reports whether a parked box may serve t: in a filtered session only after t passes
// the same launch proof a cold box would.
func (a *app) warmCheckoutProven(ctx context.Context, ctrl *acpctl.Control, t agents.Target, psName string) bool {
	if a.acpCapture == nil {
		return true
	}
	_, err := a.acpFilteredLaunchProof(ctx, ctrl, t, psName)
	return err == nil
}

// acpFilteredLaunchProof re-proves a filtered target immediately before a box serves it — a cold launch
// after any reset wait, and a warm box at checkout, since the conditions it was parked under can change —
// and returns the child's account bindings.
func (a *app) acpFilteredLaunchProof(ctx context.Context, ctrl *acpctl.Control, t agents.Target, psName string) (map[string]acpAccountBinding, error) {
	if ctrl != nil {
		if err := ctrl.ValidateNetworkTarget(t, psName); err != nil {
			return nil, err
		}
	}
	targets, bindings, err := a.acpFilteredSpawnScope(t, psName)
	if err == nil {
		for _, target := range targets {
			if !slices.ContainsFunc(a.acpNetworkTargets, func(admitted agents.Target) bool {
				return admitted.Provider == target.Provider && admitted.Account() == target.Account()
			}) {
				err = fmt.Errorf("%s account %q was not admitted by this filtered ACP supervisor", target.Provider, target.Account())
			}
			if ctrl != nil {
				if validateErr := ctrl.ValidateNetworkTarget(target, ""); err == nil {
					err = validateErr
				}
			}
			if err == nil {
				_, err = box.NetworkTargetBundle(ctx, a.cfg, target, egress.ClientACP)
			}
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("selected ACP target is no longer available under this session's network rules: %w", err)
	}
	return bindings, nil
}

// newACPChildDir makes a folder one editor child reports through. It names this session as its
// owner, so a killed session's goes in the daily sweep and a live one's never does. Without one the
// child still runs, so a failure is said once a session and ok is false.
func (a *app) newACPChildDir() (dir string, ok bool) {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err == nil {
		dir, err = box.NewSessionChildDir(a.cfg, repo)
	}
	if err != nil {
		a.acpChildDirFailed.Do(func() {
			ui.Warn("%s", ui.SafeInline(fmt.Sprintf("cannot tell when an editor box starts or why one fails: %v", err)))
		})
		return "", false
	}
	return dir, true
}

// spawnBox execs a `coop acp` inner box for the given spawn target and wraps it as an acpproxy.Child
// — the ONE spawn path for the live factory, warm-pool prewarm, and short-lived model probe, so each
// gets the same credentials, process isolation, and teardown.
func (a *app) spawnBox(ctx context.Context, self string, inner []string, superID string, ctrl *acpctl.Control, t agents.Target, psName string, hasTarget bool, stderr io.Writer, activityRoles ...forkspace.ExecutionRole) (*acpproxy.Child, error) {
	provider := t.Provider
	if provider == "" && ctrl != nil {
		provider = ctrl.LeadProvider()
	}
	if ctrl != nil {
		if a.acpCapture != nil {
			t = ctrl.ResolveNetworkTarget(t)
		}
		if err := ctrl.ValidateNetworkTarget(t, psName); err != nil {
			return nil, err
		}
	}
	account := t.Account()
	if account == "" && provider != "" {
		account = a.cfg.DefaultProfileOf(provider)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	cidDir, cidPath := "", ""
	mcpDir, mcpPath, mcpRunID := "", "", ""
	refusedDir, refusedPath := "", ""
	preparing := true
	defer func() {
		if preparing {
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
			if cidDir != "" {
				_ = os.RemoveAll(cidDir)
			}
			if mcpDir != "" {
				_ = os.RemoveAll(mcpDir)
			}
			if refusedDir != "" {
				_ = os.RemoveAll(refusedDir)
			}
		}
	}()
	activityRole := forkspace.ExecutionRoleActive
	if len(activityRoles) > 0 && activityRoles[0] != "" {
		activityRole = activityRoles[0]
	}
	taskVolume := box.NewTaskChannelVolume()
	env := a.acpChildEnv(superID, activityRole, taskVolume)
	if ctx.Value(desktopSpareSlot{}) == true {
		env = append(env, desktopSlotEnv+"=1")
	}
	// Admission marks the resolved mode explicit; an unadmitted caller must not invent open.
	if a.cfg.Explicit("COOP_EGRESS") {
		env = append(env, "COOP_EGRESS="+egress.Mode(a.cfg.Egress).Word()) // the child parses the person's word
	}
	if hasTarget {
		if ctrl != nil { // model probes use a bare provider target and need no reset/preset wait
			switch acct := t.Account(); {
			case psName != "":
				ctrl.WaitForPresetRung(ctx)
			case acct != "" && activityRole == forkspace.ExecutionRoleWarm && ctrl.Cooling(t.Provider, acct):
				// A warm box waits for nothing: the pool leaves the slot empty instead.
				return nil, fmt.Errorf("%s account %q is %w", t.Provider, acct, errACPAccountCooling)
			case acct != "":
				ctrl.WaitForReset(ctx, t.Provider, acct)
			}
		}
		if ctrl != nil {
			// Presence is the selection signal; an empty value explicitly clears a positional
			// launch preset in the child instead of letting the original argv resurrect it.
			env = append(env, "COOP_ACP_PRESET="+psName)
		}
		env = append(env, "COOP_ACP_TARGET="+t.String())
		acpproxy.Trace("spawn box on target=%s preset=%s", t.String(), psName)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Reset waits can last for hours. Re-prove the complete preset and exact
	// authentication families after the wait and immediately before launching
	// the child; open/offline ACP deliberately retains every native auth mode.
	if a.acpCapture != nil {
		bindings, err := a.acpFilteredLaunchProof(ctx, ctrl, t, psName)
		if err != nil {
			return nil, errors.Join(acpproxy.ErrEditorTarget, err)
		}
		encoded, err := json.Marshal(bindings)
		if err != nil {
			return nil, fmt.Errorf("encode ACP account bindings: %w", err)
		}
		env = append(env, acpAccountBindingsEnv+"="+string(encoded))
	}
	// Docker reports an open launch through its cidfile. Filtered boxes
	// and every Apple VM report the same boundary from OnRuntimeLaunch.
	// The launch marker is never a container ID or cleanup authority.
	var launched func() bool
	if a.rt.SupportsCIDFile() || a.rt.IsApple() {
		if d, ok := a.newACPChildDir(); ok {
			cidDir = d
			if a.rt.SupportsCIDFile() {
				cidPath = filepath.Join(d, "cid")
				env = append(env, "COOP_ACP_CIDFILE="+cidPath)
			}
			path := cidPath
			if a.acpCapture != nil || path == "" {
				path = filepath.Join(d, "launched")
				env = append(env, acpLaunchedEnv+"="+path)
			}
			launched = func() bool {
				_, err := os.Stat(path)
				return err == nil
			}
		}
	}
	if activityRole != forkspace.ExecutionRoleProbe {
		id := newSupervisorID()
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err == nil {
			mcpDir, err = box.NewSessionMCPHandoffDir(a.cfg, repo)
		}
		if err != nil {
			return nil, fmt.Errorf("prepare this editor child's shared tools: %w", err)
		}
		mcpRunID = "acp-" + id
		mcpPath = filepath.Join(mcpDir, "servers.json")
		env = append(env, "COOP_ACP_MCP_ID="+mcpRunID, box.SessionMCPHandoffEnv+"="+mcpPath)
	}
	// Read once, as late as possible (a reset wait above can last hours): this child proves exactly one
	// policy even if a refresh adopts another meanwhile, and it either holds prompts or runs the
	// project's box, and the proxy and the child must agree which. A capture that leaves out what its
	// project asks for serves no other kind of child, whatever the wait last heard.
	admitted := a.currentACPCapture()
	holdPrompts := a.editor.waitingReview() || a.acpBoxWait.blockedNow() || admitted.HoldsOnly()
	// A switch may take the spare while it is still starting. The inner
	// process must prove this same view against its mounts before launch.
	var sharing string
	if activityRole == forkspace.ExecutionRoleWarm && !holdPrompts {
		sharing = a.acpSharing()
		if sharing == "" {
			return nil, errors.New("cannot confirm file approvals for a parked editor box")
		}
		env = append(env, acpSharingEnv+"="+sharing)
	}
	if holdPrompts {
		env = append(env, acpHandshakeEnv+"=1")
		if a.acpHoldAdmission != nil && !admitted.HoldsOnly() {
			held, err := a.acpHoldAdmission(ctx)
			if err != nil {
				return nil, fmt.Errorf("prepare the box that keeps this editor session connected: %w", err)
			}
			defer held.Close() // the child proves its own reference to these rules
			admitted = held
		}
	}
	policy := acpPolicy(admitted)
	capture, err := acpChildCapture(admitted, superID)
	if err != nil {
		return nil, err
	}
	if capture != "" {
		env = append(env, box.SessionNetworkCaptureEnv+"="+capture)
	}
	var serveBinds map[int]int
	if !holdPrompts { // a holding child starts no box, so it publishes nothing
		// A dev server link is not worth ending a session over: this box just publishes nothing.
		var told string
		if serveBinds, told, err = a.acpServe.allocate(); err != nil {
			acpproxy.Trace("serve ports: %v", err)
		} else if told != "" {
			env = append(env, acpServeBindsEnv+"="+told)
		}
	}
	cmd := exec.Command(self, inner...)
	// A child that holds prompts starts no services, and a probe's wait is nobody's.
	var waitR, waitW *os.File
	if a.acpBoxWait != nil && !holdPrompts {
		if waitR, waitW, err = os.Pipe(); err != nil {
			return nil, err
		}
		defer func() {
			if preparing {
				_ = waitR.Close()
			}
			_ = waitW.Close() // the child holds the write end now
		}()
		cmd.ExtraFiles = []*os.File{waitW}
		env = append(env, acpLaunchWaitEnv+"=3")
	}
	var mountCheck net.Conn
	if sharing != "" {
		var childEnd *os.File
		mountCheck, childEnd, err = acpMountPair(cmd, &env)
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = childEnd.Close()
			if preparing {
				_ = mountCheck.Close()
			}
		}()
	}
	if a.editor != nil && !holdPrompts && activityRole != forkspace.ExecutionRoleProbe {
		if !a.editor.spawns.TryRLock() {
			return nil, errACPBoxWaiting
		}
		defer a.editor.spawns.RUnlock()
		var warm *box.CapturedEgress
		if activityRole == forkspace.ExecutionRoleActive && os.Getenv("COOP_DESKTOP_ACP") == "1" {
			warm = admitted
		}
		lease, err := a.lendEditor(ctx, cmd, &env, provider, ctrl, warm)
		if err == box.ErrDesktopBriefChanged {
			return nil, errors.Join(acpproxy.ErrStatusRefresh, err)
		}
		if err != nil {
			return nil, restartFailure(acpproxy.ErrEditorCheckout, err)
		}
		defer lease.Close()
	}
	// A real box that cannot start says why here, for the thread that waits on it.
	if !holdPrompts {
		// Apart from the child's other folder: a stop removes that one, maybe before this is read.
		if d, ok := a.newACPChildDir(); ok {
			refusedDir, refusedPath = d, filepath.Join(d, "refused")
			env = append(env, acpRefusedEnv+"="+refusedPath)
		}
	}
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, stderr
	// Own process group: a plain Process.Kill() reaps only the inner `coop` and orphans its
	// `docker run` grandchild; killing the whole group (-pgid) reaches the run client too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	preparing = false
	inR.Close()  // the child holds the read end now
	outW.Close() // ...and the write end; outR sees EOF when the child exits
	pid := cmd.Process.Pid
	childGroup := a.acpChildren.add(superID, pid) // its own process group, so the pid names the group
	waitDone := make(chan struct{})
	var refused atomic.Pointer[string]
	go func() {
		_ = cmd.Wait()
		if mountCheck != nil {
			_ = mountCheck.Close()
		}
		if why := readACPRefusal(refusedPath); why != "" {
			refused.Store(&why)
		}
		if refusedDir != "" {
			_ = os.RemoveAll(refusedDir)
		}
		close(waitDone) // after the reason is kept: childFailed waits on this to read it
	}()
	activityRepo := ""
	if currentRepo, resolveErr := box.ResolveRepo(a.cfg.RepoOverride); resolveErr == nil {
		if canonical, _, bindingErr := forkspace.ResolveProjectBinding(currentRepo); bindingErr == nil {
			activityRepo = canonical
		}
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			// End and await the generation group before its cid cleanup.
			grace := time.Duration(0)
			if a.acpCapture != nil || a.rt.IsApple() {
				grace = acpChildStopGrace
			}
			stopACPChild(pid, grace)
			inW.Close()
			outR.Close()
			groupGone := waitACPProcessGroupGone(pid, acpCleanupTimeout)
			if groupGone {
				a.acpChildren.remove(pid, childGroup)
			}
			runtimeGone := false
			if cidPath != "" {
				if cid, rerr := os.ReadFile(cidPath); rerr == nil {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), acpCleanupTimeout)
					runtimeGone = a.rt.RemoveContainerContext(cleanupCtx, strings.TrimSpace(string(cid))) == nil
					cancel()
				}
			}
			// Apple's container CLI has no cidfile support. The execution record is published before
			// runtime launch and its id is also a unique container label, so after the supervising
			// process is gone it is the exact fallback cleanup authority. Never use the shared ACP
			// supervisor label here: a provider swap may already have published its replacement box.
			if groupGone && !runtimeGone && activityRepo != "" {
				runtimeGone = a.reapACPChildBoxes(activityRepo, superID, pid, acpCleanupTimeout)
			}
			if groupGone && runtimeGone && activityRepo != "" {
				_ = forkspace.RemoveDeadExecutionsBySource(activityRepo, superID)
			}
			// A killed child cannot close its task channel; its helper exits with its client. Off the
			// switch path, so the replacement child starts without waiting for it.
			if groupGone {
				a.acpTaskChannels.Add(1)
				go func() {
					defer a.acpTaskChannels.Done()
					a.removeACPTaskChannel(taskVolume)
				}()
			}
			if cidDir != "" {
				os.RemoveAll(cidDir)
			}
			if mcpDir != "" {
				os.RemoveAll(mcpDir)
			}
		})
	}
	var activity lateRole
	setActive := func(active bool) {
		if activityRepo == "" {
			return
		}
		role := forkspace.ExecutionRoleWarm
		if active {
			role = forkspace.ExecutionRoleActive
		}
		activity.set(waitDone, func() error { return forkspace.UpdateExecutionRoleByPID(activityRepo, pid, role) })
	}
	child := &acpproxy.Child{ServeBinds: serveBinds, In: inW, Out: outR, Stop: stop, SetActive: setActive, Provider: provider, Account: account, Policy: policy, WaitDone: waitDone, HoldPrompts: holdPrompts, Launched: launched}
	if a.editor != nil && !holdPrompts && activityRole != forkspace.ExecutionRoleProbe {
		a.editor.track(cmd, stop, waitDone)
	}
	a.acpBoxWait.watchRefusal(child, &refused)
	if holdPrompts {
		child.DetachOutput = func() { _ = outR.Close() }
	}
	if ag, ok := agents.Get(provider); ok {
		child.MissingTranscript = ag.ACPMissingTranscript
	}
	if waitR != nil {
		a.acpBoxWait.follow(child, waitR)
		child.WaitsForLock = func() bool { return a.acpBoxWait.waitsForLock(child) }
	}
	if len(serveBinds) > 0 && activityRepo != "" {
		child.ServePID = pid
		child.ServeContainer = func(ctx context.Context) (string, error) {
			observations, problems := forkspace.Executions(activityRepo)
			if len(problems) > 0 {
				return "", errors.New("the session's execution records could not be read")
			}
			for _, observation := range observations {
				if observation.Record.PID == pid && observation.Record.SourceID == superID {
					return a.rt.AgentContainerByLabel(ctx, box.LabelExecution, observation.Record.ID)
				}
			}
			return "", nil
		}
	}
	if sharing != "" {
		child.SharesCurrent = func() bool { return currentParkedMounts(mountCheck) && a.acpSharing() == sharing }
	}
	if mcpPath != "" {
		child.MCPServers = sync.OnceValues(func() (mcp.SessionServers, error) {
			return box.ReadSessionMCPHandoff(mcpPath, mcpRunID)
		})
	}
	return child, nil
}

const acpSharingEnv = "COOP_ACP_EXPECTED_SHARING"

func (a *app) acpSharing() string {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return ""
	}
	return box.SessionSharing(repo, a.cfg.Cache)
}

// acpTaskChannelEnv names the task-channel volume the supervisor chose for a child.
const acpTaskChannelEnv = "COOP_ACP_TASK_CHANNEL"

// acpTaskChannelRemovalTimeout bounds removeACPTaskChannel: a helper exits within moments of its
// client, and the orphan sweeps judge anything still left after this.
const acpTaskChannelRemovalTimeout = 15 * time.Second

// removeACPTaskChannel removes a stopped child's task-channel volume by the name this supervisor gave
// it, retrying while the child's helper still mounts it. A child that served no task tools, or a
// filtered one that closed its own channel on SIGTERM, left nothing, and this returns at once.
func (a *app) removeACPTaskChannel(volume string) {
	ctx, cancel := context.WithTimeout(context.Background(), acpTaskChannelRemovalTimeout)
	defer cancel()
	for a.rt.SilentContext(ctx, "volume", "inspect", volume) {
		if a.rt.RemoveVolume(ctx, volume) == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// The tool handoff identifies one editor child without changing runtime/service ownership
// or selecting the remote-session custody semantics carried by COOP_SESSION_RUN_ID.
func acpMCPIDFromEnv() string {
	value := os.Getenv("COOP_ACP_MCP_ID")
	if strings.HasPrefix(value, "acp-") && len(value) == len("acp-")+16 {
		if _, err := hex.DecodeString(strings.TrimPrefix(value, "acp-")); err == nil {
			return value
		}
	}
	return ""
}

// reapACPChildBoxes removes only containers carrying the execution IDs published by one stopped
// inner ACP process. An empty, readable set is proof that the child never reached runtime launch or
// already completed cleanup; an unreadable registry remains cleanup-pending for the final sweep.
// timeout bounds each removal: the provider-switch path passes acpCleanupTimeout, and a test whose
// runtime is a shell script passes a fixture guard's slack.
func (a *app) reapACPChildBoxes(repo, superID string, pid int, timeout time.Duration) bool {
	observations, problems := forkspace.Executions(repo)
	if len(problems) > 0 {
		return false
	}
	for _, observation := range observations {
		if observation.Record.PID != pid || observation.Record.SourceID != superID {
			continue
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := a.rt.RemoveByLabel(cleanupCtx, box.LabelExecution, observation.Record.ID)
		cancel()
		if err != nil {
			return false
		}
	}
	return true
}

// stopACPChild ends an inner ACP child's process group. A filtered child owns a gateway, two volumes and
// a receipt, and tears them down itself when its run is cancelled, so it gets SIGTERM and up to grace to
// finish; SIGKILL first would strand all of it. Any child still running after that — or any child when
// grace is zero, which has nothing of its own to tear down — is killed.
func stopACPChild(pgid int, grace time.Duration) {
	if grace > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		if waitACPProcessGroupGone(pgid, grace) {
			return
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

func waitACPProcessGroupGone(pgid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for processidentity.GroupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return !processidentity.GroupAlive(pgid)
}
