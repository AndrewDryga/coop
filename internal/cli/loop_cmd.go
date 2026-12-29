package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop loop`'s own grammar, read by its refusals: the command a rejection names, its syntax, the
// options a correction may suggest, and one valid --max-tasks invocation.
const (
	loopCommand     = "coop loop"
	loopUsage       = "coop loop [<target|preset>] [<options>]"
	maxTasksExample = "coop loop --max-tasks 5"
)

var loopOptions = []string{
	"--tasks", "--task", "--peer", "--review-task", "--review-only", rereadPromptsOption, "--max-tasks", "--preflight", "--no-preflight", "--no-mcp", "--debug-on-fail", "--detach",
	"--egress", "--allow-domain", "--egress-rules",
}

// rereadPromptsOption gives a pending final review whose stored prompts cannot fit a box the ones in
// .agent/loop.yaml, for one run (loop.RunSpec.RereadReviewPrompts).
const rereadPromptsOption = "--reread-prompts"

// loopInputIsTerminal is the terminal check --reread-prompts makes; tests replace it.
var loopInputIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }

// errRereadPromptsNeedsTerminal keeps --reread-prompts a person's tool. The stored prompts are the
// review a run promised its tasks, and .agent/loop.yaml is a file those tasks can edit. An agent's
// shell has no terminal.
var errRereadPromptsNeedsTerminal = &ui.UsageError{
	Headline: "coop loop " + rereadPromptsOption + " needs a person at a terminal",
	Cause:    "It replaces a pending final review's stored prompts that are too long for a box with the ones in .agent/loop.yaml.",
	Rows:     [][2]string{{"", "A person runs the same command in a terminal."}},
}

// parseLoopArgs resolves `coop loop`'s leading who-runs positional — a TARGET
// (provider[:model][/effort][@account,…]) OR a PRESET NAME (validated by cmdLoop's loadRunPreset) —
// and its flags. Model + account come from the target; `--peer`/`--tasks` are pre-extracted by
// cmdLoop. hasTarget is false and presetName "" when no
// positional was given (a loop.yaml work.agent then supplies the lead).
func parseLoopArgs(args []string, def bool) (t agents.Target, hasTarget bool, presetName string, debugOnFail, preflight, noMCP bool, maxTasks int, reviewOnly bool, err error) {
	preflight = def
	t, hasTarget, presetName, rest, err := takeHeadWho(args)
	if err != nil {
		return agents.Target{}, false, "", false, preflight, false, 0, false, err
	}
	rest = splitEqualsOptions(rest, "--max-tasks")
	preflightOption := "" // the first of --preflight and --no-preflight given; the other contradicts it
	for i := 0; i < len(rest); i++ {
		x := rest[i]
		switch x {
		case "--debug-on-fail":
			debugOnFail = true
		case "--preflight", "--no-preflight":
			if preflightOption != "" && preflightOption != x {
				return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, ui.ConflictingOptions(preflightOption, x, loopCommand)
			}
			preflightOption, preflight = x, x == "--preflight"
		case "--no-mcp":
			noMCP = true
		case "--review-only":
			reviewOnly = true
		case "--max-tasks":
			if maxTasks > 0 {
				return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, ui.RepeatedOption(x, loopCommand)
			}
			if i+1 >= len(rest) {
				return t, hasTarget, presetName, debugOnFail, preflight, noMCP, 0, reviewOnly, ui.MissingOptionValue(x, loopCommand, maxTasksExample)
			}
			i++
			n, convErr := strconv.Atoi(rest[i])
			if convErr != nil || n <= 0 {
				return t, hasTarget, presetName, debugOnFail, preflight, noMCP, 0, reviewOnly,
					ui.InvalidOptionValue(rest[i], x, loopCommand, "Use a whole number greater than 0.", maxTasksExample)
			}
			maxTasks = n
		default:
			if strings.HasPrefix(x, "-") {
				return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, ui.UnknownOptionAmong(x, loopCommand, loopOptions)
			}
			return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, ui.UnexpectedArgument(x, loopCommand, loopUsage)
		}
	}
	// A review-only run takes no tasks from the queue, so a task limit has nothing to count.
	if reviewOnly && maxTasks > 0 {
		return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, ui.ConflictingOptions("--review-only", "--max-tasks", loopCommand)
	}
	return t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, nil
}

func (a *app) cmdLoop(args []string) (int, error) {
	if len(args) > 0 {
		switch args[0] {
		case "logs":
			return a.cmdLoopLogs(args[1:])
		case "stop":
			return a.cmdLoopStop(args[1:])
		}
	}
	args, detach, worker := takeDetachOptions(args)
	if worker {
		return a.runLoopWorker(args)
	}
	return a.startLoop(args, detach, nil)
}

// startLoop runs `coop loop`, or with detach checks everything a run checks first and then starts
// it in the background (detachLoop). markLog is the background worker's RunSpec.MarkLog.
func (a *app) startLoop(args []string, detach bool, markLog func(string)) (int, error) {
	workerArgs := slices.Clone(args) // what a background worker re-parses: everything but -d
	// The launch's own egress flags, stripped before the loop's grammar sees them
	// and resolved ONCE by loop.Control.Run — every iteration of the drain then
	// runs under the same frozen policy.
	args, err := a.takeNetworkFlags(args)
	if err != nil {
		return 2, err
	}
	flags, rest, err := tasks.ExtractTasksFlags(loopCommand, args)
	if err != nil {
		return 2, err
	}
	peerVals, rest, err := extractPeer(loopCommand, rest)
	if err != nil {
		return 2, err
	}
	reviewTasks, rest, err := extractRepeatable(loopCommand, rest, "--review-task",
		loopCommand+" --review-task <id> [--review-task <id>...]", loopCommand+" --review-task my-task")
	if err != nil {
		return 2, err
	}
	onlyTasks, rest, err := extractRepeatable(loopCommand, rest, "--task",
		loopCommand+" --task <id> [--task <id>...]", loopCommand+" --task my-task")
	if err != nil {
		return 2, err
	}
	rereadPrompts := slices.Contains(rest, rereadPromptsOption)
	rest = slices.DeleteFunc(rest, func(arg string) bool { return arg == rereadPromptsOption })
	_, err = resolvePeerTargets(loopCommand, peerVals, agents.Names())
	if err != nil {
		return 2, err
	}
	repo, err := box.ResolveBoxRepo(a.cfg)
	if err != nil {
		return -1, err
	}
	// .agent/loop.yaml is the committed loop config; a bad file fails fast, before any box work.
	lc, err := loopcfg.Load(repo)
	if err != nil {
		return 1, err
	}
	// preflight defaults to loop.yaml preflight.enabled; --preflight/--no-preflight override.
	t, hasTarget, presetName, debugOnFail, preflight, noMCP, maxTasks, reviewOnly, err := parseLoopArgs(rest, lc.Preflight.Enabled)
	if err != nil {
		return 2, err
	}
	if detach && debugOnFail { // the shell it opens needs a terminal, which a background loop has not
		return 2, ui.ConflictingOptions("--detach", "--debug-on-fail", loopCommand)
	}
	if rereadPrompts && detach { // the background worker has no terminal to check
		return 2, ui.ConflictingOptions("--detach", rereadPromptsOption, loopCommand)
	}
	if rereadPrompts && !loopInputIsTerminal() {
		return 2, errRereadPromptsNeedsTerminal
	}
	// --no-mcp: this one run mounts no MCP anywhere (the committed form is loop.yaml `mcp: false`,
	// honored inside loop.Control.Run so fork loops get it too). Blanking MCPFile is the single switch
	// the box snapshot boundary keys off, so Claude's direct args and every provider-native config
	// all stay out of the boxes.
	if noMCP {
		a.cfg.MCPFile = ""
	}
	// A positional preset name: its lead agent leads, its roles seed the run, and its models
	// ladder becomes the rotation. A positional target instead pins the one-off ladder.
	p, err := a.loadRunPreset(loopCommand, presetName)
	if err != nil {
		return refusalExit(err), err
	}
	// .agent/loop.yaml work.agent is the committed default work ladder — used ONLY when the launch
	// names no positional who (no target and no preset). Its rungs are targets or preset names (a preset
	// rung runs the loop under that preset: its roles + lead ladder, exhausted before the next rung);
	// the first rung sets the lead agent.
	var workLadder []agents.Target
	workAgent := ""
	if !hasTarget && p == nil && len(lc.Work.Agent) > 0 {
		workAgent, p, workLadder, err = a.resolveWorkAgent(lc.Work.Agent)
		if err != nil {
			return 1, err // loop.yaml's own work.agent, not anything typed
		}
	}
	// The review steps' agent: rungs are targets or presets too; a word that is neither stops the
	// run here, before any image or box work.
	if err := loop.CheckReviewLadders(a.cfg, repo, lc); err != nil {
		return 1, err
	}
	agent := presetLeadAgent(p, t.Provider, hasTarget)
	if agent == "" {
		agent = workAgent // loop.yaml work.agent's first rung supplied the lead
	}
	if agent == "" { // provider required — no positional who (target/preset), no loop.yaml work.agent
		return 2, noProviderErr("loop")
	}
	a.applyPreset(p, agent)
	queues, err := tasks.TaskQueues(a.cfg, repo, flags)
	if err != nil {
		return 2, err
	}
	if code, err := resolveReviewTasks(repo, queues, reviewTasks, flags); err != nil {
		return code, err
	}
	// --task names the work, so a count of tasks or a run that takes none contradicts it.
	if len(onlyTasks) > 0 && maxTasks > 0 {
		return 2, ui.ConflictingOptions("--task", "--max-tasks", loopCommand)
	}
	if len(onlyTasks) > 0 && reviewOnly {
		return 2, ui.ConflictingOptions("--task", "--review-only", loopCommand)
	}
	if code, err := resolveOnlyTasks(repo, queues, onlyTasks); err != nil {
		return code, err
	}
	// The rotation ladder: the positional target (its model + account ladder) wins; else the
	// loop.yaml work.agent ladder; else the preset lead's ladder; else the default (agent model
	// across all signed-in accounts). expandLadder turns it into concrete one-account rungs.
	var rungs []agents.Target
	switch {
	case hasTarget:
		rungs = []agents.Target{t}
	case len(workLadder) > 0:
		rungs = workLadder
	case p != nil && agent == p.Lead().Provider:
		rungs = p.LeadTargets
	}
	rot, err := a.buildRotation(agent, rungs)
	if err != nil {
		return -1, err
	}
	if len(workLadder) > 0 && p == nil {
		agent = startOnRunnableRung(workLadder, rot.Targets(), agent)
	}
	peers, err := a.resolvePeersForLeads(loopCommand, peerVals, rot.Targets())
	if err != nil {
		return refusalExit(err), err
	}
	// Everything above is usage and config; only the run itself needs the project and a container
	// runtime, so those are checked last and a usage error never reads as "runtime not found".
	if _, _, err := loadProject(a.cfg.RepoOverride); err != nil {
		return -1, err
	}
	if err := loop.RequireHead(repo); err != nil {
		return 1, err
	}
	// A review-only run with no review to settle only says so, and must not wait for a runtime check
	// or an image build to do it. A review comes from a pending-review record or from a completion
	// window its owner left, which the loop's start recovers, so with neither the answer is known
	// here. If the check fails, the loop answers as before.
	if reviewOnly && len(reviewTasks) == 0 {
		hosts := make([]string, len(queues))
		for i, queue := range queues {
			hosts[i] = filepath.Join(repo, queue)
		}
		if pending, err := tasks.FinalReviewMayBePending(repo, hosts); err == nil && !pending {
			loop.PrintNoReviewPending()
			return 0, nil
		}
	}
	if err := a.ensureRuntime(); err != nil {
		return -1, err
	}
	img := box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	if img == a.cfg.BaseImage {
		if err := a.ensureManagedBase(); err != nil {
			return 1, err
		}
	}
	options := continueOptions(noMCP, preflight, lc.Preflight.Enabled, debugOnFail)
	continueCmd, err := loopContinueCommand(t, hasTarget, presetName, flags, peers, options, a.network)
	if err != nil {
		return 2, err
	}
	if detach {
		return a.detachLoop(repo, box.RunSpec{
			Repo: repo, Image: img, Agent: agent, Preset: a.preset, Peers: peers,
			Homes: a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache, NetworkAdmission: true,
		}, workerArgs)
	}
	retry, stop := context.WithTimeout(context.Background(), savedSessionLimit)
	a.retrySavedSessions(retry, repo, nil)
	stop()
	return a.loopctl().Run(loop.RunSpec{ // local loop: no fork label, no fork owner
		Repo: repo, Image: img, Agent: agent,
		Rotation: rot, Queues: queues, Preset: a.preset, Peers: peers,
		DebugOnFail: debugOnFail, Preflight: preflight, MaxTasks: maxTasks,
		OnlyTasks:   onlyTasks,
		ReviewTasks: reviewTasks,
		ReviewOnly:  reviewOnly,
		Continue:    continueCmd,
		Network:     a.network.admission(),
		MarkLog:     markLog,
		// The stored prompts stay in the pending review: a later run without the option uses them.
		RereadReviewPrompts: rereadPrompts,
	})
}

// resolveReviewTasks checks every --review-task ID before the loop prepares anything: each must
// name one completed task in the selected queues. The loop's import still checks the task's
// completion record and commit; this turns a mistyped ID into an input error instead of a failure
// after the run has started.
func resolveReviewTasks(repo string, queues, ids, taskFlags []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	found := map[string][]tasks.Item{}
	for _, queue := range queues {
		items, err := tasks.ReadOpenTaskTree(filepath.Join(repo, queue))
		if err != nil {
			return 1, err
		}
		for _, item := range items {
			found[item.ID] = append(found[item.ID], item)
		}
	}
	for _, id := range ids {
		switch matches := found[id]; {
		case len(matches) > 1:
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("Task %q is in more than one task queue", id),
				Cause:    "Choose its queue with --tasks <path>.",
				Rows:     [][2]string{{"Help:", ui.HelpCommand(loopCommand)}},
			}
		case len(matches) == 0 || matches[0].State != tasks.StateDone:
			listing := "coop tasks ls --done --all"
			for _, queue := range taskFlags {
				listing += " --tasks " + shellWord(queue)
			}
			rows := [][2]string{{"See completed tasks:", listing}, {"Help:", ui.HelpCommand(loopCommand)}}
			// --review-task takes a whole ID, unlike coop tasks, so name the one a part of it fits.
			var fits []string
			for full, items := range found {
				if strings.Contains(full, id) && items[0].State == tasks.StateDone {
					fits = append(fits, full)
				}
			}
			if len(fits) == 1 {
				rows = append([][2]string{{"Use its whole ID:", "--review-task " + fits[0]}}, rows...)
			}
			return 2, &ui.UsageError{Headline: fmt.Sprintf("No completed task matches %q", id), Rows: rows}
		}
	}
	return 0, nil
}

// dropDoneTasks leaves out the --task IDs already done in the queues, so a command that repeats
// them, such as a fork's continue command after one of them merged, works the rest. An ID it
// cannot find stays, for resolveOnlyTasks to refuse.
func dropDoneTasks(repo string, queues, ids []string) ([]string, []string, error) {
	done := map[string]bool{}
	for _, queue := range queues {
		root := queue
		if !filepath.IsAbs(root) {
			root = filepath.Join(repo, queue)
		}
		items, err := tasks.ReadOpenTaskTree(root)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range items {
			if item.State == tasks.StateDone {
				done[item.ID] = true
			}
		}
	}
	var open, skipped []string
	for _, id := range ids {
		if done[id] {
			skipped = append(skipped, id)
		} else {
			open = append(open, id)
		}
	}
	return open, skipped, nil
}

// resolveOnlyTasks checks every --task ID before the loop prepares anything: each must name one
// task in Todo or In progress in the selected queues, by its whole ID, and be given once.
func resolveOnlyTasks(repo string, queues, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	found := map[string][]tasks.Item{}
	for _, queue := range queues {
		root := queue
		if !filepath.IsAbs(root) {
			root = filepath.Join(repo, queue)
		}
		items, err := tasks.ReadOpenTaskTree(root)
		if err != nil {
			return 1, err
		}
		for _, item := range items {
			found[item.ID] = append(found[item.ID], item)
		}
	}
	help := [2]string{"Help:", ui.HelpCommand(loopCommand)}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return 2, &ui.UsageError{Headline: fmt.Sprintf("Task %q is given to --task more than once", id), Rows: [][2]string{help}}
		}
		seen[id] = true
		switch matches := found[id]; {
		case len(matches) > 1:
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("Task %q is in more than one task queue", id),
				Cause:    "Choose its queue with --tasks <path>.",
				Rows:     [][2]string{help},
			}
		case len(matches) == 0:
			rows := [][2]string{{"See the tasks:", "coop tasks"}, help}
			// --task takes a whole ID, unlike coop tasks, so name the one a part of it fits.
			var fits []string
			for full, items := range found {
				if id != "" && strings.Contains(full, id) && (items[0].State == tasks.StateTodo || items[0].State == tasks.StateInProgress) {
					fits = append(fits, full)
				}
			}
			if len(fits) == 1 {
				rows = append([][2]string{{"Use its whole ID:", "--task " + fits[0]}}, rows...)
			}
			return 2, &ui.UsageError{Headline: fmt.Sprintf("No task matches %q", id), Rows: rows}
		case matches[0].State != tasks.StateTodo && matches[0].State != tasks.StateInProgress:
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("Task %q is %s", id, strings.ReplaceAll(tasks.StateLabel(matches[0].State), "_", " ")),
				Cause:    "A loop works tasks in Todo or In progress.",
				Rows:     [][2]string{{"See the tasks:", "coop tasks"}, help},
			}
		}
	}
	return 0, nil
}

// loopContinueCommand is the command that resumes this run, for the reports that tell the reader
// how to carry on. It repeats the who-runs positional and every option the user typed that changes
// what the loop does: queues, peers, the given options and the network flags. --max-tasks, --task and
// --review-only describe THIS invocation, and repeating one would suggest continuing means stopping
// early again; a --review-task import is already part of the pending final review the next loop
// resumes.
func loopContinueCommand(t agents.Target, hasTarget bool, presetName string, taskFlags []string, peers []agents.Target, options []string, network networkFlags) (string, error) {
	command := "coop loop"
	switch {
	case hasTarget:
		command += " " + shellWord(t.String()) // a model may hold [ ] * ?, which a shell would expand
	case presetName != "":
		command += " " + presetName
	}
	for _, queue := range taskFlags {
		command += " --tasks " + shellWord(queue)
	}
	for _, peer := range peers {
		command += " --peer " + shellWord(peer.String())
	}
	for _, option := range options {
		command += " " + option
	}
	return withNetworkArgs(command, network)
}

// continueOptions are the typed options a Continue line repeats besides queues, peers and network
// flags. Preflight is repeated only when it overrides loop.yaml, the default the next run reads again.
func continueOptions(noMCP, preflight, preflightDefault, debugOnFail bool) []string {
	var options []string
	if noMCP {
		options = append(options, "--no-mcp")
	}
	if preflight != preflightDefault {
		if preflight {
			options = append(options, "--preflight")
		} else {
			options = append(options, "--no-preflight")
		}
	}
	if debugOnFail {
		options = append(options, "--debug-on-fail")
	}
	return options
}

// withNetworkArgs appends a launch's --egress, --allow-domain and --egress-rules to its Continue
// command: a pasted resume that dropped an allowed host runs boxes that cannot reach it, so every
// task that fetches from that host fails on the network.
func withNetworkArgs(command string, network networkFlags) (string, error) {
	args, err := network.args()
	if err != nil {
		return "", err
	}
	for _, arg := range args {
		command += " " + shellWord(arg)
	}
	return command, nil
}

// shellWord quotes one user-supplied queue path for the POSIX shells Coop supports. Continuation
// text is a command a person pastes, so a metacharacter must stay data rather than become a second
// argument or shell program.
func shellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_+,-./:@", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// loopctl builds the loop engine for one run: the config and runtime it works with, the version
// -ldflags pinned to this package, and the three behaviors the engine needs from the CLI that
// owns the process (see internal/loop's Host doc). One Control per invocation, like forkctl().
func (a *app) loopctl() *loop.Control {
	return loop.New(a.cfg, a.rt, resolveVersion(), loop.Host{
		SweepOrphanBoxes: a.collectOrphanBoxes,
		SignUnpushed:     a.signUnpushed,
		SignWorker:       a.signWorker,
		BuildRotation:    a.buildRotation,
	})
}

// startOnRunnableRung returns the provider a work.agent ladder's loop starts on: the rotation's first
// rung. The rotation leaves out an entry with no signed-in account, so a ladder whose first entry
// is one starts on the next, and each left-out entry is named with the command that signs it in.
func startOnRunnableRung(ladder, runnable []agents.Target, agent string) string {
	if len(runnable) == 0 {
		return agent
	}
	for _, rung := range ladder {
		if !slices.ContainsFunc(runnable, func(target agents.Target) bool { return target.Provider == rung.Provider }) {
			login := rung.Provider
			if rung.Account() != "" {
				login = agents.LoginTarget(rung.Provider, rung.Account())
			}
			ui.Warn("Skipping %s in .agent/loop.yaml's work.agent: no signed-in account. Sign in: %s",
				agents.DisplayTarget(rung.String()), agents.LoginCommand(login))
		}
	}
	return runnable[0].Provider
}

// resolveWorkAgent turns a .agent/loop.yaml work.agent ladder into the lead agent, an optional
// preset to apply (the FIRST preset rung — its roles wire the run), and the concrete target ladder
// to rotate: each preset rung expands to its lead ladder (nested — exhausted before the next rung),
// each target rung is itself. The first rung sets the lead agent. A bad preset name errors.
func (a *app) resolveWorkAgent(rungs []string) (agent string, p *preset.Preset, targets []agents.Target, err error) {
	rs, err := loopcfg.Rungs(rungs)
	if err != nil {
		return "", nil, nil, err
	}
	for _, r := range rs {
		if r.Preset != "" {
			repo, err := box.ResolveRepo(a.cfg.RepoOverride)
			if err != nil {
				return "", nil, nil, err
			}
			pr, perr := a.readRunPreset(repo, loopCommand, r.Preset)
			if perr != nil {
				// The name comes from .agent/loop.yaml, not the command line, so the refusal says so.
				cause := perr.Error()
				var usage *ui.UsageError
				if errors.As(perr, &usage) {
					cause = strings.TrimSpace(usage.Headline + "\n" + usage.Cause)
				}
				return "", nil, nil, ui.CommandFailed(fmt.Sprintf("Could not use preset %q from .agent/loop.yaml's work.agent", r.Preset),
					cause, [2]string{"Help:", "coop help loop"})
			}
			if agent == "" {
				agent = pr.Lead().Provider
			}
			if p == nil {
				if err := box.CheckHelperAccount(a.cfg, repo, "loop work", pr); err != nil {
					return "", nil, nil, err
				}
				p = pr // apply the first preset rung's roles for the run
			}
			targets = append(targets, pr.LeadTargets...)
			continue
		}
		if agent == "" {
			agent = r.Target.Provider
		}
		targets = append(targets, *r.Target)
	}
	if pins := box.ProjectAccounts(a.cfg, "loop work", targets); len(pins) > 0 {
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return "", nil, nil, err
		}
		approved, err := box.ApprovedProjectLadder(a.cfg, repo, "loop work", targets)
		if err != nil {
			return "", nil, nil, projectLadderRefusal(a.cfg, targets, err)
		}
		targets = approved
		agent = targets[0].Provider
		if p != nil {
			// Keep the first preset's roles, but seed from the checked lead.
			p.LeadTargets = targets
		}
	}
	return agent, p, targets, nil
}
