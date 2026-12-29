package sessionsvc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// Recorded from Responder admission b8bff9f3-731d-42b6-b011-87c309d9caea
// on 2026-09-09. Every retry spent another attempt on the exhausted account,
// although the policy already named a usable fallback account.
const recordedSubscriptionLimit = "You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Sep 15th, 2026 4:32 PM."

func TestSubscriptionExhaustionRotatesWithoutARetryAction(t *testing.T) {
	fixture := newSessionACPFixture(t, "typed-provider-subscription-limit-once")
	fixture.signIn(t, "codex", "backup")
	t.Setenv("COOP_TEST_SESSION_LIMIT_MARKER", filepath.Join(t.TempDir(), "limited"))
	leased := fixture.submit(t, "investigate")
	ctx := ladderContext(t, contextWithTurnDeadline(t), "codex@work", "codex@backup")
	result, err := fixture.runner.Run(ctx, fixture.session, leased)
	if result.State != session.TurnCompleted || result.AssistantMessage != "rotated answer" {
		t.Fatalf("subscription exhaustion did not complete on the fallback: result=%+v, err=%v", result, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	bound, err := fixture.store.GetSession(context.Background(), fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Target != "codex@backup" {
		t.Fatalf("session target = %q, want the configured backup", bound.Target)
	}
	methods := readSessionACPLog(t, fixture.childLog)
	if countStrings(methods, "session/new") != 1 || countStrings(methods, "session/load") != 1 ||
		countStrings(methods, "session/prompt") != 2 {
		t.Fatalf("credential rotation did not preserve the account-independent native conversation: %v", methods)
	}
}

func TestTypedLimitClassificationPreservesTheProviderBoundary(t *testing.T) {
	cases := []struct {
		name, category, severity, title string
		actions                         []string
		want                            session.ErrorCode
	}{
		{"subscription without retry", "limit", "error", recordedSubscriptionLimit, nil, sessionACPRateLimited},
		{"explicit retry", "limit", "error", "capacity temporarily unavailable", []string{"retry"}, sessionACPRateLimited},
		{"output limit", "limit", "error", "maximum output tokens reached", nil, sessionACPProtocolError},
		{"output limit with retry", "limit", "error", "maximum output tokens reached", []string{"retry"}, sessionACPProtocolError},
		{"unspecified limit", "limit", "error", "request limit exceeded", nil, sessionACPProtocolError},
		{"access with quota words", "access", "error", recordedSubscriptionLimit, nil, sessionACPProtocolError},
		{"service with quota words", "service", "error", recordedSubscriptionLimit, nil, sessionACPProtocolError},
		{"advisory with quota words", "limit", "warning", recordedSubscriptionLimit, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sessionACPTerminalFailureError(sessionACPAirVersion, &sessionACPTerminalFailure{
				ID: "turn:error", Revision: 1, Category: tc.category, Severity: tc.severity,
				Title: tc.title, Actions: tc.actions,
			}, time.Now())
			if tc.want == "" {
				if err != nil {
					t.Fatalf("warning became terminal: %v", err)
				}
				return
			}
			var failure *sessionACPFailure
			if !errors.As(err, &failure) || failure.code != tc.want {
				t.Fatalf("typed failure = %v, want %s", err, tc.want)
			}
			if !strings.Contains(failure.detail, tc.title) {
				t.Fatalf("provider diagnosis was lost: %s", failure.detail)
			}
		})
	}
}

func TestTypedQuotaFailureRetainsItsResetTime(t *testing.T) {
	err := sessionACPTerminalFailureError(sessionACPAirVersion, &sessionACPTerminalFailure{
		ID: "turn:error", Revision: 1, Category: "limit", Severity: "error",
		Title: "Claude AI usage limit reached|2000000000",
	}, time.Now())
	var failure *sessionACPFailure
	if !errors.As(err, &failure) || failure.code != sessionACPRateLimited ||
		!failure.resetAt.Equal(time.Unix(2_000_000_000, 0)) {
		t.Fatalf("typed quota failure lost its provider reset: %+v, err=%v", failure, err)
	}
}

// limitACPWriter answers a prompt with frames, "ID" standing for the request's id.
type limitACPWriter struct {
	frames  chan sessionACPFrame
	answers []string
}

func (w *limitACPWriter) Write(p []byte) (int, error) {
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(p, &f); err != nil {
		return 0, err
	}
	if f.Method == "session/prompt" {
		for _, answer := range w.answers {
			w.frames <- sessionACPFrame{line: []byte(strings.Replace(answer, `"ID"`, string(f.ID), 1))}
		}
	}
	return len(p), nil
}

func (*limitACPWriter) Close() error { return nil }

// A provider's clock time with no zone is on the box's clock. A remote session's box takes TZ from its
// job, over the job's project runtime, and never from the project's box.env.
func TestALimitResetIsReadInTheSessionBoxZone(t *testing.T) {
	notice, _ := json.Marshal(recordedSubscriptionLimit)
	spoken, _ := json.Marshal("⚠ agent executor error: " + recordedSubscriptionLimit)
	paths := map[string]struct {
		target  string
		answers []string
	}{
		"rejection": {"codex@work", []string{`{"jsonrpc":"2.0","id":"ID","error":{"code":-32000,"message":` + string(notice) + `}}`}},
		"typed failure": {"codex@work", []string{`{"jsonrpc":"2.0","id":"ID","result":{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":` +
			`{"id":"turn:error","revision":1,"category":"limit","severity":"error","title":` + string(notice) + `}}}}}}`}},
		"last answer chunk": {"antigravity@work", []string{`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"native-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":` + string(spoken) + `}}}}`,
			`{"jsonrpc":"2.0","id":"ID","result":{"stopReason":"end_turn"}}`}},
	}
	tokyo, auckland := map[string]string{"TZ": "Asia/Tokyo"}, map[string]string{"TZ": "Pacific/Auckland"}
	for name, tc := range map[string]struct {
		job, runtime map[string]string
		zone         string
	}{
		"the job's":           {tokyo, auckland, "Asia/Tokyo"},
		"the project runtime": {map[string]string{}, auckland, "Pacific/Auckland"},
		"none":                {map[string]string{}, nil, "Local"},
		"an unknown name":     {map[string]string{"TZ": "Nowhere/Town"}, nil, "UTC"},
	} {
		for path, answer := range paths {
			t.Run(name+", "+path, func(t *testing.T) {
				fixture := newSessionACPFixture(t, "normal", answer.target)
				if err := os.MkdirAll(filepath.Join(fixture.session.Repository, ".agent"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fixture.session.Repository, ".agent", "project.yaml"), []byte("box:\n  env:\n    TZ: Europe/Kyiv\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				turn := fixture.submit(t, "limited")
				bound, err := fixture.store.BindNativeSession(context.Background(), fixture.session.ID, "native-1")
				if err != nil {
					t.Fatal(err)
				}
				job, err := workerproto.DecodeJobSpec(bound.JobDocument)
				if err != nil {
					t.Fatal(err)
				}
				job.Environment = tc.job
				if tc.runtime != nil {
					job.Runtime = &workerproto.JobRuntime{Version: 1, Environment: tc.runtime}
				}
				if bound.JobDocument, err = job.CanonicalDocument(); err != nil {
					t.Fatal(err)
				}
				if bound.JobDigest, err = job.Digest(); err != nil {
					t.Fatal(err)
				}
				writer := &limitACPWriter{frames: make(chan sessionACPFrame, len(answer.answers)), answers: answer.answers}
				process := &sessionACPProcess{stdin: writer, frames: writer.frames, initialized: true,
					nativeSessionID: "native-1", outputRoot: filepath.Join(bound.Workspace, sessionOutputRoot)}
				_, _, _, _, err = fixture.runner.runACP(contextWithTurnDeadline(t), process, bound, turn, turn.Prompt, false)
				zone, zoneErr := time.LoadLocation(tc.zone)
				if zoneErr != nil {
					t.Fatal(zoneErr)
				}
				var failure *sessionACPFailure
				if want := time.Date(2026, 9, 15, 16, 32, 0, 0, zone); !errors.As(err, &failure) || !failure.resetAt.Equal(want) {
					t.Fatalf("limited turn = %+v (%v), want a reset at %v", failure, err, want)
				}
			})
		}
	}
}
