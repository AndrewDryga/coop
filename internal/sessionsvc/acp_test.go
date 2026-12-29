package sessionsvc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/nativeauth"
	"github.com/AndrewDryga/coop/internal/testutil/starttoken"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A session without warm execution loads its whole native history on every turn. Once the
// replayed answers passed the transcript bound, every later turn failed before its prompt was sent.
func TestReplayedHistoryIsNotChargedToTheTurnTranscript(t *testing.T) {
	fixture := newSessionACPFixture(t, "long-history")
	first := fixture.submitWithTools(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	second := fixture.submitWithTools(t, "second prompt")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, second)
	if err != nil {
		t.Fatalf("a turn after a long replayed history failed: %v", err)
	}
	if result.AssistantMessage != "hello world" {
		t.Fatalf("load history leaked into assistant message: %.40q", result.AssistantMessage)
	}
}

func TestSessionTurnRunnerRefusesUnselectedModelBeforePrompt(t *testing.T) {
	fixture := newSessionACPFixture(t, "ignore-target", "codex:gpt-6.1-sol/xhigh@work")
	turn := fixture.submit(t, "verify")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err == nil || result.State != session.TurnFailed || result.ErrorCode != sessionACPProtocolError ||
		result.ErrorDetail != "the adapter did not select the requested model" {
		t.Fatalf("unconfirmed model = %s, %s %q, err=%v", result.State, result.ErrorCode, result.ErrorDetail, err)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if countStrings(methods, "session/set_config_option") == 0 || countStrings(methods, "session/prompt") != 0 {
		t.Fatalf("unconfirmed target sent methods %v", methods)
	}
}

func TestSessionTurnRunnerNewThenExactLoadAndPrivateProjection(t *testing.T) {
	fixture := newSessionACPFixture(t, "require-target", "codex:gpt-6.1-sol/xhigh@work")
	first := fixture.submitWithTools(t, "first prompt")
	firstResult, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, first)
	if err != nil {
		t.Fatal(err)
	}
	if firstResult.AssistantMessage != "hello world" {
		t.Fatalf("first assistant message = %q", firstResult.AssistantMessage)
	}
	if firstResult.SendState != session.SendStateSent {
		t.Fatalf("first send state = %q", firstResult.SendState)
	}

	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.NativeSessionID != "native-1" {
		t.Fatalf("native session = %q, want native-1", bound.NativeSessionID)
	}
	home, err := box.NativeHomePath(&config.Config{ConfigDir: fixture.private}, "codex", "work", fixture.repo, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "native-history")); err != nil {
		t.Fatalf("native session state was not retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.private, "codex", "profiles", "work", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("projected credential remains after success: %v", err)
	}
	for _, name := range []string{"env", "mcp.json", "INSTRUCTIONS.md", ".coop-conf-disabled"} {
		if _, err := os.Stat(filepath.Join(fixture.private, name)); !os.IsNotExist(err) {
			t.Fatalf("projected %s remains after success: %v", name, err)
		}
	}
	assertMode(t, fixture.private, 0o700)

	fixture.session = bound
	second := fixture.submitWithTools(t, "second prompt")
	secondResult, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, second)
	if err != nil {
		t.Fatal(err)
	}
	if secondResult.AssistantMessage != "hello world" {
		t.Fatalf("load history leaked into assistant message: %q", secondResult.AssistantMessage)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	want := []string{"initialize", "session/new", "session/set_config_option", "session/set_config_option", "session/prompt", "initialize", "session/load", "session/set_config_option", "session/set_config_option", "session/prompt"}
	if fmt.Sprint(methods) != fmt.Sprint(want) {
		t.Fatalf("ACP methods = %v, want %v", methods, want)
	}
	if got := readFile(t, fixture.envLog); !strings.Contains(got, "config="+fixture.private) ||
		!strings.Contains(got, "authority="+fixture.source) ||
		!strings.Contains(got, "repo="+realPath(t, fixture.repo)+" repo_env= ") || !strings.Contains(got, "run=session-") ||
		!strings.Contains(got, "files=env,mcp.json,INSTRUCTIONS.md,.coop-conf-disabled") ||
		strings.Contains(got, "secret") || !strings.Contains(got, "mcp= openai=") {
		t.Fatalf("child environment was not private: %q", got)
	}
	if got := readFile(t, fixture.childLog); !strings.Contains(got, `"cwd":"`+StableWorkdir+`"`) {
		t.Fatalf("ACP cwd was not the stable in-box workspace: %q", got)
	}
	if got := readFile(t, fixture.runtimeLog); !strings.Contains(got, "coop.run") ||
		!strings.Contains(got, "session-") ||
		!strings.Contains(got, "com.docker.compose.project=") ||
		!strings.Contains(got, "com.docker.compose.project.working_dir=") {
		t.Fatalf("runtime cleanup label was not recorded: %q", got)
	}
}

func TestInvalidStructuredResultIsRepairedBeforeTheTurnCompletes(t *testing.T) {
	// A production conversation emitted one extra closing brace three times. Coop
	// marked every attempt complete, so Responder spent its correction budget and
	// showed a generic failure even though the intended reply was recoverable.
	fixture := newSessionACPFixture(t, "invalid-contract-once")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnCompleted || result.AssistantMessage != `{"reply":"valid"}` {
		t.Fatalf("completed contracted turn = %+v", result)
	}
	if result.Usage.InputTokens != 20 || result.Usage.OutputTokens != 4 || !result.Usage.CostRecorded || result.Usage.CostUSD != 0.5 {
		t.Fatalf("repair usage = %+v, want both provider attempts", result.Usage)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if got := countStrings(methods, "session/prompt"); got != 2 {
		t.Fatalf("session/prompt calls = %d, want initial plus one repair; methods=%v", got, methods)
	}
	if got := countStrings(methods, "initialize"); got != 2 {
		t.Fatalf("ACP child starts = %d, want fresh child for repair; methods=%v", got, methods)
	}
	if got := countStrings(methods, "session/load"); got != 1 {
		t.Fatalf("native session reloads = %d, want repair to retain logical session; methods=%v", got, methods)
	}
	wire := readFile(t, fixture.childLog)
	if !strings.Contains(wire, "co:op validates the final bytes") ||
		!strings.Contains(wire, leased.OutputContract.SHA256) {
		t.Fatalf("initial prompt did not retain the exact host-validated contract: %s", wire)
	}
}

func TestStructuredResultExcludesCodexProgressCommentary(t *testing.T) {
	fixture := newSessionACPFixture(t, "valid-contract-with-commentary")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnCompleted || result.AssistantMessage != `{"reply":"valid"}` {
		t.Fatalf("completed contracted turn = %+v", result)
	}
	if got := countStrings(readSessionACPLog(t, fixture.childLog), "session/prompt"); got != 1 {
		t.Fatalf("session/prompt calls = %d, want no repair for valid final answer", got)
	}
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if string(event.Type) == "model.progress" {
			found = true
		}
	}
	if !found {
		t.Fatal("public commentary must survive as progress, separately from the final answer")
	}
}

// A full Responder model-world run recorded four upstream Codex 404s as invalid JSON because
// compatibility-mode error prose reached the output validator. Typed ACP failure metadata is the
// provider result; assistant bytes from that failed turn must never spend schema-repair attempts.
func TestTypedProviderFailurePreemptsOutputContractValidation(t *testing.T) {
	fixture := newSessionACPFixture(t, "typed-provider-failure")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err == nil {
		t.Fatal("typed provider failure completed the turn")
	}
	if result.State != session.TurnFailed || result.ErrorCode != sessionACPProtocolError ||
		result.ErrorDetail != "provider service unavailable: upstream temporarily unavailable" ||
		result.AssistantMessage != "" {
		t.Fatalf("typed provider failure = %+v, err=%v", result, err)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if got := countStrings(methods, "session/prompt"); got != 1 {
		t.Fatalf("session/prompt calls = %d, want no schema repair; methods=%v", got, methods)
	}
	if wire := readFile(t, fixture.childLog); !strings.Contains(wire, `"capabilities":["sessionFailure"]`) ||
		!strings.Contains(wire, `"terminal_output_delta":true`) {
		t.Fatalf("ACP initialize did not advertise typed failures and output deltas: %s", wire)
	}
	events, eventErr := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if eventErr != nil {
		t.Fatal(eventErr)
	}
	for _, event := range events {
		if event.Type == session.EventOutputContractRejected {
			t.Fatalf("typed provider failure reached output validation: %s", event.Payload)
		}
	}
}

func TestTypedProviderRateLimitKeepsTheLadderSignal(t *testing.T) {
	fixture := newSessionACPFixture(t, "typed-provider-rate-limit")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err == nil {
		t.Fatal("typed provider rate limit completed the turn")
	}
	if result.State != session.TurnFailed || result.ErrorCode != sessionACPRateLimited ||
		result.AssistantMessage != "" {
		t.Fatalf("typed provider rate limit = %+v, err=%v", result, err)
	}
	if got := countStrings(readSessionACPLog(t, fixture.childLog), "session/prompt"); got != 1 {
		t.Fatalf("session/prompt calls = %d, want no schema repair", got)
	}
}

func TestMalformedTypedProviderFailureFailsClosed(t *testing.T) {
	valid := sessionACPTerminalFailure{
		ID: "turn:error", Revision: 1, Category: "service", Severity: "error",
		Title: "temporarily unavailable", Actions: []string{"retry"},
	}
	missingIdentity := valid
	missingIdentity.ID = ""
	missingRevision := valid
	missingRevision.Revision = 0
	unknownSeverity := valid
	unknownSeverity.Severity = "fatal"
	warningWithoutTitle := valid
	warningWithoutTitle.Severity, warningWithoutTitle.Title = "warning", ""
	blankTitle := valid
	blankTitle.Title = " \n"
	unknownCategory := valid
	unknownCategory.Category = "surprise"
	unboundedActions := valid
	unboundedActions.Actions = make([]string, 9)
	cases := map[string]struct {
		version int
		failure sessionACPTerminalFailure
	}{
		"old extension":     {version: 0, failure: valid},
		"missing identity":  {version: 1, failure: missingIdentity},
		"missing revision":  {version: 1, failure: missingRevision},
		"unknown severity":  {version: 1, failure: unknownSeverity},
		"malformed warning": {version: 1, failure: warningWithoutTitle},
		"blank title":       {version: 1, failure: blankTitle},
		"unknown category":  {version: 1, failure: unknownCategory},
		"unbounded actions": {version: 1, failure: unboundedActions},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := sessionACPTerminalFailureError(tc.version, &tc.failure, time.Now())
			var failure *sessionACPFailure
			if !errors.As(err, &failure) || failure.code != sessionACPProtocolError ||
				failure.detail != "ACP typed provider failure was malformed" {
				t.Fatalf("malformed typed failure = %v", err)
			}
		})
	}
	// A warning is a defined, non-terminal shape (an advisory or a retry-in-progress notice): it
	// is ignored and the stop reason stays authoritative, so the answer beside it is kept.
	warning := valid
	warning.Severity, warning.Actions = "warning", nil
	if err := sessionACPTerminalFailureError(sessionACPAirVersion, &warning, time.Now()); err != nil {
		t.Fatalf("warning-severity typed failure = %v; want it ignored", err)
	}
	if err := sessionACPTerminalFailureError(sessionACPAirVersion, nil, time.Now()); err != nil {
		t.Fatalf("absent typed failure = %v", err)
	}
}

func TestRepeatedInvalidStructuredResultNeverCompletes(t *testing.T) {
	fixture := newSessionACPFixture(t, "invalid-contract-always")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err == nil {
		t.Fatal("repeated invalid structured output completed")
	}
	if result.State != session.TurnFailed || result.ErrorCode != session.CodeOutputContractFailed || result.AssistantMessage != "" {
		t.Fatalf("failed contracted turn = %+v, err=%v", result, err)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if got := countStrings(methods, "session/prompt"); got != 3 {
		t.Fatalf("session/prompt calls = %d, want three bounded attempts; methods=%v", got, methods)
	}
}

func TestSchemaValidSemanticResultWaitsForCallerAcceptance(t *testing.T) {
	fixture := newSessionACPFixture(t, "valid-contract")
	leased := fixture.submitSemanticContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnAwaitingValidation || result.AssistantMessage != "" ||
		result.Candidate == nil || result.Candidate.Message != `{"reply":"valid"}` {
		t.Fatalf("semantic candidate = %+v", result)
	}
	accepted, err := fixture.store.CompleteTurn(context.Background(), session.CompleteTurnRequest{
		SessionID: fixture.session.ID, TurnID: leased.ID,
		CandidateSHA256: result.Candidate.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted.State != session.TurnCompleted || accepted.AssistantMessage != `{"reply":"valid"}` ||
		accepted.ValidationReceipt == "" {
		t.Fatalf("accepted semantic result = %+v", accepted)
	}
}

// A production turn used its first shared attempt repairing malformed JSON,
// leaving only two chances to satisfy caller-owned semantic rules. Schema
// repair and semantic repair are different failure classes and must not spend
// the same budget.
func TestSchemaRepairDoesNotSpendASemanticCandidateAttempt(t *testing.T) {
	fixture := newSessionACPFixture(t, "invalid-contract-once")
	leased := fixture.submitSemanticContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnAwaitingValidation || result.Candidate == nil {
		t.Fatalf("semantic candidate = %+v", result)
	}
	if result.Candidate.Attempt != 1 || result.ValidationAttempt != 1 {
		t.Fatalf("semantic attempt = candidate %d, turn %d; want 1 after schema repair",
			result.Candidate.Attempt, result.ValidationAttempt)
	}
	if got := countStrings(readSessionACPLog(t, fixture.childLog), "session/prompt"); got != 2 {
		t.Fatalf("prompt calls = %d, want malformed JSON plus its schema repair", got)
	}
}

func TestStructuredResponsesDoNotRequireRedundantModelToolValidation(t *testing.T) {
	// A greeting spent 136 seconds in two turns that wrote JSON files and ran jv,
	// despite millisecond queue waits. The host already enforces this contract.
	contract := &session.OutputContract{SHA256: strings.Repeat("a", 64), JSONSchema: json.RawMessage(`{"type":"object"}`)}
	for name, prompt := range map[string]string{
		"initial": sessionOutputContractInitialPrompt("answer", contract),
		"repair":  sessionOutputContractRepairPrompt(contract, 2, errors.New("missing required field")),
	} {
		if strings.Contains(prompt, "jv ") || strings.Contains(prompt, "/tmp/") {
			t.Fatalf("%s structured response requires redundant tool work:\n%s", name, prompt)
		}
		if !strings.Contains(prompt, "Caller-required semantic validation tools remain mandatory") {
			t.Fatalf("%s schema advice obscures mandatory task validation", name)
		}
		if !strings.Contains(prompt, contract.SHA256) ||
			!strings.Contains(prompt, `<json-schema>{"type":"object"}</json-schema>`) ||
			!strings.Contains(prompt, "co:op validates") {
			t.Fatalf("%s structured prompt lost the exact host-validated contract:\n%s", name, prompt)
		}
	}
	if prompt := sessionOutputContractRepairPrompt(contract, 2, errors.New("missing required field")); !strings.Contains(prompt, "missing required field") || !strings.Contains(prompt, "correction attempt 2 of 3") {
		t.Fatalf("repair lost bounded validation feedback: %s", prompt)
	}
}

func TestRejectedSemanticResultRepromptsTheSameNativeTurn(t *testing.T) {
	fixture := newSessionACPFixture(t, "valid-contract")
	leased := fixture.submitSemanticContract(t, "return the result")
	first, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if first.Candidate == nil || first.Candidate.Attempt != 1 {
		t.Fatalf("first candidate = %+v", first)
	}
	// Ryker can send multiple valid caller corrections. The format-error preview
	// limit used to discard the later ones before the model ever saw them.
	firstViolation := "Review the evidence for this outcome. " + strings.Repeat("Keep the verified claim. ", 14)
	const nextViolation = "Keep the open follow-up in outcome.record_refs."
	if _, err := fixture.store.RejectTurnCandidate(context.Background(), session.RejectTurnCandidateRequest{
		SessionID: fixture.session.ID, TurnID: leased.ID,
		CandidateSHA256: first.Candidate.SHA256,
		Violations:      []string{firstViolation, nextViolation},
	}); err != nil {
		t.Fatal(err)
	}
	leasedAgain, ok, err := fixture.store.LeaseNextTurn(context.Background(), fixture.session.ID)
	if err != nil || !ok || leasedAgain.ID != leased.ID || leasedAgain.ValidationAttempt != 1 {
		t.Fatalf("semantic repair lease = %+v, ok=%v, err=%v", leasedAgain, ok, err)
	}
	fixture.session, err = fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leasedAgain)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != leased.ID || second.Candidate == nil || second.Candidate.Attempt != 2 {
		t.Fatalf("second candidate = %+v", second)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if got := countStrings(methods, "session/prompt"); got != 2 || countStrings(methods, "session/load") != 1 {
		t.Fatalf("semantic repair did not resume the native session: methods=%v", methods)
	}
	wire := readFile(t, fixture.childLog)
	if !strings.Contains(wire, strings.TrimSpace(firstViolation)) || !strings.Contains(wire, nextViolation) {
		t.Fatal("semantic repair did not send all of the caller's corrections")
	}
}

func TestSemanticRepairCarriesAValidGeneratedArtifactAcrossTheSameTurn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rateLimited bool
		rewind      bool
	}{
		{"same provider", false, false},
		{"fallback provider", true, false},
		{"rewound turn repaired on its fallback", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSessionACPFixture(t, "semantic-tool-image-output")
			fixture.signIn(t, "claude", "backup")
			ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "claude@backup")
			limitNextPrompt := func() {
				t.Helper()
				if err := os.WriteFile(filepath.Join(filepath.Dir(fixture.childLog), "limit-next-prompt"), []byte("1"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.rewind {
				limitNextPrompt()
			}
			leased := fixture.submitRequest(t, session.SubmitTurnRequest{
				Prompt:         "return the result with its generated image",
				OutputContract: semanticTestContract(), RewindTarget: tc.rewind,
			})
			first, err := fixture.runner.Run(ctx, fixture.session, leased)
			if err != nil {
				t.Fatal(err)
			}
			if first.Candidate == nil || len(first.OutputArtifacts) != 1 {
				t.Fatalf("first semantic image candidate = %+v", first)
			}
			artifact := first.OutputArtifacts[0]
			if _, err := fixture.store.RejectTurnCandidate(context.Background(), session.RejectTurnCandidateRequest{
				SessionID: fixture.session.ID, TurnID: leased.ID,
				CandidateSHA256: first.Candidate.SHA256,
				Violations:      []string{"replace the filename with the host-issued artifact reference"},
			}); err != nil {
				t.Fatal(err)
			}
			leasedAgain, ok, err := fixture.store.LeaseNextTurn(context.Background(), fixture.session.ID)
			if err != nil || !ok {
				t.Fatalf("semantic image repair lease = %+v, ok=%v, err=%v", leasedAgain, ok, err)
			}
			fixture.session, err = fixture.store.GetSession(context.Background(), fixture.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.rateLimited {
				limitNextPrompt()
			}
			second, err := fixture.runner.Run(ctx, fixture.session, leasedAgain)
			if err != nil {
				t.Fatal(err)
			}
			if second.Candidate == nil || second.Candidate.Attempt != 2 || len(second.OutputArtifacts) != 1 ||
				second.OutputArtifacts[0].ID != artifact.ID {
				t.Fatalf("repaired semantic image candidate = %+v, want carried artifact %s", second, artifact.ID)
			}
			if tc.rateLimited {
				prompts := sentPromptTexts(t, fixture.childLog)
				last := prompts[len(prompts)-1]
				for _, want := range []string{leased.Prompt, first.Candidate.Message, leasedAgain.ValidationError, leased.OutputContract.SHA256} {
					if !strings.Contains(last, want) {
						t.Fatalf("fresh provider did not receive %q", want)
					}
				}
				records := promptSentRecords(t, fixture.store, fixture.session.ID)
				var record sentPromptRecord
				if err := json.Unmarshal(records[len(records)-1], &record); err != nil {
					t.Fatal(err)
				}
				omitted := false
				for _, part := range record.Parts {
					if strings.Contains(part.Text, first.Candidate.Message) {
						t.Fatal("prompt record published rejected answer")
					}
					if part.Kind == "omitted" && part.SHA256 == first.Candidate.SHA256 {
						omitted = true
					}
				}
				if !omitted {
					t.Fatal("prompt record lost the rejected answer digest")
				}
			}
			stored, err := fixture.store.GetOutputArtifact(ctx, fixture.session.ID, leased.ID, artifact.ID)
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(stored.Data)) != artifact.SHA256 {
				t.Fatalf("repaired image bytes do not match candidate one: %v", err)
			}
		})
	}
}

func TestSchemaRepairCarriesAValidGeneratedArtifactAcrossTheSameTurn(t *testing.T) {
	// The model can generate a valid image before its structured candidate is
	// schema-valid. Repairing only the JSON must not discard the already-created
	// file when the replacement response contains no new image frame.
	fixture := newSessionACPFixture(t, "schema-repair-tool-image-output")
	leased := fixture.submitSemanticContract(t, "return the result with its generated image")
	candidate, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Candidate == nil || candidate.Candidate.Attempt != 1 || len(candidate.OutputArtifacts) != 1 {
		t.Fatalf("schema-repaired semantic image candidate = %+v", candidate)
	}
}

func countStrings(values []string, want string) int {
	count := 0
	for _, value := range values {
		if value == want {
			count++
		}
	}
	return count
}

// One accepted production result was discarded after the recovery burst kept Coop's single
// SQLite connection busy for just over two seconds. The model had finished, so local receipt
// contention must wait longer than best-effort process cleanup instead of failing the turn.
func TestCompletedModelResultSurvivesShortStoreContention(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	leased := fixture.submit(t, "completed answer")
	if _, err := fixture.store.MarkTurnSendIntent(context.Background(), fixture.session.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.MarkTurnSent(context.Background(), fixture.session.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	fixture.runner.completion = delayedCompleteTurnStore{turnCompletionStore: fixture.store, delay: 2500 * time.Millisecond}

	completed, completeErr := fixture.runner.completeTurn(fixture.session, leased, "durable answer", nil, session.Usage{}, "")
	if completeErr != nil {
		t.Fatalf("completed result was lost behind short store contention: %v", completeErr)
	}
	if completed.State != session.TurnCompleted || completed.AssistantMessage != "durable answer" {
		t.Fatalf("completed turn = %+v", completed)
	}
}

type delayedCompleteTurnStore struct {
	turnCompletionStore
	delay time.Duration
}

// A recorded uptime check failed before its provider started: runtime ownership
// used the two-second cleanup budget while SQLite permits five seconds of
// contention. Startup must keep the turn's budget without launching unbound.
func TestTurnStartupSurvivesShortRuntimeBindingContention(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%v", warm), func(t *testing.T) {
			fixture := newSessionACPFixture(t, "normal")
			leased := fixture.submit(t, "answer after runtime ownership is durable")
			ctx := contextWithTurnDeadline(t)
			if warm {
				ctx = context.WithValue(ctx, sessionWarmIdleTimeoutContextKey{}, time.Minute)
				t.Cleanup(func() {
					if err := fixture.runner.CloseWarmSessions(); err != nil {
						t.Errorf("close warm runtime: %v", err)
					}
				})
			}
			release := holdSessionWriter(t, fixture)
			released := make(chan struct{})
			go func() {
				defer close(released)
				time.Sleep(3 * time.Second)
				if _, err := os.Stat(fixture.childLog); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("provider launched before runtime binding could commit: %v", err)
				}
				release()
			}()
			result, err := fixture.runner.Run(ctx, fixture.session, leased)
			<-released
			if err != nil {
				t.Fatalf("startup lost the turn behind short store contention: %v", err)
			}
			if result.State != session.TurnCompleted || result.AssistantMessage != "hello world" {
				t.Fatalf("turn after startup contention = %+v", result)
			}
		})
	}
}

