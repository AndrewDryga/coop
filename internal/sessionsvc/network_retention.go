package sessionsvc

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/session"
)

// expireClosedSessionNetworks removes the network records of the filtered sessions this store
// proves closed long ago: their runs and their job's snapshot. The network store keeps every
// session's records because it cannot see a session row; this service can. It reports how many
// sessions it removed whole.
func (s *Service) expireClosedSessionNetworks(ctx context.Context, sessions []session.Session, now time.Time) (int, error) {
	closed, err := s.closedSessionNetworks(ctx, sessions, now)
	if err != nil || len(closed) == 0 {
		return 0, err
	}
	root, err := box.NetworkStatePath()
	if err != nil {
		return 0, err
	}
	evidence, err := networkstate.OpenEvidence(root, nil)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // no filtered run was ever recorded on this host
	}
	if err != nil {
		return 0, err
	}
	defer evidence.Close()
	return evidence.RemoveClosedSessions(ctx, closed, now)
}

// closedSessionNetworks names the filtered sessions whose network records may go: closed or
// discarded more than networkstate.ExecutionRetention before now, by the row's last update, which
// is never earlier than the close. A session that is open or exhausted, quarantined, or retired
// from quarantine with its runtime left untouched keeps them; so does every session when the
// retired list cannot be read. The network store still judges each run as it judges an ordinary
// one.
func (s *Service) closedSessionNetworks(ctx context.Context, sessions []session.Session, now time.Time) ([]networkstate.ClosedSession, error) {
	retired, err := s.store.RetiredQuarantinedSessions(ctx)
	if err != nil {
		return nil, err
	}
	runtimeMayHold := make(map[string]bool, len(retired))
	for _, id := range retired {
		runtimeMayHold[id] = true
	}
	var closed []networkstate.ClosedSession
	for _, sess := range sessions {
		if sess.State != session.SessionClosed && sess.State != session.SessionDiscarded ||
			now.Sub(sess.UpdatedAt) <= networkstate.ExecutionRetention ||
			sess.NetworkMode != string(egress.Filtered) || sess.NetworkFingerprint == "" || !validSessionDigest(sess.JobDigest) ||
			runtimeMayHold[sess.ID] || s.sessionQuarantined(sess.ID) {
			continue
		}
		closed = append(closed, networkstate.ClosedSession{
			Job:         networkstate.JobSnapshotRef{JobDigest: sess.JobDigest, SessionID: sess.ID},
			Fingerprint: sess.NetworkFingerprint,
		})
	}
	return closed, nil
}
