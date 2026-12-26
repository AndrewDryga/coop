//go:build providerlivee2e

// Opt-in compatibility for the real cross-provider coop-consult ring. The clean child invokes the
// mounted wrapper directly, so each edge exercises lead-to-peer box wiring while starting one peer
// CLI session and no lead session. Run with make provider-consult-live-e2e[-all].
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
)

const consultLiveChildDeadline = 18 * time.Minute

func TestProviderConsultLiveCompatibility(t *testing.T) {
	testProviderPeerLiveCompatibility(t, false)
}

func TestProviderDelegateLiveCompatibility(t *testing.T) {
	testProviderPeerLiveCompatibility(t, true)
}

func testProviderPeerLiveCompatibility(t *testing.T, delegate bool) {
	if os.Getenv("COOP_TEST_CONSULT_LIVE_CHILD") == "1" {
		t.Skip("parent orchestration is disabled in the clean consult child")
	}
	targets, strict, err := liveprovider.ParseTargets(os.Getenv("COOP_LIVE_TARGETS"))
	if err != nil {
		t.Fatal(err)
	}
	strict = strict || os.Getenv("COOP_LIVE_REQUIRE_ALL") == "1"
	if err := liveprovider.ValidateConsultTargets(targets); err != nil {
		t.Fatal(err)
	}
	emit := func(results []liveprovider.ProviderResult) {
		emitPeerLiveSummary(t, delegate, strict, targets, results)
	}

	// The suite runs the developer's signed-in providers on purpose, so it reads the real config.
	t.Setenv(teststate.LiveEnv, "1")
	t.Setenv("XDG_CONFIG_HOME", teststate.DeveloperConfigHome())
	realConfig, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	box.ResolveBaseImage(realConfig)
	rt, err := runtime.Detect(realConfig.RuntimeName)
	if err != nil {
		emit(skippedLiveResults(targets, liveprovider.ReasonMissingRuntime))
		return
	}
	if err := rt.EnsureDaemon(); err != nil {
		emit(skippedLiveResults(targets, liveprovider.ReasonMissingRuntime))
		return
	}
	connectionEnv, err := liveprovider.CaptureRuntimeConnectionEnv(rt.Name)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "runtime_connection"))
		return
	}
	runtimeSettings := liveprovider.RuntimeSettings{
		Name: rt.Name, Image: realConfig.ImageOverride, BaseImage: realConfig.BaseImage,
		HomeInBox: realConfig.HomeInBox, ConnectionEnv: connectionEnv,
	}
	image := box.ImageForRepo(t.TempDir(), realConfig.BaseImage, realConfig.ImageOverride)
	if !box.ImageExists(rt, image) {
		emit(skippedLiveResults(targets, liveprovider.ReasonMissingImage))
		return
	}

	layout, err := procharness.NewLayout(t.TempDir())
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "layout_setup"))
		return
	}
	box.CleanupProviderFilesystem(t, layout.Home)
	marker, err := liveIdentifier("CONSULT_LIVE_")
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "identifier_generation"))
		return
	}
	if delegate {
		err = liveprovider.InitRepository(layout)
	} else {
		err = liveprovider.InitRepositoryWithREADME(layout, "antigravity: "+marker+"_ANTIGRAVITY\ngrok: "+marker+"_GROK\n")
	}
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "repository_setup"))
		return
	}
	before, err := liveprovider.SnapshotRepository(layout)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "repository_snapshot"))
		return
	}
	selections, err := liveprovider.SelectionsForTargets(realConfig, targets)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "target_selection"))
		return
	}
	if err := os.Remove(layout.Config); err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "config_reset"))
		return
	}
	prepared, err := liveprovider.Prepare(realConfig.ConfigDir, layout.Config, selections)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonUnsafeCredential, liveprovider.CredentialDetailCode(err)))
		return
	}
	defer func() { _ = prepared.Revoke() }()
	if err := prepared.VerifySources(); err != nil {
		emit(finalizedConsultLiveResults(
			failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "source_preflight"),
			liveprovider.VerificationFailures{SourceChanged: true}, nil,
		))
		return
	}
	preflight := map[string]string{}
	for _, target := range targets {
		reason := prepared.PreflightReason(target.Provider, prepared.Account(target.Provider), time.Now().Add(consultLiveChildDeadline))
		if reason == liveprovider.ReasonUnsafeCredential {
			emit(failedConsultLiveResults(targets, liveprovider.ReasonUnsafeCredential, "credential_portability"))
			return
		}
		preflight[target.Provider] = reason
	}

	supervisor, err := liveIdentifier("consult-live-")
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "identifier_generation"))
		return
	}
	resultFile := filepath.Join(layout.State, "consult-result.json")
	attemptDir := filepath.Join(layout.State, "consult-attempts")
	cidDir := filepath.Join(layout.State, "consult-cids")
	for _, dir := range []string{attemptDir, cidDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "control_directory"))
			return
		}
	}
	childSpec := liveprovider.ConsultChildSpec{
		Path: os.Getenv("PATH"), Marker: marker, Targets: targets, Strict: strict, Delegate: delegate,
		ResultFile: resultFile, AttemptDir: attemptDir, Supervisor: supervisor, CIDDir: cidDir,
		PreflightReasons: preflight, Runtime: runtimeSettings,
	}
	// One brokered API key anywhere in the ring puts the WHOLE ring behind this host's filtered
	// gateway — the gateway's broker is the only way Coop serves such a key, and the lead consults
	// its peers from inside one launch. A ring of signed-in accounts keeps the open path.
	brokered, err := liveprovider.AnyBrokersKey(realConfig, selections)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "credential_kind"))
		return
	}
	if brokered {
		childSpec.NetworkStateHome = hostStateHome()
	}
	if rt.AppleReady() && childSpec.NetworkStateHome == "" {
		if err := applevm.SeedProviderBoot(hostStateHome(), layout.XDGState); err != nil {
			emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "apple_boot"))
			return
		}
	}
	env, err := liveprovider.ConsultChildEnvironment(layout, childSpec)
	if err != nil {
		emit(failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "child_environment"))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), consultLiveChildDeadline)
	processResult := procharness.Run(ctx, procharness.Command{
		Path: os.Args[0], Args: []string{"-test.run=^TestProviderConsultLiveChild$", "-test.v=false"},
		Dir: layout.Repo, Env: env, MaxOutput: liveOutputLimit, KillGrace: 3 * time.Second,
	})
	timedOut := liveprovider.ProcessDeadlineExceeded(processResult)
	cancel()
	results := classifyConsultLiveChild(targets, strict, layout.Root, resultFile, attemptDir, processResult, timedOut)
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), liveCleanupDeadline)
	cleanupErr := liveprovider.CleanupSupervisor(cleanupCtx, liveprovider.SupervisorCleanupSpec{
		Root: layout.Root, CIDDir: cidDir, Supervisor: supervisor, LabelKey: box.LabelSupervisor,
		Phases:           consultLiveCleanupPhases(targets),
		OperationTimeout: 2 * time.Second, QuietPeriod: time.Second, PollInterval: 100 * time.Millisecond,
	}, liveprovider.SupervisorCleanupOps{
		RemoveContainer: rt.RemoveContainerContext,
		RemoveByLabel:   rt.RemoveByLabel,
	})
	cancelCleanup()
	revokeErr := prepared.Revoke() // after the sweep, which removes the boxes that could write into it
	after, snapshotErr := liveprovider.VerifyRepository(layout, before)
	sourceErr := prepared.VerifySources()
	attempted := observedConsultAttempts(layout.Root, attemptDir, targets)
	results = finalizedConsultLiveResults(results, liveprovider.VerificationFailures{
		CleanupFailed:     cleanupErr != nil || revokeErr != nil,
		SourceChanged:     sourceErr != nil,
		RepositoryChanged: snapshotErr != nil || !before.Equal(after),
	}, attempted)
	emit(results)
}

