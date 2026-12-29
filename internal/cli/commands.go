package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func loadProject(repoOverride string) (string, *project.Project, error) {
	repo, err := box.ResolveRepo(repoOverride)
	if err != nil {
		return "", nil, err
	}
	p, err := project.Load(repo)
	if err != nil {
		return "", nil, err
	}
	return repo, p, nil
}

// A launch defers availability until admission: filtered mode runs a separately approved image,
// not the ordinary tag selected here. Nonfiltered callers must then requireLaunchImage.
func (a *app) resolveLaunchImage() (repo, img string, err error) {
	job, err := box.ControllerJobFromEnvironment()
	if err != nil {
		return "", "", err
	}
	// A job's project file configures nothing (box.Run skips it), and nor does a holding child's, so
	// neither can refuse the launch.
	holding := acpHoldingChild()
	if job || holding {
		repo, err = box.ResolveRepo(a.cfg.RepoOverride)
	} else {
		repo, _, err = loadProject(a.cfg.RepoOverride)
	}
	if err != nil {
		return "", "", err
	}
	// Every box command passes here, an editor's fork session included (forkCreate says why a fork).
	if err := box.CheckCoopFolders(a.cfg, repo); err != nil {
		return "", "", err
	}
	if err := a.ensureRuntime(); err != nil { // the choke point for box commands not eagerly detected in dispatch (fork)
		return "", "", err
	}
	switch {
	case job, holding:
		img = box.SharedImage(a.cfg.BaseImage, a.cfg.ImageOverride)
	case a.loginProvider != "" && a.cfg.ImageOverride == "":
		img = a.cfg.BaseImage // authentication must not depend on the project's toolchain image
	default:
		img = box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	}
	return repo, img, nil
}

// Offline runs need this check too: Docker's implicit pull uses host networking. An open-network
// launch builds a missing toolchain image for repo first.
func (a *app) requireLaunchImage(repo, img string) error {
	present := img == a.cfg.BaseImage && box.ImageExists(a.rt, img)
	if img == a.cfg.BaseImage && !present {
		if err := a.ensureManagedBase(); err != nil {
			return err
		}
	}
	if err := box.EnsureToolchainImage(a.rt, a.cfg, repo, img, resolveVersion(), os.Stderr); err != nil {
		return err
	}
	if !present && !box.ImageExists(a.rt, img) {
		// `image inspect` fails the same way whether the image is missing or the daemon is gone, so
		// probe the daemon before blaming the image — a Docker restart otherwise tells every box
		// command to run a build that would not have helped. Only on this branch: the happy path
		// must not pay for an extra `docker info`.
		if err := a.rt.EnsureDaemon(); err != nil {
			return err
		}
		if img == a.cfg.ImageOverride {
			return fmt.Errorf("image %q from COOP_IMAGE is not on this host — pull or build it yourself, or unset COOP_IMAGE", img)
		}
		if img == a.cfg.BaseImage {
			return fmt.Errorf("image %q not built — run 'coop build --egress open' in a directory without a project Dockerfile", img)
		}
		return fmt.Errorf("image %q not built — run 'coop build --egress open'", img)
	}
	return nil
}

// runInBox runs a command in the box against the current repo with the default
// homes/network/cache toggles (the common interactive path). agent names the registered agent
// being driven so its credentials are mounted and, with named peers,
// it gets the second-opinion directive plus exactly those peers' credentials. Pass
// "" for raw commands (coop run/shell) that aren't an agent session — they mount no
// agent credentials, and read a piped or redirected stdin as they would on the host.
func (a *app) runInBox(cmd []string, agent string, peers []agents.Target) (int, error) {
	return a.runInBoxMode(cmd, agent, peers, false, "")
}

// takeNetworkFlags strips coop's own --egress/--allow-domain/--egress-rules from
// a launch's arguments and remembers them for the admission this run performs.
// Parsing stops at `--`: everything after it belongs to the agent or command.
func (a *app) takeNetworkFlags(args []string) ([]string, error) {
	flags, rest, err := extractNetworkFlags(a.launchCommand(), args)
	if err != nil {
		return nil, err
	}
	a.network = flags
	return rest, nil
}

// runAgentCommandInBox runs an agent's autonomous default command with the arguments typed after
// its name.
func (a *app) runAgentCommandInBox(agent string, peers []agents.Target, args []string, resume string) (int, error) {
	if err := box.CheckArguments(append([]string{a.launchCommand()}, args...)); err != nil {
		return 2, err
	}
	if _, err := box.ResolveBoxRepo(a.cfg); err != nil {
		return -1, err
	}
	args = agentArgs(agent, args)
	cmd := append(append([]string{}, a.defaultCmd(agent)...), args...)
	// `codex exec` writes source:"exec" rollouts, which discovery excludes. It remains fully
	// concurrent with interactive Codex sessions; only source:"cli" producers need serialization.
	return a.runInCheckout(cmd, agent, peers, agentCommandProducesInteractiveSession(agent, args), "", resume)
}

func agentCommandProducesInteractiveSession(agent string, args []string) bool {
	ag, ok := agents.Get(agent)
	if !ok {
		return true
	}
	// Only a session-discovering adapter (codex) can distinguish a headless invocation from
	// an interactive one; everything else always produces an interactive session.
	if d, ok := ag.(agents.SessionDiscoverer); ok {
		return d.ProducesSession(args)
	}
	return true
}

func (a *app) lockInteractiveSession(agent, repo string) (func(), error) {
	if ag, ok := agents.Get(agent); ok {
		if _, discovers := ag.(agents.SessionDiscoverer); discovers {
			home, err := a.sessionHome(agent, repo)
			if err != nil {
				return nil, err
			}
			return lockSessionProducer(a.cfg.WithNativeHomes(map[string]string{agent: home}), agent, box.Workdir(a.cfg, repo))
		}
	}
	return func() {}, nil
}

