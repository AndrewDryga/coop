package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

// ClosedSession is a controller session its session service proved closed or
// discarded more than ExecutionRetention ago: Job names it exactly and
// Fingerprint is the job snapshot its row names. Only that service can prove it;
// this store sees no session row.
type ClosedSession struct {
	Job         JobSnapshotRef
	Fingerprint string
}

// RemoveClosedSessions deletes the run records and the job snapshot of closed
// sessions, by the rule an ordinary run's record expires under: a session's
// records go only together, once every run recorded under its exact identity
// (its id and its job's scope) is sealed, owes no cleanup and ended more than
// ExecutionRetention before now. One run that is not keeps all of them, and a
// listing it cannot read whole removes nothing, because an unread record may be
// that run. A run of another session that reuses the id carries another scope
// and is never touched. The runs go before the snapshot, so a removal that stops
// halfway leaves the snapshot for the next pass, and a session whose snapshot is
// gone is done: the pass skips it without listing the folder. It reports how
// many sessions it removed whole.
func (e *Evidence) RemoveClosedSessions(ctx context.Context, sessions []ClosedSession, now time.Time) (int, error) {
	pending := map[string]ClosedSession{}
	var failures []error
	for _, closed := range sessions {
		if err := closed.Job.Validate(); err != nil || !randid.IsHex(closed.Fingerprint, 64) {
			failures = append(failures, fmt.Errorf("closed session %q: invalid network identity", closed.Job.SessionID))
			continue
		}
		if _, err := e.files.root.Lstat(snapshotRecord(closed.Fingerprint)); err != nil {
			continue // removed whole by an earlier pass, or never filtered on this host
		}
		pending[jobScopeOf(closed.Job)] = closed
	}
	if len(pending) == 0 {
		return 0, errors.Join(failures...)
	}
	page, err := e.ExecutionInventory()
	if err != nil {
		return 0, err
	}
	if page.Incomplete {
		return 0, errors.Join(append(failures, fmt.Errorf("%d network run records could not be read", page.Unreadable))...)
	}
	runs := map[string][]string{}
	held := map[string]bool{}
	for _, summary := range page.Executions {
		closed, ok := pending[summary.Scope]
		if !ok {
			continue
		}
		if summary.SessionID != closed.Job.SessionID || !summary.settledBefore(now) {
			held[summary.Scope] = true
			continue
		}
		runs[summary.Scope] = append(runs[summary.Scope], summary.ID)
	}
	removed := 0
	for scope, closed := range pending {
		if held[scope] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if err := e.files.removeClosedSession(ctx, closed, scope, runs[scope], now); err != nil {
			failures = append(failures, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(failures...)
}

// removeClosedSession removes one closed session's runs, each read again under
// its own lock, then its job snapshot. A run that no longer satisfies the rule
// keeps the snapshot, so the next pass looks at the session again.
func (s *Store) removeClosedSession(ctx context.Context, closed ClosedSession, scope string, runs []string, now time.Time) error {
	for _, id := range runs {
		_, err := s.removeExecution(ctx, id, func(run ExecutionSummary) bool {
			return run.Scope == scope && run.SessionID == closed.Job.SessionID && run.settledBefore(now)
		})
		if err != nil {
			return err
		}
		if _, err := s.execution(id); !errors.Is(err, ErrEvidenceUnavailable) {
			return fmt.Errorf("closed session %q: network run %s stays", closed.Job.SessionID, id)
		}
	}
	return s.lockSnapshots(ctx, func() error {
		// A snapshot an admission marked is the project snapshot retention's to judge.
		if _, err := s.root.Lstat(admittedRecord(closed.Fingerprint)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("closed session %q: its network snapshot is marked as admitted", closed.Job.SessionID)
		}
		name := snapshotRecord(closed.Fingerprint)
		info, err := s.root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		data, err := s.read(name)
		if err != nil {
			return err
		}
		// Only the snapshot this exact session's job captured, as a private file: anything else
		// under its name stays for a person to look at.
		var snapshot egress.Snapshot
		if privateInfo(info, false) != nil || json.Unmarshal(data, &snapshot) != nil || snapshot.ValidateRecorded() != nil ||
			snapshot.Fingerprint != closed.Fingerprint || snapshot.Scope != scope {
			return fmt.Errorf("closed session %q: its network snapshot does not read as its own", closed.Job.SessionID)
		}
		// No directory sync: a removal a crash undoes is found again by the next pass.
		return s.root.Remove(name)
	})
}