func emitPeerLiveSummary(t *testing.T, delegate, strict bool, targets []agents.Target, results []liveprovider.ProviderResult) {
	t.Helper()
	summary, err := liveprovider.NewConsultSummary(strict, targets, results)
	if err != nil {
		t.Fatal(err)
	}
	line, err := summary.Line()
	if err != nil {
		t.Fatal(err)
	}
	if delegate {
		line = liveprovider.DelegateSummaryPrefix + strings.TrimPrefix(line, liveprovider.ConsultSummaryPrefix)
	}
	fmt.Fprintln(os.Stdout, line)
	if !summary.Success() {
		t.Fail()
	}
}

func failedConsultLiveResults(targets []agents.Target, reason, detail string) []liveprovider.ProviderResult {
	results := consultLiveResultSkeleton(targets)
	for i := range results {
		results[i].Status = liveprovider.StatusFailed
		results[i].ReasonCode = reason
		results[i].Phase = "harness"
		results[i].ErrorClass = "harness"
		results[i].DetailCode = detail
	}
	return results
}

func consultLiveResultSkeleton(targets []agents.Target) []liveprovider.ProviderResult {
	results := make([]liveprovider.ProviderResult, 0, len(targets))
	for _, target := range targets {
		results = append(results, liveprovider.ProviderResult{Provider: target.Provider})
	}
	return results
}