// lockSessionProducer excludes every Coop-owned interactive producer from one native history
// scope while a fork attributes a new ID. ConfigDir/.locks is host-only and shared across repos.
// Contention fails fast because an interactive session can remain open for hours.
func lockSessionProducer(cfg *config.Config, provider, cwd string) (func(), error) {
	profile, err := cfg.AgentSettingsDir(provider)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(profile); err == nil {
		profile = resolved
	} else if absolute, absErr := filepath.Abs(profile); absErr == nil {
		profile = absolute
	}
	release, _, err := cfg.TryLock("session", profile+"\x00"+cwd)
	if errors.Is(err, config.ErrLockHeld) {
		return nil, fmt.Errorf("another interactive %s session is active for account %q in workdir %q", provider, cfg.ActiveProfile(provider), cwd)
	}
	return release, err
}

func (a *app) runInBoxMode(cmd []string, agent string, peers []agents.Target, session bool, label string) (int, error) {
	return a.runInCheckout(cmd, agent, peers, session, label, "")
}

func (a *app) runInCheckout(cmd []string, agent string, peers []agents.Target, session bool, label, resume string) (int, error) {
	companionRepositories, err := sessionCompanionRepositoriesFromEnvironment()
	if err != nil {
		return -1, err
	}
	repo, img, err := a.resolveLaunchImage()
	if err != nil {
		return -1, err
	}
	if session {
		release, err := a.lockInteractiveSession(agent, repo)
		if err != nil {
			return 1, err
		}
		defer release()
	}
	lead := ""
	if len(peers) > 0 || (a.preset != nil && agent != "") {
		lead = agent // a preset makes the agent a lead too: its routing contract mounts via ConsultLead
	}
	pre := sessionRevision(repo)
	activityRepo, forkIdentity, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return 1, err
	}
	spec := box.RunSpec{
		Image: img, Repo: repo, Cmd: cmd, Agent: agent, ConsultLead: lead, Peers: peers, Preset: a.preset,
		ActivityRepo: activityRepo, ActivityKind: forkspace.ExecutionInteractive, ActivityLabel: label,
		AgentCommand: agent != "",
		ForwardStdin: agent == "", // an agent session never reads piped input
		Homes:        a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache, Serve: true,
		CompanionRepositories: companionRepositories,
		StartingNotice:        a.loginStartingNotice(agent),
		Login:                 a.loginProvider == agent && agent != "",
	}
	if spec.Login {
		spec.Preset, spec.Peers, spec.ConsultLead = nil, nil, ""
		spec.CompanionRepositories = nil
		spec.Network, spec.Serve, spec.AgentCommand = false, false, false
	}
	if agent == "" && !spec.Login {
		usesReportLaunch(&spec)
	}
	if forkIdentity != nil {
		spec.ActivityKind = forkspace.ExecutionForkInteractive
		spec.ForkName = forkIdentity.Name
		spec.ForkGeneration = string(forkIdentity.Generation)
		spec.ForkOwner = forkctl.ForkContainerOwner(activityRepo, forkIdentity.Name, forkIdentity.Generation)
	}
	if claimant, ok := sessionTaskClaimant(spec); ok {
		spec.TaskTools = a.sessionTaskTools(repo, agent, claimant)
	}
	// Network admission runs on the HOST, before any container: it resolves this
	// launch's posture and, for filtered mode, freezes the policy the gateway
	// will enforce. An open or offline run gets a nil capture and proceeds
	// exactly as it does today.
	if err := a.refuseSSHRuntime(); err != nil {
		return 2, err
	}
	capture, err := a.admitInteractiveNetwork(spec, session)
	if err != nil {
		return admissionStatus(err), err
	}
	defer capture.Close()
	if err := refuseOfflineOnePrompt(a.cfg, spec); err != nil {
		return 1, err
	}
	if spec.OneRunSSH, err = a.approveOneRunSSH(spec); err != nil {
		var usage *ui.UsageError
		if errors.As(err, &usage) {
			return refusalExit(err), err
		}
		return 1, err
	}
	if err := box.SignInNeedsHomes(a.cfg, spec); err != nil {
		return 1, err
	}
	spec.CapturedEgress = capture
	// A filtered box runs the qualified client image, so the shared image's currency is not its
	// concern; an open or offline one runs this repo's, repaired here when its definition drifted.
	if capture == nil {
		if err := a.checkCoopBox(repo, img); err != nil {
			return 1, err
		}
	}
	if !spec.Login { // a login box starts no services
		a.sweepBeforeFirstBox(repo)
	}
	private, err := sessionLaunch(spec, pre, resume)
	if err != nil {
		return 1, err
	}
	var checkout *sessionRun
	if private {
		checkout = &sessionRun{resume: resume}
	} else if resume != "" {
		return 1, errors.New("resume the checkout from the original project")
	}
	resumeNote := func() {}
	if session && !spec.Login {
		resumeNote = a.resumeNoteAfter(agent, repo, cmd, checkout)
	}
	code, err := a.launchBox(spec, checkout)
	// An interactive/run box makes unsigned commits; sign what THIS session produced on exit so a
	// protected remote accepts them. Best-effort and session-scoped; it signs in a scratch worktree,
	// so a dirty tree is safe. A session started inside a fork's folder leaves its commits for the
	// merge to sign.
	if !spec.Login && !private {
		a.signOnBoxExit(repo, pre.commit, forkIdentity != nil)
	}
	// A runtime refusal can return 125–127 without an error. In those cases a
	// shared history write cannot establish that the agent actually ran.
	if err == nil && (code < 125 || code > 127) {
		resumeNote() // last, so the way back in is the final thing on the screen
	}
	return code, err
}

