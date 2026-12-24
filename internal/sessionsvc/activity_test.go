package sessionsvc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
)

func newActivityTestStore(t *testing.T) (*session.Store, session.Session) {
	t.Helper()
	store, err := session.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sess, err := store.CreateSession(context.Background(), "create", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest,
		Target: "codex@work", Repository: t.TempDir(),
		Workspace: t.TempDir(), ForkName: "fork", BaseCommit: strings.Repeat("a", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, sess
}

func activityEvents(t *testing.T, store *session.Store, sessionID string) []session.Event {
	t.Helper()
	events, err := store.ListEvents(context.Background(), sessionID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	recorded := make([]session.Event, 0, len(events))
	for _, event := range events {
		switch event.Type {
		case session.EventToolStarted, session.EventToolCompleted, session.EventModelPlan,
			session.EventModelThought, session.EventPermission, session.EventActivityElided,
			session.EventProviderAlive:
			recorded = append(recorded, event)
		}
	}
	return recorded
}

func activityPayload(t *testing.T, event session.Event) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("decode %s payload: %v", event.Type, err)
	}
	return payload
}

func TestSessionActivityRetainsTerminalDeltasAndExit(t *testing.T) {
	for _, test := range []struct {
		name   string
		chunks []string
		exit   map[string]any
	}{
		{"repeated chunks", []string{"same\n", "same\n", "last\n"}, map[string]any{"exit_code": 7, "signal": nil}},
		{"split inputs", []string{`{"runbook":"deploy","input_`, `values":{"code":"orchard"}}`}, map[string]any{"exit_code": 0, "signal": nil}},
		{"truncated inputs", []string{`{"input_values":{"code":"orchard`, strings.Repeat("x", sessionActivityInputBytes)}, map[string]any{"exit_code": 1, "signal": nil}},
		{"empty output", nil, map[string]any{"exit_code": 0, "signal": nil}},
		{"signal", []string{"interrupted"}, map[string]any{"exit_code": nil, "signal": "SIGTERM"}},
		{"bounded output", []string{strings.Repeat("x", sessionActivityInputBytes*2), "tail"}, map[string]any{"exit_code": 1, "signal": nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, sess := newActivityTestStore(t)
			activity := newSessionActivity(store, sess, "turn-terminal", sess.Workspace)
			observe := func(update map[string]any) {
				update["toolCallId"] = "command-1"
				raw, err := json.Marshal(map[string]any{"update": update})
				if err != nil {
					t.Fatal(err)
				}
				activity.observe(raw)
			}
			observe(map[string]any{"sessionUpdate": "tool_call", "title": "run check", "kind": "execute", "status": "in_progress"})
			observe(map[string]any{"sessionUpdate": "tool_call_update", "_meta": map[string]any{
				"terminal_output_delta": map[string]any{"terminal_id": "another-command", "data": "misattributed"},
				"terminal_exit":         map[string]any{"terminal_id": "another-command", "exit_code": 99},
			}})
			for _, chunk := range test.chunks {
				observe(map[string]any{"sessionUpdate": "tool_call_update", "_meta": map[string]any{"terminal_output_delta": map[string]any{"terminal_id": "command-1", "data": chunk}}})
			}
			exit := test.exit
			exit["terminal_id"] = "command-1"
			observe(map[string]any{"sessionUpdate": "tool_call_update", "status": "completed", "_meta": map[string]any{"terminal_exit": exit}})
			observe(map[string]any{"sessionUpdate": "tool_call_update", "_meta": map[string]any{"terminal_output_delta": map[string]any{"terminal_id": "command-1", "data": "after completion"}}})
			activity.close(context.Background())
			events := activityEvents(t, store, sess.ID)
			if len(events) != 2 || events[1].Type != session.EventToolCompleted {
				t.Fatalf("events = %+v", events)
			}
			payload := activityPayload(t, events[1])
			output, ok := payload["output"].(map[string]any)
			if !ok {
				t.Fatalf("terminal output missing: %+v", payload)
			}
			if strings.Contains(string(events[1].Payload), "orchard") {
				t.Fatal("terminal activity retained private input")
			}
			switch test.name {
			case "split inputs":
				if output["formatted_output"] != `{"runbook":"deploy","input_values":"[REDACTED]"}` {
					t.Fatal("missing public runbook or masked input")
				}
			case "truncated inputs":
				if output["formatted_output"] != "[REDACTED]" || output["truncated"] != true {
					t.Fatal("expected a masked, truncated terminal value")
				}
			case "bounded output":
				if output["truncated"] != true {
					t.Fatalf("output truncation not reported: %+v", output)
				}
				if len(events[1].Payload) > sessionActivityInputBytes*2 {
					t.Fatalf("unbounded terminal evidence: %d", len(events[1].Payload))
				}
			default:
				if output["formatted_output"] != strings.Join(test.chunks, "") {
					t.Fatalf("terminal output = %+v, chunks = %q", output, test.chunks)
				}
			}
			terminalExit, ok := payload["terminal_exit"].(map[string]any)
			if !ok {
				t.Fatalf("terminal exit missing: %+v", payload)
			}
			for _, key := range []string{"exit_code", "signal"} {
				want := exit[key]
				if n, ok := want.(int); ok {
					want = float64(n)
				}
				if terminalExit[key] != want {
					t.Fatalf("%s = %v, want %v", key, terminalExit[key], want)
				}
			}
		})
	}
}

// A large public progress frame must not silently lose its tail at the narration boundary.
func TestPublicProgressKeepsOneLogicalMessageForSafeRedaction(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-progress", sess.Workspace)
	text := strings.Repeat("🙂", 1023) + "opaque-configured-secret" + strings.Repeat("é ", 4000)
	raw, err := json.Marshal(map[string]any{"update": map[string]any{
		"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text},
	}})
	if err != nil {
		t.Fatal(err)
	}
	activity.observePublicMessage(raw, func(json.RawMessage) bool { return true })
	activity.close(context.Background())
	events, err := store.ListEvents(context.Background(), sess.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var retained strings.Builder
	count := 0
	for _, event := range events {
		if event.Type == session.EventModelProgress {
			count++
			part, _ := activityPayload(t, event)["text"].(string)
			if len(part) > 64<<10 {
				t.Fatal("unbounded progress event")
			}
			retained.WriteString(part)
		}
	}
	// Splitting at 4 KiB divided a configured secret across rows, bypassing the
	// downstream whole-secret redactor even though each individual row looked safe.
	if count != 1 {
		t.Fatalf("one logical message must be redacted atomically, got %d events", count)
	}
	if retained.String() != text {
		t.Fatalf("progress lost bytes: have %d, want %d", retained.Len(), len(text))
	}
}

func TestOversizedPublicProgressIsExplicitlyElidedWithoutPartialSecrets(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-progress", sess.Workspace)
	for range 20 {
		activity.observePublicMessage(json.RawMessage(`{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+strings.Repeat("x", 4096)+`"}}}`), func(json.RawMessage) bool { return true })
	}
	activity.close(context.Background())
	events, err := store.ListEvents(context.Background(), sess.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Type == session.EventModelProgress {
			t.Fatal("oversized logical message exposed partial text")
		}
		if event.Type == session.EventActivityElided {
			found = true
		}
	}
	if !found {
		t.Fatal("missing explicit activity elision")
	}
}

func TestProgressPrecedesFollowingToolCompletionAndPermission(t *testing.T) {
	for _, next := range []string{"completion", "permission"} {
		t.Run(next, func(t *testing.T) {
			store, sess := newActivityTestStore(t)
			activity := newSessionActivity(store, sess, "turn-progress", sess.Workspace)
			activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","status":"pending"}}`))
			activity.observePublicMessage(json.RawMessage(`{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Checking the result."}}}`), func(json.RawMessage) bool { return true })
			if next == "completion" {
				activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}`))
			} else {
				activity.permission("t1", "selected", "allow", "allow_once")
			}
			activity.close(context.Background())
			events, err := store.ListEvents(context.Background(), sess.ID, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var progress, following []session.Event
			for _, event := range events {
				if event.Type == session.EventModelProgress {
					progress = append(progress, event)
				}
				if event.Type == session.EventToolCompleted || event.Type == session.EventPermission {
					following = append(following, event)
				}
			}
			if len(progress) != 1 || len(following) != 1 {
				t.Fatalf("want one progress and one following event, got %+v", events)
			}
			first, last := progress[0], following[0]
			if first.SessionID != sess.ID || last.SessionID != sess.ID || first.TurnID != "turn-progress" || last.TurnID != "turn-progress" || first.Sequence >= last.Sequence {
				t.Fatalf("event identity/order lost: %+v then %+v", first, last)
			}
			if payload := activityPayload(t, first); payload["text"] != "Checking the result." {
				t.Fatalf("progress=%v", payload)
			}
			payload := activityPayload(t, last)
			if payload["tool_call_id"] != "t1" {
				t.Fatalf("following tool=%v", payload)
			}
			if next == "completion" {
				if last.Type != session.EventToolCompleted || payload["status"] != "completed" {
					t.Fatalf("completion=%v", payload)
				}
			} else if last.Type != session.EventPermission || payload["outcome"] != "selected" || payload["option_id"] != "allow" || payload["option_kind"] != "allow_once" {
				t.Fatalf("permission=%v", payload)
			}
		})
	}
}

func TestEscapeHeavyToolEvidenceRetainsIdentityWithinEncodedBudget(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-tool", sess.Workspace)
	field := `{"text":"` + strings.Repeat("&", 16000) + `"}`
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","status":"failed","rawInput":` + field + `,"rawOutput":` + field + `,"content":` + field + `}}`))
	activity.close(context.Background())
	events := activityEvents(t, store, sess.ID)
	completed := events[len(events)-1]
	payload := activityPayload(t, completed)
	if completed.Type != session.EventToolCompleted || payload["tool_call_id"] != "t1" || payload["status"] != "failed" || payload["output"] == nil {
		t.Fatalf("encoded size handling erased tool failure evidence: %v", payload)
	}
	if len(completed.Payload) > session.MaxEventPayloadBytes {
		t.Fatal("event exceeded encoded budget")
	}
	oversized := activity.request(session.EventToolCompleted, map[string]any{"tool_call_id": strings.Repeat("x", session.MaxEventPayloadBytes+1)})
	if oversized.Type != session.EventActivityElided || !strings.Contains(string(oversized.Payload), `"dropped":1`) {
		t.Fatal("overflow must not emit a malformed typed event")
	}
}

// A tool call is narrated once at its start and once when it reaches a
// terminal status, carrying the title from the opening frame even though the
// terminal update does not repeat it.
func TestSessionActivityNarratesToolCall(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)

	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1",` +
		`"title":"Run Emisar action nomad.job_status","kind":"execute","status":"pending",` +
		`"rawInput":{"action":"nomad.job_status","job":"website"}}}`))
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"in_progress"}}`))
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}`))
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 2 {
		t.Fatalf("want a start and a completion, got %d events", len(events))
	}
	if events[0].Type != session.EventToolStarted || events[1].Type != session.EventToolCompleted {
		t.Fatalf("wrong order: %s then %s", events[0].Type, events[1].Type)
	}
	if events[0].Sequence >= events[1].Sequence {
		t.Fatalf("sequences are not increasing: %d then %d", events[0].Sequence, events[1].Sequence)
	}
	started := activityPayload(t, events[0])
	if started["title"] != "Run Emisar action nomad.job_status" || started["kind"] != "execute" {
		t.Fatalf("start lost its identity: %v", started)
	}
	if input, _ := started["input"].(map[string]any); input["job"] != "website" {
		t.Fatalf("start lost its bounded input: %v", started["input"])
	}
	completed := activityPayload(t, events[1])
	if completed["status"] != "completed" {
		t.Fatalf("completion lost its status: %v", completed)
	}
	// The terminal frame carried no title. Forgetting it here would print an
	// opaque id in a timeline that already knew the human-readable name.
	if completed["title"] != "Run Emisar action nomad.job_status" {
		t.Fatalf("completion lost the remembered title: %v", completed)
	}
	for _, event := range events {
		if event.TurnID != "turn-1" {
			t.Fatalf("event %s lost its turn: %q", event.Type, event.TurnID)
		}
	}
}