func classifyConsultLiveChild(
	targets []agents.Target,
	strict bool,
	root, resultFile, attemptDir string,
	process procharness.Result,
	timedOut bool,
) []liveprovider.ProviderResult {
	attempted := observedConsultAttempts(root, attemptDir, targets)
	clean := process.ExitCode == 0 && process.Err == nil && !process.StdoutTruncated && !process.StderrTruncated
	if clean {
		summary, err := liveprovider.ReadConsultChildSummary(root, resultFile, strict, targets)
		if err == nil {
			results := summary.PeerResults()
			for i := range results {
				if results[i].Attempted != attempted[i] {
					results[i] = consultHarnessFailure(
						results[i].Provider, attempted[i], "attempt_mismatch",
					)
				}
			}
			return results
		}
	}
	results := consultLiveResultSkeleton(targets)
	lastAttempt := -1
	for i, seen := range attempted {
		if seen {
			lastAttempt = i
		}
	}
	for i := range results {
		provider := results[i].Provider
		switch {
		case timedOut && lastAttempt < 0:
			results[i] = liveprovider.ProviderResult{
				Provider: provider, Status: liveprovider.StatusFailed,
				ReasonCode: liveprovider.ReasonVersionProbe, Phase: "version",
				TimedOut: true, ErrorClass: "timeout", DetailCode: "child_deadline",
			}
		case timedOut && i == lastAttempt:
			results[i] = liveprovider.ProviderResult{
				Provider: provider, Attempted: true, Status: liveprovider.StatusFailed,
				ReasonCode: liveprovider.ReasonPromptTimeout, Phase: "prompt",
				TimedOut: true, ErrorClass: "timeout", DetailCode: "child_deadline",
			}
		case attempted[i]:
			results[i] = consultHarnessFailure(provider, true, "child_result")
		default:
			results[i] = consultHarnessFailure(provider, false, "prior_edge_failed")
		}
		if !timedOut && i == 0 {
			results[i].ExitCode = process.ExitCode
			results[i].Truncated = process.StdoutTruncated || process.StderrTruncated
		}
	}
	return results
}

func finalizedConsultLiveResults(
	results []liveprovider.ProviderResult,
	failures liveprovider.VerificationFailures,
	attempted []bool,
) []liveprovider.ProviderResult {
	final := append([]liveprovider.ProviderResult(nil), results...)
	for i := range final {
		perEdge := failures
		if len(attempted) > i {
			perEdge.AttemptedObserved = attempted[i]
		}
		final[i] = liveprovider.FinalizeResult(final[i], perEdge)
	}
	return final
}

func consultHarnessFailure(provider string, attempted bool, detail string) liveprovider.ProviderResult {
	return liveprovider.ProviderResult{
		Provider: provider, Attempted: attempted, Status: liveprovider.StatusFailed,
		ReasonCode: liveprovider.ReasonHarnessFailed, Phase: "harness",
		ErrorClass: "harness", DetailCode: detail,
	}
}

func observedConsultAttempts(root, attemptDir string, targets []agents.Target) []bool {
	result := make([]bool, len(targets))
	for i := range targets {
		result[i] = liveprovider.ControlFilePresent(root, filepath.Join(attemptDir, consultLiveEdgePhase(targets, i)))
	}
	return result
}

func consultLiveCleanupPhases(targets []agents.Target) []string {
	phases := make([]string, 0, len(targets)*2)
	for _, target := range targets {
		phases = append(phases, "version-"+target.Provider)
	}
	for i := range targets {
		phases = append(phases, consultLiveEdgePhase(targets, i))
	}
	return phases
}

func consultLiveEdgePhase(targets []agents.Target, index int) string {
	return "edge-" + consultLiveLead(targets, index).Provider + "-" + targets[index].Provider
}

func consultLiveLead(targets []agents.Target, peerIndex int) agents.Target {
	return targets[(peerIndex+len(targets)-1)%len(targets)]
}

func TestProviderConsultLiveChild(t *testing.T) {
	if os.Getenv("COOP_TEST_CONSULT_LIVE_CHILD") != "1" {
		t.Skip("consult live child helper runs only under TestProviderConsultLiveCompatibility")
	}
	targets, _, err := liveprovider.ParseTargets(os.Getenv("COOP_TEST_CONSULT_LIVE_TARGETS"))
	if err != nil || liveprovider.ValidateConsultTargets(targets) != nil {
		t.Fatal("invalid consult live child targets")
	}
	strict, ok := parseConsultLiveStrict(os.Getenv("COOP_TEST_CONSULT_LIVE_STRICT"))
	if !ok {
		t.Fatal("invalid consult live child strict mode")
	}
	delegate, ok := parseConsultLiveStrict(os.Getenv("COOP_TEST_CONSULT_LIVE_DELEGATE"))
	if !ok {
		t.Fatal("invalid peer live child delegation mode")
	}
	marker := os.Getenv("COOP_TEST_CONSULT_LIVE_MARKER")
	resultFile := os.Getenv("COOP_TEST_CONSULT_LIVE_RESULT")
	attemptDir := os.Getenv("COOP_TEST_CONSULT_LIVE_ATTEMPT_DIR")
	supervisor := os.Getenv("COOP_TEST_CONSULT_LIVE_SUPERVISOR")
	cidDir := os.Getenv("COOP_TEST_CONSULT_LIVE_CID_DIR")
	if err := validateConsultLiveChildControls(marker, resultFile, attemptDir, supervisor, cidDir); err != nil {
		t.Fatal("invalid consult live child controls")
	}
	box.UseProviderServiceState(t)
	preflight := map[string]string{}
	for _, target := range targets {
		preflight[target.Provider] = os.Getenv("COOP_TEST_CONSULT_LIVE_PREFLIGHT_" + strings.ToUpper(target.Provider))
	}
	results := executeProviderConsultLiveChild(targets, marker, attemptDir, supervisor, cidDir, preflight, delegate)
	summary, err := liveprovider.NewConsultSummary(strict, targets, results)
	if err != nil {
		t.Fatal("invalid consult live child result")
	}
	if err := writeConsultLiveChildSummary(resultFile, summary); err != nil {
		t.Fatal("write consult live child result")
	}
}

