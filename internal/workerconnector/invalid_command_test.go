package workerconnector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A controller newer than its worker can send a command the worker does not know. Refusing the whole
// response for it stopped every other command and acknowledgement for as long as it was redelivered.
func TestOneInvalidCommandIsAnsweredAndHoldsNothingElse(t *testing.T) {
	now := time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC)
	command := func(id, session, path string) workerproto.Command {
		command := createCommand(now.Add(time.Minute))
		command.CommandID, command.SessionRef, command.IdempotencyKey = id, session, "key:"+id
		command.Payload = apiPayload("POST", path, json.RawMessage(`{"expected_revision":1}`))
		return command
	}
	first, before, after := command("first", "session-0", "/v1/sessions/s0/turns"), command("before", "session-1", "/v1/sessions/s1/turns"), command("after", "session-2", "/v1/sessions/s2/turns")
	unknown, newer, malformed, nameless := command("unknown", "session-1", "/v1/sessions/s1/discard"), command("newer", "session-1", "/v1/sessions/s1/discard"),
		command("malformed", "session-1", "/v1/sessions/s1/discard"), command("bad\x1b[2J", "session-1", "/v1/sessions/s1/discard")
	unknown.Kind, newer.CommandVersion, malformed.Payload = "warm_cache", 3, json.RawMessage(`["shell"]`)

	run := func(t *testing.T, commands ...workerproto.Command) (requests []Request, results map[string]workerproto.CommandResult, report error) {
		api := &eventAPI{fakeAPI: fakeAPI{response: json.RawMessage(`{"ok":true}`)}}
		api.events = []workerproto.SessionEvent{{ID: "evt-1", SessionID: "coop-session-1", Sequence: 1, Type: "session.created", Version: 1, OccurredAt: now}}
		executor, err := NewExecutor(ExecutorConfig{API: api, JournalDir: t.TempDir(), Now: func() time.Time { return now }, WorkerID: "worker-a"})
		if err != nil {
			t.Fatal(err)
		}
		bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "watched", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
		responses := []workerproto.Response{
			{Commands: []workerproto.Command{first}},
			{Commands: commands, AcknowledgedResultCommandIDs: []string{"first"}},
			{},
		}
		results = map[string]workerproto.CommandResult{}
		transport := pollTransportFunc(func(_ context.Context, poll workerproto.Poll) (workerproto.Response, error) {
			// Both directions cross as the documents an older or newer peer reads.
			document, err := encodeWireJSON(poll)
			if err != nil {
				return workerproto.Response{}, err
			}
			if poll, err = workerproto.DecodePoll(document); err != nil {
				t.Fatalf("the controller refuses the worker's answer: %v", err)
			}
			for _, result := range poll.CommandResults {
				results[result.CommandID] = result
			}
			response := responses[0]
			responses = responses[1:]
			response.Version, response.PollRef, response.ServerTime = workerproto.Version, poll.PollRef, now
			if document, err = json.Marshal(response); err != nil {
				return workerproto.Response{}, err
			}
			return workerproto.DecodeResponse(document)
		})
		connector, err := NewConnector(ConnectorConfig{Executor: executor, Now: func() time.Time { return now }, Transport: transport,
			Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) }})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			report = errors.Join(report, connector.PollOnce(t.Context()))
		}
		if _, err := executor.journal.read(executor.journal.path("first")); err == nil {
			t.Fatal("an acknowledged result was not retired")
		}
		return api.requests, results, report
	}

	alone, _, err := run(t, before, after)
	if err != nil {
		t.Fatal(err)
	}
	requests, results, err := run(t, before, unknown, newer, nameless, malformed, after)
	if !reflect.DeepEqual(requests, alone) || len(requests) != 3 {
		t.Fatalf("valid commands ran differently beside invalid ones:\n got %+v\nwant %+v", requests, alone)
	}
	if err == nil || err.Error() != "the controller sent a command the worker can neither run nor answer: invalid command id" {
		t.Fatalf("report = %v, want only the command that has no usable id", err)
	}
	for id, want := range map[string]string{
		"before": "", "after": "",
		"unknown":   "unknown command kind: update co:op on the worker",
		"newer":     "the worker speaks worker protocol 2 and the controller speaks 3: update co:op on the worker",
		"malformed": "invalid command payload",
	} {
		result, state := results[id], "succeeded"
		if want != "" {
			state = "failed"
		}
		if result.State != state || result.OperationKey != "key:"+id || !strings.Contains(string(result.Error), want) {
			t.Errorf("%s = %+v (%s), want %s with %q", id, result, result.Error, state, want)
		}
	}
}

