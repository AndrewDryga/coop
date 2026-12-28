package workerconnector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A worker whose clock runs ahead sees every lease as expired. The error says so, since "lease
// has expired" alone sends a person to the controller.
func TestPollOnceNamesAWorkerClockAheadOfTheController(t *testing.T) {
	controller := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name  string
		skew  time.Duration
		lease time.Duration
		ahead bool
	}{
		{name: "clocks agree", lease: time.Minute},
		{name: "ahead within the lease", skew: 30 * time.Second, lease: time.Minute},
		{name: "ahead past the lease", skew: 5 * time.Minute, lease: time.Minute, ahead: true},
		{name: "a lease that ended for both", skew: 5 * time.Minute, lease: -time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker := func() time.Time { return controller.Add(test.skew) }
			api := &fakeAPI{response: []byte(`{"operation":{"id":"create-1","state":"succeeded"},"session":{"id":"coop-session-1","revision":2}}`)}
			executor, err := NewExecutor(ExecutorConfig{API: api, JournalDir: t.TempDir(), Now: worker, WorkerID: "worker-a"})
			if err != nil {
				t.Fatal(err)
			}
			connector, err := NewConnector(ConnectorConfig{
				Executor: executor, Now: worker,
				Hello: func(_ context.Context, clock time.Time) workerproto.WorkerHello { return hello(clock) },
				Transport: &scriptedTransport{responses: []workerproto.Response{{
					Version: workerproto.Version, PollRef: "poll:worker-a:1", ServerTime: controller,
					Commands: []workerproto.Command{createCommand(controller.Add(test.lease))},
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			err = connector.PollOnce(context.Background())
			if errors.Is(err, errClockAhead) != test.ahead {
				t.Fatalf("PollOnce err = %v, want the clock named: %t", err, test.ahead)
			}
			if expired := test.ahead || test.lease < 0; errors.Is(err, ErrLeaseExpired) != expired {
				t.Fatalf("PollOnce err = %v, want the lease expired: %t", err, expired)
			}
		})
	}
}
