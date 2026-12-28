package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork is a throwaway local clone of your repo handed to an agent: its origin
// is a local path (so the agent has nowhere to push). Required service files are copied
// separately. The lifecycle mirrors a contractor's PR — open, review, merge, close.
//
//	coop fork perf codex   open (or resume) a fork; codex works in it
//	coop fork ls           the forks of this repo
//	coop fork review perf  fetch the fork's branch + show the diff
//	coop fork merge perf   merge it back into your working tree
//	coop fork rm perf      discard the fork
//
// Forks live in a sibling directory <repo>-forks/, one subdirectory per fork — that layout, its
// names, and its lifecycle state file are internal/forkspace's contract; this file is the commands.

// forkHelp prints the fork family page (shown for a bare `coop fork` and for
// `coop fork [<name>] -h|--help`). name is the fork the reader asked about, "" for the family page.
func forkHelp(name string) (int, error) {
	printHelpPage(forkHelpText(name))
	return 0, nil
}

// forkHelpText is the fork family page. Asked about ONE fork (`coop fork myfork --help`), its usage
// line and START WORK examples name that fork, so the reader can copy the line they need — help
// never launches it. The command index below stays generic: those rows are other forks' commands.
// name == "" is the reference form the manual and `coop help fork` print, with the approved
// placeholder fork.
func forkHelpText(name string) string {
	slot, example := "<name>", "myfork"
	if name != "" {
		slot, example = name, name
	}
	start := [][2]string{
		{"coop fork " + example + " claude", "create a fork and start Claude"},
		{"coop fork " + example, "continue an existing fork's session"},
		{"coop fork " + example + " frontier", "use a preset"},
		{"coop fork " + example + " claude -d", "work through tasks in the background"},
	}
	var b strings.Builder
	fmt.Fprintf(&b, `coop fork: let an agent work in a separate copy of your project

Usage: coop fork %s [<target|preset>] [<options>]
       coop fork <command> [<args>...]

START WORK
`, slot)
	b.WriteString(helpRowsAt(start, 33))
	b.WriteString(`
REVIEW AND MERGE
  ls             show forks and their progress
  review <name>  review a fork's changes
  rework <name>  send your feedback to its agent and start it
  merge <name>   merge its commits into your current branch
  merge --all    merge eligible forks one at a time

MANAGE
  logs [<name>]  show one fork's logs, or all forks
  stop <name>    stop a fork's background loop
  open <name>    open a fork in your editor
  path <name>    print its folder path
  rm <name>      delete a fork

SESSION OPTIONS
  --isolated      create independent Git storage and require reviewed
                  publication
  -c, --continue  continue the last session (default when reopening)
  --new           start a new conversation in the existing fork
  --fresh         delete the fork and its service data, then recreate it
  -f, --force     with --fresh, stop active work and discard unmerged changes
  -y, --yes       with --fresh, skip confirmation

  An isolated fork stays that way when reopened, looped or used over ACP.
  Existing forks are not converted, and isolation is off by default.
  Review it with coop fork review; --force cannot bypass its policy.

NETWORK OPTIONS
` + networkOptionRows + `

LOOP OPTIONS
  --loop                 work through the project's task queue
  --auto-merge           run selected tasks in a new fork and merge only
                         after review and project checks pass
  -d, --detach           run the loop in the background (implies --loop)
  -t, --tasks <path>     choose a task queue, even one outside the project;
                         repeat for more queues
` + peerOptionRow + `
  --stop-after-review    stop once a task passes review, ready to merge
  --task <id>            take only this project task; repeat for more

  Each fork receives one project task at a time. Its task is completed in the
  project queue when you merge the reviewed work. Stopping keeps it resumable.

EDITOR INTEGRATION
  coop fork <name> acp  use an existing fork from an ACP editor

Model and account syntax: coop help models
Command options:          coop help fork <command>`)
	return b.String()
}

// printForkHeader opens an interactive fork launch: what is happening to which fork, its exact
// folder, and — on re-entry — the facts that decide what the agent will see. A creation has
// nothing to say beyond the folder, so its rows are empty and the path stands alone.
func printForkHeader(action, name, ws string, rows []string) {
	ui.Note("%s: %s", action, name)
	if len(rows) == 0 {
		ui.Note("")
	}
	ui.Note("  %s", ws)
	for _, row := range rows {
		ui.Note("  %s", row)
	}
}

// forkctl binds the fork control plane to this run: the config, the runtime as detected so far
// (the zero value is the honest "not yet"), plus what forkHost lends it.
// One Control per command, so a verb that detects the runtime and a later step that tears a box
// down with it see the same one.
func (a *app) forkctl() *forkctl.Control {
	return forkctl.New(a.cfg, a.rt, a.forkHost())
}

// forkHost is what this process lends the fork control plane: runtime detection, loop cost
// telemetry, and the settle a filtered gate runs before its own box.
func (a *app) forkHost() forkctl.Host {
	return forkctl.Host{
		EnsureRuntime: func() (runtime.Runtime, error) {
			if err := a.ensureRuntime(); err != nil {
				return runtime.Runtime{}, err
			}
			return a.rt, nil
		},
		ForkCost: loop.WorkspaceCost,
		// The control plane's runtime is this app's (EnsureRuntime above), so a.rt is the one it passes.
		SettleFilteredRuns: func(runtime.Runtime) { noteSettledFilteredRuns(a.settleInterruptedFilteredRuns()) },
		EnsureBaseImage:    func(io.Writer) error { return a.ensureManagedBase() },
	}
}

// cmdFork is the `coop fork` family. Bare `coop fork` prints the family help; a
// reserved verb runs that subcommand; anything else opens (or resumes) a fork by name.
func (a *app) cmdFork(args []string) (int, error) {
	if len(args) == 0 {
		return forkHelp("")
	}
	fc := a.forkctl()
	switch args[0] {
	case "ls":
		return fc.ForkLs(args[1:])
	case "review":
		return fc.ForkReview(args[1:])
	case "merge":
		return fc.ForkMerge(args[1:])
	case "rm":
		return fc.ForkRm(args[1:])
	case "open":
		return fc.ForkOpenEditor(args[1:])
	case "path":
		return fc.ForkPath(args[1:])
	case "logs":
		return fc.ForkLogs(args[1:])
	case "stop":
		return fc.ForkStop(args[1:])
	case "rework":
		return a.forkRework(args[1:])
	default:
		// An option where the fork's name belongs is an unknown option, not an invalid name.
		if strings.HasPrefix(args[0], "-") {
			return 2, ui.UnknownOptionAmong(args[0], "coop fork", nil)
		}
		// `coop fork <name> acp [<target>]` — front the fork as an ACP agent (for Zed).
		if len(args) >= 2 && args[1] == "acp" {
			return a.forkACP(args[0], args[2:])
		}
		// A typo'd subcommand would otherwise become a NEW fork name and silently clone + branch +
		// launch an agent. Catch a near-miss of a real subcommand and suggest it instead of creating.
		if verb, ok := forkVerbTypo(a.cfg, args); ok {
			return 2, forkVerbTypoErr(args[0], verb)
		}
		return a.forkCreate(args)
	}
}

// acpForkRefusal is forkctl.ForkWorkspace's refusal for `coop fork <name> acp`: an editor session
// only uses a fork, so the block names the command that creates the fork, or that finishes removing
// it. It keeps exit 1, which an editor reports as a failed agent start.
func acpForkRefusal(refusal *ui.UsageError) error {
	refusal.ExitCode = 1
	return refusal
}

// forkVerbTypo reports the fork command a would-be fork name in args most likely mistypes, for the
// project cfg names. Outside a project there is no fork to create, so it says nothing.
func forkVerbTypo(cfg *config.Config, args []string) (string, bool) {
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return "", false
	}
	_, refusal := forkctl.ForkWorkspace(repo, args[0])
	// A partly removed fork is still the fork the name means: continuing it names its coop fork rm.
	exists := refusal == nil || forkspace.PartlyRemoved(repo, args[0])
	return forkVerbNearMiss(args, exists, preset.List(repo, cfg.GlobalPresetsDir()))
}

// forkVerbNearMiss reports the fork verb that a would-be fork name is a likely typo of, so cmdFork
// can refuse it (with a suggestion) instead of silently cloning a stray fork. It stays quiet when the
// name is already an existing fork, or when a target or one of presets follows it — that word is the
// deliberate signal that args[0] really is a new fork name (`coop fork lss claude` creates `lss` on
// purpose). Any other word is the mistyped command's own argument (`coop fork merg api`).
func forkVerbNearMiss(args []string, forkExists bool, presets []string) (string, bool) {
	if forkExists || (len(args) >= 2 && (isTargetHead(args[1]) || slices.Contains(presets, args[1]))) {
		return "", false
	}
	return nearestCommand(args[0], forkspace.VerbList())
}

// forkVerbTypoErr refuses a word near a fork command. It offers that command and, when the word could
// name a fork, how to make one. acp is the one command that follows a fork's name.
func forkVerbTypoErr(word, verb string) *ui.UsageError {
	suggestion := "coop fork " + verb
	if verb == "acp" {
		suggestion = "coop fork <name> acp"
	}
	refusal := ui.UnknownCommand("coop fork "+word, suggestion, "")
	if forkspace.ValidName(word) {
		refusal.Rows = append(refusal.Rows, [2]string{"To make a fork by that name:", "coop fork " + word + " claude"})
	}
	return refusal
}

// forkArgs is the parsed form of `coop fork <name> [<target|preset>] [flags]`.
type forkArgs struct {
	taskGeneration forkspace.Generation // desktop: “new” or the checkout a task was dropped on

	name       string
	agent      string
	agentSet   bool // an agent was given explicitly (vs defaulted / remembered from the fork)
	fresh      bool
	isolated   bool // persisted host-owned boundary; never inferred from workspace configuration
	force      bool // -f/--force: with --fresh, discard unmerged/dirty work when recreating
	yes        bool // -y/--yes: with --fresh, skip the destructive confirmation
	cont       bool // -c/--continue: force-resume the prior session (now the default on re-entry)
	newSession bool // --new: start a fresh agent session even when re-entering a fork
	loop       bool
	detach     bool
	autoMerge  bool
	tasks      []string // --tasks <path> (repeatable): the canonical queues to schedule, in order (default: COOP_TASKS's, else every project queue)
	credential string   // the fork's account, from the positional target's @account (else the ladder default)
	model      string   // the fork's model, from the positional target's :model (else the CLI/preset default)
	effort     string   // the fork's reasoning effort, from the positional target's /effort (else the agent default)
	peers      []string // --peer <target> (repeatable): the peers a loop iteration may ask read-only
	preset     string   // the orchestration preset this fork runs under (named in the who-runs positional)
	worker     bool     // internal: this process IS the detached loop worker (--_detached)
	// network is this fork run's --egress/--allow-domain/--egress-rules. A loop
	// admits once at its start; an interactive fork admits before its one box.
	network networkFlags
	// stopAfterReview (--stop-after-review) stops the loop once a task passes review, before it takes
	// another, so the reviewed work can be merged.
	stopAfterReview bool
	// only (--task, repeatable) is the project tasks the fork's loop may take, in order.
	only []string
}

const (
	forkCreateUsage  = "coop fork <name> [<target|preset>] [<options>]"
	forkTasksExample = "coop fork myfork claude --loop --tasks .agent/tasks"
)

func missingForkPeer() error {
	return ui.MissingRepeatableOptionValue("--peer", "coop fork",
		"coop fork <name> <target> --loop --peer <target> [--peer <target>...]", "coop fork myfork claude --loop --peer codex")
}

