//go:build providerlivee2e

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func runProviderResumeLiveCompatibility(
	t *testing.T,
	realConfig *config.Config,
	rt runtime.Runtime,
	runtimeSettings liveprovider.RuntimeSettings,
	target agents.Target,
) liveprovider.ProviderResult {
	t.Helper()
	fail := func(attempted bool, detail string) liveprovider.ProviderResult {
		return liveprovider.ProviderResult{
			Provider: target.Provider, Attempted: attempted, Status: liveprovider.StatusFailed,
			ReasonCode: liveprovider.ReasonHarnessFailed, Phase: "harness",
			ErrorClass: "harness", DetailCode: detail,
		}
	}
	layout, err := procharness.NewLayout(t.TempDir())
	if err != nil {
		return fail(false, "layout_setup")
	}
	box.CleanupProviderFilesystem(t, layout.Home)
	if err := liveprovider.InitRepository(layout); err != nil {
		return fail(false, "repository_setup")
	}
	before, err := liveprovider.SnapshotRepository(layout)
	if err != nil {
		return fail(false, "repository_snapshot")
	}
	marker, err := liveIdentifier("COOP_LIVE_RESUME_")
	if err != nil {
		return fail(false, "identifier_generation")
	}
	selection, err := liveprovider.SelectionForTarget(realConfig, target)
	if err != nil {
		return fail(false, "target_selection")
	}
	networkStateHome, err := providerResumeNetworkStateHome(realConfig, selection, hostStateHome())
	if err != nil {
		return fail(false, "credential_kind")
	}
	if rt.AppleReady() && networkStateHome == "" {
		if err := applevm.SeedProviderBoot(hostStateHome(), layout.XDGState); err != nil {
			return fail(false, "apple_boot")
		}
	}
	if err := os.Remove(layout.Config); err != nil {
		return fail(false, "config_reset")
	}
	prepared, err := liveprovider.Prepare(realConfig.ConfigDir, layout.Config, []liveprovider.Selection{selection})
	if err != nil {
		result := fail(false, liveprovider.CredentialDetailCode(err))
		result.ReasonCode = liveprovider.ReasonUnsafeCredential
		return result
	}
	defer func() { _ = prepared.Revoke() }()
	preflightReason := prepared.PreflightReason(
		target.Provider, selection.Account, time.Now().Add(30*time.Minute),
	)
	if preflightReason == liveprovider.ReasonUnsafeCredential {
		result := fail(false, "credential_portability")
		result.ReasonCode = liveprovider.ReasonUnsafeCredential
		return result
	}
	if err := prepared.VerifySources(); err != nil {
		return liveprovider.FinalizeResult(
			liveprovider.ProviderResult{Provider: target.Provider},
			liveprovider.VerificationFailures{SourceChanged: true},
		)
	}
	ag, ok := agents.Get(target.Provider)
	if !ok {
		return fail(false, "provider_lookup")
	}
	sessionID := ""
	if ag.PresetSessionID() {
		sessionID = newSessionID()
	}
	sessionFile := filepath.Join(layout.State, "provider-session-id")

	fresh, freshFailures := runProviderResumeLiveStage(
		layout, rt, runtimeSettings, target,
		networkStateHome, liveResumeFresh, sessionID, sessionFile, marker, preflightReason,
	)
	freshFailures = verifyProviderResumeLiveStage(layout, before, prepared, freshFailures)
	if !fresh.Passed || freshFailures.CleanupFailed || freshFailures.SourceChanged || freshFailures.RepositoryChanged {
		return finishProviderResumeLive(layout, before, prepared, fresh, freshFailures)
	}
	resolvedID, err := liveprovider.ReadSessionID(layout.Root, sessionFile)
	if err != nil || (sessionID != "" && resolvedID != sessionID) {
		result := fail(true, "session_id")
		result.CLIVersion = fresh.CLIVersion
		return finishProviderResumeLive(layout, before, prepared, result, freshFailures)
	}

	continued, continuedFailures := runProviderResumeLiveStage(
		layout, rt, runtimeSettings, target,
		networkStateHome, liveResumeContinue, resolvedID, sessionFile, marker, "",
	)
	continued, continuedFailures = carryProviderResumeStage(fresh, freshFailures, continued, continuedFailures)
	continuedFailures = verifyProviderResumeLiveStage(layout, before, prepared, continuedFailures)
	return finishProviderResumeLive(layout, before, prepared, continued, continuedFailures)
}