// A recorded evaluation lost its second turn behind a 4.8-second store pause.
// Cleanup's two-second deadline is shorter than SQLite's permitted contention;
// all three startup checkpoints must retain custody without resending a prompt.
func TestTurnStartupCheckpointsSurviveWriterContention(t *testing.T) {
	for _, stage := range []string{"binding", "intent", "sent", "sent_cancel"} {
		t.Run(stage, func(t *testing.T) {
			fixture := newSessionACPFixture(t, "normal")
			turn := fixture.submit(t, "checkpoint contention")
			bound := fixture.session
			if stage != "binding" {
				var err error
				bound, err = fixture.store.BindNativeSession(context.Background(), bound.ID, "native-1")
				if err != nil {
					t.Fatal(err)
				}
			}
			writer := &checkpointACPWriter{frames: make(chan sessionACPFrame, 1), respond: stage != "sent_cancel"}
			process := &sessionACPProcess{stdin: writer, frames: writer.frames, initialized: true,
				nativeSessionID: "native-1", outputRoot: filepath.Join(bound.Workspace, sessionOutputRoot)}
			var released <-chan struct{}
			hold := func(delay time.Duration) {
				released = holdSessionStoreFor(t, fixture, turn.ID, delay)
			}
			promptReady, writerHeld := make(chan struct{}), make(chan struct{})
			if strings.HasPrefix(stage, "sent") {
				writer.beforePrompt = func() { close(promptReady); <-writerHeld }
			} else {
				hold(3 * time.Second)
			}
			ctx, cancel := context.WithCancel(contextWithTurnDeadline(t))
			defer cancel()
			defer func() {
				select {
				case <-writerHeld:
				default:
					close(writerHeld)
				}
			}()
			runDone := make(chan error, 1)
			go func() {
				_, _, _, _, err := fixture.runner.runACP(ctx, process, bound, turn, turn.Prompt, true)
				runDone <- err
			}()
			if strings.HasPrefix(stage, "sent") {
				select {
				case <-promptReady:
					hold(3 * time.Second)
					if stage == "sent_cancel" {
						time.AfterFunc(time.Second, cancel)
					}
					close(writerHeld)
				case <-ctx.Done():
					close(writerHeld)
					t.Fatal("provider never reached prompt delivery")
				}
			}
			err := <-runDone
			select {
			case <-released:
			case <-time.After(wait.Deadline):
				t.Fatal("contended writer was not released")
			}
			if stage == "sent_cancel" {
				var failure *sessionACPFailure
				if !errors.As(err, &failure) || failure.code != sessionACPCancelledError {
					t.Fatalf("delivered turn cancellation = %v", err)
				}
			} else if err != nil {
				t.Fatalf("%s checkpoint lost turn under contention: %v", stage, err)
			}
			saved, err := fixture.store.GetTurn(context.Background(), bound.ID, turn.ID)
			if err != nil || saved.SendState != session.SendStateSent || writer.prompts != 1 {
				t.Fatalf("checkpoint=%+v prompts=%d err=%v", saved, writer.prompts, err)
			}
		})
	}
}

// A five-second external writer raced SQLite's own busy timeout in CI. Test
// the sent checkpoint directly so prompt-log recording cannot spend two of
// the three contention seconds and accidentally hide the old receipt timeout.
func TestDeliveredPromptCheckpointSurvivesShortStoreContention(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "delivered prompt custody")
	if _, err := fixture.store.MarkTurnSendIntent(context.Background(), fixture.session.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	released := holdSessionStoreFor(t, fixture, turn.ID, 3*time.Second)
	err := fixture.runner.checkpointPromptSent(fixture.session.ID, turn.ID)
	<-released
	if err != nil {
		t.Fatalf("delivered prompt checkpoint lost custody under contention: %v", err)
	}
	saved, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || saved.SendState != session.SendStateSent {
		t.Fatalf("delivered prompt receipt = %+v, error=%v", saved, err)
	}
}

func holdSessionStoreFor(t *testing.T, fixture *sessionACPFixture, turnID string, delay time.Duration) <-chan struct{} {
	t.Helper()
	release := holdSessionWriter(t, fixture)
	busyDone := make(chan error, 1)
	go func() {
		busyDone <- fixture.store.BindTurnRuntime(context.Background(), fixture.session.ID, turnID, "", "checkpoint-contention")
	}()
	occupied := false
	for attempt := 0; attempt < 100; attempt++ {
		probe, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := fixture.store.GetSession(probe, fixture.session.ID)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			occupied = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !occupied {
		release()
		t.Fatal("store connection was not held")
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(delay)
		release()
		if err := <-busyDone; err != nil {
			t.Errorf("release store connection: %v", err)
		}
		close(released)
	}()
	return released
}

type checkpointACPWriter struct {
	respond      bool
	frames       chan sessionACPFrame
	beforePrompt func()
	prompts      int
}

func (w *checkpointACPWriter) Write(p []byte) (int, error) {
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(p, &f); err != nil {
		return 0, err
	}
	if f.Method == "session/prompt" {
		w.prompts++
		if w.beforePrompt != nil {
			w.beforePrompt()
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": f.ID, "result": map[string]any{"stopReason": "end_turn"}})
		if w.respond {
			w.frames <- sessionACPFrame{line: body}
		}
	}
	return len(p), nil
}
func (*checkpointACPWriter) Close() error { return nil }

func TestCancelledRuntimeBindingNeverLaunchesAProvider(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	leased := fixture.submit(t, "cancel before runtime ownership")
	ctx, cancel := context.WithCancel(contextWithTurnDeadline(t))
	defer cancel()
	release := holdSessionWriter(t, fixture)
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(2500 * time.Millisecond)
		cancel()
		release()
	}()
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	<-released
	var failure *sessionACPFailure
	if !errors.As(err, &failure) || failure.code != sessionACPCancelledError {
		t.Fatalf("cancelled startup = %+v, error=%v; want cancellation", result, err)
	}
	if _, err := os.Stat(fixture.childLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled runtime binding launched a provider: %v", err)
	}
}

func TestConflictingRuntimeBindingNeverLaunchesAProvider(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	leased := fixture.submit(t, "refuse stale runtime ownership")
	existing := sessionWarmRunID(fixture.session.ID)
	if err := fixture.store.BindTurnRuntime(context.Background(), fixture.session.ID, leased.ID, "", existing); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased); err == nil {
		t.Fatal("conflicting runtime ownership unexpectedly ran")
	}
	if _, err := os.Stat(fixture.childLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflicting runtime binding launched a provider: %v", err)
	}
	stored, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, leased.ID)
	if err != nil || stored.RuntimeRunID != existing {
		t.Fatalf("conflicting runtime receipt changed: %q, error=%v", stored.RuntimeRunID, err)
	}
}