func parseForkCreate(args []string) (forkArgs, error) {
	fa := forkArgs{} // no implicit default — provider required (positional target or the preset lead)
	if len(args) == 0 || args[0] == "" {
		return fa, ui.MissingArgument("fork name", "coop fork", forkCreateUsage)
	}
	fa.name = args[0]
	rest := args[1:]
	// The egress flags share ONE parser with every other launch, so the fork
	// grammar below sees only its own arguments and cannot spell them differently.
	network, rest, err := extractNetworkFlags("coop fork", rest)
	if err != nil {
		return fa, err
	}
	fa.network = network
	for i := 0; i < len(rest); i++ {
		x := rest[i]
		switch {
		case !strings.HasPrefix(x, "-"):
			// The fork's who-runs positional: a TARGET (provider[:model][/effort][@account], its
			// model + single account fold into the one-off selection) OR a PRESET NAME (loaded by
			// forkCreate). A run picks ONE, so a second bare word errors.
			if fa.agentSet || fa.preset != "" {
				return fa, ui.UnexpectedArgument(x, "coop fork", forkCreateUsage)
			}
			if !isTargetHead(x) {
				fa.preset = x
				break
			}
			t, terr := agents.ParseTarget(x)
			if terr != nil {
				return fa, terr
			}
			acct, aerr := singleAccount(t, "coop fork")
			if aerr != nil {
				return fa, aerr
			}
			fa.agent, fa.agentSet, fa.model, fa.effort, fa.credential = t.Provider, true, t.Model, t.Effort, acct
		case x == "--fresh":
			fa.fresh = true
		case x == "--isolated":
			fa.isolated = true
		case x == "--force", x == "-f":
			fa.force = true
		case x == "--yes", x == "-y":
			fa.yes = true
		case x == "--continue", x == "-c":
			fa.cont = true
		case x == "--new":
			fa.newSession = true
		case x == "--auto-merge":
			fa.autoMerge, fa.loop = true, true
		case x == "--loop":
			fa.loop = true
		case x == "-d", x == "--detach":
			fa.detach = true
			fa.loop = true
		case x == "--stop-after-review":
			fa.stopAfterReview = true
		case x == "--task":
			if i+1 >= len(rest) || strings.HasPrefix(rest[i+1], "-") {
				return fa, ui.MissingOptionValue("--task", "coop fork", "coop fork myfork claude -d --task 2026-12-01-fix-login")
			}
			i++
			fa.only = append(fa.only, rest[i])
		case x == "--tasks", x == "-t":
			if i+1 >= len(rest) || strings.HasPrefix(rest[i+1], "-") {
				return fa, ui.MissingOptionValue("--tasks", "coop fork", forkTasksExample)
			}
			i++
			fa.tasks = append(fa.tasks, rest[i])
		case strings.HasPrefix(x, "--tasks="):
			v := strings.TrimPrefix(x, "--tasks=")
			if v == "" {
				return fa, ui.MissingOptionValue("--tasks", "coop fork", forkTasksExample)
			}
			fa.tasks = append(fa.tasks, v)
		case x == "--peer":
			if i+1 >= len(rest) || strings.HasPrefix(rest[i+1], "-") {
				return fa, missingForkPeer()
			}
			i++
			fa.peers = append(fa.peers, rest[i])
		case strings.HasPrefix(x, "--peer="):
			if v := strings.TrimPrefix(x, "--peer="); v == "" {
				return fa, missingForkPeer()
			} else {
				fa.peers = append(fa.peers, v)
			}
		case strings.HasPrefix(x, "--_task-generation="):
			g := forkspace.Generation(strings.TrimPrefix(x, "--_task-generation="))
			if g != "new" && !forkspace.ValidGeneration(g) || fa.taskGeneration != "" {
				return fa, errors.New("invalid fork generation")
			}
			fa.taskGeneration = g
		case x == "--_detached": // hidden: the re-exec target of a detached loop (forkctl.DetachForkLoop)
			fa.worker = true
			fa.loop = true
		default:
			return fa, ui.UnknownOption(x, "coop fork", "")
		}
	}
	if !forkspace.ValidName(fa.name) {
		return fa, forkctl.InvalidForkName(fa.name, "coop fork")
	}
	if fa.taskGeneration != "" && (!fa.detach || len(fa.only) == 0 || fa.fresh || (fa.taskGeneration == "new") != (fa.agentSet || fa.preset != "")) {
		return fa, errors.New("a fork plan requires selected tasks and a target only for a new fork")
	}
	if fa.autoMerge && (len(fa.only) == 0 || (!fa.agentSet && fa.preset == "") ||
		fa.detach || fa.worker || fa.fresh || fa.force || fa.isolated || fa.stopAfterReview || fa.newSession || fa.cont ||
		network.Mode != nil || len(network.Domains) != 0 || network.RulesFile != "") {
		return fa, ui.CommandFailed("Automatic merge needs a new foreground fork and selected tasks", "Name a target or preset and use --task for each task. Keep the project's approved network settings.")
	}
	if !fa.loop && len(fa.tasks) > 0 {
		return fa, ui.OptionNeedsAnother("--tasks", "--loop", "coop fork")
	}
	if !fa.loop && fa.stopAfterReview {
		return fa, ui.OptionNeedsAnother("--stop-after-review", "--loop", "coop fork")
	}
	if !fa.loop && len(fa.only) > 0 {
		return fa, ui.OptionNeedsAnother("--task", "--loop", "coop fork")
	}
	if fa.cont && fa.newSession {
		return fa, ui.ConflictingOptions("--continue", "--new", "coop fork")
	}
	if fa.yes && !fa.fresh {
		return fa, ui.OptionNeedsAnother("--yes", "--fresh", "coop fork")
	}
	if fa.worker && (fa.fresh || fa.force || fa.yes || fa.detach || fa.cont || fa.newSession) {
		return fa, ui.CommandFailed("Cannot start the detached fork worker", "It received an option only the parent command takes. co:op starts this worker itself, so this is a bug in co:op.")
	}
	if fa.worker && !fa.agentSet && fa.preset == "" {
		return fa, ui.CommandFailed("Cannot start the detached fork worker", "It did not receive the parent's target or preset. co:op starts this worker itself, so this is a bug in co:op.")
	}
	// --continue/--new choose the interactive session; a loop starts its own sessions.
	if fa.loop && !fa.worker && (fa.cont || fa.newSession) {
		session, loop := "--continue", "--loop"
		if fa.newSession {
			session = "--new"
		}
		if fa.detach {
			loop = "--detach"
		}
		return fa, ui.ConflictingOptions(session, loop, "coop fork")
	}
	// --peer names loop peers; an interactive fork has no ad-hoc peer set (name them on a loop).
	if len(fa.peers) > 0 && !fa.loop {
		return fa, ui.OptionNeedsAnother("--peer", "--loop", "coop fork")
	}
	// A peer typed wrong is refused here, before the fork is created or any account is checked.
	// Whether each peer can sign in depends on the fork's agent and rotation: forkCreate checks it
	// once those are known, still before the fork is created.
	if _, err := resolvePeerTargets("coop fork "+fa.name, fa.peers, agents.Names()); err != nil {
		return fa, err
	}
	return fa, nil
}