func sessionCompanionRepositoriesFromEnvironment() ([]box.CompanionRepository, error) {
	raw := os.Getenv("COOP_SESSION_COMPANIONS")
	if raw == "" {
		return nil, nil
	}
	if len(raw) > 1<<20 {
		return nil, errors.New("session companion repository binding is too large")
	}
	var bindings []struct {
		Name       string `json:"name"`
		Repository string `json:"repository"`
		Workspace  string `json:"workspace"`
		BaseCommit string `json:"base_commit"`
	}
	if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
		return nil, errors.New("session companion repository binding is malformed")
	}
	repositories := make([]box.CompanionRepository, 0, len(bindings))
	for _, binding := range bindings {
		repositories = append(repositories, box.CompanionRepository{
			Name: binding.Name, HostPath: binding.Workspace,
			BaseCommit: binding.BaseCommit,
		})
	}
	return repositories, nil
}

// runOptions are the options `coop run` and `coop shell` take. They are what a mistyped option is
// measured against, and where coop run's own options end (see runCommandStart).
var runOptions = []string{"--egress", "--allow-domain", "--egress-rules", "--ssh", "--resume-checkout"}

// runCommandStart is where the command begins in coop run's arguments: at `--`, or at the first word
// that is neither an option nor an option's value. Coop reads options only before it, as docker run
// does before its image, so `coop run make test --egress open` hands --egress to make unchanged.
func runCommandStart(args []string) int {
	i := 0
	for i < len(args) && args[i] != "--" && strings.HasPrefix(args[i], "-") {
		count := 1
		for _, name := range runOptions {
			if _, n, match, err := ui.FlagValue(args, i, name); match && err == nil {
				count = n
			}
		}
		i += count
	}
	return i
}

// refuseRemovedExposureFlags refuses --readonly and --bare among coop's own arguments, before `--`, as
// unknown options. An agent launch hands every word it does not take to the agent, and Claude Code
// reads its own --bare, so either flag would otherwise start an ordinary writable box. Past `--` they
// belong to the agent.
func refuseRemovedExposureFlags(command string, args []string) error {
	for _, arg := range args {
		if arg == "--" {
			return nil
		}
		if arg == "--readonly" || arg == "--bare" {
			return ui.UnknownOption(arg, command, "")
		}
	}
	return nil
}

func (a *app) cmdRun(args []string) (int, error) {
	start := runCommandStart(args)
	options, err := a.takeNetworkFlags(args[:start])
	if err != nil {
		return 2, err
	}
	if options, err = a.takeSSHFlags(options); err != nil {
		return 2, err
	}
	resume, options, err := takeSessionResume(options)
	if err != nil {
		return 2, err
	}
	if len(options) > 0 {
		if options[0] == "-h" || options[0] == "--help" {
			// Main answers a leading -h before dispatch (helpAsked), so only a direct caller gets here;
			// the box must never get it, where it would exec `--help` and crash.
			printHelpPage(runHelp)
			return 0, nil
		}
		// An option Coop did not take is a typo, not a program: refuse it HERE, before the box is
		// checked or built. From the command on, the same token is the command's own.
		return 2, ui.UnknownOptionAmong(options[0], "coop run", runOptions)
	}
	command := args[start:]
	if len(command) > 0 && command[0] == "--" {
		command = command[1:] // everything after -- runs verbatim
	}
	if len(command) == 0 {
		// `coop run` runs a raw command; it does not default to an agent (use `coop claude`).
		return 2, ui.MissingArgument("command", "coop run", "coop run [<options>] -- <command> [<args>...]")
	}
	if err := box.CheckArguments(command, [2]string{"Run a script:", "coop run -- bash script.sh"}); err != nil {
		return 2, err
	}
	label := ""
	if os.Getenv(serveRunEnv) != "" {
		label = box.DevServerLabel
	}
	return a.runInCheckout(command, "", nil, false, label, resume)
}

func (a *app) listCheckouts() (int, error) {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	rows, err := box.SavedCheckouts(repo)
	if err != nil {
		return 1, err
	}
	if len(rows) == 0 {
		fmt.Println("No saved checkouts available in this project.")
		return 0, nil
	}
	fmt.Println("Resume with coop shell --resume-checkout <key> or discard with coop shell --discard-checkout <key>.")
	fmt.Println("Treat the private files as untrusted. Do not run their Git settings on the host.")
	for _, row := range rows {
		location := ui.SafeInline(row.Directory)
		if row.CheckRuntime {
			location = "Resume to check the previous runtime"
		}
		fmt.Printf("%s  %s  %s\n", row.Updated.Local().Format("2006-01-02 15:04:05"), row.Key, location)
		for _, offer := range row.Offers {
			read, apply := offer.Commands()
			fmt.Println("  Commits saved in your project's Git. In the project, run:")
			fmt.Println("    Read them:   " + read)
			fmt.Println("    Apply them:  " + apply)
			if len(offer.Review) != 0 {
				fmt.Println("    Read the changes to " + listOf(offer.Review, ui.SafeInline) + " first. Tools in your project run these files or read them as settings.")
			}
		}
	}
	return 0, nil
}

// cmdShell opens the configured shell. Any extra word is refused.
func (a *app) cmdShell(args []string) (int, error) {
	args, err := a.takeNetworkFlags(args)
	if err != nil {
		return 2, err
	}
	if args, err = a.takeSSHFlags(args); err != nil {
		return 2, err
	}
	resume, args, err := takeSessionResume(args)
	if err != nil {
		return 2, err
	}
	if len(args) > 0 {
		return 2, extraArgErr(args[0], "coop shell", "coop shell [<options>]", runOptions)
	}
	return a.runInCheckout([]string{a.cfg.Shell}, "", nil, false, "", resume)
}