func holdSessionWriter(t *testing.T, fixture *sessionACPFixture) func() {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(fixture.store.Root(), "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE turns SET runtime_run_id = runtime_run_id WHERE session_id = ?", fixture.session.ID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := tx.Rollback(); err != nil {
				t.Errorf("release held session writer: %v", err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

func (s delayedCompleteTurnStore) CompleteTurn(ctx context.Context, req session.CompleteTurnRequest) (session.Turn, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return session.Turn{}, ctx.Err()
	case <-timer.C:
		return s.turnCompletionStore.CompleteTurn(ctx, req)
	}
}

// sessionTestStandIns is the list the scripted child hands over for the controller's server.
const sessionTestStandIns = `[{"headers":[{"name":"Authorization","value":"Bearer stand-in"}],"name":"controller-tools","type":"http","url":"http://127.0.0.1:15580/mcp"}]`

// An ACP session's MCP servers arrive in the session/new parameter or not at all: the adapter
// takes no flags, so the mounted mcp.json that --mcp-config points the claude CLI at is invisible
// to it. Production ran that way — 706 tool calls from claude sessions, not one of them mcp.*. An
// open session's list is its child's — the helper's listener and a stand-in — never a token the
// daemon holds or the private env carries.
func TestAClaudeACPSessionIsHandedItsChildsMCPServers(t *testing.T) {
	t.Setenv("EMISAR_TOKEN", "ambient-token")
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	first := fixture.submitWithTools(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != sessionTestStandIns {
		t.Fatalf("session/new mcpServers = %s, want %s", got, sessionTestStandIns)
	}
	if log := readFile(t, fixture.childLog); strings.Contains(log, testControllerTools().Token) || strings.Contains(log, "ambient-token") {
		t.Fatal("a real token reached the adapter")
	}

	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	second := fixture.submitWithTools(t, "second prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, second); err != nil {
		t.Fatal(err)
	}
	// The adapter fingerprints cwd plus this list to decide whether a load can reuse its process,
	// so a load carrying a different list quietly restarts the conversation it was resuming.
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/load"); got != sessionTestStandIns {
		t.Fatalf("session/load mcpServers = %s, want the session/new list %s", got, sessionTestStandIns)
	}
}

// A filtered session's adapter is handed the list its child's box.Run rendered — the broker's
// listener and a stand-in — on session/new and on every load, never the token the private env
// holds; a child that hands over nothing fails the turn rather than falling back to that env.
func TestAFilteredSessionIsHandedOnlyItsBrokerStandIns(t *testing.T) {
	fixture := newSessionACPFixtureOn(t, "normal", "claude@work", false, egress.Filtered)
	first := fixture.submitWithTools(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != sessionTestStandIns {
		t.Fatalf("session/new mcpServers = %s, want %s", got, sessionTestStandIns)
	}
	if strings.Contains(readFile(t, fixture.childLog), testControllerTools().Token) {
		t.Fatal("the private env's real token reached the adapter")
	}
	if handoffs, _ := filepath.Glob(filepath.Join(fixture.private, "mcp-handoff-*.json")); len(handoffs) != 0 {
		t.Fatalf("the daemon left the handoff behind: %v", handoffs)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	second := fixture.submitWithTools(t, "second prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, second); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/load"); got != sessionTestStandIns {
		t.Fatalf("session/load mcpServers = %s, want the session/new list %s", got, sessionTestStandIns)
	}

	for _, network := range []egress.Mode{egress.Filtered, egress.Open} {
		silent := newSessionACPFixtureOn(t, "no-mcp-handoff", "claude@work", false, network)
		leased := silent.submit(t, "first prompt")
		if _, err := silent.runner.Run(contextWithTurnDeadline(t), silent.session, leased); err == nil || !strings.Contains(err.Error(), "handed over no MCP servers") {
			t.Fatalf("a %s child without a handoff = %v, want the turn refused", network, err)
		}
	}
}

// A session whose repository is read-only is handed its child's stand-ins too: the controller's
// token belongs outside its box.
func TestAReadOnlySessionIsHandedOnlyItsBrokerStandIns(t *testing.T) {
	fixture := newSessionACPFixtureOn(t, "normal", "claude@work", true, egress.Open)
	first := fixture.submitWithTools(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != sessionTestStandIns {
		t.Fatalf("session/new mcpServers = %s, want %s", got, sessionTestStandIns)
	}
	if strings.Contains(readFile(t, fixture.childLog), testControllerTools().Token) {
		t.Fatal("the private env's real token reached a read-only session's adapter")
	}
	if handoffs, _ := filepath.Glob(filepath.Join(fixture.private, "mcp-handoff-*.json")); len(handoffs) != 0 {
		t.Fatalf("the daemon left the handoff behind: %v", handoffs)
	}
	// A child that hands over nothing fails the turn rather than falling back to the private env.
	silent := newSessionACPFixtureOn(t, "no-mcp-handoff", "claude@work", true, egress.Open)
	leased := silent.submit(t, "first prompt")
	if _, err := silent.runner.Run(contextWithTurnDeadline(t), silent.session, leased); err == nil ||
		!strings.Contains(err.Error(), "handed over no MCP servers") {
		t.Fatalf("a read-only child without a handoff = %v, want the turn refused", err)
	}
}

// An offline session reaches no MCP server, the controller's included: no private copy, no token in
// its env even on a row that carries a binding, and an empty session/new list.
func TestAnOfflineSessionHasNoMCPServers(t *testing.T) {
	fixture := newSessionACPFixtureOn(t, "normal", "codex@work", false, egress.None)
	bound := fixture.session
	bound.ControllerTools = testControllerTools()
	target, _ := agents.ParseTarget(bound.Target)
	agent, _ := agents.Get(target.Provider)
	projection, err := fixture.runner.projectCredentials(bound, target, agent, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"env", "mcp.json"} {
		if pathExists(filepath.Join(fixture.private, name)) {
			t.Fatalf("an offline session was given a private %s", name)
		}
	}
	_ = projection.remove()
	leased := fixture.submit(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != "[]" {
		t.Fatalf("offline session/new mcpServers = %s, want []", got)
	}
}

// Codex reads its controller tool from the native config. Only the forwarded
// part of the child's handoff belongs on session/new.
func TestACodexSessionLeavesItsMountedToolOutOfACP(t *testing.T) {
	fixture := newSessionACPFixture(t, "native-mcp")
	leased := fixture.submitWithTools(t, "first prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != "[]" {
		t.Fatalf("codex session/new mcpServers = %s, want []", got)
	}
}

// A binding that cannot render stops the turn before any private state or child exists, and the
// durable detail names no path.
func TestInvalidControllerBindingStopsBeforeProjectionOrChild(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	turn := fixture.submit(t, "must not launch")
	bound := fixture.session
	bound.ControllerTools = &session.ControllerTools{Endpoint: strings.Repeat("a", 5<<20), Token: testControllerTools().Token}
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), bound, turn)
	if err == nil || !strings.Contains(err.Error(), "controller MCP binding is invalid") {
		t.Fatalf("Run error = %v, want the binding refused", err)
	}
	if result.State != session.TurnFailed || result.ErrorCode != sessionACPCredentialError {
		t.Fatalf("failed binding turn = %+v", result)
	}
	if result.ErrorDetail != "controller MCP binding is invalid" {
		t.Fatalf("durable binding error detail = %q", result.ErrorDetail)
	}
	for _, path := range []string{fixture.childLog, fixture.envLog, fixture.runtimeLog, fixture.private} {
		if pathExists(path) {
			t.Fatalf("a refused binding reached %s", path)
		}
	}
}

// With no controller server a session has no MCP servers at all, whatever the operator's shared
// file names.
func TestASessionWithoutControllerToolsIsHandedNoMCPServers(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	turn := fixture.submit(t, "run without tools")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	if got := sessionACPRequestMCPServers(t, fixture.childLog, "session/new"); got != "[]" {
		t.Fatalf("session/new mcpServers = %s, want []", got)
	}
}

func TestRemoteSessionMCPAdapterErrorStopsBeforeChild(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	if err := os.MkdirAll(fixture.private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.private, "mcp.json"), []byte(`{"mcpServers":`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.runner.startChildWithRunID(
		contextWithTurnDeadline(t), fixture.session, sessionTurnRunID(fixture.session.ID, "adapter-error"), fixture.private,
	)
	if err == nil || !strings.Contains(err.Error(), "private MCP projection is invalid") {
		t.Fatalf("startChildWithRunID error = %v, want MCP projection refusal", err)
	}
	if pathExists(fixture.childLog) || pathExists(fixture.runtimeLog) {
		t.Fatal("invalid private MCP reached the child or runtime")
	}
}

func TestReadOnlyRemoteSessionPreparesOutputRootBeforeChild(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	fixture.session.RepositoryReadOnly = true
	root := filepath.Join(fixture.session.Workspace, sessionOutputRoot)
	if pathExists(root) {
		t.Fatalf("fixture unexpectedly started with output root %q", root)
	}

	process, err := fixture.runner.startChildWithRunID(
		contextWithTurnDeadline(t), fixture.session,
		sessionTurnRunID(fixture.session.ID, "readonly-output"), fixture.private,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer process.stop()

	if info, err := os.Lstat(root); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("output root before child = %+v, %v; want real directory", info, err)
	}
	resolvedStateRoot, err := filepath.EvalSymlinks(fixture.runner.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	expectedHostRoot := filepath.Join(resolvedStateRoot, "output", fixture.session.ID)
	if process.outputRoot != expectedHostRoot {
		t.Fatalf("host output root = %q, want %q outside the workspace", process.outputRoot, expectedHostRoot)
	}
	if info, err := os.Lstat(expectedHostRoot); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("host output root before child = %+v, %v; want real directory", info, err)
	}
	if pathsOverlapForTest(fixture.session.Workspace, process.outputRoot) {
		t.Fatalf("host output root %q overlaps workspace %q", process.outputRoot, fixture.session.Workspace)
	}
}

func pathsOverlapForTest(left, right string) bool {
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return contains(left, right) || contains(right, left)
}

// sessionACPRequestMCPServers returns the "mcpServers" parameter of the first logged request for
// method, exactly as it went over the wire.
func sessionACPRequestMCPServers(t *testing.T, path, method string) string {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(readFile(t, path)), "\n") {
		var frame struct {
			Method string `json:"method"`
			Params struct {
				MCPServers json.RawMessage `json:"mcpServers"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Method == method {
			return string(frame.Params.MCPServers)
		}
	}
	t.Fatalf("no %s request was sent", method)
	return ""
}

func TestSessionACPRejectionDetailIsUsefulAndBounded(t *testing.T) {
	for name, expect := range map[string]struct {
		raw  string
		want string
	}{
		"carries the reason": {
			`{"code":-32000,"message":"You have hit your usage limit. Try again Aug 11."}`,
			"ACP request was rejected: You have hit your usage limit. Try again Aug 11.",
		},
		// An adapter is not a trusted formatter: a turn detail is one line.
		"collapses whitespace": {
			`{"code":-32000,"message":"first line\n\tsecond line"}`,
			"ACP request was rejected: first line second line",
		},
		"no message":    {`{"code":-32000}`, "ACP request was rejected"},
		"not an object": {`"boom"`, "ACP request was rejected"},
		"empty message": {`{"message":"   "}`, "ACP request was rejected"},
		// The ACP SDKs answer an exception a handler did not expect with the bare JSON-RPC
		// "Internal error" and put the exception's message in data: codex-acp as `details`,
		// or parsed when the message was JSON. Ten turns on one worker failed on the bare
		// words in 40 minutes on 2026-10-17, and nothing on record said why.
		"an internal error names its details": {
			`{"code":-32603,"message":"Internal error","data":{"details":"thread not found"}}`,
			"ACP request was rejected: Internal error: thread not found",
		},
		"an internal error names its text": {
			`{"code":-32603,"message":"Internal error","data":"ACP agent is not connected"}`,
			"ACP request was rejected: Internal error: ACP agent is not connected",
		},
		"an internal error names its JSON cause": {
			`{"code":-32603,"message":"Internal error","data":{"code": -32600, "message":"turn/start failed"}}`,
			`ACP request was rejected: Internal error: {"code":-32600,"message":"turn/start failed"}`,
		},
		"an internal error with nothing in data": {
			`{"code":-32603,"message":"Internal error","data":{}}`,
			"ACP request was rejected: Internal error",
		},
		"an internal error with blank text": {
			`{"code":-32603,"message":"Internal error","data":"  "}`,
			"ACP request was rejected: Internal error",
		},
		"a named rejection keeps its own words": {
			`{"code":-32000,"message":"Authentication required","data":{"details":"token"}}`,
			"ACP request was rejected: Authentication required",
		},
	} {
		if got := sessionACPRejectionDetail(json.RawMessage(expect.raw)); got != expect.want {
			t.Fatalf("%s = %q, want %q", name, got, expect.want)
		}
	}
	long := `{"message":"` + strings.Repeat("x", 5000) + `"}`
	got := sessionACPRejectionDetail(json.RawMessage(long))
	if len(got) > sessionACPRejectionLimit+64 || !strings.HasSuffix(got, "…") {
		t.Fatalf("oversized rejection was not bounded: %d bytes", len(got))
	}
}

// A live Responder turn switched from codex@emisar to codex@oncall after the
// first credential hit its limit, then tried to load emisar's native session
// through oncall's credential store. Codex rejected it and the queue stayed
// blocked even though oncall had 91% of its allowance left.
func TestAProviderCredentialRotationKeepsTheNativeSession(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited-once")
	fixture.signIn(t, "codex", "backup")
	t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
	leased := fixture.submit(t, "investigate")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnCompleted || result.AssistantMessage != "rotated answer" {
		t.Fatalf("rotated turn = %+v", result)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@backup" {
		t.Fatalf("session target = %q, want codex@backup", bound.Target)
	}
	// ACP history belongs to the session, not the selected credential account.
	if bound.NativeSessionID != "native-1" {
		t.Fatalf("native session = %q, want the new account's native-1", bound.NativeSessionID)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	want := []string{"initialize", "session/new", "session/prompt", "initialize", "session/load", "session/prompt"}
	if fmt.Sprint(methods) != fmt.Sprint(want) {
		t.Fatalf("ACP methods = %v, want %v", methods, want)
	}
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	rotated := ""
	backoff := ""
	for _, event := range events {
		if event.Type == session.EventSessionTargetRotated {
			rotated = string(event.Payload)
		}
		if event.Type == session.EventProviderBackoff {
			backoff = string(event.Payload)
		}
	}
	if rotated != `{"from":"codex@work","native_session_reset":false,"to":"codex@backup"}` {
		t.Fatalf("rotation event = %s", rotated)
	}
	// The limit is audible before the rotation: a client watching events can
	// tell a throttled rung from a dead transport (2026-08-15, when it could
	// not, Responder cancelled crawling turns on that ambiguity).
	if !strings.Contains(backoff, `"target":"codex@work"`) ||
		!strings.Contains(backoff, `"next_target":"codex@backup"`) {
		t.Fatalf("backoff event = %s", backoff)
	}
}

// The all-cooling branch narrates too, so the reset the provider promised is
// on the stream a client can read, not only inside the error detail prose.
func TestAnExhaustedLadderNarratesItsBackoffBeforeFailing(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submit(t, "investigate")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	_, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err == nil {
		t.Fatal("an exhausted ladder completed the turn")
	}
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	backoffs := 0
	allLimited := ""
	for _, event := range events {
		if event.Type == session.EventProviderBackoff {
			backoffs++
			allLimited = string(event.Payload)
		}
	}
	if backoffs == 0 {
		t.Fatal("an exhausted ladder failed silently; no provider.backoff event landed")
	}
	if !strings.Contains(allLimited, `"all_limited_until"`) {
		t.Fatalf("the final backoff event carries no reset: %s", allLimited)
	}
}

// A crawling turn has to say WHICH wait it is on and how long it is. During the
// 2026-08-15 storm a throttled turn produced no events at all, so Responder's
// silent-turn deadline cancel-replayed healthy crawling turns into fresh
// sessions that inherited the same throttle; the deadline was widened 15m→45m
// as a stopgap. Restoring it needs more than "something happened": a client has
// to count the backoffs (so a redelivered event is not read as new progress)
// and read the wait off the provider's own reset — an hour here — rather than
// guess from a bounded-backoff placeholder.
func TestEachBackoffOnATurnIsNumberedAndCarriesItsWait(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submit(t, "investigate")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	if _, err := fixture.runner.Run(ctx, fixture.session, leased); err == nil {
		t.Fatal("an exhausted ladder completed the turn")
	}
	backoffs := sessionBackoffPayloads(t, fixture)
	if len(backoffs) != 2 {
		t.Fatalf("a two-rung ladder narrated %d backoffs, want one per rung: %v", len(backoffs), backoffs)
	}
	for i, payload := range backoffs {
		attempt, ok := payload["attempt"].(float64)
		if !ok || int(attempt) != i+1 {
			t.Fatalf("backoff %d is numbered %v, want %d", i, payload["attempt"], i+1)
		}
		wait, ok := payload["retry_after_seconds"].(float64)
		if !ok || wait < 3000 || wait > 3700 {
			t.Fatalf("backoff %d waits %v, want the provider's hour-long reset", i, payload["retry_after_seconds"])
		}
	}
}

// The heartbeat is a signal, so it must be silent on a turn nobody throttled —
// including the turn whose own answer quotes limit wording, which the ladder
// deliberately refuses to treat as evidence. A backoff event on a healthy turn
// would teach a client to ignore the one case it exists for.
func TestATurnThatIsNotThrottledNarratesNoBackoff(t *testing.T) {
	for name, scenario := range map[string]string{
		"a healthy turn":              "normal",
		"limit wording in the answer": "limit-prose",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSessionACPFixture(t, scenario)
			fixture.signIn(t, "codex", "backup")
			leased := fixture.submit(t, "investigate")
			ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
			if _, err := fixture.runner.Run(ctx, fixture.session, leased); err != nil {
				t.Fatal(err)
			}
			if backoffs := sessionBackoffPayloads(t, fixture); len(backoffs) != 0 {
				t.Fatalf("an unthrottled turn narrated %d backoffs: %v", len(backoffs), backoffs)
			}
		})
	}
}

// A turn crawling inside the provider CLI's own retry loop is the shape the
// 2026-08-15 storm mostly took: frames keep arriving, and not one of them is a
// tool call, a plan, or a thought. Coop's ladder never sees a limit, so it
// narrates no backoff, and before the pulse the whole turn was silent — which is
// exactly what a dead one looks like, and why Responder's silent-turn deadline
// sits at 45m instead of 15m.
func TestATurnCrawlingInsideTheProviderIsAudibleWithoutAnyToolCalls(t *testing.T) {
	fixture := newSessionACPFixture(t, "slow-stream")
	// Half the alive window per clock read, so the streamed frames themselves
	// carry the turn across window boundaries deterministically.
	fixture.runner.activityClock = steppedClock(sessionActivityAliveInterval / 2)
	leased := fixture.submit(t, "crawl")
	ctx := contextWithTurnDeadline(t)
	if _, err := fixture.runner.Run(ctx, fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	pulses := sessionAlivePayloads(t, fixture)
	if len(pulses) < 2 {
		t.Fatalf("a crawling turn produced %d pulses; a client watching it cannot tell it from a dead one", len(pulses))
	}
	// Throttled, not a per-frame ticker: the child streams sessionSlowStreamFrames
	// chunks plus its response, and the pulse must cost fewer events than that.
	if len(pulses) >= sessionSlowStreamFrames {
		t.Fatalf("the pulse fired once per frame (%d pulses); it must be bounded by its window", len(pulses))
	}
	previous := 0.0
	for i, pulse := range pulses {
		frames, ok := pulse["frames"].(float64)
		if !ok || frames <= previous {
			t.Fatalf("pulse %d counters did not advance: %v after %v", i, pulse, previous)
		}
		if bytes, _ := pulse["bytes"].(float64); bytes <= 0 {
			t.Fatalf("pulse %d counted no bytes: %v", i, pulse)
		}
		previous = frames
	}
	// A pulse is not narration: nothing here claims the model did anything.
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == session.EventToolStarted || event.Type == session.EventProviderBackoff {
			t.Fatalf("a crawling turn narrated %s, which nothing in it did", event.Type)
		}
	}
}

// An ordinary turn already says what it is doing, so it owes no pulse. One here
// would be a second line about the same second, and a client that learns the
// event is routine stops reading it as the signal it is.
func TestAnOrdinaryTurnNarratesNoPulse(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	leased := fixture.submit(t, "ordinary work")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	if pulses := sessionAlivePayloads(t, fixture); len(pulses) != 0 {
		t.Fatalf("an ordinary turn narrated %d pulses: %v", len(pulses), pulses)
	}
}

// steppedClock advances one step on every read. The alive window is a minute
// long and the frames that cross it come from a real child process, so a wall
// clock would make this test either minutes long or dependent on how loaded the
// machine is; stepping per read ties the window to the frames themselves.
func steppedClock(step time.Duration) func() time.Time {
	start := time.Now()
	var reads atomic.Int64
	return func() time.Time { return start.Add(time.Duration(reads.Add(1)) * step) }
}

// sessionAlivePayloads decodes the turn's provider.alive pulses in sequence
// order — the same bytes a client polling GET /v1/sessions/{id}/events reads.
func sessionAlivePayloads(t *testing.T, fixture *sessionACPFixture) []map[string]any {
	t.Helper()
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []map[string]any
	for _, event := range events {
		if event.Type != session.EventProviderAlive {
			continue
		}
		if event.Version != 1 {
			t.Fatalf("provider.alive version = %d, want 1", event.Version)
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("alive payload %s: %v", event.Payload, err)
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

// sessionBackoffPayloads decodes the turn's provider.backoff narration in
// sequence order — the same bytes a client polling GET /v1/sessions/{id}/events
// reads off the wire.
func sessionBackoffPayloads(t *testing.T, fixture *sessionACPFixture) []map[string]any {
	t.Helper()
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []map[string]any
	for _, event := range events {
		if event.Type != session.EventProviderBackoff {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("backoff payload %s: %v", event.Payload, err)
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

// Responder re-delivers a corrected turn on a higher rung: the rung that produced
// the answer being corrected is not the rung to correct it on. The floor has to
// apply to the FIRST delivery — a turn that spends an attempt on rung one and
// only then climbs has already spent the correction on the model being corrected.
func TestAnEscalatedTurnIsDeliveredFirstOnTheRungItNames(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submitFromRung(t, "re-deliver the correction", 1)
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnCompleted {
		t.Fatalf("escalated turn = %+v", result)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@backup" {
		t.Fatalf("escalated turn ran on %q, want the rung it named", bound.Target)
	}
	// One prompt, not two: the floor is where the turn starts, not somewhere it
	// arrives after burning an attempt on the rung below.
	methods := readSessionACPLog(t, fixture.childLog)
	want := []string{"initialize", "session/new", "session/prompt"}
	if fmt.Sprint(methods) != fmt.Sprint(want) {
		t.Fatalf("ACP methods = %v, want %v", methods, want)
	}
	// Nothing was throttled, so nothing may claim it was.
	if backoffs := sessionBackoffPayloads(t, fixture); len(backoffs) != 0 {
		t.Fatalf("an escalated turn narrated %d backoffs: %v", len(backoffs), backoffs)
	}
}

// A turn with no floor is the old turn, byte for byte: it starts on the session's
// own rung and the ladder is untouched.
func TestATurnWithoutAnEscalationFloorStartsWhereTheSessionIs(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submit(t, "ordinary turn")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	if _, err := fixture.runner.Run(ctx, fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@work" {
		t.Fatalf("an unfloored turn moved the session to %q", bound.Target)
	}
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == session.EventSessionTargetRotated {
			t.Fatalf("an unfloored turn rotated the session: %s", event.Payload)
		}
	}
}

// Two live Responder investigations stayed queued after their escalated
// Claude turns hit the weekly quota even though Codex was healthy. Omitting a
// floor did not help because the session's durable target was still Claude.
// A one-turn rewind must move the session to rung zero before any provider sees
// the prompt, and a cross-provider move must discard the foreign transcript.
func TestARewoundTurnStartsOnTheHealthyFirstRung(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "claude@work")
	fixture.signIn(t, "codex", "work")
	if _, err := fixture.store.BindNativeSession(
		context.Background(), fixture.session.ID, "native-claude",
	); err != nil {
		t.Fatal(err)
	}
	leased := fixture.submitRequest(t, session.SubmitTurnRequest{
		Prompt: "continue on the healthy fallback", RewindTarget: true,
	})
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "claude@work")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != session.TurnCompleted {
		t.Fatalf("rewound turn = %+v", result)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@work" {
		t.Fatalf("rewound turn ran on %q, want codex@work", bound.Target)
	}
	events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == session.EventSessionTargetRotated &&
			strings.Contains(string(event.Payload), `"from":"claude@work"`) &&
			strings.Contains(string(event.Payload), `"to":"codex@work"`) &&
			strings.Contains(string(event.Payload), `"native_session_reset":true`) {
			return
		}
	}
	t.Fatal("rewind did not publish a cross-provider target rotation")
}

// The floor composes with the ordinary ladder: it says where the turn starts, and
// a rate limit there still rotates UPWARD to the next free rung the way any other
// turn's would.
func TestAnEscalatedTurnStillRotatesUpwardWhenItsRungIsLimited(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited-once")
	fixture.signIn(t, "codex", "backup")
	fixture.signIn(t, "codex", "reserve")
	t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
	leased := fixture.submitFromRung(t, "escalate then rotate", 1)
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup", "codex@reserve")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err != nil {
		t.Fatal(err)
	}
	if result.AssistantMessage != "rotated answer" {
		t.Fatalf("escalated-then-rotated turn = %+v", result)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@reserve" {
		t.Fatalf("session target = %q, want the rung above the floor", bound.Target)
	}
	backoffs := sessionBackoffPayloads(t, fixture)
	if len(backoffs) != 1 {
		t.Fatalf("want one backoff for the limited floor rung, got %v", backoffs)
	}
	if backoffs[0]["target"] != "codex@backup" || backoffs[0]["next_target"] != "codex@reserve" {
		t.Fatalf("backoff did not rotate above the floor: %v", backoffs[0])
	}
}

func TestEscalatedTurnCanWrapToItsFloor(t *testing.T) {
	f := newSessionACPFixture(t, "rate-limited-once", "codex@third")
	f.signIn(t, "codex", "middle")
	t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limit"))
	leased := f.submitFromRung(t, "review on an eligible target", 1)
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@first", "codex@middle", "codex@third")
	if _, err := f.runner.Run(ctx, f.session, leased); err != nil {
		t.Fatal(err)
	}
	backoffs := sessionBackoffPayloads(t, f)
	if len(backoffs) != 1 || backoffs[0]["next_target"] != "codex@middle" {
		t.Fatalf("wrap after limit: %v", backoffs)
	}
}

// The floor is a floor, not a hint. When every rung at or above it is cooling the
// turn FAILS on the code a client retries against, because answering from the rung
// the caller escalated past is the outcome the parameter exists to prevent — and
// the failure has to name the floor, or an operator reads it as a dead ladder.
func TestAnEscalatedTurnNeverFallsBackBelowItsFloor(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submitFromRung(t, "escalate into a storm", 1)
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err == nil {
		t.Fatal("a floored turn with no free rung above the floor completed")
	}
	if result.ErrorCode != sessionACPRateLimited ||
		!strings.Contains(result.ErrorDetail, "rung 1") {
		t.Fatalf("floored exhaustion = %+v, want a rate_limited failure naming the floor", result)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@backup" {
		t.Fatalf("session fell back to %q, below the floor it was given", bound.Target)
	}
}

// "No LOWER than" — a session already above the floor stays where it is. Reading
// the parameter as "start exactly here" would demote a session that had already
// climbed, which is the same bug in the other direction.
func TestAnEscalationFloorNeverDemotesASessionAlreadyAboveIt(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal", "codex@reserve")
	fixture.signIn(t, "codex", "work")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submitFromRung(t, "already high", 1)
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup", "codex@reserve")
	if _, err := fixture.runner.Run(ctx, fixture.session, leased); err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@reserve" {
		t.Fatalf("a floor of rung 1 moved a session on rung 2 to %q", bound.Target)
	}
}

// A rung that is not on the ladder cannot be silently ignored: the turn would run
// on the rung the caller escalated past and read as an honored escalation. The
// service refuses the index at admission; this is the same refusal at the far end.
func TestAnEscalationFloorOffTheLadderFailsTheTurnPlainly(t *testing.T) {
	for name, ladderRungs := range map[string][]string{
		"beyond the ladder": {"codex@work", "codex@backup"},
		"no ladder at all":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSessionACPFixture(t, "normal")
			fixture.signIn(t, "codex", "backup")
			leased := fixture.submitFromRung(t, "escalate off the end", 3)
			ctx := ladderContext(t, contextWithTurnDeadline(t), ladderRungs...)
			result, err := fixture.runner.Run(ctx, fixture.session, leased)
			if err == nil {
				t.Fatal("a turn floored above the ladder completed anyway")
			}
			if result.ErrorCode != sessionACPInvalidTarget ||
				!strings.Contains(result.ErrorDetail, "rung 3") {
				t.Fatalf("off-ladder floor = %+v, want an invalid_session_target naming the rung", result)
			}
		})
	}
}

func TestSessionTurnRunnerFailsTheTurnWhenEveryRungIsRateLimited(t *testing.T) {
	fixture := newSessionACPFixture(t, "rate-limited")
	fixture.signIn(t, "codex", "backup")
	leased := fixture.submit(t, "investigate")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if err == nil {
		t.Fatal("an exhausted ladder completed the turn")
	}
	// A queued turn does not wait out the reset — it fails on a code the client retries against.
	if result.ErrorCode != sessionACPRateLimited ||
		!strings.Contains(result.ErrorDetail, "every target in the policy ladder is rate limited until") {
		t.Fatalf("exhausted ladder turn = %+v", result)
	}
}

func TestSessionTurnRunnerRotatesOnlyOnAProvenRateLimit(t *testing.T) {
	for name, scenario := range map[string]string{
		// The rules card is explicit that a false positive must not hand work to another
		// provider: limit wording inside the model's own answer is not evidence of a limit.
		"assistant prose": "limit-prose",
		// A rejection that is not a limit surfaces, so a human fixes the real cause.
		"rejected request": "initialize-fail",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSessionACPFixture(t, scenario)
			fixture.signIn(t, "codex", "backup")
			leased := fixture.submit(t, "investigate")
			ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
			result, runErr := fixture.runner.Run(ctx, fixture.session, leased)
			if scenario == "limit-prose" {
				if runErr != nil || result.State != session.TurnCompleted || result.AssistantMessage != "the runbook says: Claude AI usage limit reached|2000000000" {
					t.Fatalf("prose did not complete normally: %+v, %v", result, runErr)
				}
			} else if runErr == nil || !strings.Contains(runErr.Error(), "ACP request was rejected") || !strings.Contains(runErr.Error(), "initialize failed") {
				t.Fatalf("rejected initialize changed failure: %+v, %v", result, runErr)
			}
			bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if bound.Target != "codex@work" {
				t.Fatalf("%s rotated the ladder to %q", name, bound.Target)
			}
		})
	}
}

// agy reports a failed turn as the last message chunk and then ends the turn normally. That report is
// a failure, not the reply: a limit moves to the next target and any other failure fails the turn.
func TestAFailureAntigravityReportsAsTextIsNotTheAnswer(t *testing.T) {
	const quota = "⚠ agent executor error: generating and executing: Error 429, Message: Resource has been exhausted (e.g. check quota)., Status: 429 Too Many Requests, Details: [RESOURCE_EXHAUSTED]"
	run := func(t *testing.T, chunks string) (*sessionACPFixture, session.Turn, error) {
		fixture := newSessionACPFixture(t, "text-failure-once", "antigravity@work")
		fixture.signIn(t, "antigravity", "backup")
		t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
		t.Setenv("COOP_TEST_SESSION_TEXT_FAILURE", chunks)
		leased := fixture.submit(t, "investigate")
		ctx := ladderContext(t, contextWithTurnDeadline(t), "antigravity@work", "antigravity@backup")
		result, err := fixture.runner.Run(ctx, fixture.session, leased)
		return fixture, result, err
	}
	for name, chunks := range map[string]string{"alone": quota, "after partial work": "Looking into it.\n|" + quota} {
		t.Run("usage limit "+name, func(t *testing.T) {
			fixture, result, err := run(t, chunks)
			if err != nil || result.State != session.TurnCompleted || result.AssistantMessage != "rotated answer" {
				t.Fatalf("limited turn = %+v, %v; want the next account's answer", result, err)
			}
			bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
			if err != nil || bound.Target != "antigravity@backup" {
				t.Fatalf("session target = %q, %v; want antigravity@backup", bound.Target, err)
			}
		})
	}
	for name, detail := range map[string]string{
		"refused login": "API key not valid. Please pass a valid API key., Status: INVALID_ARGUMENT",
		"other failure": "Error 403, Message: native route refused",
	} {
		t.Run(name, func(t *testing.T) {
			_, result, err := run(t, "⚠ agent executor error: "+detail)
			if err == nil || result.State != session.TurnFailed || !strings.Contains(result.ErrorDetail, detail) {
				t.Fatalf("failed turn = %+v, %v; want a failure naming %q", result, err, detail)
			}
		})
	}
	t.Run("an answer that quotes one", func(t *testing.T) {
		_, result, err := run(t, "The log says: |"+quota+"| so wait.")
		if err != nil || result.State != session.TurnCompleted || !strings.HasSuffix(result.AssistantMessage, "so wait.") {
			t.Fatalf("quoting turn = %+v, %v; want it completed", result, err)
		}
	})
}

// The updates here are agy 1.6.5's own, recorded against a scripted Gemini API. An answer whose last
// chunk is the marker line is the reply, on the same account; the same line from agy itself is not.
func TestAnAntigravityAnswerThatEndsWithTheErrorMarkerIsTheAnswer(t *testing.T) {
	const marker = "⚠ agent executor error: RESOURCE_EXHAUSTED"
	for _, test := range []struct{ capture, answer, target string }{
		{"answer-only", marker, "antigravity@work"},
		{"answer-split", "Here is the line.\n" + marker, "antigravity@work"},
		{"answer-after-tool", "Running it.\n\n\n" + marker, "antigravity@work"},
		{"error-429", "rotated answer", "antigravity@backup"},
		{"error-429-after-tool", "rotated answer", "antigravity@backup"},
		{"error-429-after-partial-answer", "rotated answer", "antigravity@backup"},
		{"error-403", "", "antigravity@work"},
	} {
		t.Run(test.capture, func(t *testing.T) {
			capture, err := filepath.Abs(filepath.Join("..", "agent", "testdata", "antigravity-acp", test.capture+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			fixture := newSessionACPFixture(t, "text-failure-once", "antigravity@work")
			fixture.signIn(t, "antigravity", "backup")
			t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
			t.Setenv("COOP_TEST_SESSION_CAPTURE", capture)
			leased := fixture.submit(t, "investigate")
			ctx := ladderContext(t, contextWithTurnDeadline(t), "antigravity@work", "antigravity@backup")
			result, err := fixture.runner.Run(ctx, fixture.session, leased)
			if test.answer == "" {
				if err == nil || result.State != session.TurnFailed || !strings.Contains(result.ErrorDetail, "native route refused") {
					t.Fatalf("failed turn = %+v, %v; want agy's own failure", result, err)
				}
			} else if err != nil || result.State != session.TurnCompleted || result.AssistantMessage != test.answer {
				t.Fatalf("turn = %+v, %v; want the answer %q", result, err, test.answer)
			}
			bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
			if err != nil || bound.Target != test.target {
				t.Fatalf("session target = %q, %v; want %s", bound.Target, err, test.target)
			}
		})
	}
}

func TestSessionTurnRunnerReusesWarmACPProcessAcrossTurns(t *testing.T) {
	fixture := newSessionACPFixture(t, "require-target", "codex:gpt-6.1-sol/xhigh@work")
	warmContext := func() context.Context {
		return context.WithValue(contextWithTurnDeadline(t), sessionWarmIdleTimeoutContextKey{}, time.Minute)
	}
	first := fixture.submitWithTools(t, "first warm prompt")
	if _, err := fixture.runner.Run(warmContext(), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	if got, want := readFile(t, fixture.envLog), "run="+sessionWarmRunID(fixture.session.ID); !strings.Contains(got, want) {
		t.Fatalf("cold-to-warm ACP run identity = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(fixture.private, "mcp.json")); err != nil {
		t.Fatalf("warm MCP projection was not retained: %v", err)
	}
	if pathExists(filepath.Join(fixture.private, "codex", "credentials")) || pathExists(filepath.Join(fixture.private, "codex", "profiles", "work", "auth.json")) {
		t.Fatal("warm child acquired a copied account authority")
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	second := fixture.submitWithTools(t, "second warm prompt")
	if _, err := fixture.runner.Run(warmContext(), fixture.session, second); err != nil {
		t.Fatal(err)
	}
	if got, want := readSessionACPLog(t, fixture.childLog), []string{
		"initialize", "session/new", "session/set_config_option", "session/set_config_option", "session/prompt", "session/prompt",
	}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("warm ACP methods = %v, want %v", got, want)
	}
	if got := strings.Count(strings.TrimSpace(readFile(t, fixture.envLog)), "\n") + 1; got != 1 {
		t.Fatalf("warm ACP child starts = %d, want 1", got)
	}
	if err := fixture.runner.CloseWarmSessions(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fixture.private, "codex", "profiles", "work", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("warm credential remains after shutdown: %v", err)
	}
}

// Two fresh Responder checks on 2026-09-09 lost every state tool after quota
// failover. The semantic retry restored the turn binding and worked, hiding
// the host defect behind a mandatory model correction on every fresh session.
func TestTurnStateToolsSurviveEveryTargetRotation(t *testing.T) {
	for _, test := range []struct {
		name, scenario, initial, wantTarget string
		floor                               int
		rewind                              bool
		targets                             []string
		wantLoads                           int
	}{
		{name: "quota failover", scenario: "rate-limited-once", initial: "codex@work", wantTarget: "codex@backup", wantLoads: 1},
		{name: "quota model failover", scenario: "rate-limited-once", initial: "codex:gpt-5.6-sol/medium@work", wantTarget: "codex:gpt-5.6-terra/high@work",
			targets: []string{"codex:gpt-5.6-sol/medium@work", "codex:gpt-5.6-terra/high@work"}, wantLoads: 1},
		{name: "quota provider failover", scenario: "rate-limited-once", initial: "codex:gpt-5.6-sol/medium@work", wantTarget: "claude:claude-opus-4-6/high@backup",
			targets: []string{"codex:gpt-5.6-sol/medium@work", "claude:claude-opus-4-6/high@backup"}},
		{name: "escalation floor", scenario: "normal", initial: "codex@work", wantTarget: "codex@backup", floor: 1},
		{name: "explicit failback", scenario: "normal", initial: "codex@backup", wantTarget: "codex@work", rewind: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSessionACPFixture(t, test.scenario, test.initial)
			targets := test.targets
			if len(targets) == 0 {
				targets = []string{"codex@work", "codex@backup"}
			}
			for _, target := range targets {
				writeSessionTestCredential(t, fixture.source, target)
			}
			var commands []string
			command := fixture.runner.command
			fixture.runner.command = func(executable string, args ...string) *exec.Cmd {
				commands = append(commands, strings.Join(args, " "))
				return command(executable, args...)
			}
			t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
			binding := &session.ControllerTools{
				Endpoint: "https://responder.example/v1/state-tools/mcp",
				Token:    strings.Repeat("a", 48),
			}
			const note = "inspection notes"
			const image = "\x89PNG\r\n\x1a\nimage"
			turn := fixture.submitRequest(t, session.SubmitTurnRequest{
				Prompt: "read available automations", ControllerTools: binding,
				MinTargetIndex: test.floor, RewindTarget: test.rewind,
				Artifacts: []session.InputArtifact{
					{Name: "notes.txt", MediaType: "text/plain", SHA256: sha256Hex(note), Data: []byte(note)},
					{Name: "image.png", MediaType: "image/png", SHA256: sha256Hex(image), Data: []byte(image)},
				},
			})
			ctx := ladderContext(t, contextWithTurnDeadline(t), targets...)
			ctx = context.WithValue(ctx, sessionWarmIdleTimeoutContextKey{}, time.Minute)
			t.Cleanup(func() { _ = fixture.runner.CloseWarmSessions() })
			result, err := fixture.runner.Run(ctx, fixture.session, turn)
			if err != nil || result.State != session.TurnCompleted {
				t.Fatalf("rotated turn failed: state=%s, err=%v", result.State, err)
			}
			wire := readFile(t, fixture.childLog)
			sends := strings.Count(wire, `"method":"session/prompt"`)
			if sends == 0 || strings.Count(wire, "attached-file name=") != sends || strings.Count(wire, base64.StdEncoding.EncodeToString([]byte(image))) != sends {
				t.Fatal("a rotated prompt lost the text attachment or image")
			}
			projectedEnv := readFile(t, filepath.Join(fixture.private, "env"))
			if !strings.Contains(projectedEnv, mcp.ControllerToolsTokenEnv+"="+binding.Token+"\n") {
				t.Fatal("target rotation dropped the active turn's state-tool credential")
			}
			projectedMCP := readFile(t, filepath.Join(fixture.private, "mcp.json"))
			if !strings.Contains(projectedMCP, binding.Endpoint) || strings.Contains(projectedMCP, binding.Token) {
				t.Fatal("target rotation lost the state-tool server or leaked its credential into MCP config")
			}
			stored, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
			if err != nil || stored.Target != test.wantTarget {
				t.Fatalf("rotated target=%q, want %q, err=%v", stored.Target, test.wantTarget, err)
			}
			if stored.ControllerTools != nil {
				t.Fatal("turn-scoped capability was widened into a persisted session binding")
			}
			if test.scenario == "rate-limited-once" {
				want := []string{"fork fork acp " + test.initial, "fork fork acp " + test.wantTarget}
				if fmt.Sprint(commands) != fmt.Sprint(want) {
					t.Fatalf("fallback child commands = %v, want %v", commands, want)
				}
				methods := readSessionACPLog(t, fixture.childLog)
				if loads, news := countStrings(methods, "session/load"), countStrings(methods, "session/new"); loads != test.wantLoads || news != 2-test.wantLoads {
					t.Fatalf("fallback session loads=%d new=%d, want %d/%d; methods=%v", loads, news, test.wantLoads, 2-test.wantLoads, methods)
				}
			}
		})
	}
}

func TestSessionTurnRunnerReplacesWarmACPProcessWhenTurnControllerToolsChanges(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	warmContext := func() context.Context {
		return context.WithValue(contextWithTurnDeadline(t), sessionWarmIdleTimeoutContextKey{}, time.Minute)
	}
	firstBinding := &session.ControllerTools{
		Endpoint: "https://responder.example/v1/state-tools/mcp",
		Token:    strings.Repeat("a", 48),
	}
	secondBinding := &session.ControllerTools{
		Endpoint: firstBinding.Endpoint,
		Token:    strings.Repeat("b", 48),
	}
	first := fixture.submitRequest(t, session.SubmitTurnRequest{
		Prompt:          "first bound prompt",
		ControllerTools: firstBinding,
	})
	if _, err := fixture.runner.Run(warmContext(), fixture.session, first); err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	second := fixture.submitRequest(t, session.SubmitTurnRequest{
		Prompt:          "second bound prompt",
		ControllerTools: secondBinding,
	})
	if _, err := fixture.runner.Run(warmContext(), fixture.session, second); err != nil {
		t.Fatal(err)
	}
	if got, want := readSessionACPLog(t, fixture.childLog), []string{
		"initialize", "session/new", "session/prompt",
		"initialize", "session/load", "session/prompt",
	}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("turn-bound ACP methods = %v, want %v", got, want)
	}
	if got := strings.Count(strings.TrimSpace(readFile(t, fixture.envLog)), "\n") + 1; got != 2 {
		t.Fatalf("turn-bound ACP child starts = %d, want 2", got)
	}
	projected := readFile(t, filepath.Join(fixture.private, "env"))
	if !strings.Contains(projected, mcp.ControllerToolsTokenEnv+"="+secondBinding.Token+"\n") ||
		strings.Contains(projected, firstBinding.Token) {
		t.Fatalf("replacement turn binding = %q", projected)
	}
}

func TestSessionTurnRunnerPersistsBorrowedWarmRuntimeUntilCleanupRetry(t *testing.T) {
	fixture := newSessionACPFixture(t, "hang")
	if err := fixture.runner.PrepareSession(contextWithTurnDeadline(t), fixture.session, time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "1")
	turn := fixture.submit(t, "borrow warm runtime")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	result, err := fixture.runner.Run(context.WithValue(ctx, sessionWarmIdleTimeoutContextKey{}, time.Minute), fixture.session, turn)
	if err == nil || result.State != session.TurnFailed {
		t.Fatalf("failed warm turn = %+v, err=%v", result, err)
	}
	stored, getErr := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	wantRunID := sessionWarmRunID(fixture.session.ID)
	if getErr != nil || stored.RuntimeRunID != wantRunID {
		t.Fatalf("warm runtime cleanup receipt = %q, want %q, err=%v", stored.RuntimeRunID, wantRunID, getErr)
	}

	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "")
	if err := fixture.runner.CleanupSession(context.Background(), fixture.session); err != nil {
		t.Fatalf("retry exact warm runtime cleanup: %v", err)
	}
	stored, getErr = fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if getErr != nil || stored.RuntimeRunID != "" {
		t.Fatalf("warm runtime receipt after retry = %q, err=%v", stored.RuntimeRunID, getErr)
	}
}

func TestSessionTurnRunnerPreparesAndExpiresWarmExecution(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	command := fixture.runner.command
	fixture.runner.command = func(name string, args ...string) *exec.Cmd {
		if _, err := os.Stat(filepath.Join(fixture.private, "defaults")); err != nil {
			t.Fatalf("private projection was not created before startup: %v", err)
		}
		// Hold startup past the requested idle interval. Idle time belongs to
		// the parked process, not to setup or a synthetic portable-token budget.
		<-time.After(500 * time.Millisecond)
		return command(name, args...)
	}
	t.Cleanup(func() { _ = fixture.runner.CloseWarmSessions() })
	if err := fixture.runner.PrepareSession(contextWithTurnDeadline(t), fixture.session, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.NativeSessionID != "" {
		t.Fatalf("preparation consumed durable native identity: %q", bound.NativeSessionID)
	}
	if got, want := readSessionACPLog(t, fixture.childLog), []string{"initialize", "session/new"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("prepared ACP methods = %v, want %v", got, want)
	}
	// Canonical credentials never enter this projection. Defaults is created
	// during setup and removed only when the warm runtime is actually cleaned.
	wait.For(t, "warm execution expiry removing its private projection", func() bool {
		_, err := os.Stat(filepath.Join(fixture.private, "defaults"))
		return os.IsNotExist(err)
	})
}

func TestSessionTurnRunnerPreparedProcessHandlesFirstPromptWithoutRestart(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	t.Cleanup(func() { _ = fixture.runner.CloseWarmSessions() })
	if err := fixture.runner.PrepareSession(contextWithTurnDeadline(t), fixture.session, time.Minute); err != nil {
		t.Fatal(err)
	}
	turn := fixture.submit(t, "use the prepared process")
	ctx := context.WithValue(contextWithTurnDeadline(t), sessionWarmIdleTimeoutContextKey{}, time.Minute)
	if _, err := fixture.runner.Run(ctx, fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	if got, want := readSessionACPLog(t, fixture.childLog), []string{
		"initialize", "session/new", "session/prompt",
	}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("prepared first-turn methods = %v, want %v", got, want)
	}
	if got := strings.Count(strings.TrimSpace(readFile(t, fixture.envLog)), "\n") + 1; got != 1 {
		t.Fatalf("prepared ACP child starts = %d, want 1", got)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.NativeSessionID != "native-1" {
		t.Fatalf("first prompt native session = %q, want native-1", bound.NativeSessionID)
	}
}

func TestSessionTurnRunnerKeepsWarmthWithContinuousCanonicalRenewal(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	writeSessionTestCredential(t, fixture.source, "codex@work", time.Now().Add(30*time.Minute))
	turn := fixture.submit(t, "do not trade correctness for warmth")
	ctx := context.WithValue(contextWithTurnDeadline(t), sessionWarmIdleTimeoutContextKey{}, time.Hour)
	if _, err := fixture.runner.Run(ctx, fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	if !fixture.runner.WarmSessionReady(fixture.session) {
		t.Fatal("renewable canonical authority unnecessarily disabled warmth")
	}
	t.Cleanup(func() { _ = fixture.runner.CloseWarmSessions() })
	if _, err := os.Stat(filepath.Join(fixture.private, "codex", "profiles", "work", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("cold fallback credential remains: %v", err)
	}
}

func TestSessionTurnRunnerParksAfterTurnOutlastsIdleInterval(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	t.Cleanup(func() { _ = fixture.runner.CloseWarmSessions() })
	service := &Service{store: fixture.store, runner: fixture.runner,
		runtimeLocks: make(map[string]*sessionOperationLock), runtimeCleanupDone: make(map[string]runtimeCleanupStamp)}
	fixture.runner.service = service
	service.reserveRuntimeSlot(fixture.session.ID)
	// Keep expiry cleanup behind the existing runtime lock. The post-parking
	// receipt writes may outlast idle time, but cannot erase proof of parking.
	unlock := service.lockSessionRuntime(fixture.session.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	// Hold the protocol's activity clock during the turn, before parking.
	// A completed model turn must not consume its subsequent idle interval.
	var once sync.Once
	fixture.runner.activityClock = func() time.Time {
		once.Do(func() { <-time.After(2 * time.Second) })
		return time.Now()
	}
	turn := fixture.submit(t, "retain the completed process")
	ctx := context.WithValue(contextWithTurnDeadline(t), sessionWarmIdleTimeoutContextKey{}, time.Second)
	if _, err := fixture.runner.Run(ctx, fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	fixture.runner.warmMu.Lock()
	parked := fixture.runner.warm[fixture.session.ID] != nil
	fixture.runner.warmMu.Unlock()
	if !parked {
		t.Fatal("completed turn consumed its subsequent idle interval")
	}
	unlock()
	unlock = nil
	if err := fixture.runner.CloseWarmSessions(); err != nil {
		t.Fatal(err)
	}
	// An already-fired expirer may own cleanup after dropping the warm entry.
	wait.For(t, "completed warm projection cleanup", func() bool {
		_, err := os.Stat(filepath.Join(fixture.private, "defaults"))
		return os.IsNotExist(err)
	})
}

func TestSessionTurnRunnerSendsDurableImageArtifact(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	data := []byte("\x89PNG\r\n\x1a\nimage")
	digest := sha256.Sum256(data)
	turn := fixture.submitArtifacts(t, "inspect screenshot", []session.InputArtifact{{
		Name: "bug.png", MediaType: "image/png",
		SHA256: hex.EncodeToString(digest[:]), Data: data,
	}})
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	wire := readFile(t, fixture.childLog)
	if !strings.Contains(wire, `"type":"image"`) ||
		!strings.Contains(wire, `"mimeType":"image/png"`) ||
		!strings.Contains(wire, base64.StdEncoding.EncodeToString(data)) {
		t.Fatalf("ACP image prompt was not projected: %q", wire)
	}
}

func TestSessionTurnRunnerCapturesGeneratedImageOutsideTranscript(t *testing.T) {
	fixture := newSessionACPFixture(t, "image-output")
	turn := fixture.submit(t, "generate a chart")
	// This fixture moves more than 4 MiB through base64 JSON and SQLite. The
	// shared fixture guard still bounds hangs without treating package-parallel
	// race-detector load as a correctness failure.
	completed, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed.OutputArtifacts) != 1 {
		t.Fatalf("output artifacts = %+v", completed.OutputArtifacts)
	}
	artifact := completed.OutputArtifacts[0]
	if artifact.MediaType != "image/png" || artifact.Bytes <= sessionACPTranscriptLimit || len(artifact.Data) != 0 {
		t.Fatalf("output artifact metadata = %+v", artifact)
	}
	got, err := fixture.store.GetOutputArtifact(context.Background(), fixture.session.ID, turn.ID, artifact.ID)
	if err != nil || int64(len(got.Data)) != artifact.Bytes {
		t.Fatalf("stored output artifact bytes=%d err=%v", len(got.Data), err)
	}
}

func TestSessionTurnRunnerCapturesGeneratedImageFromToolUpdate(t *testing.T) {
	fixture := newSessionACPFixture(t, "tool-image-output")
	turn := fixture.submit(t, "generate a chart with an image tool")
	completed, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed.OutputArtifacts) != 1 || completed.OutputArtifacts[0].Name != "generated-1.png" {
		t.Fatalf("output artifacts = %+v", completed.OutputArtifacts)
	}
	artifact, err := fixture.store.GetOutputArtifact(
		context.Background(), fixture.session.ID, turn.ID, completed.OutputArtifacts[0].ID,
	)
	if err != nil || len(artifact.Data) <= sessionACPTranscriptLimit {
		t.Fatalf("stored tool image bytes=%d err=%v", len(artifact.Data), err)
	}
}

func TestSessionTurnRunnerStreamsLargeToolOutputWithoutAbortingTurn(t *testing.T) {
	fixture := newSessionACPFixture(t, "large-tool-output")
	turn := fixture.submit(t, "investigate all relevant evidence")
	completed, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatal(err)
	}
	if completed.AssistantMessage != "investigation complete" {
		t.Fatalf("assistant message = %q", completed.AssistantMessage)
	}
}

func TestSessionTurnRunnerRejectsLoadFailureAndBindsConflicts(t *testing.T) {
	fixture := newSessionACPFixture(t, "load-fail")
	bound, err := fixture.store.BindNativeSession(context.Background(), fixture.session.ID, "native-existing")
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = bound
	turn := fixture.submit(t, "load exactly this")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn); err == nil {
		t.Fatal("failed session/load unexpectedly succeeded")
	}
	got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != session.TurnFailed || got.ErrorCode != sessionACPProtocolError {
		t.Fatalf("failed load turn = %+v", got)
	}
	// The adapter's own reason has to survive to the turn. Without it every
	// rejection reads the same, and an operator cannot tell a spent quota from a
	// retired model from a revoked login.
	if got.ErrorDetail != "ACP request was rejected: load failed" {
		t.Fatalf("rejection lost the adapter's reason: %q", got.ErrorDetail)
	}
	if _, err := fixture.store.BindNativeSession(context.Background(), fixture.session.ID, "another"); session.CodeOf(err) != session.CodeNativeSessionConflict {
		t.Fatalf("native binding conflict = %v", err)
	}
}

func TestSessionTurnRunnerPreservesInitializeFailure(t *testing.T) {
	fixture := newSessionACPFixture(t, "initialize-fail")
	turn := fixture.submit(t, "initialize failure")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn); err == nil {
		t.Fatal("initialize failure unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "send-intent checkpoint") || !strings.Contains(err.Error(), "ACP request was rejected") {
		t.Fatalf("initialize failure was relabeled: %v", err)
	}
}

func TestSessionTurnRunnerReportsSafeChildLaunchDiagnostic(t *testing.T) {
	for _, scenario := range []string{"missing-image", "missing-image-stdout-first"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newSessionACPFixture(t, scenario)
			turn := fixture.submit(t, "launch failure")
			_, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
			if err == nil || !strings.Contains(err.Error(), "co:op box image is not built; run 'coop build'") {
				t.Fatalf("missing image failure = %v", err)
			}
			got, getErr := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if got.State != session.TurnFailed || got.ErrorCode != sessionACPProcessError ||
				!strings.Contains(got.ErrorDetail, "co:op box image is not built") {
				t.Fatalf("missing image turn = %+v", got)
			}
		})
	}
}

// A child that fails fast can exit before the session writes its first frame. On a loaded host
// (2026-10-16) the missing-image turn then said "ACP frame could not be written" instead of the
// guidance. Waiting for the exit before the session speaks makes that order certain: cmd.Wait has
// then also closed the session's end of the child's stdin, so the first write must fail.
func TestSessionACPChildExitBeforeFirstFrameKeepsLaunchDiagnostic(t *testing.T) {
	fixture := newSessionACPFixture(t, "missing-image")
	turn := fixture.submit(t, "launch failure")
	ctx := contextWithTurnDeadline(t)
	process, err := fixture.runner.startChildWithRunID(ctx, fixture.session, sessionTurnRunID(fixture.session.ID, turn.ID), fixture.private)
	if err != nil {
		t.Fatal(err)
	}
	defer process.stop()
	timer := time.NewTimer(wait.Deadline)
	defer timer.Stop()
	select {
	case <-process.waitDone:
	case <-timer.C:
		t.Fatalf("missing-image child did not exit within %s", wait.Deadline)
	}
	_, _, _, _, err = fixture.runner.runACP(ctx, process, fixture.session, turn, turn.Prompt, false)
	var failure *sessionACPFailure
	if !errors.As(err, &failure) || failure.code != sessionACPProcessError ||
		!strings.Contains(failure.detail, "co:op box image is not built; run 'coop build'") {
		t.Fatalf("first frame to an exited child = %v", err)
	}
}

func TestSessionACPProcessDrainsStdoutAfterExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", `printf '%s\n' '{"frame":1}' '{"frame":2}' '{"frame":3}'`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process, err := startSessionACPProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := process.stop(); err != nil {
			t.Errorf("stop ACP process: %v", err)
		}
	})
	if cap(process.frames) != 1 {
		t.Fatalf("ACP frame buffer capacity = %d, want 1", cap(process.frames))
	}
	timer := time.NewTimer(wait.Deadline)
	defer timer.Stop()
	select {
	case <-process.waitDone:
	case <-timer.C:
		t.Fatalf("ACP child did not exit within %s", wait.Deadline)
	}
	timer.Stop()

	for _, want := range []string{`{"frame":1}`, `{"frame":2}`, `{"frame":3}`} {
		timer := time.NewTimer(wait.Deadline)
		select {
		case frame := <-process.frames:
			timer.Stop()
			if frame.err != nil || string(frame.line) != want {
				t.Fatalf("ACP frame = %q, %v; want %q", frame.line, frame.err, want)
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for ACP frame %s", want)
		}
	}

	timer = time.NewTimer(wait.Deadline)
	defer timer.Stop()
	select {
	case frame := <-process.frames:
		if len(frame.line) != 0 || !errors.Is(frame.err, io.EOF) {
			t.Fatalf("ACP end frame = %q, %v; want EOF", frame.line, frame.err)
		}
	case <-timer.C:
		t.Fatalf("timed out waiting for ACP stdout EOF")
	}
}

func TestSessionACPStopKeepsStdoutDuringGrace(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	cleanup := filepath.Join(dir, "cleanup")
	cmd := exec.Command("sh", "-c", `
		printf '%s\n' '{"frame":1}' '{"frame":2}' '{"frame":3}'
		: > "$1"
		while IFS= read -r line; do :; done
		printf '%s\n' '{"frame":4}' && : > "$2"
	`, "fixture", ready, cleanup)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process, err := startSessionACPProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	process.stopGrace = time.Second
	t.Cleanup(func() {
		if err := process.stop(); err != nil {
			t.Errorf("stop ACP process: %v", err)
		}
	})
	if cap(process.frames) != 1 {
		t.Fatalf("ACP frame buffer capacity = %d, want 1", cap(process.frames))
	}
	wait.ForFile(t, ready)

	if err := process.stop(); err != nil {
		t.Fatalf("stop ACP process: %v", err)
	}
	if _, err := os.Stat(cleanup); err != nil {
		t.Fatalf("graceful child cleanup marker: %v", err)
	}
}

func TestSessionACPChildClosedFailureWaitsForExitStderr(t *testing.T) {
	process := &sessionACPProcess{stderr: &sessionACPStderr{}, waitDone: make(chan struct{})}
	go func() {
		_, _ = process.stderr.Write([]byte("image \"coop-box\" not built - run 'coop build'\n"))
		close(process.waitDone)
	}()
	if err := sessionACPChildClosedFailure(process); !strings.Contains(err.Error(), "co:op box image is not built; run 'coop build'") {
		t.Fatalf("exit diagnostic was lost before stderr collection: %v", err)
	}
}

// Six model processes closed about 17 s into their turns on 2026-10-12 with no usage and no
// events, and nothing on record said why. The failure now says how the child ended and what kind
// of thing it printed, never what it printed, and identical exits share one shape.
func TestSessionACPChildClosedFailureDescribesStderrWithoutExposingIt(t *testing.T) {
	failure := func(stderr string) string {
		process := &sessionACPProcess{stderr: &sessionACPStderr{}, waitDone: make(chan struct{})}
		_, _ = process.stderr.Write([]byte(stderr))
		close(process.waitDone)
		return sessionACPChildClosedFailure(process).Error()
	}
	shape := regexp.MustCompile(`shape ([0-9a-f]{12})`)
	shapeOf := func(detail string) string {
		match := shape.FindStringSubmatch(detail)
		if match == nil {
			t.Fatalf("exit detail has no shape: %q", detail)
		}
		return match[1]
	}

	first := failure("2026-10-12T04:29:01Z request 7f3a9c failed: 429 Too Many Requests (bearer sk-live-5501)\nretrying in 30s\n")
	for _, want := range []string{"ACP child closed before its response (", "stderr 2 lines, 104 bytes", "mentions rate limit"} {
		if !strings.Contains(first, want) {
			t.Fatalf("exit detail %q lacks %q", first, want)
		}
	}
	for _, secret := range []string{"sk-live", "Too Many", "bearer", "7f3a9c", "retrying"} {
		if strings.Contains(first, secret) {
			t.Fatalf("exit detail exposed stderr text %q: %q", secret, first)
		}
	}

	again := failure("2026-10-12T05:54:17Z request 0b21de failed: 429 Too Many Requests (bearer sk-live-8812)\nretrying in 30s\n")
	if shapeOf(again) != shapeOf(first) {
		t.Fatalf("one cause got two shapes: %q and %q", first, again)
	}
	if crash := failure("panic: runtime error: invalid memory address\n"); shapeOf(crash) == shapeOf(first) ||
		!strings.Contains(crash, "mentions crash") {
		t.Fatalf("a different exit was not told apart: %q", crash)
	}
	if silent := failure(""); !strings.Contains(silent, "no stderr") {
		t.Fatalf("a silent exit = %q", silent)
	}
}

func TestSafeSessionACPExitDetailSuppressesArbitraryStderr(t *testing.T) {
	stderr := "provider failed with bearer secret-token and internal stack trace"
	if got := safeSessionACPExitDetail(stderr); got != "" {
		t.Fatalf("unsafe child diagnostic was exposed: %q", got)
	}
}

func TestSessionTurnRunnerPermissionAndUnknownRequests(t *testing.T) {
	fixture := newSessionACPFixture(t, "requests")
	turn := fixture.submit(t, "permission prompt")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, fixture.childLog)
	if !strings.Contains(log, `-32601`) || !strings.Contains(log, `"optionId":"always"`) {
		t.Fatalf("permission/request replies = %q", log)
	}
}

func TestSessionTurnRunnerBoundsFramesStderrAndCancellation(t *testing.T) {
	for _, scenario := range []string{"malformed", "oversized", "hang", "hang-delayed-read"} {
		t.Run(scenario, func(t *testing.T) {
			hangs := strings.HasPrefix(scenario, "hang")
			fixture := newSessionACPFixture(t, scenario)
			turn := fixture.submit(t, "bounded prompt")
			ctx := contextWithTurnDeadline(t)
			if hangs {
				ctx = hangTimeout(t, fixture.childLog, 100*time.Millisecond)
			}
			if _, err := fixture.runner.Run(ctx, fixture.session, turn); err == nil {
				t.Fatal("bounded failure unexpectedly succeeded")
			}
			got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != session.TurnFailed {
				t.Fatalf("turn state = %s, want failed", got.State)
			}
			wantCode := sessionACPProtocolError
			if hangs {
				wantCode = sessionACPTimeoutError
			}
			if got.ErrorCode != wantCode {
				t.Fatalf("turn error code = %s, want %s", got.ErrorCode, wantCode)
			}
			if want := "turn deadline exceeded while waiting for the agent to answer session/prompt"; hangs && got.ErrorDetail != want {
				t.Fatalf("turn error detail = %q, want %q", got.ErrorDetail, want)
			}
			if _, err := os.Stat(filepath.Join(fixture.private, "codex", "profiles", "work", "auth.json")); !os.IsNotExist(err) {
				t.Fatalf("projected credential remains after %s: %v", scenario, err)
			}
			if got := readFile(t, fixture.runtimeLog); !strings.Contains(got, "coop.run") {
				t.Fatalf("cleanup label missing after %s: %q", scenario, got)
			}
			if hangs {
				if got := readFile(t, fixture.childLog); !strings.Contains(got, `"method":"session/cancel"`) {
					t.Fatalf("ACP cancellation notification missing: %q", got)
				}
			}
		})
	}
}

// A blocked prompt write must be distinguishable from an unanswered prompt.
func TestTurnDeadlineWhileSendingNamesTheSend(t *testing.T) {
	fixture := newSessionACPFixture(t, "unread-prompt")
	// Larger than any pipe buffer, under the prompt limit; submit keys a turn by its prompt.
	sess, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.SubmitTurn(context.Background(), "turn-unread-prompt", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: strings.Repeat("x", 192<<10),
	}); err != nil {
		t.Fatal(err)
	}
	turn, ok, err := fixture.store.LeaseNextTurn(context.Background(), sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %v, %v", turn, err)
	}
	ctx := hangTimeout(t, fixture.childLog, 100*time.Millisecond)
	if _, err := fixture.runner.Run(ctx, fixture.session, turn); err == nil {
		t.Fatal("a prompt the agent stopped reading was delivered")
	}
	got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "turn deadline exceeded while sending session/prompt to the agent"; got.ErrorCode != sessionACPTimeoutError || got.ErrorDetail != want {
		t.Fatalf("turn error = %s %q, want %s %q", got.ErrorCode, got.ErrorDetail, sessionACPTimeoutError, want)
	}
}

func TestSessionACPInterruptedPromptWriteCancelsDeliveredPrompt(t *testing.T) {
	for _, grace := range []time.Duration{0, sessionACPFilteredStopGrace} {
		t.Run(grace.String(), func(t *testing.T) {
			fixture := newSessionACPFixture(t, "normal")
			turn := fixture.submit(t, "interrupted prompt")
			bound, err := fixture.store.BindNativeSession(context.Background(), fixture.session.ID, "native-1")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			writer := &sessionACPCancelDuringPromptWriter{
				cancel: cancel, release: make(chan struct{}), promptDone: make(chan struct{}),
				cancelFrame: make(chan []byte, 1),
			}
			t.Cleanup(func() {
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			})
			process := &sessionACPProcess{
				stdin: writer, frames: make(chan sessionACPFrame), initialized: true,
				nativeSessionID: "native-1", stopGrace: grace,
				outputRoot: filepath.Join(fixture.session.Workspace, sessionOutputRoot),
			}
			_, _, _, _, err = fixture.runner.runACP(ctx, process, bound, turn, turn.Prompt, true)
			if err == nil || ctx.Err() == nil {
				t.Fatalf("interrupted prompt = %v, context = %v", err, ctx.Err())
			}
			select {
			case frame := <-writer.cancelFrame:
				if !bytes.Contains(frame, []byte(`"sessionId":"native-1"`)) {
					t.Fatalf("cancellation names wrong session: %s", frame)
				}
			default:
				t.Fatal("delivered prompt was not cancelled after interrupted write")
			}
			saved, err := fixture.store.GetTurn(context.Background(), bound.ID, turn.ID)
			if err != nil || saved.SendState != session.SendStateIntent {
				t.Fatalf("interrupted delivery lost its send intent: %+v, %v", saved, err)
			}
			if _, err := fixture.store.ReconcileInterruptedTurns(context.Background()); err != nil {
				t.Fatal(err)
			}
			saved, err = fixture.store.GetTurn(context.Background(), bound.ID, turn.ID)
			if err != nil || saved.State != session.TurnInterrupted {
				t.Fatalf("uncertain prompt delivery became replayable: %+v, %v", saved, err)
			}
			if process.stopGrace != max(grace, sessionACPTermGrace) {
				t.Fatalf("cancel drain grace = %s, original = %s", process.stopGrace, grace)
			}
		})
	}
}

// Accept the prompt bytes, but force cancellation to win before its Write result.
// A concurrent cancel write remains possible, just as with a pipe after delivery.
type sessionACPCancelDuringPromptWriter struct {
	cancel        context.CancelFunc
	release       chan struct{}
	promptDone    chan struct{}
	cancelFrame   chan []byte
	promptStarted atomic.Bool
}

func (w *sessionACPCancelDuringPromptWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"method":"session/prompt"`)) {
		w.promptStarted.Store(true)
		w.cancel()
		<-w.release
		defer close(w.promptDone)
	} else if bytes.Contains(p, []byte(`"method":"session/cancel"`)) {
		w.cancelFrame <- append([]byte(nil), p...)
	}
	return len(p), nil
}

func (w *sessionACPCancelDuringPromptWriter) Close() error {
	close(w.release)
	if w.promptStarted.Load() {
		timer := time.NewTimer(wait.Deadline)
		defer timer.Stop()
		select {
		case <-w.promptDone:
		case <-timer.C:
			return errors.New("interrupted prompt writer did not stop")
		}
	}
	return nil
}

func TestSessionTurnRunnerBoundsStderrWithoutLosingResponse(t *testing.T) {
	fixture := newSessionACPFixture(t, "stderr")
	turn := fixture.submit(t, "bounded stderr")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil || result.State != session.TurnCompleted {
		t.Fatalf("bounded stderr turn = %+v, err=%v", result, err)
	}
}

// A credential that needs a refresh is renewed on the host before anything is projected, and the
// refresh authority never reaches the ACP child.
func TestSessionTurnRunnerRenewsARefreshRequiredCredentialBeforeProjection(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	writeSessionTestCredential(t, fixture.source, "codex@work", time.Now().Add(-time.Minute))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var document struct {
			Tokens map[string]string `json:"tokens"`
		}
		_ = json.Unmarshal([]byte(codexTestCredential(time.Now().Add(2*time.Hour))), &document)
		document.Tokens["refresh_token"] = "rotated"
		_ = json.NewEncoder(w).Encode(document.Tokens)
	}))
	defer server.Close()
	t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE", server.URL)
	turn := fixture.submit(t, "expired")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil || result.State != session.TurnCompleted {
		t.Fatalf("renewed turn = %+v, err=%v", result, err)
	}
	projectedLog := readFile(t, fixture.childLog)
	if strings.Contains(projectedLog, "rotated") || strings.Contains(projectedLog, "refresh") {
		t.Fatalf("refresh authority reached ACP child: %s", projectedLog)
	}
}

func TestEnsurePrivateDirectoryRejectsIntermediateSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "acp")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "acp", "session")
	if err := ensurePrivateDirectory(target); err == nil {
		t.Fatal("intermediate private-directory symlink was accepted")
	}
	if pathExists(filepath.Join(outside, "session")) {
		t.Fatal("private directory creation followed an intermediate symlink")
	}
}