// forkCreate opens a new fork (clone + branch) or resumes an existing one, then
// runs the chosen agent in it. The agent's exit status doesn't fail the handoff.
func (a *app) forkCreate(args []string) (code int, err error) {
	fc := a.forkctl()
	fa, err := parseForkCreate(args)
	if err != nil {
		return refusalExit(err), err
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	var forkIdentity forkspace.Identity
	if fa.worker {
		// The first act: the record the parent wrote under the lifecycle lock must name this process.
		// A child whose parent died before writing it, or whose start was stopped, exits here.
		worker, confirmErr := forkspace.ConfirmWorker(repo, fa.name)
		if confirmErr != nil {
			return 1, fmt.Errorf("fork %s detached worker will not start: %w", fa.name, confirmErr)
		}
		defer forkspace.ClearPidIfMine(repo, fa.name, worker.Generation)
		current, ok, readErr := forkspace.ReadGeneration(repo, fa.name)
		if readErr != nil || !ok || current.Name != fa.name || current.Generation != worker.Generation {
			return 1, fmt.Errorf("fork %s detached worker generation no longer matches host authority", fa.name)
		}
		if err := forkspace.ValidateGenerationWorkspace(repo, current); err != nil {
			return 1, fmt.Errorf("fork %s detached worker generation is stale: %w", fa.name, err)
		}
		forkIdentity = current
		_ = forkctl.ClearForkLoopError(forkspace.Workspace(repo, fa.name))
		defer func() { forkctl.NoteForkLoopExit(repo, forkIdentity, code, err) }()
	} else if err := box.CheckCoopFolders(a.cfg, repo); err != nil {
		// A fork's box mounts its own clone, but its work lands in this project, so a project that holds
		// Coop's own folders gets no fork. Before the preset and account checks, which would only lead
		// here. A detached worker confirms itself first, and resolveLaunchImage checks it after that.
		return -1, err
	}
	// The fork's preset (named in the positional who slot): load + fail fast (pure local reads),
	// then default the fork's agent, credentials, and model from the preset's lead — a positional
	// target instead pins them, and the lead's model/credentials only apply when the fork runs the lead.
	if fa.preset != "" {
		p, err := a.loadRunPreset("coop fork", fa.preset)
		if err != nil {
			return refusalExit(err), err
		}
		if !fa.agentSet {
			fa.agent, fa.agentSet = p.Lead().Provider, true // the preset's lead wins over the remembered agent
		}
		// The preset's models ladder drives the fork's rotation (built in runForkLoop from
		// a.preset); credentials/model aren't merged into fa here.
		a.applyPreset(p, fa.agent)
	}
	// Validate a pinned @account before any image/clone work, so a typo'd account fails
	// fast and never leaves a stray fork behind (forkspace.Setup would otherwise clone first, then
	// fail).
	if fa.credential != "" {
		if err := a.requireProfile(fa.agent, fa.credential); err != nil {
			return refusalExit(err), err
		}
	}
	if !fa.worker {
		if err := forkctl.CheckWorkerStateFormat(repo, fa.name); err != nil {
			return 1, err
		}
	}
	ws := forkspace.Workspace(repo, fa.name)
	// A bare name continues a fork. With no fork by that name there is nothing to continue, so say
	// that and how to create one, or how to finish removing it, rather than asking for a target as if
	// the fork were there.
	if !fa.agentSet && fa.preset == "" {
		if _, refusal := forkctl.ForkWorkspace(repo, fa.name); refusal != nil {
			return 2, refusal
		}
	}
	fa.isolated, err = forkBoundaryMode(repo, fa.name, fa.isolated, fa.fresh)
	if err != nil {
		return 1, err
	}
	existed := !forkspace.WorkspaceGone(repo, fa.name)
	// Read the fork's saved target before --fresh destroys it, and reject a brand-new provider-less
	// fork before clone/image work. An explicit target or preset already set agentSet and always wins.
	// A saved target that cannot run is refused here, before anything is stopped or recreated.
	rememberedAgent := false
	if !fa.agentSet {
		// A fork made from a preset reopens with that preset, as if it were typed: the saved target
		// holds only its lead's provider, which would run with no roles, ladder, model or account.
		if saved := forkctl.ReadForkPreset(ws); saved != "" {
			p, err := a.loadRunPreset("coop fork", saved)
			if err != nil {
				refusal := savedForkErr(fa.name, "preset", saved, err)
				return refusalExit(refusal), refusal
			}
			fa.preset, fa.agent = saved, p.Lead().Provider
			a.applyPreset(p, fa.agent)
			rememberedAgent = existed && !fa.worker
		} else if saved := forkctl.ReadForkTarget(ws); saved != "" {
			if err := a.useSavedForkTarget(&fa, saved); err != nil {
				return refusalExit(err), err
			}
			rememberedAgent = existed && !fa.worker
		}
	}
	// --loop with no --tasks takes the queues COOP_TASKS names, as coop loop does: inside the project,
	// relative to its root, in order. They become this loop's --tasks, so a detached worker gets them
	// and the Continue lines repeat them. A queue that does not exist yet holds no task, as coop loop
	// reads it.
	if fa.loop && len(fa.tasks) == 0 && len(a.cfg.TasksFiles) > 0 {
		rels, err := tasks.TaskQueues(a.cfg, repo, nil)
		if err != nil {
			return 2, err
		}
		for _, rel := range rels {
			if queue := filepath.Join(repo, rel); pathExists(queue) {
				fa.tasks = append(fa.tasks, queue)
			}
		}
		if len(fa.tasks) == 0 {
			return -1, fmt.Errorf("no task queue found (%s) — run 'coop init' or pass --tasks", strings.Join(rels, ", "))
		}
	}
	// Without either, --loop is the monorepo-aware default: runForkLoop schedules every
	// project.TaskDirs queue (just .agent/tasks in a single repo). Leaving fa.tasks empty is the
	// signal for that; each explicit --tasks is a canonical queue, resolved+validated just below
	// and taken in the order given, as coop loop takes them. Fail fast HERE if the repo has no queue
	// at all — before any clone — so a queue-less repo can't leave a stray fork behind and its
	// worker error in a log.
	if fa.loop && len(fa.tasks) == 0 {
		dirs, err := project.TaskDirs(repo)
		if err != nil {
			return -1, err
		}
		if !slices.ContainsFunc(dirs, func(rel string) bool { return pathExists(filepath.Join(repo, rel)) }) {
			return -1, fmt.Errorf("no task queue found (%s) — run 'coop init' or pass --tasks", strings.Join(dirs, ", "))
		}
	}
	for i, queue := range fa.tasks { // resolve to absolute paths now, so a detached worker still finds them
		abs, err := filepath.Abs(queue)
		if err != nil {
			return -1, err
		}
		if !pathExists(abs) {
			return 2, ui.InvalidOptionValue(queue, "--tasks", "coop fork", "No such folder.", forkTasksExample)
		}
		fa.tasks[i] = abs
	}
	var landing *forkctl.AutoMerge
	if fa.autoMerge {
		if existed || fa.isolated {
			return 1, errors.New("automatic merge requires a new, ordinary fork")
		}
		queues, err := forkCanonicalQueues(repo, fa.tasks)
		if err != nil {
			return 1, err
		}
		if setup, err := a.uncommittedSetupFiles(repo); err != nil || len(setup.paths) > 0 {
			return 1, errors.Join(errors.New("review and commit project setup before automatic forks"), err)
		}
		allowed, err := forkCanonicalQueues(repo, nil)
		if err != nil {
			return 1, err
		}
		for _, root := range queues {
			if !slices.Contains(allowed, root) {
				return 1, errors.New("automatic forks use only this project's queues")
			}
		}
		fa.tasks = queues
		if code, err := resolveOnlyTasks(repo, queues, fa.only); err != nil {
			return code, err
		}
		landing, err = forkctl.New(a.cfg.Clone(), a.rt, a.forkHost()).PlanAutoMerge(repo, queues, fa.only)
		if err != nil {
			return 1, err
		}
	}
	// Check the loop's own login, and each peer's, before --fresh stops or recreates anything and
	// before any image or clone work, so an agent that cannot run never costs a fork: the check needs
	// only the fork's agent and its rotation, both known by now (a fork with no agent is refused
	// below). A detached start checks here, in the parent, so the refusal is printed where it was
	// typed; it forwards the raw values, and its worker checks them again.
	var peers []agents.Target
	if fa.loop && fa.agent != "" {
		ladder, err := oneOffLadder(fa.model, fa.credential, fa.effort)
		if err != nil {
			return 2, err
		}
		if ladder == nil && a.preset != nil && fa.agent == a.preset.Lead().Provider {
			ladder = a.preset.LeadTargets
		}
		// No account to run fails the job, exit 1 as runForkLoop's own rotation does; refusalExit
		// keeps 2 only for a malformed peer.
		rot, err := a.buildRotation(fa.agent, ladder)
		if err != nil {
			return -1, err
		}
		if len(fa.peers) > 0 {
			if peers, err = a.resolvePeersForLeads("coop fork "+fa.name, fa.peers, rot.Targets()); err != nil {
				return refusalExit(err), err
			}
		}
	}
	// A loop in a shallow clone can complete no task, so refuse it here: before --fresh destroys
	// anything, a fork is made, a task is taken or a start is reported.
	if fa.loop {
		if err := refuseShallowForkLoop(repo, ws, fa.name, existed && !fa.fresh); err != nil {
			return 1, err
		}
	}
	// An interactive fork opens the agent's session, which needs a terminal (see
	// refuseSessionWithoutTerminal). Refuse before --fresh destroys anything or a box starts.
	if !fa.loop && fa.agent != "" && !sessionInputIsTerminal() {
		who := forkTarget(fa.agent, fa.model, fa.effort, fa.credential).String()
		if fa.preset != "" {
			who = fa.preset
		}
		name := fa.agent
		if ag, ok := agents.Get(fa.agent); ok {
			name = ag.DisplayName()
		}
		return 2, sessionNeedsTerminal("coop fork "+fa.name, name,
			[2]string{"Work its tasks in the background:", "coop fork " + shellWord(fa.name) + " " + shellWord(who) + " -d"},
			[2]string{"Help:", "coop help fork"})
	}
	// A filtered box cannot start without a sign-in, so an interactive fork must not be created just to
	// fail. An open one can still sign in from inside, so that stays the warning it was.
	if !fa.loop && !fa.fresh && fa.agent != "" && !existed && a.forkRunsFiltered(repo, fa.network.admission().InvocationMode) {
		ladder, err := oneOffLadder(fa.model, fa.credential, fa.effort)
		if err != nil {
			return 2, err
		}
		if ladder == nil && a.preset != nil && fa.agent == a.preset.Lead().Provider {
			ladder = a.preset.LeadTargets
		}
		if _, err := a.buildRotation(fa.agent, ladder); err != nil {
			return -1, err
		}
	}
	// --fresh recreates an existing fork by destroying it first — run the same guard `fork rm` uses so
	// it can't silently discard an agent's unmerged/uncommitted work (--fresh --force overrides). Do it
	// BEFORE resolveLaunchImage (like parseForkCreate's flag checks): fail fast, never spin up an image to refuse.
	var originalHandle *os.File
	var originalWS os.FileInfo
	var originalGeneration forkspace.Identity
	var hadGeneration bool
	var generationErr error
	var originalUnmerged, originalDirty bool
	var originalTaskState tasks.ForkTaskStateSummary
	defer func() {
		if originalHandle != nil {
			_ = originalHandle.Close()
		}
	}()
	if fa.fresh {
		if existed {
			handle, info, openErr := forkspace.Pin(ws)
			if openErr != nil {
				return -1, fmt.Errorf("open fork %s before recreation: %w", fa.name, openErr)
			}
			originalHandle = handle
			originalWS = info
		}
		needsStop := forkspace.NeedsStop(repo, fa.name)
		if needsStop && !fa.force {
			return 1, fmt.Errorf("--fresh: fork %q is running or awaiting cleanup — stop it first: coop fork stop %s (or add --force to stop it automatically)", fa.name, fa.name)
		}
		if existed {
			originalGeneration, hadGeneration, generationErr = forkspace.ReadGeneration(repo, fa.name)
			if generationErr != nil {
				return 1, fmt.Errorf("--fresh: read fork %q generation: %w", fa.name, generationErr)
			}
			originalUnmerged, originalDirty = forkctl.ForkUnmerged(repo, ws), forkctl.ForkWorktreeClean(ws) != nil
			if err := forkctl.ForkRmSafe(originalUnmerged, originalDirty, fa.force); err != nil {
				return 1, fmt.Errorf("--fresh: %w (add --force to recreate anyway)", err)
			}
			if !fa.isolated {
				if err := forkctl.RefuseOwnReviewBranch(repo, fa.name, ws); err != nil {
					return 1, err
				}
			}
			if hadGeneration {
				originalTaskState, err = tasks.ReadForkTaskStateSummary(repo, originalGeneration)
				if err != nil {
					return 1, err
				}
				if originalTaskState.Active() && !fa.force {
					return 1, fmt.Errorf("--fresh: fork %q owns canonical task assignments, a reviewed candidate, proposals, or cleanup state — merge it, or add --force to resolve them before recreation", fa.name)
				}
			}
			preview := forkctl.ForkDestroyDescription(needsStop, originalDirty, originalUnmerged, originalTaskState)
			preview.Will = append(preview.Will, "Create a new fork from your current project branch.")
			forkctl.PrintForkDestroyPreview("Recreate fork: "+fa.name, ws, preview)
			// The gate's own prompt reads os.Stdin, which no test can answer, so at a terminal the
			// answer is read through askTerminal, as coop down reads its question; without one the
			// gate refuses unless --yes was given.
			var asks []func(string) bool
			if ask, atTerminal := askTerminal(); atTerminal {
				asks = append(asks, func(prompt string) bool {
					answer, _ := askOneOK(ask, prompt+" [y/N] ")
					return ui.ConfirmationResponse(answer, false)
				})
			}
			if err := ui.DestroyGate("Recreate this fork", fa.yes, asks...); err != nil {
				return ui.DeclineExit(err), forkctl.ForkCancelled(err, "coop fork", "The fork was kept.")
			}
			// An answered question is a section of its own; --yes asked nothing.
			if !fa.yes {
				ui.Note("")
			}
		}
		if needsStop {
			if code, err := fc.StopBeforeDestroy(fa.name); err != nil {
				return code, err
			}
			ui.Note("") // the stop's own lines are a section of their own too
		}
	}
	// Keep established queue and destructive-work refusals first, but still reject a brand-new
	// provider-less fork before image or clone work. Provider memory was read above so --fresh can
	// retain its target after the workspace is destroyed.
	if fa.agent == "" {
		return 2, noProviderErr("fork <name>")
	}
	_, img, err := a.resolveLaunchImage()
	if err != nil {
		return -1, err
	}
	// Starting a fork is one of the points that already reaps, so reap this repo's boxes whose coop
	// died holding them. The detached worker skips it: the start that launched it just swept this
	// repo, and the worker's own loop start sweeps the fork's workspace.
	if !fa.worker {
		a.sweepOrphanBoxes(repo)
	}
	workspaceBound := false
	if fa.fresh {
		unlock, err := forkspace.LockState(repo, fa.name)
		if err != nil {
			return -1, fmt.Errorf("lock fork %s state: %w", fa.name, err)
		}
		if forkspace.WorkspaceGone(repo, fa.name) {
			if _, recoverErr := forkctl.RecoverOrphanedGenerationLocked(repo, fa.name, fa.force); recoverErr != nil {
				unlock()
				return 1, fmt.Errorf("--fresh: recover missing fork %q before recreation: %w", fa.name, recoverErr)
			}
		}
		existsNow := !forkspace.WorkspaceGone(repo, fa.name)
		if existsNow != existed {
			unlock()
			return 1, fmt.Errorf("--fresh: fork %q changed while awaiting recreation", fa.name)
		}
		if existed {
			if !forkspace.SamePinned(ws, originalWS) {
				unlock()
				return 1, fmt.Errorf("--fresh: fork %q was replaced while awaiting recreation", fa.name)
			}
		}
		if forkspace.NeedsStop(repo, fa.name) {
			unlock()
			return 1, fmt.Errorf("--fresh: fork %q started or entered cleanup while awaiting recreation — stop it first: coop fork stop %s", fa.name, fa.name)
		}
		if existed {
			currentUnmerged, currentDirty := forkctl.ForkUnmerged(repo, ws), forkctl.ForkWorktreeClean(ws) != nil
			if currentUnmerged != originalUnmerged || currentDirty != originalDirty {
				unlock()
				return 1, fmt.Errorf("--fresh: fork %q Git work changed while awaiting recreation — retry to review the new impact", fa.name)
			}
			if err := forkctl.ForkRmSafe(currentUnmerged, currentDirty, fa.force); err != nil {
				unlock()
				return 1, fmt.Errorf("--fresh: fork %q changed while awaiting recreation: %w", fa.name, err)
			}
			currentGeneration, hasCurrentGeneration, err := forkspace.ReadGeneration(repo, fa.name)
			if err != nil {
				unlock()
				return 1, err
			}
			if hasCurrentGeneration != hadGeneration || hasCurrentGeneration && currentGeneration != originalGeneration {
				unlock()
				return 1, fmt.Errorf("--fresh: fork %q generation changed while awaiting recreation", fa.name)
			}
			if hasCurrentGeneration {
				if pending, err := forkctl.ForkHasPendingLand(repo, currentGeneration); err != nil {
					unlock()
					return 1, err
				} else if pending {
					unlock()
					return 1, fmt.Errorf("--fresh: fork %q has an interrupted land — rerun merge before recreation", fa.name)
				}
				if err := forkspace.RequireNoForkExecutionsLocked(repo, currentGeneration); err != nil {
					unlock()
					return 1, fmt.Errorf("--fresh: fork %q has sandbox activity: %w", fa.name, err)
				}
				if err := forkspace.RequireNoWorkspaceReservationLocked(repo, currentGeneration); err != nil {
					unlock()
					return 1, fmt.Errorf("--fresh: %w", err)
				}
				currentTaskState, err := tasks.ReadForkTaskStateSummary(repo, currentGeneration)
				if err != nil {
					unlock()
					return 1, err
				}
				if currentTaskState.Fingerprint != originalTaskState.Fingerprint {
					unlock()
					return 1, fmt.Errorf("--fresh: fork %q task authority changed while awaiting confirmation — retry to review the new recreation impact", fa.name)
				}
				if currentTaskState.Active() {
					if !fa.force {
						unlock()
						return 1, fmt.Errorf("--fresh: fork %q acquired canonical task work while awaiting recreation", fa.name)
					}
					if err := tasks.DiscardForkTaskStateLocked(repo, currentGeneration); err != nil {
						unlock()
						return 1, err
					}
				}
			}
			if err := forkctl.DestroyFork(a.rt, repo, fa.name, originalWS, fa.force, box.ConfigExposureRoots(a.cfg)...); err != nil {
				unlock()
				return 1, err
			}
			if hasCurrentGeneration {
				if err := forkspace.RemoveGenerationIfMatchesLocked(repo, currentGeneration); err != nil {
					unlock()
					return -1, fmt.Errorf("remove fork %s generation after recreation teardown: %w", fa.name, err)
				}
			}
		}
		printForkHeader("Creating fork", fa.name, ws, nil)
		// A new fork starts with no log and no check run: a loop's restarts keep their output, so what
		// a fork of the same name left behind would read as this fork's.
		_ = forkspace.RemoveLog(repo, fa.name)
		_ = forkspace.RemoveCheckRun(repo, fa.name)
		if err := setupForkBoundary(a.cfg, repo, fa.name, fa.isolated); err != nil {
			unlock()
			return -1, err
		}
		if err := box.CopyForkServiceFiles(repo, ws); err != nil {
			cleanupErr := os.RemoveAll(ws)
			unlock()
			return -1, errors.Join(err, cleanupErr)
		}
		forkIdentity, err = bindForkBoundary(repo, fa.name, fa.isolated)
		if err != nil {
			unlock()
			return 1, fmt.Errorf("bind fork %s generation: %w", fa.name, err)
		}
		workspaceBound = true
		unlock()
		if originalHandle != nil {
			_ = originalHandle.Close()
			originalHandle = nil
		}
	}
	if !fa.worker && !workspaceBound {
		unlock, err := forkspace.LockState(repo, fa.name)
		if err != nil {
			return -1, fmt.Errorf("lock fork %s generation: %w", fa.name, err)
		}
		if fa.autoMerge || fa.taskGeneration == "new" {
			if err := checkUnusedForkName(repo, fa.name); err != nil {
				unlock()
				return 1, err
			}
		}
		if fa.taskGeneration != "" && fa.taskGeneration != "new" {
			if err := checkTaskGeneration(repo, forkspace.Identity{Name: fa.name, Generation: fa.taskGeneration}); err != nil {
				unlock()
				return 1, err
			}
		} else if forkspace.WorkspaceGone(repo, fa.name) {
			if _, recoverErr := forkctl.RecoverOrphanedGenerationLocked(repo, fa.name, fa.force); recoverErr != nil {
				unlock()
				return 1, fmt.Errorf("recover missing fork %q before creation: %w", fa.name, recoverErr)
			}
			printForkHeader("Creating fork", fa.name, ws, nil)
			_ = forkspace.RemoveLog(repo, fa.name) // as above: a new fork has no log or check run yet
			_ = forkspace.RemoveCheckRun(repo, fa.name)
			if err := setupForkBoundary(a.cfg, repo, fa.name, fa.isolated); err != nil {
				unlock()
				return -1, err
			}
			if err := box.CopyForkServiceFiles(repo, ws); err != nil {
				cleanupErr := os.RemoveAll(ws)
				unlock()
				return -1, errors.Join(err, cleanupErr)
			}
		}
		forkIdentity, err = bindForkBoundary(repo, fa.name, fa.isolated)
		if err == nil {
			err = forkspace.RequireNoWorkspaceReservationLocked(repo, forkIdentity)
		}
		unlock()
		if err != nil {
			return 1, fmt.Errorf("bind fork %s for an ordinary launch: %w", fa.name, err)
		}
	}
	if err := forkctl.SaveForkAgent(ws, fa.agent); err != nil {
		return -1, fmt.Errorf("save fork provider before launch: %w — fix ownership or permissions of %s and retry", err, filepath.Join(ws, ".coop"))
	}
	// A launch that names the fork's target saves it, whole: that is how a switch takes. A resume that
	// named none runs the saved one and leaves it as it is, so no resume can swap the model or account
	// for a default. --fresh made a new folder with no note, so it saves the one it carried over.
	if fa.agentSet || fa.fresh {
		if err := forkctl.SaveForkTarget(ws, forkTarget(fa.agent, fa.model, fa.effort, fa.credential).String()); err != nil {
			return -1, fmt.Errorf("save fork target before launch: %w — fix ownership or permissions of %s and retry", err, filepath.Join(ws, ".coop"))
		}
		// The preset beside it, or none: naming a plain target switches the fork off its preset.
		saveErr := forkctl.ClearForkPreset(ws)
		if fa.preset != "" {
			saveErr = forkctl.SaveForkPreset(ws, fa.preset)
		}
		if saveErr != nil {
			return -1, fmt.Errorf("save fork preset before launch: %w — fix ownership or permissions of %s and retry", saveErr, filepath.Join(ws, ".coop"))
		}
	}
	if fa.loop {
		// A loop reports its own state and keeps its own log, so a note that an earlier interactive
		// start failed would only go stale. Like the note itself, its removal is best effort.
		_ = forkctl.ClearForkStartError(ws)
		// A fork whose work landed takes no task: say so here, in the terminal, not by a worker that ends
		// at once after "Started" and a foreground loop that ends with next steps for work never done.
		if err := refuseClosedFork(repo, forkIdentity, args); err != nil {
			return 1, err
		}
		if err := forkctl.RefuseDivergedFork(repo, forkIdentity); err != nil {
			return 1, err
		}
		if len(fa.only) > 0 {
			queues, err := forkCanonicalQueues(repo, fa.tasks)
			if err != nil {
				return 2, err
			}
			open, skipped, err := dropDoneTasks(repo, queues, fa.only)
			if err != nil {
				return 1, err
			}
			if (fa.autoMerge || fa.taskGeneration != "") && len(skipped) > 0 {
				return 1, errors.New("selected tasks changed before the fork started")
			}
			for _, id := range skipped {
				ui.Note("Task %s is done; skipped.", ui.SafeInline(id))
			}
			if len(open) == 0 {
				ui.OK("Every task given to --task is done")
				return 0, nil
			}
			fa.only = open
		}
		switch {
		case fa.worker:
			return a.runForkLoop(repo, ws, forkIdentity, fa.agent, fa.tasks, fa.credential, fa.model, fa.effort, peers, fa.network, fa.stopAfterReview, fa.only, true, nil)
		case fa.detach:
			// The worker checks --task again; checking here too refuses a wrong ID in the terminal.
			if len(fa.only) > 0 {
				queues, err := forkCanonicalQueues(repo, fa.tasks)
				if err != nil {
					return 2, err
				}
				if code, err := resolveOnlyTasks(repo, queues, fa.only); err != nil {
					return code, err
				}
			}
			if err := a.preflightForkLoop(box.RunSpec{
				Repo: ws, Image: img, Agent: fa.agent, Preset: a.preset, Peers: peers,
				Homes: a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache, NetworkAdmission: true,
			}, fa.network); err != nil {
				forkctl.NoteForkLoopExit(repo, forkIdentity, 1, err)
				return 1, err
			}
			// The worker admits at its own loop start, exactly like a foreground
			// loop, so it needs the flags themselves — not a capture the parent
			// took and could not hand across a process boundary.
			flags, argErr := fa.network.args()
			if argErr != nil {
				return 2, argErr
			}
			if fa.stopAfterReview {
				flags = append([]string{"--stop-after-review"}, flags...)
			}
			for i := len(fa.only) - 1; i >= 0; i-- {
				flags = append([]string{"--task", fa.only[i]}, flags...)
			}
			// coop fork stop repeats this when it stops the worker, which nothing else could tell it.
			continueCmd, argErr := a.forkLoopContinue(fa.name, fa.agent, fa.model, fa.effort, fa.credential, fa.tasks, peers, fa.stopAfterReview, fa.only, true, fa.network)
			if argErr != nil {
				return 2, argErr
			}
			return fc.DetachForkLoop(repo, fa.name, fa.agent, fa.tasks, fa.credential, fa.model, fa.effort, fa.preset, fa.peers, flags, continueCmd, forkIdentity)
		default:
			return a.foregroundForkLoop(repo, ws, forkIdentity, fa, peers, landing)
		}
	}
	// Until an agent runs in a fork, a start that stops short (an account that cannot be used, an image
	// to build, network rules to approve) leaves a fork that never ran: coop fork ls says so, with the
	// reason, instead of listing it as idle. This launch is such a first start when it made the fork,
	// or when an earlier one failed the same way.
	firstStart := !existed || fa.fresh || forkctl.ReadForkStartError(ws) != ""
	agentRan := false
	defer func() { forkctl.NoteForkStart(ws, firstStart, agentRan, err) }()
	// Pin this interactive session's account/model/effort from the positional target, below any
	// preset the fork carries.
	if err := a.applyOneOff(fa.agent, fa.model, fa.credential, fa.effort); err != nil {
		return refusalExit(err), err
	}
	// Codex mints its own IDs. Preserve an existing exact hint; otherwise snapshot IDs so the
	// completed fresh run can claim only one uniquely new native session.
	var discoverer agents.SessionDiscoverer
	var sessionsBefore []string
	captureNewSession := false
	if ag, ok := agents.Get(fa.agent); ok && !ag.PresetSessionID() {
		discoverer, _ = ag.(agents.SessionDiscoverer)
		if discoverer != nil {
			account := a.cfg.ActiveProfile(fa.agent)
			sessionCWD := box.Workdir(a.cfg, ws)
			home, err := a.sessionHome(fa.agent, ws)
			if err != nil {
				return 1, err
			}
			release, err := lockSessionProducer(a.cfg.WithNativeHomes(map[string]string{fa.agent: home}), fa.agent, sessionCWD)
			if err != nil {
				return 1, err
			}
			defer release()

			hint := forkctl.ReadForkSession(ws, fa.agent, account)
			snapshot := discoverer.SessionIDs(home, sessionCWD)
			captureNewSession = fa.newSession || hint == "" || !slices.Contains(snapshot, hint)
			if captureNewSession {
				sessionsBefore = snapshot
			}
			if fa.newSession {
				if err := forkctl.ClearForkSession(ws, fa.agent, account); err != nil {
					return -1, fmt.Errorf("clear fork session before launch: %w — fix ownership or permissions of %s and retry", err, filepath.Join(ws, ".coop"))
				}
			}
		}
	}
	// Resume the agent's prior session by default when re-entering a fork (opt out with
	// --new; --fresh recreates the fork, so it starts new too). Falls back to a fresh
	// run when no session for this fork exists. See forkLaunchCmd.
	cmd, err := a.forkLaunchCmd(fa, ws, existed, rememberedAgent)
	if err != nil {
		return -1, fmt.Errorf("prepare fork session before launch: %w — fix ownership or permissions of %s and retry", err, filepath.Join(ws, ".coop"))
	}
	spec := box.RunSpec{
		Image: img, Repo: ws, Cmd: cmd, Agent: fa.agent, ConsultLead: fa.agent, Preset: a.preset,
		ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkInteractive,
		AgentCommand: true,
		Homes:        a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache,
		ForkName: forkIdentity.Name, ForkOwner: forkctl.ForkContainerOwner(repo, forkIdentity.Name, forkIdentity.Generation),
		ForkGeneration: string(forkIdentity.Generation),
	}
	capture, err := box.AdmitNetwork(a.cfg, a.rt, spec, fa.network.admission())
	if err != nil {
		return 1, err
	}
	defer capture.Close()
	spec.CapturedEgress = capture
	// An interactive fork launch narrates itself like a plain one. Filtered runs
	// use the qualified client image; open and offline runs check this repo's image.
	if capture == nil {
		if err := a.checkCoopBox(ws, img); err != nil {
			return 1, err
		}
	}
	a.sweepBeforeFirstBox(ws) // a killed session's services in this fork would break the ones about to start
	checkout := &sessionRun{}
	code, err = a.launchBox(spec, checkout)
	agentRan = checkout.started
	if err == nil {
		var rememberErr error
		if captureNewSession {
			if saveErr := a.rememberNewDiscoveredForkSession(ws, fa.agent, discoverer, sessionsBefore); saveErr != nil {
				rememberErr = saveErr
			}
		}
		if !checkout.pending {
			forkctl.ForkNextSteps(fa.name)
		}
		if rememberErr != nil {
			return code, rememberErr
		}
	}
	return code, err // propagate the agent's exit code, like every other launch path
}

// forkTarget is a fork's target as its launch names it: provider, one-off model and effort, and the
// one account a fork runs (forks take no account list).
func forkTarget(agent, model, effort, credential string) agents.Target {
	target := agents.Target{Provider: agent, Model: model, Effort: effort}
	if credential != "" {
		target.Accounts = []string{credential}
	}
	return target
}

// useSavedForkTarget makes the target a fork was made with, or last switched to, the one this launch
// runs, for a launch that named none: provider, model, effort and account.
func (a *app) useSavedForkTarget(fa *forkArgs, saved string) error {
	target, err := a.savedForkTarget(fa.name, saved)
	if err != nil {
		return err
	}
	fa.agent, fa.model, fa.effort, fa.credential = target.Provider, target.Model, target.Effort, target.Account()
	return nil
}

// savedForkTarget reads the target saved for fork name (forkctl.ReadForkTarget). One that cannot run
// now is refused by name, never swapped for another model or account behind the person's back.
func (a *app) savedForkTarget(name, saved string) (agents.Target, error) {
	target, err := agents.ParseTarget(saved)
	if err == nil {
		_, err = singleAccount(target, "coop fork")
	}
	if err == nil && target.Account() != "" {
		err = a.requireProfile(target.Provider, target.Account())
	}
	if err != nil {
		return agents.Target{}, savedForkErr(name, "target", saved, err)
	}
	return target, nil
}

// savedForkErr refuses a launch whose fork has a saved target or preset (kind) that cannot run: what
// was saved, why, and how to pick another. Whatever the refusal behind it offers to fix the cause (an
// account's sign-in, a preset's file) comes first.
func savedForkErr(name, kind, saved string, cause error) *ui.UsageError {
	refusal := &ui.UsageError{
		Headline: fmt.Sprintf("Fork %q cannot use its saved %s %q", name, kind, saved),
		Cause:    safeErrorText(cause),
		ExitCode: 1,
	}
	if usage := asUsage(cause); usage != nil {
		refusal.Cause = usage.Headline
		if usage.Cause != "" {
			refusal.Cause += "\n" + usage.Cause
		}
		refusal.Rows = append(refusal.Rows, usage.Rows...)
	}
	refusal.Rows = append(refusal.Rows, [2]string{"Pick another:", "coop fork " + name + " <target>"})
	return refusal
}

// forkLaunchCmd builds the agent command for entering a fork: resume the fork's prior
// session on re-entry (when one exists), else start fresh. For agents that honor a
// coop-owned session id (claude/grok) coop allocates one per (fork, agent, account), persists
// it in the fork's git-excluded .coop state, starts the session under it, and resumes
// exactly it later — so a loop or consult that shares the cwd can never hijack the
// "continue". codex can't preset an id, so coop persists the native id it discovers
// after a run and resumes that exact session later.
func (a *app) forkLaunchCmd(fa forkArgs, ws string, existed bool, rememberedAgent bool) ([]string, error) {
	ag, ok := agents.Get(fa.agent)
	if !ok {
		return a.defaultCmd(fa.agent), nil
	}
	sessionCWD := box.Workdir(a.cfg, ws)
	account := a.cfg.ActiveProfile(fa.agent)
	id := ""
	if !fa.newSession {
		id = forkctl.ReadForkSession(ws, fa.agent, account)
	}
	if ag.PresetSessionID() {
		if id == "" {
			sid := newSessionID()
			if err := forkctl.SaveForkSession(ws, fa.agent, account, sid); err != nil {
				return nil, fmt.Errorf("save %s session ID before launch: %w", fa.agent, err)
			}
			id = sid
		}
	}
	var rows []string
	switch {
	case rememberedAgent && fa.preset != "":
		rows = append(rows, "Preset: "+fa.preset+" (saved for this fork)")
	case rememberedAgent:
		rows = append(rows, "Agent: "+forkTarget(fa.agent, fa.model, fa.effort, fa.credential).String()+" (saved for this fork)")
	}
	if (existed && !fa.fresh && !fa.newSession) || fa.cont {
		// The continuation row is printed only where continuity is PROVEN: a path that falls back
		// to a fresh run must never promise a resumed conversation.
		home, err := a.sessionHome(fa.agent, ws)
		if err != nil {
			return nil, err
		}
		if rc, resumed := ag.Resume(a.cfg, home, sessionCWD, id); resumed {
			if existed && !fa.fresh {
				printForkHeader("Opening fork", fa.name, ws, append(rows, "Continuing the last "+titleName(fa.agent)+" session"))
			}
			return rc, nil
		}
	}
	if existed && !fa.fresh {
		if fa.newSession {
			rows = append(rows, "Starting a new "+titleName(fa.agent)+" conversation")
		}
		printForkHeader("Opening fork", fa.name, ws, rows)
	}
	return ag.StartSession(a.cfg, id), nil
}

// sessionHome is where a resume looks up a provider's native sessions: the workspace's native home,
// the one its box mounts. It is prepared now so the first lookup finds retained history imported
// into it.
func (a *app) sessionHome(provider, ws string) (string, error) {
	return box.PrepareNativeHome(context.Background(), a.cfg, provider, a.cfg.ActiveProfile(provider), ws, false)
}

func (a *app) rememberNewDiscoveredForkSession(ws, provider string, discoverer agents.SessionDiscoverer, before []string) error {
	if discoverer == nil {
		return nil
	}
	home, err := a.sessionHome(provider, ws)
	if err != nil {
		return err
	}
	id := uniquelyNewSessionID(before, discoverer.SessionIDs(home, box.Workdir(a.cfg, ws)))
	if agents.ValidSessionID(id) {
		if err := forkctl.SaveForkSession(ws, provider, a.cfg.ActiveProfile(provider), id); err != nil {
			return fmt.Errorf("%s run finished and its work remains in fork %s, but co:op could not save the exact session for re-entry: %w — fix ownership or permissions of %s before re-entering", provider, filepath.Base(ws), err, filepath.Join(ws, ".coop"))
		}
	}
	return nil
}

func uniquelyNewSessionID(before, after []string) string {
	seen := make(map[string]bool, len(before))
	for _, id := range before {
		seen[id] = true
	}
	newID := ""
	for _, id := range after {
		if seen[id] {
			continue
		}
		if newID != "" && newID != id {
			return ""
		}
		newID = id
	}
	return newID
}

// newSessionID returns a random RFC-4122 v4 UUID — the form claude and grok require
// for --session-id.
func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// forkACP fronts an existing fork as an ACP agent over stdio, pinned to the fork's
// path and the parent's image — so an editor (Zed) drives the fork's agent like any
// other ACP agent. Resuming the prior conversation is the editor's call (ACP
// session/load, which Zed drives); coop just exposes the fork, so its session history
// is right there to load.
func (a *app) forkACP(name string, rest []string) (int, error) {
	code, err := a.forkACPRun(name, rest)
	acpReportRefusal(err)
	return code, err
}

func (a *app) forkACPRun(name string, rest []string) (int, error) {
	if !forkspace.ValidExistingName(name) {
		return 2, forkctl.InvalidForkName(name, "coop fork")
	}
	companionRepositories, err := sessionCompanionRepositoriesFromEnvironment()
	if err != nil {
		return -1, err
	}
	repositoryReadOnly := os.Getenv("COOP_SESSION_REPOSITORY_READ_ONLY") == "1"
	// As in cmdACP: off before every other option, so no other parser reads its text.
	if a.acpLabel, rest, err = extractACPLabel("coop fork "+name+" acp", rest); err != nil {
		return 2, err
	}
	if rest, err = a.takeNetworkFlags(rest); err != nil {
		return 2, err
	}
	if err := refuseRemovedExposureFlags("coop fork "+name+" acp", rest); err != nil {
		return 2, err
	}
	peerVals, rest, err := extractPeer("coop fork", rest)
	if err != nil {
		return 2, err
	}
	// Every peer's form before the fork, its image or any account is looked at: a peer typed wrong
	// exits 2. Whether each peer can sign in is checked once the session's account is chosen.
	if _, err := resolvePeerTargets("coop fork "+name, peerVals, agents.Names()); err != nil {
		return 2, err
	}
	for i, arg := range rest {
		if i > 0 || !isTargetHead(arg) {
			return 2, extraArgErr(arg, "coop fork "+name+" acp", "coop fork "+name+" acp [<target>] [<options>]", acpOptions)
		}
	}
	// The positional target names the fork's ACP session (coop fork <name> acp claude:opus@work),
	// like plain `coop acp`. Without one, the fork's own saved preset or target starts and the
	// editor's model and effort selectors choose from there. A preset fork's supervisor names each
	// child's preset and ladder rung in the environment, as coop acp's does.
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
	// An editor session's own launch supervises its boxes (superviseForkACP); a supervised child, a
	// session daemon's child and a read-only session run their one box here.
	supervised := !innerProcess && sessionsvc.RunIDFromEnv() == "" && !repositoryReadOnly
	var t agents.Target
	presetName := ""
	if innerProcess && len(rest) == 0 {
		presetName = os.Getenv("COOP_ACP_PRESET")
		if tv := os.Getenv("COOP_ACP_TARGET"); tv != "" {
			if t, err = agents.ParseTarget(tv); err != nil {
				// The environment can carry tokens, so this states the form and never echoes the value.
				return 2, &ui.UsageError{
					Headline: "Invalid COOP_ACP_TARGET for \"coop fork " + name + " acp\"",
					Cause:    "Use an agent, with an optional model, effort and account, such as claude:opus/high@work.",
				}
			}
		}
	}
	fromEnv := t.Provider != "" // the supervisor named this child's rung
	switch {
	case fromEnv:
	case len(rest) == 0:
		if t, presetName, err = a.forkACPTarget(name); err != nil {
			return 1, err
		}
	default:
		if t, err = agents.ParseTarget(rest[0]); err != nil {
			return 2, err
		}
	}
	frozen, err := box.ControllerPresetForChild(a.cfg.ConfigDir, t, repositoryReadOnly)
	if err != nil {
		return 1, err
	}
	if frozen != nil {
		// The daemon already selected this exact rung. A bare fallback must not
		// inherit the first rung's model or effort.
		a.preset = frozen
	} else if presetName != "" {
		p, err := a.loadRunPreset("coop fork", presetName)
		if err != nil {
			refusal := savedForkErr(name, "preset", presetName, err)
			return refusalExit(refusal), refusal
		}
		if t.Provider == "" {
			t.Provider = p.Lead().Provider
		}
		if supervised || fromEnv {
			// The supervisor owns the ladder, as in coop acp: the lead's first rung is not pinned here.
			// Its child runs exactly the rung it was given, so the first rung's model, effort and
			// +fast must not fill the slots that rung leaves empty.
			a.preset = p
		} else {
			// A box runs here on the fork's own saved preset: a session's, or a read-only one.
			a.applyPreset(p, t.Provider)
		}
	}
	agent, model, profile, effort := t.Provider, "", "", t.Effort
	// provider[:model][/effort][@account]: model + single account fold into the session's one-off
	// selection, applied before acpCommand so an adapter that is its own binary takes the flag.
	if err := foldTarget(t, "coop fork "+name+" acp", &model, &profile); err != nil {
		return 2, err
	}
	if innerProcess && os.Getenv(box.SessionNetworkCaptureEnv) != "" {
		bindings, err := applyACPAccountBindings(a.cfg, os.Getenv(acpAccountBindingsEnv))
		if err != nil {
			return 1, err
		}
		a.acpAccountBindings = bindings
	}
	if err := a.applyOneOff(agent, model, profile, effort); err != nil {
		return refusalExit(err), err
	}
	// Before acpCommand and the supervisor's control: Codex's generated config.toml and the
	// editor's fast-mode setting both read it.
	a.selectRunFast(agent, t.Fast)
	// isTargetHead accepted only a registered provider, so the adapter lookup cannot miss.
	cmd := acpCommand(a.cfg, agent)
	repo, img, err := a.resolveLaunchImage()
	if err != nil {
		return -1, err
	}
	ws, refusal := forkctl.ForkWorkspace(repo, name)
	if refusal != nil {
		return -1, acpForkRefusal(refusal)
	}
	workdir := ws
	if sessionsvc.RunIDFromEnv() != "" {
		// A session's box sees one in-box name, never a fork or host path.
		workdir = sessionsvc.StableWorkdir
	}
	var sessionOutputArgs []string
	var sessionOutputRoot string
	// A session's output root lives in the daemon's private state, so files staged there (input
	// attachments, generated images) never become changes in the fork. A read-only session needs
	// it to write at all; a writable one keeps its checkout clean for review and checkpoints.
	if repositoryReadOnly || (sessionsvc.RunIDFromEnv() != "" && os.Getenv(sessionsvc.SessionOutputRootEnv) != "") {
		sessionOutputArgs, sessionOutputRoot, err = sessionOutputMountArgs(ws, workdir)
		if err != nil {
			return -1, err
		}
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return -1, fmt.Errorf("lock fork %s generation: %w", name, err)
	}
	identity, identityErr := forkspace.EnsureGenerationLocked(repo, name)
	unlock()
	if identityErr != nil {
		return 1, fmt.Errorf("bind fork %s generation: %w", name, identityErr)
	}
	peers, err := a.resolvePeers("coop fork "+name, peerVals)
	if err != nil {
		return refusalExit(err), err
	}
	lead := ""
	if len(peers) > 0 || a.preset != nil {
		lead = agent // a preset's roles mount through the consult lead too
	}
	activityKind := forkspace.ExecutionForkACP
	reservationOwner := ""
	sessionStoreID := ""
	if sessionsvc.RunIDFromEnv() != "" {
		activityKind = forkspace.ExecutionRemoteSession
		sessionStoreID = os.Getenv("COOP_SESSION_STORE_ID")
		reservation, reserved, reservationErr := forkspace.ReadWorkspaceReservation(repo, identity)
		if reservationErr != nil || !reserved ||
			!reservation.MatchesSessionOwner(sessionStoreID, filepath.Base(a.cfg.ConfigDir)) {
			return 1, errors.Join(reservationErr, errors.New("bound session workspace reservation is absent or invalid"))
		}
		reservationOwner = reservation.OwnerID
	}
	spec := box.RunSpec{
		Image: img, Repo: ws, Workdir: workdir, RepoReadOnly: repositoryReadOnly,
		Cmd: cmd, ForceNoTTY: true, Agent: agent, ConsultLead: lead, Peers: peers, Preset: a.preset, NetworkClient: egress.ClientACP,
		ShareACPSessions: true,
		SupervisorID:     os.Getenv("COOP_ACP_SUPERVISOR"), Quiet: innerProcess,
		Homes: a.cfg.Homes, Network: a.cfg.Network, Cache: a.cfg.Cache,
		ForkName: name, ForkOwner: forkctl.ForkContainerOwner(repo, name, identity.Generation),
		ForkGeneration: string(identity.Generation),
		ActivityRepo:   repo, ActivityKind: activityKind,
		ActivityRole:             forkspace.ExecutionRole(os.Getenv("COOP_ACP_ACTIVITY_ROLE")),
		ActivityReservationOwner: reservationOwner,
		SessionStoreID:           sessionStoreID,
		ActivitySource: func() string {
			if runID := sessionsvc.RunIDFromEnv(); runID != "" {
				return runID
			}
			return os.Getenv("COOP_ACP_SUPERVISOR")
		}(),
		ActivitySession: acpSessionID(), ActivityLabel: a.acpLabel,
		RunID: sessionsvc.RunIDFromEnv(), CompanionRepositories: companionRepositories,
		MCPHandoffID: acpMCPIDFromEnv(),
		ExtraArgs:    sessionOutputArgs, SessionOutputRoot: sessionOutputRoot,
	}
	controllerJob, err := box.ControllerJobFromEnvironment()
	if err != nil {
		return 1, err
	}
	spec.ControllerJob = controllerJob
	// A remote session's network authority arrives from the daemon that started
	// this child, and only from there. Nothing in the box can set it, and the
	// reference still has to be proved against the owner-private store below.
	capture, err := box.CapturedEgressFromEnvironment(a.cfg, spec)
	if err != nil {
		return 1, err
	}
	// A preset's supervisor admits once for every box the session may start, as coop acp does: each
	// rung of the lead ladder, the preset's roles, and the peers beside each rung.
	var scope []agents.Target
	if supervised && a.preset != nil {
		if scope, err = a.forkACPPresetScope(presetName, peers); err != nil {
			return 1, err
		}
	}
	// A local fork ACP launch admits here. A remote session already froze its
	// policy in the daemon, including open/offline runs that carry no capture.
	if capture == nil && !innerProcess && sessionsvc.RunIDFromEnv() == "" {
		options := a.network.admission()
		admitted := spec
		if scope != nil {
			admitted.Peers = scope
		}
		if !repositoryReadOnly { // this one has a supervisor below, to connect first and report the wait
			options.ProjectBuild = box.DeferProjectBuild
			admissionCfg, holdingSpec := a.cfg.Clone(), admitted
			a.acpHoldAdmission = func(ctx context.Context) (*box.CapturedEgress, error) {
				held := holdingSpec
				held.Ctx = ctx
				return box.AdmitHoldingNetwork(admissionCfg.Clone(), a.rt, held, options)
			}
		}
		capture, err = box.AdmitNetwork(a.cfg, a.rt, admitted, options)
		if err != nil {
			return 1, err
		}
	}
	defer capture.Close()
	if capture == nil {
		if err := a.requireLaunchImage(repo, img); err != nil {
			return 1, err
		}
	}
	if innerProcess {
		spec.HandshakeOnly = os.Getenv(acpHandshakeEnv) == "1"
		spec.OnServiceLaunchWait, spec.OnOwnBoxesHoldLaunch = acpLaunchWaitReporter()
		acpReportLaunch(&spec)
	}
	spec.CapturedEgress = capture
	if supervised || capture != nil {
		// A stop during supervisor cleanup must also cancel the first spawn.
		// This child is the exact owner of the gateway it starts: nothing else may
		// seal its receipt or remove its containers. The daemon ends a turn's child
		// with a signal, so that signal has to arrive as a cancellation this run can
		// clean up after — a plain kill would strand a gateway and an open receipt.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		spec.Ctx = ctx
	}
	if innerProcess && capture != nil {
		if err := validateACPAccountBindings(a.cfg, spec, a.acpAccountBindings); err != nil {
			return 1, err
		}
		if !spec.ControllerJob {
			a.inheritACPSweep(spec.SupervisorID)
		}
	}
	if supervised {
		return a.superviseForkACP(spec.Ctx, repo, ws, identity, t, presetName, peers, scope, capture)
	}
	code, err := a.runBox(spec)
	if code >= 0 { // the box ran, so an agent has now worked in this fork (see forkctl.NoteForkStart)
		_ = forkctl.ClearForkStartError(ws)
	}
	return forkACPChildEnded(spec.Ctx, code, err)
}

// forkACPChildEnded is how a fork ACP child's run ends. An editor session's child (superviseForkACP
// starts it with COOP_ACP_INNER) is stopped with a signal when the editor disconnects or the session
// parks or replaces it, which is the end of its job, so it stays quiet as coop acp's own children do
// (stoppedQuietly). A session daemon's child runs this same path and keeps reporting the stop: the
// daemon ends a turn's child the same way, and a turn cut short is news to whoever started it.
func forkACPChildEnded(ctx context.Context, code int, err error) (int, error) {
	if os.Getenv("COOP_ACP_INNER") != "" && sessionsvc.RunIDFromEnv() == "" {
		return stoppedQuietly(ctx, code, err)
	}
	return code, err
}

// forkACPTarget is what a target-less `coop fork <name> acp` starts: the preset or target the fork
// was created with, as `coop fork <name>` resumes it, else the first signed-in provider. For a
// preset it returns only the preset's name; the caller loads it, and its lead names the provider.
func (a *app) forkACPTarget(name string) (agents.Target, string, error) {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return agents.Target{}, "", err
	}
	ws, refusal := forkctl.ForkWorkspace(repo, name)
	if refusal != nil {
		return agents.Target{}, "", acpForkRefusal(refusal)
	}
	if saved := forkctl.ReadForkPreset(ws); saved != "" {
		return agents.Target{}, saved, nil
	}
	if saved := forkctl.ReadForkTarget(ws); saved != "" {
		t, err := a.savedForkTarget(name, saved)
		return t, "", err
	}
	agent, err := a.firstSignedInAgent()
	return agents.Target{Provider: agent}, "", err
}

