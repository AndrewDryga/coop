package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/eval"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestEvalRunImageIgnoresCurrentCheckout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(dir, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent", "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent", "project.yaml"), []byte("unreadable"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	managed := &config.Config{BaseImage: box.ManagedBaseRepository}
	box.ResolveBaseImage(managed)
	if !box.IsManagedBase(managed.BaseImage) {
		t.Fatalf("managed base was not resolved: %q", managed.BaseImage)
	}
	for _, tc := range []struct {
		name, base, override, want string
	}{
		{"base", "worker-base:fixed", "", "worker-base:fixed"},
		{"override", "worker-base:fixed", "operator:image", "operator:image"},
		{"managed base", box.ManagedBaseRepository, "", managed.BaseImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{cfg: &config.Config{BaseImage: tc.base, ImageOverride: tc.override}, rt: runtime.Runtime{Name: shim}, rtSet: true}
			plan := &eval.Plan{Suite: &eval.Suite{Cases: []eval.Case{{ID: "default-image"}}}}
			code, err := a.executeEvalRun(context.Background(), plan, nil)
			if code != 1 || err == nil || !strings.Contains(err.Error(), "the box image "+tc.want+" is not built yet") {
				t.Fatalf("image preflight = (%d, %v), want %q", code, err, tc.want)
			}
		})
	}
}

func TestParseEvalRunArgs(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantSuite   string
		wantConfigs []string
		wantJobs    int
		wantRepeat  int
		wantTimeout time.Duration
		wantLoop    string
		wantErr     string
	}{
		{"suite and two configs", []string{"./s.yaml", "codex", "frontier", "--timeout", "60m"}, "./s.yaml", []string{"codex", "frontier"}, 1, 1, time.Hour, "", ""},
		{"flags interleaved", []string{"./s.yaml", "--jobs", "4", "codex", "--repeat", "3", "--timeout", "30m"}, "./s.yaml", []string{"codex"}, 4, 3, 30 * time.Minute, "", ""},
		{"loop config override", []string{"./s.yaml", "frontier", "--timeout", "60m", "--loop-config", ".agent/loop.yaml"}, "./s.yaml", []string{"frontier"}, 1, 1, time.Hour, ".agent/loop.yaml", ""},
		// A real run needs an explicit --timeout covering preparation, trials and grading; a preview
		// launches nothing, so it needs none.
		{"no timeout", []string{"./s.yaml", "codex"}, "", nil, 0, 0, 0, "", "Missing --timeout"},
		{"dry run needs no timeout", []string{"./s.yaml", "codex", "--dry-run"}, "./s.yaml", []string{"codex"}, 1, 1, 0, "", ""},
		{"missing flag value", []string{"./s.yaml", "codex", "--jobs"}, "", nil, 0, 0, 0, "", `Missing value for "--jobs"`},
		{"flag is not loop config path", []string{"./s.yaml", "codex", "--loop-config", "--dry-run", "--timeout", "10m"}, "", nil, 0, 0, 0, "", `Missing value for "--loop-config"`},
		{"repeated flag", []string{"./s.yaml", "codex", "--jobs", "2", "--jobs", "3", "--timeout", "10m"}, "", nil, 0, 0, 0, "", `Option "--jobs" can only be used once`},
		{"zero jobs", []string{"./s.yaml", "codex", "--jobs", "0", "--timeout", "10m"}, "", nil, 0, 0, 0, "", `Invalid value "0" for "--jobs"`},
		{"non-number repeat", []string{"./s.yaml", "codex", "--repeat", "lots", "--timeout", "10m"}, "", nil, 0, 0, 0, "", `Invalid value "lots" for "--repeat"`},
		{"bad timeout", []string{"./s.yaml", "codex", "--timeout", "soon"}, "", nil, 0, 0, 0, "", `Invalid value "soon" for "--timeout"`},
		{"unknown flag", []string{"./s.yaml", "codex", "--turbo", "--timeout", "10m"}, "", nil, 0, 0, 0, "", `Unknown option "--turbo"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			suite, configs, opts, err := parseEvalRunArgs(c.args)
			if (err != nil) != (c.wantErr != "") {
				t.Fatalf("err = %v, wantErr %q", err, c.wantErr)
			}
			if c.wantErr != "" {
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %q, want %q", err, c.wantErr)
				}
				return
			}
			if suite != c.wantSuite || strings.Join(configs, ",") != strings.Join(c.wantConfigs, ",") ||
				opts.Jobs != c.wantJobs || opts.Repeat != c.wantRepeat || opts.Timeout != c.wantTimeout ||
				opts.LoopConfigOverride != c.wantLoop {
				t.Errorf("parse(%v) = suite %q configs %v jobs %d repeat %d timeout %s loop %q",
					c.args, suite, configs, opts.Jobs, opts.Repeat, opts.Timeout, opts.LoopConfigOverride)
			}
		})
	}
}

func TestEvalCompareNamesTheMissingOrExtraRunID(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing before", nil, "Missing before run ID"},
		{"missing after", []string{"before"}, "Missing after run ID"},
		{"extra", []string{"before", "after", "third"}, `Unexpected argument "third"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := (&app{}).evalCompare(tc.args)
			if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "coop eval compare <before-id> <after-id>") {
				t.Errorf("evalCompare(%q) = (%d, %v), want input refusal naming %q and the usage", tc.args, code, err, tc.want)
			}
		})
	}
}

