package sessionsvc

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/session"
)

// Only a filtered session this store proves closed or discarded past retention, and that no
// runtime may still hold, hands its network records to the store's removal.
func TestClosedSessionNetworksNameOnlySessionsProvenClosedPastRetention(t *testing.T) {
	service := storageTestService(t, storageTestRepo(t))
	now := time.Now()
	old := now.Add(-networkstate.ExecutionRetention - time.Hour)
	digest := strings.Repeat("a", 64)
	filtered := func(id string, state session.SessionState, updated time.Time) session.Session {
		return session.Session{ID: id, State: state, UpdatedAt: updated, NetworkMode: string(egress.Filtered),
			NetworkFingerprint: strings.Repeat("f", 64), JobDigest: digest}
	}
	quarantined := filtered("quarantined", session.SessionClosed, old)
	service.quarantined[quarantined.ID] = struct{}{}
	unbound := filtered("no-job", session.SessionClosed, old)
	unbound.JobDigest = ""
	sessions := []session.Session{
		filtered("closed", session.SessionClosed, old),
		filtered("discarded", session.SessionDiscarded, old),
		filtered("open", session.SessionOpen, old),
		filtered("exhausted", session.SessionExhausted, old),
		filtered("recently-closed", session.SessionClosed, now.Add(-networkstate.ExecutionRetention+time.Hour)),
		{ID: "open-network", State: session.SessionClosed, UpdatedAt: old, NetworkMode: string(egress.Open), JobDigest: digest},
		quarantined,
		unbound,
	}

	closed, err := service.closedSessionNetworks(context.Background(), sessions, now)
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, c := range closed {
		if c.Job.JobDigest != digest || c.Fingerprint != strings.Repeat("f", 64) {
			t.Fatalf("closed session %q carries the wrong identity: %+v", c.Job.SessionID, c)
		}
		named = append(named, c.Job.SessionID)
	}
	if want := []string{"closed", "discarded"}; !slices.Equal(named, want) {
		t.Fatalf("named %v, want %v", named, want)
	}

	// A host that never recorded a filtered run has nothing to remove and no problem to report.
	if removed, err := service.expireClosedSessionNetworks(context.Background(), sessions, now); removed != 0 || err != nil {
		t.Fatalf("with no network folder = %d, %v", removed, err)
	}
}