func sessionOutputMountArgs(workspace, workdir string) ([]string, string, error) {
	if !filepath.IsAbs(workspace) {
		return nil, "", errors.New("session output root is unsafe")
	}
	workspaceRoot, err := filepath.EvalSymlinks(workspace)
	if err != nil || !filepath.IsAbs(workspaceRoot) {
		return nil, "", errors.New("session output root is unsafe")
	}
	destination := filepath.Join(workspace, ".coop-output")
	destinationInfo, err := os.Lstat(destination)
	if err != nil || !destinationInfo.IsDir() || destinationInfo.Mode()&os.ModeSymlink != 0 {
		return nil, "", errors.New("session output root is unsafe")
	}
	source := os.Getenv(sessionsvc.SessionOutputRootEnv)
	sourceRoot, err := filepath.EvalSymlinks(source)
	if source == "" || err != nil || !filepath.IsAbs(sourceRoot) {
		return nil, "", errors.New("session output root is unsafe")
	}
	sourceInfo, err := os.Lstat(sourceRoot)
	if err != nil || !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 ||
		pathsOverlap(workspaceRoot, sourceRoot) {
		return nil, "", errors.New("session output root is unsafe")
	}
	// Docker's default is writable; keep the canonical form that filtered
	// admission and post-create mount verification both understand.
	return []string{"-v", sourceRoot + ":" + filepath.Join(workdir, ".coop-output")}, sourceRoot, nil
}