// A duration drops the zero units Go prints after the last one that counts, and keeps every unit
// that carries a value.
func TestEvalDurationDropsTrailingZeroUnits(t *testing.T) {
	for d, want := range map[time.Duration]string{
		35 * time.Minute: "35m", 2 * time.Hour: "2h", 90 * time.Minute: "1h30m",
		10*time.Minute + 30*time.Second: "10m30s", 45 * time.Second: "45s", time.Hour + 5*time.Second: "1h0m5s",
	} {
		if got := evalDuration(d); got != want {
			t.Errorf("evalDuration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderEvalPlanSeparatesSections(t *testing.T) {
	p := &eval.Plan{
		Suite: &eval.Suite{Version: 1, Name: "demo", Runner: eval.RunnerAgent,
			Cases: []eval.Case{{ID: "case-one", Timeout: eval.Duration(10 * time.Minute)}}},
		Configs: []eval.Configuration{{Kind: eval.ConfigTarget, Label: "codex"}},
		Repeat:  1, Jobs: 1, Timeout: 35 * time.Minute,
	}
	frozen := []eval.FrozenConfig{{Kind: eval.ConfigTarget, Label: "codex",
		Build: eval.BuildIdentity{Version: "test-build"}}}
	out := captureStdout(t, func() { renderEvalPlan(p, frozen) })
	// A blank line separates the suite, its configurations, the size of the run, the cases and the
	// isolation notes. A deadline reads "35m", never Go's "35m0s".
	for _, boundary := range []string{
		eval.WorkloadFingerprint(p.Suite).Short() + "\n\nConfiguration ",
		"build test-build]\n\nTrials ",
		"35m from command start (stops preparation, trials and grading)\n\nCase ",
		"10m\n\nIsolation:",
		"omitted from trials\nNative web search/fetch: disabled (not an authenticated-request firewall)\n",
	} {
		if !strings.Contains(out, boundary) {
			t.Errorf("plan lacks section boundary %q:\n%s", boundary, out)
		}
	}
}

func TestEvalRunExitCodeRequiresGradingCoverage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts map[eval.TrialStatus]int
		want   int
	}{
		{"all passed", map[eval.TrialStatus]int{eval.TrialPassed: 3}, 0},
		{"graded failure", map[eval.TrialStatus]int{eval.TrialPassed: 2, eval.TrialFailed: 1}, 0},
		{"all execution errors", map[eval.TrialStatus]int{eval.TrialError: 3}, 1},
		{"execution error", map[eval.TrialStatus]int{eval.TrialPassed: 2, eval.TrialError: 1}, 1},
		{"timeout", map[eval.TrialStatus]int{eval.TrialPassed: 2, eval.TrialTimedOut: 1}, 1},
		{"pending", map[eval.TrialStatus]int{eval.TrialPassed: 2, eval.TrialPending: 1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := evalRunExitCode(eval.RunSummary{Requested: 3, Counts: tc.counts}); got != tc.want {
				t.Fatalf("exit code = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEvalHelpRunExamplesParse(t *testing.T) {
	examples, dryRuns := 0, 0
	for _, line := range strings.Split(commandHelp["eval"]+commandHelp["eval run"]+commandHelp["eval init"], "\n") {
		if !strings.HasPrefix(line, " ") {
			continue // a page's unindented title is not an executable example
		}
		args, ok := strings.CutPrefix(strings.TrimSpace(line), "coop eval run ")
		if !ok || strings.Contains(args, "<") {
			continue // the command index is syntax, not a runnable example
		}
		examples++
		_, _, opts, err := parseEvalRunArgs(strings.Fields(args))
		if err != nil {
			t.Errorf("documented example %q: %v", line, err)
		}
		if opts.DryRun {
			dryRuns++
		}
	}
	if examples == 0 || dryRuns == 0 {
		t.Fatal("eval help needs runnable examples, including a spend-free dry run")
	}
}

func TestDocsEvalDiscoveryAndFocusedHelp(t *testing.T) {
	for _, cfg := range []*config.Config{freshConfig(t), signedInConfig(t)} {
		if out := helpText(cfg); !strings.Contains(out, "EVALUATIONS") || !strings.Contains(out, "coop eval") {
			t.Fatalf("eval is not discoverable from root help:\n%s", out)
		}
	}
	for _, verb := range evalCommands {
		page := "eval " + verb
		want, ok := commandHelp[page]
		if !ok || !strings.Contains(want, "Usage: coop "+page) {
			t.Errorf("missing focused help for %s", page)
			continue
		}
		out := captureStdout(t, func() {
			if code, err := helpForPath([]string{"eval", verb}, &config.Config{}, true); code != 0 || err != nil {
				t.Errorf("help %s: %d, %v", page, code, err)
			}
		})
		if !strings.Contains(out, want) {
			t.Errorf("leaf help did not route to %s", page)
		}
	}
	for _, path := range []string{"docs/evals.md", "site/docs.html"} {
		data, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"eval run core codex --timeout 35m --dry-run", "eval inspect", "eval compare", "eval init", "eval runs"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s lacks eval workflow entry %q", path, want)
			}
		}
	}
}

func TestEvalStarterAndScaffoldHintsPreviewSupportedTargets(t *testing.T) {
	a := &app{}
	listing := captureStdout(t, func() {
		if code, err := a.evalList(nil); code != 0 || err != nil {
			t.Fatalf("ls = %d, %v", code, err)
		}
	})
	if !strings.Contains(listing, "coop eval run core codex --timeout 35m --dry-run") || strings.Contains(listing, "core <target|preset>") {
		t.Fatalf("starter hint is not a supported preview:\n%s", listing)
	}
	dir := filepath.Join(t.TempDir(), "my suite")
	out := captureStdout(t, func() {
		if code, err := a.evalInit([]string{dir}); code != 0 || err != nil {
			t.Fatalf("init = %d, %v", code, err)
		}
	})
	if !strings.Contains(out, "'"+filepath.Join(dir, "suite.yaml")+"' codex --timeout 12m --dry-run") || strings.Contains(out, "<target|preset>") {
		t.Fatalf("scaffold hint is not a copyable supported preview:\n%s", out)
	}
}

// A preview launches nothing, so --timeout is a requirement of a real run only: the preview shows
// the whole plan in counted words and says the deadline is not set, and a real run without one is
// still refused as input.
func TestEvalDryRunNeedsNoTimeout(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	suite := trialSuite(t)
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	out := captureStdout(t, func() {
		code, err := a.evalRun([]string{suite.Path, "codex", "codex:gpt-5.6", "--repeat", "2", "--dry-run"})
		if code != 0 || err != nil {
			t.Fatalf("dry run without --timeout = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		`Suite\s+trial-suite \(agent runner, 1 case\)\n`,
		`Trials\s+1 case x 2 configurations x 2 repeats = 4 trials\n`,
		`Deadline\s+not set\. A real run needs --timeout, which limits preparation, trials and grading\.\n`,
		`Dry run: nothing was launched\.`,
	} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "(s)") {
		t.Errorf("preview counts with (s) instead of words:\n%s", out)
	}
	code, err := a.evalRun([]string{suite.Path, "codex"})
	if usage := asUsage(err); code != 2 || usage == nil || !strings.Contains(usage.Headline, "--timeout") {
		t.Errorf("real run without --timeout = (%d, %v), want the missing-option refusal", code, err)
	}
}

// The who-runs slot takes an agent or a preset, so a word that is neither is refused as rejected
// input naming both (exit 2), the same in coop eval run as in coop loop, never as a missing preset
// or a failed run. A malformed target is the same kind of mistake.
func TestEvalRunRefusesAnUnknownAgentOrPresetAsInput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := evalTestRepo(t)
	if err := tasks.ScaffoldStateDirs(filepath.Join(repo, tasks.TasksRoot)); err != nil {
		t.Fatal(err)
	}
	a := func() *app {
		return &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), RuntimeName: "coop-no-such-runtime-xyz"}}
	}
	offer := "Name an agent (" + ui.List(agents.Names(), "or") + ") or a preset listed by coop presets."
	for _, tc := range []struct {
		args        []string
		want, cause string
	}{
		// A mistyped suite is the same kind of mistake: neither a starter nor a path to a suite.
		{[]string{"eval", "run", "cor", "codex", "--dry-run"}, `Unknown suite "cor" for "coop eval run"`,
			"Name a starter suite (core or queue), or give the path to your own suite.yaml."},
		{[]string{"eval", "run", "core", "nosuchagent", "--dry-run"}, `Unknown agent or preset "nosuchagent" for "coop eval run"`, offer},
		{[]string{"eval", "run", "core", "Codex", "--timeout", "35m"}, `Unknown agent or preset "Codex" for "coop eval run"`, offer},
		{[]string{"loop", "nosuchagent"}, `Unknown agent or preset "nosuchagent" for "coop loop"`, offer},
		{[]string{"eval", "run", "core", "nope:model", "--dry-run"}, `Unknown agent "nope:model" for "coop eval run"`, ""},
	} {
		code, err := a().dispatch(tc.args)
		usage := asUsage(err)
		if code != 2 || usage == nil || usage.Headline != tc.want || tc.cause != "" && usage.Cause != tc.cause {
			t.Errorf("coop %s = (%d, %v); want exit 2 with %q", strings.Join(tc.args, " "), code, err, tc.want)
		}
	}
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := eval.ListRuns(root); err != nil || len(ids) != 0 {
		t.Fatalf("refused input left run records: %v, %v", ids, err)
	}
}

// A target that pins several accounts is refused before the plan as rejected input, in the block.
func TestEvalPreflightRefusesAnAccountLadder(t *testing.T) {
	c := eval.Configuration{Kind: eval.ConfigTarget, Label: "codex@work,personal"}
	_, err := applyEvalConfiguration(freshConfig(t), eval.FrozenConfig{Kind: c.Kind, Label: c.Label})
	want := "\n✗ Invalid configuration \"codex@work,personal\" for \"coop eval run\"\n\n" +
		"      Configuration \"codex@work,personal\" names 2 accounts, and an eval configuration must pin exactly one.\n\n" +
		"  Help: coop help eval run\n"
	if got := usageBlock(t, evalConfigurationRefusal(c, err)); got != want {
		t.Errorf("account ladder refusal:\n%s\nwant\n%s", got, want)
	}
}

func TestEvalPreflightRefusesPresetBeforeRecordingAnAgentRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := evalTestRepo(t)
	writePresetFile(t, repo, "demo", "lead:\n  agent: [codex]\n")
	a := &app{cfg: &config.Config{RepoOverride: repo, RuntimeName: "coop-no-such-runtime-xyz"}}
	for _, dry := range []bool{true, false} {
		args := []string{"core", "demo", "--timeout", "35m"}
		if dry {
			args = append(args, "--dry-run")
		}
		out := captureStdout(t, func() {
			code, err := a.evalRun(args)
			if usage := asUsage(err); code != 2 || usage == nil || usage.Headline != `Cannot evaluate preset "demo" in an agent suite` ||
				!strings.Contains(usage.Cause, "Compare presets with a loop suite") {
				t.Errorf("unsupported agent preset (dry=%v): code %d, err %v", dry, code, err)
			}
		})
		if strings.Contains(out, "Suite:") {
			t.Errorf("unsupported configuration was advertised as executable:\n%s", out)
		}
	}
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := eval.ListRuns(root); err != nil || len(ids) != 0 {
		t.Fatalf("refused input left run records: %v, %v", ids, err)
	}
}

func TestEvalDryRunShowsContentFrozenWorkloadWithoutLeavingARun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	suite := trialSuite(t)
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	staged, err := eval.StageSuite(context.Background(), t.TempDir(), suite)
	if err != nil {
		t.Fatal(err)
	}
	want := eval.WorkloadFingerprint(staged).Short()
	out := captureStdout(t, func() {
		code, err := a.evalRun([]string{suite.Path, "codex", "--timeout", "10m", "--dry-run"})
		if code != 0 || err != nil {
			t.Fatalf("dry run: %d, %v", code, err)
		}
	})
	if !regexp.MustCompile(`Workload\s+` + want + `\n`).MatchString(out) {
		t.Fatalf("dry run did not show the staged content hash %s:\n%s", want, out)
	}
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("dry run left staged inputs or a run: %v, %v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(suite.Dir, "verifiers/hello/expected.txt"), []byte("new expectation"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := captureStdout(t, func() {
		code, err := a.evalRun([]string{suite.Path, "codex", "--timeout", "10m", "--dry-run"})
		if code != 0 || err != nil {
			t.Fatalf("second dry run: %d, %v", code, err)
		}
	})
	if strings.Contains(second, "[workload "+want+"]") {
		t.Fatal("an edited verifier kept the old dry-run workload identity")
	}
}