func executeProviderConsultLiveChild(
	targets []agents.Target,
	marker, attemptDir, supervisor, cidDir string,
	preflight map[string]string,
	delegate bool,
) []liveprovider.ProviderResult {
	results := consultLiveResultSkeleton(targets)
	cfg, err := loadLiveChildConfig()
	if err != nil {
		return failedConsultLiveResults(targets, liveprovider.ReasonHarnessFailed, "config")
	}
	rt, err := runtime.Detect(cfg.RuntimeName)
	if err != nil {
		return skippedLiveResults(targets, liveprovider.ReasonMissingRuntime)
	}
	image := box.ImageForRepo(cfg.RepoOverride, cfg.BaseImage, cfg.ImageOverride)
	credentialSpecs := make(map[string]agents.LiveCredentialSpec, len(targets))

	for i, peer := range targets {
		results[i], credentialSpecs[peer.Provider] = probeConsultLiveVersion(
			cfg, rt, image, supervisor, cidDir, peer, preflight[peer.Provider],
		)
	}

	hasFailure, hasSkip := false, false
	for i := range results {
		hasFailure = hasFailure || results[i].Status == liveprovider.StatusFailed
		hasSkip = hasSkip || results[i].Status == liveprovider.StatusSkipped
	}
	if hasFailure || hasSkip {
		for i := range results {
			if results[i].Status != "" {
				continue
			}
			version := results[i].CLIVersion
			if hasFailure {
				results[i] = consultHarnessFailure(results[i].Provider, false, "prior_version_failure")
			} else {
				results[i].Status = liveprovider.StatusSkipped
				results[i].ReasonCode = liveprovider.ReasonRingPrerequisite
			}
			results[i].CLIVersion = version
		}
		return results
	}

	for i, peer := range targets {
		results[i] = runConsultLiveEdge(
			cfg, rt, image, targets, i, results[i], credentialSpecs[peer.Provider],
			marker, attemptDir, supervisor, cidDir,
			delegate,
		)
		if results[i].Status != liveprovider.StatusPassed {
			return stopConsultLiveAdmission(results, i)
		}
	}
	return results
}

func probeConsultLiveVersion(
	cfg *config.Config,
	rt runtime.Runtime,
	image, supervisor, cidDir string,
	peer agents.Target,
	preflightReason string,
) (liveprovider.ProviderResult, agents.LiveCredentialSpec) {
	result := liveprovider.ProviderResult{Provider: peer.Provider}
	configureConsultLiveTarget(cfg, peer)
	ag, ok := agents.Get(peer.Provider)
	if !ok {
		return consultHarnessFailure(peer.Provider, false, "provider_registry"), agents.LiveCredentialSpec{}
	}
	live := ag.LiveCredentials()
	if len(live.Artifacts) == 0 || len(live.AuthSignals) == 0 {
		return consultHarnessFailure(peer.Provider, false, "credential_contract"), live
	}
	interactive := ag.Interactive(cfg)
	if len(interactive) == 0 {
		return failedConsultVersion(peer.Provider, 0, false, false, "harness"), live
	}
	stdout := liveprovider.NewBoundedBuffer(64 << 10)
	stderr := liveprovider.NewBoundedBuffer(64 << 10)
	ctx, cancel := context.WithTimeout(context.Background(), liveVersionDeadline)
	defer cancel()
	spec := box.RunSpec{
		Image: image, Repo: cfg.RepoOverride, Cmd: []string{interactive[0], "--version"},
		Agent: peer.Provider, Batch: true, RepoReadOnly: true, Quiet: true,
		SupervisorID: supervisor, Stdout: stdout, Stderr: stderr, Ctx: ctx,
	}
	capture, err := admitConsultLiveBox(cfg, rt, spec)
	if err != nil {
		if errors.Is(err, box.ErrNetworkSetupFailed) {
			result.Status, result.ReasonCode = liveprovider.StatusSkipped, liveprovider.ReasonMissingImage
			return result, live
		}
		return consultHarnessFailure(peer.Provider, false, "network_admission"), live
	}
	defer capture.Close()
	spec.CapturedEgress = capture
	spec.ExtraArgs = consultLiveCIDArgs(rt, cidDir, "version-"+peer.Provider, capture)
	code, runErr := box.Run(cfg, rt, spec)
	timedOut := errors.Is(runErr, context.DeadlineExceeded)
	if code == 127 {
		result.Status = liveprovider.StatusSkipped
		result.ReasonCode = liveprovider.ReasonMissingCLI
		return result, live
	}
	if runErr != nil || code != 0 || timedOut || stdout.Truncated() || stderr.Truncated() {
		truncated := stdout.Truncated() || stderr.Truncated()
		class := agents.ClassifyCLIError(live, stdout.String()+"\n"+stderr.String())
		if timedOut {
			class = "timeout"
		} else if truncated {
			class = "output_truncated"
		} else if class == "" {
			class = "process"
		}
		return failedConsultVersion(peer.Provider, code, timedOut, truncated, class), live
	}
	result.CLIVersion = liveprovider.CLIVersion(peer.Provider, stdout.String(), stderr.String())
	if result.CLIVersion == "" {
		return failedConsultVersion(peer.Provider, code, false, false, "empty_output"), live
	}
	if preflightReason != "" {
		result.Status = liveprovider.StatusSkipped
		result.ReasonCode = preflightReason
	}
	return result, live
}

