package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop init` — the first thing a person runs, and the one command whose whole job is to leave a
// project in a state its owner recognises. Everything it writes is no-clobber, every question has
// a safe default, and nothing it says claims a step it did not take.

// initInput is the narrow test seam ui.confirmInput already establishes for the same problem: a
// first-run question can only be answered from the terminal coop detected, and no test has one.
// nil — which it always is outside this package's own tests — means the real path, os.Stdin gated
// by IsTerminal, so an interactive person's behavior is unchanged. It is the only way the complete
// first-run transcripts are reachable as byte-exact fixtures.
var initInput io.Reader

// askTerminal returns the reader for init's questions, and for the confirmations of coop down and
// coop fork --fresh, and false when there is nobody to ask.
func askTerminal() (*bufio.Scanner, bool) {
	if initInput != nil {
		return bufio.NewScanner(initInput), true
	}
	if !ui.IsTerminal(os.Stdin) {
		return nil, false
	}
	// ONE reader for every first-run question: a second bufio.Scanner over the same stdin buffers
	// past its own line and eats the next prompt's answer.
	return bufio.NewScanner(os.Stdin), true
}

// listOption describes a closed-list option completely enough both to VALIDATE a value and to
// EXPLAIN a rejection — the accepted tokens, the sentinel that must stand alone, the owning command
// and one representative example. The refusals below are that data handed to the shared renderer,
// not per-option sentences.
type listOption struct {
	flag     string   // "--agents"
	command  string   // the full owning command path, "coop init"
	example  string   // a valid invocation to show when the value was missing or wrong
	valid    []string // the tokens the parser really accepts
	sentinel string   // a value that must be used alone ("all", "none")
	expand   []string // what the sentinel selects
}

// parse normalizes and de-duplicates a comma/space-separated value against the option's closed
// list. The sentinel must stand alone and maps to expand ("none" → nil; "all" → every agent).
func (o listOption) parse(value string) ([]string, error) {
	tokens := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return r == ',' || r == ' ' })
	if slices.Contains(tokens, o.sentinel) {
		if len(tokens) != 1 {
			return nil, ui.StandaloneValue(o.sentinel, o.flag, o.command)
		}
		return slices.Clone(o.expand), nil
	}
	var out []string
	for _, token := range tokens {
		if !slices.Contains(o.valid, token) {
			return nil, ui.InvalidOptionValue(token, o.flag, o.command, o.choices(), o.example)
		}
		if !slices.Contains(out, token) {
			out = append(out, token)
		}
	}
	return out, nil
}

// choices is the cause line for a rejected value: the tokens the parser really accepts, read as a
// sentence, so the reader does not have to guess the spelling of the one they wanted.
func (o listOption) choices() string {
	return "Choose " + ui.List(append(slices.Clone(o.valid), o.sentinel), "or") + "."
}

// initServices and initAgents are `coop init`'s closed-list options, and initOptions the full set a
// correction may suggest — one description each, read by both the parser and its refusals.
var (
	initServices = listOption{
		flag: "--services", command: "coop init", example: "coop init --services postgres,redis",
		valid: scaffold.ComposeServices, sentinel: "none",
	}
	initOptions = []string{"--stack", "--services", "--agents"}
)

func initAgentsOption() listOption {
	names := agents.Scaffoldable()
	return listOption{
		flag: "--agents", command: "coop init", example: "coop init --agents claude,codex",
		valid: names, sentinel: "all", expand: names,
	}
}

// scaffoldAgentSet resolves the implicit per-agent dirs from agents with any signed-in account.
// Empty means .agent/ only; a box synthesizes a missing agent's skills from the shared source on
// demand.
func scaffoldAgentSet(cfg *config.Config) []string {
	var out []string
	for _, name := range box.SignedInAgents(cfg) {
		if ag, ok := agents.Get(name); ok && ag.Scaffold().Project.Dir != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func (a *app) cmdInit(args []string) (int, error) {
	// --check-tools sets nothing up: it is a command of its own, with its own options (init_tools.go).
	if slices.Contains(args, "--check-tools") {
		return a.cmdInitCheckTools(args)
	}
	stack := ""
	var services []string
	servicesSet, servicesChooser := false, false
	var agentDirs []string
	agentsSet := false
	// --plan and --apply are the setup preview another program drives; see init_plan.go.
	var preview initPreview
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--sign":
			preview.sign = true
			continue
		case "--commit-changes":
			preview.commitChanges = true
			continue
		case "--plan":
			preview.plan = true
			continue
		case "--check":
			preview.readiness = true
			continue
		case "--json":
			preview.json = true
			continue
		case "--git-init":
			preview.gitInit = true
			continue
		case "--pin-tools":
			preview.pinTools = true
			continue
		case "--add-instructions":
			preview.addInstructions = true
			continue
		case "--tool-versions":
			preview.toolVersions = true
			continue
		}
		// --commit takes an optional digest, so it is read before the shared parser, as a bare
		// --services is: --commit= is a missing value.
		if args[i] == "--commit" {
			preview.commit = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				preview.commitDigest = args[i+1]
				i++
			}
			continue
		}
		if v, ok := strings.CutPrefix(args[i], "--commit="); ok {
			if v == "" {
				return 2, ui.MissingOptionValue("--commit", "coop init", "coop init --commit <digest> --json")
			}
			preview.commit, preview.commitDigest = true, v
			continue
		}
		if v, n, ok, e := ui.FlagValue(args, i, "--apply"); ok {
			if e != nil {
				return 2, ui.MissingOptionValue("--apply", "coop init", "coop init --apply <digest> --json")
			}
			preview.apply = v
			i += n - 1
			continue
		}
		// A bare --services opens the chooser; --services= is a missing value, not a chooser.
		// The two have to stay distinguishable, so this flag is read before the shared parser.
		if args[i] == "--services" && (i+1 >= len(args) || strings.HasPrefix(args[i+1], "-")) {
			servicesSet, servicesChooser = true, true
			continue
		}
		if v, n, ok, e := ui.FlagValue(args, i, "--stack"); ok {
			if e != nil {
				return 2, ui.MissingOptionValue("--stack", "coop init", "coop init --stack asdf")
			}
			// asdf is the one stack Coop builds a box from. Any other value is a bad argument,
			// refused like a bad --agents or --services value before init looks at the project.
			if v != "" && v != "asdf" {
				return 2, ui.InvalidOptionValue(v, "--stack", "coop init", "Choose asdf.", "coop init --stack asdf")
			}
			stack = v
			i += n - 1
			continue
		}
		if v, n, ok, e := ui.FlagValue(args, i, "--services"); ok {
			if e != nil {
				return 2, ui.MissingOptionValue("--services", "coop init", "coop init --services postgres")
			}
			services, e = initServices.parse(v)
			if e != nil {
				return 2, e
			}
			servicesSet = true
			i += n - 1
			continue
		}
		if v, n, ok, e := ui.FlagValue(args, i, "--agents"); ok {
			initAgents := initAgentsOption()
			if e != nil { // the list is required: say so with a valid example, not a bare "needs a value"
				return 2, ui.MissingOptionValue(initAgents.flag, initAgents.command, initAgents.example)
			}
			agentDirs, e = initAgents.parse(v)
			if e != nil {
				return 2, e
			}
			agentsSet = true
			i += n - 1
			continue
		}
		// An unknown token is a typo — error before doing any scaffold work, rather than
		// silently ignoring it and acting as if a flag were never passed.
		return 2, extraArgErr(args[i], "coop init", "coop init [<options>]", initOptions)
	}
	if err := preview.check(servicesChooser, stack != "" || servicesSet || agentsSet); err != nil {
		return 2, err
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if preview.commit {
		return a.initCommit(repo, preview)
	}
	if preview.active() {
		if !agentsSet {
			agentDirs = scaffoldAgentSet(a.cfg)
		}
		return a.initPreview(repo, preview, initChoices{stack: stack, agentDirs: agentDirs, services: services, gitInit: preview.gitInit, pinTools: preview.pinTools, addInstructions: preview.addInstructions})
	}
	// `coop init --services` on its own is a request to ADD services to a project that already
	// exists. It writes nothing else, asks nothing else, and starts nothing.
	addToProject := servicesSet && scaffold.Initialized(repo)
	if addToProject && stack == "" && !agentsSet && !preview.addInstructions {
		return a.addServices(repo, services, servicesChooser)
	}
	// With --stack or --agents as well, the re-init below honors those, but every write it makes
	// is no-clobber, so it could never add a service: the services are added afterwards, exactly
	// as --services alone adds them. --services none has nothing to add.
	addServicesAfter := addToProject && (len(services) > 0 || servicesChooser)
	requestedServices := services
	if addServicesAfter {
		services = nil
	}
	// A re-init asks neither of the questions below. Every scaffold write is no-clobber, so on an already-initialized repo
	// an answer to either prompt below could not take effect — and `coop init` is run from inside a
	// repo often enough (after a coop upgrade, or just from a subdirectory) that interrogating the
	// user each time is pure friction. --services / --stack still work explicitly.
	already := scaffold.Initialized(repo)
	// A --stack coop can't honor is refused before it says a word or asks a question: nothing is
	// worse than answering three prompts and then being told the flag was wrong.
	if err := scaffold.CheckStack(repo, stack); err != nil {
		// Without --stack, the only refusal is a .tool-versions coop cannot read, and that is the
		// file's problem whichever stack was asked for.
		var unreadable scaffold.ToolVersionsUnreadable
		if stack == "" || errors.As(err, &unreadable) {
			rerun := "coop init"
			if stack != "" {
				rerun += " --stack " + stack
			}
			return 1, initFailed("Could not read .tool-versions", sentence(firstLine(err)),
				"Make .tool-versions a readable regular file of at most 1 MiB, or a link to one inside the project, then run "+rerun+" again.",
				"No files were changed.")
		}
		return 1, initFailed("Could not use --stack "+stack, sentence(firstLine(err)),
			"Add the tool versions this project needs, then run coop init --stack "+stack+".")
	}
	// A .gitignore init could not edit stops it here, before it writes anything, rather than after
	// it has created half of the project's files.
	if err := scaffold.CheckGitignore(repo); err != nil {
		if refused := initUnreadableCoopignore(err, "coop init", "No files were changed."); refused != nil {
			return 1, refused
		}
		return 1, initFailed("Could not update .gitignore", sentence(firstLine(err)), initFix(err),
			"No files were changed.")
	}
	// One reader for every question this run may ask (askTerminal says why). Nobody can answer a
	// bare --services chooser without a terminal, so it is refused rather than read as "none".
	ask, atTerminal := askTerminal()
	if servicesChooser && !atTerminal {
		return 2, servicesNeedATerminal()
	}
	// --add-instructions is the one edit init makes to a file the project wrote, so the person
	// sees the exact text and says yes first. A file Coop will not edit stops the run before it
	// writes anything, with the reason and the text to add by hand.
	var instructions scaffold.InstructionsProposal
	if preview.addInstructions {
		instructions = scaffold.ProposeInstructions(repo)
		if instructions.Reason != "" {
			return 1, instructionsRefused(instructions)
		}
		if instructions.Add && !atTerminal {
			return 2, &ui.UsageError{
				Headline: "Adding instructions to AGENTS.md requires a terminal",
				Rows:     [][2]string{{"Preview:", "coop init --plan --json --add-instructions"}, {"Help:", ui.HelpCommand("coop init")}},
			}
		}
	}
	// Outside Git nothing Coop sets up can be used: the loop, forks and commit checks all need a
	// repository. A terminal is asked whether to create one; without a terminal nobody can answer,
	// so init stops before it writes anything instead of reporting a project nothing can run.
	_, inGit, gitErr := forkspace.RepositoryRoot(repo)
	outsideGit := gitErr == nil && !inGit
	if outsideGit {
		if _, err := exec.LookPath("git"); err != nil {
			return 1, gitNotInstalled("coop init")
		}
	}
	if outsideGit && !atTerminal {
		return 1, notAGitRepository()
	}
	// Detect the repo's stack(s) for the commit gate; if nothing's detected and we're at a
	// terminal, ask rather than guess — coop never imposes a check the repo doesn't use.
	langs := scaffold.DetectStacks(repo)
	if !already {
		ui.Note("Setting up co:op")
	}
	// Git first, and only with an explicit yes: the tracked hooks below need a repo to point
	// core.hooksPath at, and a piped or declining run must never have one created behind its back.
	// It is asked on every run until the folder is in Git, even where an earlier run left files.
	if outsideGit {
		if err := askGitInit(ask, repo); err != nil {
			return 1, err
		}
	}
	if !already && atTerminal {
		if len(langs) == 0 {
			langs = promptGateLangs(ask, scaffold.ToolProbes(repo))
		}
		// Sibling services (db/redis) are opt-in — coop doesn't add a compose file a project may
		// not want. Ask at a terminal unless --services named them; a bare --services asks too.
		if !servicesSet || servicesChooser {
			services = promptServices(ask)
		}
	}
	offeredInstructions := instructions.Add
	replacedInstructions := instructions.Replaces != ""
	addedInstructions := offeredInstructions && confirmInstructions(ask, instructions)
	if !addedInstructions {
		instructions = scaffold.InstructionsProposal{}
	}
	// Setup keeps a Dockerfile that is there, so an earlier co:op's recipe goes only on a yes. Without
	// one, a notice in the result gives the commands.
	if atTerminal && scaffold.DockerfileOutdated(repo) {
		if err := a.offerDockerfile(ask, repo); err != nil {
			return 1, setupFailure(repo, err)
		}
	}
	// Without an explicit --agents list, scaffold dirs for the signed-in agents. Others aren't
	// clutter you delete later — a box synthesizes a missing agent's skills from the repo's shared
	// source on demand.
	if !agentsSet {
		agentDirs = scaffoldAgentSet(a.cfg)
	}
	done, err := a.scaffoldProject(repo, initChoices{deferHooks: true, stack: stack, langs: langs, agentDirs: agentDirs, services: services, instructions: instructions})
	if errors.Is(err, scaffold.ErrInstructionsChanged) {
		return 1, initFailed("Could not add co:op's instructions to AGENTS.md", "AGENTS.md changed after the preview.",
			"Run coop init --add-instructions again to preview the file as it is now.", "AGENTS.md was not changed.")
	}
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	done.notices, err = box.FinishSetup(context.Background(), repo, langs, done.notices, true)
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	notices, subs, registered, unregistered := done.notices, done.folders.Subprojects, done.registered, done.unregistered
	if err := a.writeMCPStub(); err != nil {
		return 1, setupFailure(repo, err)
	}
	// Every launch refuses a project file that does not load, so nothing below would be true of it: not
	// its network access, and not the next steps.
	if _, err := project.Load(repo); err != nil {
		return 1, initFailed("No box can start here until "+project.File+" is fixed", safeErrorText(err),
			"Fix the file, then run coop init again.", "Missing project files were added, and existing files were kept.")
	}
	// One result, not a ledger: what this project now is, what a box may reach, and only the
	// actions its ACTUAL state still needs.
	if already {
		if outsideGit {
			// Git was just created at the question above, and the result is a paragraph of its own.
			ui.Note("")
		}
		ui.OK("co:op project updated")
		ui.Note("  %s: existing files kept, missing files added", repo)
		if len(registered) > 0 {
			// A box can name the member folders, so anything in a name that would act on the
			// terminal is shown escaped.
			ui.Note("  Task queues registered: %s", ui.SafeInline(strings.Join(registered, ", ")))
		}
		reportInstructions(preview.addInstructions, offeredInstructions, addedInstructions, replacedInstructions)
	} else {
		// One blank line between the questions (or the header, when nobody was asked) and the
		// result, so a first run reads as two paragraphs rather than one wall.
		ui.Note("")
		ui.OK("co:op project created")
		ui.Note("  %s", initSharedLine(agentDirs, len(subs) > 0))
		if len(subs) > 0 {
			// A box can name the member folders, so they are shown escaped.
			ui.Note("  Subprojects, each with its own task queue: %s", ui.SafeInline(strings.Join(subs, ", ")))
		}
		if len(langs) > 0 {
			ui.Note("  Formatting checked before every commit: %s", strings.Join(langs, ", "))
		}
		if len(services) > 0 {
			ui.Note("  Services for agents to use: %s", strings.Join(services, ", "))
		}
		reportInstructions(preview.addInstructions, offeredInstructions, addedInstructions, replacedInstructions)
		// Say once what a filtered box can reach, in the terms a newcomer arrives with: their
		// agents keep working, everything else waits for them. New project files select filtered.
		ui.Note("")
		ui.Note("Network access is filtered.")
		if reach := initProviderLine(agentDirs); reach != "" {
			ui.Note("%s", reach)
			ui.Note("Other network traffic is blocked until you approve rules allowing it.")
		} else {
			ui.Note("Network traffic is blocked until you approve rules allowing it.")
		}
	}
	if len(unregistered) > 0 {
		ui.Note("")
		verb := "need"
		if len(unregistered) == 1 {
			verb = "needs"
		}
		warnBlock(fmt.Sprintf("%s still %s to be registered", countWord(len(unregistered), "task queue"), verb),
			project.File+" uses a subprojects list co:op could not update safely.",
			fmt.Sprintf("Add %s to subprojects in %s.", ui.SafeInline(ui.List(unregistered, "and")), project.File))
	}
	for _, notice := range notices {
		ui.Note("")
		// A notice can quote core.hooksPath, which a box can set.
		warnBlock(notice.Headline, ui.SafeInline(notice.Reason), notice.Action)
	}
	a.reportUnfilteredRuntime(repo)
	reportDockerSetup(repo)
	reportOtherTools(repo, done.folders, langs)
	for _, g := range initActions(a.cfg, repo, langs, services, agentDirs, !already) {
		g.print()
	}
	a.netPendingNotice(repo) // only when the project's access settings are not approved
	if addServicesAfter {
		ui.Note("")
		return a.addServices(repo, requestedServices, servicesChooser)
	}
	return 0, nil
}

// confirmInstructions prints the section --add-instructions would append to AGENTS.md, every line
// of it, and adds it only on an explicit yes. Enter, any other answer and a closed stdin all
// decline, and a declined file is not touched. Where the file holds the section another Coop
// version added, it prints that section against the new one, line by line, and asks to replace it.
func confirmInstructions(ask *bufio.Scanner, p scaffold.InstructionsProposal) bool {
	lines := strings.Split(strings.TrimRight(p.Text, "\n"), "\n")
	ui.Note("")
	ui.Note("%s", ui.Bold("co:op's instructions for AGENTS.md"))
	if p.Replaces != "" {
		diff, removed, added := ui.LineDiff(strings.Split(p.Replaces, "\n"), lines)
		ui.Note("  Placement: in place of the section another co:op version added")
		ui.Note("  Your text: unchanged")
		ui.Note("  Lines: %d removed (-), %d added (+)", removed, added)
		ui.Note("")
		for _, line := range diff {
			// The old section is the project file's text, which a box can write.
			ui.Note("%s", ui.SafeInline(line))
		}
		answer, ok := askOneOK(ask, "\nReplace the section in AGENTS.md? [y/N]: ")
		return ok && ui.ConfirmationResponse(answer, false)
	}
	ui.Note("  Placement: after the last line of AGENTS.md")
	ui.Note("  Your text: unchanged")
	ui.Note("")
	for _, line := range lines {
		ui.Note("  %s", line)
	}
	answer, ok := askOneOK(ask, fmt.Sprintf("\nAdd these %d lines to AGENTS.md? [y/N]: ", len(lines)))
	return ok && ui.ConfirmationResponse(answer, false)
}

// reportInstructions is the result row of --add-instructions, under the result headline.
func reportInstructions(asked, offered, added, replaced bool) {
	switch {
	case added && replaced:
		ui.Note("  AGENTS.md: co:op's instructions updated")
	case added:
		ui.Note("  AGENTS.md: co:op's instructions added after your text")
	case offered:
		ui.Note("  AGENTS.md: not changed")
	case asked:
		ui.Note("  AGENTS.md: co:op's instructions already present")
	}
}

// instructionsRefused stops coop init --add-instructions on an AGENTS.md Coop will not edit, before
// anything is written: why, then the whole section for the person to review and add by hand.
func instructionsRefused(p scaffold.InstructionsProposal) error {
	actions := []string{"No files were changed.", "", "Text to review and add to AGENTS.md yourself:", ""}
	actions = append(actions, strings.Split(strings.TrimRight(p.Text, "\n"), "\n")...)
	// A reason can name a path .coopignore hides, which a box can choose.
	return initFailed("Could not add co:op's instructions to AGENTS.md", ui.SafeInline(p.Reason), actions...)
}

// reportUnfilteredRuntime says up front when this machine's runtime cannot run the project's
// filtered networking: the first coop claude would otherwise be refused (checkFilteredRuntime).
// Keep the project's policy intact. Leave a missing runtime to the install steps and coop doctor.
func (a *app) reportUnfilteredRuntime(repo string) {
	pj, err := project.Load(repo)
	if err != nil || pj.Box.Egress != "filtered" {
		return
	}
	rt := a.rt
	if !a.rtSet {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if rt, err = runtime.DetectContext(ctx, a.cfg.RuntimeName); err != nil {
			return
		}
	}
	if rt.SupportsFilteredNetwork() {
		return
	}
	ui.Note("")
	if err := rt.AppleUnsupported(); err != nil {
		warnBlock(runtimeTitle(rt.Name)+" isn't ready for filtered networking",
			"This project filters network access. "+sentence(firstLine(err)))
		return
	}
	warnBlock(runtimeTitle(rt.Name)+" isn't ready for filtered networking",
		"This project filters network access.",
		"Start Docker or run container system start on a supported Mac. Then run coop doctor.")
}

// setupFailure reports a scaffold that stopped partway. The writes it already made are real files
// on disk, so it says so: claiming a rollback that did not happen is worse than the partial state.
func setupFailure(repo string, err error) error {
	if refused := initUnreadableCoopignore(err, "coop init", "Files already created have been kept."); refused != nil {
		return refused
	}
	// The reason can name a folder a box created, so anything in it that would act on the terminal
	// is shown escaped.
	return initFailed("Could not finish co:op setup", sentence(ui.SafeInline(pathReason(repo, "create", err))),
		initFix(err), "Files already created have been kept.")
}

// initFailed is a coop init failure in the block every command's returned failure uses
// (ui.CommandFailed): a blank line, the headline, the cause, then each action as a plain row.
func initFailed(headline, cause string, actions ...string) error {
	rows := make([][2]string, 0, len(actions))
	for _, action := range actions {
		rows = append(rows, [2]string{"", action})
	}
	return ui.CommandFailed(headline, cause, rows...)
}

// initUnreadableCoopignore is reportUnreadableCoopignore drawn like init's other failures.
func initUnreadableCoopignore(err error, rerun, kept string) error {
	var unreadable box.UnreadableCoopignore
	if !errors.As(err, &unreadable) {
		return nil
	}
	headline, reason, fix := unreadableCoopignoreBlock(unreadable, rerun)
	actions := []string{fix}
	if kept != "" {
		actions = append(actions, kept)
	}
	return initFailed(headline, reason, actions...)
}

// initFix is the action after coop init refused a path. A file .coopignore hides from the box is
// fixed by no longer hiding it; one reached through a link, or an entry that is not a regular file,
// by fixing the path. Neither is a permissions problem, and telling someone to chmod their way out
// of a symlink sends them to the wrong fix.
func initFix(err error) string {
	var hidden scaffold.HiddenFile
	switch {
	case errors.As(err, &hidden) && hidden.LeadsTo == "":
		return fmt.Sprintf("Stop hiding %s in .coopignore, then run coop init again.", hidden.File)
	case errors.As(err, &hidden), errors.Is(err, scaffold.ErrNotRegular):
		return "Fix the path, then run coop init again."
	}
	return "Fix the path or permissions, then run coop init again."
}

// addServices is `coop init --services` on an initialized project: an additive edit to the
// Compose file it already has. It never overwrites a configuration, never renames a service
// somebody else declared, and never starts anything — `coop up` is a separate decision.
func (a *app) addServices(repo string, services []string, chooser bool) (int, error) {
	if chooser {
		ask, ok := askTerminal()
		if !ok {
			return 2, servicesNeedATerminal()
		}
		ui.Note("Add services")
		services = promptExactTokens(ask, []string{
			"Choose services to run alongside your agents.",
			"Existing services and their data will be kept.",
		}, scaffold.ComposeServices, "Services", "service")
	}
	p, err := project.Load(repo)
	if err != nil {
		return -1, err
	}
	rel := p.ComposeRel()
	// box.compose comes from project.yaml, which a box can write, so the path and the errors that
	// name it are shown escaped.
	shown := ui.SafeInline(rel)
	if len(services) == 0 {
		ui.Note("")
		ui.Note("No services added.")
		return 0, nil
	}
	added, err := scaffold.AddComposeServices(repo, rel, services)
	if err != nil {
		var collision *scaffold.ComposeCollision
		if errors.As(err, &collision) {
			return 1, initFailed(fmt.Sprintf("Could not add %s to %s", collision.Catalog, shown),
				sentence(collision.Error()),
				fmt.Sprintf("Review %s before adding %s.", shown, titleName(collision.Catalog)),
				"No services were changed.")
		}
		if refused := initUnreadableCoopignore(err, "coop init --services", "No services were changed."); refused != nil {
			return 1, refused
		}
		if errors.As(err, new(*scaffold.ComposePlacementError)) {
			// The file reads fine; only coop's edit of it did not, so there is nothing to fix in it.
			return 1, initFailed("Could not add services to "+shown, sentence(err.Error()),
				fmt.Sprintf("Add the services to %s by hand.", shown), "No services were changed.")
		}
		fix := fmt.Sprintf("Fix %s, then run coop init --services again.", shown)
		if errors.As(err, new(scaffold.HiddenFile)) {
			// The box can write box.compose, so the path, not the hidden file, is what to fix.
			fix = fmt.Sprintf("Point box.compose in %s at a file the box can see.", project.File)
		}
		return 1, initFailed("Could not add services to "+shown, sentence(ui.SafeInline(firstLine(err))), fix,
			"No services were changed.")
	}
	// A filtered box reaches a service only through an approved rule, so the services in the file
	// are asked for in project.yaml too, already configured ones included: a project set up before
	// coop did this gets its missing rules from the same command.
	rules, err := scaffold.AddServiceRules(repo, slices.Concat(added.Added, added.Existing))
	ui.Note("")
	if len(added.Added) == 0 {
		ui.Note("Services are already configured in %s.", shown)
		for _, name := range added.Existing {
			ui.Note("  %s → %s", name, scaffold.ServiceName(name))
		}
	} else {
		// The names follow on their own lines, so a count in the headline would only restate what
		// the reader is about to read. Plural, not "2 Services added".
		ui.OK("%s added to %s", plural(len(added.Added), "Service"), shown)
		for _, name := range added.Added {
			ui.Note("  %s → %s", name, scaffold.ServiceName(name))
		}
		for _, name := range added.Existing {
			ui.Note("  %s is already configured as %s.", name, scaffold.ServiceName(name))
		}
	}
	if err != nil {
		kept := ""
		if len(added.Added) > 0 {
			kept = "The services were added to " + shown + "."
		}
		if refused := initUnreadableCoopignore(err, "coop init --services", kept); refused != nil {
			return 1, refused
		}
		actions := []string{fmt.Sprintf("Fix %s, then run coop init --services again.", project.File)}
		if kept != "" {
			actions = append(actions, kept)
		}
		return 1, initFailed("Could not request network access in "+project.File, sentence(ui.SafeInline(firstLine(err))), actions...)
	}
	switch {
	case len(rules.Added) > 0:
		ui.Note("")
		ui.OK("%s added to %s", plural(len(rules.Added), "Network rule"), project.File)
		for _, rule := range rules.Added {
			ui.Note("  %s", networkreport.RuleText(serviceEgressRule(rule)))
		}
	case len(rules.Unplaced) > 0:
		verb, these := "need", "these"
		if len(rules.Unplaced) == 1 {
			verb, these = "needs", "this"
		}
		draft := []string{fmt.Sprintf("Add %s under box.egress_rules, then run coop approve:", these)}
		for _, rule := range rules.Unplaced {
			draft = append(draft, strings.Split(strings.TrimRight(netRuleYAML(serviceEgressRule(rule)), "\n"), "\n")...)
		}
		ui.Note("")
		warnBlock(fmt.Sprintf("%s still %s to be added", countWord(len(rules.Unplaced), "network rule"), verb),
			project.File+" uses an egress_rules layout co:op could not update safely.", draft...)
	}
	approve, start := len(rules.Added) > 0, len(added.Added) > 0
	var heading string
	var next []string
	switch {
	case approve && start:
		heading, next = "Approve network access, then start services:", []string{"coop approve", "coop up"}
	case approve:
		heading, next = "Approve network access:", []string{"coop approve"}
	case start:
		heading, next = "Start services:", []string{"coop up"}
	default:
		return 0, nil
	}
	ui.Note("")
	ui.Note("%s", heading)
	for _, command := range next {
		ui.Note("  %s %s", ui.Cyan("→"), command)
	}
	return 0, nil
}

// servicesNeedATerminal refuses the bare --services chooser where nobody can answer it, and names
// the form that works without a terminal. It is drawn like every other refused input, after a
// blank line.
func servicesNeedATerminal() error {
	return &ui.UsageError{
		Headline: "Choosing services requires a terminal",
		Rows:     [][2]string{{"Example:", "coop init --services postgres,redis"}, {"Help:", ui.HelpCommand("coop init")}},
	}
}

// serviceEgressRule is the rule coop init asked for, in the form coop net and coop approve show.
func serviceEgressRule(rule scaffold.ServiceRule) egress.Rule {
	return egress.Rule{To: egress.Destination{Service: rule.Service}, Protocol: "tcp", Ports: rule.Ports}
}

// reportDockerSetup points at the project's own Docker configuration when coop's box is not set
// up yet. It suggests; it never adopts a file an application owns. A box can name those files, so
// their paths are shown escaped.
func reportDockerSetup(repo string) {
	setup := scaffold.DetectDockerSetup(repo)
	if setup == nil {
		return
	}
	ui.Note("")
	ui.Note("%s", ui.Bold("Use your project's Docker setup"))
	switch {
	case setup.Dockerfile != "" && setup.Compose != "":
		ui.Note("  Dockerfile: %s", ui.SafeInline(setup.Dockerfile))
		ui.Note("  Services:   %s", ui.SafeInline(setup.Compose))
		ui.Note("")
		ui.Note("  Set box.dockerfile or box.compose in %s to use these files.", project.File)
		ui.Note("  Review the files before running coop build or coop up.")
	case setup.Dockerfile != "":
		ui.Note("  Dockerfile: %s", ui.SafeInline(setup.Dockerfile))
		ui.Note("")
		ui.Note("  Set box.dockerfile in %s to use this file.", project.File)
		ui.Note("  Review the file before running coop build.")
	default:
		ui.Note("  Services: %s", ui.SafeInline(setup.Compose))
		ui.Note("")
		ui.Note("  Set box.compose in %s to use this file.", project.File)
		ui.Note("  Review the file before running coop up.")
	}
}

// reportOtherTools prints the tools the project names for a box that installs only .tool-versions, in
// a project whose box is the default one or setup's own.
func reportOtherTools(repo string, folders scaffold.Folders, langs []string) {
	if projectOwnsDockerfile(repo) {
		return
	}
	for _, notice := range toolsBesideToolVersions(repo, folders, scaffold.Toolchains(repo, langs)) {
		ui.Note("")
		// The terminal prints the notice as it is, so the code marks the plan's JSON carries go.
		var actions []string
		if notice.Action != "" {
			actions = []string{strings.ReplaceAll(notice.Action, "`", "")}
		}
		warnBlock(notice.Headline, strings.ReplaceAll(notice.Reason, "`", ""), actions...)
	}
}

