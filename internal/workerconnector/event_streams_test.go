package workerconnector

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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

// An event the worker may not send stops that session's activity for good, so a person must hear of
// it, and what came before it must still go out.
func TestAnEventTheWorkerCannotSendIsReported(t *testing.T) {
	executor, api, _ := newOriginFixture(t)
	unsendable := api.events[0]
	unsendable.ID, unsendable.Sequence, unsendable.Type, unsendable.Payload = "evt-2", 2, "network", json.RawMessage(`{"version":2}`)
	api.events = append(api.events, unsendable)
	bindStreamUnderOrigin(t, executor, eventStream{SessionRef: "held", PlacementGeneration: 1, CoopSessionID: "coop-session-1"})
	batches, err := executor.collectActivity(context.Background(), maximumPollBytes)
	if err == nil || err.Error() != "activity of session held is held at event 2 (network): the worker cannot send it" {
		t.Fatalf("unsendable event = %v, want it reported", err)
	}
	if len(batches) != 1 || len(batches[0].Events) != 1 || batches[0].Events[0].Sequence != 1 {
		t.Fatalf("batches = %+v, want the event before it", batches)
	}
}