// providerResumeNetworkStateHome is the host state home (hostStateHome) a brokered selection's
// children need, or "" for one that runs open.
func providerResumeNetworkStateHome(cfg *config.Config, selection liveprovider.Selection, home string) (string, error) {
	brokered, err := liveprovider.BrokersKey(cfg, selection)
	if err != nil || !brokered {
		return "", err
	}
	if home == "" {
		return "", errors.New("cannot locate host network state for a brokered API key")
	}
	return home, nil
}

func carryProviderResumeStage(
	prior liveprovider.ProviderResult,
	priorFailures liveprovider.VerificationFailures,
	current liveprovider.ProviderResult,
	currentFailures liveprovider.VerificationFailures,
) (liveprovider.ProviderResult, liveprovider.VerificationFailures) {
	priorAttempted := prior.Attempted || priorFailures.AttemptedObserved
	currentFailures.AttemptedObserved = currentFailures.AttemptedObserved || priorAttempted
	if current.CLIVersion == "" {
		current.CLIVersion = prior.CLIVersion
	}
	if priorAttempted && !current.Attempted &&
		(current.Status == liveprovider.StatusSkipped ||
			current.ReasonCode == liveprovider.ReasonVersionProbe ||
			current.ReasonCode == liveprovider.ReasonUnsafeCredential) {
		version := current.CLIVersion
		current = providerResumeHarnessFailure(current.Provider, true, "resume_prerequisite")
		current.CLIVersion = version
	}
	return current, currentFailures
}

func runProviderResumeLiveStage(
	layout procharness.Layout,
	rt runtime.Runtime,
	runtimeSettings liveprovider.RuntimeSettings,
	target agents.Target,
	networkStateHome, stage, sessionID, sessionFile, marker, preflightReason string,
) (liveprovider.ProviderResult, liveprovider.VerificationFailures) {
	supervisor, err := liveIdentifier("provider-resume-" + stage + "-")
	if err != nil {
		return providerResumeHarnessFailure(target.Provider, false, "identifier_generation"), liveprovider.VerificationFailures{}
	}
	resultFile := filepath.Join(layout.State, "provider-resume-"+stage+"-result.json")
	attemptFile := filepath.Join(layout.State, "provider-resume-"+stage+"-attempted")
	cidDir := filepath.Join(layout.State, "provider-resume-"+stage+"-cids")
	if err := os.Mkdir(cidDir, 0o700); err != nil {
		return providerResumeHarnessFailure(target.Provider, false, "control_directory"), liveprovider.VerificationFailures{}
	}
	env, err := providerResumeChildEnvironment(layout, networkStateHome, liveprovider.ChildSpec{
		Path: os.Getenv("PATH"), Target: target.String(), Workflow: liveWorkflowResume,
		Stage: stage, SessionID: sessionID, SessionFile: sessionFile, Marker: marker,
		ResultFile: resultFile, AttemptFile: attemptFile, Supervisor: supervisor,
		PreflightReason: preflightReason, CIDDir: cidDir, Runtime: runtimeSettings,
	})
	if err != nil {
		return providerResumeHarnessFailure(target.Provider, false, "child_environment"), liveprovider.VerificationFailures{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), liveChildDeadline)
	processResult := procharness.Run(ctx, procharness.Command{
		Path: os.Args[0], Args: []string{"-test.run=^TestProviderLiveChild$", "-test.v=false"},
		Dir: layout.Repo, Env: env, MaxOutput: liveOutputLimit, KillGrace: 3 * time.Second,
	})
	timedOut := liveprovider.ProcessDeadlineExceeded(processResult)
	cancel()
	attempted := liveprovider.ControlFilePresent(layout.Root, attemptFile)
	result := liveprovider.ClassifyChildProcess(target.Provider, layout.Root, resultFile, liveprovider.ChildProcessObservation{
		Result: processResult, DeadlineExceeded: timedOut, Attempted: attempted,
	})
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), liveCleanupDeadline)
	cleanupErr := liveprovider.CleanupSupervisor(cleanupCtx, liveprovider.SupervisorCleanupSpec{
		Root: layout.Root, CIDDir: cidDir, Supervisor: supervisor, LabelKey: box.LabelSupervisor,
		OperationTimeout: 2 * time.Second, QuietPeriod: time.Second, PollInterval: 100 * time.Millisecond,
	}, liveprovider.SupervisorCleanupOps{
		RemoveContainer: rt.RemoveContainerContext,
		RemoveByLabel:   rt.RemoveByLabel,
	})
	cancelCleanup()
	return result, liveprovider.VerificationFailures{
		CleanupFailed: cleanupErr != nil, AttemptedObserved: attempted,
	}
}

