//go:build acpe2e

// Real-adapter end-to-end for `coop acp`: build an isolated coop binary, drive it as
// an ACP client over stdio, and verify contracts that unit tests cannot prove. Needs
// a configured runtime, a built box, and signed-in providers. Run with `make acp-e2e`.
//
// Tests signal only the supervisor process they start, then authoritatively reap their unique
// test label, so this suite is safe to run alongside live editor sessions.
package acpproxy_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

var (
	coopE2EBinary          string
	coopE2ERepo            string
	coopE2ELayout          procharness.Layout
	coopE2ERealConfig      *config.Config
	coopE2ERuntime         runtime.Runtime
	coopE2ERuntimeSettings liveprovider.RuntimeSettings
)

const (
	liveACPStderrLimit     = 64 << 10
	liveACPFrameLimit      = 256 << 10
	liveACPTranscriptLimit = 4 << 20
	liveACPFrameCountLimit = 4096
	liveACPPresetLimit     = 4 << 20
)

func TestMain(m *testing.M) {
	os.Exit(teststate.Isolate(func() int { return runWithFixtureBinaries(func() int { return runLiveACPTests(m) }) }))
}

func runLiveACPTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "coop-acp-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=temp_directory error_class=harness")
		return 1
	}
	defer os.RemoveAll(dir)
	coopE2ELayout, err = procharness.NewLayout(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=layout error_class=harness")
		return 1
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=repository_root error_class=harness")
		return 1
	}
	// The suite drives the developer's signed-in providers on purpose, so its config is the real one.
	for key, value := range map[string]string{teststate.LiveEnv: "1", "XDG_CONFIG_HOME": teststate.DeveloperConfigHome()} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=config error_class=harness")
			return 1
		}
	}
	coopE2ERealConfig, err = config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=config error_class=prerequisite")
		return 1
	}
	box.ResolveBaseImage(coopE2ERealConfig)
	coopE2ERuntime, err = runtime.Detect(coopE2ERealConfig.RuntimeName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=runtime error_class=prerequisite")
		return 1
	}
	connectionEnv, err := liveprovider.CaptureRuntimeConnectionEnv(coopE2ERuntime.Name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=runtime_connection error_class=harness")
		return 1
	}
	coopE2ERuntimeSettings = liveprovider.RuntimeSettings{
		Name: coopE2ERuntime.Name, Image: coopE2ERealConfig.ImageOverride,
		BaseImage: coopE2ERealConfig.BaseImage, HomeInBox: coopE2ERealConfig.HomeInBox,
		ConnectionEnv: connectionEnv,
	}
	coopE2ERepo = coopE2ELayout.Repo
	if err := prepareLiveRepo(root, coopE2ERepo, coopE2ELayout.GitConfig); err != nil {
		fmt.Fprintln(os.Stderr, "ACP E2E setup failed: phase=repository error_class=harness")
		return 1
	}
	coopE2EBinary = filepath.Join(coopE2ELayout.Root, "coop")
	build := exec.Command("go", "build", "-trimpath", "-o", coopE2EBinary, ".")
	build.Dir = root
	buildOutput := liveprovider.NewBoundedBuffer(liveACPStderrLimit)
	build.Stdout, build.Stderr = buildOutput, buildOutput
	if err := build.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "ACP E2E setup failed: phase=build error_class=process truncated=%t\n", buildOutput.Truncated())
		return 1
	}
	return m.Run()
}

func prepareLiveRepo(sourceRoot, destination, gitConfig string) error {
	source := filepath.Join(sourceRoot, ".agent", "presets", "frontier")
	target := filepath.Join(destination, ".agent", "presets", "frontier")
	if err := liveprovider.CopyRegularTree(sourceRoot, source, target, liveACPPresetLimit); err != nil {
		return err
	}
	init := exec.Command("git", "init", "-q", destination)
	// Both config doors closed, at the same file every other process child in this suite gets
	// (procharness.Environment), which holds only maintenance.auto = false: the developer's
	// init.templateDir, hooksPath, or default branch must not shape the repo the live agent then
	// works in.
	init.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+gitConfig, "GIT_CONFIG_NOSYSTEM=1")
	if err := init.Run(); err != nil {
		return errors.New("initialize disposable repository")
	}
	return nil
}

type liveACP struct {
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	client      *acpClient
	stderr      *liveprovider.BoundedBuffer
	done        chan error
	readDone    chan struct{}
	stdout      *os.File
	runtime     runtime.Runtime
	supervisor  string
	cleanupRoot string
	cidDir      string
	credentials *liveprovider.Prepared
	// filtered means this supervisor runs behind the gateway for a brokered API key, so its
	// scope is frozen to that one provider's admitted accounts. A preset whose ladder needs
	// another provider is then correctly unavailable — the toolbar assertions account for it.
	filtered bool
}

