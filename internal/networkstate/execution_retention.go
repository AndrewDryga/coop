package networkstate

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/randid"
)

// ExecutionRetention is how long a finished run's record is kept after the run
// ended. Every settle pass reads every record, so keeping them all made each
// filtered launch slower forever. A run still owed cleanup has no limit: its
// record is the only map of what is left to remove. A run that belongs to a
// controller session is not judged here: the session's evidence and its sealed
// receipt are built from its runs, and only the session service that holds the
// session's row can tell it closed (RemoveClosedSessions, session_retention.go).
// A `coop acp` editor session has no row, so its runs are judged here, together.
const ExecutionRetention = 90 * 24 * time.Hour

// Expired reports whether retention may remove this run's record: it belongs to
// no session or to an editor session, its receipt is sealed, nothing it created
// is left to clean up, and it ended more than ExecutionRetention before now. An
// editor session's run also waits for that session's other runs
// (ExecutionPage.Expired).
func (s ExecutionSummary) Expired(now time.Time) bool {
	return (s.SessionID == "" || editorSession(s.SessionID)) && s.settledBefore(now)
}

// editorSession reports whether a run's session id names a `coop acp` editor
// session: "acp-" and its supervisor's 16 hex digits (cli acpChildCapture). A
// controller session's id has another form (session.randomID), so its runs stay
// for its session service to remove.
func editorSession(id string) bool {
	supervisor, found := strings.CutPrefix(id, "acp-")
	return found && randid.IsHex(supervisor, 16)
}

// Expired names the listed runs retention may remove: each one Expired allows,
// but an editor session's only once every listed run of that session is settled
// past the window, so a session with a box still running keeps all its records.
// A listing not read whole removes no editor session's run: an unread record may
// be its running box. A supervisor that started no box for 90 days loses them,
// as it loses its snapshot (snapshot_retention.go).
func (p ExecutionPage) Expired(now time.Time) []string {
	held := map[string]bool{}
	for _, summary := range p.Executions {
		if editorSession(summary.SessionID) && (p.Incomplete || !summary.settledBefore(now)) {
			held[summary.SessionID] = true
		}
	}
	var expired []string
	for _, summary := range p.Executions {
		if summary.Expired(now) && !held[summary.SessionID] {
			expired = append(expired, summary.ID)
		}
	}
	return expired
}

// settledBefore reports whether the run's receipt is sealed, nothing it created
// is left to clean up, and it ended more than ExecutionRetention before now.
func (s ExecutionSummary) settledBefore(now time.Time) bool {
	return s.Final && !s.CleanupPending && now.Sub(s.EndedAt) > ExecutionRetention
}

// RemoveExpired deletes one run's record once Expired allows it, and reports
// whether it did. The summary that named the run may be stale, so the record is
// read again under the run's own lock, where no writer can change it: one that
// does not read and validate, is owed cleanup or is not old enough is kept. One
// already gone was taken by another settle pass.
func (e *Evidence) RemoveExpired(ctx context.Context, id string, now time.Time) (bool, error) {
	return e.files.removeExecution(ctx, id, func(s ExecutionSummary) bool { return s.Expired(now) })
}

// removeExecution deletes one run's record when the record, read again under
// the run's own lock, still satisfies removable.
func (s *Store) removeExecution(ctx context.Context, id string, removable func(ExecutionSummary) bool) (bool, error) {
	removed := false
	err := s.lockExecution(ctx, id, func() error {
		// read follows a link only inside the store, and a record must validate
		// under its own name, so a link planted under a record's name fails here
		// and is never removed.
		record, err := s.execution(id)
		if errors.Is(err, ErrEvidenceUnavailable) {
			return nil
		}
		if err != nil {
			return err
		}
		if !removable(summarize(record)) {
			return nil
		}
		// os.Root unlinks the name itself. No directory sync: a removal a crash
		// undoes leaves an expired record that the next pass removes again.
		if err := s.root.Remove("execution-" + id + ".json"); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}
