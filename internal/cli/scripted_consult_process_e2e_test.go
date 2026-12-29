//go:build providere2e

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
)

func TestProviderScriptedConsultArms(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for index, lead := range providers {
		peer := providers[(index+1)%len(providers)]
		t.Run(lead+"_to_"+peer, func(t *testing.T) {
			baseline, err := liveprovider.SnapshotRepository(suite.layout)
			if err != nil {
				t.Fatal(err)
			}
			prompt := "fixture consult question for " + peer
			reply := "fixture consult reply from " + peer
			model := directProviderContracts[peer].models[0]
			effort := directDefaultEffort(directProviderContracts[peer])
			scenario := consultProcessScenario(lead, providers,
				[]consultCallSpec{{Target: peer, Mode: "fresh", Prompt: prompt, ExitCode: 0}},
				[]consultStepSpec{{
					Provider: peer, Delivery: "fresh", Result: "usable", Prompt: prompt,
					Reply: reply, Model: model, Effort: effort, UsageIn: consultUsage(peer, 3), UsageOut: consultUsage(peer, 2),
				}},
			)
			result, trace := suite.session(t, []string{lead, "--peer", peer}, scenario)
			if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, reply) {
				t.Fatalf("coop %s --peer %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", lead, peer, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
			}
			after, err := liveprovider.VerifyRepository(suite.layout, baseline)
			if err != nil {
				t.Fatal(err)
			}
			if !baseline.Equal(after) {
				t.Fatal("consult process changed the writable repository")
			}

			run := oneProcessEvent(t, trace, "runtime", "run")
			assertConsultMounts(t, suite, run, lead, peer)
			assertConsultEnvironment(t, run.Run.Environment, lead, peer, model, effort)
			start := oneProcessEvent(t, trace, "peer", "start")
			if start.Consult == nil {
				t.Fatal("peer start has no consult metadata")
			}
			if start.Consult.Provider != peer || start.Consult.Delivery != "fresh" || start.Consult.Result != "usable" ||
				start.Consult.Model != model || start.Consult.Effort != effort || start.Consult.PromptHash != processTraceValue(prompt) {
				t.Fatalf("peer metadata = %#v", start.Consult)
			}
			wantArgv := consultFreshTraceArgv(peer, model, effort, prompt, start.Consult.SessionHash)
			if !reflect.DeepEqual(start.Argv, wantArgv) {
				t.Fatalf("%s consult argv = %q, want %q", peer, start.Argv, wantArgv)
			}
			assertConsultEnvironment(t, start.Environment, lead, peer, model, effort)
			for _, event := range trace {
				if event.PID > 0 {
					awaitProcessGone(t, event.PID)
				}
			}
		})
	}
}

