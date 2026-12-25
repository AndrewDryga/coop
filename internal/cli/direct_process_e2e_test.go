//go:build providere2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

type directProviderContract struct {
	base           []string
	modelEnv       string
	effortEnv      string
	supportsEffort bool
	effortFlag     func(string) []string
	// models are the configured default and the explicit target model, efforts their levels.
	models          [2]string
	efforts         [2]string
	commandOverride string
}

var directProviderContracts = map[string]directProviderContract{
	"antigravity": {
		base: []string{"agy", "--dangerously-skip-permissions"}, supportsEffort: true,
		effortFlag: func(level string) []string { return []string{"--effort", level} },
		models:     [2]string{"env-antigravity", "target-antigravity"}, efforts: [2]string{"medium", "high"},
		commandOverride: "agy --dangerously-skip-permissions --model baked-antigravity --effort low",
	},
	"claude": {
		base: []string{"claude", "--dangerously-skip-permissions"}, modelEnv: "ANTHROPIC_MODEL",
		effortEnv: "CLAUDE_CODE_EFFORT_LEVEL", supportsEffort: true,
		effortFlag: func(level string) []string { return []string{"--effort", level} },
		models:     [2]string{"env-claude", "target-claude"}, efforts: [2]string{"medium", "high"},
		commandOverride: "claude --dangerously-skip-permissions --model baked-claude --effort low",
	},
	"codex": {
		base: []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}, supportsEffort: true,
		effortFlag: func(level string) []string { return []string{"-c", "model_reasoning_effort=" + level} },
		models:     [2]string{"env-codex", "target-codex"}, efforts: [2]string{"medium", "high"},
		commandOverride: "codex --dangerously-bypass-approvals-and-sandbox --model baked-codex -c model_reasoning_effort=low",
	},
	"grok": {
		base: []string{"grok", "--permission-mode", "bypassPermissions"}, supportsEffort: true,
		effortFlag: func(level string) []string { return []string{"--reasoning-effort", level} },
		models:     [2]string{"env-grok", "target-grok"}, efforts: [2]string{"medium", "high"},
		commandOverride: "grok --permission-mode bypassPermissions --model baked-grok --reasoning-effort low",
	},
}

// scriptedConsultTimeout is the suite's COOP_CONSULT_TIMEOUT in seconds: the fixture guard's deadline.
const scriptedConsultTimeout = int(wait.Deadline / time.Second)

type directProcessSuite struct {
	layout       procharness.Layout
	coopBin      string
	env          []string
	scenarioPath string
	providers    []string
	allCredKeys  []string
	repoHead     string
}