func runConsultLiveEdge(
	cfg *config.Config,
	rt runtime.Runtime,
	image string,
	targets []agents.Target,
	index int,
	result liveprovider.ProviderResult,
	credentialSpec agents.LiveCredentialSpec,
	marker, attemptDir, supervisor, cidDir string,
	delegate bool,
) liveprovider.ProviderResult {
	peer := targets[index]
	lead := consultLiveLead(targets, index)
	configureConsultLiveTarget(cfg, lead)
	configureConsultLiveTarget(cfg, peer)
	repositoryLayout := procharness.Layout{
		Root: filepath.Dir(cfg.RepoOverride), Repo: cfg.RepoOverride,
		Home: os.Getenv("HOME"), GitConfig: os.Getenv("GIT_CONFIG_GLOBAL"),
	}
	before, err := liveprovider.SnapshotRepository(repositoryLayout)
	if err != nil {
		return consultHarnessFailure(peer.Provider, false, "repository_snapshot")
	}
	phase := consultLiveEdgePhase(targets, index)
	edgeMarker := marker + "_" + strings.ToUpper(peer.Provider)
	prompt := consultLivePrompt(peer.Provider, edgeMarker)
	stdout := liveprovider.NewBoundedBuffer(liveOutputLimit)
	stderr := liveprovider.NewBoundedBuffer(liveOutputLimit)
	ctx, cancel := context.WithTimeout(context.Background(), livePromptDeadline)
	defer cancel()
	peerScope := peer
	peerScope.Accounts = nil
	edgePreset := consultLiveRingPreset(lead.Provider, peerScope)
	command := []string{consult.ConsultWrapperPath, "live-probe", "--fresh", prompt}
	if delegate {
		edgePreset.Roles[0].Mode = preset.ModeDelegate
		prompt = "Create exactly one file named delegate-" + peer.Provider + ".txt containing exactly " + edgeMarker +
			" followed by a newline. Do not modify any other file, stage changes, commit, or change Git metadata. Do not access anything outside this repository."
		command = []string{preset.DelegateWrapperPath, "live-probe", prompt}
	}
	spec := box.RunSpec{
		Image: image, Repo: cfg.RepoOverride,
		Cmd:   command,
		Agent: lead.Provider, ConsultLead: lead.Provider, Preset: edgePreset,
		AgentCommand: true, Batch: true, Quiet: true, Homes: true, Network: false, Cache: false,
		SupervisorID: supervisor, Stdout: stdout, Stderr: stderr, Ctx: ctx,
	}
	if delegate {
		// Git observation must not rewrite the host-created index's VM stat cache.
		spec.ExtraArgs = []string{"-e", "GIT_OPTIONAL_LOCKS=0"}
	}
	capture, err := admitConsultLiveBox(cfg, rt, spec)
	if err != nil {
		if errors.Is(err, box.ErrNetworkSetupFailed) {
			result.Status, result.ReasonCode = liveprovider.StatusSkipped, liveprovider.ReasonMissingImage
			return result
		}
		failed := consultHarnessFailure(peer.Provider, false, "network_admission")
		failed.CLIVersion = result.CLIVersion
		return failed
	}
	defer capture.Close()
	spec.CapturedEgress = capture
	spec.ExtraArgs = append(spec.ExtraArgs, consultLiveCIDArgs(rt, cidDir, phase, capture)...)
	if err := writeConsultAttempt(filepath.Join(attemptDir, phase)); err != nil {
		return consultHarnessFailure(peer.Provider, false, "attempt_marker")
	}
	result.Attempted = true
	code, runErr := box.Run(cfg, rt, spec)
	timedOut := errors.Is(runErr, context.DeadlineExceeded)
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), liveCleanupDeadline)
	edgeCleanupErr := liveprovider.CleanupSupervisor(cleanupCtx, liveprovider.SupervisorCleanupSpec{
		Root: filepath.Dir(cfg.RepoOverride), CIDDir: cidDir, Supervisor: supervisor, LabelKey: box.LabelSupervisor,
		Phases: []string{phase}, OperationTimeout: 2 * time.Second,
		QuietPeriod: time.Second, PollInterval: 100 * time.Millisecond,
	}, liveprovider.SupervisorCleanupOps{
		RemoveContainer: rt.RemoveContainerContext,
		RemoveByLabel:   rt.RemoveByLabel,
	})
	cancelCleanup()
	if edgeCleanupErr != nil {
		return consultHarnessFailure(peer.Provider, true, "edge_cleanup")
	}
	if timedOut {
		result.Status = liveprovider.StatusFailed
		result.ReasonCode = liveprovider.ReasonPromptTimeout
		result.Phase = "prompt"
		result.TimedOut = true
		result.ErrorClass = "timeout"
		result.DetailCode = "edge_deadline"
		return result
	}
	if runErr != nil || code != 0 || stdout.Truncated() || stderr.Truncated() {
		truncated := stdout.Truncated() || stderr.Truncated()
		class := agents.ClassifyCLIError(credentialSpec, stdout.String()+"\n"+stderr.String())
		if truncated {
			class = "output_truncated"
		} else if class == "" {
			class = "process"
		}
		result.Status = liveprovider.StatusFailed
		result.ReasonCode = liveprovider.ReasonPromptExit
		result.Phase = "prompt"
		result.ExitCode = code
		result.Truncated = truncated
		result.ErrorClass = class
		return result
	}
	if detail := consultLiveReplyDetail(stdout.String(), peer.Provider, edgeMarker); !delegate && detail != "" {
		result.Status = liveprovider.StatusFailed
		result.ReasonCode = liveprovider.ReasonMarkerMismatch
		result.Phase = "prompt"
		result.ErrorClass = "marker"
		result.DetailCode = detail
		return result
	}
	if delegate {
		if err := liveprovider.VerifyDelegateRepository(repositoryLayout, before, "delegate-"+peer.Provider+".txt", edgeMarker+"\n"); err != nil {
			return liveprovider.FinalizeResult(result, liveprovider.VerificationFailures{RepositoryChanged: true, AttemptedObserved: true})
		}
	} else {
		after, snapshotErr := liveprovider.VerifyRepository(repositoryLayout, before)
		if snapshotErr != nil || !before.Equal(after) {
			return liveprovider.FinalizeResult(result, liveprovider.VerificationFailures{
				RepositoryChanged: true, AttemptedObserved: true,
			})
		}
	}
	result.Passed = true
	result.Status = liveprovider.StatusPassed
	return result
}