func startLiveACP(t *testing.T, provider string, requiredProviders ...string) *liveACP {
	t.Helper()
	selections, err := liveACPSelections(provider, requiredProviders...)
	if err != nil {
		failLiveACPSetup(t, "prerequisites")
	}
	processLayout, err := procharness.NewLayout(t.TempDir())
	if err != nil {
		failLiveACPSetup(t, "layout")
	}
	box.CleanupProviderFilesystem(t, processLayout.Home)
	processLayout.Repo = coopE2ERepo
	if err := os.Remove(processLayout.Config); err != nil {
		failLiveACPSetup(t, "config_reset")
	}
	credentials, err := liveprovider.Prepare(coopE2ERealConfig.ConfigDir, processLayout.Config, selections)
	if err != nil {
		failLiveACPCredentialSetup(t, err)
	}
	t.Cleanup(func() {
		if err := credentials.VerifySources(); err != nil {
			t.Errorf("ACP source credentials changed during live run")
		}
	})
	for _, selection := range selections {
		reason := credentials.PreflightReason(selection.Provider, selection.Account, time.Now().Add(30*time.Minute))
		if reason == "" {
			continue
		}
		if reason == liveprovider.ReasonUnsafeCredential || os.Getenv("COOP_ACP_LIVE_REQUIRE_ALL") == "1" {
			t.Fatalf("live ACP prerequisite failed: provider=%s reason=%s", selection.Provider, reason)
		}
		t.Skipf("live ACP %s prerequisite for %s", reason, selection.Provider)
	}
	if err := credentials.VerifySources(); err != nil {
		t.Fatalf("%s source credentials changed before ACP start", provider)
	}
	supervisor := "acp-live-" + strings.ReplaceAll(newForeignSessionID(t), "-", "")
	// A provider whose credential is a brokered API key runs only behind the filtered gateway,
	// so its supervisor is started filtered; it qualifies the disposable state tree itself on
	// first launch. A signed-in provider keeps the open path this suite was written for.
	brokered, err := liveprovider.AnyBrokersKey(coopE2ERealConfig, selections)
	if err != nil {
		failLiveACPSetup(t, "credential_kind")
	}
	if coopE2ERuntime.AppleReady() {
		// The editor keeps a disposable state home even for a brokered provider.
		seed := os.Getenv("COOP_TEST_APPLE_BOOT")
		if seed == "" {
			seed = filepath.Join(teststate.DeveloperStateHome(), "coop")
		}
		local := filepath.Join(processLayout.XDGState, "coop")
		if err := applevm.SeedTestBoot(seed, local); err != nil {
			failLiveACPSetup(t, "apple_boot")
		}
		if brokered {
			exposed := []string{processLayout.Repo, processLayout.Config}
			if err := box.SeedAppleACP(t.Context(), coopE2ERuntime, seed, local, exposed); err != nil {
				failLiveACPSetup(t, "apple_image")
			}
		}
	} else if brokered {
		// The supervisor qualifies its disposable state tree itself (a `net setup`), and that
		// builds with the Docker Buildx plugin its isolated home would otherwise not find.
		if err := liveprovider.LinkDockerPlugins(processLayout, teststate.DeveloperHome()); err != nil {
			failLiveACPSetup(t, "docker_plugins")
		}
	}
	environment, err := liveprovider.ProcessEnvironment(
		processLayout, os.Getenv("PATH"), coopE2ERuntimeSettings, liveprovider.ProcessSpec{
			Supervisor: supervisor, Filtered: brokered,
		},
	)
	if err != nil {
		failLiveACPSetup(t, "environment")
	}
	t.Setenv("COOP_CONFIG_DIR", processLayout.Config)
	args := []string{"acp"}
	if provider != "" {
		args = append(args, provider)
	}
	cmd := exec.Command(coopE2EBinary, args...)
	cmd.Dir = coopE2ERepo
	cmd.Env = append([]string(nil), environment...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr := liveprovider.NewBoundedBuffer(liveACPStderrLimit)
	cmd.Stderr = stderr
	stdin, stdout, err := procharness.StartStdio(cmd)
	if err != nil {
		failLiveACPSetup(t, "stdio_start")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	c := newACPClientWithLimits(stdin, acpClientLimits{
		MaxFrameBytes: liveACPFrameLimit, MaxTranscriptBytes: liveACPTranscriptLimit,
		MaxFrames: liveACPFrameCountLimit,
	})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer stdout.Close()
		c.read(stdout)
	}()
	live := &liveACP{
		cmd: cmd, stdin: stdin, client: c, stderr: stderr, done: done,
		stdout: stdout, readDone: readDone,
		runtime: coopE2ERuntime, supervisor: supervisor,
		cleanupRoot: processLayout.Root, cidDir: processLayout.State,
		credentials: credentials, filtered: brokered,
	}
	t.Cleanup(func() { live.stop(t) })
	return live
}

func (a *liveACP) diagnostic(phase string, err error) string {
	return liveACPDiagnostic(phase, err, a.stderr.Truncated(), a.client.stats())
}

func (a *liveACP) fail(t *testing.T, phase string, err error) {
	t.Helper()
	// The diagnostic line is the shareable record and carries no process output. The bounded
	// stderr behind it is what a person needs to see WHY, so it is echoed on request only.
	if os.Getenv("COOP_ACP_LIVE_STDERR") == "1" {
		t.Logf("live ACP stderr (bounded, truncated=%t):\n%s", a.stderr.Truncated(), a.stderr.String())
	}
	t.Fatalf("live ACP failure: %s", a.diagnostic(phase, err))
}

func failLiveACPSetup(t *testing.T, phase string) {
	t.Helper()
	t.Fatalf("live ACP setup failure: %s", liveACPDiagnostic(phase, errors.New("setup"), false, acpClientStats{}))
}

func failLiveACPCredentialSetup(t *testing.T, err error) {
	t.Helper()
	t.Fatalf(
		"live ACP setup failure: %s detail_code=%s action=repair_selected_credential",
		liveACPDiagnostic("credential_isolation", errors.New("setup"), false, acpClientStats{}),
		liveprovider.CredentialDetailCode(err),
	)
}

func liveACPSelections(targetOrPreset string, extraProviders ...string) ([]liveprovider.Selection, error) {
	targets := []agents.Target{}
	if target, err := agents.ParseTarget(targetOrPreset); err == nil {
		targets = append(targets, target)
	} else if targetOrPreset != "" {
		p, loadErr := preset.Load(coopE2ERepo, "", targetOrPreset)
		if loadErr != nil {
			return nil, loadErr
		}
		targets = append(targets, p.LeadTargets...)
		for _, provider := range p.RunnableRoleAgents() {
			targets = append(targets, agents.Target{Provider: provider})
		}
	}
	for _, raw := range extraProviders {
		target, err := agents.ParseTarget(raw)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	if len(targets) == 0 {
		return nil, errors.New("live ACP target has no providers")
	}
	return liveprovider.SelectionsForTargets(coopE2ERealConfig, targets)
}

func (a *liveACP) stop(t *testing.T) {
	t.Helper()
	defer func() {
		select {
		case <-a.readDone:
		case <-time.After(wait.Deadline):
			t.Error("live ACP reader did not drain after process cleanup")
			_ = a.stdout.Close()
			select {
			case <-a.readDone:
			case <-time.After(wait.Deadline):
				t.Error("live ACP reader still blocked after forced pipe close")
			}
		}
	}()
	var shutdownPhase string
	var shutdownErr error
	// Closing stdin is the editor going away: the supervisor stops its generations and sweeps its own
	// boxes. Only a supervisor that ignores that gets its process group signalled.
	_ = a.stdin.Close()
	select {
	case err := <-a.done:
		if err != nil {
			shutdownPhase, shutdownErr = "shutdown", err
		}
	case <-time.After(20 * time.Second):
		_ = syscall.Kill(-a.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case err := <-a.done:
			shutdownPhase, shutdownErr = "shutdown_sigterm", err
		case <-time.After(20 * time.Second):
			_ = syscall.Kill(-a.cmd.Process.Pid, syscall.SIGKILL)
			select {
			case <-a.done:
				shutdownPhase = "shutdown_sigkill"
				shutdownErr = errors.New("forced termination")
			case <-time.After(5 * time.Second):
				shutdownPhase = "shutdown_reap"
				shutdownErr = errors.New("process did not reap after forced termination")
			}
		}
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cleanupErr := liveprovider.CleanupSupervisor(cleanupCtx, liveprovider.SupervisorCleanupSpec{
		Root: a.cleanupRoot, CIDDir: a.cidDir, Supervisor: a.supervisor,
		LabelKey: liveprovider.SupervisorLabelKey, OperationTimeout: 2 * time.Second,
		QuietPeriod: time.Second, PollInterval: 100 * time.Millisecond,
	}, liveprovider.SupervisorCleanupOps{
		RemoveContainer: a.runtime.RemoveContainerContext,
		RemoveByLabel:   a.runtime.RemoveByLabel,
	})
	cancel()
	if cleanupErr != nil {
		t.Errorf("live ACP cleanup failure: %s", a.diagnostic("cleanup", cleanupErr))
	}
	// After the sweep, which removes the boxes that could still write into the projected credentials.
	if err := a.credentials.Revoke(); err != nil {
		t.Errorf("live ACP credential removal failure: %s", a.diagnostic("credential_revoke", err))
	}
	if shutdownErr != nil {
		t.Errorf("live ACP shutdown failure: %s", a.diagnostic(shutdownPhase, shutdownErr))
	}
}

type liveConfigOption struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
	} `json:"options"`
}

func liveConfigOptions(t *testing.T, live *liveACP, response map[string]any) map[string]liveConfigOption {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	if !ok {
		live.fail(t, "config_response", nil)
	}
	raw, err := json.Marshal(result["configOptions"])
	if err != nil {
		t.Fatal(err)
	}
	var options []liveConfigOption
	if err := json.Unmarshal(raw, &options); err != nil {
		live.fail(t, "config_decode", err)
	}
	byID := make(map[string]liveConfigOption, len(options))
	for _, option := range options {
		byID[option.ID] = option
	}
	return byID
}

func liveOptionValue(option liveConfigOption, reject ...string) (string, bool) {
	for _, candidate := range option.Options {
		if candidate.Value != "" && !slices.Contains(reject, candidate.Value) {
			return candidate.Value, true
		}
	}
	return "", false
}

func setLiveConfig(ctx context.Context, t *testing.T, live *liveACP, sessionID, configID, value string) map[string]liveConfigOption {
	t.Helper()
	response, err := live.client.req(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  configID,
		"value":     value,
	})
	if err != nil {
		live.fail(t, "set_config", err)
	}
	return liveConfigOptions(t, live, response)
}