// launchAgent runs a named agent target: its autonomous default command, with any extra CLI
// args you pass appended — so `coop claude --continue` keeps coop's autonomy + MCP
// flags and just adds yours. The agents' autonomous flags are global, so this is safe
// even before subcommands (e.g. `coop codex resume --last`). coop's own --peer and
// -- separator are stripped first so they aren't forwarded to the agent. A preset lead runs
// via launchPreset instead (the who-runs positional names a target OR a preset, never both).
func (a *app) launchAgent(target string, args []string) (int, error) {
	// The head is a target: provider[:model][/effort][@account]. Model, effort, and account ride it.
	t, err := agents.ParseTarget(target)
	if err != nil {
		return 2, targetUsage(err, "coop", "coop <agent>[:<model>][/<effort>][@<account>]")
	}
	tool := t.Provider
	args, err = a.takeNetworkFlags(args)
	if err != nil {
		return 2, err
	}
	if args, err = a.takeSSHFlags(args); err != nil {
		return 2, err
	}
	if err := refuseRemovedExposureFlags("coop "+target, args); err != nil {
		return 2, err
	}
	peerVals, args, err := extractPeer(a.launchCommand(), args)
	if err != nil {
		return 2, err
	}
	resume, args, err := takeSessionResume(args)
	if err != nil {
		return 2, err
	}
	if err := refuseEmptyPrompt("coop "+tool, args); err != nil {
		return 2, err
	}
	// `coop claude login` reads as "log in to claude" — route it to the sign-in flow like
	// `coop login claude`; the account rides the target (`coop claude@work login`).
	if len(args) >= 1 && args[0] == "login" {
		if resume != "" {
			return 2, ui.UnexpectedArgument("--resume-checkout", "coop "+tool+" login", "coop "+tool+"[@<account>] login")
		}
		acct, aerr := singleAccount(t, "coop "+tool+" login")
		if aerr != nil {
			return 2, aerr
		}
		if len(args) > 1 {
			return 2, ui.UnexpectedArgument(args[1], "coop "+tool+" login", "coop "+tool+"[@<account>] login")
		}
		return a.loginTo(tool, acct)
	}
	// Every peer's form before any account check, as coop acp and coop loop do: a peer typed wrong
	// exits 2 whatever is signed in. Whether each peer can sign in is checked once the lead is chosen.
	if _, err := resolvePeerTargets("coop "+tool, peerVals, agents.Names()); err != nil {
		return 2, err
	}
	if err := a.applyRunTarget(t, "coop "+tool); err != nil {
		return refusalExit(err), err
	}
	// A default that names no account, beside accounts that are signed in, is refused in every
	// network mode: an open box would start the agent with no sign-in although one is saved.
	if err := box.MissingDefaultAccount(a.cfg, tool, a.cfg.ActiveProfile(tool)); err != nil {
		return refusalExit(err), err
	}
	a.nudgeIfUnauthed(tool)
	peers, err := a.resolvePeers("coop "+tool, peerVals)
	if err != nil {
		return refusalExit(err), err
	}
	if err := a.refuseSessionWithoutTerminal("coop "+shellword.Quote(target), ui.HelpCommand("coop "+tool), tool, args); err != nil {
		return 2, err
	}
	return a.runAgentCommandInBox(tool, peers, args, resume)
}

// launchPreset runs an orchestration preset interactively (`coop <preset>`): its lead agent
// leads the session, its roles seed the run (routing contract, role models/credentials,
// wrappers). The who-runs positional named the preset, so there's no target to fold in — the
// lead ladder's first entry supplies the lead's model/account (applyPreset). --peer still adds
// ad-hoc read-only peers on top of the preset's own consult roles.
func (a *app) launchPreset(p *preset.Preset, args []string) (int, error) {
	tool := p.Lead().Provider
	args, err := a.takeNetworkFlags(args)
	if err != nil {
		return 2, err
	}
	if err := refuseRemovedExposureFlags("coop "+p.Name, args); err != nil {
		return 2, err
	}
	peerVals, args, err := extractPeer(a.launchCommand(), args)
	if err != nil {
		return 2, err
	}
	resume, args, err := takeSessionResume(args)
	if err != nil {
		return 2, err
	}
	if err := refuseEmptyPrompt("coop "+p.Name, args); err != nil {
		return 2, err
	}
	if _, err := resolvePeerTargets("coop "+p.Name, peerVals, agents.Names()); err != nil {
		return 2, err // peer forms first, as in launchAgent
	}
	if err := a.applyPinnedPreset(p, tool); err != nil {
		return refusalExit(err), err
	}
	if err := box.MissingDefaultAccount(a.cfg, tool, a.cfg.ActiveProfile(tool)); err != nil {
		return refusalExit(err), err
	}
	a.nudgeIfUnauthed(tool)
	peers, err := a.resolvePeers("coop "+p.Name, peerVals)
	if err != nil {
		return refusalExit(err), err
	}
	if err := a.refuseSessionWithoutTerminal("coop "+p.Name, "coop help presets", tool, args); err != nil {
		return 2, err
	}
	return a.runAgentCommandInBox(tool, peers, args, resume)
}

// nudgeIfUnauthed prints one heads-up (TTY only, never blocks) when the account this run will use
// isn't signed in — so a first `coop claude` names the fix instead of failing opaquely inside the
// box. It stays a WARNING: the launch continues, because an agent CLI may still find its own
// credentials, and only a run that truly requires one refuses (needsAccountErr).
func (a *app) nudgeIfUnauthed(tool string) {
	if !ui.IsTerminal(os.Stdin) {
		return
	}
	account := a.cfg.ActiveProfile(tool)
	if need := box.ProfileSignIn(a.cfg, tool, account, time.Now()); need != agents.SignedIn {
		warnSignIn(titleName(tool), need, agents.LoginTarget(tool, account))
	}
}

// selectRunProfile points cfg at the credential profile chosen with the target's @account for a
// run of tool (a no-op when profile is ""). It requires a stored profile or the effective env-only
// default — a typo otherwise silently creates an empty husk dir (box.Run pre-creates the active
// profile), the very clutter `coop credentials rm` cleans up — and notes (without blocking) one
// that isn't signed in.
// Shared by every agent-launch path: launchAgent, launchPreset, cmdACP.
func (a *app) selectRunProfile(tool, profile string) error {
	if profile == "" {
		return nil
	}
	if err := a.requireProfile(tool, profile); err != nil {
		return err
	}
	a.warnRunProfile(tool, profile)
	a.cfg.SetActiveProfile(tool, profile)
	return nil
}