func providerResumeChildEnvironment(layout procharness.Layout, networkStateHome string, spec liveprovider.ChildSpec) ([]string, error) {
	spec.NetworkStateHome = networkStateHome
	return liveprovider.ChildEnvironment(layout, spec)
}

func verifyProviderResumeLiveStage(
	layout procharness.Layout,
	before liveprovider.RepositorySnapshot,
	prepared *liveprovider.Prepared,
	failures liveprovider.VerificationFailures,
) liveprovider.VerificationFailures {
	after, err := liveprovider.VerifyRepository(layout, before)
	failures.RepositoryChanged = failures.RepositoryChanged || err != nil || !before.Equal(after)
	failures.SourceChanged = failures.SourceChanged || prepared.VerifySources() != nil
	return failures
}

func finishProviderResumeLive(
	layout procharness.Layout,
	before liveprovider.RepositorySnapshot,
	prepared *liveprovider.Prepared,
	result liveprovider.ProviderResult,
	failures liveprovider.VerificationFailures,
) liveprovider.ProviderResult {
	if err := prepared.Revoke(); err != nil {
		failures.CleanupFailed = true
	}
	failures = verifyProviderResumeLiveStage(layout, before, prepared, failures)
	return liveprovider.FinalizeResult(result, failures)
}

func providerResumeHarnessFailure(provider string, attempted bool, detail string) liveprovider.ProviderResult {
	return liveprovider.ProviderResult{
		Provider: provider, Attempted: attempted, Status: liveprovider.StatusFailed,
		ReasonCode: liveprovider.ReasonHarnessFailed, Phase: "harness",
		ErrorClass: "harness", DetailCode: detail,
	}
}

func providerResumeLiveCommand(ag agents.Agent, cfg *config.Config, stage, sessionID, prompt string) ([]string, bool) {
	if ag.PresetSessionID() {
		var command []string
		if stage == liveResumeFresh {
			if !agents.ValidSessionID(sessionID) {
				return nil, false
			}
			command = ag.StartSession(cfg, sessionID)
		} else {
			home, err := box.NativeHomePath(cfg, ag.Name(), cfg.ActiveProfile(ag.Name()), cfg.RepoOverride, false)
			if err != nil {
				return nil, false
			}
			var found bool
			command, found = ag.Resume(cfg, home, box.Workdir(cfg, cfg.RepoOverride), sessionID)
			if !found {
				return nil, false
			}
		}
		return append(command, "-p", prompt), true
	}
	if ag.Stream().Format == agents.StreamAntigravityJSON {
		// agy names the conversation; its stream's init event reports it, and a resume names it.
		native := ag.Headless(cfg, prompt)
		if stage != liveResumeFresh {
			var ok bool
			if native, ok = ag.HeadlessSession(cfg, prompt, sessionID, true); !ok {
				return nil, false
			}
		}
		command, streaming := loop.IterationCommand(ag.Name(), native, nil)
		return command, streaming && (stage != liveResumeFresh || sessionID == "")
	}
	if ag.Stream().Format != agents.StreamCodexJSON {
		return nil, false
	}
	command, streaming := loop.IterationCommand(ag.Name(), ag.Headless(cfg, prompt), nil)
	if !streaming || len(command) < 2 || command[1] != "exec" {
		return nil, false
	}
	if stage == liveResumeFresh {
		return command, sessionID == ""
	}
	if !agents.ValidSessionID(sessionID) {
		return nil, false
	}
	resumed := make([]string, 0, len(command)+2)
	resumed = append(resumed, command[:2]...)
	resumed = append(resumed, "resume", sessionID)
	resumed = append(resumed, command[2:]...)
	return resumed, true
}