// 87 retained failures had no output in the Sept 6 Responder investigation.
// Late inputs and native edits use the same update stream as MCP calls.
func TestSessionActivityRetainsLateArgumentsAndFailureEvidence(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"exec-fea1da1f","title":"controller-tools · plan_goal","kind":"mcp"}}`))
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"exec-fea1da1f","rawInput":{"arguments":{"read_only_repositories":["emisar"]}},"status":"in_progress"}}`))
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"exec-fea1da1f","rawOutput":{"error":"unauthorized"},"status":"failed"}}`))
	activity.close(context.Background())
	events := activityEvents(t, store, sess.ID)
	completed := activityPayload(t, events[len(events)-1])
	if completed["output"] == nil || completed["input"] == nil {
		t.Fatalf("failed tool must retain arguments and error: %v", completed)
	}
	if completed["output"].(map[string]any)["error"] != "unauthorized" {
		t.Fatal("failure reason lost")
	}
	// Check the real events endpoint, not just the store or the DTO type.
	response := sessionHTTPTestRequest(t, NewHTTPHandler(&Service{store: store}), http.MethodGet,
		"/v1/sessions/"+sess.ID+"/events?after=0&limit=100", "", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("events response: %d %s", response.Code, response.Body.String())
	}
	var wire []struct {
		Type    string         `json:"type"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range wire {
		if event.Type == string(session.EventToolCompleted) {
			found = true
			if event.Payload["input"] == nil || event.Payload["output"].(map[string]any)["error"] != "unauthorized" {
				t.Fatalf("wire lost tool evidence: %v", event.Payload)
			}
		}
	}
	if !found {
		t.Fatal("events endpoint omitted tool completion")
	}
}