func pathsOverlap(left, right string) bool {
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return contains(left, right) || contains(right, left)
}

// forkLoopContinueCommand is the command that resumes this fork loop. It repeats the who-runs
// positional, -d for a loop that runs in the background, each queue --tasks chose, in order (absolute,
// as the loop runs on them, so they mean the same queues from any folder), the peers,
// --stop-after-review and the network flags; without --tasks the fork takes every project queue.
func forkLoopContinueCommand(name, presetName string, target agents.Target, queues []string, peers []agents.Target, stopAfterReview bool, only []string, detached bool, network networkFlags) (string, error) {
	continueArg := target.String()
	if presetName != "" {
		continueArg = presetName
	}
	command := fmt.Sprintf("coop fork %s %s --loop", shellWord(name), shellWord(continueArg))
	if detached {
		command += " -d"
	}
	for _, queue := range queues {
		command += " --tasks " + shellWord(queue)
	}
	for _, peer := range peers {
		command += " --peer " + shellWord(peer.String())
	}
	if stopAfterReview {
		command += " --stop-after-review"
	}
	for _, id := range only {
		command += " --task " + shellWord(id)
	}
	return withNetworkArgs(command, network)
}

// forkLoopContinue is forkLoopContinueCommand for this fork loop: led by the preset it runs under,
// else by its target with the one-off model, effort and account.
func (a *app) forkLoopContinue(name, agent, model, effort, credential string, queues []string, peers []agents.Target, stopAfterReview bool, only []string, detached bool, network networkFlags) (string, error) {
	presetName := ""
	if a.preset != nil {
		presetName = a.preset.Name
	}
	return forkLoopContinueCommand(name, presetName, forkTarget(agent, model, effort, credential), queues, peers, stopAfterReview, only, detached, network)
}

func (a *app) foregroundForkLoop(repo, ws string, identity forkspace.Identity, fa forkArgs, peers []agents.Target, landing *forkctl.AutoMerge) (int, error) {
	// Admission mutates the resolved network configuration. Each pass must
	// see the original inputs, including after another group has merged.
	original := a.cfg
	defer func() { a.cfg = original }()
	for {
		if landing != nil {
			a.cfg = original.Clone()
		}
		code, err := a.runForkLoop(repo, ws, identity, fa.agent, fa.tasks, fa.credential, fa.model, fa.effort, peers, fa.network, fa.stopAfterReview, fa.only, false, landing)
		if code != 0 || err != nil || landing == nil {
			return code, err
		}
		// Land returns after releasing both locks, so other groups can
		// merge while this agent resolves and reviews the conflict.
		if err := landing.Land(repo, identity); err != nil {
			if landing.RetryConflict(err) {
				ui.Note("Resolving conflicts in fork %s, then reviewing again", identity.Name)
				continue
			}
			return 1, err
		}
		ui.OK("Merged fork %s after review and project checks", identity.Name)
		return 0, nil
	}
}