// initAction is one job the user still has to do, with the commands that do it and — when the
// commands alone would not be enough — the one sentence that frames them and the one that says
// what stays true until they are done.
type initAction struct {
	title   string
	note    string
	actions []string
	until   string
}

// print renders one job: a bold heading, an optional framing line, each command on a cyan-arrow
// line, then the optional line about what waits on them. It goes through ui rather than straight
// to the terminal so a live view can position it like every other line coop writes.
func (g initAction) print() {
	if len(g.actions) == 0 {
		return
	}
	ui.Note("")
	ui.Note("%s", ui.Bold(g.title))
	if g.note != "" {
		ui.Note("  %s", g.note)
	}
	for _, s := range g.actions {
		ui.Note("  %s %s", ui.Cyan("→"), s)
	}
	if g.until != "" {
		ui.Note("  %s", g.until)
	}
}

// initActions is what this project actually needs next, derived from real state — no signed-in
// agent, a box image to build or a toolchain the box lacks, services to start — followed on a
// first run by the two jobs every new project has: prove the sandbox, then start working. A repo
// that needs none of the first four prints only those two. Git is never one of them: init stops
// in a folder outside Git before it writes anything.
func initActions(cfg *config.Config, repo string, langs, services, agentDirs []string, fresh bool) []initAction {
	var out []initAction
	// The agent to sign in to is also the one the loop line below names, so a first run reads as
	// one story rather than two unrelated suggestions.
	loopTarget := agents.Default()
	if len(agentDirs) > 0 {
		loopTarget = agents.FirstChoice(agentDirs)
	}
	if len(box.AuthedAgents(cfg)) == 0 {
		signIn := initAction{title: "Sign in to an agent", actions: []string{"coop login " + loopTarget}}
		if len(agentDirs) == 0 {
			// No agent was set up, so its folders and instructions wait for a second init.
			signIn.note = "Sign in, then run init again to set up the agent:"
			signIn.actions = append(signIn.actions, "coop init")
		}
		out = append(out, signIn)
	}
	// box.dockerfile comes from project.yaml, which a box can write.
	dfRel := project.DockerfilePath(repo)
	ownImage := fileExists(filepath.Join(repo, dfRel))
	var missing []scaffold.Toolchain
	var lacks []string
	// Setup's own Dockerfile installs what .tool-versions lists, so a language that file lacks is
	// missing from that box too.
	if !projectOwnsDockerfile(repo) {
		missing = scaffold.Toolchains(repo, langs)
		lacks = scaffold.DockerfileLacks(repo, nil)
	}
	switch {
	case len(missing) > 0:
		// The default box carries none of the languages the commit check formats, so without this
		// agents cannot build the project and every commit skips its format check.
		action := toolchainAction(missing)
		if ownImage {
			action.keepDockerfile(repo, missing)
		}
		out = append(out, action)
	case len(lacks) > 0:
		out = append(out, initAction{
			title: "Write the box's Dockerfile again",
			note:  dockerfileLacks(lacks) + " Write it again, then build this project's box:",
			// Setup keeps a file that is there, so the old one goes first.
			actions: []string{"rm " + project.DefaultDockerfile, "coop init --stack asdf", "coop build"},
		})
	case ownImage:
		out = append(out, initAction{title: "Build the box", note: "Review " + ui.SafeInline(dfRel) + ", then run:", actions: []string{"coop build"}})
	}
	if len(services) > 0 {
		out = append(out, initAction{title: "Start " + ui.List(services, "and"), actions: []string{"coop up"}})
	}
	// First-run advice only. On a repo that has been building for weeks it's noise at best.
	if fresh {
		out = append(out,
			initAction{title: "Verify the sandbox", actions: []string{"coop doctor"}},
			// A bare `coop loop` has no target in a fresh project's configuration, so naming one
			// is the difference between a command that works and one that prints a usage error.
			initAction{title: "Start working", actions: []string{`coop tasks add "Describe your first task"`, "coop loop " + loopTarget}},
		)
	}
	return out
}