func (a *app) warnRunProfile(tool, profile string) {
	if need := box.ProfileSignIn(a.cfg, tool, profile, time.Now()); need != agents.SignedIn {
		warnSignIn(profile, need, agents.LoginTarget(tool, profile))
	}
}

// selectRunModel points cfg at the model chosen by a run target (a no-op when model is "").
// Deliberately unvalidated: model ids churn faster than coop releases, so the
// agent CLI stays the source of truth — a bad id fails loudly in the agent's own error.
// Shared by every agent-launch path: launchAgent, launchPreset, cmdACP, and the fork paths.
func (a *app) selectRunModel(tool, model string) {
	if model != "" {
		a.cfg.SetActiveModel(tool, model)
	}
}

// selectRunEffort applies a single run's explicit reasoning effort (the target's /effort) to
// tool's top tier, mirroring selectRunModel. Empty is a no-op (the agent's default stands).
func (a *app) selectRunEffort(tool, effort string) {
	if effort != "" {
		a.cfg.SetActiveEffort(tool, effort)
	}
}

// selectRunFast applies a single run's explicit fast mode (the target's +fast) to tool's top tier.
// False is a no-op: a run asks for the faster, pricier tier only by name.
func (a *app) selectRunFast(tool string, fast bool) {
	if fast {
		a.cfg.SetActiveFast(tool, true)
	}
}

// applyOneOff applies a single run's decomposed one-off (model, account) to tool: model may
// carry a model@account shortcut (matching a preset ladder entry), and credential pins the
// account. Both empty is a no-op — the preset/default stands. It's the single-run analog of
// the loop's oneOffLadder; a bad shape (e.g. an account given in both the model's @ and
// credential) errors.
func (a *app) applyOneOff(tool, model, credential, effort string) error {
	a.selectRunEffort(tool, effort) // effort rides with the model but can be set even when model/account aren't
	rungs, err := oneOffLadder(model, credential, effort)
	if err != nil {
		return err
	}
	if rungs == nil {
		return nil
	}
	t := rungs[0]
	if err := a.selectRunProfile(tool, t.Account()); err != nil {
		return err
	}
	a.selectRunModel(tool, t.Model)
	return nil
}

// extractPeer pulls every --peer <target> (repeatable) out of a run's args — each value is one
// peer the lead may consult read-only on hard calls (see box.RunSpec.Peers). A valueless occurrence
// is refused in the shared block, naming the command it came from. `--`-aware. The one --peer parser
// for every command.
func extractPeer(command string, args []string) (peers, rest []string, err error) {
	return extractRepeatable(command, args, "--peer",
		command+" --peer <target> [--peer <target>...]", command+" --peer codex")
}

// extractRepeatable collects every `--flag <value>` occurrence (repeatable) out of args, in
// order, returning the values and the remaining args. A valueless occurrence (a typo, or a bare
// flag) is refused in the shared block, with example as the spelling that works. Stops at `--` — everything after is the agent's
// own, forwarded verbatim (so an agent's OWN --peer still reaches it).
func extractRepeatable(command string, args []string, flag, usage, example string) (vals, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return vals, append(rest, args[i:]...), nil
		}
		if args[i] == flag || strings.HasPrefix(args[i], flag+"=") {
			v, n, _, e := ui.FlagValue(args, i, flag)
			if e != nil {
				return nil, nil, ui.MissingRepeatableOptionValue(flag, command, usage, example)
			}
			vals = append(vals, v)
			i += n - 1
			continue
		}
		rest = append(rest, args[i])
	}
	return vals, rest, nil
}

// refuseEmptyPrompt refuses a launch that ends with -p and has no prompt anywhere. An agent session
// never reads piped input, so no agent could get its prompt any other way, and the refusal comes
// before a box starts rather than as the agent's own error inside one. Anything after -p, even a word
// that starts with a dash, is left for the agent to read, and so is a -p after a plain word: that
// word may be Claude's prompt (`coop claude "fix it" -p`) or a subcommand whose own -p it is.
func refuseEmptyPrompt(command string, args []string) error {
	typed := args
	if i := slices.Index(args, "--"); i >= 0 {
		if i+1 < len(args) {
			return nil // `-p -- --help`: what follows is the agent's
		}
		typed = args[:i]
	}
	n := len(typed)
	// A blank value (`-p ""`, `-p "   "`, `-p= `) is no prompt either: the agent would fail on it, or
	// make a model call with nothing to do.
	switch {
	case n > 0 && strings.HasPrefix(typed[n-1], "-p=") && strings.TrimSpace(typed[n-1][3:]) == "":
	case n > 0 && typed[n-1] == "-p":
	case n > 1 && typed[n-2] == "-p" && strings.TrimSpace(typed[n-1]) == "":
		n--
	default:
		return nil
	}
	for _, arg := range typed[:n-1] {
		if !strings.HasPrefix(arg, "-") {
			return nil
		}
	}
	return ui.MissingOptionValue("-p", command, command+` -p "fix the failing test"`)
}

// sessionInputIsTerminal reports whether coop's input is a terminal. Only then does a box get a TTY
// (box.decideTTY), so only then can an agent open its interactive session. Output does not matter:
// a terminal input still gives the box its TTY. A var so a test can drive both sides.
var sessionInputIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }

// refuseSessionWithoutTerminal stops a launch that would open an agent's interactive session when
// coop's input is not a terminal, before any box or network work. The box would have no TTY, and an
// agent session never reads piped input, so the agent could only fail inside it (Claude Code with
// its own --print error). A command the adapter knows ends at once (-p, --version) runs as before,
// and so does any typed word (a prompt, a subcommand, an option's value): the agent decides those.
func (a *app) refuseSessionWithoutTerminal(command, help, agent string, args []string) error {
	if sessionInputIsTerminal() {
		return nil
	}
	ag, ok := agents.Get(agent)
	typed := agentArgs(agent, args)
	if !ok || !ag.InteractiveInvocation(slices.Concat(a.defaultCmd(agent), typed)) {
		return nil
	}
	for _, arg := range typed {
		if !strings.HasPrefix(arg, "-") {
			return nil
		}
	}
	return sessionNeedsTerminal(command, ag.DisplayName(),
		[2]string{"Run one prompt:", command + ` -p "fix the failing test"`}, [2]string{"Help:", help})
}

// sessionNeedsTerminal is the refusal for an interactive agent session started without a terminal;
// rows name what does the same work without one.
func sessionNeedsTerminal(command, agentName string, rows ...[2]string) *ui.UsageError {
	return &ui.UsageError{
		Headline: fmt.Sprintf("%q needs a terminal", command),
		Cause:    "It opens " + agentName + "'s interactive session, and this input is not a terminal.\nco:op does not pass piped input to an agent.",
		Rows:     rows,
	}
}

// agentArgs is what an agent's CLI receives from a launch: the arguments typed after its name, without
// coop's `--`. coop uses the first "--" to mark the end of ITS own flags, and it must not reach the
// agent: `coop claude -- -p "x"` would run claude with `-- -p "x"`, which it reads as positional, so
// `-p` stops being a flag (and `coop codex -- --profile w` never reaches codex's own --profile). It's
// consumed only here, after every coop-flag extractor has run, since those need the `--` to know where
// coop's flags end.
func agentArgs(agent string, args []string) []string {
	typed, native := args, []string(nil)
	if i := slices.Index(args, "--"); i >= 0 {
		typed, native = args[:i], args[i+1:]
	}
	if ag, ok := agents.Get(agent); ok {
		return ag.LaunchArgs(typed, native)
	}
	return slices.Concat(typed, native)
}

// defaultCmd is the agent's autonomous interactive command. Its callers pass a registered agent
// (dispatch refuses an unknown command); an unknown name would come back as itself.
func (a *app) defaultCmd(tool string) []string {
	if ag, ok := agents.Get(tool); ok {
		return ag.Interactive(a.cfg)
	}
	return []string{tool}
}

// loginUsage is `coop login`'s syntax, shared by its missing- and extra-argument refusals.
const loginUsage = "coop login <agent>[@<account>]"

func (a *app) cmdLogin(args []string) (int, error) {
	// The account rides the target (coop login claude@work).
	// The agent is required — bare `coop login` must not silently default to one (it would open a
	// browser and block); name it explicitly, like the help shows. A stray extra arg is a typo,
	// not a second target, so reject it rather than silently ignore.
	if len(args) == 0 {
		return 2, ui.MissingArgument("agent", "coop login", loginUsage)
	}
	// An inference server signs in with a key, not through an agent's own sign-in.
	server, isServer, err := splitServerLogin(args)
	if err != nil {
		return 2, err
	}
	if isServer {
		return a.loginServer(server)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return 2, ui.UnknownOptionAmong(arg, "coop login", serverLoginOptions)
		}
	}
	if len(args) > 1 {
		return 2, ui.UnexpectedArgument(args[1], "coop login", loginUsage)
	}
	t, err := agents.ParseTarget(args[0])
	if err != nil {
		return 2, targetUsage(err, "coop login", loginUsage)
	}
	// login authenticates an account; a :model in the target has no meaning here.
	if t.Model != "" {
		return 2, &ui.UsageError{
			Headline: `"coop login" does not take a model`,
			Rows:     [][2]string{{"Usage:", loginUsage}, {"Help:", "coop help login"}},
		}
	}
	acct, err := singleAccount(t, "coop login")
	if err != nil {
		return 2, err
	}
	return a.loginTo(t.Provider, acct)
}

// splitEqualsOptions rewrites --name=value into the two-argument form for the named options, so a
// parser that matches bare names takes both spellings. An empty value is passed on as empty, for
// the parser to refuse as it refuses any bad value.
func splitEqualsOptions(args []string, names ...string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		name, value, found := strings.Cut(arg, "=")
		if !found || !slices.Contains(names, name) {
			out = append(out, arg)
			continue
		}
		out = append(out, name, value)
	}
	return out
}

// validProfileName keeps a target's @account name to a single safe path segment, so it cannot
// traverse or collide outside the agent's profiles/ vault (no '/', '\', '..',
// '.', empty, or leading '-'). Login is the path that CREATES the dir from the name, so it's the
// gate; runs/select/rm/default already require an existing profile.
func validProfileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "-") {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

var loginInputIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }

// loginTo runs an agent's sign-in flow in the box; its token persists in the agent's
// config dir for the chosen credential. Shared by `coop login <provider>[@<account>]` and
// `coop <provider>[@<account>] login`.
func (a *app) loginTo(tool, profile string) (int, error) {
	ag, ok := agents.Get(tool)
	if !ok {
		return 2, unknownAgentErr(tool, "coop login")
	}
	if profile == "" {
		// A bare `coop login claude` refreshes the profile your runs actually USE — the marked
		// default — not a profile literally named "default". Targeting the literal name both
		// re-authed the wrong slot (runs kept using the marked profile's expired token) and
		// kept re-creating a husk "default" dir the user had deleted.
		profile = a.cfg.DefaultProfileOf(tool)
	}
	// Validate the profile name (a static arg) before the environment checks below, so a traversal
	// name like "../../x" can't escape the vault and fails the same way piped or at a tty.
	if !validProfileName(profile) {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid account name %q", profile),
			Cause:    "Use one name, without \":\", \"@\", \"/\", or \"\\\".\nThe name cannot be \".\", \"..\", or start with \"-\".",
			Rows:     [][2]string{{"Help:", "coop help login"}},
		}
	}
	// An agent's sign-in would replace the server this account holds, with its key and models.
	if box.AccountBackend(a.cfg, tool, profile) != nil {
		again := [2]string{"Remove the server first:", agents.CredentialsCommand(tool, profile, "rm")}
		if server := agents.ServerName(profile); server != "" {
			again = [2]string{"Sign in to the server:", agents.LoginCommand(server)}
		}
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("The %s account %q holds an inference server", titleName(tool), profile),
			Rows: [][2]string{again,
				{"Sign in to " + titleName(tool) + ":", "coop login " + tool + "@<account>"},
				{"Help:", "coop help login"}},
		}
	}
	// Login is interactive — it prompts for a paste code or API key (reading the tty directly). Refuse a
	// non-terminal stdin up front rather than blocking forever on a piped/redirected run.
	if !loginInputIsTerminal() {
		return 2, &ui.UsageError{
			Headline: `"coop login" needs an interactive terminal`,
			Cause:    "Run it directly in your terminal to complete sign-in.",
			Rows:     [][2]string{{"Help:", "coop help login"}},
		}
	}
	if err := a.ensureRuntime(); err != nil { // before the handoff says a sign-in is under way
		return -1, err
	}
	// Saving a named sign-in reads any older login under profiles/, so make that folder's private
	// ancestors safe before anything starts.
	if profile != config.DefaultProfile {
		if err := box.EnsureProfilesDir(a.cfg, tool); err != nil {
			return -1, err
		}
	}
	a.cfg.SetActiveProfile(tool, profile)
	loginHandoff(tool, profile)
	previousLogin := a.loginProvider
	originalConfig := a.cfg
	stagingConfig, stagingRoot, err := box.NativeSignInStage(originalConfig)
	if err != nil {
		return -1, err
	}
	// A stopped or failed sign-in leaves nothing anyone could recover, and may leave a provider's
	// partial files, so the stage goes with it. Only a failed save keeps it, and names it.
	keepStage := false
	defer func() {
		if !keepStage {
			_ = box.RemoveNativeSignInStage(originalConfig, stagingRoot)
		}
	}()
	// Sign-in needs no project and gets none: the box works in an empty folder of its own, so a
	// login run from the home folder, or from a folder Coop refuses as a project, mounts neither.
	workspace := filepath.Join(stagingRoot, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		return -1, err
	}
	stagingConfig.RepoOverride = workspace
	a.cfg = stagingConfig
	a.loginProvider = tool
	defer func() { a.loginProvider, a.cfg = previousLogin, originalConfig }()
	code, err := a.runInBox(ag.Login(a.cfg), tool, nil) // mounts only the agent being logged in to
	if status, stopped := signInStopped(code, err); stopped {
		loginCancelled()
		return status, err
	}
	if err != nil || code != 0 {
		return code, err // the box already reported how the command ended
	}
	if err := box.ImportNativeSignIn(context.Background(), originalConfig, tool, profile, stagingConfig.AgentDir(tool)); err != nil {
		if errors.Is(err, box.ErrNoNativeSignIn) {
			// The provider ended cleanly with no login to save: it took a Ctrl-C itself (Codex
			// answers one with status 0) or was closed before the sign-in finished. Nothing was
			// written, so there is nothing to keep and no failure to report.
			loginCancelled()
			return interruptedStatus, nil
		}
		keepStage = true
		return -1, fmt.Errorf("could not save the sign-in. The provider's files are kept at %s: %w", stagingRoot, err)
	}
	if err := box.RemoveNativeSignInStage(originalConfig, stagingRoot); err != nil {
		return -1, fmt.Errorf("sign-in saved; temporary sign-in cleanup failed: %w", err)
	}
	// Exiting zero is not proof: the provider may have been dismissed without writing a usable
	// credential, and a green ✓ over that would send the user into a failing run.
	return finishLogin(originalConfig, tool, profile)
}

// finishLogin reports a saved sign-in. The first account an agent gets becomes its default even
// when it has a name, so coop <agent> runs it; an agent that already has accounts keeps its default.
func finishLogin(cfg *config.Config, tool, profile string) (int, error) {
	ready := box.ProfileCredentialReady(cfg, tool, profile, time.Now())
	madeDefault := false
	if profiles, err := box.EffectiveProfiles(cfg, tool); ready && err == nil && profile != cfg.DefaultProfileOf(tool) &&
		slices.Equal(profiles, []string{profile}) {
		if err := cfg.SetDefaultProfile(tool, profile); err != nil {
			return -1, ui.CommandFailed(fmt.Sprintf("Signed in to %s as %s, but could not make it the default", titleName(tool), profile),
				err.Error(), [2]string{"Choose a default:", agents.CredentialsCommand(tool, profile, "default")})
		}
		madeDefault = true
	}
	loginResult(tool, profile, ready, madeDefault)
	return 0, nil
}

// loginHandoff names the sign-in before host setup. Provider guidance belongs at launch.
func loginHandoff(tool, profile string) {
	ui.Note("Signing in to %s\n", loginTargetName(tool, profile))
}

func (a *app) loginStartingNotice(tool string) string {
	if a.loginProvider != tool || tool == "" {
		return ""
	}
	return fmt.Sprintf("Follow %s's sign-in instructions below", titleName(tool))
}

// loginResult reports the sign-in only when a usable credential was actually persisted; ready=false
// says exactly that much — the provider exited, and coop could not confirm it. madeDefault says the
// sign-in also became the agent's default, so the bare agent starts it.
func loginResult(tool, profile string, ready, madeDefault bool) {
	title := titleName(tool)
	if !ready {
		warnRows(fmt.Sprintf("%s exited, but co:op could not confirm sign-in", title),
			[2]string{"Accounts:", "coop credentials " + tool})
		return
	}
	ui.Note("")
	ui.OK("Signed in to %s%s", title, loginAccountSuffix(tool, profile))
	start := loginTargetName(tool, profile)
	if madeDefault {
		ui.OK("%s will use %s by default", title, profile)
		start = tool
	}
	ui.Note("\nStart %s:\n  %s", title, "coop "+start)
}