// Repeated non-terminal updates and a repeated terminal status must not each
// produce a row, or one tool call becomes a dozen timeline entries.
func TestSessionActivityEmitsEachToolCallOnce(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	for range 5 {
		activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"in_progress"}}`))
	}
	for range 3 {
		activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"failed"}}`))
	}
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 2 {
		t.Fatalf("want exactly one start and one completion, got %d", len(events))
	}
	if activityPayload(t, events[1])["status"] != "failed" {
		t.Fatalf("kept the wrong terminal status")
	}
}

// Thought chunks arrive in many small pieces. One event per chunk would bury
// the trace, so they coalesce and flush when the model stops thinking and acts.
func TestSessionActivityCoalescesThoughtBeforeTheToolItPrecedes(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	for _, chunk := range []string{"Check ", "the ", "rollout."} {
		activity.observe(json.RawMessage(
			`{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"` + chunk + `"}}}`))
	}
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read job","kind":"read"}}`))
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 2 {
		t.Fatalf("want one coalesced thought and one tool start, got %d", len(events))
	}
	if events[0].Type != session.EventModelThought {
		t.Fatalf("the thought must precede the action it explains, got %s first", events[0].Type)
	}
	if got := activityPayload(t, events[0])["text"]; got != "Check the rollout." {
		t.Fatalf("chunks did not coalesce: %q", got)
	}
}