func pinCommand(pin string, unterminated bool) string {
	if unterminated {
		return fmt.Sprintf(`printf '\n%%s\n' %q >> .tool-versions`, pin)
	}
	return fmt.Sprintf("echo %q >> .tool-versions", pin)
}

// toolchainAction is the setup a language the default box lacks needs: the exact commands that pin
// it in .tool-versions and build the asdf box from that file, with the version where the
// repository names one, and what agents' commits miss until then.
func toolchainAction(missing []scaffold.Toolchain) initAction {
	names := make([]string, 0, len(missing))
	var actions []string
	appended := false
	declared := ""
	var checked []string
	for _, tc := range missing {
		names = append(names, missingTool(tc))
		if tc.CommitCheck() {
			checked = append(checked, tc.Name)
		}
		// The terminal prints the note as it is, so the code marks the plan's JSON carries go.
		declared += strings.ReplaceAll(javaDeclared(tc)+versionsNamed(tc), "`", "")
		if len(tc.Lines) > 0 {
			actions = append(actions, "In .tool-versions, "+replaceLine(tc, quoted))
			continue
		}
		for _, pin := range tc.Pins {
			actions = append(actions, pinCommand(pin, tc.Unterminated && !appended))
			appended = true
		}
	}
	pronoun := "it"
	if len(missing) > 1 {
		pronoun = "them"
	}
	action := initAction{
		title:   "Add " + ui.List(names, "and") + " to the box",
		note:    fmt.Sprintf("The default box has no %s.%s Pin %s, then build this project's box:", lackedTools(missing), declared, pronoun),
		actions: append(actions, "coop init --stack asdf", "coop build"),
	}
	if len(checked) > 0 {
		// The commit hook skips a language whose formatter is not installed, and agents commit in
		// the box.
		action.until = fmt.Sprintf("Until then, agents' commits skip the %s format %s.", ui.List(checked, "and"), plural(len(checked), "check"))
	}
	return action
}

