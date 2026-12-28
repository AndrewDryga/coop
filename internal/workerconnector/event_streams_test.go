package workerconnector

import (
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