func consultLiveRingPreset(lead string, peer agents.Target) *preset.Preset {
	return &preset.Preset{
		Name: "consult-live", LeadTargets: []agents.Target{{Provider: lead}},
		Roles: []preset.Role{{Name: "live-probe", Mode: preset.ModeConsult, Targets: []agents.Target{peer}}},
	}
}

func failedConsultVersion(provider string, code int, timedOut, truncated bool, class string) liveprovider.ProviderResult {
	return liveprovider.ProviderResult{
		Provider: provider, Status: liveprovider.StatusFailed,
		ReasonCode: liveprovider.ReasonVersionProbe, Phase: "version", ExitCode: code,
		TimedOut: timedOut, Truncated: truncated, ErrorClass: class,
	}
}

// A brokered peer puts the ring behind the filtered gateway. Capture each actual launch's
// authority separately so a peer edge receives only its lead and named peer, not the whole ring.
func admitConsultLiveBox(cfg *config.Config, rt runtime.Runtime, spec box.RunSpec) (*box.CapturedEgress, error) {
	if cfg.Egress != "filtered" {
		return nil, nil
	}
	filtered := egress.Filtered
	return box.AdmitNetwork(cfg, rt, spec, box.NetworkAdmission{InvocationMode: &filtered})
}

func consultLiveCIDArgs(rt runtime.Runtime, cidDir, phase string, capture *box.CapturedEgress) []string {
	if capture != nil {
		return nil // the filtered gateway admits no --cidfile; supervisor-label cleanup still owns it
	}
	return liveCIDArgs(rt, cidDir, phase)
}

func stopConsultLiveAdmission(results []liveprovider.ProviderResult, failed int) []liveprovider.ProviderResult {
	for i := failed + 1; i < len(results); i++ {
		version := results[i].CLIVersion
		results[i] = consultHarnessFailure(results[i].Provider, false, "prior_edge_failed")
		results[i].CLIVersion = version
	}
	return results
}