// A turn that ends on reasoning rather than on a tool call still said
// something. Closing must flush it, and must not count it as elided.
func TestSessionActivityFlushesTheThoughtATurnEndsOn(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read","kind":"read","status":"completed"}}`))
	activity.observe(json.RawMessage(
		`{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"That confirms the rollout."}}}`))
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 3 {
		t.Fatalf("want a start, a completion and the closing thought, got %d: %v",
			len(events), eventTypes(events))
	}
	last := events[len(events)-1]
	if last.Type != session.EventModelThought {
		t.Fatalf("the closing thought was lost; last event is %s", last.Type)
	}
	if got := activityPayload(t, last)["text"]; got != "That confirms the rollout." {
		t.Fatalf("closing thought = %q", got)
	}
	for _, event := range events {
		if event.Type == session.EventActivityElided {
			t.Fatal("a flushed thought was counted as elided")
		}
	}
}

func eventTypes(events []session.Event) []session.EventType {
	types := make([]session.EventType, 0, len(events))
	for _, event := range events {
		types = append(types, event.Type)
	}
	return types
}

func TestSessionActivityRecordsPlanAndPermission(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"plan","entries":[` +
		`{"content":"Read the run","status":"completed","priority":"high"},` +
		`{"content":"Check allocations","status":"pending","priority":"medium"}]}}`))
	activity.permission("t1", "selected", "opt-allow", "allow_always")
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 2 {
		t.Fatalf("want a plan and a permission, got %d", len(events))
	}
	entries, _ := activityPayload(t, events[0])["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("plan lost its steps: %v", entries)
	}
	first, _ := entries[0].(map[string]any)
	if first["content"] != "Read the run" || first["status"] != "completed" {
		t.Fatalf("plan step is wrong: %v", first)
	}
	permission := activityPayload(t, events[1])
	if permission["outcome"] != "selected" || permission["option_kind"] != "allow_always" {
		t.Fatalf("permission lost what was decided: %v", permission)
	}
}

// An oversized field is explicitly partial, never silently absent or a turn failure.
func TestSessionActivityLabelsOversizedToolInput(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	huge := strings.Repeat("x", sessionActivityInputBytes+1)
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1",` +
		`"title":"Write","kind":"edit","rawInput":{"body":"` + huge + `"}}}`))
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 1 {
		t.Fatalf("want one start, got %d", len(events))
	}
	payload := activityPayload(t, events[0])
	input, ok := payload["input"].(map[string]any)
	if !ok || input["truncated"] != true || input["preview"] == nil {
		t.Fatal("oversized input must have a labeled partial preview")
	}
	if payload["title"] != "Write" {
		t.Fatalf("dropping the input must not drop the call: %v", payload)
	}
}