// keepDockerfile fits the action to a project that already has the Dockerfile setup writes.
// Setup keeps a file that is there, so one that lacks the packages or settings of a new tool has to go
// first; one that fits needs only the build.
func (g *initAction) keepDockerfile(repo string, missing []scaffold.Toolchain) {
	var pins []string
	for _, tc := range missing {
		pins = append(pins, tc.Pins...)
	}
	last := len(g.actions) - 2 // coop init --stack asdf, coop build
	if len(scaffold.DockerfileLacks(repo, pins)) == 0 {
		g.actions = append(g.actions[:last], g.actions[last+1:]...)
	} else {
		g.actions = slices.Insert(g.actions, last, "rm "+project.DefaultDockerfile)
	}
	g.note = strings.Replace(g.note, "The default box", "The box", 1)
}

// dockerfileLacks says what the Dockerfile setup wrote misses for tools .tool-versions lists.
func dockerfileLacks(tools []string) string {
	need := "needs"
	if len(tools) > 1 {
		need = "need"
	}
	return project.DefaultDockerfile + " lacks packages or a setup step that " + ui.List(tools, "and") + " " + need + "."
}

// replaceLine is the edit of .tool-versions lines that name a tool and install none, such as
// "golang system", which names the copy on the person's own computer. quote goes around each line.
// A box can write the file, so quote also escapes the text.
func replaceLine(tc scaffold.Toolchain, quote func(string) string) string {
	all := func(lines []string) string {
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			out = append(out, quote(line))
		}
		return ui.List(out, "and")
	}
	return "change " + all(tc.Lines) + " to " + all(tc.Pins)
}