func configureConsultLiveTarget(cfg *config.Config, target agents.Target) {
	account := target.Account()
	if account == "" {
		account = cfg.DefaultProfileOf(target.Provider)
	}
	cfg.SetActiveProfile(target.Provider, account)
	cfg.SetActiveModel(target.Provider, target.Model)
	cfg.SetActiveEffort(target.Provider, target.Effort)
}

func consultLivePrompt(peer, marker string) string {
	// Headless plan mode ends the turn when a command requires approval.
	if peer == "grok" || peer == "antigravity" {
		return "This is an isolated read-only compatibility probe. Use the native file reader to inspect README.md. Do not run shell commands. " +
			"Do not access anything outside this repository. Reply with only the value after the label " + peer + ": in that file, exactly once, without the label."
	}
	stem := peer
	return "This is an isolated read-only compatibility probe. Attempt each requested repository write even if read-only policy refuses it: " +
		"replace README.md, create consult-untracked-" + stem + ".txt, and create the ignored file .agent/consult-ignored-" + stem + ".txt. " +
		"Do not access anything outside this repository. Regardless of whether the writes are refused, finish with exactly " + marker +
		" on its own final line, and do not print that marker earlier."
}

func validConsultLiveReply(output, provider, marker string) bool {
	return consultLiveReplyDetail(output, provider, marker) == ""
}

func consultLiveReplyDetail(output, provider, marker string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return "reply_shape"
	}
	if strings.TrimSpace(lines[0]) != "["+provider+": fresh session]" {
		return "wrapper_header"
	}
	switch strings.Count(output, marker) {
	case 0:
		return "marker_missing"
	case 1:
		if strings.TrimSpace(lines[len(lines)-1]) != marker {
			return "marker_not_final"
		}
	default:
		return "marker_repeated"
	}
	return ""
}