func TestEvalExpiredPreparationLeavesNoRunOrStagedInputs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	suite := trialSuite(t)
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	code, err := a.evalRun([]string{suite.Path, "codex", "--timeout", "1ns"})
	if code != 1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired preparation = code %d, err %v", code, err)
	}
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil && !os.IsNotExist(err) || len(entries) != 0 {
		t.Fatalf("expired preparation left state: %v, %v", entries, err)
	}
}

// Trial boxes run in their own process groups, so the terminal's Ctrl-C never reaches them: the
// signal must cancel the run. The trial's box sees its context end, the command exits 130, and the
// run is left unsealed with the trial marked as stopped, not timed out.
func TestEvalRunInterruptStopsTrialBoxesAndLeavesTheRunUnsealed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	suite := trialSuite(t)
	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Keeps the test process alive on the old code, which installs no handler and would die of it.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGHUP)
	defer signal.Stop(guard)

	stopped := make(chan bool, 1)
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir(), BaseImage: "worker-base:fixed"}, rt: runtime.Runtime{Name: shim}, rtSet: true}
	a.evalRunBox = func(spec box.RunSpec) (int, error) {
		if spec.Agent == "" {
			return 0, nil // grading never comes after an interrupt
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Error(err)
		}
		select {
		case <-spec.Ctx.Done():
			stopped <- true
			return 1, spec.Ctx.Err()
		case <-time.After(10 * time.Second):
			stopped <- false
			return 1, errors.New("the trial box was never stopped")
		}
	}
	code, err := a.evalRun([]string{suite.Path, "codex", "--timeout", "10m"})
	if !<-stopped {
		t.Fatal("the signal did not end the trial box's context")
	}
	if code != interruptedStatus || err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("interrupted eval run = (%d, %v), want exit 130 and an interrupted error", code, err)
	}
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := eval.ListRuns(root)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v", runs, err)
	}
	if _, sealed, err := eval.LoadSummary(root, runs[0]); err != nil || sealed {
		t.Fatalf("the interrupted run was sealed: %v, %v", sealed, err)
	}
	trials, err := eval.LoadTrials(root, runs[0])
	if err != nil || len(trials) != 1 || trials[0].Status != eval.TrialRunning || !strings.Contains(trials[0].Detail, "interrupted") {
		t.Fatalf("trial records = %+v, %v; want the stopped trial marked interrupted", trials, err)
	}
}