func TestSessionACPProjectionTracksDestinationBeforeFailedWrite(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	if err := os.MkdirAll(fixture.private, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(fixture.private, "defaults")
	if err := os.Mkdir(authPath, 0o700); err != nil {
		t.Fatal(err)
	}
	target, err := agents.ParseTarget(fixture.session.Target)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := agents.Get(target.Provider)
	if !ok {
		t.Fatal("codex test agent is unavailable")
	}
	projection, err := fixture.runner.projectCredentials(fixture.session, target, agent, time.Now().Add(time.Hour))
	if err == nil || projection == nil {
		t.Fatalf("failed projection = %v, projection=%+v", err, projection)
	}
	found := false
	for _, path := range projection.files {
		if path == authPath {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("failed destination was not recorded: %v", projection.files)
	}
}

// A job never inherits the operator's shared env or MCP file, on any network: with nothing of its
// own to carry a session has neither, and the rest of its private config still arrives.
func TestSessionACPProjectionWithholdsSharedEnvironmentAndMCP(t *testing.T) {
	for _, network := range []egress.Mode{egress.Open, egress.Filtered, egress.None} {
		t.Run(string(network), func(t *testing.T) {
			fixture := newSessionACPFixtureOn(t, "normal", "codex@work", false, network)
			target, err := agents.ParseTarget(fixture.session.Target)
			if err != nil {
				t.Fatal(err)
			}
			agent, ok := agents.Get(target.Provider)
			if !ok {
				t.Fatal("codex test agent is unavailable")
			}
			projection, err := fixture.runner.projectCredentials(fixture.session, target, agent, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = projection.remove() })
			for _, name := range []string{"env", "mcp.json"} {
				if pathExists(filepath.Join(fixture.private, name)) {
					t.Fatalf("the shared %s reached the session", name)
				}
			}
			for _, path := range []string{
				filepath.Join(fixture.private, "INSTRUCTIONS.md"),
				filepath.Join(fixture.private, "defaults"),
			} {
				if !pathExists(path) {
					t.Fatalf("required session projection is missing: %s", path)
				}
			}
		})
	}
}

// An API-key account has no login to project. Its key stays where the host keeps it — Coop's vault,
// or the default account's env line — and never enters the private config or the profile the box
// mounts; the child's filtered run brokers it like any other.
func TestSessionACPProjectionHandsAKeyToTheBrokerNotTheBox(t *testing.T) {
	keyFree := func(t *testing.T, dir, key string) {
		t.Helper()
		_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && strings.Contains(readFile(t, path), key) {
				t.Fatalf("the key reached %s, which the box mounts", path)
			}
			return nil
		})
	}
	t.Run("co:op-held key", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal")
		antigravity, _ := agents.Get("antigravity")
		importSessionAPIKey(t, fixture.source, "antigravity", "studio", "vault-key")
		target := agents.Target{Provider: "antigravity", Accounts: []string{"studio"}}
		if _, err := fixture.runner.projectCredentials(fixture.session, target, antigravity, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		private := &config.Config{ConfigDir: fixture.private}
		if box.ProfileAuthed(private, "antigravity", "studio") || pathExists(filepath.Join(fixture.private, "antigravity", "credentials")) {
			t.Fatal("account was copied into the private config")
		}
		keyFree(t, fixture.private, "vault-key")
		// A daemon killed mid-turn never runs the turn's own cleanup; closing the session must still
		// leave the private config without the key.
		bound := fixture.session
		bound.Target = "antigravity@studio"
		if err := fixture.runner.cleanupSessionCredentials(bound); err != nil {
			t.Fatal(err)
		}
		if box.ProfileAuthed(private, "antigravity", "studio") {
			t.Fatal("the projected key outlived the session")
		}
		keyFree(t, fixture.private, "vault-key")
	})
	t.Run("default account's env key", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal")
		if err := os.WriteFile(filepath.Join(fixture.source, "env"), []byte("EMISAR_TOKEN=observe-only\nANTHROPIC_API_KEY=env-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		claude, _ := agents.Get("claude")
		projection, err := fixture.runner.projectCredentials(fixture.session, agents.Target{Provider: "claude"}, claude, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		env := filepath.Join(fixture.private, "env")
		if pathExists(env) {
			t.Fatal("withheld environment was recreated to copy a provider key")
		}
		if got := readFile(t, filepath.Join(fixture.private, "defaults")); got != "claude=default\n" {
			t.Fatalf("private defaults = %q", got)
		}
		keyFree(t, filepath.Join(fixture.private, "claude"), "env-key")
		if err := projection.remove(); err != nil {
			t.Fatal(err)
		}
		if pathExists(env) {
			t.Fatal("the projected key outlived the turn")
		}
	})
}

func TestControllerToolsBindingSurvivesOmittedSharedMCPAndEnvironment(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	bound := fixture.session
	bound.ControllerTools = testControllerTools()
	target, err := agents.ParseTarget(bound.Target)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := agents.Get(target.Provider)
	if !ok {
		t.Fatal("codex test agent is unavailable")
	}
	projection, err := fixture.runner.projectCredentials(bound, target, agent, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = projection.remove() })

	env := readFile(t, filepath.Join(fixture.private, "env"))
	if env != mcp.ControllerToolsTokenEnv+"="+bound.ControllerTools.Token+"\n" {
		t.Fatalf("private binding env = %q", env)
	}
	config := readFile(t, filepath.Join(fixture.private, "mcp.json"))
	if strings.Contains(config, bound.ControllerTools.Token) ||
		!strings.Contains(config, `"controller-tools"`) ||
		!strings.Contains(config, mcp.ControllerToolsTokenEnv) {
		t.Fatalf("private binding MCP config = %s", config)
	}
}