func TestProviderScriptedDirectMatrix(t *testing.T) {
	suite := newDirectProcessSuite(t)
	for _, provider := range suite.providers {
		provider := provider
		contract := directProviderContracts[provider]
		t.Run(provider, func(t *testing.T) {
			t.Run("marked default and configured precedence", func(t *testing.T) {
				result, trace := suite.session(t, []string{provider}, processScenario(provider, nil, 0, ""))
				assertDirectSuccess(t, result, provider, "fixture-ok-"+provider)
				model, effort := contract.models[0], contract.efforts[0]
				assertDirectRunContract(t, suite, trace, provider, "personal", directExpectedArgv(contract, model, effort, nil), model, effort, noOrphanBoxSweep)
			})

			t.Run("explicit target account and forwarding", func(t *testing.T) {
				model, effort := contract.models[1], contract.efforts[1]
				target := provider + ":" + model
				if effort != "" {
					target += "/" + effort
				}
				target += "@work"
				extra := []string{"--fixture-flag", "fixture-value"}
				result, trace := suite.session(t, append([]string{target, "--"}, extra...), processScenario(provider, nil, 0, ""))
				assertDirectSuccess(t, result, provider, "fixture-ok-"+provider)
				assertDirectRunContract(t, suite, trace, provider, "work", directExpectedArgv(contract, model, effort, extra), model, effort, noOrphanBoxSweep)
			})

			if contract.supportsEffort {
				t.Run("effort only target", func(t *testing.T) {
					result, trace := suite.session(t, []string{provider + "/high@work"}, processScenario(provider, nil, 0, ""))
					assertDirectSuccess(t, result, provider, "fixture-ok-"+provider)
					assertDirectRunContract(t, suite, trace, provider, "work", directExpectedArgv(contract, contract.models[0], "high", nil), contract.models[0], "high", noOrphanBoxSweep)
				})
			}

			t.Run("exit propagation", func(t *testing.T) {
				result, trace := suite.session(t, []string{provider}, processScenario(provider, nil, 23, ""))
				if result.Err != nil || result.ExitCode != 23 {
					t.Fatalf("coop %s exit = %d, err %v\nstdout:\n%s\nstderr:\n%s", provider, result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				for _, source := range []string{"provider", "runtime"} {
					event := oneProcessEvent(t, trace, source, "exit")
					if event.ExitCode == nil || *event.ExitCode != 23 {
						t.Fatalf("%s exit trace = %#v", source, event)
					}
				}
			})

			t.Run("cancellation", func(t *testing.T) {
				suite.cancelReadyProvider(t, provider)
			})

			for _, suffix := range []string{"@ghost", "@work,personal"} {
				suffix := suffix
				t.Run("reject "+strings.TrimPrefix(suffix, "@"), func(t *testing.T) {
					result, trace := suite.run(t, []string{provider + suffix}, processScenario(provider, nil, 0, ""))
					if result.ExitCode != 2 || result.Err != nil || len(trace) != 0 {
						t.Fatalf("coop %s%s = exit %d err %v trace %d\n%s", provider, suffix, result.ExitCode, result.Err, len(trace), result.Stderr)
					}
				})
			}
		})
	}

	t.Run("inexpressible effort fails before runtime", func(t *testing.T) {
		result, trace := suite.run(t, []string{"claude:claude-haiku-4-5/high@work"}, processScenario("claude", nil, 0, ""))
		if result.ExitCode != 2 || result.Err != nil || len(trace) != 0 ||
			!strings.Contains(result.Stderr, "Haiku 4.5 does not support reasoning effort") {
			t.Fatalf("claude effort rejection = exit %d err %v trace %d\nstderr:\n%s", result.ExitCode, result.Err, len(trace), result.Stderr)
		}
	})

	t.Run("malformed target fails before runtime", func(t *testing.T) {
		result, trace := suite.run(t, []string{"claude:"}, processScenario("claude", nil, 0, ""))
		if result.ExitCode != 2 || result.Err != nil || len(trace) != 0 ||
			!strings.Contains(result.Stderr, `Add a model after ":" or remove the colon.`) {
			t.Fatalf("malformed target rejection = exit %d err %v trace %d\nstderr:\n%s", result.ExitCode, result.Err, len(trace), result.Stderr)
		}
	})

	t.Run("plain output passes through", func(t *testing.T) {
		output := "plain-provider-bytes"
		result, _ := suite.session(t, []string{"codex"}, processScenario("codex", &output, 0, ""))
		if result.Err != nil || result.ExitCode != 0 || result.Stdout != output {
			t.Fatalf("plain output = exit %d err %v stdout %q", result.ExitCode, result.Err, result.Stdout)
		}
	})

	t.Run("silent success stays silent", func(t *testing.T) {
		output := ""
		result, _ := suite.session(t, []string{"grok"}, processScenario("grok", &output, 0, ""))
		if result.Err != nil || result.ExitCode != 0 || result.Stdout != "" {
			t.Fatalf("silent output = exit %d err %v stdout %q", result.ExitCode, result.Err, result.Stdout)
		}
	})
}

func newLoopProcessSuite(t *testing.T) *directProcessSuite {
	t.Helper()
	return newDirectProcessSuite(t)
}

func bindProcessDaemon(t *testing.T, suite *directProcessSuite) {
	t.Helper()
	// Worker recovery pins a daemon identity. Only this fixture owns
	// the endpoint. Keep its kernel below the filter admission floor.
	endpoint := dockersock.Serve(t, func() (dockersock.Info, error) {
		return dockersock.Info{ID: "fixture-daemon", OSType: "linux", Architecture: "arm64", ServerVersion: "27.5.1", KernelVersion: "5.10.0"}, nil
	})
	suite.env = replaceProcessEnv(suite.env, "DOCKER_HOST", endpoint)
}

func newDirectProcessSuite(t *testing.T) *directProcessSuite {
	t.Helper()
	providers := agents.Names()
	for _, provider := range providers {
		contract, ok := directProviderContracts[provider]
		if !ok {
			t.Fatalf("registered provider %q has no direct process contract", provider)
		}
		ag, _ := agents.Get(provider)
		if len(contract.base) == 0 || contract.commandOverride == "" {
			t.Fatalf("provider %q has an incomplete argv contract", provider)
		}
		if contract.modelEnv != ag.ModelEnv() || contract.effortEnv != ag.EffortEnv() {
			t.Fatalf("provider %q env contract = model %q effort %q, adapter = %q/%q", provider, contract.modelEnv, contract.effortEnv, ag.ModelEnv(), ag.EffortEnv())
		}
		if contract.supportsEffort != agents.SupportsEffort(ag) || contract.supportsEffort != (contract.effortFlag != nil) ||
			contract.models[0] == "" || contract.models[1] == "" {
			t.Fatalf("provider %q effort capability contract is incomplete", provider)
		}
		var flagArgs []string
		if contract.effortFlag != nil {
			flagArgs = contract.effortFlag("probe")
		}
		if !reflect.DeepEqual(flagArgs, ag.Effort().Args("probe")) {
			t.Fatalf("provider %q effort argv contract = %q, adapter = %q", provider, flagArgs, ag.Effort().Args("probe"))
		}
	}
	if len(providers) != len(directProviderContracts) {
		t.Fatalf("direct contracts = %v, providers = %v", sortedKeys(directProviderContracts), providers)
	}
	layout, err := procharness.NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The coop children keep Coop's private state under their HOME, as a real coop does; this
	// test's own fork-record calls must find the same records.
	t.Setenv(forkspace.PrivateStateRootEnv, filepath.Join(layout.Home, ".local", "state", "coop"))
	moduleRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	moduleRoot, err = filepath.EvalSymlinks(moduleRoot)
	if err != nil {
		t.Fatal(err)
	}
	coopBin := filepath.Join(layout.Bin, "coop")
	fixtureBin := filepath.Join(layout.Bin, "providerfixture")
	buildProcessBinary(t, moduleRoot, coopBin, ".")
	buildProcessBinary(t, moduleRoot, fixtureBin, "./internal/cli/testdata/providerfixture")
	runtimeBin := installDockerRuntimeFixture(t, fixtureBin)
	// Each provider's client is its contract's executable, which is not always its name: agy.
	aliases := []string{"timeout", "flock", "setsid"}
	for _, provider := range providers {
		aliases = append(aliases, directProviderContracts[provider].base[0])
	}
	for _, alias := range aliases {
		if err := os.Link(fixtureBin, filepath.Join(layout.Bin, alias)); err != nil {
			t.Fatalf("create fixed provider fixture alias %s: %v", alias, err)
		}
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git is required for the scripted process suite")
	}
	jqBin, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal("jq is required for the scripted consult process suite")
	}
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal("sh is required for the scripted consult process suite")
	}

	var defaults, conf, envFile strings.Builder
	credentialSet := map[string]bool{}
	testConfig := &config.Config{ConfigDir: layout.Config}
	for _, provider := range providers {
		ag, _ := agents.Get(provider)
		marker, _ := ag.AuthMarker()
		for _, account := range []string{"default", "personal", "work"} {
			writeCredentialMatrixFile(t, testConfig, ag, account, marker)
		}
		fmt.Fprintf(&defaults, "%s=personal\n", provider)
		contract := directProviderContracts[provider]
		fmt.Fprintf(&conf, "COOP_%s_MODEL=%s", strings.ToUpper(provider), contract.models[0])
		if contract.efforts[0] != "" {
			conf.WriteString("/" + contract.efforts[0])
		}
		conf.WriteByte('\n')
		fmt.Fprintf(&conf, "COOP_%s_CMD=%s\n", strings.ToUpper(provider), directProviderContracts[provider].commandOverride)
		for _, key := range ag.CredentialEnvKeys() {
			credentialSet[key] = true
		}
	}
	if err := os.WriteFile(filepath.Join(layout.Config, "defaults"), []byte(defaults.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.Conf, []byte(conf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	allCredKeys := sortedKeys(credentialSet)
	envFile.WriteString("FIXTURE_SAFE=visible\n")
	// A finite consult bound, so a stalled peer fails its case instead of the package, set as a fixture
	// guard: under load a healthy nested consult outlived the 2 s this once was. The timeout case sets
	// the 2 s it tests.
	fmt.Fprintf(&envFile, "COOP_CONSULT_TIMEOUT=%d\n", scriptedConsultTimeout)
	// 0 = unlimited, matching production. A case that needs the bound raises it explicitly.
	envFile.WriteString("COOP_CONSULT_STREAM_LIMIT=0\n")
	for _, key := range allCredKeys {
		fmt.Fprintf(&envFile, "%s=must-be-stripped\n", key)
	}
	if err := os.WriteFile(filepath.Join(layout.Config, "env"), []byte(envFile.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	scenarioPath := filepath.Join(layout.Plans, "direct.json")
	if err := os.WriteFile(scenarioPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := procharness.Environment(layout, map[string]string{
		"PATH": controlledPath(layout.Bin, filepath.Dir(gitBin), filepath.Dir(jqBin), filepath.Dir(shBin)), "COOP_RUNTIME": runtimeBin,
		"COOP_IMAGE": "fixture-image", "COOP_HOMES": "1", "COOP_PROVIDER_FIXTURE_ROOT": layout.Root,
		"COOP_PROVIDER_FIXTURE_IMAGE": "fixture-image", "COOP_PROVIDER_FIXTURE_TRACE": layout.Trace,
		"COOP_PROVIDER_FIXTURE_SCENARIO": scenarioPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	initProcessRepo(t, gitBin, layout.Repo, env)
	head := exec.Command(gitBin, "rev-parse", "HEAD")
	head.Dir, head.Env = layout.Repo, env
	headOut, err := head.Output()
	if err != nil {
		t.Fatal(err)
	}
	suite := &directProcessSuite{layout: layout, coopBin: coopBin, env: env, scenarioPath: scenarioPath, providers: providers, allCredKeys: allCredKeys, repoHead: strings.TrimSpace(string(headOut))}
	bindProcessDaemon(t, suite)
	return suite
}

// Approve only the account pins the fixture just selected, through the same review
// and digest as desktop. A process scenario must never silently grant other access.
func (s *directProcessSuite) approveFixtureAccounts(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
	defer cancel()
	approve := func(args ...string) string {
		t.Helper()
		res := procharness.Run(ctx, procharness.Command{
			Path: s.coopBin, Args: append([]string{"approve"}, args...), Dir: s.layout.Repo, Env: s.env,
			MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		if res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("review fixture accounts: %v (exit %d) %s %s", res.Err, res.ExitCode, res.Stdout, res.Stderr)
		}
		return res.Stdout
	}
	var review approveReviewJSON
	if err := json.Unmarshal([]byte(approve("--json")), &review); err != nil {
		t.Fatal(err)
	}
	if review.Accounts == nil {
		return
	}
	if review.Approve != nil || review.PrivateFolders != nil || review.MCP != nil || review.ServiceRules != nil ||
		len(review.Uses) > 0 || len(review.FileAccess) > 0 {
		t.Fatal("project account fixture has unrelated pending approvals")
	}
	approve("--yes", "--digest", review.Digest, "--use-accounts")
}

func (s *directProcessSuite) run(t *testing.T, args []string, scenario any) (procharness.Result, []*processTrace) {
	t.Helper()
	return s.runWith(t, args, scenario, false)
}

// session runs a launch that opens an agent's interactive session, on a terminal as a person does:
// without one Coop refuses it before the runtime.
func (s *directProcessSuite) session(t *testing.T, args []string, scenario any) (procharness.Result, []*processTrace) {
	t.Helper()
	return s.runWith(t, args, scenario, true)
}

func (s *directProcessSuite) runWith(t *testing.T, args []string, scenario any, terminal bool) (procharness.Result, []*processTrace) {
	t.Helper()
	s.reset(t, scenario)
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	result := procharness.Run(ctx, procharness.Command{
		Path: s.coopBin, Args: args, Dir: s.layout.Repo, Env: s.env,
		MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: terminal,
	})
	trace := readProcessTrace(t, s.layout.Trace)
	if plan, ok := scenario.(*consultProcessSpec); ok {
		assertConsultAttemptArgv(t, trace, plan.Consult.Steps)
	}
	if t.Failed() {
		t.Logf("scripted process trace:\n%s", readProcessFile(t, s.layout.Trace))
	}
	return result, trace
}

func (s *directProcessSuite) reset(t *testing.T, scenario any) {
	t.Helper()
	s.awaitOrphanedLifelines(t)
	if err := os.RemoveAll(filepath.Join(s.layout.State, "runtime-containers")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(s.layout.Tmp, "coop-consult-state")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.layout.Trace, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.layout.State, "loop-cursor.json"), []byte("{\"index\":0}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(scenario)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.scenarioPath, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// awaitOrphanedLifelines waits out the box lifelines of this suite's coops that were killed or
// cancelled: each still removes its run's boxes through the fixture runtime, which would land in the
// next scenario's trace.
func (s *directProcessSuite) awaitOrphanedLifelines(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(wait.Deadline); ; time.Sleep(20 * time.Millisecond) {
		out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,args=").Output()
		if err != nil {
			t.Fatal(err)
		}
		args, parents := map[int]string{}, map[int]int{}
		for _, line := range strings.Split(string(out), "\n") {
			var pid, ppid int
			if _, err := fmt.Sscan(line, &pid, &ppid); err == nil {
				args[pid], parents[pid] = line, ppid
			}
		}
		orphaned := ""
		for pid, line := range args {
			if strings.Contains(line, s.coopBin) && strings.Contains(line, box.LifelineCommand) && !strings.Contains(args[parents[pid]], s.coopBin) {
				orphaned = line
			}
		}
		if orphaned == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a killed coop's box lifeline is still running: %s", orphaned)
		}
	}
}

func (s *directProcessSuite) cancelReadyProvider(t *testing.T, provider string) {
	t.Helper()
	s.reset(t, processScenario(provider, nil, 0, "wait"))
	process, err := procharness.Start(procharness.Command{
		Path: s.coopBin, Args: []string{provider}, Dir: s.layout.Repo, Env: s.env,
		MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	ready := awaitProcessEvent(t, s.layout.Trace, "provider", "ready")
	if err := process.SignalGroup(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	exit := awaitProcessEvent(t, s.layout.Trace, "provider", "exit")
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	result := process.Wait(ctx)
	if result.Err != nil || result.ExitCode == 0 {
		t.Fatalf("canceled coop %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", provider, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, s.layout.Trace))
	}
	if ready.PID != exit.PID || exit.Signal != syscall.SIGINT.String() || exit.ExitCode == nil || *exit.ExitCode != 130 {
		t.Fatalf("provider cancellation = ready pid %d, exit %#v", ready.PID, exit)
	}
	pids := map[int]bool{process.PID(): true}
	for _, event := range readProcessTrace(t, s.layout.Trace) {
		pids[event.PID] = true
	}
	for pid := range pids {
		awaitProcessGone(t, pid)
	}
}

func processScenario(provider string, output *string, exitCode int, behavior string) map[string]any {
	scenario := map[string]any{
		"version": 1, "provider": provider, "provider_homes": agents.Names(), "exit_code": exitCode,
	}
	if output != nil {
		scenario["output"] = *output
	}
	if behavior != "" {
		scenario["behavior"] = behavior
	}
	return scenario
}

func directDefaultEffort(contract directProviderContract) string { return contract.efforts[0] }

// directLabelEffort is the effort a suite pins on a made-up model label: the contract's target level.
func directLabelEffort(provider string) string {
	return directProviderContracts[provider].efforts[1]
}

// directLabelTarget is the model and effort a suite targets a provider with: its made-up label at
// the contract's target level.
func directLabelTarget(provider, label string) (model, effort string) {
	return label, directLabelEffort(provider)
}

func directExpectedArgv(contract directProviderContract, model, effort string, extra []string) []string {
	argv := append([]string(nil), contract.base...)
	if model != "" {
		argv = append(argv, "--model", model)
	}
	if effort != "" && contract.effortFlag != nil {
		argv = append(argv, contract.effortFlag(effort)...)
	}
	return append(argv, extra...)
}

func assertDirectSuccess(t *testing.T, result procharness.Result, provider, marker string) {
	t.Helper()
	if result.PID <= 0 {
		t.Fatalf("successful direct run has no owned PID: %+v", result)
	}
	awaitProcessGone(t, result.PID)
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, marker) {
		t.Fatalf("coop %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", provider, result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
}

// assertDirectRunContract pins one box run end to end. shape says whether the command reaps orphaned
// boxes on its way in (a loop start does; a direct provider run does not) and whether its box serves
// task tools — the only legitimate differences in the runtime calls these commands make, so any
// OTHER extra call still fails here.
func assertDirectRunContract(t *testing.T, suite *directProcessSuite, trace []*processTrace, provider, account string, argv []string, model, effort string, shape traceShape) {
	t.Helper()
	assertSequentialTrace(t, trace, shape.events())
	assertDirectRuntimeInvocations(t, trace, shape, provider)
	run := oneProcessEvent(t, trace, "runtime", "run")
	wantArgv := processTraceArgv(argv)
	if run.Run == nil || run.Run.Provider != provider || !run.Run.Init || !reflect.DeepEqual(run.Run.ProviderArgv, wantArgv) {
		t.Fatalf("runtime provider contract = %#v, want %s %q", run.Run, provider, wantArgv)
	}
	repo := processTracePath(suite.layout.Root, suite.layout.Repo)
	if run.Run.Image != "fixture-image" || run.Run.Workdir != repo {
		t.Fatalf("run identity = image %q workdir %q/%q", run.Run.Image, run.Run.Workdir, run.Run.HostWorkdir)
	}
	if run.Run.Network != "none" || len(run.Run.EnvFiles) != 1 || !recordedFixturePath(run.Run.EnvFiles[0]) {
		t.Fatalf("scoped runtime network/env files = %q/%q", run.Run.Network, run.Run.EnvFiles)
	}
	// A direct session runs on a terminal (suite.session), so its box gets one too.
	if !shape.sweeps() && (!run.Run.Interactive || !run.Run.TTY || !reflect.DeepEqual(boxLabelsWithoutDynamicAuthorities(t, run.Run.Labels, provider), []string{"coop=box"})) {
		t.Fatalf("direct session runtime labels/interactive/tty = %q/%v/%v", run.Run.Labels, run.Run.Interactive, run.Run.TTY)
	}
	if shape == loopWorkBox {
		assertWorkerProcessMounts(t, suite.layout, provider, account, run.Run)
	} else {
		assertSessionProcessMounts(t, suite.layout, provider, account, run.Run)
	}
	assertDirectEnvironment(t, run.Run.Environment, suite.allCredKeys, provider, directProviderContracts[provider], model, effort)
	start := oneProcessEvent(t, trace, "provider", "start")
	if start.Cwd != run.Run.HostWorkdir || !reflect.DeepEqual(start.Argv, wantArgv) {
		t.Fatalf("provider argv = %q, want %q", start.Argv, wantArgv)
	}
	assertDirectEnvironment(t, start.Environment, suite.allCredKeys, provider, directProviderContracts[provider], model, effort)
	for _, source := range []string{"provider", "runtime"} {
		event := oneProcessEvent(t, trace, source, "exit")
		if event.ExitCode == nil || *event.ExitCode != 0 || event.Signal != "" {
			t.Fatalf("%s exit = code %v signal %q", source, event.ExitCode, event.Signal)
		}
	}
	assertProcessTraceGone(t, trace)
	if info, err := os.Stat(suite.layout.Trace); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("trace mode = %v, %v; want 0600", info, err)
	}
}

func assertDirectEnvironment(t *testing.T, env []processEnv, credentialKeys []string, provider string, contract directProviderContract, model, effort string) {
	t.Helper()
	values := map[string]processEnv{}
	for _, item := range env {
		values[item.Name] = item
	}
	if values["COOP_PRIMARY"].Value != provider || values["FIXTURE_SAFE"].Value != "visible" {
		t.Fatalf("direct environment primary/safe = %#v / %#v", values["COOP_PRIMARY"], values["FIXTURE_SAFE"])
	}
	for _, key := range credentialKeys {
		if _, ok := values[key]; ok {
			t.Fatalf("direct environment leaked credential key %s", key)
		}
	}
	if contract.modelEnv != "" && values[contract.modelEnv].Value != model {
		t.Fatalf("%s = %#v, want %q", contract.modelEnv, values[contract.modelEnv], model)
	}
	if contract.effortEnv != "" && values[contract.effortEnv].Value != effort {
		t.Fatalf("%s = %#v, want %q", contract.effortEnv, values[contract.effortEnv], effort)
	}
}

func awaitProcessEvent(t *testing.T, path, source, event string) *processTrace {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard: the suite's hundreds of process starts slow with load
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if line == "" {
					continue
				}
				var record processTrace
				if json.Unmarshal([]byte(line), &record) == nil && record.Source == source && record.Event == event {
					return &record
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s/%s\ntrace:\n%s", wait.Deadline, source, event, readProcessFile(t, path))
	return nil
}