// quoted is text from a project's file in quotation marks, for the terminal.
func quoted(text string) string { return `"` + ui.SafeInline(text) + `"` }

// plural agrees a noun with a count that is not itself printed — the list under the headline is
// the count, so "2 Services added" would say it twice.
func plural(n int, singular string) string {
	if n == 1 {
		return singular
	}
	return singular + "s"
}

// countWord spells a small count for the start of a sentence — "Two task queues still need…" —
// and falls back to digits past nine, where words stop being easier to read than numerals.
func countWord(n int, noun string) string {
	words := [...]string{"Zero", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine"}
	count := ui.Count(n, noun)
	if n >= 0 && n < len(words) {
		_, rest, _ := strings.Cut(count, " ")
		return words[n] + " " + rest
	}
	return count
}

// initSharedLine says what the selected agents now share. A repo that scaffolded no per-agent dir
// still gets the shared set — a box synthesizes a missing agent's artifacts from it on demand. A
// monorepo has a queue in each subproject as well as its own, so it says queues.
func initSharedLine(agentDirs []string, monorepo bool) string {
	names := make([]string, 0, len(agentDirs))
	for _, name := range agentDirs {
		names = append(names, titleName(name))
	}
	queues := "one task queue"
	if monorepo {
		queues = "task queues"
	}
	switch len(names) {
	case 0:
		return "Instructions, skills, and " + queues + " are ready for any agent."
	case 1:
		return names[0] + " has instructions, skills, and " + queues + "."
	default:
		return ui.List(names, "and") + " share instructions, skills, and " + queues + "."
	}
}

// initProviderLine names, per selected agent, the one vendor a filtered box lets it reach — so the
// sentence fits the project ("Claude can reach Anthropic") instead of listing agents it never uses.
func initProviderLine(agentDirs []string) string {
	var clauses []string
	for _, name := range agentDirs {
		if ag, ok := agents.Get(name); ok {
			clauses = append(clauses, fmt.Sprintf("%s can reach %s", titleName(name), ag.Vendor()))
		}
	}
	if len(clauses) == 0 {
		return ""
	}
	return ui.List(clauses, "and") + "."
}

// writeMCPStub seeds an empty shared mcp.json — coop's one MCP source of truth, translated to
// each agent — at the global config path if absent, so there's an obvious, correctly-shaped file
// to drop servers into. The validated snapshot boundary treats an empty (no-server) file as inert,
// so the stub changes no run until you add a server. Never clobbers an existing config.
func (a *app) writeMCPStub() error {
	path := a.cfg.MCPFile
	if path == "" {
		return nil
	}
	if fileExists(path) {
		// mcp.json is the GLOBAL shared MCP config, not part of this repo's scaffold — when it already
		// exists `coop init` changed nothing, so say nothing. (A "kept existing mcp.json" line during a
		// fresh repo's init reads as if it were a repo file; the e2e review flagged it as misleading.)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("{\n  \"mcpServers\": {}\n}\n"), 0o600)
}

// askGitInit says in two plain sentences why Coop needs Git, then creates the repository only on
// an explicit yes — before the tracked hooks are installed, so core.hooksPath lands in this same
// run and no hook-activation command is left stranded in the result. Any other answer, or a closed
// stdin, creates nothing and stops init with the refusal a run without a terminal gets.
func askGitInit(ask *bufio.Scanner, repo string) error {
	ui.Note("")
	ui.Note("This folder is not a Git repository.")
	ui.Note("co:op uses Git for tasks, forks, and commit checks.")
	ui.Note("")
	answer, ok := askOneOK(ask, "Initialize Git here? [Y/n]: ")
	if !ok || !ui.ConfirmationResponse(answer, true) {
		return notAGitRepository()
	}
	if out, err := gitInitFolder(repo).CombinedOutput(); err != nil {
		return initFailed("Could not initialize Git in "+repo, sentence(gitInitCause(string(out), err)+" while creating .git"),
			"Fix the folder permissions, then run coop init again.")
	}
	return nil
}

// notAGitRepository stops init in a folder outside Git, whether nobody could be asked to create
// the repository or the person said no. It comes before any write, so it says nothing changed.
func notAGitRepository() error {
	return initFailed("This folder is not a Git repository",
		"co:op uses Git for tasks, forks, and commit checks.",
		"Run git init, then coop init again.",
		"No files were changed.")
}

// gitNotInstalled refuses command on a computer with no git.
func gitNotInstalled(command string) error {
	return initFailed("Git is not installed", "co:op uses Git for tasks, forks, and commit checks.",
		"Install Git, then run "+command+" again.")
}

// gitInitCause is why git could not create the repository, in the words the OS used. git writes
// the offending path first and the OS's reason last ("/…/atlas/.git: Permission denied", "fatal:
// cannot mkdir /…/.git: Permission denied"), so the reason is the tail — and dropping the head
// also keeps a machine-specific absolute path out of a sentence that already names .git.
func gitInitCause(out string, err error) string {
	line := lastLine(out, err)
	if i := strings.LastIndex(line, ": "); i > 0 && strings.ContainsAny(line[:i], "/\\") {
		return line[i+2:]
	}
	return line
}

// lastLine is git's own final complaint, or the exec error when it said nothing — the bounded
// cause, never the whole transcript.
func lastLine(out string, err error) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return err.Error()
	}
	return strings.TrimSpace(out[strings.LastIndex(out, "\n")+1:])
}