// interruptedStatus is the status a shell gives a command Ctrl-C stopped: 128 plus SIGINT.
const interruptedStatus = 130

// stoppedStatuses are the statuses of a launch that a signal Coop heard stopped: 128 plus SIGHUP,
// SIGINT and SIGTERM.
var stoppedStatuses = []int{129, interruptedStatus, 143}

// signInStopped reports a sign-in a person ended, and the status Coop exits with. Three shapes: a
// stop Coop heard once the box ran, which comes back as a cancellation; a stop before the box
// started, which the launch already reported and ended with the status of its signal whatever the
// stop broke on the way; and a provider that took the Ctrl-C itself and quit with 130. Any other
// ending is the provider's own, however it went.
func signInStopped(code int, err error) (int, bool) {
	switch {
	case errors.Is(err, context.Canceled):
		if code <= 0 {
			code = interruptedStatus
		}
		return code, true
	case errors.Is(err, ui.ErrReported) && slices.Contains(stoppedStatuses, code):
		return code, true
	case err == nil && code == interruptedStatus:
		return code, true
	}
	return 0, false
}

// loginCancelled is coop's whole say after a sign-in a person stopped. The promise is true on every
// path that reaches it: a stopped sign-in is never saved, and its staging folder is removed.
func loginCancelled() { ui.Note("\nSign-in cancelled. Nothing was saved.") }

// loginTargetName is the target a person would type for this account: the bare agent for its
// built-in default slot, agent@account for a named one.
func loginTargetName(tool, profile string) string {
	if profile == config.DefaultProfile {
		return tool
	}
	return tool + "@" + profile
}

// loginAccountSuffix names the account only when it is a named one — "Signed in to Claude" for the
// default slot, "Signed in to Claude as work" for a second subscription.
func loginAccountSuffix(tool, profile string) string {
	if profile == config.DefaultProfile {
		return ""
	}
	return " as " + profile
}

// cmdPrompt prints a compact, single-line status of this repo for embedding in a shell prompt, a
// tmux status bar, or a menubar: task-queue counts and fork/loop activity, "·"-separated,
// non-zero segments only — nothing when idle, so an embedding prompt stays clean. It is READ-ONLY
// and does only cheap local reads (the task dirs + fork pidfiles, plus one git-root lookup and the
// signing check below) — never a per-fork git shell-out and never docker — so it's safe to run on
// every prompt redraw. It takes
// no arguments and never errors out loud (a prompt must not spew): an unresolvable repo prints
// nothing.
func (a *app) cmdPrompt(args []string) (int, error) {
	if err := rejectArgs("prompt", args); err != nil {
		return 2, err
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 0, nil // not in a resolvable repo → stay quiet
	}
	var c tasks.TaskCounts
	if queues, err := a.queueRoots(repo); err == nil {
		// Each queue alone, so one that cannot be read does not hide the others' tasks.
		for _, queue := range queues {
			if one, err := tasks.CountOpenTasks([]string{queue}); err == nil {
				c.Todo, c.Doing, c.Blocked = c.Todo+one.Todo, c.Doing+one.Doing, c.Blocked+one.Blocked
			}
		}
	}
	// Fork activity from a dir listing + pidfiles — no git, so it stays prompt-cheap.
	names, _ := forkspace.Names(repo) // prompt decoration is deliberately best-effort
	looping := 0
	for _, n := range names {
		if forkspace.RunningPid(repo, n) > 0 {
			looping++
		}
	}
	// Whether you sign by default costs one `git config` call on every redraw; only when you do, one
	// more bounded git call asks whether HEAD is unsigned (a box commit not yet signed) — a nudge to
	// run `coop sign` before a protected remote rejects the push.
	signWarn := false
	if forkspace.WantsSigning() {
		signWarn = headUnsigned(repo)
	}
	if line := promptLine(c, len(names), looping, signWarn); line != "" {
		fmt.Println(line)
	}
	return 0, nil
}

// promptLine builds coop prompt's compact status line from the counts: non-zero segments only,
// "·"-separated, returning "" when everything is idle so an embedding prompt shows nothing.
func promptLine(c tasks.TaskCounts, forks, looping int, signWarn bool) string {
	var seg []string
	if c.Todo > 0 {
		seg = append(seg, fmt.Sprintf("%d todo", c.Todo))
	}
	if c.Doing > 0 {
		seg = append(seg, fmt.Sprintf("%d in progress", c.Doing))
	}
	if c.Blocked > 0 {
		seg = append(seg, fmt.Sprintf("%d blocked", c.Blocked))
	}
	// Running loops qualify the fork count rather than standing beside it: a loop runs IN a fork,
	// so two separate numbers read as two separate populations.
	if forks > 0 {
		row := ui.Count(forks, "fork")
		if looping > 0 {
			row += fmt.Sprintf(" (%d running)", looping)
		}
		seg = append(seg, row)
	}
	if signWarn {
		seg = append(seg, "unsigned commit")
	}
	return strings.Join(seg, " · ")
}

// refuseOfflineOnePrompt stops a one-prompt agent run in an offline box: it cannot reach its provider,
// and every client waits forever, so a script would hang. An interactive session still starts.
func refuseOfflineOnePrompt(cfg *config.Config, spec box.RunSpec) error {
	ag, ok := agents.Get(spec.Agent)
	if !ok || !spec.AgentCommand || cfg.Egress != "none" || !ag.OnePrompt(spec.Cmd) {
		return nil
	}
	return ui.CommandFailed(ag.DisplayName()+" cannot answer a prompt offline",
		ag.DisplayName()+" needs to reach "+ag.Vendor()+", and an offline box blocks that, so the run would wait forever.",
		[2]string{"", "Run it with --egress filtered, which reaches the provider and nothing you have not approved."})
}