// The failed answer is durable and final: the controller's redelivery gets it again, unchanged.
func TestAnInvalidCommandIsAnsweredOnceAndNeverRuns(t *testing.T) {
	executor, api, command := newOriginFixture(t)
	command.Kind = "warm_cache"
	first, err := executor.Execute(t.Context(), command)
	if err != nil || first.State != "failed" {
		t.Fatalf("first = (%+v, %v), want a failed result", first, err)
	}
	again, err := executor.Execute(t.Context(), command)
	if err != nil || !sameResult(first, again) || len(api.requests) != 0 {
		t.Fatalf("redelivered = (%+v, %v) after %d local requests", again, err, len(api.requests))
	}
	expired := command
	expired.CommandID, expired.LeaseExpiresAt = "expired", executor.now().Add(-time.Second)
	if _, err := executor.Execute(t.Context(), expired); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired = %v, want it left to the controller", err)
	}
	other := command
	other.CommandID, other.WorkerID = "other", "worker-b"
	if _, err := executor.Execute(t.Context(), other); !errors.Is(err, ErrWorkerMismatch) {
		t.Fatalf("another worker's command = %v", err)
	}
}

// A controller that refused one report still took the poll, so its command runs, and a person learns
// what it refused.
func TestARefusedReportIsReportedAndTheCommandsRun(t *testing.T) {
	executor, api, command := newOriginFixture(t)
	now := executor.now()
	transport := &scriptedTransport{responses: []workerproto.Response{{
		Version: workerproto.Version, PollRef: "poll:worker-a:1", ServerTime: now,
		Commands: []workerproto.Command{command}, ReportConflict: "session other does not belong to this worker",
	}}}
	connector, err := NewConnector(ConnectorConfig{Executor: executor, Now: executor.now, Transport: transport,
		Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) }})
	if err != nil {
		t.Fatal(err)
	}
	err = connector.PollOnce(t.Context())
	if err == nil || err.Error() != "the controller refused one of this worker's reports: session other does not belong to this worker" {
		t.Fatalf("report = %v, want the controller's reason", err)
	}
	if len(api.requests) != 1 {
		t.Fatalf("%d local requests, want the command run", len(api.requests))
	}
}