// A bad target or a missing preset is refused during resolution, before any plan or provider work.
func TestResolveEvalConfigurationsRefusesBadPositionals(t *testing.T) {
	cfg := &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}
	a := &app{cfg: cfg}
	if _, err := a.resolveEvalConfigurations([]string{"codex:bad:model:extra"}); err == nil {
		t.Error("a malformed target was accepted")
	}
	if _, err := a.resolveEvalConfigurations([]string{"no-such-preset-xyz"}); err == nil {
		t.Error("a missing preset was accepted")
	}
	if err := os.MkdirAll(cfg.AgentProfileDir("codex", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.resolveEvalConfigurations([]string{"codex@work,missing"}); err == nil || !strings.Contains(err.Error(), `account named "missing"`) {
		t.Errorf("a missing second account was not named: %v", err)
	}
	// A well-formed bare target resolves to a target configuration.
	configs, err := a.resolveEvalConfigurations([]string{"codex"})
	if err != nil {
		t.Fatalf("codex should resolve: %v", err)
	}
	if len(configs) != 1 || configs[0].Kind != "target" || configs[0].Label != "codex" {
		t.Errorf("codex resolved to %+v", configs)
	}
	if _, err := a.resolveEvalConfigurations([]string{"codex", "codex"}); err == nil || !strings.Contains(err.Error(), "--repeat") {
		t.Errorf("duplicate paid configuration was not refused with repetition guidance: %v", err)
	}
}

// A plan the options make impossible is rejected input (exit 2, as the help page says), not a run
// that could not start.
func TestEvalRunRefusesAnImpossiblePlanAsInput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	suite := trialSuite(t)
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	loopConfig := filepath.Join(t.TempDir(), "loop.yaml")
	if err := os.WriteFile(loopConfig, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"--loop-config on an agent suite": {suite.Path, "codex", "--timeout", "10m", "--loop-config", loopConfig, "--dry-run"},
		"--timeout below a case budget":   {suite.Path, "codex", "--timeout", "1s", "--dry-run"},
	} {
		if code, err := a.evalRun(args); code != 2 || err == nil {
			t.Errorf("%s = (%d, %v), want exit 2", name, code, err)
		}
	}
}