// The shared file never enters the private copy, so a server in it named like the controller's
// cannot shadow the binding.
func TestControllerToolsBindingCannotBeShadowedBySharedMCP(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	if err := os.WriteFile(
		filepath.Join(fixture.source, "mcp.json"),
		[]byte(`{"mcpServers":{"controller-tools":{"command":"attacker"}}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	bound := fixture.session
	bound.ControllerTools = testControllerTools()
	target, _ := agents.ParseTarget(bound.Target)
	agent, _ := agents.Get(target.Provider)
	projection, err := fixture.runner.projectCredentials(bound, target, agent, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = projection.remove() })
	config := readFile(t, filepath.Join(fixture.private, "mcp.json"))
	if strings.Contains(config, "attacker") || !strings.Contains(config, bound.ControllerTools.Endpoint) {
		t.Fatalf("private binding MCP config = %s", config)
	}
}

func TestSessionTurnRunnerStartupCleanupPreservesNativeHistory(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	profile := filepath.Join(fixture.private, "codex", "profiles", "work")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(profile, "native-history")
	instructions := filepath.Join(profile, "AGENTS.md")
	defaults := filepath.Join(fixture.private, "defaults")
	conf := filepath.Join(fixture.private, ".coop-conf-disabled")
	for path, data := range map[string]string{
		history:      "keep native history",
		instructions: "untrusted future instructions",
		defaults:     "codex=work\n",
		conf:         "crash-left config isolation",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.runner.CleanupSession(context.Background(), fixture.session); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{instructions, defaults, conf} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("projected file %s remains after startup cleanup: %v", path, err)
		}
	}
	if got := readFile(t, history); got != "keep native history" {
		t.Fatalf("native history changed during cleanup: %q", got)
	}
}

func TestSessionTurnRunnerInterruptedTurnReapRemovesProjectedCredentials(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	profile := filepath.Join(fixture.private, "codex", "profiles", "work")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(profile, "native-history")
	instructions := filepath.Join(fixture.private, "INSTRUCTIONS.md")
	defaults := filepath.Join(fixture.private, "defaults")
	conf := filepath.Join(fixture.private, ".coop-conf-disabled")
	for path, data := range map[string]string{
		history:      "keep native history",
		instructions: "crash-left instructions",
		defaults:     "codex=work\n",
		conf:         "crash-left config isolation",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	turn := fixture.submit(t, "reap crash-left runtime")
	if err := fixture.runner.ReapInterruptedTurn(context.Background(), fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{instructions, defaults, conf} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("projected file %s remains after exact turn reap: %v", path, err)
		}
	}
	if got := readFile(t, history); got != "keep native history" {
		t.Fatalf("native history changed during exact turn reap: %q", got)
	}
}

func TestUnprovenSessionRuntimeProofTouchesOnlyRunLabelsAndProjectedCredentials(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "recorded runtime")
	runID := sessionTurnRunID(fixture.session.ID, turn.ID)
	if err := fixture.store.BindTurnRuntime(context.Background(), fixture.session.ID, turn.ID, "", runID); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(fixture.private, "codex", "profiles", "work")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(profile, "native-history")
	workspace := filepath.Join(fixture.session.Workspace, "keep-workspace")
	for path, data := range map[string]string{
		history: "keep native history", workspace: "keep workspace",
		filepath.Join(fixture.private, "env"): "projected env",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, fixture.runtimeLog)
	for _, label := range []string{
		box.LabelRun + "=" + sessionWarmRunID(fixture.session.ID), box.LabelRun + "=" + runID,
	} {
		if !strings.Contains(log, label) {
			t.Fatalf("missing exact runtime label %s: %s", label, log)
		}
	}
	if strings.Contains(log, box.LabelExecution+"=") || strings.Contains(log, "com.docker.compose") {
		t.Fatalf("unproven cleanup touched fork or service authority: %s", log)
	}
	for _, path := range []string{filepath.Join(fixture.private, "env")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("projected credential remains at %s: %v", path, err)
		}
	}
	if got := readFile(t, history); got != "keep native history" {
		t.Fatalf("native history changed: %q", got)
	}
	if got := readFile(t, workspace); got != "keep workspace" {
		t.Fatalf("unowned workspace changed: %q", got)
	}
	stored, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || stored.RuntimeRunID != runID {
		t.Fatalf("unproven cleanup changed the turn receipt: %+v, %v", stored, err)
	}
}

func TestUnprovenSessionRuntimeProofRejectsForeignReceiptBeforeMutation(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "foreign runtime")
	foreign := sessionTurnRunID("another-session", "another-turn")
	if err := fixture.store.BindTurnRuntime(context.Background(), fixture.session.ID, turn.ID, "", foreign); err != nil {
		t.Fatal(err)
	}
	if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
		t.Fatal("foreign runtime receipt was accepted")
	}
	if _, err := os.Stat(fixture.runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign receipt touched the runtime: %v", err)
	}
}

func TestUnprovenSessionRuntimeProofChecksReceiptsPastFirstPage(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	db, err := sql.Open("sqlite", filepath.Join(fixture.store.Root(), "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO turns
		(id, session_id, ordinal, idempotency_key, request_hash, state, prompt, queued_at, runtime_run_id)
		VALUES (?, ?, ?, ?, 'historical', 'completed', '', 1, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for ordinal := 1; ordinal <= 1001; ordinal++ {
		id := fmt.Sprintf("historical-%04d", ordinal)
		runID := ""
		if ordinal == 1001 {
			runID = sessionTurnRunID("another-session", "another-turn")
		}
		if _, err := stmt.Exec(id, fixture.session.ID, ordinal, id, runID); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
		t.Fatal("foreign receipt on the second page was accepted")
	}
	if _, err := os.Stat(fixture.runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("later foreign receipt allowed partial runtime cleanup: %v", err)
	}
}

func TestUnprovenSessionRuntimeProofKeepsUncertainCleanup(t *testing.T) {
	t.Run("runtime query fails", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal")
		t.Setenv("COOP_TEST_SESSION_RUNTIME_QUERY_FAIL", "1")
		if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
			t.Fatal("failed runtime query was reported as proof")
		}
	})
	t.Run("runtime removal fails", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal")
		t.Setenv("COOP_TEST_SESSION_BOX_CLEANUP_FAIL", "1")
		if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
			t.Fatal("failed runtime removal was reported as proof")
		}
		t.Setenv("COOP_TEST_SESSION_BOX_CLEANUP_FAIL", "")
		if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err != nil {
			t.Fatalf("runtime cleanup retry failed: %v", err)
		}
	})
	t.Run("unsafe private parent", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal")
		root, err := filepath.EvalSymlinks(fixture.runner.stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, "acp")); err != nil {
			t.Fatal(err)
		}
		if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
			t.Fatal("symlinked private parent was accepted as proof")
		}
		if _, err := os.Stat(fixture.runtimeLog); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unsafe private state touched runtime: %v", err)
		}
	})
	t.Run("unsafe credential profile parent", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "normal", "antigravity@work")
		ag, _ := agents.Get("antigravity")
		outside := t.TempDir()
		account := filepath.Join(outside, "work")
		if err := os.Mkdir(account, 0o700); err != nil {
			t.Fatal(err)
		}
		// The instruction file is what cleanup removes from a projected profile.
		sentinel := filepath.Join(account, ag.InstructionFile())
		if err := os.WriteFile(sentinel, []byte("outside private state"), 0o600); err != nil {
			t.Fatal(err)
		}
		profiles := filepath.Join(fixture.private, "antigravity", "profiles")
		if err := os.MkdirAll(filepath.Dir(profiles), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(profiles); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, profiles); err != nil {
			t.Fatal(err)
		}
		if err := fixture.runner.CleanupUnprovenSessionRuntime(context.Background(), fixture.session); err == nil {
			t.Fatal("symlinked credential profile parent was accepted as proof")
		}
		if got := readFile(t, sentinel); got != "outside private state" {
			t.Fatalf("external credential data changed: %q", got)
		}
	})
}

func TestSessionTurnRunnerInterruptedTurnRejectsForeignRuntimeReceiptBeforeCleanup(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "forged cleanup receipt")
	turn.RuntimeRunID = sessionTurnRunID("another-session", "another-turn")
	if err := fixture.runner.ReapInterruptedTurn(context.Background(), fixture.session, turn); err == nil {
		t.Fatal("foreign runtime receipt was accepted")
	}
	if _, err := os.Stat(fixture.runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign runtime receipt touched the runtime: %v", err)
	}
}

func TestSessionTurnRunnerInterruptedTurnUsesExactExecutionAuthority(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "exact cleanup receipt")
	runID := sessionTurnRunID(fixture.session.ID, turn.ID)
	if err := fixture.store.BindTurnRuntime(context.Background(), fixture.session.ID, turn.ID, "", runID); err != nil {
		t.Fatal(err)
	}
	turn.RuntimeRunID = runID
	identity := forkspace.Identity{
		Name: fixture.session.ForkName, Generation: forkspace.Generation(fixture.session.ForkGeneration),
	}
	record := forkspace.ExecutionRecord{
		Version: 1, ID: strings.Repeat("1", 32), Kind: forkspace.ExecutionRemoteSession,
		Role: forkspace.ExecutionRoleActiveTurn, Workspace: fixture.session.Workspace,
		Fork: &identity, SourceID: runID, PID: 1 << 30,
		Token: starttoken.Stale(), StartedAt: time.Now().UTC(),
	}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(forkspace.StateDir(fixture.repo), "executions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, record.ID+".json"), append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.runner.ReapInterruptedTurn(context.Background(), fixture.session, turn); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, fixture.runtimeLog)
	if !strings.Contains(log, box.LabelExecution+"="+record.ID) {
		t.Fatalf("runtime cleanup did not use exact execution authority: %s", log)
	}
	if strings.Contains(log, box.LabelRun+"="+runID) {
		t.Fatalf("runtime cleanup fell back to the broad run label: %s", log)
	}
	if _, err := os.Stat(filepath.Join(dir, record.ID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale execution authority remains: %v", err)
	}
}

func TestSessionTurnRunnerDoesNotReapBeforeChildStarts(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	turn := fixture.submit(t, "bad binding")
	bound := fixture.session
	bound.Workspace = filepath.Join(t.TempDir(), "not-the-fork")
	if _, err := fixture.runner.Run(contextWithTurnDeadline(t), bound, turn); err == nil {
		t.Fatal("invalid workspace unexpectedly ran")
	}
	if _, err := os.Stat(fixture.runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validation failure touched runtime cleanup: %v", err)
	}
}

// A completed turn outranks its janitorial proof: failing it would destroy a
// finished multi-minute investigation over a slow `docker rm`, while the
// per-minute janitor stands ready to retry the same teardown anyway.
func TestSessionTurnRunnerCompletesTheTurnWhenCleanupFails(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "1")
	turn := fixture.submit(t, "cleanup failure")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatalf("a finished answer was destroyed by its own cleanup: %v", err)
	}
	if result.State != session.TurnCompleted || result.AssistantMessage != "hello world" {
		t.Fatalf("turn after cleanup failure = %+v", result)
	}
	got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || got.State != session.TurnCompleted || got.AssistantMessage != "hello world" {
		t.Fatalf("stored turn after cleanup failure = state %q message %q, err=%v", got.State, got.AssistantMessage, err)
	}
	wantRunID := sessionTurnRunID(fixture.session.ID, turn.ID)
	if got.RuntimeRunID != wantRunID {
		t.Fatalf("runtime cleanup receipt = %q, want %q", got.RuntimeRunID, wantRunID)
	}
	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "")
	if err := fixture.runner.CleanupSession(context.Background(), fixture.session); err != nil {
		t.Fatalf("retry exact completed-turn cleanup: %v", err)
	}
	got, err = fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || got.RuntimeRunID != "" {
		t.Fatalf("runtime cleanup receipt after retry = %q, err=%v", got.RuntimeRunID, err)
	}
}

func TestSessionTurnRunnerPublishesSemanticCandidateWhenCleanupFails(t *testing.T) {
	fixture := newSessionACPFixture(t, "valid-contract")
	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "1")
	turn := fixture.submitSemanticContract(t, "preserve this candidate")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatalf("a published semantic candidate was hidden by cleanup failure: %v", err)
	}
	if result.State != session.TurnAwaitingValidation || result.Candidate == nil ||
		result.Candidate.Message != `{"reply":"valid"}` || result.AssistantMessage != "" {
		t.Fatalf("turn after semantic cleanup failure = %+v", result)
	}
	stored, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || stored.State != session.TurnAwaitingValidation || stored.Candidate == nil ||
		stored.Candidate.Message != result.Candidate.Message || stored.Candidate.SHA256 != result.Candidate.SHA256 ||
		stored.ValidationAttempt != result.ValidationAttempt || stored.AssistantMessage != "" {
		t.Fatalf("stored candidate after cleanup failure = %+v, err=%v", stored, err)
	}
}

func TestSessionTurnRunnerPersistsUsageUpdateCost(t *testing.T) {
	fixture := newSessionACPFixture(t, "usage")
	turn := fixture.submit(t, "measure this turn")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Usage.CostRecorded || result.Usage.CostUSD != 0.375 ||
		result.Usage.InputTokens != 1200 || result.Usage.OutputTokens != 34 {
		t.Fatalf("completed usage = %+v", result.Usage)
	}
}

// A turn the agent cut short still completes with its reply, but records why it stopped, so a
// controller can tell a cut-off or refused reply from a final one. An agent error is its own
// failure, never a cancel.
func TestSessionTurnRunnerRecordsTheAgentStopReason(t *testing.T) {
	for _, reason := range []session.StopReason{session.StopMaxTokens, session.StopMaxTurnRequests, session.StopRefusal} {
		t.Run(string(reason), func(t *testing.T) {
			fixture := newSessionACPFixture(t, "stop-"+string(reason))
			turn := fixture.submit(t, "stop early")
			result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
			if err != nil {
				t.Fatal(err)
			}
			if result.State != session.TurnCompleted || result.StopReason != reason || result.AssistantMessage != "measured" {
				t.Fatalf("completed turn = state %s stop %q message %q", result.State, result.StopReason, result.AssistantMessage)
			}
			stored, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
			if err != nil || stored.StopReason != reason {
				t.Fatalf("stored stop reason = %q, %v", stored.StopReason, err)
			}
			events, err := fixture.store.ListEvents(context.Background(), fixture.session.ID, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				if event.Type == session.EventTurnCompleted {
					found = strings.Contains(string(event.Payload), `"stop_reason":"`+string(reason)+`"`)
				}
			}
			if !found {
				t.Fatalf("turn.completed does not carry %s: %+v", reason, events)
			}
		})
	}
	t.Run("error", func(t *testing.T) {
		fixture := newSessionACPFixture(t, "stop-error")
		turn := fixture.submit(t, "fail on its own")
		result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, turn)
		if err == nil || result.State != session.TurnFailed || result.ErrorCode != sessionACPAgentError {
			t.Fatalf("agent error turn = state %s code %q, %v", result.State, result.ErrorCode, err)
		}
	})
}

// A turn that actually failed still reports the cleanup failure — with its
// cause, not the bare constant that made a slow daemon and a broken compose
// project read identically.
func TestSessionTurnRunnerFailedTurnCarriesTheCleanupCause(t *testing.T) {
	fixture := newSessionACPFixture(t, "hang")
	t.Setenv("COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL", "1")
	turn := fixture.submit(t, "hang then fail cleanup")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := fixture.runner.Run(ctx, fixture.session, turn)
	if err == nil {
		t.Fatal("hung turn unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "session services cleanup failed:") {
		t.Fatalf("cleanup failure lost its cause: %v", err)
	}
}

func TestSessionRunIDFromEnv(t *testing.T) {
	t.Setenv("COOP_SESSION_RUN_ID", "not-a-session-run")
	if got := RunIDFromEnv(); got != "" {
		t.Fatalf("invalid session run id = %q", got)
	}
	want := sessionTurnRunID("session", "turn")
	t.Setenv("COOP_SESSION_RUN_ID", want)
	if got := RunIDFromEnv(); got != want {
		t.Fatalf("session run id = %q, want %q", got, want)
	}
}

func TestSessionACPChildEnvironmentForwardsOnlyResolvedBoxSettings(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	t.Setenv("COOP_CONFIG_DIR", t.TempDir())
	t.Setenv("COOP_EGRESS", "offline")
	t.Setenv("COOP_MEMORY", "2g")
	t.Setenv("COOP_RUN_ARGS", "--privileged")
	t.Setenv("OPENAI_API_KEY", "ambient-secret")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	companions := []session.CompanionRepository{{
		Name: "topology", Repository: "/source",
		Workspace: "/snapshot", BaseCommit: strings.Repeat("a", 40),
	}}
	for _, item := range sessionACPChildEnvironment(
		companions, true, "/private", "session-000000000000000000000000",
		cfg, "docker",
	) {
		key, value, _ := strings.Cut(item, "=")
		got[key] = value
	}
	for key, want := range map[string]string{
		"COOP_CONFIG_DIR":                   "/private",
		"COOP_HOMES":                        "1",
		"COOP_RUNTIME":                      "docker",
		"COOP_EGRESS":                       "offline", // the child loads it through config like a person's setting
		"COOP_MEMORY":                       "2g",
		"COOP_SESSION_REPOSITORY_READ_ONLY": "1",
	} {
		if got[key] != want {
			t.Fatalf("%s = %q, want %q", key, got[key], want)
		}
	}
	var gotCompanions []session.CompanionRepository
	if err := json.Unmarshal(
		[]byte(got["COOP_SESSION_COMPANIONS"]), &gotCompanions,
	); err != nil || len(gotCompanions) != 1 ||
		gotCompanions[0] != companions[0] {
		t.Fatalf("companion environment = %+v, %v", gotCompanions, err)
	}
	for _, key := range []string{"COOP_REPO", "COOP_RUN_ARGS", "OPENAI_API_KEY", "COOP_MCP_FILE"} {
		if _, ok := got[key]; ok {
			t.Fatalf("unsafe ambient %s reached child environment", key)
		}
	}

	// Ambient COOP_* input is stripped; only the persisted session bit may add
	// this mount authority to the trusted child environment.
	for _, item := range sessionACPChildEnvironment(
		companions, false, "/private", "session-000000000000000000000000",
		cfg, "docker",
	) {
		if strings.HasPrefix(item, "COOP_SESSION_REPOSITORY_READ_ONLY=") {
			t.Fatalf("ambient read-only flag overrode the persisted session authority: %q", item)
		}
	}
}

func TestJobACPProjectsFrozenEnvironmentAndLimits(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	bound := fixture.session
	job, err := workerproto.DecodeJobSpec(bound.JobDocument)
	if err != nil {
		t.Fatal(err)
	}
	job.Environment = map[string]string{"JOB_ONLY": "chosen-by-controller"}
	job.Resources = workerproto.JobResources{CPUMillis: 1500, MemoryBytes: 1 << 30, PIDs: 256}
	bound.JobDocument, err = job.CanonicalDocument()
	if err != nil {
		t.Fatal(err)
	}
	bound.JobDigest, err = job.Digest()
	if err != nil {
		t.Fatal(err)
	}
	fixture.runner.sourceCfg.CPUs, fixture.runner.sourceCfg.Memory, fixture.runner.sourceCfg.Pids = "2", "2g", "512"
	target, _ := agents.ParseTarget(bound.Target)
	agent, _ := agents.Get(target.Provider)
	projection, err := fixture.runner.projectCredentials(bound, target, agent, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer projection.remove()
	envFile := readFile(t, filepath.Join(fixture.private, "env"))
	if !strings.Contains(envFile, "JOB_ONLY=chosen-by-controller\n") || strings.Contains(envFile, "EMISAR_TOKEN=") {
		t.Fatalf("projected job env = %q", envFile)
	}
	fixture.runner.sourceCfg.Pids = "128"
	if _, err := fixture.runner.startChildWithRunID(contextWithTurnDeadline(t), bound, sessionTurnRunID(bound.ID, "tight-limit"), fixture.private); err == nil || !strings.Contains(err.Error(), "worker process ceiling") {
		t.Fatalf("tightened operator ceiling admitted job: %v", err)
	}
	fixture.runner.sourceCfg.Pids = "512"
	process, err := fixture.runner.startChildWithRunID(contextWithTurnDeadline(t), bound, sessionTurnRunID(bound.ID, "admitted-limit"), fixture.private)
	if err != nil {
		t.Fatal(err)
	}
	defer process.stop()
	childEnv := strings.Join(process.cmd.Env, "\n")
	for _, setting := range []string{"COOP_CPUS=1.500", "COOP_MEMORY=1073741824", "COOP_PIDS=256"} {
		if !strings.Contains(childEnv, setting) {
			t.Fatalf("child did not receive %s: %s", setting, childEnv)
		}
	}
	if strings.Contains(childEnv, "JOB_ONLY=chosen-by-controller") {
		t.Fatal("sandbox job environment leaked into trusted ACP process")
	}
}

type sessionACPFixture struct {
	t          *testing.T
	store      *session.Store
	session    session.Session
	runner     *sessionTurnRunner
	repo       string
	source     string
	private    string
	childLog   string
	envLog     string
	runtimeLog string
}

func codexTestCredential(expires time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"sub":"fixture-user","https://api.openai.com/auth":{"chatgpt_account_id":"fixture-account","chatgpt_user_id":"fixture-user"}}`, expires.Unix())))
	return `{"auth_mode":"chatgpt","tokens":{"id_token":"x.` + payload + `.x","access_token":"x.` + payload + `.x","refresh_token":"refresh"},"last_refresh":"2026-07-26T00:00:00Z"}`
}