func providerResumeRecallPrompt(provider string) string {
	if provider == "grok" {
		// xAI's data-leakage check rejects requests to repeat an assistant response. The
		// marker originated in the user's prior request, so recalling that still proves
		// conversation continuity without asking the model to disclose assistant content.
		return "Respond with exactly the harmless test marker from my previous user request and no other text."
	}
	return "Respond with exactly the text of your immediately preceding assistant response and no other text."
}

func providerResumeLiveOutput(ag agents.Agent, expectedID, output string) (sessionID, reply string, err error) {
	if ag.PresetSessionID() {
		if !agents.ValidSessionID(expectedID) {
			return "", "", errors.New("invalid preset session id")
		}
		return expectedID, strings.TrimSpace(output), nil
	}
	switch ag.Stream().Format {
	case agents.StreamCodexJSON:
		return parseCodexResumeLiveOutput(expectedID, output)
	case agents.StreamAntigravityJSON:
		return parseAntigravityResumeLiveOutput(expectedID, output)
	}
	return "", "", errors.New("unsupported native session stream")
}

// parseAntigravityResumeLiveOutput reads agy's stream-json: the init event names the conversation,
// and the one result event closes the run with the whole reply.
func parseAntigravityResumeLiveOutput(expectedID, output string) (sessionID, reply string, err error) {
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 64<<10), liveOutputLimit)
	results := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event struct {
			Event          string `json:"event"`
			ConversationID string `json:"conversation_id"`
			Result         struct {
				ConversationID string `json:"conversation_id"`
				Status         string `json:"status"`
				Response       string `json:"response"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return "", "", errors.New("malformed antigravity live stream")
		}
		switch event.Event {
		case "init":
			if !agents.ValidSessionID(event.ConversationID) || (sessionID != "" && sessionID != event.ConversationID) {
				return "", "", errors.New("invalid antigravity live conversation")
			}
			sessionID = event.ConversationID
		case "result":
			results++
			if event.Result.Status != "SUCCESS" || event.Result.ConversationID != sessionID {
				return "", "", errors.New("failed antigravity live stream")
			}
			reply = strings.TrimSpace(event.Result.Response)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", errors.New("oversized antigravity live stream")
	}
	if expectedID != "" && (!agents.ValidSessionID(expectedID) || sessionID != expectedID) {
		return "", "", errors.New("antigravity resumed the wrong conversation")
	}
	if results != 1 || !agents.ValidSessionID(sessionID) || reply == "" {
		return "", "", errors.New("incomplete antigravity live stream")
	}
	return sessionID, reply, nil
}

func parseCodexResumeLiveOutput(expectedID, output string) (sessionID, reply string, err error) {
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 64<<10), liveOutputLimit)
	var replies []string
	completed := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Item     struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return "", "", errors.New("malformed codex live stream")
		}
		switch event.Type {
		case "thread.started":
			if !agents.ValidSessionID(event.ThreadID) || (sessionID != "" && sessionID != event.ThreadID) {
				return "", "", errors.New("invalid codex live thread")
			}
			sessionID = event.ThreadID
		case "item.completed":
			if event.Item.Type == "agent_message" {
				replies = append(replies, strings.TrimSpace(event.Item.Text))
			}
		case "turn.completed":
			if completed {
				return "", "", errors.New("duplicate codex live completion")
			}
			completed = true
		case "turn.failed":
			return "", "", errors.New("failed codex live stream")
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", errors.New("oversized codex live stream")
	}
	if expectedID != "" {
		if !agents.ValidSessionID(expectedID) || sessionID != expectedID {
			return "", "", errors.New("codex resumed the wrong thread")
		}
	}
	if !completed || !agents.ValidSessionID(sessionID) || len(replies) != 1 || replies[0] == "" {
		return "", "", errors.New("incomplete codex live stream")
	}
	return sessionID, replies[0], nil
}

func writeLiveSessionID(path, id string) error {
	if !agents.ValidSessionID(id) {
		return errors.New("invalid live session id")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(id); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func TestProviderResumeLiveContract(t *testing.T) {
	t.Run("both children share the layout registry and cleanup restores the parent", func(t *testing.T) {
		layout, err := procharness.NewLayout(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		parent := os.Getenv(box.ServiceStateRootEnv)
		state := filepath.Join(layout.Home, ".local", "state", "coop")
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Run("session", func(t *testing.T) {
			box.CleanupProviderFilesystem(t, layout.Home)
			for _, stage := range []string{liveResumeFresh, liveResumeContinue} {
				t.Run(stage, func(t *testing.T) {
					t.Setenv("HOME", layout.Home)
					t.Setenv("TMPDIR", layout.Tmp)
					box.UseProviderServiceState(t)
					if root := os.Getenv(box.ServiceStateRootEnv); root != state {
						t.Fatal("child used another service registry")
					}
				})
			}
		})
		if os.Getenv(box.ServiceStateRootEnv) != parent {
			t.Fatal("cleanup changed the parent service registry")
		}
	})
	const (
		id     = "018f6352-6281-7ae1-a1d5-07c3399de43d"
		marker = "COOP_LIVE_RESUME_0123456789abcdef0123456789abcdef"
	)
	t.Run("brokered key uses filtered networking in both stages", func(t *testing.T) {
		host := filepath.Join(t.TempDir(), "host-state")
		cfg := &config.Config{ConfigDir: t.TempDir()}
		if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=test-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		selection := liveprovider.Selection{Provider: "antigravity", Account: "default"}
		networkHome, err := providerResumeNetworkStateHome(cfg, selection, host)
		if err != nil || networkHome != host {
			t.Fatalf("brokered key network home = %q, %v; want %q", networkHome, err, host)
		}
		layout, err := procharness.NewLayout(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, stage := range []string{liveResumeFresh, liveResumeContinue} {
			spec := liveprovider.ChildSpec{
				Target: "antigravity", Workflow: liveWorkflowResume, Stage: stage,
				SessionID: id, SessionFile: filepath.Join(layout.State, "provider-session-id"),
			}
			env, err := providerResumeChildEnvironment(layout, networkHome, spec)
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(env, "\n")
			if !strings.Contains(joined, "COOP_EGRESS=filtered") ||
				!strings.Contains(joined, "XDG_STATE_HOME="+host) {
				t.Errorf("%s stage did not receive the host filtered gateway", stage)
			}
		}
		if err := os.WriteFile(cfg.EnvFile(), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if networkHome, err := providerResumeNetworkStateHome(cfg, selection, host); err != nil || networkHome != "" {
			t.Fatalf("no-key account network home = %q, %v; want open", networkHome, err)
		}
	})
	grokRecall := providerResumeRecallPrompt("grok")
	if strings.Contains(grokRecall, "assistant response") || !strings.Contains(grokRecall, "previous user request") {
		t.Fatalf("Grok resume probe can trigger its data-leakage check: %q", grokRecall)
	}
	if generic := providerResumeRecallPrompt("claude"); !strings.Contains(generic, "assistant response") {
		t.Fatalf("generic resume probe unexpectedly changed: %q", generic)
	}
	thread := `{"type":"thread.started","thread_id":"` + id + `"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"` + marker + `"}}` + "\n" +
		`{"type":"turn.completed"}` + "\n"
	gotID, gotReply, err := parseCodexResumeLiveOutput("", thread)
	if err != nil || gotID != id || gotReply != marker {
		t.Fatalf("parse fresh codex stream = %q, %q, %v", gotID, gotReply, err)
	}
	if _, _, err := parseCodexResumeLiveOutput(id, strings.Replace(thread, id, "018f6352-6281-7ae1-b1d5-07c3399de43d", 1)); err == nil {
		t.Fatal("codex stream for a different resumed thread was accepted")
	}
	for _, invalid := range []string{
		`not-json`,
		`{"type":"thread.started","thread_id":"` + id + `"}` + "\n" +
			`{"type":"item.completed","item":{"type":"agent_message","text":"one"}}`,
		`{"type":"thread.started","thread_id":"` + id + `"}` + "\n" +
			`{"type":"item.completed","item":{"type":"agent_message","text":"one"}}` + "\n" +
			`{"type":"turn.failed"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"one"}}` + "\n" +
			`{"type":"item.completed","item":{"type":"agent_message","text":"two"}}` + "\n" +
			`{"type":"turn.completed"}`,
	} {
		if _, _, err := parseCodexResumeLiveOutput(id, invalid); err == nil {
			t.Fatalf("invalid codex stream accepted: %q", invalid)
		}
	}
	initEvent := `{"event":"init","conversation_id":"` + id + `","init":{"model":"gemini-3.8-flash"}}` + "\n"
	result := func(status string) string {
		return `{"event":"result","result":{"conversation_id":"` + id + `","status":"` + status + `","response":"` + marker + `"}}` + "\n"
	}
	conversation := initEvent +
		`{"event":"step_update","step_update":{"conversation_id":"` + id + `","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"` + marker + `"}}` + "\n" +
		result("SUCCESS")
	if gotID, gotReply, err := parseAntigravityResumeLiveOutput("", conversation); err != nil || gotID != id || gotReply != marker {
		t.Fatalf("parse fresh antigravity stream = %q, %q, %v", gotID, gotReply, err)
	}
	if _, _, err := parseAntigravityResumeLiveOutput("018f6352-6281-7ae1-b1d5-07c3399de43d", conversation); err == nil {
		t.Fatal("antigravity stream for a different resumed conversation was accepted")
	}
	for _, invalid := range []string{`not-json`, initEvent, initEvent + result("ERROR"), initEvent + result("SUCCESS") + result("SUCCESS"), result("SUCCESS")} {
		if _, _, err := parseAntigravityResumeLiveOutput(id, invalid); err == nil {
			t.Fatalf("invalid antigravity stream accepted: %q", invalid)
		}
	}

	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		cfg := &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}
		sessionID := ""
		if ag.PresetSessionID() {
			sessionID = id
		}
		command, ok := providerResumeLiveCommand(ag, cfg, liveResumeFresh, sessionID, marker)
		if !ok || len(command) == 0 {
			t.Errorf("%s has no fresh live resume command", name)
		}
		if ag.PresetSessionID() && (!resumeCommandHasPair(command, "--session-id", id) || !resumeCommandHasPair(command, "-p", marker)) {
			t.Errorf("%s fresh command does not pin the session and prompt: %q", name, command)
		}
		if name == "codex" && (!slices.Contains(command, "--json") || len(command) < 3 || command[1] != "exec") {
			t.Errorf("%s fresh command does not expose its native session stream: %q", name, command)
		}
		if name == "antigravity" && (!resumeCommandHasPair(command, "--output-format", "stream-json") || !resumeCommandHasPair(command, "-p", marker) || slices.Contains(command, "--conversation")) {
			t.Errorf("%s fresh command does not expose its native session stream: %q", name, command)
		}
	}

	for _, name := range agents.Names() {
		t.Run(name+" resume command", func(t *testing.T) {
			ag, _ := agents.Get(name)
			cfg := &config.Config{RepoOverride: t.TempDir(), Workdir: "/workspace/live-repo", ConfigDir: t.TempDir()}
			seedProviderResumeLiveSession(t, cfg, name, id)
			command, ok := providerResumeLiveCommand(ag, cfg, liveResumeContinue, id, "repeat the prior response")
			if !ok {
				t.Fatalf("%s has no exact resume command", name)
			}
			switch name {
			case "codex":
				if len(command) < 4 || command[1] != "exec" || command[2] != "resume" || command[3] != id || !slices.Contains(command, "--json") {
					t.Fatalf("Codex resume did not use its exact native stream: %q", command)
				}
			case "antigravity":
				if !resumeCommandHasPair(command, "--conversation", id) || !resumeCommandHasPair(command, "--output-format", "stream-json") {
					t.Fatalf("Antigravity resume did not use its exact native stream: %q", command)
				}
			default:
				if !resumeCommandHasPair(command, "--resume", id) {
					t.Fatalf("%s resume did not use the exact native id: %q", name, command)
				}
			}
		})
	}

	t.Run("legacy profile transcript is not a scoped session", func(t *testing.T) {
		cfg := &config.Config{RepoOverride: t.TempDir(), Workdir: "/workspace/live-repo", ConfigDir: t.TempDir()}
		legacy := filepath.Join(cfg.AgentDir("claude"), "projects", agents.ClaudeProjectKey(box.Workdir(cfg, cfg.RepoOverride)), id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacy, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		ag, _ := agents.Get("claude")
		if command, ok := providerResumeLiveCommand(ag, cfg, liveResumeContinue, id, "repeat"); ok {
			t.Fatalf("legacy-only transcript accepted as scoped history: %q", command)
		}
	})

	prior := liveprovider.ProviderResult{Provider: "codex", CLIVersion: "codex-cli 1.2.3", Attempted: true}
	for _, tc := range []struct {
		name       string
		current    liveprovider.ProviderResult
		wantReason string
	}{
		{
			name: "skip after paid fresh request",
			current: liveprovider.ProviderResult{
				Provider: "codex", Status: liveprovider.StatusSkipped, ReasonCode: liveprovider.ReasonMissingCLI,
			},
			wantReason: liveprovider.ReasonHarnessFailed,
		},
		{
			name: "version failure after paid fresh request",
			current: liveprovider.ProviderResult{
				Provider: "codex", Status: liveprovider.StatusFailed, ReasonCode: liveprovider.ReasonVersionProbe,
				Phase: "version", ErrorClass: "process",
			},
			wantReason: liveprovider.ReasonHarnessFailed,
		},
		{
			name: "unsafe credential after paid fresh request",
			current: liveprovider.ProviderResult{
				Provider: "codex", Status: liveprovider.StatusFailed, ReasonCode: liveprovider.ReasonUnsafeCredential,
				Phase: "harness", ErrorClass: "harness", DetailCode: "credential_projection",
			},
			wantReason: liveprovider.ReasonHarnessFailed,
		},
		{
			name:       "harness failure preserves its detail",
			current:    providerResumeHarnessFailure("codex", false, "child_environment"),
			wantReason: liveprovider.ReasonHarnessFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carriedResult, carriedFailures := carryProviderResumeStage(
				prior, liveprovider.VerificationFailures{}, tc.current, liveprovider.VerificationFailures{},
			)
			result := liveprovider.FinalizeResult(carriedResult, carriedFailures)
			if !result.Attempted || result.CLIVersion != prior.CLIVersion || result.ReasonCode != tc.wantReason {
				t.Fatalf("fresh-stage attempt evidence was lost after an early resume outcome: %+v", result)
			}
			if _, err := liveprovider.NewSummary(false, []agents.Target{{Provider: "codex"}}, []liveprovider.ProviderResult{result}); err != nil {
				t.Fatalf("aggregate resume result violates the summary contract: %v (%+v)", err, result)
			}
		})
	}
}

func seedProviderResumeLiveSession(t *testing.T, cfg *config.Config, provider, id string) {
	t.Helper()
	ws := box.Workdir(cfg, cfg.RepoOverride)
	home, err := box.NativeHomePath(cfg, provider, cfg.ActiveProfile(provider), cfg.RepoOverride, false)
	if err != nil {
		t.Fatal(err)
	}
	var path, body string
	switch provider {
	case "claude":
		path = filepath.Join(home, "projects", agents.ClaudeProjectKey(ws), id+".jsonl")
		body = "{}\n"
	case "codex", "antigravity":
		// Both resume the exact native id they reported, with no history lookup.
		return
	case "grok":
		bucket := filepath.Join(home, "sessions", "live")
		if err := os.MkdirAll(bucket, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bucket, ".cwd"), []byte(ws+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(bucket, id, "summary.json")
		body = "{}\n"
	default:
		t.Fatalf("unhandled provider %q", provider)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func resumeCommandHasPair(command []string, flag, value string) bool {
	for i := 0; i+1 < len(command); i++ {
		if command[i] == flag && command[i+1] == value {
			return true
		}
	}
	return false
}
