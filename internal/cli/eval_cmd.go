package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/eval"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
)

// evalCommands are the `coop eval` verbs, in help order.
var evalCommands = []string{"run", "runs", "inspect", "compare", "ls", "init"}

// evalRunOptions are the flags `coop eval run` accepts after its positionals.
var evalRunOptions = []string{"--jobs", "--repeat", "--timeout", "--loop-config", "--dry-run"}

// cmdEval is the `coop eval` family: run a suite, compare two runs, list starters, scaffold a
// custom suite. Every request is fully resolved and validated BEFORE anything launches — the suite,
// each target/preset, every flag — so no invalid request ever reaches a provider, and the plan is
// always shown first (`--dry-run` stops there).
func (a *app) cmdEval(args []string) (int, error) {
	if len(args) == 0 {
		return a.evalOverview()
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "ls":
		return a.evalList(rest)
	case "runs":
		return a.evalRuns(rest)
	case "inspect":
		return a.evalInspect(rest)
	case "run":
		return a.evalRun(rest)
	case "compare":
		return a.evalCompare(rest)
	case "init":
		return a.evalInit(rest)
	default:
		return 2, ui.UnknownSubcommand("eval", verb, evalCommands)
	}
}

// evalOverview is bare `coop eval`: the preview, run and inspection workflow.
func (a *app) evalOverview() (int, error) {
	return groupHelp("eval")
}

// evalList shows the shipped starter catalog, with custom authoring as the fallback when empty.
func (a *app) evalList(args []string) (int, error) {
	if err := rejectArgs("eval ls", args); err != nil {
		return 2, err
	}
	starters := eval.Starters()
	if len(starters) == 0 {
		fmt.Println("No public starter suites are available yet.")
		fmt.Println("Create a custom suite: coop eval init ./evals/my-suite")
		return 0, nil
	}
	fmt.Println("Public starter suites:")
	for _, s := range starters {
		fmt.Printf("  %-24s %s\n", s.ID, s.Summary)
	}
	fmt.Println("\nDry run:  coop eval run core codex --timeout 35m --dry-run")
	fmt.Println("Compare presets with the queue suite; see 'coop help eval run'.")
	return 0, nil
}

// evalRecentRuns is how many runs `coop eval runs` shows without --all: each takes about four lines,
// so hundreds would scroll the newest away.
const evalRecentRuns = 10

// evalRuns lists recorded runs, newest first, so a user can find the two ids to compare.
func (a *app) evalRuns(args []string) (int, error) {
	all := len(args) == 1 && args[0] == "--all"
	if !all && len(args) != 0 {
		return 2, extraArgErr(args[0], "coop eval runs", "coop eval runs [--all]", []string{"--all"})
	}
	root, err := evalStateRoot()
	if err != nil {
		return 1, err
	}
	ids, err := eval.ListRuns(root)
	if err != nil {
		return 1, err
	}
	if len(ids) == 0 {
		fmt.Println("No eval runs recorded yet.")
		fmt.Println("Dry run: coop eval run core codex --timeout 35m --dry-run")
		return 0, nil
	}
	fmt.Println("Recorded runs (newest first):")
	total := len(ids)
	if !all && total > evalRecentRuns {
		ids = ids[:evalRecentRuns] // only the runs shown are read
	}
	for _, id := range ids {
		run, rerr := eval.LoadRun(root, id)
		if rerr != nil {
			fmt.Printf("\n%s — unreadable record\n", evalDisplayText(id))
			fmt.Printf("  Inspect: coop eval inspect %s\n", evalDisplayText(id))
			continue
		}
		fmt.Printf("\n%s  %s\n", evalDisplayText(id), evalDisplayText(run.Suite))
		printEvalText("  ", strings.Join(evalConfigLabels(run), ", "))
		if sum, ok, serr := eval.LoadSummary(root, id); serr != nil {
			fmt.Println("  Unreadable summary; inspect the saved records.")
		} else if ok {
			printEvalText("  ", evalResultLine(*sum))
		} else {
			fmt.Println("  No final summary: the run is still running or was interrupted.")
		}
	}
	if total > len(ids) {
		fmt.Printf("\nShowing %d of %d · coop eval runs --all\n", len(ids), total)
	}
	fmt.Println("\nInspect latest: coop eval inspect")
	fmt.Println("Inspect older:  coop eval inspect <run-id>")
	fmt.Println("Compare:        coop eval compare <before-id> <after-id>")
	return 0, nil
}

