//go:build providere2e

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

// A pending final review whose stored signoff.prompt does not fit a box by itself cannot run, and a
// shorter signoff.prompt in .agent/loop.yaml does not change the stored one. The failure names
// --reread-prompts. Without a terminal the option is refused; in a terminal the review runs
// on the prompt in .agent/loop.yaml, in parts here, and settles.
func TestProviderScriptedLoopRereadPromptsRunsAPendingReviewWhosePromptsDoNotFit(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	last := ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 125<<10, "", 0, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
		}},
	})
	tooLong := func(result string) {
		t.Helper()
		if !strings.Contains(result, "The final review prompt is too long") || !strings.Contains(result, "The review instructions alone are ") ||
			!strings.Contains(result, " "+rereadPromptsOption+"\n") {
			t.Fatalf("too-long failure does not name %s:\n%s", rereadPromptsOption, result)
		}
		if logs := takeReviewPartLogs(t, suite); len(logs) != 0 {
			t.Fatalf("a reviewer ran on a prompt that does not fit: %+v", logs)
		}
		if records := pendingReviewRecordFiles(t, suite); len(records) != len(ids) {
			t.Fatalf("pending review records = %d, want all %d kept", len(records), len(ids))
		}
	}

	failed := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	if failed.Err != nil || failed.ExitCode != 1 {
		t.Fatalf("review on a prompt too long = exit %d err %v\nstdout:\n%s\nstderr:\n%s", failed.ExitCode, failed.Err, failed.Stdout, failed.Stderr)
	}
	tooLong(failed.Stdout + failed.Stderr)

	// A shorter signoff.prompt in .agent/loop.yaml: the pending review keeps the stored one.
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, reviewPartsSignoffPad, "", 0, 3)
	again := runReviewParts(t, suite, loopReviewCommand(suite, work))
	if again.Err != nil || again.ExitCode != 1 {
		t.Fatalf("resumed review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", again.ExitCode, again.Err, again.Stdout, again.Stderr)
	}
	tooLong(again.Stdout + again.Stderr)

	reread := loopReviewCommand(suite, work)
	reread.Args = append(reread.Args, rereadPromptsOption)
	refused := runReviewParts(t, suite, reread)
	if refused.Err != nil || refused.ExitCode != 2 || !strings.Contains(refused.Stdout+refused.Stderr, "needs a person at a terminal") {
		t.Fatalf("%s without a terminal = exit %d err %v\nstdout:\n%s\nstderr:\n%s", rereadPromptsOption, refused.ExitCode, refused.Err, refused.Stdout, refused.Stderr)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != len(ids) {
		t.Fatalf("pending review records after the refusal = %d, want all %d kept", len(records), len(ids))
	}

	result := runReviewParts(t, suite, terminalLoopCommand(t, reread))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "All tasks passed final review") ||
		!strings.Contains(output, "The final review uses signoff.prompt from .agent/loop.yaml") {
		t.Fatalf("review with %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", rereadPromptsOption, result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	reviewStageParts(t, takeReviewPartLogs(t, suite), "signoff", ids, 2)
	if models := reviewPartsModels(t, suite); slices.Contains(models, "work-model") {
		t.Fatalf("provider order = %v, want reviewers only", models)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the review: %v", records)
	}
}

// A pending final verification whose stored verify.prompt does not fit a box leaves the work
// unverified and names --reread-prompts. With it, a .agent/loop.yaml without verify.prompt does not
// replace the stored one, and one with verify.prompt runs the verification on it. A part that fails
// there leaves the stored prompt with the pending review, and the next run with the option settles.
func TestProviderScriptedLoopRereadPromptsRunsAPendingVerificationWhosePromptDoesNotFit(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, 125<<10, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "pass-parts"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "authentication"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "pass-parts"},
		}},
	})
	unverified := func(label string, failed procharness.Result) {
		t.Helper()
		output := failed.Stdout + failed.Stderr
		if failed.Err != nil || failed.ExitCode != 1 || !strings.Contains(output, "The final checks could not run") ||
			!strings.Contains(output, "Set a shorter verify.prompt in .agent/loop.yaml, then run:") || !strings.Contains(output, " "+rereadPromptsOption) {
			t.Fatalf("%s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", label, failed.ExitCode, failed.Err, failed.Stdout, failed.Stderr)
		}
		for _, entry := range takeReviewPartLogs(t, suite) {
			if entry.stage == "verify" {
				t.Fatalf("%s: a verifier ran on a prompt that does not fit: %+v", label, entry)
			}
		}
		if records := pendingReviewRecordFiles(t, suite); len(records) != len(ids) {
			t.Fatalf("%s: pending review records = %d, want all %d kept for their verification", label, len(records), len(ids))
		}
	}
	unverified("verification on a prompt too long", runReviewParts(t, suite, reviewPartsCommand(suite, work, ids)))

	// verify.prompt is required: none in loop.yaml leaves the stored one, and the work unverified.
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, "", 0, 3)
	reread := loopReviewCommand(suite, work)
	reread.Args = append(reread.Args, rereadPromptsOption)
	unverified("verification with no verify.prompt to reread", runReviewParts(t, suite, terminalLoopCommand(t, reread)))

	// The first part passes on loop.yaml's prompt and the second fails: the tasks left pending keep
	// the stored prompt.
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, reviewPartsVerifyPad, 3)
	note := "The final verification uses verify.prompt from .agent/loop.yaml"
	stopped := runReviewParts(t, suite, terminalLoopCommand(t, reread))
	if output := stopped.Stdout + stopped.Stderr; stopped.Err != nil || stopped.ExitCode != 1 || !strings.Contains(output, note) ||
		!strings.Contains(output, "The final checks could not run") {
		t.Fatalf("failed verification with %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", rereadPromptsOption, stopped.ExitCode, stopped.Err, stopped.Stdout, stopped.Stderr)
	}
	var accepted []string
	for _, entry := range takeReviewPartLogs(t, suite) {
		if entry.stage == "verify" && entry.kind == "review" {
			accepted = entry.ids
			break
		}
	}
	remaining := withoutIDs(ids, accepted)
	records := pendingReviewRecordFiles(t, suite)
	if len(accepted) == 0 || len(remaining) == 0 || len(records) != len(remaining) {
		t.Fatalf("first verification part = %v and %d pending records, want a part without %s and its other tasks pending", accepted, len(records), last)
	}
	for _, name := range records {
		body, err := os.ReadFile(filepath.Join(processLeaseAuthorityRoot(suite.layout), name))
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			Plan struct {
				Verify struct {
					Prompt string `json:"prompt"`
				} `json:"verify"`
			} `json:"plan"`
		}
		if err := json.Unmarshal(body, &record); err != nil {
			t.Fatal(err)
		}
		// The reread prompt is at most its pad; the stored one is far longer.
		if len(record.Plan.Verify.Prompt) <= reviewPartsVerifyPad {
			t.Fatalf("pending review %s stores a verify.prompt of %d bytes, want the stored one, longer than loop.yaml's %d", name, len(record.Plan.Verify.Prompt), reviewPartsVerifyPad)
		}
	}

	result := runReviewParts(t, suite, terminalLoopCommand(t, reread))
	if output := result.Stdout + result.Stderr; result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, note) {
		t.Fatalf("verification with %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", rereadPromptsOption, result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	var verified []string
	for _, entry := range takeReviewPartLogs(t, suite) {
		if entry.stage == "verify" && entry.kind == "review" {
			verified = append(verified, entry.ids...)
		}
	}
	if !slices.Equal(verified, remaining) {
		t.Fatalf("verified %v, want the tasks left pending %v", verified, remaining)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the verification: %v", records)
	}
}