// runForkLoop schedules against the parent project's canonical queue and materializes only its one
// assigned task inside the fork. The projection runs through the ordinary loop lifecycle, while
// canonical completion remains host-owned until an exact reviewed generation candidate lands.
// detached=true means this process IS the background worker (its stdio is already the
// log, and it owns the pidfile). queues are absolute paths resolved by the caller, taken in
// their order (none = the monorepo-aware default);
// credential/model are the fork target's decomposed one-off (model@account allowed);
// the fork's preset (already loaded into a.preset by forkCreate) supplies the rotation
// ladder when neither flag is given; consult opts each iteration into peer consultation.
// stopAfterReview takes no new task once the fork holds a reviewed one: the loop publishes what it
// has and stops, ready to merge.
func (a *app) runForkLoop(repo, ws string, identity forkspace.Identity, agent string, queues []string, credential, model, effort string, peers []agents.Target, network networkFlags, stopAfterReview bool, only []string, detached bool, landing *forkctl.AutoMerge) (code int, err error) {
	name := identity.Name
	controllerRole := forkspace.ExecutionRoleController
	if detached {
		controllerRole = forkspace.ExecutionRoleDetachedWorker
	}
	controller, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionForkLoop, Role: controllerRole, Workspace: ws, Fork: &identity,
		SourceID: "fork-loop-" + name + "-" + string(identity.Generation),
	})
	if err != nil {
		return 1, fmt.Errorf("reserve fork %s loop activity: %w", name, err)
	}
	defer func() {
		if err := forkspace.EndExecution(repo, controller); err != nil {
			ui.Alert("Fork "+name+" stopped; cleanup incomplete", fmt.Sprintf("%v", err),
				[2]string{"Retry:", "coop fork stop " + name})
		}
	}()
	if !detached { // the worker records even failures before this function, before clearing its PID
		_ = forkctl.ClearForkLoopError(ws)
		defer func() { forkctl.NoteForkLoopExit(repo, identity, code, err) }()
	}
	if err := a.forkctl().RecoverRebase(repo, identity, controller); err != nil {
		return 1, fmt.Errorf("fork %s: resume private Git update: %w", name, err)
	}
	if err := a.forkctl().PublishWorker(context.Background(), repo, identity, controller, nil); err != nil {
		return 1, fmt.Errorf("fork %s: resume private work: %w", name, err)
	}
	if err := landing.CheckResolution(repo, ws, identity); err != nil {
		return 1, err
	}
	authorityQueues, err := forkCanonicalQueues(repo, queues)
	if err != nil {
		return -1, err
	}
	if code, err := resolveOnlyTasks(repo, authorityQueues, only); err != nil {
		return code, err
	}
	img := box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	var sink io.Writer
	var markLog func(string)
	if !detached {
		// Foreground: tee to a log so `coop fork logs` works after the fact too.
		if f, err := forkspace.OpenLog(repo, name); err == nil {
			defer f.Close()
			sink = f
			markLog = attemptMarks(repo, forkspace.LogPath(repo, name), f)
		}
	} else {
		markLog = attemptMarks(repo, forkspace.LogPath(repo, name), os.Stderr) // the worker's output is its log
	}
	a.selectRunEffort(agent, effort) // the fork target's /effort (top tier, persists across rotations)
	// The fork's rotation ladder: the fork target's one-off model/account wins; else its
	// preset's ladder (a.preset, loaded by forkCreate); else the default (agent model across
	// all accounts).
	ladder, err := oneOffLadder(model, credential, effort)
	if err != nil {
		return -1, err
	}
	if ladder == nil && a.preset != nil && agent == a.preset.Lead().Provider {
		ladder = a.preset.LeadTargets
	}
	rot, err := a.buildRotation(agent, ladder)
	if err != nil {
		return -1, fmt.Errorf("fork %s: %w", name, err)
	}
	continueCmd, err := a.forkLoopContinue(name, agent, model, effort, credential, queues, peers, stopAfterReview, only, detached, network)
	if err != nil {
		return 2, err
	}
	// Full admission marks its configuration's resolved mode explicit. Keep the original inputs
	// for these read-only checks so an earlier run cannot hide a later project request.
	networkCfg := a.cfg.Clone()
	type rebaseCheck struct {
		candidate, head, tree string
		request               tasks.ForkCandidateRebase
	}
	var checked rebaseCheck
	// A first Ctrl-C during any pass lets that pass finish and keeps its result, then stops here,
	// before the next pass, as the pass's own notice said. A second one stops the pass at once.
	stopRequested := new(atomic.Bool)
	for {
		if stopRequested.Load() {
			ui.Failure("Fork "+name+" stopped", "The pass that was running finished and its result is kept. Nothing more ran.",
				[2]string{"Continue:", continueCmd})
			return loop.LoopInterruptedExitCode, ui.Reported(errors.New("fork loop stopped"))
		}
		// Check the fork's own policy and build files before assigning canonical work, including in
		// the worker: either may have changed since its parent's preview or the previous task, and a
		// pass would refuse them only once it holds a task.
		check := box.RunSpec{
			Repo: ws, Image: img, Agent: agent, Preset: a.preset, Peers: peers,
			Homes: networkCfg.Homes, Network: networkCfg.Network, Cache: networkCfg.Cache, NetworkAdmission: true,
		}
		if err := box.CheckNetworkApproval(networkCfg, check, network.admission()); err != nil {
			return 1, err
		}
		if err := box.CheckProjectBuild(networkCfg, a.rt, check, network.admission()); err != nil {
			return 1, err
		}
		head := forkspace.GitOut(ws, "rev-parse", "HEAD")
		tree := forkspace.GitOut(ws, "rev-parse", head+"^{tree}")
		if head == "" || tree == "" {
			return 1, fmt.Errorf("fork %s has no exact HEAD/tree for task assignment", name)
		}
		if candidate, exists, err := tasks.ReadForkCandidate(repo, identity); err != nil {
			return 1, err
		} else if exists {
			// The candidate's merge conflicted, or would have landed another change: its agent rebases
			// the work onto the parent first, and the supersession below sends the result to a new
			// review like any other change.
			passSpec := loop.RunSpec{
				Repo: ws, Image: img, Agent: agent,
				ForkName: name, ForkOwner: forkctl.ForkContainerOwner(repo, name, identity.Generation),
				ForkGeneration: string(identity.Generation), ForkWorker: detached,
				ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkLoop,
				Rotation: rot, Preset: a.preset, Peers: peers, Sink: sink, MarkLog: markLog,
				Continue: continueCmd, Network: network.admission(), StopRequested: stopRequested,
			}
			if rebase, requested, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil {
				return 1, err
			} else if requested && tasks.IsolatedRebaseCause(rebase.Cause) {
				// Nothing of the parent may enter an isolated box, so no agent rebases it: on the reviewed
				// commit the loop has nothing to do, and the ways on are a person's.
				if head == candidate.Head {
					return 1, forkctl.IsolatedRefusalLoopError(repo, ws, name, rebase)
				}
			} else if requested && rebase.Cause == tasks.RebaseCauseSkipped {
				// The branch already has a task's commit: no rebase keeps it, so no agent runs.
				return 1, forkctl.SkippedCommitError(ws, name, candidate, rebase, nil, " No agent ran, and nothing was reviewed or merged.", head != candidate.Head)
			} else if requested && forkctl.CheckRebase(ws, name, rebase.Onto) == forkctl.RebaseUnfinished {
				// Uncommitted work alone is not a request for another
				// writable pass. Leave an interrupted rebase resumable.
				if err := forkctl.VerifyRebaseStart(ws, name, head); err != nil {
					return 1, err
				}
				if restored, err := a.forkctl().RestoreRebaseBranch(repo, controller, candidate, rebase, continueCmd); err != nil {
					return 1, err
				} else if restored {
					continue // Re-read the candidate and policy on the original branch.
				}
				// A gated review found this conflict, for the commits the fork and the parent were on
				// then. The rebase pass moves the fork's branch, so the request is first made a conflict
				// request, which succeeds only while both are still on those commits.
				if rebase.Cause == tasks.RebaseCauseReviewConflict {
					confirmed, err := tasks.ConfirmForkReviewConflict(repo, candidate, rebase)
					if err != nil {
						return 1, err
					}
					if !confirmed {
						continue // one of them moved since the read above: read the fork's state again
					}
					rebase.Cause = tasks.RebaseCauseConflict
				}
				if code, err := a.rebaseForkCandidate(repo, ws, name, candidate, rebase, passSpec, controller); err != nil || code != 0 {
					return code, err
				}
				continue
			} else if requested {
				// A rebase that finished before this pass, by hand or right before a crash, still gets
				// the host's checks before it can go to review.
				if err := checkForkRebase(repo, ws, name, head, candidate, rebase, continueCmd, false); err != nil {
					return 1, err
				}
				// The review needs checks run on exactly this tree, and the tasks' handoffs predate the
				// rebase: without them the first review fails as stale. A rebase no pass of this loop
				// reported on, such as one made by hand, gets one check-only pass per request and commit.
				current := rebaseCheck{candidate.ID, head, tree, rebase}
				if rebase.VerifiedTree != tree && checked != current {
					checked = current
					if code, err := a.checkForkRebaseTree(repo, ws, name, candidate, rebase, head, passSpec); err != nil || code != 0 {
						return code, err
					}
					continue
				}
			}
			// New commits that include a merge commit start no review: say why and how to straighten
			// them, as merge and ls do, rather than the fence's bare refusal.
			if head != candidate.Head {
				if err := forkctl.RefuseCandidateMergeCommits(repo, identity, head); err != nil {
					return 1, err
				}
			}
			// After a red merge gate the fix lands as new commits on top of the reviewed candidate;
			// retire that candidate so the work below can be reviewed and republished at the new HEAD.
			if transition, err := tasks.SupersedeStaleForkCandidate(repo, identity, head); err != nil {
				return 1, err
			} else if transition.Started {
				ui.Note("Changes in %s need another review.", name)
				ui.Note("The previous reviewed version has been kept in history.")
				continue
			}
			if _, published, err := tasks.PublishForkCandidate(repo, identity, head, tree); err != nil {
				return 1, err
			} else if published {
				noteForkRequestAnswered(repo, identity)
			}
			if detached {
				printForkReady(name) // the worker's output is its log, which would stay empty
			} else {
				forkctl.ForkNextSteps(name)
			}
			return 0, nil
		}
		target := loop.RecordedTarget(a.cfg, rot.Active())
		assignment, err := tasks.AssignForkTask(authorityQueues, tasks.ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: ws, BaselineHead: head,
			LeaseOwner: tasks.TaskLeaseOwner{
				RunID: "fork-" + name + "-" + string(identity.Generation), PID: os.Getpid(),
				Provider: agent, Target: target,
			},
			StopAfterReview: stopAfterReview,
			Only:            only,
			Expected:        landing.Selected(),
		})
		// A blocked task or a rework that this call handed back first, also when it then failed.
		printForkTaskCopiesDiffer(name, assignment.TaskCopiesDiffer...)
		var differ *tasks.TaskCopiesDifferError
		if errors.As(err, &differ) {
			ui.Note("Fork %s cannot resume %s: task.md changed in the project and in the fork.", name, ui.SafeInline(differ.ID))
			ui.Note("  Project task: %s", differ.Project)
			ui.Note("  Fork copy:    %s", differ.Fork)
			ui.Note("  Make the two files the same.")
			ui.Note("  Continue:  %s", continueCmd)
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		if assignment.ProjectTaskCopied {
			ui.Note("Fork %s took the project's task.md for %s.", name, ui.SafeInline(assignment.Task.Item.ID))
		}
		switch assignment.Outcome {
		case tasks.ForkAssignmentUnavailable:
			if assignment.Task.Item.NeedsHost != "" {
				printForkHostWait(repo, name, assignment.Task, continueCmd)
				return 1, nil
			}
			ui.Note("No task is available for fork %s.", name)
			ui.Note("  The remaining tasks are assigned to other agents.")
			return 0, nil
		case tasks.ForkAssignmentExecutorDrained:
			imported, importErr := tasks.ImportForkProposals(repo, identity)
			if importErr != nil {
				return 1, fmt.Errorf("import fork task proposals: %w", importErr)
			}
			for _, proposal := range imported {
				ui.OK("Added discovered task: %s", proposal.TaskID)
			}
			if importedForkTask(imported) {
				continue
			}
			assignments, inspectErr := tasks.ForkAssignments(repo, identity)
			if inspectErr != nil {
				return 1, inspectErr
			}
			if blocked := blockedForkAssignments(assignments); len(blocked) > 0 {
				ui.Note("Fork %s is waiting for your decision.", name)
				unanswered := false
				for _, assignment := range blocked {
					step, answered := forkDecisionStep(repo, name, assignment)
					unanswered = unanswered || !answered
					ui.Note("")
					ui.Note("  %s", ui.SafeInline(assignment.Item.Title))
					ui.Note("    %s", step)
				}
				ui.Note("")
				if unanswered && queuesInsideProject(repo, queues) {
					// Queues chosen with --tasks may be ones the project's task commands do not list.
					// coop tasks refuses a queue outside the project, so then the per-task unblock
					// steps above, which find a fork's queue, are the whole answer.
					decisions := "coop tasks"
					for _, queue := range queues {
						decisions += " --tasks " + shellWord(queue)
					}
					ui.Note("  Answer it: %s decisions -i", decisions)
				}
				ui.Note("  Continue:  %s", continueCmd)
				return loopDecisionExit, nil
			}
			head = forkspace.GitOut(ws, "rev-parse", "HEAD")
			tree = forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}")
			// Checked before the round is frozen, so no review of a merge commit's diff can pass.
			if err := forkctl.RefuseCandidateMergeCommits(repo, identity, head); err != nil {
				return 1, err
			}
			review, exists, reviewErr := tasks.BeginForkCandidateReview(repo, identity, head, tree)
			if reviewErr != nil {
				return 1, reviewErr
			}
			if !exists {
				// No task for this fork and none to review: not an end to pass over in silence.
				return forkNoWork(ws, identity, authorityQueues, detached)
			}
			if review.Required {
				queueRels := make([]string, 0, len(review.Candidate.Assignments))
				taskIDs := make([]string, 0, len(review.Candidate.Assignments))
				for _, candidateAssignment := range review.Candidate.Assignments {
					queueRel, err := tasks.ProjectionQueueRel(ws, candidateAssignment.Index.Projection)
					if err != nil {
						return 1, err
					}
					queueRels = append(queueRels, queueRel)
					taskIDs = append(taskIDs, candidateAssignment.Index.Task.Ref.ID)
				}
				sort.Strings(taskIDs)
				rebase, _, err := tasks.ReadForkCandidateRebase(repo, identity)
				if err != nil {
					return 1, err
				}
				rebasedOnto, rebaseChecks := rebase.Onto, ""
				if tasks.IsolatedRebaseCause(rebase.Cause) {
					rebasedOnto = "" // nothing was rebased: an isolated fork's merge refusal is only recorded
				}
				if rebase.VerifiedTree == review.Candidate.Tree {
					rebaseChecks = rebase.Verification // checks of any other tree are not this round's
				}
				code, runErr := a.forkLoopPass(loop.RunSpec{
					Repo: ws, Image: img, Agent: agent,
					ForkName: name, ForkOwner: forkctl.ForkContainerOwner(repo, name, identity.Generation),
					ForkGeneration: string(identity.Generation), ForkWorker: detached,
					ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkLoop,
					Rotation: rot, Queues: queueRels, Preset: a.preset, Peers: peers, Sink: sink, MarkLog: markLog,
					Continue: continueCmd, Network: network.admission(), StopRequested: stopRequested,
					CandidateReview: &loop.CandidateReviewSpec{
						CandidateID: review.Candidate.ID, Head: review.Candidate.Head, Tree: review.Candidate.Tree,
						Round: review.Round, PreviousRound: review.PreviousRound, TaskIDs: taskIDs,
						RebasedOnto: rebasedOnto, RebaseVerification: rebaseChecks, AfterRework: review.AfterRework,
					},
				})
				var findings *loop.CandidateReviewFindings
				if errors.As(runErr, &findings) {
					reworked, err := tasks.ReworkForkCandidate(repo, identity, review.Candidate.ID, findings.Tasks)
					printForkTaskCopiesDiffer(name, reworked...)
					if err != nil {
						return 1, fmt.Errorf("record candidate rework: %w", err)
					}
					ids := make([]string, 0, len(findings.Tasks))
					for _, finding := range findings.Tasks {
						ids = append(ids, finding.TaskID)
					}
					ui.Note("Fork %s candidate is waiting on rework: %s.", name, strings.Join(ids, ", "))
					continue
				}
				if runErr != nil || code != 0 {
					return code, runErr
				}
				if err := tasks.AuthorizeForkCandidateReview(repo, identity, review.Candidate.ID); err != nil {
					return 1, fmt.Errorf("record candidate review: %w", err)
				}
			}
			candidate, published, err := tasks.PublishForkCandidate(repo, identity, head, tree)
			if err != nil {
				return 1, err
			}
			if published {
				noteForkRequestAnswered(repo, identity)
				if landing != nil {
					if stopRequested.Load() {
						return 1, errors.New("stopped before automatic merge")
					}
					landing.Candidate = candidate
					return 0, nil
				}
				printForkReady(name)
				return 0, nil // what comes next is above; the generic steps would only repeat it
			}
			if !detached {
				forkctl.ForkNextSteps(name)
			}
			return 0, nil
		case tasks.ForkAssignmentSelected:
		default:
			return 1, errors.New("fork scheduler returned an unknown assignment outcome")
		}
		resumeReview, err := tasks.ResumeForkReview(repo, assignment.Owner, assignment.Task.Item.ID)
		if err == nil && !resumeReview {
			err = tasks.PrepareForkProjectionForRun(repo, assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner)
		}
		if err != nil {
			return 1, errors.Join(err, assignment.Lease.Release())
		}
		if err := assignment.Lease.Release(); err != nil {
			return 1, err
		}
		queueRel, err := tasks.ProjectionQueueRel(ws, assignment.Owner.Projection)
		if err != nil {
			return 1, err
		}
		proposalRel, err := tasks.ForkProposalOutboxRel(ws, assignment.Owner)
		if err != nil {
			return 1, err
		}
		record, owned, err := tasks.ReadTaskOwnerRecord(assignment.Task.Root, assignment.Task.Item.ID)
		if err != nil || !owned || record.Task == nil {
			return 1, errors.Join(err, errors.New("fork assignment lost its canonical task identity"))
		}
		activityTask := &forkspace.ExecutionTaskRef{
			QueueID: record.Task.Ref.QueueID, TaskID: record.Task.Ref.TaskID, ID: record.Task.Ref.ID,
			Assignment: assignment.Owner.AssignmentID,
		}
		var publish loop.ReviewPublisher
		var publishWorker loop.WorkerPublisher
		isolated, err := forkspace.IsolatedGeneration(repo, identity)
		if err != nil {
			return 1, err
		}
		if !isolated {
			publishWorker = func(ctx context.Context, w tasks.ForkWork) error {
				if w.Assignment != assignment.Owner.AssignmentID {
					return tasks.ErrForkReviewStale
				}
				return a.forkctl().PublishWorker(ctx, repo, identity, controller, &w)
			}
			publish = func(ctx context.Context, update tasks.ForkReviewUpdate, plan tasks.PendingReviewPlan, before, source, head string) error {
				return a.forkctl().InstallReview(ctx, repo, controller, assignment.Owner, update, plan, before, source, head)
			}
		}
		code, runErr := a.forkLoopPass(loop.RunSpec{
			PublishWorker: publishWorker, PublishReview: publish,
			Repo: ws, Image: img, Agent: agent,
			ForkName: name, ForkOwner: forkctl.ForkContainerOwner(repo, name, identity.Generation),
			ForkGeneration: string(identity.Generation), ForkWorker: detached,
			ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: activityTask,
			ProposalOutbox: proposalRel,
			Rotation:       rot, Queues: []string{queueRel}, Preset: a.preset, Peers: peers, Sink: sink, MarkLog: markLog,
			Continue: continueCmd,
			Network:  network.admission(), StopRequested: stopRequested,
		})
		// A task parked on a person's decision does not stop the fork. Like coop loop, the fork records
		// the decision and goes on with its other work: the scheduler never reassigns a blocked task,
		// so the fork stops for the decision only once nothing else is workable.
		parked := runErr == nil && code == loopDecisionExit
		if !parked && (runErr != nil || code != 0) {
			// A pending or installed review owns the projected completion.
			// Reopening here would detach the controller's exact subject.
			if pending := forkspace.RequireNoRebaseInstall(repo, identity); pending != nil {
				if errors.Is(runErr, forkctl.ErrRebaseWaiting) {
					return 1, runErr
				}
				return 1, errors.Join(runErr, pending)
			}
			if pending, err := tasks.PendingForkWorker(repo, identity); err != nil || pending != nil {
				return 1, errors.Join(runErr, err)
			}
			if resume, err := tasks.ResumeForkReview(repo, assignment.Owner, assignment.Task.Item.ID); err != nil || resume {
				return 1, errors.Join(runErr, err)
			}
			// A provider or final-signoff failure is never review authority. If the execution-local
			// queue reached done before the failure surfaced, restore it to in-progress first; then
			// accept only the paused/blocked metadata so the exact generation can resume safely.
			prepareErr := tasks.RestoreFailedForkProjection(repo, assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner)
			var acceptErr error
			if prepareErr == nil {
				var accepted tasks.ProjectionResult
				accepted, acceptErr = tasks.AcceptForkProjection(repo, assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner)
				printForkTaskCopiesDiffer(name, accepted)
			}
			// The pass may have stopped because its agent asked for a host session. The loop's own
			// report knows one task.md; the task has two.
			if runErr == nil && prepareErr == nil && acceptErr == nil {
				if current, ok, err := tasks.CurrentTask(assignment.Task.Root, assignment.Task.Item.ID); err == nil && ok && current.NeedsHost != "" {
					printForkHostWait(repo, name, tasks.QueuedTask{Root: assignment.Task.Root, Item: current}, continueCmd)
				}
			}
			return code, errors.Join(runErr, prepareErr, acceptErr)
		}
		// A parked task is accepted as it is: a blocked projection has no completion to restore, and
		// the restore would unblock a resumed task again.
		result, acceptErr := tasks.AcceptForkProjection(repo, assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner)
		if acceptErr != nil {
			return 1, acceptErr
		}
		printForkTaskCopiesDiffer(name, result)
		if parked && result.State != tasks.StateBlocked {
			return 1, fmt.Errorf("fork %s stopped for a decision, but task %s is %s, not blocked", name, assignment.Task.Item.ID, result.State)
		}
		if parked && landing != nil {
			return code, fmt.Errorf("fork %s needs your decision on %s", name, assignment.Task.Item.ID)
		}
		imported, err := tasks.ImportForkProposals(repo, identity)
		if err != nil {
			return 1, fmt.Errorf("import fork task proposals: %w", err)
		}
		for _, proposal := range imported {
			ui.OK("Added discovered task: %s", proposal.TaskID)
		}
		if parked {
			ui.Note("")
			ui.Note("Fork %s looks for other work while that task waits for your decision.", name)
		}
		if result.State == tasks.StateInProgress {
			return 0, nil
		}
	}
}