// promptServices asks (on a tty) which services the project's agents should have alongside them.
// Blank → none (coop adds no db/redis you didn't ask for).
func promptServices(ask *bufio.Scanner) []string {
	return promptExactTokens(ask, []string{
		"co:op can run services alongside your agents.",
		"Choose any this project needs, or press Enter for none.",
	}, scaffold.ComposeServices, "Services", "service")
}

// promptGateLangs asks (on a tty) which languages the project will use, when coop detected none it
// writes a commit format check for — the checks follow from the answer. found is the languages it did
// detect, which have none. Blank → no formatting check.
func promptGateLangs(ask *bufio.Scanner, found []scaffold.ToolProbe) []string {
	intro := []string{
		"co:op couldn't detect which languages this project will use.",
		"Choose one or more. co:op will check their formatting before every commit.",
	}
	if len(found) > 0 {
		var names []string
		for _, l := range found {
			names = append(names, l.Name)
		}
		intro = []string{
			"co:op found " + ui.List(names, "and") + ", which it has no format check for.",
			"Choose any of these the project also uses. co:op will check their formatting before every commit.",
		}
	}
	return promptExactTokens(ask, intro, scaffold.GateLangs, "Languages", "language")
}

// promptExactTokens asks for a space-separated subset of valid and keeps asking until every token
// is one of them. The menu lists ONLY accepted tokens: a second word in a choice row (the formatter
// a language implies, say) reads as selectable even though the parser would reject it. An unknown
// answer is NAMED and the same question repeats, hint included — silently dropping half an answer
// leaves the user believing they chose something they didn't. Every menu names it in the language
// prompt's approved wording, with noun ("language", "service") for the thing asked about. Blank
// means none; input order is kept, duplicates dropped. EOF means none too, so a closed stdin can
// never hang the prompt.
func promptExactTokens(ask *bufio.Scanner, intro, valid []string, label, noun string) []string {
	ui.Note("")
	for _, line := range intro {
		ui.Note("%s", line)
	}
	ui.Note("")
	for _, v := range valid {
		ui.Note("  %s", v)
	}
	question := fmt.Sprintf("\n%s (space-separated, or press Enter for none): ", label)
	for {
		line, ok := askOneOK(ask, question)
		if !ok {
			return nil
		}
		var chosen []string
		unknown := ""
		for _, tok := range strings.Fields(strings.ToLower(line)) {
			switch {
			case !slices.Contains(valid, tok):
				unknown = tok
			case !slices.Contains(chosen, tok):
				chosen = append(chosen, tok)
			}
			if unknown != "" {
				break
			}
		}
		if unknown == "" {
			return chosen
		}
		ui.Note("")
		ui.Error("Unknown %s “%s”.", noun, unknown)
		ui.Note("  Choose from: %s", strings.Join(valid, ", "))
	}
}

// askOneOK writes a question to the terminal and reads one answer back. The false it returns on a
// closed stdin is what a repeating prompt needs to stop asking, and what keeps a Ctrl-D from
// reading as the default yes.
func askOneOK(ask *bufio.Scanner, question string) (string, bool) {
	fmt.Fprint(os.Stderr, question)
	if !ask.Scan() {
		return "", false
	}
	return ask.Text(), true
}