// A turn that outruns its narration budget stops narrating and says so. A
// silently short list reads as a complete account of a turn it only partly saw.
func TestSessionActivityReportsWhatItCouldNotNarrate(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	for index := range sessionActivityMaxEvents + 20 {
		id := "t" + strconv.Itoa(index)
		activity.observe(json.RawMessage(
			`{"update":{"sessionUpdate":"tool_call","toolCallId":"` + id + `","title":"Read","kind":"read"}}`))
	}
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != sessionActivityMaxEvents+1 {
		t.Fatalf("want the budget plus one elision marker, got %d", len(events))
	}
	last := events[len(events)-1]
	if last.Type != session.EventActivityElided {
		t.Fatalf("the budget was spent without saying so, last event is %s", last.Type)
	}
	if dropped, _ := activityPayload(t, last)["dropped"].(float64); int(dropped) != 20 {
		t.Fatalf("wrong drop count: %v", dropped)
	}
}

// activityTestClock is a hand-advanced clock. The alive window is a minute long
// and the events under test are counted in windows, so the test moves time
// itself rather than waiting for it or shrinking the constant it is asserting.
type activityTestClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *activityTestClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *activityTestClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// A turn whose provider CLI is retrying 429s inside itself streams frames and
// narrates nothing: no tool calls, no plan, no thoughts. Before this it produced
// no events at all, and a client watching for silence could only read it as
// dead — Responder widened its silent-turn deadline from 15m to 45m because
// cancelling one replayed the work into a fresh session that inherited the same
// throttle (2026-08-15). The pulse is per window, not per frame, and its
// counters are cumulative so a redelivered event is not read as new progress.
func TestAStreamingTurnWithNothingToNarrateStillReportsItIsAlive(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)

	// Two full windows of frames, forty frames apiece, with nothing narratable
	// in any of them.
	for window := range 2 {
		for range 40 {
			activity.frame(512, "")
		}
		if window == 0 {
			clock.advance(sessionActivityAliveInterval)
		}
	}
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 1 {
		t.Fatalf("want one pulse for the one elapsed window, got %d: %v", len(events), eventTypes(events))
	}
	if events[0].Type != session.EventProviderAlive || events[0].Version != 1 {
		t.Fatalf("pulse = %s v%d", events[0].Type, events[0].Version)
	}
	payload := activityPayload(t, events[0])
	if frames, _ := payload["frames"].(float64); int(frames) != 41 {
		t.Fatalf("pulse counted %v frames, want every frame of the turn so far", payload["frames"])
	}
	if bytes, _ := payload["bytes"].(float64); int(bytes) != 41*512 {
		t.Fatalf("pulse counted %v bytes", payload["bytes"])
	}

	// A second window with frames still flowing pulses again, and the counters
	// have moved — that is how a client tells progress from a redelivery.
	clock.advance(sessionActivityAliveInterval)
	activity = newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)
	clock.advance(sessionActivityAliveInterval)
	activity.frame(512, "")
	clock.advance(sessionActivityAliveInterval)
	activity.frame(512, "")
	activity.close(context.Background())

	events = activityEvents(t, store, sess.ID)
	if len(events) != 3 {
		t.Fatalf("want a pulse per elapsed window, got %d: %v", len(events), eventTypes(events))
	}
	first, second := activityPayload(t, events[1]), activityPayload(t, events[2])
	if first["frames"].(float64) >= second["frames"].(float64) {
		t.Fatalf("pulse counters did not advance: %v then %v", first, second)
	}
}

// The pulse is for turns that have gone QUIET. A turn narrating its work is not
// quiet, and a second line saying so would double-narrate every long tool call —
// teaching a client to discount the one signal this exists to send.
func TestAliveIsSilentWhileTheTurnIsNarratingItsWork(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)

	// A window passes, but the frame that ends it carried a tool call, which the
	// frame loop narrates before reporting the frame.
	clock.advance(sessionActivityAliveInterval)
	activity.observe(json.RawMessage(
		`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read job","kind":"read"}}`))
	activity.frame(512, "")
	// And the window after it is spent inside that same tool call.
	clock.advance(sessionActivityAliveInterval - time.Second)
	activity.frame(512, "")
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 1 || events[0].Type != session.EventToolStarted {
		t.Fatalf("want only the tool start, got %v", eventTypes(events))
	}
}