// printForkTaskCopiesDiffer is forkctl.PrintForkTaskCopiesDiffer, which coop fork stop prints too.
func printForkTaskCopiesDiffer(name string, results ...tasks.ProjectionResult) {
	forkctl.PrintForkTaskCopiesDiffer(name, results...)
}

// printForkHostWait says a fork's task waits for a host session, and names the two task.md files the
// person may write host results in, the project's and the copy the fork's agent reads, then the
// command that removes needs_host from both. The copy is named from the task's checked assignment,
// never from a folder that happens to be in the fork.
func printForkHostWait(repo, name string, task tasks.QueuedTask, continueCmd string) {
	ui.Note("Fork %s needs a host session before it can resume %s.", name, ui.SafeInline(task.Item.ID))
	ui.Note("  %s", ui.SafeInline(task.Item.NeedsHost))
	project, fork, err := tasks.ForkTaskFiles(repo, task.Root, task.Item.ID)
	if project == "" {
		project = filepath.Join(task.Item.Dir, "task.md")
	}
	ui.Note("  Project task: %s", project)
	if err != nil {
		ui.Note("  Fork copy:    not readable: %s", ui.SafeInline(err.Error()))
	} else {
		ui.Note("  Fork copy:    %s", fork)
	}
	ui.Note("  Write the host results in either file.")
	ui.Note("  Resume:    coop tasks resume %s", ui.SafeInline(task.Item.ID))
	ui.Note("  Continue:  %s", continueCmd)
}

// loopDecisionExit is coop loop's documented exit status for a run that stopped with its work
// blocked on a person's decision and nothing else to do (docs/loop.md, Exit codes).
const loopDecisionExit = 3

// rebaseForkCandidate runs the pass whose agent rebases a reviewed candidate onto the parent branch
// its merge conflicted with, then checks the result. The rebased work lands only after the full
// candidate review the loop gives it next.
func (a *app) rebaseForkCandidate(repo, ws, name string, candidate tasks.ForkCandidate, rebase tasks.ForkCandidateRebase, spec loop.RunSpec, controller forkspace.ExecutionRecord) (int, error) {
	// The branch may have moved since the merge, so the pass rebases onto where the merge's branch is
	// now: the commit the next merge meets, and the one the review then reviews the work from.
	ref := "HEAD"
	if rebase.Branch != "" && rebase.Branch != "HEAD" {
		ref = "refs/heads/" + rebase.Branch
	}
	onto, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("fork %s: cannot resolve the rebase target %s: %w", name, ref, err)
	}
	if !forkspace.ValidObjectID(onto) {
		return 1, fmt.Errorf("fork %s: invalid rebase target %s", name, ref)
	}
	if onto != rebase.Onto {
		refreshed, err := tasks.RefreshForkCandidateRebase(repo, candidate, rebase, onto)
		if err != nil {
			return 1, fmt.Errorf("fork %s: move its rebase to where %s is now: %w", name, rebase.Branch, err)
		}
		rebase = refreshed
	}
	// The parent's commit has to be in the fork's repository for the box to rebase onto it.
	if err := forkspace.GitFetchPinnedContext(context.Background(), repo, ws, rebase.Onto); err != nil {
		return 1, fmt.Errorf("fork %s: fetching the parent into the fork: %w", name, err)
	}
	// A merge commit the branch holds is refused whatever the agent does with it, so no agent runs
	// for it: an agent that keeps the merge only ends in the same refusal.
	merges, err := tasks.MergeCommitsOutside(ws, rebase.Onto, forkspace.GitOut(ws, "rev-parse", "HEAD"))
	if err != nil {
		return 1, fmt.Errorf("fork %s: check its commits for merge commits: %w", name, err)
	}
	if len(merges) > 0 {
		return 1, forkctl.MergeCommitsError(ws, name, rebase.Onto, merges, " No agent ran, and nothing was reviewed or merged.")
	}
	// Git in the box refuses to rebase while a tracked file the box hides reads as modified, so the
	// host rebases such a fork itself. The next turn of the loop checks the result, runs the check
	// pass on it and reviews it in full, as after a rebase made by hand.
	if hides, err := box.TracksHiddenPath(ws, rebase.Onto); err != nil {
		return 1, fmt.Errorf("fork %s: list the tracked files its box hides: %w", name, err)
	} else if hides {
		return rebaseForkOnHost(ws, name, rebase, spec.Continue)
	}
	branch, err := a.prepareForkRebasePass(repo, ws, candidate, rebase, &spec)
	if err != nil {
		return 1, err
	}
	start := forkspace.GitOut(ws, "rev-parse", "--verify", "HEAD")
	if err := forkctl.VerifyRebasedTree(ws, name, start); err != nil {
		return 1, fmt.Errorf("fork %s: finish or abort the pending Git operation before a new private rebase: %w", name, err)
	}
	var installed string
	spec.Rebase.StartHead = start
	spec.Rebase.Publish = func(ctx context.Context, dir, resolved string) error {
		if err := checkForkRebase(repo, dir, name, resolved, candidate, rebase, spec.Continue, true); err != nil {
			return err
		}
		if err := a.forkctl().InstallRebase(ctx, repo, controller, candidate, rebase, start, dir, resolved); err != nil {
			return err
		}
		installed = resolved
		return nil
	}
	reported := ""
	spec.Rebase.Report = func(checks string) { reported = checks }
	if code, err := a.forkLoopPass(spec); err != nil || code != 0 {
		return code, err
	}
	head := forkspace.GitOut(ws, "rev-parse", "--verify", "HEAD")
	if installed != "" && installed != head {
		return 1, fmt.Errorf("fork %s moved after its rebase, rerun the loop to check its current commit", name)
	}
	if err := checkForkRebase(repo, ws, name, head, candidate, rebase, spec.Continue, true); err != nil {
		return 1, err
	}
	// The review of the rebased tree gets the checks the pass ran on it, which the tasks' own
	// handoffs, older than the conflict resolution, cannot give.
	if reported != "" {
		if err := tasks.RecordForkCandidateRebaseVerification(repo, candidate, rebase, forkspace.GitOut(ws, "rev-parse", head+"^{tree}"), reported); err != nil {
			return 1, fmt.Errorf("fork %s: keep the rebase pass's checks for its review: %w", name, err)
		}
	}
	_ = forkspace.SetWorkspaceBase(ws, rebase.Onto) // display only, as after a merge's own rebase
	ui.Note("Fork %s is rebased onto %s; its work is reviewed again before it can merge.", name, branch)
	return 0, nil
}