// A result the controller refuses for good is offered again on every poll. It must not hold the
// activity of every session on the worker, while a result nobody has offered yet still goes first.
func TestARefusedResultYieldsToActivity(t *testing.T) {
	now := time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC)
	api := &eventAPI{fakeAPI: fakeAPI{response: json.RawMessage(`{"ok":true}`)}}
	api.events = []workerproto.SessionEvent{{ID: "evt-1", SessionID: "coop-session-1", Sequence: 1, Type: "session.created", Version: 1, OccurredAt: now}}
	executor, err := NewExecutor(ExecutorConfig{API: api, JournalDir: t.TempDir(), Now: func() time.Time { return now }, WorkerID: "worker-a"})
	if err != nil {
		t.Fatal(err)
	}
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "watched", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
	command := func(id string) workerproto.Command {
		command := createCommand(now.Add(time.Minute))
		command.CommandID, command.SessionRef, command.IdempotencyKey = id, "session-"+id, "key:"+id
		command.Payload = apiPayload("POST", "/v1/sessions/"+id+"/turns", json.RawMessage(`{"expected_revision":1}`))
		return command
	}
	polls := 0
	connector, err := NewConnector(ConnectorConfig{Executor: executor, Now: func() time.Time { return now },
		Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) },
		Transport: pollTransportFunc(func(_ context.Context, poll workerproto.Poll) (workerproto.Response, error) {
			polls++
			response := workerproto.Response{Version: workerproto.Version, PollRef: poll.PollRef, ServerTime: now}
			var results []string
			for _, result := range poll.CommandResults {
				results = append(results, result.CommandID)
				if result.CommandID != "refused" {
					response.AcknowledgedResultCommandIDs = append(response.AcknowledgedResultCommandIDs, result.CommandID)
				}
			}
			switch polls {
			case 1:
				response.Commands = []workerproto.Command{command("refused")}
			case 4:
				response.Commands = []workerproto.Command{command("fresh")}
			}
			want := map[int][]string{1: nil, 5: {"fresh", "refused"}}
			offered, listed := want[polls]
			if !listed {
				offered = []string{"refused"}
			}
			slices.Sort(results)
			if !slices.Equal(results, offered) {
				t.Errorf("poll %d offers %v, want %v", polls, results, offered)
			}
			if activity := polls != 2 && polls != 5; (len(poll.EventBatches) == 1) != activity {
				t.Errorf("poll %d with results %v carries %d event batches, want activity %v", polls, results, len(poll.EventBatches), activity)
			}
			return response, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if err := connector.PollOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// Several refused results near the inline limit fill a whole poll between them. They take turns
// instead, so every poll keeps room for activity and each result is still offered.
func TestLargeRefusedResultsLeaveRoomForActivity(t *testing.T) {
	now := time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC)
	api := &eventAPI{fakeAPI: fakeAPI{response: json.RawMessage(`{"value":"` + strings.Repeat("x", 255<<10) + `"}`)}}
	api.events = []workerproto.SessionEvent{{ID: "evt-1", SessionID: "coop-session-1", Sequence: 1, Type: "session.created", Version: 1, OccurredAt: now}}
	executor, err := NewExecutor(ExecutorConfig{API: api, JournalDir: t.TempDir(), Now: func() time.Time { return now }, WorkerID: "worker-a"})
	if err != nil {
		t.Fatal(err)
	}
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "watched", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
	const refused = 5
	for i := range refused {
		command := createCommand(now.Add(time.Minute))
		command.CommandID, command.IdempotencyKey = fmt.Sprintf("refused-%d", i), fmt.Sprintf("key:%d", i)
		command.Kind, command.Payload = "api_request", apiPayload("GET", "/v1/sessions/session-1", nil)
		if result, err := executor.Execute(t.Context(), command); err != nil || result.State != "succeeded" {
			t.Fatalf("execute: %v, %v", result, err)
		}
	}
	polls, offers := 0, map[string]int{}
	connector, err := NewConnector(ConnectorConfig{Executor: executor, Now: func() time.Time { return now },
		Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) },
		Transport: pollTransportFunc(func(_ context.Context, poll workerproto.Poll) (workerproto.Response, error) {
			polls++
			for _, result := range poll.CommandResults {
				offers[result.CommandID]++
			}
			// The first two polls offer all five once, ahead of any activity.
			if activity := polls > 2; (len(poll.EventBatches) == 1) != activity {
				t.Errorf("poll %d with %d results carries %d event batches, want activity %v", polls, len(poll.CommandResults), len(poll.EventBatches), activity)
			}
			return workerproto.Response{Version: workerproto.Version, PollRef: poll.PollRef, ServerTime: now}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	poll := func(count int) {
		t.Helper()
		for range count {
			if err := connector.PollOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	poll(2)
	clear(offers)
	poll(refused)
	if len(offers) != refused {
		t.Errorf("results offered in %d polls = %v, want every one", refused, offers)
	}
}
