package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// Quiescence counts native work rather than HTTP requests or warm runtime slots. A controller
// must stop new submissions before using this snapshot to decide whether to restart its worker.
type Quiescence struct {
	ActiveTurns      int  `json:"active_turns"`
	ActiveOperations int  `json:"active_operations"`
	ActiveSessions   int  `json:"active_sessions"`
	Idle             bool `json:"idle"`
}

// ReadQuiescence observes the running service's committed WAL without acquiring its lifetime
// lock, migration or checkpoint. readonly_shm keeps a separate process's WAL index private;
// immutable=1 would silently ignore work accepted since the last checkpoint. A read-only
// filesystem mount also prevents sidecar creation if the daemon stops during this read.
// A cleanly stopped store has no -wal or -shm at all, and immutable=1 reads it completely
// without creating them, as ReadUsageSnapshot does.
func ReadQuiescence(ctx context.Context, root string) (Quiescence, error) {
	var out Quiescence
	path := filepath.Join(root, databaseName)
	query := url.Values{"mode": {"ro"}, "readonly_shm": {"1"}, "_pragma": {"busy_timeout(1000)"}}
	sidecars := []string{"", "-wal", "-shm", "-journal"}
	if stoppedCleanly(path) {
		query = url.Values{"mode": {"ro"}, "immutable": {"1"}, "_pragma": {"busy_timeout(1000)"}}
		sidecars = []string{""}
	}
	for _, suffix := range sidecars {
		info, err := os.Lstat(path + suffix)
		if suffix == "-journal" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		if !info.Mode().IsRegular() {
			return out, fmt.Errorf("session database%s is not a regular file", suffix)
		}
		if suffix == "-journal" && info.Size() > 0 {
			return out, errors.New("session database has an unfinished rollback journal")
		}
	}
	db, err := sql.Open("sqlite", sqliteFileURI(path, query))
	if err != nil {
		return out, fmt.Errorf("open session database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, fmt.Errorf("read session work: %w", err)
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return out, fmt.Errorf("read session schema: %w", err)
	}
	if version != SchemaVersion {
		return out, fmt.Errorf("unsupported session schema %d", version)
	}
	// Unknown states stay busy rather than becoming a false idle result after a schema change.
	// Recovery takes the operation lock before marking these non-replayable requests
	// uncertain. An executing request stays reserved/running, and Discard requires a
	// successful PlanDiscard. An uncertain plan cannot authorize cleanup.
	if err := tx.QueryRowContext(ctx, `SELECT
  (SELECT COUNT(*) FROM turns WHERE state NOT IN ('completed','failed','cancelled','interrupted','budget_exhausted')),
  (SELECT COUNT(*) FROM operations WHERE state NOT IN ('succeeded','failed') AND NOT (state='uncertain' AND method IN ('CreateRemoteSession','PlanDiscard','Discard'))),
  (SELECT COUNT(*) FROM sessions WHERE active_turn_id<>'' OR queued_turn_count<>0 OR activity<>'parked' OR state NOT IN ('open','exhausted','closed','discarded'))
 `).Scan(&out.ActiveTurns, &out.ActiveOperations, &out.ActiveSessions); err != nil {
		return out, fmt.Errorf("read active session work: %w", err)
	}
	dormant, err := countDormantValidations(ctx, tx)
	if err != nil {
		return out, fmt.Errorf("read dormant validations: %w", err)
	}
	out.ActiveOperations -= dormant
	out.Idle = out.ActiveTurns == 0 && out.ActiveOperations == 0 && out.ActiveSessions == 0
	return out, nil
}

// An uncertain acceptance cannot apply after cancellation: the service's runtime lock and
// CompleteTurn both require an awaiting candidate. Keep its receipt, and require exact saved
// request evidence before discounting it. Rejections can replay an applied decision and stay busy.
func countDormantValidations(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.request_hash, o.result, t.candidate_sha256
		FROM operations o JOIN turns t ON t.id=CASE WHEN json_valid(o.result)
			THEN json_extract(o.result, '$.TurnID') END
		JOIN sessions s ON s.id=t.session_id
		WHERE o.method='ValidateTurnCandidate' AND o.state='uncertain'
			AND o.resource_type='' AND o.resource_id=''
			AND t.session_id=CASE WHEN json_valid(o.result) THEN json_extract(o.result, '$.SessionID') END
			AND t.state='cancelled'
			AND s.state='discarded' AND s.activity='parked'
			AND s.active_turn_id='' AND s.queued_turn_count=0`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var hash, digest string
		var intent []byte
		if err := rows.Scan(&hash, &intent, &digest); err != nil {
			return 0, err
		}
		// This is the durable request written by sessionsvc.AcceptTurnCandidate.
		var request struct {
			SessionID, TurnID, Digest, Verdict string
		}
		if err := json.Unmarshal(intent, &request); err != nil || request.Verdict != "accept" ||
			request.SessionID == "" || request.TurnID == "" || len(request.Digest) != sha256.Size*2 || request.Digest != digest {
			continue
		}
		canonical, err := json.Marshal(request)
		if err != nil || !bytes.Equal(canonical, intent) {
			continue // Unknown fields, duplicate keys and alternate shapes are not proof.
		}
		wantHash, err := CanonicalRequestHash(request)
		if err == nil && hash == wantHash {
			count++
		}
	}
	return count, rows.Err()
}
