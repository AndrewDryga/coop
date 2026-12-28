package workerconnector

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestCapacityUsesOnlyMeasuredDaemonSlots(t *testing.T) {
	want := workerproto.Capacity{State: "eligible", SessionSlotsTotal: 4, SessionSlotsFree: 2,
		TurnSlotsTotal: 4, TurnSlotsFree: 2, WorkspaceSlotsTotal: 4, WorkspaceSlotsFree: 2}
	document, _ := json.Marshal(want)
	api := &capabilityAPI{response: document}
	if got, err := readCapacity(context.Background(), api); err != nil || got != want {
		t.Fatalf("capacity=%+v, want %+v", got, want)
	}
	if api.request.Method != "GET" || api.request.Path != "/v1/capacity" {
		t.Fatalf("request=%+v", api.request)
	}
	for _, api := range []*capabilityAPI{
		{err: errors.New("unavailable")},
		{response: []byte(`{}`)},
		{response: []byte(`null`)},
		{response: append(append([]byte(nil), document...), []byte(` {}`)...)},
		{response: []byte(`{"state":"eligible","session_slots_free":5,"session_slots_total":4}`)},
		{response: []byte(`{"state":"eligible","unknown":true}`)},
	} {
		if got, err := readCapacity(context.Background(), api); err == nil || got != (workerproto.Capacity{State: "busy"}) {
			t.Fatalf("unusable measurement advertised capacity: %+v", got)
		}
	}
	if got, err := readCapacity(context.Background(), nil); err == nil || got.State != "busy" || got.TurnSlotsFree != 0 {
		t.Fatalf("missing daemon advertised capacity: %+v", got)
	}
}

// Every poll waits for this read. A stuck local service held each poll for up to a minute, and the
// controller saw a busy worker while nobody was told why.
func TestAStuckCapacityReadIsBoundedAndReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck := true
		api := apiFunc(func(ctx context.Context, _ Request) (json.RawMessage, error) {
			if stuck {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return json.RawMessage(`{"state":"eligible","turn_slots_free":1,"turn_slots_total":1}`), nil
		})
		reports, said := NewLiveReports(api), []string{}
		read := func(ctx context.Context) workerproto.Capacity {
			return reports.Capacity(ctx, time.Now(), func(err error) { said = append(said, err.Error()) })
		}
		started := time.Now()
		for range 3 {
			if got := read(t.Context()); got != (workerproto.Capacity{State: "busy"}) {
				t.Fatalf("a failed read offered %+v", got)
			}
		}
		if took := time.Since(started); took != 3*capacityReadLimit {
			t.Fatalf("three reads took %s", took)
		}
		const failure = "this worker takes no new work: could not read its free capacity: context deadline exceeded"
		if len(said) != 1 || said[0] != failure {
			t.Fatalf("said %q, want the reason once", said)
		}
		stopping, stop := context.WithCancel(t.Context())
		stop()
		read(stopping)
		stuck = false
		if got := read(t.Context()); got.State != "eligible" || got.TurnSlotsFree != 1 {
			t.Fatalf("recovered capacity = %+v", got)
		}
		if len(said) != 2 || said[1] != "capacity read recovered (last error: "+failure+")" {
			t.Fatalf("said %q, want one recovery and nothing about the stop", said)
		}
	})
}

type apiFunc func(context.Context, Request) (json.RawMessage, error)

func (f apiFunc) Do(ctx context.Context, request Request) (json.RawMessage, error) {
	return f(ctx, request)
}