// rebaseForkOnHost rebases a fork whose box hides a file Git tracks onto rebase.Onto on the host
// (forkctl.RebaseOnHost), so no agent runs. A conflict goes to the person: the rebase is aborted and
// the fork stays as it was, with its rebase request open.
func rebaseForkOnHost(ws, name string, rebase tasks.ForkCandidateRebase, continueCmd string) (int, error) {
	branch := rebase.Branch
	if branch == "" || branch == "HEAD" {
		branch = "the parent branch"
	}
	branch = ui.SafeInline(branch)
	conflicts, err := forkctl.RebaseOnHost(ws, name, rebase.Onto, continueCmd)
	var refusal *ui.UsageError
	if errors.As(err, &refusal) {
		return 1, err // drawn as it is
	} else if err != nil {
		return 1, fmt.Errorf("fork %s: rebase onto %s on the host: %w", name, branch, err)
	}
	if len(conflicts) > 0 {
		return 1, forkctl.HostRebaseConflictError(ws, name, branch, rebase.Onto, conflicts, continueCmd)
	}
	_ = forkspace.SetWorkspaceBase(ws, rebase.Onto) // display only, as after a merge's own rebase
	ui.Note("")
	ui.Note("Fork %s's box hides files Git tracks, so co:op rebased it onto %s (%s) on the host; no agent ran.", name, branch, rebase.Onto[:12])
	return 0, nil
}

// prepareForkRebasePass fills in what a rebase or check pass of the fork's loop needs: the candidate's
// task queues, which the box mounts, and the rebase itself. It returns the parent branch in words.
func (a *app) prepareForkRebasePass(repo, ws string, candidate tasks.ForkCandidate, rebase tasks.ForkCandidateRebase, spec *loop.RunSpec) (string, error) {
	for _, assignment := range candidate.Assignments {
		queueRel, err := tasks.ProjectionQueueRel(ws, assignment.Index.Projection)
		if err != nil {
			return "", err
		}
		spec.Queues = append(spec.Queues, queueRel)
	}
	branch := rebase.Branch
	if branch == "HEAD" {
		branch = "the parent branch"
	}
	gate, err := a.forkctl().MergeGateCommand(repo)
	if err != nil {
		return "", err
	}
	spec.Rebase = &loop.RebaseSpec{Branch: spec.ForkName, Onto: rebase.Onto, ParentBranch: branch, Gate: gate,
		Changed: rebase.Cause == tasks.RebaseCauseChanged}
	return branch, nil
}

// checkForkRebaseTree runs one check-only pass over a finished rebase that no pass of the loop
// reported checks for, such as one a person made by hand: its agent runs the merge gate and
// `git diff --check` and reports them, changing nothing. The host refuses the pass if HEAD or the
// tree moved, so the checks it keeps are of exactly the tree the review then reads; they reach the
// reviewer as the agent's claims, never as checks Coop ran. A pass that reports nothing leaves the
// review to judge the handoffs alone.
func (a *app) checkForkRebaseTree(repo, ws, name string, candidate tasks.ForkCandidate, rebase tasks.ForkCandidateRebase, head string, spec loop.RunSpec) (int, error) {
	if err := forkctl.VerifyRebasedTree(ws, name, head); err != nil {
		return 1, err
	}
	tree, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return 1, err
	}
	if _, err := a.prepareForkRebasePass(repo, ws, candidate, rebase, &spec); err != nil {
		return 1, err
	}
	reported := ""
	spec.Rebase.CheckOnly = true
	spec.Rebase.CheckHead = head
	spec.Rebase.Report = func(checks string) { reported = checks }
	if code, err := a.forkLoopPass(spec); err != nil || code != 0 {
		return code, err
	}
	if forkspace.GitOut(ws, "rev-parse", "HEAD") != head || forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}") != tree ||
		forkctl.CheckRebase(ws, name, rebase.Onto) != forkctl.RebaseFinished {
		cause := "The check pass may only run checks, but the branch " + name + " is no longer exactly the rebased commit " + head[:12] + ", clean."
		if forkspace.GitOut(ws, "rev-parse", "HEAD") == head && forkspace.GitOut(ws, "symbolic-ref", "--quiet", "--short", "HEAD") == name {
			// Only the work tree changed: most likely the gate itself writes to tracked files. Every
			// rerun would end the same way, so say what to change.
			cause = "The check pass left tracked files of " + name + " changed, which a gate that writes to files git tracks does. co:op keeps checks only of the exact, clean rebased tree, so every run ends here until the gate writes its output only to ignored paths (or the agent stops editing)."
		}
		return 1, ui.CommandFailed("Fork "+name+" changed during its rebase check", cause+" Nothing was reviewed or merged.",
			[2]string{forkctl.GoBackLabel(ws, "Go back to the rebased commit:"), forkctl.GoBackCommand(ws, "checkout", "-f", "-B", name, head)}, forkctl.ForkGitDrivers,
			[2]string{"Then check and review it:", spec.Continue},
			[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
	}
	if err := forkctl.VerifyRebasedTree(ws, name, head); err != nil {
		return 1, fmt.Errorf("fork %s changed during its rebase check. Nothing was reviewed or merged. %w", name, err)
	}
	if reported != "" {
		if err := tasks.RecordForkCandidateRebaseVerification(repo, candidate, rebase, tree, reported); err != nil {
			return 1, fmt.Errorf("fork %s: keep the rebase check's results for its review: %w", name, err)
		}
	}
	return 0, nil
}

// checkForkRebase is the host's check of a rebase, before anything of it reaches a review: the
// rebase finished, left commits of the fork's own, and kept every Coop-Task binding of the reviewed
// commits exactly, none dropped, doubled, moved to another task or added for one. afterPass says this
// loop's rebase pass just ran it; otherwise it finished before, by hand or before a crash.
func checkForkRebase(repo, ws, name, head string, candidate tasks.ForkCandidate, rebase tasks.ForkCandidateRebase, continueCmd string, afterPass bool) error {
	back := forkctl.GoBackCommand(ws, "reset", "--hard", candidate.Head)
	discard := [2]string{"Or discard its work:", "coop fork rm " + name + " --force"}
	switch forkctl.CheckRebase(ws, name, rebase.Onto) {
	case forkctl.RebaseUnfinished:
		return ui.CommandFailed("Fork "+name+" is not rebased yet",
			"Its agent ended without a finished rebase onto "+rebase.Onto[:12]+": the branch "+name+" must be checked out, clean, with no rebase in progress, and build on that commit. Nothing was reviewed or merged.",
			[2]string{"Try again:", continueCmd}, discard)
	case forkctl.RebaseEmpty:
		return forkctl.EmptyRebaseError(ws, name, candidate, rebase.Onto)
	case forkctl.RebaseShallow:
		return forkctl.RefuseShallowFork(ws, name)
	case forkctl.RebaseMerges:
		merges, _ := tasks.MergeCommitsOutside(ws, rebase.Onto, forkspace.GitOut(ws, "rev-parse", "HEAD"))
		tail := " Nothing was reviewed or merged."
		if afterPass {
			tail = " The rebase pass kept a merge, so nothing was reviewed or merged."
		}
		return forkctl.MergeCommitsError(ws, name, rebase.Onto, merges, tail)
	}
	if err := forkctl.VerifyRebasedTree(ws, name, head); err != nil {
		return err
	}
	problems, dropped, err := forkctl.OwnRebaseProblems(ws, candidate, rebase.Onto, head)
	if err != nil {
		return fmt.Errorf("fork %s: check the rebased commits' task bindings: %w", name, err)
	}
	// A task's commit the parent already has drops out of any rebase: going back and rebasing again
	// only drops it again, so the way on is a person's. Only a skipped commit whose own task lost a
	// commit counts; the request then says so, so merge, ls and the next loop agree without another
	// agent run.
	if len(problems) > 0 {
		if len(dropped) > 0 {
			if err := tasks.MarkForkCandidateRebaseSkipped(repo, candidate, rebase); err != nil {
				return fmt.Errorf("fork %s: record the skipped commit: %w", name, err)
			}
			return forkctl.SkippedCommitError(ws, name, candidate, rebase, dropped, " Nothing was reviewed or merged.", true)
		}
	}
	if len(problems) > 0 {
		return ui.CommandFailed("Fork "+name+"'s rebase changed which commits belong to its tasks",
			strings.Join(problems, "\n")+"\nNothing was reviewed or merged.",
			[2]string{forkctl.GoBackLabel(ws, "Go back to the reviewed commit:"), back}, forkctl.ForkGitDrivers,
			[2]string{"Then rebase again:", continueCmd}, discard)
	}
	return nil
}

// forkLoopPass runs the loop engine once for the fork scheduler: one assigned task, the review of
// the fork's whole candidate, or the rebase of that candidate after its merge conflicted.
func (a *app) forkLoopPass(spec loop.RunSpec) (int, error) {
	if a.forkLoopRun != nil {
		return a.forkLoopRun(spec)
	}
	return a.loopctl().Run(spec)
}

func importedForkTask(proposals []tasks.ImportedForkProposal) bool {
	for _, proposal := range proposals {
		if proposal.Kind == tasks.ForkProposalTask {
			return true
		}
	}
	return false
}

// forkCanonicalQueues is the project queues a fork loop schedules from, in the order coop loop takes
// them: each --tasks queue as given (overrides), else the project's own queues in project.yaml order.
// A queue whose open tasks cannot be read is refused; a finished task nobody can read is not work a
// fork takes, and coop tasks lint reports it.
func forkCanonicalQueues(repo string, overrides []string) ([]string, error) {
	if len(overrides) > 0 {
		var roots []string
		for _, override := range overrides {
			root, err := filepath.Abs(override)
			if err != nil {
				return nil, err
			}
			root = filepath.Clean(root)
			if _, err := os.Lstat(root); err != nil {
				return nil, ui.InvalidOptionValue(override, "--tasks", "coop fork", "It is not a task queue.", forkTasksExample)
			}
			if _, err := tasks.ReadOpenTaskTree(root); err != nil {
				return nil, ui.CommandFailed(fmt.Sprintf("Cannot read the task queue %q", override), safeErrorText(err))
			}
			if !slices.Contains(roots, root) { // a queue named twice is still one queue
				roots = append(roots, root)
			}
		}
		return roots, nil
	}
	rels, err := project.TaskDirs(repo)
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, rel := range rels {
		root := filepath.Join(repo, rel)
		if _, err := os.Lstat(root); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		if _, err := tasks.ReadOpenTaskTree(root); err != nil {
			return nil, err
		}
		roots = append(roots, filepath.Clean(root))
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no canonical task queue found (%s) — run 'coop init' or pass --tasks", strings.Join(rels, ", "))
	}
	return roots, nil
}

func blockedForkAssignments(assignments []tasks.LocatedForkAssignment) []tasks.LocatedForkAssignment {
	var blocked []tasks.LocatedForkAssignment
	for _, assignment := range assignments {
		if assignment.Record.Fork != nil && assignment.Record.Fork.Phase == tasks.ForkAssignmentBlocked {
			blocked = append(blocked, assignment)
		}
	}
	return blocked
}

// queuesInsideProject reports whether coop tasks --tasks takes every queue: it refuses one outside
// the project, as tasks.TaskQueues does.
func queuesInsideProject(repo string, queues []string) bool {
	for _, queue := range queues {
		rel, err := box.RepoRelative(repo, queue)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return true
}

// forkDecisionStep says what one task a stopped fork waits on still needs, and the command that gives
// it; answered reports that only the unblock is left. Coop takes the answer from the project's
// decision.md alone, and writing it there does not send the task back by itself. An answer in the
// fork's own copy, which the fork's box can change too, is named so the person sends it from the
// project instead.
func forkDecisionStep(repo, fork string, assignment tasks.LocatedForkAssignment) (step string, answered bool) {
	unblock := "coop tasks unblock " + ui.SafeInline(assignment.Item.ID)
	if answered, err := tasks.DecisionAnswered(assignment.Item.Dir); err == nil && answered {
		return "Answered · finish it: " + unblock, true
	}
	if answered, err := tasks.ForkCopyAnswered(repo, assignment); err == nil && answered {
		return "Answered only in fork " + fork + "'s copy · send it from the project: " + unblock + ` "<answer>"`, false
	}
	return "Needs your answer: " + unblock + ` "<answer>"`, false
}

// forkRunsFiltered is the network mode a new fork's first run would use, as far as can be told before
// it exists: anything uncertain answers no, and the launch itself then decides.
func (a *app) forkRunsFiltered(repo string, invocation *egress.Mode) bool {
	if mode := invocation; mode != nil {
		return *mode == egress.Filtered
	}
	access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
	return err == nil && access.Mode == egress.Filtered
}

// preflightForkLoop admits a detached fork loop's box the way its worker's loop will, on a copy of
// the configuration, and lets the capture go. Network access or build files no person approved are
// refused in the terminal, before a worker starts, and build files a person approved are built here.
// It grants nothing: the worker admits again, and a capture never crosses to it.
func (a *app) preflightForkLoop(spec box.RunSpec, network networkFlags) error {
	capture, err := box.AdmitNetwork(a.cfg.Clone(), a.rt, spec, network.admission())
	if err != nil {
		return err
	}
	return capture.Close()
}

func checkUnusedForkName(repo, name string) error {
	_, found, err := forkspace.ReadGeneration(repo, name)
	if err != nil || found || !forkspace.WorkspaceGone(repo, name) {
		return errors.Join(fmt.Errorf("fork %q already exists or is unavailable. Choose another name", name), err)
	}
	return nil
}

// Under the lifecycle lock, before any recovery or creation. A name may now belong
// to a replacement, or review may have frozen the original fork's assignments.
func checkTaskGeneration(repo string, identity forkspace.Identity) error {
	if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
		return fmt.Errorf("fork %q changed since planning: %w", identity.Name, err)
	}
	if _, found, err := tasks.ReadForkCandidateRoundStatus(repo, identity); err != nil {
		return err
	} else if found {
		return fmt.Errorf("fork %q can no longer take tasks. Choose a new fork", identity.Name)
	}
	return nil
}