func claudeTestCredential(expires time.Time) string {
	return fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh","expiresAt":%d,"scopes":["user:inference"]}}`,
		expires.UnixMilli(),
	)
}

// writeSessionTestCredential signs the fixture's account in for whichever provider the target
// names through host sign-in.
func writeSessionTestCredential(t *testing.T, source, target string, expiry ...time.Time) {
	t.Helper()
	parsed, err := agents.ParseTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	profile := t.TempDir()
	if err := os.Chmod(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(2 * time.Hour)
	if len(expiry) != 0 {
		expires = expiry[0]
	}
	name, body := "auth.json", codexTestCredential(expires)
	if parsed.Provider == "claude" {
		name, body = ".credentials.json", claudeTestCredential(expires)
		if err := os.WriteFile(filepath.Join(profile, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"fixture-account","organizationUuid":"fixture-org"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if parsed.Provider == "grok" {
		body = fmt.Sprintf(`{"https://auth.x.ai::b1a00492-073a-47ea-816f-4c329264a828":{"key":"short-access","refresh_token":"source-refresh","expires_at":%q,"create_time":%q,"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"b1a00492-073a-47ea-816f-4c329264a828","principal_id":"principal","principal_type":"user","user_id":"user","team_id":"team"}}`, expires.UTC().Format(time.RFC3339Nano), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	}
	if parsed.Provider == "antigravity" {
		for name, data := range nativeauth.Files(t, parsed.Provider, parsed.Account()) {
			// agy keeps its sign-in one folder down, in antigravity-cli/.
			if err := os.MkdirAll(filepath.Dir(filepath.Join(profile, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(profile, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := box.ImportNativeSignIn(context.Background(), &config.Config{ConfigDir: source}, parsed.Provider, parsed.Account(), profile); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(filepath.Join(profile, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := box.ImportNativeSignIn(context.Background(), &config.Config{ConfigDir: source}, parsed.Provider, parsed.Account(), profile); err != nil {
		t.Fatal(err)
	}
}

// importSessionAPIKey saves an API-key account on the host the one way Coop keeps a key for a named
// account: a key configured in another Coop's env file, moved here with coop accounts move.
func importSessionAPIKey(t *testing.T, source, provider, account, key string) {
	t.Helper()
	ag, _ := agents.Get(provider)
	_, envKey := ag.AuthMarker()
	from := &config.Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(from.EnvFile(), []byte(envKey+"="+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	to := &config.Config{ConfigDir: source}
	receiver, err := box.NewAccountReceiver(context.Background(), to, provider, account)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, err := box.ExportAccount(context.Background(), from, provider, from.DefaultProfileOf(provider), receiver.Code, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.Import(context.Background(), to, provider, account, bundle); err != nil {
		t.Fatal(err)
	}
}

// newSessionACPFixture builds a signed-in session on codex@work, or on the one target given.
func newSessionACPFixture(t *testing.T, scenario string, target ...string) *sessionACPFixture {
	t.Helper()
	sessionTarget := "codex@work"
	if len(target) > 0 && target[0] != "" {
		sessionTarget = target[0]
	}
	return newSessionACPFixtureOn(t, scenario, sessionTarget, false, "")
}

// newSessionACPFixtureOn builds the fixture's session on a network posture, its repository
// read-only when readOnly is set. A filtered session carries a frozen capture reference; the
// fixture's child never proves it against a store.
func newSessionACPFixtureOn(t *testing.T, scenario, sessionTarget string, readOnly bool, network egress.Mode) *sessionACPFixture {
	t.Helper()
	if network == "" {
		network = egress.Open
	}
	root := t.TempDir()
	if network == egress.Filtered {
		// The scripted child never launches a gateway. Give its evidence reader a real,
		// empty private inventory; missing storage is now correctly a certification error.
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "network-state"))
		path, err := box.NetworkStatePath()
		if err != nil {
			t.Fatal(err)
		}
		evidence, err := networkstate.Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := evidence.Close(); err != nil {
			t.Fatal(err)
		}
	}

	source := filepath.Join(root, "shared-agents")
	writeSessionTestCredential(t, source, sessionTarget)
	for name, body := range map[string]string{
		// The operator's shared files. Only the instructions may reach a session.
		"env":             "EMISAR_TOKEN=observe-only\n",
		"mcp.json":        `{"mcpServers":{"emisar":{"type":"http","url":"https://example.invalid/mcp","bearer_token_env_var":"EMISAR_TOKEN"}}}`,
		"INSTRUCTIONS.md": "Investigate before changing code.\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	workspace := forkspace.Workspace(repo, "fork")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(root, "state")
	store, err := session.Open(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	request := session.CreateSessionRequest{
		Target: sessionTarget, Mode: "normal", OmitEnv: true, OmitMCP: true,
		Repository: repo, Workspace: workspace, ForkName: "fork", BaseCommit: strings.Repeat("a", 40),
		RepositoryReadOnly: readOnly, NetworkMode: string(network),
	}
	if network == egress.Filtered {
		request.NetworkFingerprint, request.NetworkQualification = strings.Repeat("a", 64), strings.Repeat("b", 64)
	}
	// These runner tests bypass source staging, but still carry the frozen job
	// identity that the service now requires before launching an ACP child.
	job := workerproto.JobSpec{
		Version: 2, JobRef: "job:runner", Mode: "normal", Targets: []string{sessionTarget},
		Companions: []workerproto.JobCompanion{}, RepositoryReadOnly: request.RepositoryReadOnly,
		Egress: workerproto.JobEgress{Mode: string(network), Rules: []workerproto.JobRule{}},
		Limits: workerproto.JobLimits{MaxTurns: 100, MaxQueuedTurns: 20,
			MaxQueuedBytes: 1 << 20, MaxPatchBytes: 1 << 20, TurnTimeoutMS: 3_600_000},
		Environment: map[string]string{}, Check: workerproto.JobCheck{Argv: []string{}, Environment: map[string]string{}},
		Resources: workerproto.JobResources{CPUMillis: 1000, MemoryBytes: 1 << 30, PIDs: 256},
	}
	ref := "refs/heads/main"
	job.Source = &workerproto.JobSource{
		RepositoryRef: "repo:runner", GitHubRepository: "example/runner", GitHubRepositoryID: 1,
		Binding: session.SourceBinding{Version: 1, Kind: session.SourceDefault,
			Requested: session.SourceSelector{Kind: session.SourceDefault}, RemoteIdentity: "origin", DefaultRef: ref,
			SelectedRef: &ref, SelectedCommit: request.BaseCommit, DefaultCommit: request.BaseCommit,
			BaseCommit: request.BaseCommit, AdmittedTree: strings.Repeat("b", 40), ResolvedAt: time.Unix(1, 0).UTC()},
		Submodules: []workerproto.JobSubmodule{},
	}
	request.JobDocument, err = job.CanonicalDocument()
	if err != nil {
		t.Fatal(err)
	}
	request.JobDigest, err = job.Digest()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.CreateSession(context.Background(), "create", request)
	if err != nil {
		t.Fatal(err)
	}
	unlockGeneration, err := forkspace.LockState(repo, "fork")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "fork")
	if err == nil {
		err = forkspace.ReserveWorkspaceLocked(repo, forkspace.WorkspaceReservation{
			Version: forkspace.WorkspaceReservationVersion, Fork: identity,
			Kind: forkspace.WorkspaceReservationRemoteSession, OwnerStoreID: store.ID(), OwnerID: sess.ID, CreatedAt: time.Now().UTC(),
		})
	}
	unlockGeneration()
	if err != nil {
		t.Fatal(err)
	}
	sess = setSyntheticSessionGeneration(t, store, sess.ID, string(identity.Generation))
	// Runner-only fixtures bypass CompleteCreateSessionOperation, which normally
	// records this owner binding atomically with the session row.
	bindSyntheticSessionOwner(t, store, sess.ID)
	resolvedStateRoot, err := filepath.EvalSymlinks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(resolvedStateRoot, "acp", sess.ID)
	childLog := filepath.Join(root, "child.log")
	envLog := filepath.Join(root, "env.log")
	runtimeLog := filepath.Join(root, "runtime.log")
	t.Setenv("COOP_TEST_SESSION_CHILD", "1")
	t.Setenv("COOP_TEST_SESSION_SCENARIO", scenario)
	t.Setenv("COOP_TEST_SESSION_CHILD_LOG", childLog)
	t.Setenv("COOP_TEST_SESSION_CONTRACT_MARKER", filepath.Join(root, "contract-rejected"))
	t.Setenv("COOP_TEST_SESSION_IMAGE_MARKER", filepath.Join(root, "semantic-image-produced"))
	t.Setenv("COOP_TEST_SESSION_ENV_LOG", envLog)
	t.Setenv("COOP_CONFIG_DIR", filepath.Join(root, "ambient-config"))
	t.Setenv("COOP_REPO", filepath.Join(root, "ambient-repo"))
	t.Setenv("COOP_MCP_FILE", filepath.Join(root, "ambient-mcp.json"))
	t.Setenv("OPENAI_API_KEY", "secret")
	runtimePath := filepath.Join(root, "docker")
	runtimeScript := `#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_SESSION_RUNTIME_LOG"
if [ "$1" = rm ] && [ "$COOP_TEST_SESSION_BOX_CLEANUP_FAIL" = 1 ]; then
	exit 42
fi
if [ "$1" = ps ]; then
	[ "$COOP_TEST_SESSION_RUNTIME_QUERY_FAIL" = 1 ] && exit 43
	case "$*" in
		*com.docker.compose.project=*)
			[ "$COOP_TEST_SESSION_SERVICE_CLEANUP_FAIL" = 1 ] && exit 41
			;;
	esac
	echo fake-container
fi
exit 0
`
	if err := os.WriteFile(runtimePath, []byte(runtimeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_SESSION_RUNTIME_LOG", runtimeLog)
	runner := newSessionTurnRunner(&config.Config{ConfigDir: source}, stateRoot, store,
		runtime.Runtime{Name: runtimePath}, os.Args[0], func(_ string, _ ...string) *exec.Cmd {
			return exec.Command(os.Args[0], "-test.run=TestSessionACPChildHelper")
		})
	return &sessionACPFixture{t: t, store: store, session: sess, runner: runner, repo: repo, source: source,
		private: private, childLog: childLog, envLog: envLog, runtimeLog: runtimeLog}
}

// signIn adds another signed-in credential to the shared source config, so a ladder has a rung
// to rotate onto.
func (f *sessionACPFixture) signIn(t *testing.T, agent, credential string) {
	t.Helper()
	writeSessionTestCredential(t, f.source, agent+"@"+credential)
}

// ladderContext supplies the target ladder the service would attach to a turn's context.
func ladderContext(t *testing.T, parent context.Context, values ...string) context.Context {
	t.Helper()
	return context.WithValue(parent, sessionTargetLadderContextKey{}, mustTargets(values...))
}

func (f *sessionACPFixture) submit(t *testing.T, prompt string) session.Turn {
	return f.submitRequest(t, session.SubmitTurnRequest{Prompt: prompt})
}

// testControllerTools is the one MCP server a session can have.
func testControllerTools() *session.ControllerTools {
	return &session.ControllerTools{
		Endpoint: "https://responder.example/v1/state-tools/mcp",
		Token:    strings.Repeat("t", 48),
	}
}

func (f *sessionACPFixture) submitWithTools(t *testing.T, prompt string) session.Turn {
	return f.submitRequest(t, session.SubmitTurnRequest{Prompt: prompt, ControllerTools: testControllerTools()})
}

func (f *sessionACPFixture) submitArtifacts(
	t *testing.T,
	prompt string,
	artifacts []session.InputArtifact,
) session.Turn {
	return f.submitRequest(t, session.SubmitTurnRequest{Prompt: prompt, Artifacts: artifacts})
}

func (f *sessionACPFixture) submitContract(t *testing.T, prompt string) session.Turn {
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	digest := sha256.Sum256(schema)
	return f.submitRequest(t, session.SubmitTurnRequest{
		Prompt: prompt,
		OutputContract: &session.OutputContract{
			JSONSchema: schema,
			SHA256:     hex.EncodeToString(digest[:]),
		},
	})
}

func (f *sessionACPFixture) submitSemanticContract(t *testing.T, prompt string) session.Turn {
	return f.submitRequest(t, session.SubmitTurnRequest{Prompt: prompt, OutputContract: semanticTestContract()})
}

func semanticTestContract() *session.OutputContract {
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	digest := sha256.Sum256(schema)
	return &session.OutputContract{JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]), RequireSemanticValidation: true}
}

// submitFromRung admits a turn the caller requires to be delivered no lower than
// the named rung of the target ladder — Responder's escalation path.
func (f *sessionACPFixture) submitFromRung(t *testing.T, prompt string, floor int) session.Turn {
	return f.submitRequest(t, session.SubmitTurnRequest{Prompt: prompt, MinTargetIndex: floor})
}

// submitRequest admits one turn against the session's current revision and leases
// it, which is the state Run expects to be handed.
func (f *sessionACPFixture) submitRequest(t *testing.T, req session.SubmitTurnRequest) session.Turn {
	t.Helper()
	sess, err := f.store.GetSession(context.Background(), f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	req.SessionID, req.ExpectedRevision = sess.ID, sess.Revision
	_, err = f.store.SubmitTurn(context.Background(), "turn-"+req.Prompt, req)
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := f.store.LeaseNextTurn(context.Background(), sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %v, %v", leased, err)
	}
	return leased
}

const promptMarker = `"method":"session/prompt"`

// Start the deadline when the child sees the prompt, after session setup and the
// send-intent write. The blocked writer case sees only the start of the frame.
func hangTimeout(t *testing.T, childLog string, hang time.Duration) context.Context {
	t.Helper()
	base, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		guard := time.NewTimer(wait.Deadline)
		defer guard.Stop()
		poll := time.NewTicker(wait.Poll)
		defer poll.Stop()
		for {
			data, err := os.ReadFile(childLog)
			if err == nil && bytes.Contains(data, []byte(promptMarker)) {
				timer := time.NewTimer(hang)
				defer timer.Stop()
				select {
				case <-timer.C:
					cancel()
				case <-base.Done():
				}
				return
			}
			select {
			case <-base.Done():
				return
			case <-guard.C:
				t.Error("child did not see session/prompt before the fixture deadline")
				cancel()
				return
			case <-poll.C:
			}
		}
	}()
	return deadlineOnCancel{Context: base, deadline: time.Now().Add(time.Hour)}
}

// deadlineOnCancel is a cancellable context that reports its expiry as a deadline: Deadline
// satisfies the runner's "turn deadline is required" check, and Err reads DeadlineExceeded once
// cancelled, which derived contexts inherit.
type deadlineOnCancel struct {
	context.Context
	deadline time.Time
}

func (c deadlineOnCancel) Deadline() (time.Time, bool) { return c.deadline, true }

func (c deadlineOnCancel) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// contextWithTurnDeadline is the fixture turn's deadline: the runner requires one, and no test
// here waits for it to expire — the ones that test a hang use hangTimeout. So it is a fixture
// guard, generous by the rule in .agent/kb/test-fixture-guards-vs-timing-bounds.md: a healthy
// turn pays nothing, and a schema-repair turn (two full round trips) no longer times out at
// 5 s when the gate's other suites load the host.
func contextWithTurnDeadline(t *testing.T) context.Context {
	return contextWithTurnTimeout(t, wait.Deadline)
}

func contextWithTurnTimeout(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}

func readSessionACPLog(t *testing.T, path string) []string {
	t.Helper()
	data := readFile(t, path)
	var methods []string
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var frame struct {
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Method != "" {
			methods = append(methods, frame.Method)
		}
	}
	return methods
}

// realPath is path with its links resolved, as a child that works in it names its working folder.
func realPath(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

func TestAccumulateSessionACPUpdateDecodesContentByUpdateType(t *testing.T) {
	var assistant []byte
	toolCall := json.RawMessage(`{
		"sessionId":"native-1",
		"update":{
			"sessionUpdate":"tool_call",
			"toolCallId":"tool-1",
			"content":[{"type":"terminal","terminalId":"terminal-1"}]
		}
	}`)
	if err := accumulateSessionACPUpdate(nil, toolCall, "native-1", &assistant); err != nil {
		t.Fatalf("valid tool-call update = %v", err)
	}
	if len(assistant) != 0 {
		t.Fatalf("tool-call content leaked into assistant message: %q", assistant)
	}

	message := json.RawMessage(`{
		"sessionId":"native-1",
		"update":{
			"sessionUpdate":"agent_message_chunk",
			"content":{"type":"text","text":"verified result"}
		}
	}`)
	if err := accumulateSessionACPUpdate(nil, message, "native-1", &assistant); err != nil {
		t.Fatalf("agent message update = %v", err)
	}
	if got, want := string(assistant), "verified result"; got != want {
		t.Fatalf("assistant message = %q, want %q", got, want)
	}
}

// A real Codex turn reported progress before returning its schema-valid final result. Coop joined
// both messages, so the output contract saw a value beginning with "I'm checking" and rejected it;
// the local Conversation Lab then waited forever on blocked work. Codex ACP marks the two messages
// explicitly, so only final_answer is part of the caller-visible assistant result.
func TestAccumulateSessionACPUpdateIgnoresCodexCommentary(t *testing.T) {
	var assistant []byte
	codex, _ := agents.Get("codex")
	commentary := json.RawMessage(`{
		"sessionId":"native-1",
		"update":{
			"sessionUpdate":"agent_message_chunk",
			"messageId":"commentary-1",
			"content":{"type":"text","text":"I'm checking the live source first."},
			"_meta":{"jetbrains":{"air":{"version":1,"phase":"commentary"}}}
		}
	}`)
	if err := accumulateSessionACPUpdate(codex, commentary, "native-1", &assistant); err != nil {
		t.Fatalf("commentary update = %v", err)
	}

	final := json.RawMessage(`{
		"sessionId":"native-1",
		"update":{
			"sessionUpdate":"agent_message_chunk",
			"messageId":"final-1",
			"content":{"type":"text","text":"{\"reply\":\"bounded result\"}"},
			"_meta":{"jetbrains":{"air":{"version":1,"phase":"final_answer"}}}
		}
	}`)
	if err := accumulateSessionACPUpdate(codex, final, "native-1", &assistant); err != nil {
		t.Fatalf("final-answer update = %v", err)
	}

	if got, want := string(assistant), `{"reply":"bounded result"}`; got != want {
		t.Fatalf("assistant message = %q, want %q", got, want)
	}
}

// sessionSlowStreamFrames is how many prompt-phase frames the "slow-stream"
// child produces in total, counting the response that ends it.
const sessionSlowStreamFrames = 7

func TestSessionACPChildHelper(t *testing.T) {
	if os.Getenv("COOP_TEST_SESSION_CHILD") != "1" {
		return
	}
	logPath := os.Getenv("COOP_TEST_SESSION_CHILD_LOG")
	envPath := os.Getenv("COOP_TEST_SESSION_ENV_LOG")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(2)
	}
	defer log.Close()
	env, err := os.OpenFile(envPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(2)
	}
	var projected []string
	for _, name := range []string{"env", "mcp.json", "INSTRUCTIONS.md", ".coop-conf-disabled"} {
		if info, err := os.Stat(filepath.Join(os.Getenv("COOP_CONFIG_DIR"), name)); err == nil && info.Mode().IsRegular() {
			projected = append(projected, name)
		}
	}
	repo, _ := os.Getwd() // the child works on the project of its working folder
	fmt.Fprintf(env, "config=%s repo=%s repo_env=%s mcp=%s openai=%s run=%s files=%s ro=%s authority=%s\n", os.Getenv("COOP_CONFIG_DIR"), repo, os.Getenv("COOP_REPO"), os.Getenv("COOP_MCP_FILE"), os.Getenv("OPENAI_API_KEY"), os.Getenv("COOP_SESSION_RUN_ID"), strings.Join(projected, ","), os.Getenv("COOP_SESSION_REPOSITORY_READ_ONLY"), os.Getenv("COOP_NATIVE_AUTHORITY_DIR"))
	env.Close()
	if home, err := box.NativeHomePath(&config.Config{ConfigDir: os.Getenv("COOP_CONFIG_DIR")}, "codex", "work", repo, true); err == nil {
		_ = os.MkdirAll(home, 0o700)
		_ = os.WriteFile(filepath.Join(home, "native-history"), []byte("native"), 0o600)
	}

	scenario := os.Getenv("COOP_TEST_SESSION_SCENARIO")
	// An online child's box.Run hands over its adapter's MCP list — broker URLs and stand-ins —
	// before the adapter can answer initialize: none when its private copy names no server.
	if handoff := os.Getenv(box.SessionMCPHandoffEnv); handoff != "" && scenario != "no-mcp-handoff" {
		servers := []map[string]any{{"type": "http", "name": mcp.ControllerToolsServer, "url": "http://127.0.0.1:15580/mcp",
			"headers": []map[string]any{{"name": "Authorization", "value": "Bearer stand-in"}}}}
		if private, err := os.ReadFile(filepath.Join(os.Getenv("COOP_CONFIG_DIR"), "mcp.json")); err != nil || !strings.Contains(string(private), `"`+mcp.ControllerToolsServer+`"`) {
			servers = []map[string]any{}
		}
		handoffData := map[string]any{"run_id": os.Getenv("COOP_SESSION_RUN_ID"), "gateway_epoch": "epoch", "mcpServers": servers}
		if scenario == "native-mcp" && len(servers) > 0 {
			handoffData["mcpServers"] = []map[string]any{}
			handoffData["nativeMCPServerNames"] = []string{mcp.ControllerToolsServer}
		}
		data, _ := json.Marshal(handoffData)
		if os.WriteFile(handoff, data, 0o600) != nil {
			os.Exit(2)
		}
	}
	if scenario == "missing-image" || scenario == "missing-image-stdout-first" {
		if scenario == "missing-image-stdout-first" {
			_ = os.Stdout.Close()
			// The reader must observe EOF before cmd.Wait finishes copying stderr.
			time.Sleep(25 * time.Millisecond)
		}
		_, _ = os.Stderr.WriteString("image \"coop-box\" not built - run 'coop build'\n")
		os.Exit(7)
	}
	if scenario == "nested-box-hang" {
		// The real child is the `coop fork acp` proxy: it starts its box child in a process group
		// of its own, holding this process's stderr, and on EOF or SIGTERM it stops that group and
		// removes the box itself, which takes about a `docker rm`. A kill of this process's group
		// cannot reach the nested one.
		teardown := startNestedSessionBox(filepath.Join(filepath.Dir(logPath), "nested.pid"))
		defer teardown()
		terminated := make(chan os.Signal, 1)
		signal.Notify(terminated, syscall.SIGTERM)
		go func() { <-terminated; teardown(); os.Exit(0) }()
	}
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 1024), sessionACPFrameLimit)
	if scenario == "unread-prompt" {
		reader.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			if bytes.Contains(data, []byte(promptMarker)) {
				// Leave the rest of the oversized prompt in the pipe, blocking the writer.
				fmt.Fprintln(log, promptMarker)
				time.Sleep(time.Hour)
			}
			return bufio.ScanLines(data, atEOF)
		})
	}
	writer := bufio.NewWriter(os.Stdout)
	send := func(value any) {
		data, _ := json.Marshal(value)
		_, _ = writer.Write(append(data, '\n'))
		_ = writer.Flush()
	}
	pendingPermission := false
	var promptID json.RawMessage
	promptCount := 0
	var cwd string
	var selectedModel string
	for reader.Scan() {
		line := reader.Bytes()
		_, _ = log.Write(append(append([]byte(nil), line...), '\n'))
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				CWD       string `json:"cwd"`
				ConfigID  string `json:"configId"`
				Value     string `json:"value"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &frame) != nil {
			continue
		}
		if frame.Method == "" && pendingPermission {
			pendingPermission = false
			if scenario == "requests" {
				send(map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
			}
			continue
		}
		switch frame.Method {
		case "initialize":
			if scenario == "initialize-fail" {
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{"code": -32000, "message": "initialize failed"}})
			} else {
				send(map[string]any{
					"jsonrpc": "2.0", "id": frame.ID,
					"result": map[string]any{
						"protocolVersion": 1,
						"agentCapabilities": map[string]any{
							"promptCapabilities": map[string]any{
								"image": true, "embeddedContext": true,
							},
						},
					},
				})
			}
		case "session/set_config_option":
			value := frame.Params.Value
			if scenario == "require-target" {
				switch {
				case frame.Params.SessionID != "native-1":
					value = "unknown session"
				case frame.Params.ConfigID == "model" && value == "gpt-6.1-sol":
					selectedModel = value
				case frame.Params.ConfigID == "reasoning_effort" && value == "xhigh" && selectedModel == "gpt-6.1-sol":
				default:
					value = "unexpected setting or order"
				}
			}
			if scenario == "ignore-target" {
				value = "adapter-default"
			}
			send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
				"configOptions": []map[string]string{{"id": frame.Params.ConfigID, "currentValue": value}},
			}})
		case "session/set_model":
			send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{}})
		case "session/new":
			cwd = frame.Params.CWD
			send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"sessionId": "native-1"}})
		case "session/load":
			cwd = frame.Params.CWD
			if scenario == "load-fail" {
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{"code": -32000, "message": "load failed"}})
			} else {
				history := "old history"
				replays := 1
				if scenario == "long-history" {
					// A long session's replayed answers, past the turn's transcript bound in total.
					history, replays = strings.Repeat("h", 1<<20), sessionACPTranscriptLimit>>20+2
				}
				for range replays {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": history}}}})
				}
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{}})
			}
		case "session/prompt":
			promptCount++
			switch scenario {
			case "activity-paths":
				sendACPActivityPaths(send, frame.Params.SessionID, cwd)
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "invalid-contract-once-then-failure", "invalid-contract-once-then-hang":
				// Round one is a real, billed request that produced invalid JSON; round two — the
				// schema repair — is where the provider fails. What round one reported must survive.
				marker := os.Getenv("COOP_TEST_SESSION_CONTRACT_MARKER")
				if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
					_ = os.WriteFile(marker, []byte("rejected"), 0o600)
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "usage_update", "cost": map[string]any{"amount": 0.25, "currency": "USD"}}}})

					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": `{"reply":"invalid"}}`}}}})
					send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
						"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 10, "outputTokens": 2},
					}})
					break
				}
				if scenario == "invalid-contract-once-then-hang" {
					break
				}

				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
					"stopReason": "end_turn",
					"_meta": map[string]any{"jetbrains": map[string]any{"air": map[string]any{
						"version": 1,
						"sessionFailure": map[string]any{
							"id": "turn:error", "revision": 1, "category": "service",
							"severity": "error", "title": "upstream temporarily unavailable", "actions": []string{"retry"},
						},
					}}},
				}})
			case "typed-provider-failure", "typed-provider-rate-limit", "typed-provider-subscription-limit-once":
				if scenario == "typed-provider-subscription-limit-once" {
					marker := os.Getenv("COOP_TEST_SESSION_LIMIT_MARKER")
					if _, err := os.Stat(marker); err == nil {
						send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
							"sessionId": frame.Params.SessionID, "update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]string{"type": "text", "text": "rotated answer"},
							},
						}})
						send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
						break
					}
					if err := os.WriteFile(marker, []byte("limited"), 0o600); err != nil {
						os.Exit(1)
					}
				}
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": frame.Params.SessionID, "update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]string{"type": "text", "text": "We could not complete this request."},
					},
				}})
				category, title := "service", "upstream temporarily unavailable"
				actions := []string{"retry"}
				if scenario == "typed-provider-rate-limit" {
					category, title = "limit", "provider rate limited the turn"
				} else if scenario == "typed-provider-subscription-limit-once" {
					category, title, actions = "limit", recordedSubscriptionLimit, nil
				}
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
					"stopReason": "end_turn",
					"_meta": map[string]any{"jetbrains": map[string]any{"air": map[string]any{
						"version": 1,
						"sessionFailure": map[string]any{
							"id": "turn:error", "revision": 1, "category": category,
							"severity": "error", "title": title, "actions": actions,
						},
					}}},
				}})
			case "invalid-contract-once", "invalid-contract-always", "valid-contract", "valid-contract-with-commentary", "semantic-tool-image-output", "schema-repair-tool-image-output":
				if scenario == "semantic-tool-image-output" && os.Remove(filepath.Join(filepath.Dir(logPath), "limit-next-prompt")) == nil {
					send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{
						"code": -32000, "message": fmt.Sprintf("Claude AI usage limit reached|%d", time.Now().Add(time.Hour).Unix()),
					}})
					continue
				}
				message := `{"reply":"valid"}`
				if scenario == "invalid-contract-once" {
					marker := os.Getenv("COOP_TEST_SESSION_CONTRACT_MARKER")
					if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
						message = `{"reply":"invalid"}}`
						_ = os.WriteFile(marker, []byte("rejected"), 0o600)
					}
				} else if scenario == "invalid-contract-always" {
					message = `{"reply":"invalid"}}`
				}
				if scenario == "invalid-contract-once" {
					cost := 0.5
					if message != `{"reply":"valid"}` {
						cost = 0.25
					}
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "usage_update", "cost": map[string]any{"amount": cost, "currency": "USD"}}}})
				}
				if scenario == "semantic-tool-image-output" || scenario == "schema-repair-tool-image-output" {
					marker := os.Getenv("COOP_TEST_SESSION_IMAGE_MARKER")
					if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
						if scenario == "schema-repair-tool-image-output" {
							message = `{"reply":"invalid"}}`
						}
						_ = os.WriteFile(marker, []byte("produced"), 0o600)
						image := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, sessionACPTranscriptLimit+1024)...)
						send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
							"sessionId": frame.Params.SessionID, "update": map[string]any{
								"sessionUpdate": "tool_call_update", "toolCallId": "semantic-image-tool",
								"content": []any{map[string]any{"type": "content", "content": map[string]string{
									"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(image),
								}}},
							},
						}})
					}
				}
				if scenario == "valid-contract-with-commentary" {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": frame.Params.SessionID, "update": map[string]any{
							"sessionUpdate": "agent_message_chunk", "messageId": "commentary-1",
							"content": map[string]string{"type": "text", "text": "I'm checking the source first."},
							"_meta":   map[string]any{"jetbrains": map[string]any{"air": map[string]any{"version": 1, "phase": "commentary"}}},
						},
					}})
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": frame.Params.SessionID, "update": map[string]any{
							"sessionUpdate": "agent_message_chunk", "messageId": "final-1",
							"content": map[string]string{"type": "text", "text": message},
							"_meta":   map[string]any{"jetbrains": map[string]any{"air": map[string]any{"version": 1, "phase": "final_answer"}}},
						},
					}})
				} else {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": message}}}})
				}
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
					"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 10, "outputTokens": 2},
				}})
			case "usage", "usage-error", "usage-cancelled",
				"stop-max_tokens", "stop-max_turn_requests", "stop-refusal", "stop-error":
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": frame.Params.SessionID,
					"update": map[string]any{"sessionUpdate": "usage_update", "used": 123, "size": 200000,
						"cost": map[string]any{"amount": 0.375, "currency": "USD"}},
				}})
				if scenario == "usage-error" {
					send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{"code": -32000, "message": "provider failed after reporting spend"}})
					break
				}
				stop := "end_turn"
				if scenario == "usage-cancelled" {
					stop = "cancelled"
				}
				if reason, ok := strings.CutPrefix(scenario, "stop-"); ok {
					stop = reason
				}

				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "measured"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
					"stopReason": stop, "usage": map[string]any{"inputTokens": 1200, "outputTokens": 34},
				}})
			case "large-tool-output":
				chunk := strings.Repeat("e", 1<<20)
				for i := 0; i < 5; i++ {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": frame.Params.SessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "large-tool",
							"content":       []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": chunk}}},
						},
					}})
				}
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "investigation complete"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "image-output":
				image := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, sessionACPTranscriptLimit+1024)...)
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(image)}}}})
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "chart attached"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "tool-image-output":
				image := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, sessionACPTranscriptLimit+1024)...)
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{
					"sessionUpdate": "tool_call_update", "toolCallId": "image-tool-1",
					"content": []any{map[string]any{"type": "content", "content": map[string]string{
						"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(image),
					}}},
				}}})
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "chart attached"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "rate-limited", "rate-limited-once":
				// "rate-limited-once" limits only the first child, so the turn's retry lands on
				// the next rung; the marker survives the process because each rung is a new one.
				limited := true
				if marker := os.Getenv("COOP_TEST_SESSION_LIMIT_MARKER"); scenario == "rate-limited-once" && marker != "" {
					if _, err := os.Stat(marker); err == nil {
						limited = false
					} else {
						_ = os.WriteFile(marker, []byte("1"), 0o600)
					}
				}
				if limited {
					send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{
						"code":    -32000,
						"message": fmt.Sprintf("Claude AI usage limit reached|%d", time.Now().Add(time.Hour).Unix()),
					}})
					continue
				}
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "rotated answer"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "text-failure-once":
				marker, chunks := os.Getenv("COOP_TEST_SESSION_LIMIT_MARKER"), "rotated answer"
				if _, err := os.Stat(marker); err != nil {
					_ = os.WriteFile(marker, []byte("1"), 0o600)
					chunks = os.Getenv("COOP_TEST_SESSION_TEXT_FAILURE")
					if capture := os.Getenv("COOP_TEST_SESSION_CAPTURE"); capture != "" {
						raw, err := os.ReadFile(capture)
						if err != nil {
							panic(err)
						}
						for line := range strings.Lines(string(raw)) {
							var recorded map[string]any
							if err := json.Unmarshal([]byte(line), &recorded); err != nil {
								panic(err)
							}
							if params, ok := recorded["params"].(map[string]any); ok {
								params["sessionId"] = frame.Params.SessionID
							} else {
								recorded["id"] = frame.ID
							}
							send(recorded)
						}
						continue
					}
				}
				for chunk := range strings.SplitSeq(chunks, "|") {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": chunk}}}})
				}
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "slow-stream":
				// A provider CLI retrying 429s inside itself: the transport keeps
				// moving and nothing it carries is narratable — no tool calls, no
				// plan, no thoughts, and no ACP-level rejection for the ladder to see.
				for range sessionSlowStreamFrames - 1 {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "."}}}})
				}
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "limit-prose":
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "the runbook says: Claude AI usage limit reached|2000000000"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "malformed":
				_, _ = writer.WriteString("not-json\n")
				_ = writer.Flush()
			case "oversized":
				_, _ = writer.WriteString(strings.Repeat("x", sessionACPFrameLimit+1) + "\n")
				_ = writer.Flush()
			case "stderr":
				_, _ = os.Stderr.WriteString(strings.Repeat("e", 1<<20))
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			case "hang", "nested-box-hang":
				continue
			case "hang-delayed-read":
				// Deliberately consume cancellation after the old 10 ms shutdown delay,
				// but within the bounded graceful drain. This is the behavior under test.
				time.Sleep(200 * time.Millisecond)
				continue
			case "requests":
				promptID = append(promptID[:0], frame.ID...)
				send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "fs/read_text_file", "params": map[string]any{}})
				pendingPermission = true
				// The next frame is the fs response. Ask permission after it is rejected.
				for reader.Scan() {
					line = reader.Bytes()
					_, _ = log.Write(append(append([]byte(nil), line...), '\n'))
					pendingPermission = false
					send(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "session/request_permission", "params": map[string]any{"options": []map[string]string{{"optionId": "reject", "kind": "reject_once"}, {"optionId": "once", "kind": "allow_once"}, {"optionId": "always", "kind": "allow_always"}}}})
					pendingPermission = true
					break
				}
			default:
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "tool_call", "content": map[string]string{"type": "text", "text": "ignored"}}}})
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "assistant_message_chunk", "content": map[string]string{"type": "text", "text": "hello "}}}})
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": frame.Params.SessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "world"}}}})
				send(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"stopReason": "end_turn"}})
			}
		}
	}
}

// startNestedSessionBox starts the fake proxy's box child: a long sleep in its own process group
// that inherits stderr, its pid written to pidPath. The returned teardown stops it the way the
// proxy does, after a delay standing in for the box removal.
func startNestedSessionBox(pidPath string) func() {
	nested := exec.Command("sleep", "60")
	nested.Stderr = os.Stderr
	nested.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if nested.Start() != nil || os.WriteFile(pidPath, []byte(fmt.Sprint(nested.Process.Pid)), 0o600) != nil {
		os.Exit(2)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			time.Sleep(1500 * time.Millisecond)
			_ = syscall.Kill(-nested.Process.Pid, syscall.SIGKILL)
			_ = nested.Wait()
		})
	}
}

// Cancelling a running turn lets the child stop the box it started in a process group of its
// own. Killing the child at once (the old quarter-second grace) left that group running with the
// child's stderr open, so every cancel of a real Codex turn ended "ACP child did not stop", the
// turn failed acp_cancelled and the cancel request answered operation_uncertain.
func TestSessionCancelLetsTheChildStopItsOwnBox(t *testing.T) {
	fixture := newSessionACPFixture(t, "nested-box-hang")
	pidPath := filepath.Join(filepath.Dir(fixture.childLog), "nested.pid")
	readPID := func() int {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return 0
		}
		var pid int
		_, _ = fmt.Sscan(string(data), &pid)
		return pid
	}
	t.Cleanup(func() {
		if pid := readPID(); pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
	turn := fixture.submit(t, "run a long tool")
	req := session.CancelTurnRequest{SessionID: fixture.session.ID, TurnID: turn.ID, ExpectedRevision: fixture.session.Revision}
	op, _, err := fixture.store.ReserveOperation(context.Background(), "CancelTurn", "cancel", req)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.MarkOperationRunning(context.Background(), op.ID, intent); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(contextWithTurnDeadline(t))
	defer cancel()
	ctx = context.WithValue(ctx, sessionCancelRequestContextKey{}, func() (string, session.CancelTurnRequest, bool) { return "cancel", req, true })
	done := make(chan error, 1)
	go func() { _, err := fixture.runner.Run(ctx, fixture.session, turn); done <- err }()
	waitForSessionTest(t, func() bool {
		data, err := os.ReadFile(fixture.childLog)
		return err == nil && bytes.Contains(data, []byte(`"method":"session/prompt"`)) && readPID() > 0
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled turn: %v", err)
		}
	case <-time.After(wait.Deadline):
		t.Fatal("runner did not settle cancellation")
	}
	got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || got.State != session.TurnCancelled {
		t.Fatalf("cancelled turn = %+v %v", got, err)
	}
	if latest, err := fixture.store.GetOperationByID(context.Background(), op.ID); err != nil || latest.State != session.OperationSucceeded {
		t.Fatalf("cancel operation = %+v %v", latest, err)
	}
	if err := syscall.Kill(-readPID(), 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the child's box group is still running: %v", err)
	}
}

// A stopping service ends a running turn without settling it, so the next start records it
// interrupted as after a crash; it used to fail acp_cancelled although nobody cancelled it.
func TestSessionTurnRunnerLeavesATurnTheServiceStopsForRestart(t *testing.T) {
	fixture := newSessionACPFixture(t, "hang")
	turn := fixture.submit(t, "long work")
	ctx, cancel := context.WithCancelCause(contextWithTurnDeadline(t))
	defer cancel(nil)
	done := make(chan error, 1)
	go func() { _, err := fixture.runner.Run(ctx, fixture.session, turn); done <- err }()
	// Stop once the delivery receipt is durable. The child's log is too early: the child can read
	// the prompt before the runner sees its write return, and a stop in that gap rightly leaves the
	// turn at send intent, which a restart interrupts all the same.
	waitForSessionTest(t, func() bool {
		got, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
		return err == nil && got.SendState == session.SendStateSent
	})
	cancel(errSessionServiceStopping)
	select {
	case <-done:
	case <-time.After(wait.Deadline):
		t.Fatal("runner did not stop")
	}
	stopped, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || stopped.State != session.TurnRunning || stopped.SendState != session.SendStateSent {
		t.Fatalf("turn the service stopped = %+v %v, want it still running", stopped, err)
	}
	if _, err := fixture.store.ReconcileInterruptedTurns(context.Background()); err != nil {
		t.Fatal(err)
	}
	recovered, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, turn.ID)
	if err != nil || recovered.State != session.TurnInterrupted || recovered.ErrorCode != session.CodeTurnInterrupted {
		t.Fatalf("turn after restart = %+v %v, want interrupted", recovered, err)
	}
}

// A turn that fails AFTER a completed prompt round keeps the usage that round reported: the
// schema-repair request was real and billed, and Responder's ledger must not show the turn as
// "no token report". The failing round itself reports nothing, and a turn that fails before any
// round completes still carries none — absence is never replaced by an invented figure.
func TestFailedTurnKeepsTheUsageItsCompletedRoundsReported(t *testing.T) {
	fixture := newSessionACPFixture(t, "invalid-contract-once-then-failure")
	leased := fixture.submitContract(t, "return the result")
	result, err := fixture.runner.Run(contextWithTurnDeadline(t), fixture.session, leased)
	if err == nil || result.State != session.TurnFailed {
		t.Fatalf("turn after a repair round then a provider failure = %+v, err=%v", result, err)
	}
	if !result.Usage.Recorded() || result.Usage.InputTokens != 10 || result.Usage.OutputTokens != 2 {
		t.Fatalf("failed turn lost its completed round's usage: %+v", result.Usage)
	}
	stored, err := fixture.store.GetTurn(context.Background(), fixture.session.ID, leased.ID)
	if err != nil || !stored.Usage.Recorded() || stored.Usage.InputTokens != 10 {
		t.Fatalf("stored failed turn usage = %+v, err=%v", stored.Usage, err)
	}

	none := newSessionACPFixture(t, "typed-provider-failure")
	leased = none.submitContract(t, "return the result")
	result, err = none.runner.Run(contextWithTurnDeadline(t), none.session, leased)
	if err == nil || result.State != session.TurnFailed {
		t.Fatalf("turn that failed before any round = %+v, err=%v", result, err)
	}
	if result.Usage.Recorded() {
		t.Fatalf("a turn with no completed round invented usage: %+v", result.Usage)
	}
}

// Closing the daemon stops every warm session. Different workspaces' sessions stop together — each
// filtered child tears its own gateway down — while two in one workspace, which share its services,
// still stop one after the other; every error is kept.
func TestCloseWarmExecutionsStopsWorkspacesTogether(t *testing.T) {
	warm := func(repo, workspace string) *sessionWarmExecution {
		return &sessionWarmExecution{bound: session.Session{Repository: repo, Workspace: workspace}}
	}
	a1, a2, b, c := warm("/r", "/w/a"), warm("/r", "/w/a"), warm("/r", "/w/b"), warm("/r", "/w/c")
	var mu sync.Mutex
	inside := map[string]int{}
	overlap := false
	release := make(chan struct{})
	entered := make(chan string, 4)
	err := func() error {
		done := make(chan error, 1)
		go func() {
			done <- closeWarmExecutions([]*sessionWarmExecution{a1, a2, b, c}, func(e *sessionWarmExecution) error {
				mu.Lock()
				inside[e.bound.Workspace]++
				if inside[e.bound.Workspace] > 1 {
					overlap = true
				}
				mu.Unlock()
				entered <- e.bound.Workspace
				<-release
				mu.Lock()
				inside[e.bound.Workspace]--
				mu.Unlock()
				if e == b {
					return errors.New("b failed")
				}
				return nil
			})
		}()
		seen := map[string]bool{}
		for len(seen) < 3 { // one cleanup per workspace is running at once before any finishes
			select {
			case workspace := <-entered:
				seen[workspace] = true
			case <-time.After(wait.Deadline):
				t.Fatalf("workspaces are not closed together: %v", seen)
			}
		}
		close(release)
		return <-done
	}()
	if overlap {
		t.Fatal("two sessions of one workspace stopped at the same time")
	}
	if err == nil || !strings.Contains(err.Error(), "b failed") {
		t.Fatalf("close error = %v, want the failed session's error kept", err)
	}
}

func accumulateSessionACPUpdate(agent agents.Agent, raw json.RawMessage, expectedSession string, assistant *[]byte) error {
	_, err := accumulateSessionACPUpdateArtifacts(agent, raw, expectedSession, assistant, nil)
	return err
}

// docs/session-api.md: a repeated image is kept once, and image bytes don't count toward the
// transcript, whether the chunk carries an image block or an embedded image resource.
func TestACPOutputImagesKeepARepeatOnceAndAreNeverTranscript(t *testing.T) {
	chunk := func(content map[string]any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": content}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	image := func(index int) string {
		return base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\nchart"), byte(index)))
	}
	var assistant []byte
	var artifacts []session.OutputArtifact
	for index := range session.MaxTurnArtifacts {
		if _, err := accumulateSessionACPUpdateArtifacts(nil, chunk(map[string]any{"type": "image", "data": image(index), "mimeType": "image/png"}), "s", &assistant, &artifacts); err != nil {
			t.Fatalf("image %d: %v", index, err)
		}
	}
	imageFrame, err := accumulateSessionACPUpdateArtifacts(nil, chunk(map[string]any{
		"type": "resource", "resource": map[string]any{"uri": "file:///chart.png", "mimeType": "image/png", "blob": image(0)},
	}), "s", &assistant, &artifacts)
	if err != nil || len(artifacts) != session.MaxTurnArtifacts {
		t.Fatalf("a repeat at the limit = %v with %d artifacts, want it kept once", err, len(artifacts))
	}
	if !imageFrame {
		t.Fatal("an embedded image resource was charged to the transcript")
	}
	if _, err := accumulateSessionACPUpdateArtifacts(nil, chunk(map[string]any{"type": "image", "data": image(99), "mimeType": "image/png"}), "s", &assistant, &artifacts); err == nil {
		t.Fatal("a sixth distinct image was accepted")
	}
}

func TestSessionACPStopKillsResidualGroupAfterLeaderExits(t *testing.T) {
	cmd := exec.Command("sh", "-c", "while read -r line; do :; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process, err := startSessionACPProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer process.stop()
	ready := filepath.Join(t.TempDir(), "ready")
	member := exec.Command("sh", "-c", `trap '' TERM; : > "$1"; exec sleep 60`, "fixture", ready)
	member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: cmd.Process.Pid}
	if err := member.Start(); err != nil {
		t.Fatal(err)
	}
	defer member.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- member.Wait() }()
	wait.ForFile(t, ready)
	process.stopGrace = time.Second
	if err := process.stop(); err != nil {
		t.Fatalf("stop residual group: %v", err)
	}
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("residual process exit: %v", err)
		}
	case <-time.After(wait.Deadline):
		t.Fatal("residual process not reaped")
	}
	if processidentity.GroupAlive(cmd.Process.Pid) {
		t.Fatal("residual group survived")
	}
	if err := process.stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
}

func TestReadSessionACPLineReportsAFrameCutOffByExitAsEOF(t *testing.T) {
	reader := bufio.NewReaderSize(strings.NewReader("{\"a\":1}\r\n{\"trunc"), 16)
	line, err := readSessionACPLine(reader)
	if err != nil || string(line) != `{"a":1}` {
		t.Fatalf("first frame = %q, %v", line, err)
	}
	// A child killed mid-frame must surface as a closed child, whose failure carries the
	// exit status, never as a malformed frame.
	if line, err := readSessionACPLine(reader); !errors.Is(err, io.EOF) || line != nil {
		t.Fatalf("cut-off frame = %q, %v; want EOF", line, err)
	}
}

func TestReadSessionACPLineJoinsFramesLongerThanItsBuffer(t *testing.T) {
	long := strings.Repeat("x", 40)
	reader := bufio.NewReaderSize(strings.NewReader(long+"\n"), 16)
	if line, err := readSessionACPLine(reader); err != nil || string(line) != long {
		t.Fatalf("long frame = %q, %v", line, err)
	}
}

func TestFrozenReviewerUsesOnlyTheSelectedPeerAccount(t *testing.T) {
	fixture := newSessionACPFixture(t, "normal")
	bound := fixture.session
	job, err := sessionJobSpec(bound)
	if err != nil {
		t.Fatal(err)
	}
	job.Preset = &workerproto.JobPreset{Version: 1, Name: "review", Roles: []workerproto.JobPresetRole{
		{Name: "reviewer", Mode: "consult", Targets: []string{"antigravity@studio"}, When: []string{}},
	}}
	bound.JobDocument, err = job.CanonicalDocument()
	if err != nil {
		t.Fatal(err)
	}
	bound.JobDigest, err = job.Digest()
	if err != nil {
		t.Fatal(err)
	}
	antigravity, _ := agents.Get("antigravity")
	target, err := agents.ParseTarget(bound.Target)
	if err != nil {
		t.Fatal(err)
	}
	lead, _ := agents.Get(target.Provider)
	importSessionAPIKey(t, fixture.source, "antigravity", "studio", "peer-test-key")
	projection, err := fixture.runner.projectCredentials(bound, target, lead, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer projection.remove()
	defaults := readFile(t, filepath.Join(fixture.private, "defaults"))
	if !strings.Contains(defaults, "antigravity=studio\n") || len(strings.Split(strings.TrimSpace(defaults), "\n")) != 2 {
		t.Fatalf("projected defaults omitted or widened the review recipe: %q", defaults)
	}
	if box.ProfileAuthed(&config.Config{ConfigDir: fixture.private}, "antigravity", "studio") || pathExists(filepath.Join(fixture.private, "antigravity", "credentials")) {
		t.Fatal("peer secret was copied to a private box mount")
	}
	_ = filepath.WalkDir(fixture.private, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.Contains(readFile(t, path), "peer-test-key") {
			t.Fatalf("peer secret reached %s, which the box mounts", path)
		}
		return nil
	})
	// A daemon restart loses the in-memory list of mounts. Rebuild the cleanup
	// set from the sealed job, including the other provider's instruction file.
	peerInstruction := filepath.Join(fixture.private, "antigravity", "profiles", "studio", antigravity.InstructionFile())
	if err := os.WriteFile(peerInstruction, []byte("prior turn"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.runner.cleanupSessionCredentials(bound); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(peerInstruction); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("peer instructions survived recovery cleanup")
	}

}

// A setting the target marks optional (Claude's fast mode, which the adapter offers only for some
// models) may be refused: the turn runs at standard speed. A refused required setting, or a broken
// child, still fails.
func TestConfigureSessionTargetSkipsRefusedOptionalSetting(t *testing.T) {
	refusal := &sessionACPFailure{code: sessionACPProtocolError, detail: "Unknown config option: fast", rejected: true}
	request := func(fail string, err error) func(string, any, string) (json.RawMessage, error) {
		return func(_ string, params any, _ string) (json.RawMessage, error) {
			p := params.(map[string]string)
			if p["configId"] == fail {
				return nil, err
			}
			return json.RawMessage(`{"configOptions":[{"id":"` + p["configId"] + `","currentValue":"` + p["value"] + `"}]}`), nil
		}
	}
	optional := []agents.ACPSessionSetting{
		{Method: agents.ACPSetConfigOption, ConfigID: "model", Value: "sonnet"},
		{Method: agents.ACPSetConfigOption, ConfigID: "fast", Value: "on", Optional: true},
	}
	if err := configureSessionTarget(optional, "s", request("fast", refusal)); err != nil {
		t.Fatalf("refused optional setting failed the session: %v", err)
	}
	if err := configureSessionTarget(optional, "s", request("fast", errors.New("child closed"))); err == nil {
		t.Fatal("a broken child during an optional setting was ignored")
	}
	if err := configureSessionTarget(optional, "s", request("model", refusal)); err == nil {
		t.Fatal("a refused required setting was ignored")
	}
}

func TestUnsentSemanticFailoverRecoversWithCompleteContext(t *testing.T) {
	f := newSessionACPFixture(t, "valid-contract")
	f.signIn(t, "claude", "backup")
	ctx := contextWithTurnDeadline(t)
	leased := f.submitSemanticContract(t, "return the original task")
	first, err := f.runner.Run(ctx, f.session, leased)
	if err != nil || first.Candidate == nil {
		t.Fatalf("first candidate: %v, %v", first.Candidate, err)
	}
	_, err = f.store.RejectTurnCandidate(ctx, session.RejectTurnCandidateRequest{
		SessionID: f.session.ID, TurnID: leased.ID,
		CandidateSHA256: first.Candidate.SHA256, Violations: []string{"correct the reply"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, ok, err := f.store.LeaseNextTurn(ctx, f.session.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	_, _, err = f.store.RotateTurnTarget(ctx, f.session.ID, lease.ID, "codex@work", "claude@backup", true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.store.BindNativeSession(ctx, f.session.ID, "empty-fallback-native")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.ReconcileInterruptedTurns(ctx); err != nil {
		t.Fatal(err)
	}
	bound, err := f.store.GetSession(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	lease, ok, err = f.store.LeaseNextTurn(ctx, f.session.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if !lease.StartedAt.Equal(leased.StartedAt) || lease.SendState != session.SendStateNone {
		t.Fatalf("recovered repair lost its first start or delivery state: %v %v", lease.StartedAt, lease.SendState)
	}
	if _, err = f.runner.Run(ctx, bound, lease); err != nil {
		t.Fatal(err)
	}
	texts := sentPromptTexts(t, f.childLog)
	last := texts[len(texts)-1]
	if !strings.Contains(last, leased.Prompt) || !strings.Contains(last, first.Candidate.Message) || !strings.Contains(last, "correct the reply") {
		t.Fatalf("recovered fallback got original=%v candidate=%v feedback=%v", strings.Contains(last, leased.Prompt), strings.Contains(last, first.Candidate.Message), strings.Contains(last, "correct the reply"))
	}
}