// Nothing about narration may fail a turn, and nothing about it may block the
// frame loop. A recorder with no store is the degenerate case of both.
func TestSessionActivityWithoutStoreIsInert(t *testing.T) {
	var activity *sessionActivity
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1"}}`))
	activity.permission("t1", "selected", "opt", "allow_once")
	activity.close(context.Background())
	if newSessionActivity(nil, session.Session{ID: "sess"}, "turn", "/workspace") != nil {
		t.Fatal("a recorder without a store must not exist")
	}
}

// Three Ryker eval turns pulsed for 12-18 minutes, one 385-byte frame a minute,
// and never answered; nothing said what those frames were (2026-10-12). The
// pulse names the latest frame by kind, and never carries its content.
func TestAlivePulseNamesTheLatestFrameKindWithoutItsContent(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)

	clock.advance(sessionActivityAliveInterval)
	activity.frame(385, sessionACPFrameKind([]byte(
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"usage_update","used":5}}}`)))
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	if len(events) != 1 || events[0].Type != session.EventProviderAlive {
		t.Fatalf("want one pulse, got %v", eventTypes(events))
	}
	if kind := activityPayload(t, events[0])["last_kind"]; kind != "session/update:usage_update" {
		t.Fatalf("pulse named its latest frame %v", kind)
	}
}

// Three Ryker eval turns finished their tools, twice with a passing final check, then sent
// nothing for 12-18 minutes while their provider pulsed one frame a minute (2026-10-12), and their
// caller could only wait them out. Fifteen minutes with no output after the tools answered stops
// the turn with a reason its caller retries on. A turn that has used no tool yet, a tool still
// running and a model still writing its answer are never quiet, and a pulse is not output.
func TestATurnQuietAfterItsToolsStopsWithARetryableReason(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)
	defer activity.close(context.Background())
	pulse := func() { activity.frame(385, "session/update:usage_update") }
	update := func(raw string) { activity.observe(json.RawMessage(raw)) }
	notQuiet := func(when string) {
		t.Helper()
		if err := activity.quiet(); err != nil {
			t.Fatalf("%s was stopped as quiet: %v", when, err)
		}
	}

	clock.advance(sessionActivityQuietAfterTools)
	pulse()
	notQuiet("a turn that has used no tool")

	update(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read job","kind":"read"}}`)
	update(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}`)
	update(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t2","title":"Build","kind":"execute"}}`)
	clock.advance(sessionActivityQuietAfterTools + time.Minute)
	pulse()
	notQuiet("a turn waiting on its running tool")

	update(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t2","status":"completed"}}`)
	clock.advance(sessionActivityQuietAfterTools - time.Minute)
	update(`{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"The deploy"}}}`)
	clock.advance(sessionActivityQuietAfterTools - time.Minute)
	pulse()
	notQuiet("a model still writing its answer")

	update(`{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":""}}}`)
	clock.advance(time.Minute)
	pulse()
	err := activity.quiet()
	var failure *sessionACPFailure
	if !errors.As(err, &failure) || failure.code != sessionACPQuietError || failure.detail !=
		"the model sent nothing for 15m0s after its tools answered; its provider's last frame was session/update:usage_update" {
		t.Fatalf("a turn quiet after its tools = %v", err)
	}
}

func TestFrameKindIsAnIdentifierNeverText(t *testing.T) {
	for line, want := range map[string]string{
		`{"jsonrpc":"2.0","id":3,"result":{}}`:                                                                                                "response",
		`{"jsonrpc":"2.0","id":4,"method":"session/request_permission","params":{}}`:                                                          "session/request_permission",
		`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"secret"}}}}`: "session/update:agent_message_chunk",
		`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"say hi to everyone"}}}`:                              "other",
		`{"jsonrpc":"2.0","method":"session/update","params":[1]}`:                                                                            "other",
		`not json`: "other",
	} {
		if got := sessionACPFrameKind([]byte(line)); got != want {
			t.Errorf("sessionACPFrameKind(%s) = %q, want %q", line, got, want)
		}
	}
}

