package workerconnector

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A stream can move to a newer placement while the poll that published it is away. Its refused
// acknowledgement must not make every other session send its events again.
func TestARefusedEventAcknowledgementDoesNotHoldTheOthers(t *testing.T) {
	executor, _, _ := newOriginFixture(t)
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "moved", PlacementGeneration: 2, CoopSessionID: "coop-session-2", LastPublishedSequence: 1})
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "steady", PlacementGeneration: 1, CoopSessionID: "coop-session-1", LastPublishedSequence: 3})
	err := executor.journal.acknowledgeEvents([]workerproto.EventAcknowledgement{
		{SessionRef: "gone", PlacementGeneration: 1, Sequence: 1},
		{SessionRef: "moved", PlacementGeneration: 1, Sequence: 1},
		{SessionRef: "steady", PlacementGeneration: 1, Sequence: 3},
	})
	if err == nil || !strings.Contains(err.Error(), "session gone: ") || !strings.Contains(err.Error(), "session moved: ") {
		t.Fatalf("refused acknowledgements = %v, want both named", err)
	}
	for ref, want := range map[string]int64{"moved": 0, "steady": 3} {
		stream, err := executor.journal.readEventStream(executor.journal.eventStreamPath(ref))
		if err != nil || stream.AcknowledgedSequence != want {
			t.Fatalf("%s acknowledged to %d (%v), want %d", ref, stream.AcknowledgedSequence, err, want)
		}
	}
}

// An event whose payload the worker may not narrate once stopped its session's activity for good. It
// now crosses in its place with no payload, and what follows it flows.
func TestAnEventTheWorkerCannotNarrateCrossesWithoutItsPayload(t *testing.T) {
	for name, payload := range map[string]string{
		"refused by the projection": `{"version":2,"run_id":"private-run"}`,
		"not an object":             `["private-run"]`,
	} {
		t.Run(name, func(t *testing.T) {
			executor, api, _ := newOriginFixture(t)
			second, third := api.events[0], api.events[0]
			second.ID, second.Sequence, second.TurnID, second.Type, second.Payload = "evt-2", 2, "turn-1", "network", json.RawMessage(payload)
			third.ID, third.Sequence = "evt-3", 3
			api.events = append(api.events, second, third)
			bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "session", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
			for _, want := range []string{
				`[{"session_ref":"session","placement_generation":1,"after_sequence":0,"events":[` +
					`{"sequence":1,"kind":"session_event","payload":{"id":"evt-1","session_id":"coop-session-1","sequence":1,"type":"session.created","version":1,"occurred_at":"2026-09-05T18:00:00Z"}}]}]`,
				`[{"session_ref":"session","placement_generation":1,"after_sequence":1,"events":[` +
					`{"sequence":2,"kind":"session_event","payload":{"id":"evt-2","session_id":"coop-session-1","sequence":2,"turn_id":"turn-1","type":"network","version":1,"occurred_at":"2026-09-05T18:00:00Z"}},` +
					`{"sequence":3,"kind":"session_event","payload":{"id":"evt-3","session_id":"coop-session-1","sequence":3,"type":"session.created","version":1,"occurred_at":"2026-09-05T18:00:00Z"}}]}]`,
			} {
				batches, err := executor.collectActivity(context.Background(), maximumPollBytes)
				if err != nil {
					t.Fatal(err)
				}
				wire, err := encodeWireJSON(batches)
				if err != nil || string(wire) != want {
					t.Fatalf("wire (%v)\n got %s\nwant %s", err, wire, want)
				}
				poll := workerproto.Poll{Version: workerproto.Version, PollRef: "poll:1", Worker: hello(executor.now()), EventBatches: batches}
				if err := poll.Validate(); err != nil {
					t.Fatalf("a controller refuses the poll: %v", err)
				}
				last := batches[0].Events[len(batches[0].Events)-1].Sequence
				if err := executor.journal.acknowledgeEvents([]workerproto.EventAcknowledgement{{SessionRef: "session", PlacementGeneration: 1, Sequence: last}}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A controller may require a payload for some kinds and refuse the event without one, so the worker
// says which event its session waits on. Only an answer that leaves the event out proves that: one
// sent again because the controller could not be reached is nobody's refusal.
func TestAnEventTheControllerWillNotTakeWithoutItsPayloadIsReported(t *testing.T) {
	executor, api, _ := newOriginFixture(t)
	api.events[0].Type, api.events[0].Payload = "preset.peer", json.RawMessage(`{"role":"private-role"}`)
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "waiting", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
	down := errors.New("connection refused")
	accepted := []workerproto.EventAcknowledgement{{SessionRef: "waiting", PlacementGeneration: 1, Sequence: 1}}
	steps := []struct {
		down error
		acks []workerproto.EventAcknowledgement
		want string
	}{
		{down: down, want: down.Error()},
		{want: "the controller has not accepted event 1 (preset.peer) of session waiting, sent without its content"},
		{down: down, want: down.Error()},
		{acks: accepted},
	}
	step := 0
	connector, err := NewConnector(ConnectorConfig{Executor: executor, Now: executor.now,
		Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) },
		Transport: pollTransportFunc(func(_ context.Context, poll workerproto.Poll) (workerproto.Response, error) {
			if len(poll.EventBatches) != 1 || strings.Contains(string(poll.EventBatches[0].Events[0].Payload), "private-role") {
				t.Errorf("poll %d sent %+v, want the event without its content", step, poll.EventBatches)
			}
			return workerproto.Response{Version: workerproto.Version, PollRef: poll.PollRef, ServerTime: executor.now(), EventAcknowledgements: steps[step].acks}, steps[step].down
		})})
	if err != nil {
		t.Fatal(err)
	}
	for ; step < len(steps); step++ {
		err, want := connector.PollOnce(t.Context()), steps[step].want
		if want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
			t.Fatalf("poll %d = %v, want %q", step, err, want)
		}
	}
}

// An event that is not the next one of the session has no place in its stream. A person must hear
// that the activity stopped, and what came before must still go out.
func TestAnEventOutOfPlaceHoldsTheStreamAndIsReported(t *testing.T) {
	executor, api, _ := newOriginFixture(t)
	gap := api.events[0]
	gap.ID, gap.Sequence = "evt-3", 3
	api.events = append(api.events, gap)
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "held", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
	batches, err := executor.collectActivity(context.Background(), maximumPollBytes)
	if err == nil || err.Error() != "activity of session held is held at event 2 (session.created): the worker cannot send it" {
		t.Fatalf("event out of place = %v, want it reported", err)
	}
	if len(batches) != 1 || len(batches[0].Events) != 1 || batches[0].Events[0].Sequence != 1 {
		t.Fatalf("batches = %+v, want the event before it", batches)
	}
}

// The report reaches a terminal, so a type the worker rejected stays out of it.
func TestAnInvalidEventTypeIsNotPrinted(t *testing.T) {
	for _, kind := range []string{"clear\x1b[2J", strings.Repeat("x", 4096)} {
		executor, api, _ := newOriginFixture(t)
		api.events[0].Type = kind
		bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "held", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
		batches, err := executor.collectActivity(context.Background(), maximumPollBytes)
		if err == nil || err.Error() != "activity of session held is held at event 1 (invalid): the worker cannot send it" || len(batches) != 0 {
			t.Fatalf("invalid type = %d batches, %.200q", len(batches), err)
		}
	}
}