func TestProviderScriptedConsultDirectedFallbackPairs(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	pairCount := 0
	for _, first := range providers {
		for _, second := range providers {
			if first == second {
				continue
			}
			pairCount++
			first, second := first, second
			t.Run(first+"_to_"+second, func(t *testing.T) {
				lead := providerPairLead(providers, first, second)
				presetName := "pair-" + first + "-" + second
				persona := suite.writeConsultPairPreset(t, presetName, lead, first, second)
				baseline, err := liveprovider.SnapshotRepository(suite.layout)
				if err != nil {
					t.Fatal(err)
				}
				firstTarget := providerPairTarget(first)
				secondTarget := providerPairTarget(second)
				freshQuestion := "pair fresh question " + first + " " + second
				continueQuestion := "pair follow-up " + first + " " + second
				exhaustQuestion := "pair exhaustion " + first + " " + second
				freshPrompt := consultPersonaPrompt(persona, freshQuestion)
				continuePrompt := consultPersonaPrompt(persona, continueQuestion)
				exhaustPrompt := consultPersonaPrompt(persona, exhaustQuestion)
				reply := "pair fallback reply from " + second
				continuedReply := "pair continued reply from " + second
				calls := []consultCallSpec{
					{Target: "advisor", Mode: "fresh", Prompt: freshQuestion, ExitCode: 0},
					{Target: "advisor", Mode: "continue", Prompt: continueQuestion, ExitCode: 0},
					{Target: "advisor", Mode: "fresh", Prompt: exhaustQuestion, ExitCode: 75},
				}
				steps := []consultStepSpec{
					consultPairStep(firstTarget, "fresh", "limited", freshPrompt, ""),
					consultPairStep(secondTarget, "fresh", "usable", freshPrompt, reply),
					consultPairStep(secondTarget, "resume", "usable", continuePrompt, continuedReply),
					consultPairStep(firstTarget, "fresh", "limited", exhaustPrompt, ""),
					consultPairStep(secondTarget, "fresh", "limited", exhaustPrompt, ""),
				}
				result, trace := suite.session(t, []string{presetName}, consultProcessScenario(lead, providers, calls, steps))
				if result.Err != nil || result.ExitCode != 75 || !strings.Contains(result.Stdout, reply) || !strings.Contains(result.Stdout, continuedReply) ||
					!strings.Contains(result.Stderr, "exhausted all 2 targets") {
					t.Fatalf("pair %s -> %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", first, second, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
				}
				after, err := liveprovider.VerifyRepository(suite.layout, baseline)
				if err != nil {
					t.Fatal(err)
				}
				if !baseline.Equal(after) {
					t.Fatal("directed fallback pair changed the writable repository")
				}
				starts := processEvents(trace, "peer", "start")
				if len(starts) != len(steps) {
					t.Fatalf("pair started %d peer attempts, want %d", len(starts), len(steps))
				}
				for index, event := range starts {
					want := steps[index]
					if event.Consult == nil || event.Consult.Step != index || event.Consult.Provider != want.Provider ||
						event.Consult.Delivery != want.Delivery || event.Consult.Result != want.Result ||
						event.Consult.PromptHash != processTraceValue(want.Prompt) || event.Consult.Model != want.Model || event.Consult.Effort != want.Effort {
						t.Errorf("pair peer step %d = %#v, want %#v", index, event.Consult, want)
					}
				}
				run := oneProcessEvent(t, trace, "runtime", "run")
				assertConsultRoleWiring(t, run.Run, lead, firstTarget, secondTarget)
				for _, event := range trace {
					if event.PID > 0 {
						awaitProcessGone(t, event.PID)
					}
				}
			})
		}
	}
	if pairCount != len(providers)*(len(providers)-1) {
		t.Fatalf("directed fallback pairs = %d, providers = %v", pairCount, providers)
	}
}

func TestProviderScriptedConsultContinuityRecoveryMatrix(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for index, peer := range providers {
		lead := providers[(index+1)%len(providers)]
		peer, lead := peer, lead
		t.Run(peer, func(t *testing.T) {
			t.Run("deleted id replays bounded transcript", func(t *testing.T) {
				q1, r1 := "continuity first question", "continuity first reply"
				q2, r2 := "continuity delta", "successful prose may mention rate limit without falling back"
				q3, r3 := "continuity after local id deletion", "continuity recovered reply"
				calls := []consultCallSpec{
					{Target: peer, Mode: "fresh", Prompt: q1, ExitCode: 0},
					{Target: peer, Mode: "continue", Prompt: q2, ExitCode: 0},
					{Target: peer, Mode: "continue", Prompt: q3, ExitCode: 0, DropID: true},
				}
				steps := []consultStepSpec{
					consultDirectStep(peer, "fresh", "usable", q1, r1),
					consultDirectStep(peer, "resume", "usable", q2, r2),
					consultDirectStep(peer, "fresh", "usable", consultRecoveryPrompt([]consultTurn{{q1, r1}, {q2, r2}}, q3), r3),
				}
				result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
				if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, r3) || !strings.Contains(result.Stdout, "started FRESH from the saved transcript") {
					t.Fatalf("deleted-id recovery for %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", peer, result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				assertConsultDeliverySequence(t, trace, []string{"fresh", "resume", "fresh"})
				assertConsultSessionSequence(t, trace)
				assertConsultStateSecure(t, suite, peer, true)
			})

			t.Run("failed resume recovers next call", func(t *testing.T) {
				q1, r1 := "failed-resume first question", "failed-resume first reply"
				q2 := "failed-resume delta"
				q3, r3 := "failed-resume retry", "failed-resume recovered reply"
				calls := []consultCallSpec{
					{Target: peer, Mode: "fresh", Prompt: q1, ExitCode: 0},
					{Target: peer, Mode: "continue", Prompt: q2, ExitCode: 42},
					{Target: peer, Mode: "continue", Prompt: q3, ExitCode: 0},
				}
				steps := []consultStepSpec{
					consultDirectStep(peer, "fresh", "usable", q1, r1),
					consultDirectStep(peer, "resume", "failed-resume", q2, ""),
					consultDirectStep(peer, "fresh", "usable", consultRecoveryPrompt([]consultTurn{{q1, r1}}, q3), r3),
				}
				result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
				if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, r3) {
					t.Fatalf("failed-resume recovery for %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", peer, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
				}
				assertConsultDeliverySequence(t, trace, []string{"fresh", "resume", "fresh"})
				assertConsultStateSecure(t, suite, peer, true)
			})
		})
	}
}

func TestProviderScriptedConsultFailureMatrix(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for index, peer := range providers {
		lead := providers[(index+1)%len(providers)]
		peer, lead := peer, lead
		t.Run(peer, func(t *testing.T) {
			calls := []consultCallSpec{
				{Target: peer, Mode: "fresh", Prompt: "empty question", ExitCode: 1},
				{Target: peer, Mode: "fresh", Prompt: "stderr-only question", ExitCode: 1},
			}
			empty := consultDirectStep(peer, "fresh", "empty", "empty question", "")
			stderrOnly := consultDirectDiagnosticStep(peer, "stderr-only", "stderr-only question", "fixture stderr diagnostic")
			steps := []consultStepSpec{
				empty, empty,
				stderrOnly, stderrOnly,
			}
			if peer == "codex" {
				calls = append(calls, consultCallSpec{Target: peer, Mode: "fresh", Prompt: "malformed question", ExitCode: 1})
				malformed := consultDirectStep(peer, "fresh", "malformed", "malformed question", "")
				steps = append(steps, malformed, malformed)
			}
			calls = append(calls, consultCallSpec{Target: peer, Mode: "fresh", Prompt: "ordinary failure question", ExitCode: 23})
			ordinary := consultDirectDiagnosticStep(peer, "ordinary", "ordinary failure question", "fixture ordinary diagnostic")
			steps = append(steps, ordinary, ordinary)
			result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
			if result.Err != nil || result.ExitCode != 23 || strings.Contains(result.Stdout, "fixture stderr diagnostic") || !strings.Contains(result.Stderr, "fixture stderr diagnostic") {
				t.Fatalf("failure matrix for %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", peer, result.ExitCode, result.Err, result.Stdout, result.Stderr)
			}
			if got := len(processEvents(trace, "peer", "start")); got != len(steps) {
				t.Fatalf("failure matrix for %s started %d peers, want %d", peer, got, len(steps))
			}
			assertConsultStateSecure(t, suite, peer, false)
		})
	}
}

func TestProviderScriptedConsultTimeoutAndOverflowMatrix(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	assertProcessesGone := func(t *testing.T, trace []*processTrace) {
		t.Helper()
		for _, event := range trace {
			if event.PID > 0 {
				awaitProcessGone(t, event.PID)
			}
		}
	}
	// Both consult bounds default to 0 (unlimited) in production, so a case that needs one raises
	// it here — the same opt-in a real run would make.
	setFixtureEnv := func(key string, value int) {
		t.Helper()
		path := filepath.Join(suite.layout.Config, "env")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines, found := strings.Split(string(body), "\n"), 0
		for index, line := range lines {
			if strings.HasPrefix(line, key+"=") {
				lines[index] = fmt.Sprintf("%s=%d", key, value)
				found++
			}
		}
		if found != 1 {
			t.Fatalf("fixture env has %d %s entries, want 1", found, key)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setTimeout := func(seconds int) {
		t.Helper()
		setFixtureEnv("COOP_CONSULT_TIMEOUT", seconds)
	}

	// This case is ABOUT the bound; its peer never replies, so a tiny one holds on any host.
	setTimeout(2)
	t.Run("timeout", func(t *testing.T) {
		for index, peer := range providers {
			lead := providers[(index+1)%len(providers)]
			peer, lead := peer, lead
			t.Run(peer, func(t *testing.T) {
				calls := []consultCallSpec{{Target: peer, Mode: "fresh", Prompt: "timeout question", ExitCode: 124}}
				steps := []consultStepSpec{consultDirectStep(peer, "fresh", "timeout", "timeout question", "")}
				result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
				if result.Err != nil || result.ExitCode != 124 || !strings.Contains(result.Stderr, "no reply within 2s") {
					t.Fatalf("timeout for %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", peer, result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				if len(processEvents(trace, "peer", "ready")) != 1 || len(processEvents(trace, "timeout", "exit")) != 1 {
					t.Fatalf("timeout trace for %s did not own the provider process:\n%s", peer, readProcessFile(t, suite.layout.Trace))
				}
				assertConsultStateSecure(t, suite, peer, false)
				assertProcessesGone(t, trace)
			})
		}
	})

	// Overflow classification must not race the deliberately tiny deadline used above.
	setTimeout(10)
	t.Run("overflow", func(t *testing.T) {
		// This case is ABOUT the bound, so it asks for one; unbounded is the default everywhere else.
		// Each 64 KiB under the bound costs the wrapper four process starts, so a small bound keeps this
		// inside its deadlines on a host busy with other builds: a provider's attempts took 14.8 s of the
		// 20 s allowed at 1 MiB and a load of 165, and 5 s at this size.
		setFixtureEnv("COOP_CONSULT_STREAM_LIMIT", 128<<10)
		t.Cleanup(func() { setFixtureEnv("COOP_CONSULT_STREAM_LIMIT", 0) })
		for index, peer := range providers {
			lead := providers[(index+1)%len(providers)]
			peer, lead := peer, lead
			t.Run(peer, func(t *testing.T) {
				calls := []consultCallSpec{
					{Target: peer, Mode: "fresh", Prompt: "overflow question", ExitCode: 1},
					{Target: peer, Mode: "fresh", Prompt: "diagnostic overflow question", ExitCode: 1},
				}
				overflow := consultDirectStep(peer, "fresh", "overflow", "overflow question", "")
				steps := []consultStepSpec{
					overflow, overflow,
					consultDirectStep(peer, "fresh", "diagnostic-overflow", "diagnostic overflow question", ""),
				}
				result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
				replyOverflow := strings.Contains(result.Stderr, "reply exceeded") ||
					(peer == "codex" && strings.Contains(result.Stderr, "Codex output exceeded")) ||
					(peer == "claude" && strings.Contains(result.Stderr, "Claude output exceeded")) ||
					(peer == "antigravity" && strings.Contains(result.Stderr, "Antigravity output exceeded")) ||
					(peer == "grok" && strings.Contains(result.Stderr, "Grok output exceeded"))
				if result.Err != nil || result.ExitCode != 1 || len(result.Stdout) > 64<<10 ||
					!replyOverflow || !strings.Contains(result.Stderr, "diagnostics exceeded") {
					t.Fatalf("overflow for %s = exit %d err %v stdout-bytes %d\nstdout:\n%s\nstderr:\n%s", peer, result.ExitCode, result.Err, len(result.Stdout), result.Stdout, result.Stderr)
				}
				run := oneProcessEvent(t, trace, "runtime", "run")
				if run.Run == nil || processEnvironmentValue(run.Run.Environment, "COOP_CONSULT_TIMEOUT") != "10" {
					t.Fatalf("overflow runtime did not receive COOP_CONSULT_TIMEOUT=10: %#v", run.Run)
				}
				if strings.Contains(result.Stderr, strings.Repeat("d", 1024)) {
					t.Fatalf("diagnostic overflow leaked a partial provider stream for %s", peer)
				}
				if len(processEvents(trace, "peer", "ready")) != 0 || len(processEvents(trace, "timeout", "exit")) != len(steps) {
					t.Fatalf("overflow trace for %s did not own all provider attempts:\n%s", peer, readProcessFile(t, suite.layout.Trace))
				}
				assertConsultStateSecure(t, suite, peer, false)
				assertProcessesGone(t, trace)
			})
		}
	})
}

func TestProviderScriptedConsultPromptAndTranscriptBounds(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for index, peer := range providers {
		lead := providers[(index+1)%len(providers)]
		peer, lead := peer, lead
		t.Run(peer, func(t *testing.T) {
			calls := []consultCallSpec{
				{Target: peer, Mode: "fresh", PromptKind: "oversized-input", ExitCode: 2},
				{Target: peer, Mode: "fresh", Prompt: "first bounded turn", ExitCode: 0},
				{Target: peer, Mode: "continue", Prompt: "second bounded turn", ExitCode: 0},
			}
			steps := []consultStepSpec{
				consultDirectStep(peer, "fresh", "large-reply", "first bounded turn", ""),
				consultDirectStep(peer, "resume", "large-reply", "second bounded turn", ""),
			}
			result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
			if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "question exceeds 524288 bytes") ||
				!strings.Contains(result.Stderr, "continuity exceeded 524288 bytes") {
				t.Fatalf("prompt/transcript bounds for %s = exit %d err %v\nstdout-bytes: %d\nstderr:\n%s", peer, result.ExitCode, result.Err, len(result.Stdout), result.Stderr)
			}
			if got := len(processEvents(trace, "peer", "start")); got != 2 {
				t.Fatalf("oversized input dispatched a provider for %s: %d peer calls", peer, got)
			}
			assertConsultStateSecure(t, suite, peer, false)
		})
	}
}

// A prompt Linux refuses as one argument reaches each peer on stdin or in a file, fresh and resumed.
// The session checks each whole argv.
func TestProviderScriptedConsultLongPrompt(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for index, peer := range providers {
		lead, peer := providers[(index+1)%len(providers)], peer
		t.Run(peer, func(t *testing.T) {
			var calls []consultCallSpec
			var steps []consultStepSpec
			for _, turn := range []struct{ mode, delivery string }{{"fresh", "fresh"}, {"continue", "resume"}} {
				calls = append(calls, consultCallSpec{Target: peer, Mode: turn.mode, PromptKind: "long-input"})
				step := consultDirectStep(peer, turn.delivery, "usable", "", "long answer")
				step.PromptKind = "long-input"
				steps = append(steps, step)
			}
			result, trace := suite.session(t, []string{lead, "--peer", peer}, consultProcessScenario(lead, providers, calls, steps))
			if result.Err != nil || result.ExitCode != 0 {
				t.Fatalf("long prompt for %s = exit %d err %v\nstderr:\n%s", peer, result.ExitCode, result.Err, result.Stderr)
			}
			assertConsultDeliverySequence(t, trace, []string{"fresh", "resume"})
			assertConsultStateSecure(t, suite, peer, true)
			assertProcessTraceGone(t, trace)
		})
	}
}

// consultLongTraceArgv is consultTraceArgv with the prompt outside the argv.
func consultLongTraceArgv(provider, delivery, model, effort, sessionHash string) []string {
	argv := consultTraceArgv(provider, delivery, model, effort, "", sessionHash)
	argv = argv[:len(argv)-2] // the prompt and the flag before it
	switch provider {
	case "claude":
		return argv
	case "codex":
		return append(argv, "--", processTraceValue("-"))
	case "antigravity":
		format := argv[len(argv)-2:]
		return append(append(slices.Clone(argv[:len(argv)-2]), "--input-format", processTraceValue("stream-json")), format...)
	case "grok":
		return append(argv, "--prompt-file", "<prompt-file>")
	default:
		panic("missing long consult argv contract for " + provider)
	}
}

func TestProviderScriptedConsultConstructedPromptBound(t *testing.T) {
	suite := newDirectProcessSuite(t)
	lead, peer, presetName := "claude", "codex", "constructed-bound"
	dir := filepath.Join(suite.layout.Repo, ".agent", "presets", presetName)
	if err := os.MkdirAll(filepath.Join(dir, "roles"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: "+lead+"}\nroles:\n  advisor:\n    mode: consult\n    agent: "+peer+"\n    prompt: roles/advisor.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "roles", "advisor.md"), []byte(strings.Repeat("p", 500<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	question := strings.Repeat("q", 20<<10)
	scenario := consultProcessScenario(lead, suite.providers,
		[]consultCallSpec{{Target: "advisor", Mode: "fresh", Prompt: question, ExitCode: 2}}, nil)
	result, trace := suite.session(t, []string{presetName}, scenario)
	if result.ExitCode != 2 || !strings.Contains(result.Stderr, "constructed prompt exceeds 524288 bytes") {
		t.Fatalf("constructed prompt bound = exit %d err %v\n%s", result.ExitCode, result.Err, result.Stderr)
	}
	if got := len(processEvents(trace, "peer", "start")); got != 0 {
		t.Fatalf("constructed prompt overflow dispatched %d providers", got)
	}
}

func TestProviderScriptedConsultLoopTelemetry(t *testing.T) {
	suite := newDirectProcessSuite(t)
	lead := providerPairLead(suite.providers, "codex", "antigravity")
	presetName := "consult-telemetry"
	persona := suite.writeConsultPairPreset(t, presetName, lead, "codex", "antigravity")
	loopConfig := filepath.Join(suite.layout.Repo, ".agent", "loop.yaml")
	if err := os.WriteFile(loopConfig, []byte("work:\n  command: [fixture-consult]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexTarget := providerPairTarget("codex")
	antigravityTarget := providerPairTarget("antigravity")

	cases := []struct {
		name       string
		calls      []consultCallSpec
		steps      []consultStepSpec
		wantUsage  bool
		wantHealth []loop.PeerRecord
	}{
		{
			name: "valid codex usage",
			calls: []consultCallSpec{
				{Target: "advisor", Mode: "fresh", Prompt: "usage question", ExitCode: 0},
			},
			steps: []consultStepSpec{
				consultPairStep(codexTarget, "fresh", "usable", consultPersonaPrompt(persona, "usage question"), "usage reply"),
			},
			wantUsage: true,
			wantHealth: []loop.PeerRecord{{
				Role: "advisor", Provider: "codex", Model: codexTarget.Model,
				Outcome: "success", Attempts: 1,
			}},
		},
		{
			name: "codex without usage event",
			calls: []consultCallSpec{
				{Target: "advisor", Mode: "fresh", Prompt: "no usage question", ExitCode: 0},
			},
			steps: []consultStepSpec{
				{
					Provider: "codex", Delivery: "fresh", Result: "usable",
					Prompt: consultPersonaPrompt(persona, "no usage question"), Reply: "no usage reply",
					Model: codexTarget.Model, Effort: codexTarget.Effort,
				},
			},
			wantHealth: []loop.PeerRecord{{
				Role: "advisor", Provider: "codex", Model: codexTarget.Model,
				Outcome: "success", Attempts: 1,
			}},
		},
		{
			name: "failed codex and provider without usage metadata",
			calls: []consultCallSpec{
				{Target: "advisor", Mode: "fresh", Prompt: "failed usage question", ExitCode: 23},
				{Target: "antigravity", Mode: "fresh", Prompt: "plain usage question", ExitCode: 0},
			},
			steps: func() []consultStepSpec {
				prompt := consultPersonaPrompt(persona, "failed usage question")
				codexFailure := consultPairStep(codexTarget, "fresh", "ordinary", prompt, "")
				antigravityFailure := consultPairStep(antigravityTarget, "fresh", "ordinary", prompt, "")
				return []consultStepSpec{
					codexFailure, codexFailure,
					antigravityFailure, antigravityFailure,
					consultDirectStep("antigravity", "fresh", "usable", "plain usage question", "plain reply"),
				}
			}(),
			wantHealth: []loop.PeerRecord{
				{Role: "advisor", Provider: "codex", Model: codexTarget.Model, Outcome: "failed", Attempts: 2},
				{Role: "advisor", Provider: "antigravity", Model: antigravityTarget.Model, Outcome: "failed", Attempts: 2},
				{Role: "antigravity", Provider: "antigravity", Model: directProviderContracts["antigravity"].models[0], Outcome: "success", Attempts: 1},
			},
		},
	}

	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := fmt.Sprintf("2026-07-15-consult-telemetry-%d", index)
			prepareConsultLoopTask(t, suite.layout.Repo, taskID)
			defer cleanupConsultLoopCase(suite.layout.Repo, taskID)
			baseline, err := liveprovider.SnapshotRepository(suite.layout)
			if err != nil {
				t.Fatal(err)
			}
			scenario := consultProcessScenario(lead, suite.providers, tc.calls, tc.steps)
			scenario.Consult.BlockTask = taskID
			result, trace := suite.run(t, []string{"loop", presetName, "--max-tasks", "1", "--no-preflight"}, scenario)
			if result.Err != nil || result.ExitCode != 0 {
				t.Fatalf("telemetry loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
			}
			run := oneProcessEvent(t, trace, "runtime", "run")
			runID := processEnvironmentValue(run.Run.Environment, "COOP_RUN_ID")
			if !lowerHexRunID(runID) {
				t.Fatalf("loop COOP_RUN_ID = %q, want 16 lowercase hex characters", runID)
			}
			blocked := filepath.Join(suite.layout.Repo, ".agent", "tasks", "50_blocked", taskID)
			if info, err := os.Lstat(blocked); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				t.Fatalf("fixture did not settle exactly the claimed task: %v", err)
			}
			peerPath := filepath.Join(suite.layout.Repo, ".agent", "runs", runID+".peers.jsonl")
			rows := loop.ReadPeerRecords(suite.layout.Repo, runID)
			info, err := os.Lstat(peerPath)
			if err != nil {
				t.Fatal(err)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !ok || stat.Nlink != 1 {
				t.Fatalf("peer telemetry target = mode %s stat %#v", info.Mode(), stat)
			}
			var usage, health []loop.PeerRecord
			for _, row := range rows {
				if row.Kind == "role_health" {
					health = append(health, row)
				} else {
					usage = append(usage, row)
				}
			}
			if tc.wantUsage {
				if len(usage) != 1 || usage[0].Role != "advisor" ||
					usage[0].Provider != "codex" || usage[0].Model != codexTarget.Model ||
					usage[0].In != 7 || usage[0].Out != 3 || usage[0].ReportedOutTok == nil || *usage[0].ReportedOutTok != 3 {
					t.Fatalf("peer usage rows = %#v", usage)
				}
			} else if len(usage) != 0 {
				t.Fatalf("no-usage case wrote usage telemetry: %#v", usage)
			}
			if len(health) != len(tc.wantHealth) {
				t.Fatalf("peer role-health rows = %#v, want %d rows", health, len(tc.wantHealth))
			}
			for i, want := range tc.wantHealth {
				got := health[i]
				if got.Kind != "role_health" || got.Role != want.Role ||
					got.Provider != want.Provider || got.Model != want.Model || got.Outcome != want.Outcome ||
					got.Attempts != want.Attempts || got.Target == "" {
					t.Errorf("peer role-health row %d = %#v, want core fields %#v", i, got, want)
				}
			}
			data, err := os.ReadFile(peerPath)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) != len(rows) {
				t.Fatalf("peer telemetry has %d JSONL lines for %d decoded rows", len(lines), len(rows))
			}
			// The wrapper's shell finds a run's rows by this key in the file; PeerRecord does not carry it.
			for _, line := range lines {
				var decoded struct {
					Kind string `json:"kind"`
					Run  string `json:"run"`
					Mode string `json:"mode"`
				}
				if err := json.Unmarshal([]byte(line), &decoded); err != nil {
					t.Fatalf("peer telemetry is not valid JSON: %v", err)
				}
				if decoded.Run != runID {
					t.Errorf("peer telemetry row names run %q, want %q: %s", decoded.Run, runID, line)
				}
				if decoded.Kind == "role_health" && decoded.Mode != "consult" {
					t.Errorf("peer role-health row mode = %q, want consult: %s", decoded.Mode, line)
				}
			}
			restoreConsultLoopTask(t, suite.layout.Repo, taskID)
			if err := os.RemoveAll(filepath.Join(suite.layout.Repo, ".agent", "runs")); err != nil {
				t.Fatal(err)
			}
			after, err := liveprovider.VerifyRepository(suite.layout, baseline)
			if err != nil || !baseline.Equal(after) {
				t.Fatalf("telemetry loop changed repository outside its validated ignored row: equal=%v err=%v", baseline.Equal(after), err)
			}
			if err := os.RemoveAll(filepath.Join(suite.layout.Repo, ".agent", "tasks", "00_todo", taskID)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProviderScriptedConsultScopeFailures(t *testing.T) {
	suite := newDirectProcessSuite(t)

	t.Run("unauthenticated ad hoc peer fails before runtime", func(t *testing.T) {
		disableProcessCredential(t, suite, "antigravity")
		result, trace := suite.session(t, []string{"claude", "--peer", "antigravity"}, processScenario("claude", nil, 0, ""))
		// A missing login is a failed job, not rejected input: exit 1.
		if result.Err != nil || result.ExitCode != 1 || len(trace) != 0 ||
			!strings.Contains(result.Stderr, "Antigravity needs a usable account") {
			t.Fatalf("unauthenticated peer rejection = exit %d err %v trace %d\nstderr:\n%s", result.ExitCode, result.Err, len(trace), result.Stderr)
		}
	})

	t.Run("malformed role ladder fails before runtime", func(t *testing.T) {
		name := "invalid-consult-ladder"
		dir := filepath.Join(suite.layout.Repo, ".agent", "presets", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "lead: {agent: claude}\nroles:\n  advisor:\n    mode: consult\n    agent: [codex, not-a-provider]\n"
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		result, trace := suite.session(t, []string{name}, processScenario("claude", nil, 0, ""))
		// A preset that exists but does not load is a run that cannot start, not rejected input: exit 1.
		if result.Err != nil || result.ExitCode != 1 || len(trace) != 0 ||
			!strings.Contains(result.Stderr, `is not a valid target`) {
			t.Fatalf("invalid role ladder rejection = exit %d err %v trace %d\nstderr:\n%s", result.ExitCode, result.Err, len(trace), result.Stderr)
		}
	})

	t.Run("unlisted direct peer fails before provider dispatch", func(t *testing.T) {
		baseline, err := liveprovider.SnapshotRepository(suite.layout)
		if err != nil {
			t.Fatal(err)
		}
		scenario := consultProcessScenario("claude", suite.providers,
			[]consultCallSpec{{Target: "antigravity", Mode: "fresh", Prompt: "out of scope", ExitCode: 2}}, nil)
		result, trace := suite.session(t, []string{"claude", "--peer", "codex"}, scenario)
		if result.Err != nil || result.ExitCode != 2 || !strings.Contains(result.Stderr, "not in this run's credential scope") {
			t.Fatalf("unlisted peer rejection = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if got := len(processEvents(trace, "peer", "start")); got != 0 {
			t.Fatalf("unlisted peer started %d provider processes", got)
		}
		after, err := liveprovider.VerifyRepository(suite.layout, baseline)
		if err != nil || !baseline.Equal(after) {
			t.Fatalf("unlisted peer rejection changed repository: equal=%v err=%v", baseline.Equal(after), err)
		}
	})

	t.Run("unmounted fallback is skipped before available dispatch", func(t *testing.T) {
		disableProcessCredential(t, suite, "antigravity")
		name := "missing-fallback"
		persona := suite.writeConsultPairPreset(t, name, "claude", "codex", "antigravity")
		target := providerPairTarget("codex")
		question := "available rung question"
		scenario := consultProcessScenario("claude", suite.providers,
			[]consultCallSpec{{Target: "advisor", Mode: "fresh", Prompt: question, ExitCode: 0}},
			[]consultStepSpec{consultPairStep(target, "fresh", "usable", consultPersonaPrompt(persona, question), "available rung reply")})
		result, trace := suite.session(t, []string{name}, scenario)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "skipping antigravity") {
			t.Fatalf("missing fallback handling = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		starts := processEvents(trace, "peer", "start")
		if len(starts) != 1 || starts[0].Consult == nil || starts[0].Consult.Provider != "codex" {
			t.Fatalf("missing fallback peer starts = %#v", starts)
		}
		run := oneProcessEvent(t, trace, "runtime", "run")
		missingSource := processNativeHome(t, suite.layout, "antigravity", "personal", suite.layout.Repo)
		for _, mount := range run.Run.Mounts {
			if mount.Source == missingSource {
				t.Fatalf("unauthenticated fallback credential was mounted: %#v", mount)
			}
		}
	})

	t.Run("all unmounted role targets fail before provider dispatch", func(t *testing.T) {
		disableProcessCredential(t, suite, "antigravity")
		name := "all-targets-missing"
		writeSingleConsultPreset(t, suite.layout.Repo, name, "claude", "antigravity")
		scenario := consultProcessScenario("claude", suite.providers,
			[]consultCallSpec{{Target: "advisor", Mode: "fresh", Prompt: "no mounted target", ExitCode: 2}}, nil)
		result, trace := suite.session(t, []string{name}, scenario)
		if result.Err != nil || result.ExitCode != 2 || !strings.Contains(result.Stderr, "no target with mounted credentials") {
			t.Fatalf("all-unmounted role rejection = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if got := len(processEvents(trace, "peer", "start")); got != 0 {
			t.Fatalf("all-unmounted role started %d provider processes", got)
		}
	})
}

func disableProcessCredential(t *testing.T, suite *directProcessSuite, provider string) {
	t.Helper()
	ag, ok := agents.Get(provider)
	if !ok {
		t.Fatalf("provider %q is not registered", provider)
	}
	envPath := filepath.Join(suite.layout.Config, "env")
	envBody, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	drop := map[string]bool{}
	for _, key := range ag.CredentialEnvKeys() {
		drop[key] = true
	}
	var filtered []string
	for _, line := range strings.Split(string(envBody), "\n") {
		key, _, _ := strings.Cut(line, "=")
		if !drop[key] {
			filtered = append(filtered, line)
		}
	}
	cfg := &config.Config{ConfigDir: suite.layout.Config}
	if err := os.WriteFile(envPath, []byte(strings.Join(filtered, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := box.RemoveNativeAccount(t.Context(), cfg, provider, "personal"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		seedNativeFixture(t, cfg, provider, "personal")
		if err := os.WriteFile(envPath, envBody, 0o600); err != nil {
			t.Error(err)
		}
	})
}

func writeSingleConsultPreset(t *testing.T, repo, name, lead, peer string) {
	t.Helper()
	dir := filepath.Join(repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("lead: {agent: %s}\nroles:\n  advisor:\n    mode: consult\n    agent: %s\n", lead, peer)
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func prepareConsultLoopTask(t *testing.T, repo, id string) {
	t.Helper()
	root := filepath.Join(repo, ".agent", "tasks")
	for _, state := range []string{"00_todo", "10_in_progress", "50_blocked", "99_done"} {
		if err := os.MkdirAll(filepath.Join(root, state), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tasks.EnsureQueueIdentity(root); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(root, "00_todo", id)
	if err := os.Mkdir(task, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "task.md"), []byte("# Deterministic consult telemetry fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	item, ok, err := tasks.CurrentTask(root, id)
	if err != nil || !ok {
		t.Fatalf("consult task: %v %v", ok, err)
	}
	if _, err := tasks.EnsureTaskInstance(root, item); err != nil {
		t.Fatal(err)
	}
}

func restoreConsultLoopTask(t *testing.T, repo, id string) {
	t.Helper()
	root := filepath.Join(repo, ".agent", "tasks")
	blocked := filepath.Join(root, "50_blocked", id)
	// The loop records its claim. The fixture blocks by rename, so nothing
	// else may have been added to the log before comparing the whole tree.
	path := filepath.Join(blocked, "log.md")
	log := readProcessFile(t, path)
	stamp, ok := strings.CutPrefix(log, "\n- Task entered in_progress from todo at ")
	stamp, ended := strings.CutSuffix(stamp, "\n")
	if _, err := time.Parse(time.RFC3339Nano, stamp); !ok || !ended || err != nil {
		t.Fatalf("expected only the loop's claim, got %q", log)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(blocked, "decision.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(blocked, filepath.Join(root, "00_todo", id)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "00_todo", id, "tmp")); err != nil {
		t.Fatal(err)
	}
}

func cleanupConsultLoopCase(repo, id string) {
	root := filepath.Join(repo, ".agent", "tasks")
	todo := filepath.Join(root, "00_todo", id)
	for _, state := range []string{"10_in_progress", "50_blocked", "99_done"} {
		path := filepath.Join(root, state, id)
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		_ = os.Remove(filepath.Join(path, "decision.md"))
		_ = os.RemoveAll(filepath.Join(path, "tmp"))
		if _, err := os.Lstat(todo); os.IsNotExist(err) {
			_ = os.Rename(path, todo)
		}
	}
	_ = os.RemoveAll(filepath.Join(repo, ".agent", "runs"))
	_ = os.RemoveAll(todo)
}

func processEnvironmentValue(environment []processEnv, key string) string {
	for _, entry := range environment {
		if entry.Name == key {
			return entry.Value
		}
	}
	return ""
}

func lowerHexRunID(value string) bool {
	if len(value) != 16 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func providerPairLead(providers []string, first, second string) string {
	for _, provider := range providers {
		if provider != first && provider != second {
			return provider
		}
	}
	panic("provider pair has no distinct lead")
}

type consultTurn struct {
	question string
	reply    string
}

type consultCallSpec struct {
	Target     string `json:"target"`
	Mode       string `json:"mode"`
	Prompt     string `json:"prompt,omitempty"`
	PromptKind string `json:"prompt_kind,omitempty"`
	ExitCode   int    `json:"exit_code"`
	DropID     bool   `json:"drop_id,omitempty"`
}

type consultStepSpec struct {
	Provider    string `json:"provider"`
	Delivery    string `json:"delivery"`
	Result      string `json:"result"`
	Prompt      string `json:"prompt"`
	PromptKind  string `json:"prompt_kind,omitempty"`
	Reply       string `json:"reply,omitempty"`
	Diagnostics string `json:"diagnostics,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	ExitCode    int    `json:"exit_code,omitempty"`
	UsageIn     int    `json:"usage_in,omitempty"`
	UsageOut    int    `json:"usage_out,omitempty"`
}

type consultProcessPlan struct {
	Calls     []consultCallSpec `json:"calls"`
	Steps     []consultStepSpec `json:"steps"`
	BlockTask string            `json:"block_task,omitempty"`
}

type consultProcessSpec struct {
	Version       int                `json:"version"`
	Provider      string             `json:"provider"`
	ProviderHomes []string           `json:"provider_homes"`
	Consult       consultProcessPlan `json:"consult"`
}

func consultRecoveryPrompt(turns []consultTurn, current string) string {
	var transcript strings.Builder
	for index, turn := range turns {
		if index > 0 {
			transcript.WriteString("\n\n---\n\n")
		}
		fmt.Fprintf(&transcript, "Question:\n%s\n\nReply:\n%s\n", turn.question, turn.reply)
	}
	return "Continue this consult from the saved transcript:\n\n" + transcript.String() + "\n\nCurrent follow-up:\n" + current
}

func consultDirectStep(provider, delivery, result, prompt, reply string) consultStepSpec {
	step := consultStepSpec{
		Provider: provider, Delivery: delivery, Result: result, Prompt: prompt,
		Model: directProviderContracts[provider].models[0], Effort: directDefaultEffort(directProviderContracts[provider]),
	}
	step.Reply = reply
	if provider == "codex" && result == "usable" {
		step.UsageIn, step.UsageOut = 5, 2
	}
	return step
}

func consultDirectDiagnosticStep(provider, result, prompt, diagnostics string) consultStepSpec {
	step := consultDirectStep(provider, "fresh", result, prompt, "")
	step.Diagnostics = diagnostics
	return step
}

func assertConsultDeliverySequence(t *testing.T, trace []*processTrace, want []string) {
	t.Helper()
	starts := processEvents(trace, "peer", "start")
	if len(starts) != len(want) {
		t.Fatalf("peer deliveries = %d events, want %d", len(starts), len(want))
	}
	for index, delivery := range want {
		if starts[index].Consult == nil || starts[index].Consult.Delivery != delivery {
			t.Errorf("peer delivery %d = %#v, want %q", index, starts[index].Consult, delivery)
		}
	}
}

func assertConsultSessionSequence(t *testing.T, trace []*processTrace) {
	t.Helper()
	starts := processEvents(trace, "peer", "start")
	if len(starts) != 3 || starts[0].Consult == nil || starts[1].Consult == nil || starts[2].Consult == nil {
		t.Fatalf("session sequence is incomplete: %#v", starts)
	}
	first, resumed, recovered := starts[0].Consult.SessionHash, starts[1].Consult.SessionHash, starts[2].Consult.SessionHash
	if first == "" || resumed != first || recovered == "" || recovered == first {
		t.Errorf("session hashes = fresh %q resume %q recovered %q", first, resumed, recovered)
	}
}

func assertConsultStateSecure(t *testing.T, suite *directProcessSuite, target string, present bool) {
	t.Helper()
	key := strings.ToUpper(strings.ReplaceAll(target, "-", "_"))
	dir := filepath.Join(suite.layout.Tmp, "coop-consult-state")
	path := filepath.Join(dir, key+".state")
	info, err := os.Lstat(path)
	if !present {
		if !os.IsNotExist(err) {
			t.Errorf("terminal consult retained continuation state: %v", err)
		}
	} else if err != nil {
		t.Errorf("successful consult is missing continuation state: %v", err)
	} else if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("consult continuation state mode = %s", info.Mode())
	} else if data, readErr := os.ReadFile(path); readErr != nil || !bytes.HasPrefix(data, []byte("COOP-CONSULT-STATE 1\n")) {
		t.Errorf("consult continuation record is invalid: %v", readErr)
	}
	lockPath := filepath.Join(dir, key+".lock")
	if lockInfo, lockErr := os.Lstat(lockPath); lockErr == nil {
		stat, ok := lockInfo.Sys().(*syscall.Stat_t)
		if !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != 0o600 || !ok || stat.Nlink != 1 {
			t.Errorf("consult flock inode is unsafe: mode=%s stat=%#v", lockInfo.Mode(), stat)
		} else if lock, err := os.OpenFile(lockPath, os.O_RDWR, 0); err != nil {
			t.Errorf("open released consult lock: %v", err)
		} else {
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Errorf("consult kernel lock survived wrapper exit: %v", err)
			} else if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
				t.Errorf("release verification lock: %v", err)
			}
			_ = lock.Close()
		}
	} else if !os.IsNotExist(lockErr) {
		t.Errorf("inspect consult lock: %v", lockErr)
	}
	if _, err := os.Lstat(lockPath + ".d"); !os.IsNotExist(err) {
		t.Errorf("consult fallback lock survived wrapper exit: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(suite.layout.Tmp, "coop-consult-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range matches {
		if filepath.Base(match) != "coop-consult-state" {
			t.Errorf("consult attempt state survived wrapper exit: %s", match)
		}
	}
}

func providerPairTarget(provider string) agents.Target {
	model, effort := directLabelTarget(provider, "fixture-"+provider+"-model")
	raw := provider + ":" + model
	if effort != "" {
		raw += "/" + effort
	}
	target, err := agents.ParseTarget(raw)
	if err != nil {
		panic(err)
	}
	return target
}

func (s *directProcessSuite) writeConsultPairPreset(t *testing.T, name, lead, first, second string) string {
	t.Helper()
	dir := filepath.Join(s.layout.Repo, ".agent", "presets", name)
	roles := filepath.Join(dir, "roles")
	if err := os.MkdirAll(roles, 0o700); err != nil {
		t.Fatal(err)
	}
	firstTarget, secondTarget := providerPairTarget(first), providerPairTarget(second)
	body := fmt.Sprintf("lead: {agent: %s}\nroles:\n  advisor:\n    mode: consult\n    agent: [%s, %s]\n    prompt: roles/advisor.md\n", lead, firstTarget.String(), secondTarget.String())
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	persona := "You are the deterministic read-only advisor for the provider-pair matrix."
	if err := os.WriteFile(filepath.Join(roles, "advisor.md"), []byte(persona+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := preset.Load(s.layout.Repo, "", name)
	if err != nil {
		t.Fatal(err)
	}
	for i := range loaded.Roles {
		if loaded.Roles[i].Name == "advisor" {
			return preset.ConsultBody(&loaded.Roles[i])
		}
	}
	t.Fatal("fixture preset has no advisor role")
	return ""
}

func consultPersonaPrompt(persona, question string) string {
	return persona + "\n\n---\n\nYour question:\n\n" + question
}

func consultPairStep(target agents.Target, delivery, result, prompt, reply string) consultStepSpec {
	step := consultStepSpec{
		Provider: target.Provider, Delivery: delivery, Result: result, Prompt: prompt,
		Model: target.Model, Effort: target.Effort,
	}
	step.Reply = reply
	if target.Provider == "codex" && result == "usable" {
		step.UsageIn, step.UsageOut = 7, 3
	}
	return step
}

func processEvents(trace []*processTrace, source, event string) []*processTrace {
	var matches []*processTrace
	for _, record := range trace {
		if record.Source == source && record.Event == event {
			matches = append(matches, record)
		}
	}
	return matches
}

func assertConsultRoleWiring(t *testing.T, run *processRun, lead string, first, second agents.Target) {
	t.Helper()
	if run == nil {
		t.Fatal("runtime run trace is absent")
	}
	values := map[string]processEnv{}
	for _, item := range run.Environment {
		values[item.Name] = item
	}
	wantTargets := first.String() + " " + second.String()
	if values["COOP_PRIMARY"].Value != lead || values["COOP_CONSULT_ADVISOR_TARGETS"].Value != wantTargets {
		t.Fatalf("role scope/targets = primary %#v targets %#v, want %s / %s", values["COOP_PRIMARY"], values["COOP_CONSULT_ADVISOR_TARGETS"], lead, wantTargets)
	}
	peers := strings.Fields(values["COOP_PEERS"].Value)
	if !slices.Contains(peers, first.Provider) || !slices.Contains(peers, second.Provider) {
		t.Fatalf("role credential scope %q does not contain %s and %s", peers, first.Provider, second.Provider)
	}
	wrapper, persona := 0, 0
	for _, mount := range run.Mounts {
		if mount.Target == "<container>"+consult.ConsultWrapperPath && mount.ReadOnly {
			wrapper++
		}
		if mount.Target == "<container>/home/node/.coop/consult/advisor.md" && mount.ReadOnly && recordedGeneratedMountPath(mount.Source) && strings.HasPrefix(filepath.Base(mount.Source), "coop-mcp-") {
			persona++
		}
	}
	if wrapper != 1 || persona != 1 {
		t.Fatalf("role mounts = wrapper %d persona %d: %#v", wrapper, persona, run.Mounts)
	}
}

func consultProcessScenario(lead string, homes []string, calls []consultCallSpec, steps []consultStepSpec) *consultProcessSpec {
	return &consultProcessSpec{
		Version: 2, Provider: lead, ProviderHomes: homes,
		Consult: consultProcessPlan{Calls: calls, Steps: steps},
	}
}

func consultUsage(provider string, value int) int {
	if provider == "codex" {
		return value
	}
	return 0
}

func assertConsultMounts(t *testing.T, suite *directProcessSuite, run *processTrace, lead, peer string) {
	t.Helper()
	if run.Run == nil {
		t.Fatal("runtime run trace has no run")
	}
	localSessionCheckout(t, suite.layout, run.Run)
	wrapper, repo := 0, 0
	credentials := map[string]bool{}
	for _, m := range run.Run.Mounts {
		switch {
		case m.Target == "<container>"+consult.ConsultWrapperPath:
			wrapper++
			if !m.ReadOnly || !recordedGeneratedMountPath(m.Source) || !strings.HasPrefix(filepath.Base(m.Source), "coop-mcp-") {
				t.Errorf("unsafe consult wrapper mount: %#v", m)
			}
		case m.Source == run.Run.HostWorkdir && m.Target == run.Run.Workdir:
			repo++
			if m.ReadOnly {
				t.Errorf("deterministic consult repo must be writable: %#v", m)
			}
		default:
			for _, provider := range []string{lead, peer} {
				wantSource := processNativeHome(t, suite.layout, provider, "personal", suite.layout.Repo)
				if m.Source == wantSource && m.Target == processProfileTarget(provider) && !m.ReadOnly {
					credentials[provider] = true
				}
			}
		}
	}
	if wrapper != 1 || repo != 1 || !credentials[lead] || !credentials[peer] {
		t.Fatalf("consult mounts = wrapper %d repo %d credentials %#v\nall: %#v", wrapper, repo, credentials, run.Run.Mounts)
	}
	for _, provider := range suite.providers {
		if provider != lead && provider != peer {
			unexpected := processNativeHome(t, suite.layout, provider, "personal", suite.layout.Repo)
			for _, m := range run.Run.Mounts {
				if m.Source == unexpected {
					t.Errorf("out-of-scope credential mounted for %s: %#v", provider, m)
				}
			}
		}
	}
}

func assertConsultEnvironment(t *testing.T, environment []processEnv, lead, peer, model, effort string) {
	t.Helper()
	values := map[string]processEnv{}
	for _, item := range environment {
		values[item.Name] = item
	}
	if values["COOP_PRIMARY"].Value != lead || values["COOP_PEERS"].Value != peer || values["COOP_CONSULT_TIMEOUT"].Value != fmt.Sprint(scriptedConsultTimeout) {
		t.Fatalf("consult scope environment = primary %#v peers %#v timeout %#v", values["COOP_PRIMARY"], values["COOP_PEERS"], values["COOP_CONSULT_TIMEOUT"])
	}
	key := strings.ToUpper(strings.ReplaceAll(peer, "-", "_"))
	if values["COOP_PEER_MODEL_"+key].Value != model || values["COOP_PEER_EFFORT_"+key].Value != effort {
		t.Fatalf("consult target environment = model %#v effort %#v", values["COOP_PEER_MODEL_"+key], values["COOP_PEER_EFFORT_"+key])
	}
}

func assertConsultAttemptArgv(t *testing.T, trace []*processTrace, steps []consultStepSpec) {
	t.Helper()
	for _, event := range processEvents(trace, "peer", "start") {
		if event.Consult == nil || event.Consult.Step < 0 || event.Consult.Step >= len(steps) {
			t.Fatalf("consult start lacks a planned attempt: %+v", event)
		}
		want := steps[event.Consult.Step]
		argv := consultTraceArgv(want.Provider, want.Delivery, want.Model, want.Effort, want.Prompt, event.Consult.SessionHash)
		if want.PromptKind == "long-input" {
			argv = consultLongTraceArgv(want.Provider, want.Delivery, want.Model, want.Effort, event.Consult.SessionHash)
		}
		if !reflect.DeepEqual(event.Argv, argv) {
			t.Fatalf("%s %s argv = %q, want %q", want.Provider, want.Delivery, event.Argv, argv)
		}
	}
}

func consultFreshTraceArgv(provider, model, effort, prompt, sessionHash string) []string {
	return consultTraceArgv(provider, "fresh", model, effort, prompt, sessionHash)
}

func consultTraceArgv(provider, delivery, model, effort, prompt, sessionHash string) []string {
	value := processTraceValue
	sessionFlag := "--session-id"
	if delivery == "resume" {
		sessionFlag = "--resume"
		switch provider {
		case "codex":
			return []string{"codex", value("exec"), value("resume"), "--enable", value("use_legacy_landlock"), sessionHash, "-c", value("sandbox_mode=read-only"), "--model", value(model), "-c", value("model_reasoning_effort=" + effort), "--json", "--", value(prompt)}
		case "antigravity":
			return []string{"agy", "--mode", value("plan"), "--conversation", sessionHash, "--model", value(model), "--effort", value(effort), "--output-format", value("stream-json"), "-p", value(prompt)}
		}
	}
	switch provider {
	case "claude":
		return []string{"claude", "-p", "--permission-mode", value("plan"), sessionFlag, sessionHash, "--output-format", value("json"), "--model", value(model), "--effort", value(effort), "--", value(prompt)}
	case "codex":
		return []string{"codex", value("exec"), "--enable", value("use_legacy_landlock"), "-s", value("read-only"), "--model", value(model), "-c", value("model_reasoning_effort=" + effort), "--json", "--", value(prompt)}
	case "antigravity":
		// agy names the conversation itself, so a fresh call carries none.
		return []string{"agy", "--mode", value("plan"), "--model", value(model), "--effort", value(effort), "--output-format", value("stream-json"), "-p", value(prompt)}
	case "grok":
		return []string{"grok", "--tools", value("read_file,grep,list_dir"), sessionFlag, sessionHash, "--output-format", value("streaming-json"), "--model", value(model), "--reasoning-effort", value(effort), "-p", value(prompt)}
	default:
		panic("missing consult argv contract for " + provider)
	}
}

func processTraceValue(value string) string {
	digest := sha256.Sum256([]byte(value))
	return fmt.Sprintf("<sha256:%x>", digest[:8])
}

func TestProviderScriptedConsultRegistryCompleteness(t *testing.T) {
	providers := agents.Names()
	for _, provider := range providers {
		if _, ok := directProviderContracts[provider]; !ok {
			t.Errorf("registered provider %q has no consult model/effort contract", provider)
		}
	}
	if len(providers) != len(directProviderContracts) {
		t.Fatalf("consult contracts = %v, providers = %v", sortedKeys(directProviderContracts), providers)
	}
	if _, err := os.Stat(filepath.Join("testdata", "providerfixture")); err != nil {
		t.Fatalf("strict provider fixture is missing: %v", err)
	}
}