// evalRun parses `coop eval run <suite> <target|preset>... [flags]`, resolves every positional and
// the suite once, shows the plan, and then works the matrix. ALL validation happens before the plan
// is printed, so a bad suite, target, preset or flag is refused before any provider work; `--dry-run`
// stops after the plan, which is the last point before money is spent.
func (a *app) evalRun(args []string) (int, error) {
	started := time.Now()
	suitePath, positionals, opts, err := parseEvalRunArgs(args)
	if err != nil {
		return 2, err
	}
	if len(positionals) == 0 { // the parser already refused a missing suite
		return 2, ui.MissingArgument("target or preset", "coop eval run", "coop eval run "+suitePath+" <target|preset>... --timeout 60m")
	}
	ctx, cancel := evalDeadline(started, opts.Timeout)
	defer cancel()
	suite, err := a.resolveEvalSuite(suitePath)
	var unknownSuite *ui.UsageError
	if errors.As(err, &unknownSuite) {
		return 2, err // a suite name that is neither a starter nor a path is rejected input
	}
	if err != nil {
		return 1, err
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	configs, err := a.resolveEvalConfigurations(positionals)
	if err != nil {
		return refusalExit(err), err // a mistyped target is rejected input; an unlistable account is not
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if !suite.IsLoop() {
		// Preview must reject the same unsupported configurations as execution, before
		// recording a run or preparing any workspaces. Keep one selection contract.
		for _, c := range configs {
			if _, err := applyEvalConfiguration(a.cfg.Clone(), eval.FrozenConfig{Kind: c.Kind, Label: c.Label}); err != nil {
				return 2, evalConfigurationRefusal(c, err)
			}
		}
	}
	plan, err := eval.BuildPlan(suite, configs, opts)
	if err != nil {
		// The options make this plan impossible (--loop-config on an agent suite, a --timeout below
		// a case's budget): rejected input, before anything was launched.
		return refusalExit(err), err
	}
	// Resolve the loop config to freeze: the suite's own loop_config is relative to the suite (the
	// loader validated it does not escape or pass a symlink), but a --loop-config OVERRIDE is the
	// operator's explicit path — CWD-relative like any CLI path argument, and trusted as their own
	// file — so the two resolve against different roots.
	loopConfigPath := ""
	if suite.IsLoop() {
		if opts.LoopConfigOverride != "" {
			if loopConfigPath, err = filepath.Abs(opts.LoopConfigOverride); err != nil {
				return 1, err
			}
		} else {
			loopConfigPath = filepath.Join(suite.Dir, filepath.Clean(suite.LoopConfig))
		}
	}
	var loopConfig []byte
	if loopConfigPath != "" {
		loopConfig, err = os.ReadFile(loopConfigPath)
		if err != nil {
			return 1, fmt.Errorf("freeze loop config %s: %w", loopConfigPath, err)
		}
		// Every trial's loop reads these bytes as its .agent/loop.yaml, and one that does not parse
		// stops each loop before it runs with the exit a run that left work also has, so the trials
		// would be graded. It is refused once, here, before any trial.
		if _, err := loopcfg.Parse(loopConfigPath, loopConfig); err != nil {
			return 1, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	build := a.evalBuildIdentity() // one digest of the binary, shared by every configuration
	frozen := make([]eval.FrozenConfig, 0, len(configs))
	for _, c := range configs {
		if err := ctx.Err(); err != nil {
			return 1, err
		}
		f, ferr := a.freezeConfiguration(c, loopConfig, build)
		if ferr != nil {
			return 1, ferr
		}
		frozen = append(frozen, f)
	}
	root, err := evalStateRoot()
	if err != nil {
		return 1, err
	}
	staged, err := eval.StageSuite(ctx, root, suite)
	if err != nil {
		return 1, fmt.Errorf("prepare the suite: %w", err)
	}
	stagedDir := staged.Dir
	defer eval.RemoveStagedSuite(stagedDir) // a real run moves these exact bytes under its own record
	plan.Suite = staged
	if staged.IsLoop() {
		// Every configuration hashes the same captured recipe, which is also what trials run.
		if err := os.WriteFile(filepath.Join(staged.Dir, "loop.yaml"), loopConfig, 0o600); err != nil {
			return 1, fmt.Errorf("freeze loop config: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	renderEvalPlan(plan, frozen)
	fmt.Println()
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if opts.DryRun {
		fmt.Println("Dry run: nothing was launched.")
		return 0, nil
	}
	// From here trials launch boxes and loop children in their own process groups, which the
	// terminal's Ctrl-C never reaches: the signal cancels the run, so each gets its own teardown and
	// the deferred cleanup runs.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	code, err := a.executeEvalRun(ctx, plan, frozen)
	if errors.Is(err, eval.ErrInterrupted) || err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return interruptedStatus, errors.New("the eval run was interrupted; its record is left unfinished (coop eval inspect shows what ran)")
	}
	return code, err
}

// evalDeadline bounds the invocation by its --timeout from when the command started. Only a preview
// has none, and it launches nothing, so its context is merely cancelable.
func evalDeadline(started time.Time, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithDeadline(context.Background(), started.Add(timeout))
}

// executeEvalRun creates the run record, works the whole matrix and prints the sealed summary. Every
// trial's workspace lives under one scratch root that is removed when the run ends — the durable
// record is the store's, not a pile of temp directories.
func (a *app) executeEvalRun(ctx context.Context, plan *eval.Plan, frozen []eval.FrozenConfig) (int, error) {
	// Every trial runs in a box, so the runtime has to be detected before the first launch — and
	// refused HERE, by name, rather than surfacing later as an unhelpful per-trial error.
	if err := a.ensureRuntimeContext(ctx); err != nil {
		return 1, err
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	root, err := evalStateRoot()
	if err != nil {
		return 1, err
	}
	// Trial images are host-selected, regardless of the checkout coop eval was invoked from.
	box.ResolveBaseImage(a.cfg)
	image := box.SharedImage(a.cfg.BaseImage, a.cfg.ImageOverride)
	needsDefault := false
	for _, c := range plan.Suite.Cases {
		needsDefault = needsDefault || c.Runtime == nil
	}
	if needsDefault {
		code, inspectErr := a.rt.RunInterruptible(ctx, nil, io.Discard, io.Discard, "image", "inspect", image)
		if err := ctx.Err(); err != nil {
			return 1, err
		}
		if inspectErr != nil {
			return 1, fmt.Errorf("inspect the box image %s: %w", image, inspectErr)
		}
		if code != 0 {
			return 1, fmt.Errorf("the box image %s is not built yet — run 'coop build --egress open' in a directory without a project Dockerfile", image)
		}
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	// Stage every preset configuration once, so each trial materializes identical bytes into its own
	// workspace (a fixture repository has no .agent/presets of its own).
	presetAccounts := make(map[string][]box.ProjectAccount)
	for _, c := range plan.Configs {
		if err := ctx.Err(); err != nil {
			return 1, err
		}
		if c.Kind != eval.ConfigPreset {
			continue
		}
		loaded, perr := a.loadRunPreset("coop eval run", c.Label)
		if perr != nil {
			return 1, perr
		}
		// Carry only the checked selection. Staged files can never grant
		// themselves access to another account in a fresh trial.
		presetAccounts[c.Label] = box.SelectedPresetAccounts(a.cfg, "preset "+c.Label, loaded)
		if _, err := eval.StagePreset(ctx, loaded.Dir, filepath.Join(plan.Suite.Dir, "presets"), c.Label); err != nil {
			return 1, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	captures, err := a.prepareEvalProfiles(ctx, plan, frozen)
	if err != nil {
		return 1, fmt.Errorf("prepare eval runtime profiles: %w", err)
	}
	defer captures.close()
	store, err := eval.CreateNewRun(root, eval.NewRunRecord(plan, frozen, time.Now()))
	if err != nil {
		return 1, err
	}
	inputs := filepath.Join(store.Dir(), "inputs")
	if err := os.Rename(plan.Suite.Dir, inputs); err != nil {
		return 1, fmt.Errorf("retain frozen suite under run %s: %w", store.ID(), err)
	}
	plan.Suite.Dir = inputs
	plan.Suite.Path = filepath.Join(inputs, "suite.yaml")
	// Failed trials retain their own workspaces under the durable run record.
	workRoot := filepath.Join(store.Dir(), "work")
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return 1, err
	}
	defer os.Remove(workRoot) // succeeds only when every trial passed and removed its own directory
	presets := map[string]string{}
	for _, c := range plan.Configs {
		if c.Kind == eval.ConfigPreset {
			presets[c.Label] = filepath.Join(inputs, "presets", c.Label)
		}
	}
	runner := &trialRunner{app: a, suite: plan.Suite, workRoot: workRoot, image: image, presets: presets, presetAccounts: presetAccounts, profiles: captures, runBox: a.evalRunBox}
	for _, c := range plan.Suite.Cases {
		if r := c.Runtime; r != nil {
			printEvalText("Runtime: ", fmt.Sprintf("%s — %s, %s, %s", c.ID, eval.ProfileProtocol, r.ImageID, r.Platform))
		}
	}
	fmt.Printf("Running %s (%d trials)…\n", store.ID(), len(plan.Suite.Cases)*len(plan.Configs)*plan.Repeat)
	summary, err := eval.Execute(ctx, plan, frozen, store, runner.run, time.Now)
	if err != nil {
		return 1, err
	}
	renderEvalSummary(store.ID(), summary)
	return evalRunExitCode(summary), nil
}

// A graded failure is a valid evaluation result; an execution or grading gap is not.
func evalRunExitCode(s eval.RunSummary) int {
	if s.Counts[eval.TrialPassed]+s.Counts[eval.TrialFailed] < s.Requested {
		return 1
	}
	return 0
}

// renderEvalSummary prints a finished run the same honest way a comparison does: passes over the
// FULL requested matrix, with coverage as its own figure, so an incomplete run can never read as a
// clean sweep.
func renderEvalSummary(id string, s eval.RunSummary) {
	covered := s.Counts[eval.TrialPassed] + s.Counts[eval.TrialFailed]
	fmt.Printf("\nRun %s\n", evalDisplayText(id))
	printEvalText("  ", evalResultLine(s))
	if covered < s.Requested {
		fmt.Println("⚠ Grading is incomplete. Trials without a verdict count as neither passes nor failures")
	}
	fmt.Printf("\nInspect results: coop eval inspect %s\n", id)
	fmt.Printf("Compare:         coop eval compare <before-id> %s\n", id)
}

// resolveEvalSuite loads a suite from a filesystem path or a shipped starter ID.
func (a *app) resolveEvalSuite(ref string) (*eval.Suite, error) {
	root, err := evalStateRoot()
	if err != nil {
		return nil, err
	}
	starter, ok, err := eval.StarterPath(ref, root)
	if err != nil {
		return nil, err
	}
	if ok {
		ref = starter
	} else if !strings.ContainsAny(ref, "/.") {
		var ids []string
		for _, s := range eval.Starters() {
			ids = append(ids, s.ID)
		}
		return nil, &ui.UsageError{
			Headline: fmt.Sprintf("Unknown suite %q for %q", ref, "coop eval run"),
			Cause:    "Name a starter suite (" + ui.List(ids, "or") + "), or give the path to your own suite.yaml.",
			Rows:     [][2]string{{"Suites:", "coop eval ls"}, {"Help:", ui.HelpCommand("coop eval run")}},
		}
	}
	return eval.Load(ref)
}

// evalConfigurationRefusal is the rejected-input form of a configuration applyEvalConfiguration
// refuses before the plan: a preset in an agent suite, or a target pinning several accounts.
func evalConfigurationRefusal(c eval.Configuration, err error) error {
	if c.Kind == eval.ConfigPreset {
		return &ui.UsageError{
			Headline: fmt.Sprintf("Cannot evaluate preset %q in an agent suite", c.Label),
			Cause: "An agent suite runs one agent per trial, so it compares targets such as codex.\n" +
				"Compare presets with a loop suite, such as queue.",
			Rows: [][2]string{{"Suites:", "coop eval ls"}, {"Help:", ui.HelpCommand("coop eval run")}},
		}
	}
	return &ui.UsageError{
		Headline: fmt.Sprintf("Invalid configuration %q for %q", c.Label, "coop eval run"),
		Cause:    sentence(err.Error()),
		Rows:     [][2]string{{"Help:", ui.HelpCommand("coop eval run")}},
	}
}

// resolveEvalConfigurations turns each positional into an evaluated configuration, using the same
// target parsing and preset resolution as every other launch. Each positional is its OWN
// configuration — there is no fallback to the preceding one. A malformed target or a word that names
// neither an agent nor a preset is refused here, by name, before any plan is shown.
func (a *app) resolveEvalConfigurations(positionals []string) ([]eval.Configuration, error) {
	configs := make([]eval.Configuration, 0, len(positionals))
	seen := make(map[eval.Configuration]bool, len(positionals))
	for _, who := range positionals {
		var c eval.Configuration
		if isTargetHead(who) {
			t, err := agents.ParseTarget(who)
			if err != nil {
				return nil, targetUsage(err, "coop eval run", "coop eval run <suite> <target|preset>... --timeout 60m")
			}
			// A pinned @account must exist, refused by name before any work — the same promise every
			// other launch makes. A bare target (no account) is left to the provider's own defaults.
			for _, acct := range t.Accounts {
				if err := a.requireProfile(t.Provider, acct); err != nil {
					return nil, err
				}
			}
			c = eval.Configuration{Kind: eval.ConfigTarget, Label: t.String()}
		} else {
			if _, err := a.loadRunPreset("coop eval run", who); err != nil {
				return nil, err
			}
			c = eval.Configuration{Kind: eval.ConfigPreset, Label: who}
		}
		if seen[c] {
			return nil, fmt.Errorf("configuration %q is repeated; use --repeat for deliberate repeated trials", c.Label)
		}
		seen[c] = true
		configs = append(configs, c)
	}
	return configs, nil
}

// evalCompare pairs two sealed runs of the same suite and shows the paired before/after report:
// coverage, pass counts, per-case wins and regressions. It refuses to merge two runs of different
// workloads into one score, and refuses an interrupted (unsealed) run.
func (a *app) evalCompare(args []string) (int, error) {
	const usage = "coop eval compare <before-id> <after-id>"
	for i, arg := range args {
		if i > 1 || strings.HasPrefix(arg, "-") { // a dash word is an option, never a run ID
			return 2, extraArgErr(arg, "coop eval compare", usage, nil)
		}
	}
	if len(args) < 2 {
		name := "before run ID"
		if len(args) == 1 {
			name = "after run ID"
		}
		return 2, ui.MissingArgument(name, "coop eval compare", usage)
	}
	root, err := evalStateRoot()
	if err != nil {
		return 1, err
	}
	cmp, err := eval.Compare(root, args[0], args[1])
	if err != nil {
		return 1, err
	}
	renderEvalComparison(cmp)
	return 0, nil
}

// renderEvalComparison prints a comparison: a table with a column per run, each run's configurations,
// the matched pass-rate change when there is one, then a table with a row per case.
func renderEvalComparison(c *eval.Comparison) {
	fmt.Printf("Comparison: %s\n", evalDisplayText(c.Suite))
	if c.Mismatch != "" {
		printEvalText("⚠ ", c.Mismatch)
	}
	fmt.Println()
	// Passed and graded keep the REQUESTED denominator (never / covered): a pending or errored trial
	// stays in it, so a run can't look better by not finishing. A status neither run has gets no row.
	pal := ui.For(os.Stdout)
	rows := newEvalRows()
	rows.add("", nil, "Before", "After")
	rows.add("Run", nil, evalDisplayText(c.BaseID), evalDisplayText(c.NewID))
	rows.add("Passed", nil, evalFraction(c.Base.Passed, c.Base.Requested), evalFraction(c.New.Passed, c.New.Requested))
	rows.add("Graded", nil, evalFraction(c.Base.Covered(), c.Base.Requested), evalFraction(c.New.Covered(), c.New.Requested))
	rows.addCounts("Failed", pal.Red, c.Base.Failed, c.New.Failed)
	rows.addCounts("Errors", pal.Yellow, c.Base.Errored, c.New.Errored)
	rows.addCounts("Timed out", pal.Yellow, c.Base.TimedOut, c.New.TimedOut)
	rows.addCounts("Pending", pal.Yellow, c.Base.Pending, c.New.Pending)
	// Below the counts, never inside them: change size is a review signal, not a score. Its own
	// coverage row keeps a missing optional cloc from reading like a zero-sized solution.
	baseSize, baseMeasured := evalSizeCells(c.Base.Size, c.Base.Covered())
	newSize, newMeasured := evalSizeCells(c.New.Size, c.New.Covered())
	rows.add("Net code", nil, baseSize, newSize)
	rows.add("Size measured", nil, baseMeasured, newMeasured)
	rows.print("", true)
	for _, note := range []string{evalSizeNote(c.Base.Size.Measured, c.Base.Covered()), evalSizeNote(c.New.Size.Measured, c.New.Covered())} {
		if note != "" {
			fmt.Println("  " + note)
			break // one line says it for both runs
		}
	}
	fmt.Println()
	printEvalText("Before: ", strings.Join(c.Base.Configs, ", "))
	renderEvalRuntimes("  ", c.Base.Runtimes)
	printEvalText("After:  ", strings.Join(c.New.Configs, ", "))
	renderEvalRuntimes("  ", c.New.Runtimes)
	// Each block below starts with its own blank line, so the blocks that print are one line apart
	// whichever of them are missing.
	incomplete := c.Base.Covered() < c.Base.Requested || c.New.Covered() < c.New.Requested
	if incomplete || c.Unpaired != "" {
		fmt.Println()
	}
	if incomplete {
		fmt.Println(pal.Yellow("⚠ Grading is incomplete."))
	}
	if c.Unpaired != "" {
		printEvalText("Paired effects unavailable: ", c.Unpaired)
	}
	if p := c.Paired; p != nil {
		fmt.Println()
		// The matched change, as rows: the figure, its range, and how many pairs it rests on. A range
		// is only shown when every pair was graded. The output states figures and leaves reading them
		// to the person: what the range covers is in docs/evals.md, not repeated on every comparison.
		fmt.Println(pal.Bold("Pass rate, after − before"))
		var rows [][]string
		if e := p.Effect; e != nil {
			rows = append(rows, []string{"Change", fmt.Sprintf("%+.1f percentage points", 100*e.Delta)},
				[]string{"95% range", fmt.Sprintf("%+.1f to %+.1f percentage points", 100*e.Low, 100*e.High)})
		} else {
			rows = append(rows, []string{"Change", "unavailable until every pair is graded"})
		}
		rows = append(rows, []string{"Pairs graded", fmt.Sprintf("%d/%d (%d cases × %d repeats)", p.Graded, p.Requested, p.Cases, p.Repeat)})
		evalTable("  ", rows, false, nil)
		if p.Repeat < 3 {
			fmt.Println("\n  A decision needs at least three repeats per case.")
		}
	}
	if c.Mismatch == "" && len(c.Cases) > 0 {
		// A row per case. The change column exists only for a matched comparison, and a case has a
		// figure in it only when every repeat was graded in both runs.
		header := []string{"Case", "Before", "After"}
		if c.Paired != nil {
			header = append(header, "Change")
		}
		cases := [][]string{header}
		for _, cc := range c.Cases {
			row := []string{evalDisplayText(cc.Case), evalCaseCell(cc.Base), evalCaseCell(cc.New)}
			if c.Paired != nil {
				change := fmt.Sprintf("unavailable (%d/%d pairs graded)", cc.Matched, c.Paired.Repeat)
				if cc.Delta != nil {
					change = fmt.Sprintf("%+.1f points", 100**cc.Delta)
				}
				row = append(row, change)
			}
			cases = append(cases, row)
		}
		fmt.Println("\n" + pal.Bold("Per case"))
		evalTable("  ", cases, true, nil)
	}
	fmt.Printf("\nInspect before: coop eval inspect %s\n", c.BaseID)
	fmt.Printf("Inspect after:  coop eval inspect %s\n", c.NewID)
}

// evalFraction is a count over the trials that were requested.
func evalFraction(n, requested int) string { return fmt.Sprintf("%d/%d", n, requested) }

// evalSizeCells is a run's change size as two table cells: the net change in code lines, and how
// many of its graded trials carried a measurement.
func evalSizeCells(size eval.SizeSummary, graded int) (net, measured string) {
	if size.Measured == 0 {
		return "not measured", fmt.Sprintf("0/%d graded trials", graded)
	}
	return fmt.Sprintf("%+d (%d→%d lines)", size.NetGrowth, size.CodeBefore, size.CodeAfter),
		fmt.Sprintf("%d/%d graded trials", size.Measured, graded)
}

// evalCaseCell is one case's result in one run: passed over requested, then every trial that has no
// verdict, so an ungraded trial is never read as a failure.
func evalCaseCell(c eval.CaseCounts) string {
	cell := fmt.Sprintf("%d/%d passed", c.Passed, c.Requested)
	for _, st := range []struct {
		n       int
		one, n2 string
	}{{c.Errored, "error", "errors"}, {c.TimedOut, "timed out", "timed out"}, {c.Pending, "pending", "pending"}} {
		if st.n == 1 {
			cell += fmt.Sprintf(", 1 %s", st.one)
		} else if st.n > 1 {
			cell += fmt.Sprintf(", %d %s", st.n, st.n2)
		}
	}
	return cell
}

// evalSizeNote names what a missing change size needs: only when trials were graded and none was
// measured. A partly measured run has cloc and another cause (output it could not parse, a language
// it does not know), and the coverage row says how much is missing.
func evalSizeNote(measured, graded int) string {
	if graded > 0 && measured == 0 {
		return "Change size needs the optional cloc tool."
	}
	return ""
}

// evalRows collects the rows of a results table, with a color for the value cells of some rows: red
// for failures, yellow for trials without a verdict. A zero is never colored.
type evalRows struct {
	rows  [][]string
	tones map[int]func(string) string
}

func newEvalRows() *evalRows {
	return &evalRows{tones: map[int]func(string) string{}}
}

func (r *evalRows) add(label string, tone func(string) string, cells ...string) {
	if tone != nil {
		r.tones[len(r.rows)] = tone
	}
	r.rows = append(r.rows, append([]string{label}, cells...))
}

// addCounts adds a status row, unless no run has a trial in that status.
func (r *evalRows) addCounts(label string, tone func(string) string, counts ...int) {
	total, cells := 0, make([]string, len(counts))
	for i, n := range counts {
		total += n
		cells[i] = strconv.Itoa(n)
	}
	if total > 0 {
		r.add(label, tone, cells...)
	}
}

func (r *evalRows) print(indent string, header bool) {
	evalTable(indent, r.rows, header, func(row, col int, cell string) string {
		if tone := r.tones[row]; tone != nil && col > 0 && strings.TrimSpace(cell) != "0" {
			return tone(cell)
		}
		return cell
	})
}

// evalTable prints rows as left-aligned columns three spaces apart. With header set, the first row is
// bold. paint, when not nil, styles one cell by its row and column AFTER it is padded as plain text,
// so a color never shifts a column. A row's last cell is not padded. An empty row prints a blank line.
func evalTable(indent string, rows [][]string, header bool, paint func(row, col int, cell string) string) {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	pal := ui.For(os.Stdout)
	for n, row := range rows {
		if len(row) == 0 {
			fmt.Println() // a blank line between groups that share the label column
			continue
		}
		cells := make([]string, len(row))
		for i, cell := range row {
			if i < len(row)-1 {
				cell = ui.PadRight(cell, widths[i])
			}
			if paint != nil {
				cell = paint(n, i, cell)
			}
			cells[i] = cell
		}
		line := indent + strings.Join(cells, "   ")
		if header && n == 0 {
			line = pal.Bold(line)
		}
		fmt.Println(line)
	}
}

// evalStateRoot is the owner-private eval results directory, outside every candidate mount.
func evalStateRoot() (string, error) {
	base, err := config.StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "coop", "eval"), nil
}

// evalInit scaffolds a custom suite: a working agent example and a documented loop example, so a
// user can copy the shape rather than learn the schema from an error. Create-only — it refuses to
// write into a directory that already has a suite.
func (a *app) evalInit(args []string) (int, error) {
	for i, arg := range args {
		if i > 0 || strings.HasPrefix(arg, "-") { // a dash word is an option, never a folder to create
			return 2, extraArgErr(arg, "coop eval init", "coop eval init <dir>", nil)
		}
	}
	if len(args) == 0 {
		return 2, ui.MissingArgument("folder", "coop eval init", "coop eval init ./evals/my-suite")
	}
	dir := args[0]
	manifest := filepath.Join(dir, "suite.yaml")
	if _, err := os.Stat(manifest); err == nil {
		return 1, fmt.Errorf("%s already exists; eval init never overwrites a suite", manifest)
	}
	if err := eval.Scaffold(dir); err != nil {
		return 1, err
	}
	fmt.Printf("Wrote a starter suite to %s\n", dir)
	fmt.Printf("Dry run: coop eval run %s codex --timeout 12m --dry-run\n", shellword.Quote(manifest))
	fmt.Println("Edit suite.yaml and its fixture/verifier, then remove --dry-run to execute.")
	return 0, nil
}

// parseEvalRunArgs splits `run` into the suite, the target/preset positionals and the flags. The
// suite is the first positional; every positional after it is a configuration; flags may appear
// anywhere. Defaults: one repetition, one worker, no cost limit; a real run needs an explicit
// --timeout.
func parseEvalRunArgs(args []string) (suite string, positionals []string, opts eval.Options, err error) {
	const cmd = "coop eval run"
	args = splitEqualsOptions(args, "--jobs", "--repeat", "--timeout", "--loop-config")
	opts = eval.Options{Jobs: 1, Repeat: 1}
	seen := map[string]bool{}
	takeValue := func(flag string, i *int) (string, error) {
		if seen[flag] {
			return "", ui.RepeatedOption(flag, cmd)
		}
		seen[flag] = true
		if *i+1 >= len(args) || strings.HasPrefix(args[*i+1], "--") {
			return "", ui.MissingOptionValue(flag, cmd, "coop eval run <suite> <target|preset>... --timeout 60m")
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--jobs":
			v, e := takeValue(arg, &i)
			if e != nil {
				return "", nil, opts, e
			}
			if opts.Jobs, err = positiveInt(arg, v); err != nil {
				return "", nil, opts, err
			}
		case arg == "--repeat":
			v, e := takeValue(arg, &i)
			if e != nil {
				return "", nil, opts, e
			}
			if opts.Repeat, err = positiveInt(arg, v); err != nil {
				return "", nil, opts, err
			}
		case arg == "--timeout":
			v, e := takeValue(arg, &i)
			if e != nil {
				return "", nil, opts, e
			}
			d, de := time.ParseDuration(v)
			if de != nil || d <= 0 {
				return "", nil, opts, ui.InvalidOptionValue(v, arg, cmd, "not a positive duration", "60m")
			}
			opts.Timeout = d
		case arg == "--dry-run":
			if seen[arg] {
				return "", nil, opts, ui.RepeatedOption(arg, cmd)
			}
			seen[arg] = true
			opts.DryRun = true
		case arg == "--loop-config":
			if opts.LoopConfigOverride, err = takeValue(arg, &i); err != nil {
				return "", nil, opts, err
			}
		case strings.HasPrefix(arg, "-"):
			return "", nil, opts, ui.UnknownOptionAmong(arg, "coop eval run", evalRunOptions)
		case suite == "":
			suite = arg
		default:
			positionals = append(positionals, arg)
		}
	}
	// A real run's whole-invocation deadline is required, not defaulted: an eval launches real models,
	// and the one number that bounds what it can spend should be a decision the operator made, not
	// one Coop guessed. A preview launches nothing, so it runs without one and its plan says so.
	if suite == "" {
		return "", nil, opts, ui.MissingArgument("suite", cmd, "coop eval run <suite> <target|preset>... --timeout 60m")
	}
	if opts.Timeout <= 0 && !opts.DryRun {
		return "", nil, opts, ui.MissingArgument("--timeout", cmd, "coop eval run <suite> <target|preset>... --timeout 60m")
	}
	return suite, positionals, opts, nil
}

func positiveInt(flag, value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, ui.InvalidOptionValue(value, flag, "coop eval run", "not a positive whole number", "3")
	}
	return n, nil
}

// renderEvalPlan shows the matrix before any work: the suite, its cases, every configuration, the
// repetitions, the effective workers and the total deadline. A runtime-profile case's image and
// platform resolve only at execution, and the preview says so rather than faking them.
func renderEvalPlan(p *eval.Plan, frozen []eval.FrozenConfig) {
	kind := "agent"
	if p.Suite.IsLoop() {
		kind = "loop"
	}
	// One table of labeled facts in three groups: what runs, with what, and how much of it.
	facts := [][]string{
		{"Suite", fmt.Sprintf("%s (%s runner, %s)", evalDisplayText(p.Suite.Name), kind, ui.Count(len(p.Suite.Cases), "case"))},
		{"Workload", eval.WorkloadFingerprint(p.Suite).Short()},
	}
	if p.Suite.IsLoop() {
		facts = append(facts, []string{"Loop config", p.LoopConfig})
	}
	facts = append(facts, nil)
	for i, c := range p.Configs {
		label := "Configuration"
		if i > 0 {
			label = ""
		}
		facts = append(facts, []string{label, fmt.Sprintf("%s (%s) [config %s, build %s]", c.Label, c.Kind,
			frozen[i].Fingerprint().Short(), frozen[i].Build)})
	}
	deadline := "not set. A real run needs --timeout, which limits preparation, trials and grading."
	if p.Timeout > 0 {
		deadline = evalDuration(p.Timeout) + " from command start (stops preparation, trials and grading)"
	}
	facts = append(facts, nil,
		[]string{"Trials", fmt.Sprintf("%s x %s x %s = %s", ui.Count(len(p.Suite.Cases), "case"),
			ui.Count(len(p.Configs), "configuration"), ui.Count(p.Repeat, "repeat"), ui.Count(p.Trials(), "trial"))},
		[]string{"Workers", strconv.Itoa(p.Jobs)},
		[]string{"Deadline", deadline})
	evalTable("", facts, false, nil)
	fmt.Println()
	cases := [][]string{{"Case", "Budget"}}
	for _, c := range p.Suite.Cases {
		cases = append(cases, []string{evalDisplayText(c.ID), evalDuration(time.Duration(c.Timeout))})
	}
	evalTable("", cases, true, nil)
	for _, c := range p.Suite.Cases {
		if r := c.Runtime; r != nil {
			fmt.Println()
			printEvalText("", fmt.Sprintf("%s runs in a runtime profile:", c.ID))
			printEvalText("  ", fmt.Sprintf("%s: %s, candidate %s, verifier %s; 1 CPU / 2 GiB / 128 PIDs", eval.ProfileProtocol, r.Workdir,
				evalDuration(time.Duration(r.AgentTimeout)), evalDuration(time.Duration(r.VerifierTimeout))))
			fmt.Println("  Storage: declared 10 GiB; quota unenforced and usage unmeasured.")
			fmt.Println("  Image/platform unresolved until execution; dry-run workload fingerprint is provisional.")
		}
	}
	fmt.Println()
	fmt.Println("Isolation: operator MCP servers and COOP_RUN_ARGS are omitted from trials")
	fmt.Println("Native web search/fetch: disabled (not an authenticated-request firewall)")
}

// evalDuration is a duration without the zero units Go prints after the last one that counts:
// "35m", not "35m0s", and "2h", not "2h0m0s".
func evalDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