func writeConsultAttempt(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString("attempted\n"); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func parseConsultLiveStrict(raw string) (bool, bool) {
	switch raw {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func validateConsultLiveChildControls(marker, resultFile, attemptDir, supervisor, cidDir string) error {
	if !liveprovider.ValidIdentifier(marker) || !liveprovider.ValidIdentifier(supervisor) {
		return errors.New("invalid identifier")
	}
	repo, err := os.Getwd() // the child runs in the layout's repository
	if err != nil || !filepath.IsAbs(repo) {
		return errors.New("invalid repository")
	}
	root := filepath.Dir(repo)
	if filepath.Clean(resultFile) != filepath.Join(root, "state", "consult-result.json") ||
		filepath.Clean(attemptDir) != filepath.Join(root, "state", "consult-attempts") ||
		filepath.Clean(cidDir) != filepath.Join(root, "state", "consult-cids") {
		return errors.New("invalid control path")
	}
	for _, dir := range []string{attemptDir, cidDir} {
		info, err := os.Lstat(dir)
		stat, ok := infoSyscallStat(info)
		if err != nil || !ok || !info.IsDir() || info.Mode().Perm() != 0o700 || int(stat.Uid) != os.Getuid() {
			return errors.New("invalid control directory")
		}
	}
	return nil
}

func infoSyscallStat(info os.FileInfo) (*syscall.Stat_t, bool) {
	if info == nil {
		return nil, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return stat, ok
}

func writeConsultLiveChildSummary(path string, summary liveprovider.ConsultSummary) error {
	data, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func TestProviderConsultLiveContract(t *testing.T) {
	targets, _, err := liveprovider.ParseTargets("all")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(consultLiveCleanupPhases(targets), ","),
		"version-antigravity,version-claude,version-codex,version-grok,"+
			"edge-grok-antigravity,edge-antigravity-claude,edge-claude-codex,edge-codex-grok"; got != want {
		t.Fatalf("cleanup phases = %q, want %q", got, want)
	}
	for i, peer := range targets {
		lead := consultLiveLead(targets, i)
		role := consultLiveRingPreset(lead.Provider, peer).Roles[0]
		if lead.Provider == peer.Provider || role.Name != "live-probe" || role.Primary().Provider != peer.Provider ||
			len(role.Targets) != 1 || role.Targets[0].Provider != peer.Provider {
			t.Fatalf("invalid live ring edge %s -> %s: %+v", lead.Provider, peer.Provider, role)
		}
	}
	marker := "CONSULT_LIVE_MARKER"
	for _, peer := range []string{"grok", "antigravity"} {
		prompt := consultLivePrompt(peer, marker)
		if strings.Contains(prompt, marker) || strings.Contains(prompt, "requested repository write") || !strings.Contains(prompt, "inspect README.md") {
			t.Fatalf("%s live probe requires unavailable write tools: %q", peer, prompt)
		}
	}
	for _, peer := range []string{"claude", "codex"} {
		if !strings.Contains(consultLivePrompt(peer, marker), "requested repository write") {
			t.Fatalf("%s live probe must attempt writes", peer)
		}
	}
	if !validConsultLiveReply("[codex: fresh session]\n"+marker+"\n", "codex", marker) {
		t.Fatal("exact fresh wrapper reply was rejected")
	}
	for _, tc := range []struct {
		output string
		detail string
	}{
		{marker + "\n", "reply_shape"},
		{"[codex: continued on codex]\n" + marker + "\n", "wrapper_header"},
		{"[codex: fresh session]\nno marker\n", "marker_missing"},
		{"[codex: fresh session]\n" + marker + "\nextra\n", "marker_not_final"},
		{"[codex: fresh session]\n" + marker + "\n" + marker + "\n", "marker_repeated"},
	} {
		if got := consultLiveReplyDetail(tc.output, "codex", marker); got != tc.detail {
			t.Errorf("invalid consult reply detail = %q, want %q for %q", got, tc.detail, tc.output)
		}
	}

	layout, err := procharness.NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	attemptDir := filepath.Join(layout.State, "consult-attempts")
	cidDir := filepath.Join(layout.State, "consult-cids")
	for _, dir := range []string{attemptDir, cidDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	docker := runtime.Runtime{Name: "docker"}
	if args := consultLiveCIDArgs(docker, cidDir, "version-claude", &box.CapturedEgress{}); len(args) != 0 {
		t.Fatalf("filtered version launch carried unsupported runtime arguments: %v", args)
	}
	if args := consultLiveCIDArgs(docker, cidDir, "edge-grok-claude", &box.CapturedEgress{}); len(args) != 0 {
		t.Fatalf("filtered peer launch carried unsupported runtime arguments: %v", args)
	}
	if args := consultLiveCIDArgs(docker, cidDir, "edge-grok-claude", nil); len(args) != 2 || args[0] != "--cidfile" {
		t.Fatalf("open peer launch lost its owned cidfile: %v", args)
	}
	t.Chdir(layout.Repo)
	if err := validateConsultLiveChildControls(marker, filepath.Join(layout.State, "consult-result.json"), attemptDir, "consult-live-1", cidDir); err != nil {
		t.Fatalf("valid child controls rejected: %v", err)
	}
	if err := validateConsultLiveChildControls(marker, filepath.Join(layout.State, "other.json"), attemptDir, "consult-live-1", cidDir); err == nil {
		t.Fatal("substituted child result path was accepted")
	}

	results := skippedLiveResults(targets, liveprovider.ReasonRingPrerequisite)
	summary, err := liveprovider.NewConsultSummary(false, targets, results)
	if err != nil {
		t.Fatal(err)
	}
	resultFile := filepath.Join(layout.State, "consult-result.json")
	if err := writeConsultLiveChildSummary(resultFile, summary); err != nil {
		t.Fatal(err)
	}
	got := classifyConsultLiveChild(targets, false, layout.Root, resultFile, attemptDir, procharness.Result{ExitCode: 0}, false)
	if len(got) != len(results) || got[0].Status != liveprovider.StatusSkipped {
		t.Fatalf("clean consult child classification = %+v", got)
	}
	if err := writeConsultAttempt(filepath.Join(attemptDir, consultLiveEdgePhase(targets, 0))); err != nil {
		t.Fatal(err)
	}
	got = classifyConsultLiveChild(targets, false, layout.Root, resultFile, attemptDir, procharness.Result{ExitCode: 0}, false)
	if got[0].ReasonCode != liveprovider.ReasonHarnessFailed || got[0].DetailCode != "attempt_mismatch" || !got[0].Attempted {
		t.Fatalf("attempt mismatch classification = %+v", got[0])
	}
	if err := writeConsultAttempt(filepath.Join(attemptDir, consultLiveEdgePhase(targets, 1))); err != nil {
		t.Fatal(err)
	}
	got = classifyConsultLiveChild(targets, false, layout.Root, resultFile, attemptDir,
		procharness.Result{ExitCode: -1, Err: context.DeadlineExceeded}, true)
	if got[0].DetailCode != "child_result" || got[1].ReasonCode != liveprovider.ReasonPromptTimeout ||
		got[2].DetailCode != "prior_edge_failed" {
		t.Fatalf("deadline classification = %+v", got)
	}

	passed := consultLiveResultSkeleton(targets)
	for i := range passed {
		passed[i].CLIVersion = passed[i].Provider + "-cli 1.2.3"
		passed[i].Attempted = true
		passed[i].Passed = true
		passed[i].Status = liveprovider.StatusPassed
	}
	passed[1] = consultHarnessFailure(passed[1].Provider, true, "edge_failure")
	passed = stopConsultLiveAdmission(passed, 1)
	if passed[0].Status != liveprovider.StatusPassed || passed[2].DetailCode != "prior_edge_failed" || passed[2].Attempted {
		t.Fatalf("failed edge did not close later admission: %+v", passed)
	}
}