// The narration budget bounds the story of a turn, not whether it is alive: a long healthy turn
// that spent its 400 events used to go silent on the stream until it ended.
func TestAliveOutlivesTheNarrationBudget(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)
	for index := range sessionActivityMaxEvents + 20 {
		activity.observe(json.RawMessage(
			`{"update":{"sessionUpdate":"tool_call","toolCallId":"t` + strconv.Itoa(index) + `","title":"Read","kind":"read"}}`))
	}
	for range 2 {
		clock.advance(sessionActivityAliveInterval)
		activity.frame(512, "")
		activity.frame(512, "")
	}
	activity.close(context.Background())

	events := activityEvents(t, store, sess.ID)
	alive := 0
	for _, event := range events {
		if event.Type == session.EventProviderAlive {
			alive++
		}
	}
	if alive != 2 {
		t.Fatalf("want a pulse per window after the budget, got %d", alive)
	}
	last := events[len(events)-1]
	if dropped, _ := activityPayload(t, last)["dropped"].(float64); last.Type != session.EventActivityElided || int(dropped) != 20 {
		t.Fatalf("elision counted frames, not lost events: %s %v", last.Type, activityPayload(t, last))
	}
}

// After 512 calls a new call is not kept in the table, so the quiet check cannot see that it is
// still running and must not stop the turn as quiet.
func TestAToolBeyondTheCallTableIsNeverReadAsQuiet(t *testing.T) {
	store, sess := newActivityTestStore(t)
	clock := &activityTestClock{at: time.Unix(1_760_000_000, 0)}
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace, clock.now)
	defer activity.close(context.Background())
	for index := range sessionActivityMaxTools {
		id := "t" + strconv.Itoa(index)
		activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"` + id + `","title":"Read","kind":"read"}}`))
		activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"` + id + `","status":"completed"}}`))
	}
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"late","title":"Build","kind":"execute"}}`))
	clock.advance(sessionActivityQuietAfterTools + time.Minute)
	activity.frame(385, "session/update:usage_update")
	if err := activity.quiet(); err != nil {
		t.Fatalf("a turn waiting on a tool past the table was stopped as quiet: %v", err)
	}
}

func TestSessionActivityRedactsRunbookValuesBeforeTruncation(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-1", sess.Workspace)
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Start runbook {\"input_values\":{\"code\":\"orchard\"}}","rawInput":{"server":"ops","tool":"execute_runbook","arguments":{"input_values":{"code":"orchard-` + strings.Repeat("x", sessionActivityInputBytes+10) + `"},"runbook_id":"release"}}}}`))
	activity.observe(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":{"input_values":{"code":"orchard"},"ok":true},"content":[{"type":"text","text":"[info] {\"input_values\":{\"code\":\"orchard\"},\"id\":\"deploy\"} finished"}]}}`))
	activity.close(context.Background())
	events := activityEvents(t, store, sess.ID)
	if len(events) != 2 {
		t.Fatalf("events: %d", len(events))
	}
	for i, event := range events {
		body := string(event.Payload)
		if !strings.Contains(body, "Start runbook") || i == 1 && (!strings.Contains(body, "deploy") || !strings.Contains(body, "finished")) {
			t.Fatalf("lost public tool details: %.240s", body)
		}
		if strings.Contains(body, "orchard") || !strings.Contains(body, "execute_runbook") || !strings.Contains(body, "release") || !strings.Contains(body, "[REDACTED]") {
			t.Fatalf("unsafe or missing operation details: %.240s", body)
		}
	}
}

func TestActivityMasksStructuredRunbookTextBeforePreviews(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-redact", sess.Workspace)
	send := func(kind, text string) {
		t.Helper()
		frame, err := json.Marshal(map[string]any{"update": map[string]any{
			"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text},
		}})
		if err != nil {
			t.Fatal(err)
		}
		original := string(frame)
		if kind == "agent_message_chunk" {
			activity.observePublicMessage(frame, func(json.RawMessage) bool { return true })
		} else {
			activity.observe(frame)
		}
		if string(frame) != original {
			t.Fatal("changed provider frame")
		}
	}
	send("agent_message_chunk", `deploy {"input_`)
	send("agent_message_chunk", `values":{"code":"orchard"}} ready`)
	prefix := `deploy {"input_`
	send("agent_thought_chunk", strings.Repeat(" ", sessionActivityThoughtBytes-len(prefix))+prefix)
	send("agent_thought_chunk", `values":["orchard"]} ready`)
	plan, err := json.Marshal([]map[string]string{{"status": "pending", "content": `deploy {"input_values":"orchard` + strings.Repeat("z", sessionActivityPlanBytes) + `"} ready`}})
	if err != nil {
		t.Fatal(err)
	}
	activity.observePlan(plan)
	activity.close(context.Background())
	events, err := store.ListEvents(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[session.EventType]bool{}
	for _, event := range events {
		switch event.Type {
		case session.EventModelThought, session.EventModelProgress, session.EventModelPlan:
			data := string(event.Payload)
			if strings.Contains(data, "orchard") || !strings.Contains(data, "deploy") || !strings.Contains(data, "[REDACTED]") || !strings.Contains(data, "ready") {
				t.Errorf("unsafe or clipped %s", event.Type)
			}
			seen[event.Type] = true
		}
	}
	if len(seen) != 3 {
		t.Fatalf("missing events: %v", seen)
	}
}

func TestActivityElidesOversizedStructuredThoughtUntilNextAction(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-bound", sess.Workspace)
	for _, text := range []string{`{"input_values":"`, strings.Repeat("z", sessionActivityProgressBytes), `orchard"}`} {
		content, err := json.Marshal(map[string]string{"type": "text", "text": text})
		if err != nil {
			t.Fatal(err)
		}
		activity.observeThought(content)
	}
	activity.observePlan(json.RawMessage(`[{"content":"Check deployment"}]`))
	activity.observeThought(json.RawMessage(`{"type":"text","text":"Ready"}`))
	activity.close(context.Background())
	events := activityEvents(t, store, sess.ID)
	if len(events) != 3 || events[0].Type != session.EventActivityElided || events[1].Type != session.EventModelPlan || events[2].Type != session.EventModelThought || activityPayload(t, events[2])["text"] != "Ready" {
		t.Fatalf("unexpected activity: %v", eventTypes(events))
	}
}

func TestActivityPreservesLongMarkdownThought(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-utf8", sess.Workspace)
	chunks := []string{"Read [notes](notes.md). ", strings.Repeat("表", 1811), strings.Repeat("✍", 1411), " Verified the release."}
	for _, text := range chunks {
		raw, err := json.Marshal(map[string]string{"type": "text", "text": text})
		if err != nil {
			t.Fatal(err)
		}
		activity.observeThought(raw)
	}
	activity.close(context.Background())
	var got strings.Builder
	for _, event := range activityEvents(t, store, sess.ID) {
		text, ok := activityPayload(t, event)["text"].(string)
		if event.Type != session.EventModelThought || !ok || len(text) > sessionActivityThoughtBytes {
			t.Fatalf("unexpected event %s (%d bytes)", event.Type, len(text))
		}
		got.WriteString(text)
	}
	if got.String() != strings.Join(chunks, "") {
		t.Fatal("summary changed across UTF-8 boundaries")
	}
}

func TestActivityRetainsOversizedPlainThoughtPreview(t *testing.T) {
	store, sess := newActivityTestStore(t)
	activity := newSessionActivity(store, sess, "turn-plain", sess.Workspace)
	content, err := json.Marshal(map[string]string{"type": "text", "text": strings.Repeat("表", sessionActivityProgressBytes)})
	if err != nil {
		t.Fatal(err)
	}
	activity.observeThought(content)
	activity.close(context.Background())
	events := activityEvents(t, store, sess.ID)
	if len(events) != 1 || events[0].Type != session.EventModelThought {
		t.Fatal("missing preview")
	}
	want := strings.Repeat("表", sessionActivityThoughtBytes/len("表")) + "…"
	if activityPayload(t, events[0])["text"] != want {
		t.Fatal("incorrect preview")
	}
}

func TestActivityKeepsWorkerRedactionInputsTogether(t *testing.T) {
	for _, what := range []string{"checkout", "token"} {
		t.Run(what, func(t *testing.T) {
			store, sess := newActivityTestStore(t)
			activity := newSessionActivity(store, sess, "turn-worker", sess.Workspace)
			value := sess.Workspace + "/src/file"
			if what == "token" {
				value = "ghp_" + strings.Repeat("aB7C", 9)
			}
			text := strings.Repeat("x", sessionActivityThoughtBytes-6) + " " + value
			raw, err := json.Marshal(map[string]string{"type": "text", "text": text})
			if err != nil {
				t.Fatal(err)
			}
			activity.observeThought(raw)
			activity.close(context.Background())
			events := activityEvents(t, store, sess.ID)
			if len(events) != 1 || events[0].Type != session.EventModelThought || activityPayload(t, events[0])["text"] != text {
				t.Fatal("worker cannot inspect full field")
			}
		})
	}
}