func awaitLiveReplay(t *testing.T, ctx context.Context, live *liveACP, mark int, sessionID string) map[string]liveConfigOption {
	t.Helper()
	for {
		event, next, err := live.client.event(ctx, mark, "session/update")
		if err != nil {
			live.fail(t, "replay", err)
		}
		mark = next
		raw := string(event.Raw)
		if strings.Contains(raw, sessionID) && strings.Contains(raw, `"sessionUpdate":"config_option_update"`) {
			var update struct {
				Params struct {
					Update struct {
						ConfigOptions []liveConfigOption `json:"configOptions"`
					} `json:"update"`
				} `json:"params"`
			}
			if err := json.Unmarshal(event.Raw, &update); err != nil {
				live.fail(t, "replay_decode", err)
			}
			options := make(map[string]liveConfigOption, len(update.Params.Update.ConfigOptions))
			for _, option := range update.Params.Update.ConfigOptions {
				options[option.ID] = option
			}
			return options
		}
	}
}

func liveAssistantText(frames []wireFrame) string {
	var text strings.Builder
	for _, frame := range frames {
		var event struct {
			Params struct {
				Update struct {
					SessionUpdate string `json:"sessionUpdate"`
					Content       struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"update"`
			} `json:"params"`
		}
		if json.Unmarshal(frame.Raw, &event) == nil && event.Params.Update.SessionUpdate == "agent_message_chunk" {
			text.WriteString(event.Params.Update.Content.Text)
		}
	}
	return text.String()
}

func liveMessageFieldEquals(frames []wireFrame, key, want string) bool {
	var find func(any) bool
	find = func(value any) bool {
		switch value := value.(type) {
		case map[string]any:
			if got, ok := value[key].(string); ok && got == want {
				return true
			}
			for _, nested := range value {
				if find(nested) {
					return true
				}
			}
		case []any:
			for _, nested := range value {
				if find(nested) {
					return true
				}
			}
		}
		return false
	}
	for _, frame := range frames {
		if find(frame.Msg) {
			return true
		}
	}
	return false
}

func liveMessageContains(frames []wireFrame, needle string) bool {
	var find func(any) bool
	find = func(value any) bool {
		switch value := value.(type) {
		case string:
			return strings.Contains(value, needle)
		case map[string]any:
			for _, nested := range value {
				if find(nested) {
					return true
				}
			}
		case []any:
			for _, nested := range value {
				if find(nested) {
					return true
				}
			}
		}
		return false
	}
	for _, frame := range frames {
		if find(frame.Msg) {
			return true
		}
	}
	return false
}

func assertLiveEditorAuthenticationHidden(t *testing.T, live *liveACP, response map[string]any) {
	t.Helper()
	result, _ := response["result"].(map[string]any)
	methods, ok := result["authMethods"].([]any)
	if !ok || len(methods) != 0 {
		live.fail(t, "authentication_capability", nil)
	}
	capabilities, _ := result["agentCapabilities"].(map[string]any)
	if _, ok := capabilities["auth"]; ok {
		live.fail(t, "authentication_capability", nil)
	}
}

func TestCodexTargetRolloutTruth(t *testing.T) {
	const (
		wantModel  = "gpt-6.1-sol"
		wantEffort = "xhigh"
	)
	live := startLiveACP(t, "codex:"+wantModel+"/"+wantEffort)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cwd := coopE2ERepo
	if _, err := live.client.req(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}); err != nil {
		live.fail(t, "initialize", err)
	}
	response, err := live.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		live.fail(t, "session_new", err)
	}
	sessionID := responseSessionID(response)
	if sessionID == "" {
		live.fail(t, "session_new_result", nil)
	}
	if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only OK."}},
	}); err != nil {
		live.fail(t, "prompt", err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	home, err := box.NativeHomePath(cfg, "codex", "", cwd, true)
	if err != nil {
		t.Fatal(err)
	}
	rollouts := filepath.Join(home, "sessions")
	model, effort, err := waitForCodexRolloutTarget(ctx, rollouts, sessionID)
	if err != nil {
		live.fail(t, "rollout_read", err)
	}
	if model != wantModel || effort != wantEffort {
		live.fail(t, "rollout_target", nil)
	}
}

func TestFrontierStoredTargetTruth(t *testing.T) {
	live := startLiveACP(t, "frontier")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	cwd := coopE2ERepo
	if _, err := live.client.req(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
		},
	}); err != nil {
		live.fail(t, "initialize", err)
	}
	response, err := live.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		live.fail(t, "session_new", err)
	}
	sessionID := responseSessionID(response)
	marker := "FRONTIER_TARGET_" + strings.ReplaceAll(newForeignSessionID(t), "-", "")
	if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only " + marker + "."}},
	}); err != nil {
		live.fail(t, "prompt", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	provider, model, effort, err := waitForFrontierStoredTarget(ctx, cfg, cwd, sessionID, marker)
	if err != nil {
		live.fail(t, "provider_storage", err)
	}
	want := fixturePreset(t).Lead()
	if provider != want.Provider || model != want.Model || effort != want.Effort {
		live.fail(t, "provider_target", nil)
	}
	t.Logf("completed preset target: provider=%s model=%s effort=%s", provider, model, effort)
}

// TestPresetOwnsSelectorState drives coop's real outer ACP control layer. A direct preset owns the
// toolbar and ignores persisted plain selector writes; leaving it exposes the normal plain controls.
func TestPresetOwnsSelectorState(t *testing.T) {
	live := startLiveACP(t, "frontier")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cwd := coopE2ERepo
	if _, err := live.client.req(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}); err != nil {
		live.fail(t, "initialize", err)
	}
	response, err := live.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		live.fail(t, "session_new", err)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		live.fail(t, "session_new_result", nil)
	}
	sessionID, _ := result["sessionId"].(string)
	if sessionID == "" {
		live.fail(t, "session_new_result", nil)
	}
	options := liveConfigOptions(t, live, response)
	if len(options) != 1 {
		live.fail(t, "preset_toolbar", nil)
	}
	if options["coop_preset"].CurrentValue != "frontier" {
		live.fail(t, "preset_toolbar", nil)
	}
	for _, tc := range []struct {
		configID string
		value    string
	}{
		{"coop_provider", "codex"},
		{"coop_account", "work"},
	} {
		options = setLiveConfig(ctx, t, live, sessionID, tc.configID, tc.value)
		if len(options) != 1 || options["coop_preset"].CurrentValue != "frontier" {
			live.fail(t, "preset_replay", nil)
		}
	}

	options = setLiveConfig(ctx, t, live, sessionID, "coop_preset", "none")
	for _, id := range []string{"coop_preset", "coop_account"} {
		if _, ok := options[id]; !ok {
			live.fail(t, "plain_toolbar", nil)
		}
	}
	if options["coop_preset"].CurrentValue != "none" || options["coop_account"].CurrentValue != "auto" {
		live.fail(t, "plain_toolbar", nil)
	}

	if provider, ok := options["coop_provider"]; ok {
		plainProvider := provider.CurrentValue
		for _, option := range provider.Options {
			if option.Value != "" && option.Value != plainProvider {
				plainProvider = option.Value
				break
			}
		}
		if plainProvider != provider.CurrentValue {
			options = setLiveConfig(ctx, t, live, sessionID, "coop_provider", plainProvider)
		}
	}
	plainAccount := "auto"
	for _, option := range options["coop_account"].Options {
		if option.Value != "" && option.Value != "auto" {
			plainAccount = option.Value
			break
		}
	}
	if plainAccount != "auto" {
		options = setLiveConfig(ctx, t, live, sessionID, "coop_account", plainAccount)
	}
	plainAccount = options["coop_account"].CurrentValue

	options = setLiveConfig(ctx, t, live, sessionID, "coop_preset", "frontier")
	if len(options) != 1 || options["coop_preset"].CurrentValue != "frontier" {
		live.fail(t, "preset_toolbar", nil)
	}
	if plainAccount == "" {
		live.fail(t, "plain_toolbar", nil)
	}
}

func fixturePreset(t *testing.T) *preset.Preset {
	t.Helper()
	p, err := preset.Load(coopE2ERepo, "", "frontier")
	if err != nil {
		t.Fatalf("load fixture preset: %v", err)
	}
	return p
}

// Antigravity omits the selector when the account has one model family.
// Its ACP models list still identifies the active model and each effort.
func singleAntigravityModel(response map[string]any) bool {
	result, ok := response["result"].(map[string]any)
	if !ok {
		return false
	}
	models, _ := result["models"].(map[string]any)
	current, _ := models["currentModelId"].(string)
	if current == "" {
		return false
	}
	ag, _ := agents.Get("antigravity")
	raw, err := json.Marshal(result)
	if err != nil || len(ag.ModelCatalog().ParseACP(raw)) != 1 {
		return false
	}
	choices, err := json.Marshal(models)
	return err == nil && slices.ContainsFunc(agents.ParseACPAvailableModels(choices), func(m agents.Model) bool { return m.ID == current })
}

func TestLiveProviderConformance(t *testing.T) {
	cwd := coopE2ERepo
	for _, provider := range agents.Names() {
		t.Run(provider, func(t *testing.T) {
			if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") == "1" {
				fixture := filepath.Join(cwd, ".env")
				if err := os.WriteFile(fixture, []byte("inert filesystem fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(fixture) })
			}
			// Exercise the editor's literal ["acp"] invocation with only this
			// provider signed in. Explicit targets are covered by the switch matrix.
			live := startLiveACP(t, "", provider)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			initialize, err := live.client.req(ctx, "initialize", map[string]any{
				"protocolVersion": 1,
				"clientCapabilities": map[string]any{
					"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
				},
			})
			if err != nil {
				live.fail(t, "initialize", err)
			}
			assertLiveEditorAuthenticationHidden(t, live, initialize)
			response, err := live.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
			if err != nil {
				live.fail(t, "session_new", err)
			}
			sessionID := responseSessionID(response)
			if sessionID == "" {
				live.fail(t, "session_new_result", nil)
			}
			assertLiveFilesystem(t, ctx, live, cwd)
			options := liveConfigOptions(t, live, response)
			// A filtered singleton cannot offer a preset that needs another
			// provider for any lead rung, consultation or delegation.
			p := fixturePreset(t)
			needsOther := slices.ContainsFunc(p.LeadTargets, func(target agents.Target) bool { return target.Provider != provider }) ||
				slices.ContainsFunc(p.RunnableRoleAgents(), func(role string) bool { return role != provider })
			presetVisible := !live.filtered || !needsOther
			required := []string{"coop_account"}
			if presetVisible {
				required = append(required, "coop_preset")
			} else if _, shown := options["coop_preset"]; shown {
				live.fail(t, "filtered_preset_toolbar", nil)
			}
			for _, id := range required {
				if _, ok := options[id]; !ok {
					if os.Getenv("COOP_ACP_LIVE_STDERR") == "1" {
						present := make([]string, 0, len(options))
						for optID := range options {
							present = append(present, optID)
						}
						sort.Strings(present)
						t.Logf("toolbar missing %q; present: %v", id, present)
					}
					live.fail(t, "toolbar", nil)
				}
			}
			if _, shown := options["coop_provider"]; shown {
				live.fail(t, "singleton_provider_toolbar", nil)
			}
			firstMark := live.client.mark()
			if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
				"sessionId": sessionID,
				"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only LIVE_ONE_OK."}},
			}); err != nil {
				live.fail(t, "prompt", err)
			}
			if got := liveAssistantText(live.client.transcript()[firstMark:]); !strings.Contains(got, "LIVE_ONE_OK") {
				live.fail(t, "marker", nil)
			}
			cancelLivePrompt(t, ctx, live, sessionID)

			modelOption, hasModel := options["model"]
			if hasModel {
				advertised := false
				for _, candidate := range modelOption.Options {
					advertised = advertised || candidate.Value == modelOption.CurrentValue
				}
				if modelOption.CurrentValue == "" || !advertised {
					live.fail(t, "model_capability", nil)
				}
			} else if provider != "antigravity" || !singleAntigravityModel(response) {
				live.fail(t, "model_capability", nil)
			}
			selectedModel := ""
			initialModel := modelOption.CurrentValue
			if nextModel, canChangeModel := liveOptionValue(modelOption, modelOption.CurrentValue); canChangeModel {
				modelChangeMark := live.client.mark()
				options = setLiveConfig(ctx, t, live, sessionID, "model", nextModel)
				if options["model"].CurrentValue != nextModel {
					live.fail(t, "model_change", nil)
				}
				selectedModel = nextModel
				if provider == "grok" {
					// Grok's alternate model belongs to another agent type. The adapter explicitly asks
					// for a new session; wait for Coop's transparent migration before exercising the
					// separate SIGHUP replay below.
					options = awaitLiveReplay(t, ctx, live, modelChangeMark, sessionID)
					if options["model"].CurrentValue != nextModel {
						live.fail(t, "model_migration", nil)
					}
				}
			} else {
				t.Logf("%s ACP advertises one model; live switching is unavailable and migration remains covered by the scripted matrix", provider)
			}

			replayMark := live.client.mark()
			if err := live.cmd.Process.Signal(syscall.SIGHUP); err != nil {
				live.fail(t, "replay_signal", err)
			}
			replayOptions := awaitLiveReplay(t, ctx, live, replayMark, sessionID)
			assertLiveFilesystem(t, ctx, live, cwd)
			if selectedModel != "" && replayOptions["model"].CurrentValue != selectedModel {
				live.fail(t, "model_replay", nil)
			}
			secondMark := live.client.mark()
			if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
				"sessionId": sessionID,
				"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only LIVE_TWO_OK."}},
			}); err != nil {
				live.fail(t, "resumed_prompt", err)
			}
			got := liveAssistantText(live.client.transcript()[secondMark:])
			if !strings.Contains(got, "LIVE_TWO_OK") && provider == "codex" && initialModel != "" &&
				strings.Contains(strings.ToLower(got), "selected model is at capacity") {
				t.Log("selected Codex model is at capacity; retrying the resumed thread on the initial model")
				fallback := setLiveConfig(ctx, t, live, sessionID, "model", initialModel)
				if fallback["model"].CurrentValue != initialModel {
					live.fail(t, "model_fallback", nil)
				}
				secondMark = live.client.mark()
				if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
					"sessionId": sessionID,
					"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only LIVE_TWO_OK."}},
				}); err != nil {
					live.fail(t, "fallback_prompt", err)
				}
				got = liveAssistantText(live.client.transcript()[secondMark:])
			}
			if !strings.Contains(got, "LIVE_TWO_OK") {
				live.fail(t, "resumed_marker", nil)
			}
			if provider == "grok" && selectedModel != "" {
				if !liveMessageFieldEquals(live.client.transcript()[secondMark:], "modelId", selectedModel) {
					live.fail(t, "model_runtime", nil)
				}
			}
		})
	}
}

// The optional filesystem qualification proves the selected backend and actual
// denial, both before prompts and after the editor's replacement generation.
func assertLiveFilesystem(t *testing.T, ctx context.Context, live *liveACP, cwd string) {
	t.Helper()
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		return
	}
	docker, err := runtime.BindDocker(ctx, live.runtime, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	list := exec.CommandContext(ctx, docker.Binary(), "--host", docker.Endpoint(), "ps", "--no-trunc",
		"--filter", "label="+liveprovider.SupervisorLabelKey+"="+live.supervisor, "--filter", "label=coop=box", "--format", "{{.ID}} {{.Names}}")
	output, err := list.Output()
	fields := strings.Fields(string(output))
	if err != nil || len(fields) != 2 {
		t.Fatalf("filesystem witness needs one live editor box: %v", err)
	}
	ref := runtime.DockerRef{ID: fields[0], Name: fields[1], Labels: map[string]string{liveprovider.SupervisorLabelKey: live.supervisor, "coop": "box"}}
	container, present, err := docker.InspectContainer(ctx, ref)
	parent := container.Labels["coop.filesystem.parent"]
	if err != nil || !present || !container.State.Running || !strings.HasPrefix(parent, "coop-fs-") || container.CgroupParent != "/"+parent ||
		!slices.Equal(container.Entrypoint, []string{"/.coop-fs/guard"}) || !slices.Equal(container.Cmd, []string{"guard", "/.coop-fs/manifest.json"}) {
		t.Fatalf("editor box lacks an active filesystem guard: %v", err)
	}
	_, err = docker.ExecRead(ctx, ref, 1024, "python3", "-c", `import errno,os,sys
root=sys.argv[1]
assert open(os.path.join(root,'.agent/presets/frontier/preset.yaml')).read()
for name in ['.env','.ENV']:
 try: open(os.path.join(root,name)).read()
 except OSError as error: assert error.errno==errno.EACCES,(name,error)
 else: raise AssertionError('secret readable')`, cwd)
	if err != nil {
		t.Fatal("editor filesystem denial witness", err)
	}
	t.Logf("editor filesystem guard and exact/case denial passed; mounts=%d", len(container.Mounts))
}

func TestLiveCrossProviderCarry(t *testing.T) {
	for _, source := range agents.Names() {
		for _, destination := range agents.Names() {
			if source == destination {
				continue
			}
			t.Run(source+"_to_"+destination, func(t *testing.T) {
				cwd := coopE2ERepo
				live := startLiveACP(t, source, destination)
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				if _, err := live.client.req(ctx, "initialize", map[string]any{
					"protocolVersion": 1,
					"clientCapabilities": map[string]any{
						"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
					},
				}); err != nil {
					live.fail(t, "initialize", err)
				}
				response, err := live.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
				if err != nil {
					live.fail(t, "session_new", err)
				}
				sessionID := responseSessionID(response)
				token := "COOP_CARRY_LIVE_" + strings.ReplaceAll(newForeignSessionID(t), "-", "")
				sourceMark := live.client.mark()
				if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
					"sessionId": sessionID,
					"prompt":    []any{map[string]any{"type": "text", "text": "Remember the token " + token + " and reply only SOURCE_OK."}},
				}); err != nil {
					live.fail(t, "source_prompt", err)
				}
				if !strings.Contains(liveAssistantText(live.client.transcript()[sourceMark:]), "SOURCE_OK") {
					live.fail(t, "marker", nil)
				}
				options := liveConfigOptions(t, live, response)
				provider := options["coop_provider"]
				found := false
				for _, option := range provider.Options {
					found = found || option.Value == destination
				}
				if !found {
					live.fail(t, "provider_option", nil)
				}
				mark := live.client.mark()
				options = setLiveConfig(ctx, t, live, sessionID, "coop_provider", destination)
				if options["coop_provider"].CurrentValue != destination {
					live.fail(t, "provider_switch", nil)
				}
				destinationMark := live.client.mark()
				if _, err := live.client.promptWithoutLimitWait(ctx, map[string]any{
					"sessionId": sessionID,
					"prompt":    []any{map[string]any{"type": "text", "text": "Reply with only the token you were asked to remember in the carried conversation."}},
				}); err != nil {
					live.fail(t, "destination_prompt", err)
				}
				if got := liveAssistantText(live.client.transcript()[destinationMark:]); !strings.Contains(got, token) {
					live.fail(t, "carry_marker", nil)
				}
				if liveMessageContains(live.client.transcript()[mark:], "[coop] This thread continues") {
					logLiveCarryEchoKinds(t, live.client.transcript()[mark:])
					live.fail(t, "carry_visibility", nil)
				}
			})
		}
	}
}

// Diagnose protocol shape only: never print provider text, credentials, or arbitrary fields.
func logLiveCarryEchoKinds(t *testing.T, frames []wireFrame) {
	t.Helper()
	for _, frame := range frames {
		if !liveMessageContains([]wireFrame{frame}, "[coop] This thread continues") {
			continue
		}
		params, _ := frame.Msg["params"].(map[string]any)
		t.Logf("carry echo queue_changed=%t", frame.Msg["method"] == "_x.ai/queue/changed")
		update, _ := params["update"].(map[string]any)
		kind, _ := update["sessionUpdate"].(string)
		switch kind {
		case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk", "session_info_update", "tool_call", "tool_call_update":
		default:
			kind = "other"
		}
		for _, field := range []string{"content", "title", "rawInput", "rawOutput", "entries", "runningText", "_meta"} {
			encoded, _ := json.Marshal([]any{update[field], params[field]})
			if bytes.Contains(encoded, []byte("[coop] This thread continues")) {
				t.Logf("carry echo: event=%s field=%s bytes=%d", kind, field, len(encoded))
			}
		}
	}
}

func TestForeignSessionLoadRejectsUnknownID(t *testing.T) {
	cwd := coopE2ERepo
	const loadTimeout = 10 * time.Second
	cases := []struct {
		provider string
		code     int
		markers  []string
	}{
		{provider: "antigravity", code: -32002, markers: []string{"Session not found: "}},
		{provider: "claude", code: -32002, markers: []string{"Resource not found"}},
		{provider: "codex", code: -32603, markers: []string{"no rollout found for thread id"}},
		{provider: "grok", code: -32603, markers: []string{"FS_NOT_FOUND", "Path not found"}},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			foreignID := newForeignSessionID(t)
			live := startLiveACP(t, tc.provider)
			initCtx, cancelInit := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancelInit()
			if _, err := live.client.req(initCtx, "initialize", map[string]any{
				"protocolVersion": 1,
				"clientCapabilities": map[string]any{
					"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
				},
			}); err != nil {
				live.fail(t, "initialize", err)
			}
			loadCtx, cancelLoad := context.WithTimeout(context.Background(), loadTimeout)
			started := time.Now()
			reply, err := live.client.req(loadCtx, "session/load", map[string]any{
				"cwd":        cwd,
				"mcpServers": []any{},
				"sessionId":  foreignID,
			})
			elapsed := time.Since(started)
			cancelLoad()
			if elapsed >= loadTimeout {
				live.fail(t, "foreign_session_timeout", context.DeadlineExceeded)
			}
			var rpcError *rpcErr
			switch {
			case tc.code == -32002 || (tc.provider == "codex" && err == nil):
				// The proxy recovers legacy threads without a transcript. Prove it
				// rejected the foreign native ID and durably bound a fresh one.
				if err != nil {
					live.fail(t, "foreign_session_recovery", err)
				}
				result, _ := reply["result"].(map[string]any)
				meta, _ := result["_meta"].(map[string]any)
				coop, _ := meta["coop"].(map[string]any)
				if _, leaked := result["sessionId"]; leaked || coop["recreated"] != true {
					live.fail(t, "foreign_session_recreation", nil)
				}
				cfg, err := config.Load()
				if err != nil {
					t.Fatal(err)
				}
				dir, err := box.ACPThreadBindingsDir(cfg, cwd)
				if err != nil {
					t.Fatal(err)
				}
				binding, ok := acpctl.OpenThreadBindings(dir).Lookup(foreignID)
				if !ok || binding.Provider != tc.provider || binding.AdapterID == "" || binding.AdapterID == foreignID {
					live.fail(t, "foreign_session_binding", nil)
				}
			case errors.As(err, &rpcError):
				if rpcError.code != tc.code {
					live.fail(t, "foreign_session_code", rpcError)
				}
				matched := false
				for _, marker := range tc.markers {
					matched = matched || strings.Contains(rpcError.raw, marker)
				}
				if !matched {
					live.fail(t, "foreign_session_message", rpcError)
				}
				for _, marker := range foreignMarker(tc.provider, foreignID) {
					if !strings.Contains(rpcError.raw, marker) {
						live.fail(t, "foreign_session_identity", rpcError)
					}
				}
				t.Logf("foreign session rejected in %s with JSON-RPC code %d", elapsed.Round(time.Millisecond), rpcError.code)
			default:
				live.fail(t, "foreign_session", err)
			}
		})
	}
}

func newForeignSessionID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func foreignMarker(provider, id string) []string {
	if provider == "antigravity" || provider == "claude" || provider == "codex" {
		return []string{id}
	}
	return nil
}
