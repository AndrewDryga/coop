package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/randid"
	_ "modernc.org/sqlite"
)

const (
	databaseName = "session.sqlite"
	lockName     = "lock"
	busyTimeout  = 5000
)

type Store struct {
	db       *sql.DB
	lock     *os.File
	root     string
	identity string
	clock    func() time.Time
	id       func(string) string

	closeOnce sync.Once
	closeErr  error

	eventRowScanned func() // test hook: counts rows ListEventPage reads
}

func Open(root string) (*Store, error) {
	settings := options{clock: func() time.Time { return time.Now().UTC() }, id: randomID}
	return openStore(root, settings, true)
}

func openStore(root string, settings options, prepareCurrentSchema bool) (*Store, error) {
	if root == "" {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "state root is required"}
	}
	if err := ensureStateRoot(root); err != nil {
		return nil, err
	}
	lock, err := openStateLock(filepath.Join(root, lockName))
	if err != nil {
		return nil, err
	}
	databasePath := filepath.Join(root, databaseName)
	if err := ensureDatabaseFile(databasePath); err != nil {
		return nil, closeStateLock(lock, err)
	}
	// Connection pragmas live in the DSN, not in one-off Execs: the driver discards a connection
	// whose call a context interrupted, and the replacement would otherwise run with
	// busy_timeout 0 (an instant SQLITE_BUSY under any writer) and foreign keys off.
	db, err := sql.Open("sqlite", sqliteFileURI(databasePath, url.Values{"_pragma": {
		fmt.Sprintf("busy_timeout(%d)", busyTimeout), "foreign_keys(1)"}}))
	if err != nil {
		return nil, closeStateLock(lock, fmt.Errorf("open session database: %w", err))
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	closeOnError := func(err error) (*Store, error) {
		return nil, closeStateLock(lock, errors.Join(err, db.Close()))
	}
	if err := db.Ping(); err != nil {
		return closeOnError(fmt.Errorf("ping session database: %w", err))
	}
	if prepareCurrentSchema {
		if err := verifyWALMode(db); err != nil {
			return closeOnError(err)
		}
		if err := migrate(db, databasePath); err != nil {
			return closeOnError(err)
		}
	}
	store := &Store{db: db, lock: lock, root: root, clock: settings.clock, id: settings.id}
	if prepareCurrentSchema {
		if err := store.loadIdentity(); err != nil {
			return closeOnError(err)
		}
	}
	return store, nil
}

// verifyWALMode switches the connection into WAL mode and confirms the switch actually took.
// SQLite silently keeps the prior journal mode instead of erroring when WAL isn't available
// (an in-memory database, or a connection that asserts the file is immutable), and every
// Store method depends on WAL's concurrent-reader guarantees, so a silent non-WAL file has to
// fail loudly here rather than surface later as a confusing lock error.
func verifyWALMode(db *sql.DB) error {
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
		return fmt.Errorf("enable WAL: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("enable WAL: got %q", journalMode)
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var errs []error
		if s.db != nil {
			errs = append(errs, s.db.Close())
		}
		if s.lock != nil {
			if err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN); err != nil {
				errs = append(errs, fmt.Errorf("release session state lock: %w", err))
			}
			if err := s.lock.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close session state lock: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func (s *Store) Root() string { return s.root }

func (s *Store) ID() string { return s.identity }

// OwnsSessionFork proves that this store created the session row. A row with no binding, or one
// bound to another store, cannot acquire ownership merely because it lives in this database now.
func (s *Store) OwnsSessionFork(ctx context.Context, sessionID string) (bool, error) {
	var owner string
	err := s.db.QueryRowContext(ctx, `SELECT store_id FROM session_owner_bindings WHERE session_id = ?`, sessionID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read session fork owner binding: %w", err)
	}
	return owner == s.identity, nil
}

func (s *Store) loadIdentity() error {
	if err := s.db.QueryRow(`SELECT id FROM store_identity WHERE slot = 1`).Scan(&s.identity); err != nil {
		return fmt.Errorf("read session store identity: %w", err)
	}
	if !validStoreID(s.identity) {
		return errors.New("invalid session store identity")
	}
	return nil
}

func validStoreID(value string) bool {
	if !strings.HasPrefix(value, "store_") || len(value) != len("store_")+32 {
		return false
	}
	for _, r := range value[len("store_"):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func ensureStateRoot(root string) error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create state root: %w", err)
		}
		info, err = os.Lstat(root)
	}
	if err != nil {
		return fmt.Errorf("inspect state root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("state root is a symlink")
	}
	if !info.IsDir() {
		return fmt.Errorf("state root is not a directory")
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return fmt.Errorf("protect state root: %w", err)
	}
	return nil
}

func ensureDatabaseFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		file, createErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if createErr != nil {
			return fmt.Errorf("create session database: %w", createErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return fmt.Errorf("close new session database: %w", closeErr)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("inspect session database: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("session database is a symlink")
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("session database is not a regular file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("protect session database: %w", err)
	}
	return nil
}

func openStateLock(path string) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("session state lock is a symlink")
		}
		if errors.Is(err, syscall.EISDIR) {
			return nil, errors.New("session state lock is not a regular file")
		}
		return nil, fmt.Errorf("open session state lock: %w", err)
	}
	closeOnError := func(err error) (*os.File, error) {
		_ = lock.Close()
		return nil, err
	}
	info, err := lock.Stat()
	if err != nil {
		return closeOnError(fmt.Errorf("inspect session state lock: %w", err))
	}
	if !info.Mode().IsRegular() {
		return closeOnError(errors.New("session state lock is not a regular file"))
	}
	if err := lock.Chmod(0o600); err != nil {
		return closeOnError(fmt.Errorf("protect session state lock: %w", err))
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return closeOnError(errors.New("another session daemon owns this state root"))
		}
		return closeOnError(fmt.Errorf("lock session state root: %w", err))
	}
	return lock, nil
}

func closeStateLock(lock *os.File, err error) error {
	if lock == nil {
		return err
	}
	return errors.Join(err, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
}

// randomID mints a durable ID: prefix, an underscore and 16 random bytes in hex.
func randomID(prefix string) string { return prefix + "_" + randid.Hex(16) }

func (s *Store) now() time.Time { return s.clock().UTC() }

func (s *Store) begin(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, nil)
}

func validateOperation(method, key, hash string) error {
	if method == "" || len(method) > MaxMethodBytes || strings.IndexByte(method, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid operation method"}
	}
	if key == "" || len(key) > MaxIdempotencyKeyBytes || strings.IndexByte(key, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid idempotency key"}
	}
	if hash == "" {
		return &Error{Code: CodeInvalidRequest, Detail: "request hash is required"}
	}
	return nil
}

func (s *Store) reserveOperationTx(ctx context.Context, tx *sql.Tx, method, key, hash string) (Operation, bool, error) {
	if err := validateOperation(method, key, hash); err != nil {
		return Operation{}, false, err
	}
	op, err := scanOperation(tx.QueryRowContext(ctx, `
		SELECT id, method, idempotency_key, request_hash, state, resource_type,
		       resource_id, result, error_code, error_detail, created_at, updated_at
		FROM operations WHERE idempotency_key = ?`, key))
	if err == nil {
		if op.Method != method || op.RequestHash != hash {
			return Operation{}, false, &Error{Code: CodeIdempotencyConflict, Detail: "idempotency key is bound to another request"}
		}
		return op, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Operation{}, false, fmt.Errorf("lookup operation: %w", err)
	}
	now := s.now()
	op = Operation{
		ID:             s.id("op"),
		Method:         method,
		IdempotencyKey: key,
		RequestHash:    hash,
		State:          OperationReserved,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO operations
		(id, method, idempotency_key, request_hash, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, op.ID, op.Method, op.IdempotencyKey, op.RequestHash,
		string(op.State), now.UnixNano(), now.UnixNano()); err != nil {
		return Operation{}, false, fmt.Errorf("reserve operation: %w", err)
	}
	return op, false, nil
}

func (s *Store) ReserveOperation(ctx context.Context, method, key string, request any) (Operation, bool, error) {
	hash, err := CanonicalRequestHash(request)
	if err != nil {
		return Operation{}, false, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Operation{}, false, fmt.Errorf("begin operation: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, method, key, hash)
	if err != nil {
		return Operation{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Operation{}, false, fmt.Errorf("commit operation: %w", err)
	}
	return op, replay, nil
}

// FenceOperation linearizes a caller revoking authority against an exact
// mutation that may or may not have reached Coop. An absent or merely reserved
// operation is made terminal before execution. Once an operation is running or
// terminal, its existing state and resource remain the only source of truth.
func (s *Store) FenceOperation(ctx context.Context, method, key string, request any) (Operation, error) {
	hash, err := CanonicalRequestHash(request)
	if err != nil {
		return Operation{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Operation{}, fmt.Errorf("begin operation fence: %w", err)
	}
	defer tx.Rollback()
	op, _, err := s.reserveOperationTx(ctx, tx, method, key, hash)
	if err != nil {
		return Operation{}, err
	}
	if op.State == OperationReserved {
		if err := s.completeFailureTx(tx, op.ID, CodeOperationFenced, "operation was fenced before execution"); err != nil {
			return Operation{}, err
		}
		op, err = scanOperation(tx.QueryRowContext(ctx, `
			SELECT id, method, idempotency_key, request_hash, state, resource_type,
			       resource_id, result, error_code, error_detail, created_at, updated_at
			FROM operations WHERE id = ?`, op.ID))
		if err != nil {
			return Operation{}, fmt.Errorf("read fenced operation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Operation{}, fmt.Errorf("commit operation fence: %w", err)
	}
	return op, nil
}

// MarkOperationRunning durably records the intent that makes a cross-process operation
// recoverable. The result column is deliberately reused so the reservation and its intent
// commit in one small transaction; a retry must present the exact same bytes.
func (s *Store) MarkOperationRunning(ctx context.Context, operationID string, intent []byte) error {
	if operationID == "" || !validBoundedText(operationID, MaxIDBytes) {
		return &Error{Code: CodeInvalidRequest, Detail: "operation id is required"}
	}
	if len(intent) == 0 || len(intent) > MaxOperationResultBytes {
		return &Error{Code: CodeInvalidRequest, Detail: "operation intent is outside bounds"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin operation intent: %w", err)
	}
	defer tx.Rollback()
	var state OperationState
	var current []byte
	if err := tx.QueryRowContext(ctx, "SELECT state, result FROM operations WHERE id = ?", operationID).Scan(&state, &current); errors.Is(err, sql.ErrNoRows) {
		return ErrOperationNotFound
	} else if err != nil {
		return fmt.Errorf("read operation intent: %w", err)
	}
	switch state {
	case OperationReserved:
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET state = ?, result = ?, updated_at = ? WHERE id = ?`,
			string(OperationRunning), intent, s.now().UnixNano(), operationID); err != nil {
			return fmt.Errorf("mark operation running: %w", err)
		}
	case OperationRunning:
		if !bytes.Equal(current, intent) {
			return &Error{Code: ErrOperationIntentConflict.Code, Detail: "operation intent differs from the recorded intent"}
		}
		return nil
	default:
		return &Error{Code: CodeInvalidRequest, Detail: "operation is already terminal"}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation intent: %w", err)
	}
	return nil
}

// MarkOperationUncertain preserves the recorded intent while making a running
// operation non-replayable after its external outcome is unknown.
func (s *Store) MarkOperationUncertain(ctx context.Context, operationID string) error {
	if operationID == "" || !validBoundedText(operationID, MaxIDBytes) {
		return &Error{Code: CodeInvalidRequest, Detail: "operation id is required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin uncertain operation: %w", err)
	}
	defer tx.Rollback()
	var state OperationState
	if err := tx.QueryRowContext(ctx, "SELECT state FROM operations WHERE id = ?", operationID).Scan(&state); errors.Is(err, sql.ErrNoRows) {
		return ErrOperationNotFound
	} else if err != nil {
		return fmt.Errorf("read uncertain operation state: %w", err)
	}
	switch state {
	case OperationUncertain:
		return nil
	case OperationRunning:
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET state = ?, error_code = ?, error_detail = ?, updated_at = ? WHERE id = ?`,
			string(OperationUncertain), string(CodeOperationUncertain), "operation outcome is unknown", s.now().UnixNano(), operationID); err != nil {
			return fmt.Errorf("mark operation uncertain: %w", err)
		}
	default:
		return &Error{Code: CodeInvalidRequest, Detail: "operation is not running"}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit uncertain operation: %w", err)
	}
	return nil
}

// ReconcileOperation applies a watchdog transition only to the exact snapshot
// the watchdog inspected. Timestamp, intent bytes, and resource identity form
// the mutable snapshot, so a concurrent replay or receipt wins even under a
// fixed/coarse clock and stale reconciliation becomes a harmless no-op.
func (s *Store) ReconcileOperation(
	ctx context.Context,
	operation Operation,
	state OperationState,
	code ErrorCode,
	detail string,
) (bool, error) {
	if operation.ID == "" || (state != OperationFailed && state != OperationUncertain) {
		return false, &Error{Code: CodeInvalidRequest, Detail: "invalid operation reconciliation"}
	}
	detail = boundedErrorDetail(detail)
	result, err := s.db.ExecContext(ctx, `
		UPDATE operations SET state = ?, error_code = ?, error_detail = ?, updated_at = ?
		WHERE id = ? AND state = ? AND updated_at = ?
		  AND resource_type = ? AND resource_id = ? AND result IS ?`,
		string(state), string(code), detail, s.now().UnixNano(),
		operation.ID, string(operation.State), operation.UpdatedAt.UnixNano(),
		operation.ResourceType, operation.ResourceID, operation.Result,
	)
	if err != nil {
		return false, fmt.Errorf("reconcile operation: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// RecordPublicationRetry retains the exact running intent. A later receipt or
// changed intent wins over a diagnostic from an older attempt.
func (s *Store) RecordPublicationRetry(ctx context.Context, operation Operation, code ErrorCode, detail string) error {
	if operation.ID == "" || operation.Method != "PublishReview" || operation.State != OperationRunning || code == "" {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid publication retry diagnostic"}
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE operations SET error_code = ?, error_detail = ?, updated_at = ?
		WHERE id = ? AND method = 'PublishReview' AND state = ? AND updated_at = ?
		  AND resource_type = ? AND resource_id = ? AND result IS ?`,
		string(code), boundedErrorDetail(detail), s.now().UnixNano(), operation.ID,
		string(OperationRunning), operation.UpdatedAt.UnixNano(), operation.ResourceType, operation.ResourceID, operation.Result)
	return err
}

func (s *Store) CompleteOperation(ctx context.Context, id, resourceType, resourceID string, result []byte) error {
	if len(result) > MaxOperationResultBytes {
		return &Error{Code: CodeInvalidRequest, Detail: "operation result is too large"}
	}
	return s.updateOperation(ctx, id, OperationSucceeded, resourceType, resourceID, result, "", "")
}

func (s *Store) FailOperation(ctx context.Context, id string, code ErrorCode, detail string) error {
	if code == "" {
		return &Error{Code: CodeInvalidRequest, Detail: "operation error code is required"}
	}
	if len(detail) > MaxErrorDetailBytes || !utf8.ValidString(detail) {
		return &Error{Code: CodeInvalidRequest, Detail: "operation error detail is outside bounds"}
	}
	if id == "" {
		return &Error{Code: CodeInvalidRequest, Detail: "operation id is required"}
	}
	detail = boundedErrorDetail(detail)
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin operation failure: %w", err)
	}
	defer tx.Rollback()
	var current OperationState
	if err := tx.QueryRowContext(ctx, "SELECT state FROM operations WHERE id = ?", id).Scan(&current); errors.Is(err, sql.ErrNoRows) {
		return ErrOperationNotFound
	} else if err != nil {
		return fmt.Errorf("read operation state: %w", err)
	}
	if current != OperationReserved && current != OperationRunning && current != OperationUncertain {
		return &Error{Code: CodeInvalidRequest, Detail: "operation is already terminal"}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE operations SET state = ?, error_code = ?, error_detail = ?, updated_at = ? WHERE id = ?`,
		string(OperationFailed), string(code), detail, s.now().UnixNano(), id); err != nil {
		return fmt.Errorf("fail operation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation failure: %w", err)
	}
	return nil
}

func (s *Store) updateOperation(ctx context.Context, id string, state OperationState, resourceType, resourceID string, result []byte, code ErrorCode, detail string) error {
	if id == "" {
		return &Error{Code: CodeInvalidRequest, Detail: "operation id is required"}
	}
	if len(result) > MaxOperationResultBytes {
		return &Error{Code: CodeInvalidRequest, Detail: "operation result is too large"}
	}
	detail = boundedErrorDetail(detail)
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin operation update: %w", err)
	}
	defer tx.Rollback()
	var current OperationState
	if err := tx.QueryRowContext(ctx, "SELECT state FROM operations WHERE id = ?", id).Scan(&current); errors.Is(err, sql.ErrNoRows) {
		return ErrOperationNotFound
	} else if err != nil {
		return fmt.Errorf("read operation state: %w", err)
	}
	if current != OperationReserved && current != OperationRunning && current != OperationUncertain {
		return &Error{Code: CodeInvalidRequest, Detail: "operation is already terminal"}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE operations SET state = ?, resource_type = ?, resource_id = ?, result = ?,
		       error_code = ?, error_detail = ?, updated_at = ? WHERE id = ?`,
		string(state), resourceType, resourceID, result, string(code), detail, s.now().UnixNano(), id); err != nil {
		return fmt.Errorf("update operation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation update: %w", err)
	}
	return nil
}

func (s *Store) GetOperation(ctx context.Context, key string) (Operation, error) {
	return s.getOperation(ctx, `WHERE idempotency_key = ?`, key)
}

func (s *Store) GetOperationByID(ctx context.Context, id string) (Operation, error) {
	return s.getOperation(ctx, `WHERE id = ?`, id)
}

// A partially restored workspace remains fenced across process death. The
// operation intent is the authority; a missing in-memory lock proves nothing.
const pendingWorkspaceRestore = `SELECT EXISTS (
		SELECT 1 FROM operations WHERE method = 'RestoreWorkspaceCheckpoint'
		AND state IN ('running', 'uncertain') AND id <> ?
		AND CASE WHEN json_valid(result) THEN json_extract(result, '$.session_id') = ? ELSE 1 END
	)`

func (s *Store) HasPendingWorkspaceRestore(ctx context.Context, sessionID, exceptOperation string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, pendingWorkspaceRestore, exceptOperation, sessionID).Scan(&pending)
	return pending, err
}

// CheckpointReceipts counts successful local captures, even after their
// bundles have been released. Only the controller knows what it retained.
func (s *Store) CheckpointReceipts(ctx context.Context, sessionID string) (int, time.Time, error) {
	var count int
	var last sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(updated_at) FROM operations
		WHERE method = 'CheckpointWorkspace' AND state = 'succeeded'
		AND CASE WHEN json_valid(result) THEN json_extract(result, '$.session_id') = ? ELSE 0 END`,
		sessionID).Scan(&count, &last)
	if err != nil || !last.Valid {
		return count, time.Time{}, err
	}
	return count, fromUnixNano(last.Int64), nil
}

// ListIncompleteOperations returns every durable mutation that has not reached
// a terminal receipt. Reserved rows are included because a process can crash
// between admission and persisting its recoverable running intent.
func (s *Store) ListIncompleteOperations(ctx context.Context) ([]Operation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, method, idempotency_key, request_hash, state, resource_type,
		       resource_id, result, error_code, error_detail, created_at, updated_at
		FROM operations WHERE state IN (?, ?) ORDER BY updated_at, id`,
		string(OperationReserved), string(OperationRunning))
	if err != nil {
		return nil, fmt.Errorf("list incomplete operations: %w", err)
	}
	defer rows.Close()
	var operations []Operation
	for rows.Next() {
		op, err := scanOperationRows(rows)
		if err != nil {
			return nil, fmt.Errorf("scan incomplete operation: %w", err)
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list incomplete operations: %w", err)
	}
	return operations, nil
}

// Artifact ownership is a local journal fact, never the controller's opaque
// session_ref. Historical records without this fact are deliberately retained.
const sessionArtifactOperationIDs = `SELECT id FROM operations
		WHERE method = ?
		AND CASE WHEN json_valid(result) THEN json_extract(result, '$.session_id') = ? ELSE 0 END
		ORDER BY created_at, id`

func (s *Store) ListSessionArtifactOperationIDs(ctx context.Context, method, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, sessionArtifactOperationIDs, method, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) getOperation(ctx context.Context, where string, arg string) (Operation, error) {
	op, err := scanOperation(s.db.QueryRowContext(ctx, `
		SELECT id, method, idempotency_key, request_hash, state, resource_type,
		       resource_id, result, error_code, error_detail, created_at, updated_at
		FROM operations `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, ErrOperationNotFound
	}
	if err != nil {
		return Operation{}, fmt.Errorf("get operation: %w", err)
	}
	return op, nil
}

func scanOperation(row *sql.Row) (Operation, error) {
	return scanOperationValue(row.Scan)
}

type operationScanner interface {
	Scan(...any) error
}

func scanOperationRows(row operationScanner) (Operation, error) {
	return scanOperationValue(row.Scan)
}

func scanOperationValue(scan func(...any) error) (Operation, error) {
	var op Operation
	var state, resourceType, resourceID, errorCode, errorDetail string
	var createdAt, updatedAt int64
	if err := scan(&op.ID, &op.Method, &op.IdempotencyKey, &op.RequestHash, &state,
		&resourceType, &resourceID, &op.Result, &errorCode, &errorDetail, &createdAt, &updatedAt); err != nil {
		return Operation{}, err
	}
	op.State = OperationState(state)
	op.ResourceType = resourceType
	op.ResourceID = resourceID
	op.ErrorCode = ErrorCode(errorCode)
	op.ErrorDetail = errorDetail
	op.CreatedAt = fromUnixNano(createdAt)
	op.UpdatedAt = fromUnixNano(updatedAt)
	return op, nil
}

func (s *Store) CreateSession(ctx context.Context, key string, req CreateSessionRequest) (Session, error) {
	req = normalizeCreateRequest(req)
	hash, err := CanonicalRequestHash(req)
	if err != nil {
		return Session{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin session creation: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, "CreateSession", key, hash)
	if err != nil {
		return Session{}, err
	}
	if replay {
		if err := tx.Commit(); err != nil {
			return Session{}, fmt.Errorf("commit operation replay: %w", err)
		}
		return s.replaySession(op)
	}
	if err := validateCreateRequest(req); err != nil {
		return Session{}, s.failAndCommit(tx, op.ID, err)
	}
	sess := s.initialSession(req)
	if err := s.insertInitialSessionTx(ctx, tx, &sess); err != nil {
		if CodeOf(err) != "" {
			return Session{}, s.failAndCommit(tx, op.ID, err)
		}
		return Session{}, err
	}
	result, err := json.Marshal(sess)
	if err != nil {
		return Session{}, fmt.Errorf("encode session result: %w", err)
	}
	if err := s.completeOperationTx(ctx, tx, op.ID, "session", sess.ID, result); err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit session creation: %w", err)
	}
	return sess, nil
}

// CompleteCreateSessionOperation atomically creates a session for an already-running
// CreateRemoteSession operation and stores the session result on that same operation. The exact
// operation snapshot is the caller's authority: a stale worker cannot finish a changed intent.
func (s *Store) CompleteCreateSessionOperation(
	ctx context.Context,
	expected Operation,
	req CreateSessionRequest,
) (Session, error) {
	req = normalizeCreateRequest(req)
	if _, err := CanonicalRequestHash(req); err != nil {
		return Session{}, err
	}
	if expected.ID == "" || expected.Method != "CreateRemoteSession" || expected.State != OperationRunning {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "running remote create operation is required"}
	}
	if req.ID == "" {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "remote session id is required"}
	}
	if len(req.RepositoryFreshness) == 0 {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "remote session repository freshness is required"}
	}
	if err := validateCreateRequest(req); err != nil {
		return Session{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin remote session creation: %w", err)
	}
	defer tx.Rollback()
	current, err := scanOperation(tx.QueryRowContext(ctx, `
		SELECT id, method, idempotency_key, request_hash, state, resource_type,
		       resource_id, result, error_code, error_detail, created_at, updated_at
		FROM operations WHERE id = ?`, expected.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrOperationNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read remote create operation: %w", err)
	}
	if current.State == OperationSucceeded {
		if current.Method != "CreateRemoteSession" || current.ResourceType != "session" || current.ResourceID != req.ID {
			return Session{}, ErrOperationIntentConflict
		}
		if _, err := s.replaySession(current); err != nil {
			return Session{}, err
		}
		// Public operation results deliberately omit the private job document. A replay compares the
		// durable session row, never a redacted projection of that authority.
		sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.ID))
		if err != nil {
			return Session{}, ErrOperationIntentConflict
		}
		if !initialSessionMatchesRequest(sess, req) {
			return Session{}, ErrOperationIntentConflict
		}
		return sess, nil
	}
	if !sameOperationSnapshot(current, expected) {
		return Session{}, ErrOperationIntentConflict
	}

	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.ID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		sess = s.initialSession(req)
		if err := s.insertInitialSessionTx(ctx, tx, &sess); err != nil {
			return Session{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_owner_bindings (session_id, store_id) VALUES (?, ?)`, sess.ID, s.identity); err != nil {
			return Session{}, fmt.Errorf("bind remote session to store identity: %w", err)
		}
	case err != nil:
		return Session{}, fmt.Errorf("read existing remote session: %w", err)
	default:
		// This transaction writes the row with its receipt, so a running create finds no row of its
		// own. One that exists is an intent conflict, never finished by hand.
		return Session{}, ErrOperationIntentConflict
	}
	result, err := json.Marshal(sess)
	if err != nil {
		return Session{}, fmt.Errorf("encode remote session result: %w", err)
	}
	updated, err := tx.ExecContext(ctx, `
		UPDATE operations
		SET state = ?, resource_type = 'session', resource_id = ?, result = ?, updated_at = ?
		WHERE id = ? AND method = ? AND idempotency_key = ? AND request_hash = ?
		  AND state = ? AND resource_type = ? AND resource_id = ? AND result IS ?
		  AND error_code = ? AND error_detail = ? AND updated_at = ?`,
		string(OperationSucceeded), sess.ID, result, s.now().UnixNano(),
		expected.ID, expected.Method, expected.IdempotencyKey, expected.RequestHash,
		string(expected.State), expected.ResourceType, expected.ResourceID, expected.Result,
		string(expected.ErrorCode), expected.ErrorDetail, expected.UpdatedAt.UnixNano(),
	)
	if err != nil {
		return Session{}, fmt.Errorf("complete remote create operation: %w", err)
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return Session{}, fmt.Errorf("complete remote create operation: %w", err)
	}
	if count != 1 {
		return Session{}, ErrOperationIntentConflict
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit remote session creation: %w", err)
	}
	return sess, nil
}

func (s *Store) initialSession(req CreateSessionRequest) Session {
	now := s.now()
	jobRef, _ := jobIdentity(req.JobDocument, req.JobDigest) // The request was validated before the transaction.
	sess := Session{
		ID:                    req.ID,
		ExternalRef:           req.ExternalRef,
		Target:                req.Target,
		JobRef:                jobRef,
		JobDocument:           append(json.RawMessage(nil), req.JobDocument...),
		JobDigest:             req.JobDigest,
		ProjectEnv:            !req.OmitEnv,
		ProjectMCP:            !req.OmitMCP,
		ControllerTools:       CloneControllerTools(req.ControllerTools),
		ControllerToolsDigest: ControllerToolsDigest(req.ControllerTools),
		Mode:                  normalizedMode(req.Mode),
		RepositoryReadOnly:    req.RepositoryReadOnly,
		Repository:            req.Repository,
		Workspace:             req.Workspace,
		ForkName:              req.ForkName,
		ForkGeneration:        req.ForkGeneration,
		BaseCommit:            req.BaseCommit,
		RepositoryFreshness:   append([]RepositoryFreshnessReceipt(nil), req.RepositoryFreshness...),
		Source:                cloneSourceBinding(req.Source),
		Companions:            append([]CompanionRepository(nil), req.Companions...),
		NetworkMode:           normalizedNetworkMode(req.NetworkMode),
		NetworkFingerprint:    req.NetworkFingerprint,
		NetworkQualification:  req.NetworkQualification,
		TurnTimeout:           req.TurnTimeout,
		MaxPatchBytes:         req.MaxPatchBytes,
		Revision:              1,
		State:                 SessionOpen,
		Activity:              ActivityParked,
		MaxTurns:              normalized(req.MaxTurns, DefaultMaxTurns),
		MaxQueuedTurns:        normalized(req.MaxQueuedTurns, DefaultMaxQueuedTurns),
		MaxQueuedBytes:        normalized(req.MaxQueuedBytes, DefaultMaxQueuedBytes),
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if sess.ID == "" {
		sess.ID = s.id("ses")
	}
	return sess
}

func (s *Store) insertInitialSessionTx(ctx context.Context, tx *sql.Tx, sess *Session) error {
	companions, err := json.Marshal(sess.Companions)
	if err != nil {
		return fmt.Errorf("encode companion repositories: %w", err)
	}
	repositoryFreshness, err := json.Marshal(sess.RepositoryFreshness)
	if err != nil {
		return fmt.Errorf("encode repository freshness: %w", err)
	}
	sourceBinding, err := encodeSourceBinding(sess.Source)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions
		(id, external_ref, target, job_document, job_digest, project_env, project_mcp, responder_endpoint, responder_token, mode, repository_read_only, repository, workspace, fork_name, fork_generation, base_commit, companions, repository_freshness,
		 source_binding,
		 network_mode, network_fingerprint, network_qualification,
		 turn_timeout, max_patch_bytes, revision, state, activity, max_turns, max_queued_turns, max_queued_bytes, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, sess.ID, sess.ExternalRef, sess.Target,
		string(sess.JobDocument), sess.JobDigest, sess.ProjectEnv, sess.ProjectMCP, responderEndpoint(sess.ControllerTools), responderToken(sess.ControllerTools), normalizedMode(sess.Mode), sess.RepositoryReadOnly, sess.Repository, sess.Workspace, sess.ForkName, sess.ForkGeneration, sess.BaseCommit,
		string(companions), string(repositoryFreshness), string(sourceBinding),
		normalizedNetworkMode(sess.NetworkMode), sess.NetworkFingerprint, sess.NetworkQualification,
		int64(sess.TurnTimeout), sess.MaxPatchBytes, sess.Revision, string(sess.State), string(sess.Activity), sess.MaxTurns,
		sess.MaxQueuedTurns, sess.MaxQueuedBytes, sess.CreatedAt.UnixNano(), sess.UpdatedAt.UnixNano()); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: sessions.id") {
			return &Error{Code: CodeInvalidRequest, Detail: "session id is already in use"}
		}
		return fmt.Errorf("insert session: %w", err)
	}
	payload := mustJSON(map[string]any{"target": sess.Target})
	if _, err := s.appendEventTx(ctx, tx, sess.ID, "", EventSessionCreated, 1, payload); err != nil {
		return fmt.Errorf("append session.created: %w", err)
	}
	sess.LastEventSequence = 1
	return nil
}

func sameOperationSnapshot(current, expected Operation) bool {
	return current.ID == expected.ID && current.Method == expected.Method &&
		current.IdempotencyKey == expected.IdempotencyKey && current.RequestHash == expected.RequestHash &&
		current.State == expected.State && current.ResourceType == expected.ResourceType &&
		current.ResourceID == expected.ResourceID && bytes.Equal(current.Result, expected.Result) &&
		current.ErrorCode == expected.ErrorCode && current.ErrorDetail == expected.ErrorDetail &&
		current.CreatedAt.Equal(expected.CreatedAt) && current.UpdatedAt.Equal(expected.UpdatedAt)
}

// initialSessionMatchesRequest is the identity check behind an idempotent create replay: the
// stored session must be the one the request describes, field for field. Every comparison is plain
// equality on purpose: a missing job is never a wildcard for another execution authority.
func initialSessionMatchesRequest(sess Session, req CreateSessionRequest) bool {
	return sess.ID == req.ID && sess.ExternalRef == req.ExternalRef && sess.Target == req.Target &&
		sess.JobDigest == req.JobDigest &&
		bytes.Equal(sess.JobDocument, req.JobDocument) &&
		sess.ProjectEnv == !req.OmitEnv && sess.ProjectMCP == !req.OmitMCP &&
		equalControllerTools(sess.ControllerTools, req.ControllerTools) &&
		sess.Mode == normalizedMode(req.Mode) &&
		sess.RepositoryReadOnly == req.RepositoryReadOnly && sess.Repository == req.Repository &&
		sess.Workspace == req.Workspace && sess.ForkName == req.ForkName &&
		sess.ForkGeneration == req.ForkGeneration && sess.BaseCommit == req.BaseCommit &&
		equalRepositoryFreshness(sess.RepositoryFreshness, req.RepositoryFreshness) &&
		equalSourceBinding(sess.Source, req.Source) && equalCompanions(sess.Companions, req.Companions) &&
		sess.NetworkMode == normalizedNetworkMode(req.NetworkMode) &&
		sess.NetworkFingerprint == req.NetworkFingerprint && sess.NetworkQualification == req.NetworkQualification &&
		sess.NativeSessionID == "" && sess.WorkspaceTask == nil && sess.TurnTimeout == req.TurnTimeout &&
		sess.MaxPatchBytes == req.MaxPatchBytes && sess.Revision == 1 && sess.State == SessionOpen &&
		sess.Activity == ActivityParked && sess.MaxTurns == normalized(req.MaxTurns, DefaultMaxTurns) &&
		sess.MaxQueuedTurns == normalized(req.MaxQueuedTurns, DefaultMaxQueuedTurns) &&
		sess.MaxQueuedBytes == normalized(req.MaxQueuedBytes, DefaultMaxQueuedBytes) &&
		sess.TurnsUsed == 0 && sess.QueuedTurnCount == 0 && sess.QueuedPromptBytes == 0 &&
		sess.ActiveTurnID == "" && sess.LastEventSequence == 1 && !sess.CreatedAt.IsZero() &&
		!sess.UpdatedAt.Before(sess.CreatedAt)
}

func equalRepositoryFreshness(left, right []RepositoryFreshnessReceipt) bool {
	return slices.Equal(left, right)
}

func equalControllerTools(left, right *ControllerTools) bool {
	return (left == nil && right == nil) ||
		(left != nil && right != nil && left.Endpoint == right.Endpoint && left.Token == right.Token)
}

// equalSourceBinding compares the two bindings the way a replay must: every field, including the
// pointer-valued selected ref whose NULL is the exact-commit case, and the resolution instant.
func equalSourceBinding(left, right *SourceBinding) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if (left.SelectedRef == nil) != (right.SelectedRef == nil) ||
		left.SelectedRefValue() != right.SelectedRefValue() {
		return false
	}
	return left.Version == right.Version && left.Kind == right.Kind && left.Requested == right.Requested &&
		left.RemoteIdentity == right.RemoteIdentity && left.DefaultRef == right.DefaultRef &&
		left.DefaultCommit == right.DefaultCommit && left.SelectedCommit == right.SelectedCommit &&
		left.BaseCommit == right.BaseCommit && left.AdmittedTree == right.AdmittedTree &&
		left.ResolvedAt.Equal(right.ResolvedAt) &&
		left.PullRequestNumber == right.PullRequestNumber &&
		left.PullRequestExpectedHead == right.PullRequestExpectedHead
}

func equalCompanions(left, right []CompanionRepository) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func (s *Store) replaySession(op Operation) (Session, error) {
	if op.State == OperationFailed {
		return Session{}, operationError(op)
	}
	if op.State != OperationSucceeded {
		return Session{}, ErrOperationUncertain
	}
	return DecodeSessionOperationResult(op.Result)
}

func normalizeCreateRequest(req CreateSessionRequest) CreateSessionRequest {
	if req.TurnTimeout == 0 {
		req.TurnTimeout = DefaultTurnTimeout
	}
	if req.MaxPatchBytes == 0 {
		req.MaxPatchBytes = DefaultMaxPatchBytes
	}
	return req
}

// The service validates the complete execution contract before admission. The store checks
// its canonical identity again, including when rebuilding a public receipt from a saved row.
func jobIdentity(document json.RawMessage, digest string) (string, error) {
	if len(document) == 0 || digest == "" {
		return "", errors.New("job document and digest are required")
	}
	if len(document) > 256<<10 || len(digest) != sha256.Size*2 {
		return "", errors.New("job document or digest is outside bounds")
	}
	var value map[string]any
	if err := json.Unmarshal(document, &value); err != nil || value == nil {
		return "", errors.New("job document is invalid JSON")
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", errors.New("job document cannot be canonicalized")
	}
	sum := sha256.Sum256(canonical)
	if hex.EncodeToString(sum[:]) != digest || !bytes.Equal(canonical, document) {
		return "", errors.New("job document does not match its canonical digest")
	}
	ref, ok := value["job_ref"].(string)
	if !ok || ref == "" || !validBoundedText(ref, MaxExternalRefBytes) {
		return "", errors.New("job reference is outside bounds")
	}
	return ref, nil
}

func validateCreateRequest(req CreateSessionRequest) error {
	if _, err := jobIdentity(req.JobDocument, req.JobDigest); err != nil {
		return &Error{Code: CodeInvalidRequest, Detail: err.Error()}
	}
	if req.ID != "" && !validBoundedText(req.ID, MaxIDBytes) {
		return &Error{Code: CodeInvalidRequest, Detail: "session id is outside bounds"}
	}
	if len(req.ExternalRef) > MaxExternalRefBytes || strings.IndexByte(req.ExternalRef, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "external reference is too large or contains NUL"}
	}
	if req.Target == "" || len(req.Target) > MaxTargetBytes || strings.IndexByte(req.Target, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "exact target is required"}
	}
	if req.MaxTurns < 0 || req.MaxTurns > MaxTurnsLimit || req.MaxQueuedTurns < 0 || req.MaxQueuedTurns > MaxQueuedTurnsLimit || req.MaxQueuedBytes < 0 || req.MaxQueuedBytes > MaxQueuedBytesLimit {
		return &Error{Code: CodeInvalidRequest, Detail: "session limits are outside bounds"}
	}
	if req.TurnTimeout <= 0 || req.TurnTimeout > MaxTurnTimeout || req.MaxPatchBytes <= 0 || req.MaxPatchBytes > MaxPatchBytesLimit {
		return &Error{Code: CodeInvalidRequest, Detail: "session policy bounds are outside limits"}
	}
	if err := ValidateControllerTools(req.ControllerTools); err != nil {
		return err
	}
	bindings := []string{req.Repository, req.Workspace, req.ForkName, req.BaseCommit}
	boundCount := 0
	for _, binding := range bindings {
		if binding != "" {
			boundCount++
		}
		if !validBoundedText(binding, MaxBindingBytes) {
			return &Error{Code: CodeInvalidRequest, Detail: "session binding is outside bounds"}
		}
	}
	if boundCount != 0 && boundCount != len(bindings) {
		return &Error{Code: CodeInvalidRequest, Detail: "session bindings must be all-or-none"}
	}
	if req.ForkGeneration != "" {
		if len(req.ForkGeneration) != 32 {
			return &Error{Code: CodeInvalidRequest, Detail: "fork generation is invalid"}
		}
		if _, err := hex.DecodeString(req.ForkGeneration); err != nil || strings.ToLower(req.ForkGeneration) != req.ForkGeneration {
			return &Error{Code: CodeInvalidRequest, Detail: "fork generation is invalid"}
		}
		if boundCount != len(bindings) {
			return &Error{Code: CodeInvalidRequest, Detail: "fork generation requires complete session bindings"}
		}
	}
	if req.Source != nil {
		if boundCount != len(bindings) {
			return &Error{Code: CodeInvalidRequest, Detail: "a source binding requires complete session bindings"}
		}
		if err := ValidateSourceBinding(*req.Source); err != nil {
			return err
		}
	}
	seenCompanions := make(map[string]bool, len(req.Companions))
	for _, companion := range req.Companions {
		if companion.Name == "" || seenCompanions[companion.Name] ||
			!validBoundedText(companion.Name, MaxBindingBytes) ||
			!validBoundedText(companion.Repository, MaxBindingBytes) ||
			!validBoundedText(companion.Workspace, MaxBindingBytes) ||
			!validBoundedText(companion.BaseCommit, MaxBindingBytes) ||
			companion.Repository == "" || companion.Workspace == "" || companion.BaseCommit == "" {
			return &Error{Code: CodeInvalidRequest, Detail: "companion repository binding is invalid"}
		}
		seenCompanions[companion.Name] = true
	}
	if err := validateRepositoryFreshness(req.RepositoryFreshness); err != nil {
		return err
	}
	return nil
}

func validateRepositoryFreshness(receipts []RepositoryFreshnessReceipt) error {
	if len(receipts) > 102 {
		return &Error{Code: CodeInvalidRequest, Detail: "repository freshness exceeds bounds"}
	}
	seen := make(map[string]bool, len(receipts))
	for _, receipt := range receipts {
		validStale := receipt.StaleBaseStatus == "current" || receipt.StaleBaseStatus == "stale" ||
			receipt.StaleBaseStatus == "unknown" || receipt.StaleBaseStatus == "not_applicable"
		validPrior := receipt.StaleBaseRevision == "" || validGitObjectID(receipt.StaleBaseRevision)
		validWorkspaceBase := (receipt.Name == "primary" && validGitObjectID(receipt.WorkspaceBaseRevision)) ||
			(receipt.Name != "primary" && receipt.WorkspaceBaseRevision == "")
		if receipt.Version != 2 || receipt.Name == "" || seen[receipt.Name] ||
			!validBoundedText(receipt.Name, MaxBindingBytes) ||
			!validBoundedText(receipt.RequestedRevision, MaxBindingBytes) || receipt.RequestedRevision == "" ||
			!validGitObjectID(receipt.ResolvedRevision) ||
			!validBoundedText(receipt.RemoteIdentity, MaxBindingBytes) || receipt.RemoteIdentity == "" ||
			receipt.FetchedAt.IsZero() || !validStale || !validPrior || !validWorkspaceBase ||
			(receipt.StaleBaseStatus == "current" && receipt.StaleBaseRevision != receipt.ResolvedRevision) ||
			(receipt.StaleBaseStatus == "stale" && (receipt.StaleBaseRevision == "" || receipt.StaleBaseRevision == receipt.ResolvedRevision)) ||
			(receipt.StaleBaseStatus != "current" && receipt.StaleBaseStatus != "stale" && receipt.StaleBaseRevision != "") {
			return &Error{Code: CodeInvalidRequest, Detail: "repository freshness receipt is invalid"}
		}
		seen[receipt.Name] = true
	}
	return nil
}

func validGitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

const MaxBindingBytes = 4096

func validBoundedText(value string, max int) bool {
	return len(value) <= max && utf8.ValidString(value) && strings.IndexByte(value, 0) < 0
}

func normalized(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

// normalizedMode defaults the mode of a create request that names none, so a new row is never
// blank. Reading never defaults: a stored row with another value is the service's to refuse.
// The value is not validated here.
func normalizedMode(mode string) string {
	if mode == "" {
		return "normal"
	}
	return mode
}

// normalizedNetworkMode defaults a create request that names no network mode to the built-in
// posture, open, so a new row is never blank.
func normalizedNetworkMode(mode string) string {
	if mode == "" {
		return "open"
	}
	return mode
}

func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	sess, err := scanSession(s.db.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("get session: %w", err)
	}
	return sess, nil
}

// ListSessions pages through sessions oldest first. after is the ID of the last session of the
// previous page, empty for the first; sessions are never deleted, so a cursor stays valid.
func (s *Store) ListSessions(ctx context.Context, after string, limit int) ([]Session, error) {
	if limit == 0 {
		limit = 100
	}
	if limit < 0 || limit > 1000 {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "session list limit is outside bounds"}
	}
	query, args := sessionSelect+" ORDER BY created_at, id LIMIT ?", []any{limit}
	if after != "" {
		var createdAt int64
		err := s.db.QueryRowContext(ctx, "SELECT created_at FROM sessions WHERE id = ?", after).Scan(&createdAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &Error{Code: CodeInvalidRequest, Detail: "after names no session"}
		}
		if err != nil {
			return nil, fmt.Errorf("list sessions: %w", err)
		}
		query = sessionSelect + " WHERE created_at > ? OR (created_at = ? AND id > ?) ORDER BY created_at, id LIMIT ?"
		args = []any{createdAt, createdAt, after, limit}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return sessions, nil
}

// ListSessionsForRecovery returns every durable session for daemon startup reconciliation.
// The public listing stays bounded; startup cannot skip newer sessions merely because old closed
// tombstones filled the first page.
func (s *Store) ListSessionsForRecovery(ctx context.Context) ([]Session, error) {
	return s.recoverySessions(ctx, "sessions for recovery", scanSession, sessionSelect+" ORDER BY created_at, id")
}

// ListSessionsForStorage is ListSessionsForRecovery without verifying the job of a discarded
// session, whose JobRef stays empty. Storage reclaim lists every session each minute, a discarded
// row is never deleted, and nothing about its storage depends on what its job said. The store has
// one connection, so the time spent here is time every request waits.
func (s *Store) ListSessionsForStorage(ctx context.Context) ([]Session, error) {
	return s.recoverySessions(ctx, "sessions for storage", func(row rowScanner) (Session, error) {
		return scanSessionRow(row, false)
	}, storageSessionSelect+" ORDER BY created_at, id")
}

func (s *Store) recoverySessions(ctx context.Context, what string, scan func(rowScanner) (Session, error), query string, args ...any) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		sess, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan recovery session: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	return sessions, nil
}

// ListLiveSessionsForRecovery is ListSessionsForRecovery without discarded sessions, except the
// ones named in include. The runtime janitor runs every minute and acts on a discarded session only
// while its historical cleanup is pending, so it must not decode every session the worker has ever
// discarded. Startup recovery still reads every session.
func (s *Store) ListLiveSessionsForRecovery(ctx context.Context, include []string) ([]Session, error) {
	if include == nil {
		include = []string{}
	}
	ids, err := json.Marshal(include)
	if err != nil {
		return nil, fmt.Errorf("encode recovery session ids: %w", err)
	}
	return s.recoverySessions(ctx, "live sessions for recovery", scanSession, sessionSelect+` WHERE state <> ? OR id IN (SELECT value FROM json_each(?))
		ORDER BY created_at, id`, string(SessionDiscarded), string(ids))
}

const retiredQuarantinedSessions = `SELECT session_id, payload FROM events WHERE type = ?`

// RetiredQuarantinedSessions retains uncertainty after record-only retirement.
// That operation deliberately leaves the old host runtime untouched; a restart
// must not turn its discarded tombstone into evidence of free worker capacity.
func (s *Store) RetiredQuarantinedSessions(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, retiredQuarantinedSessions, string(EventWorkspaceDiscarded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, err
		}
		var receipt struct{ Retired bool }
		if err := json.Unmarshal(payload, &receipt); err != nil {
			return nil, err
		}
		if receipt.Retired {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// SessionRetiredFromQuarantine reports whether this session's discard was a quarantine
// retirement, the durable proof a retried retirement settles on.
func (s *Store) SessionRetiredFromQuarantine(ctx context.Context, sessionID string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT payload FROM events WHERE session_id = ? AND type = ?", sessionID, string(EventWorkspaceDiscarded))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	retired := false
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return false, err
		}
		var receipt struct{ Retired bool }
		if err := json.Unmarshal(payload, &receipt); err != nil {
			return false, err
		}
		retired = retired || receipt.Retired
	}
	return retired, rows.Err()
}

// ListRuntimeCleanupTurns returns turns whose runtime may still exist after their durable work is
// recoverable. An exact runtime receipt outlives a terminal turn until teardown succeeds. An active
// turn a crash stopped before it recorded a receipt stays eligible through its deterministic run ID.
func (s *Store) ListRuntimeCleanupTurns(ctx context.Context) ([]Turn, error) {
	// Runtime ownership needs identity, state, and the candidate digest only.
	// Selecting the full turn here would read every durable schema and candidate
	// on each janitor tick before the bounded cleaner chooses its two attempts.
	rows, err := s.db.QueryContext(ctx, `SELECT id, session_id, state, candidate_sha256, runtime_run_id
		FROM turns WHERE runtime_run_id <> '' OR state IN (?, ?, ?) ORDER BY session_id, ordinal`,
		string(TurnStarting), string(TurnRunning), string(TurnAwaitingValidation))
	if err != nil {
		return nil, fmt.Errorf("list runtime cleanup turns: %w", err)
	}
	defer rows.Close()
	var turns []Turn
	for rows.Next() {
		var turn Turn
		var state string
		if err := rows.Scan(&turn.ID, &turn.SessionID, &state, &turn.CandidateSHA256, &turn.RuntimeRunID); err != nil {
			return nil, fmt.Errorf("scan runtime cleanup turn: %w", err)
		}
		turn.State = TurnState(state)
		turns = append(turns, turn)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read runtime cleanup turns: %w", err)
	}
	return turns, nil
}

// ListSessionRuntimeCleanupTurns is the owner-scoped form used while the service holds that
// session's runtime lock. It prevents an idle-session cleanup from scanning or touching another
// session's live turn.
func (s *Store) ListSessionRuntimeCleanupTurns(ctx context.Context, sessionID string) ([]Turn, error) {
	if sessionID == "" || !validBoundedText(sessionID, MaxIDBytes) {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "session id is required"}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, session_id, state, candidate_sha256, runtime_run_id
		FROM turns WHERE session_id = ? AND (runtime_run_id <> '' OR state IN (?, ?, ?))
		ORDER BY ordinal`, sessionID, string(TurnStarting), string(TurnRunning), string(TurnAwaitingValidation))
	if err != nil {
		return nil, fmt.Errorf("list session runtime cleanup turns: %w", err)
	}
	defer rows.Close()
	var turns []Turn
	for rows.Next() {
		var turn Turn
		var state string
		if err := rows.Scan(&turn.ID, &turn.SessionID, &state, &turn.CandidateSHA256, &turn.RuntimeRunID); err != nil {
			return nil, fmt.Errorf("scan session runtime cleanup turn: %w", err)
		}
		turn.State = TurnState(state)
		turns = append(turns, turn)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session runtime cleanup turns: %w", err)
	}
	return turns, nil
}

// storageSessionSelect leaves out the job of a discarded session, most of such a row's bytes.
var storageSessionSelect = strings.Replace(sessionSelect, " job_document,",
	" CASE WHEN state = '"+string(SessionDiscarded)+"' THEN '' ELSE job_document END,", 1)

const sessionSelect = `SELECT id, external_ref, target, job_document, job_digest, project_env, project_mcp, responder_endpoint, responder_token, workspace_task, mode, repository_read_only, repository, workspace, fork_name, fork_generation,
	   base_commit, companions, repository_freshness, source_binding,
	   network_mode, network_fingerprint, network_qualification,
	   native_session_id, turn_timeout, max_patch_bytes, revision, state, activity,
	   max_turns, max_queued_turns, max_queued_bytes, turns_used, queued_turn_count,
	   queued_prompt_bytes, active_turn_id, last_event_sequence, created_at, updated_at
FROM sessions`

type rowScanner interface{ Scan(...any) error }

func scanSession(row rowScanner) (Session, error) { return scanSessionRow(row, true) }

func scanSessionRow(row rowScanner, discardedJob bool) (Session, error) {
	var sess Session
	var state, activity, active string
	var companions, repositoryFreshness, sourceBinding string
	var responderEndpointValue, responderTokenValue, workspaceTaskValue, jobDocument string
	var turnTimeout int64
	var createdAt, updatedAt int64
	if err := row.Scan(&sess.ID, &sess.ExternalRef, &sess.Target, &jobDocument, &sess.JobDigest,
		&sess.ProjectEnv, &sess.ProjectMCP, &responderEndpointValue, &responderTokenValue, &workspaceTaskValue, &sess.Mode, &sess.RepositoryReadOnly, &sess.Repository, &sess.Workspace, &sess.ForkName, &sess.ForkGeneration, &sess.BaseCommit, &companions, &repositoryFreshness,
		&sourceBinding,
		&sess.NetworkMode, &sess.NetworkFingerprint, &sess.NetworkQualification, &sess.NativeSessionID,
		&turnTimeout, &sess.MaxPatchBytes, &sess.Revision, &state, &activity, &sess.MaxTurns,
		&sess.MaxQueuedTurns, &sess.MaxQueuedBytes, &sess.TurnsUsed, &sess.QueuedTurnCount,
		&sess.QueuedPromptBytes, &active,
		&sess.LastEventSequence, &createdAt, &updatedAt); err != nil {
		return Session{}, err
	}
	if jobDocument != "" {
		sess.JobDocument = json.RawMessage(jobDocument)
	}
	if (jobDocument != "" || sess.JobDigest != "") && (discardedJob || SessionState(state) != SessionDiscarded) {
		jobRef, err := jobIdentity(sess.JobDocument, sess.JobDigest)
		if err != nil {
			return Session{}, fmt.Errorf("decode session job identity: %w", err)
		}
		sess.JobRef = jobRef
	}
	if err := json.Unmarshal([]byte(companions), &sess.Companions); err != nil {
		return Session{}, fmt.Errorf("decode companion repositories: %w", err)
	}
	if repositoryFreshness != "" {
		if err := json.Unmarshal([]byte(repositoryFreshness), &sess.RepositoryFreshness); err != nil {
			return Session{}, fmt.Errorf("decode repository freshness: %w", err)
		}
	}
	if sourceBinding != "" {
		var binding SourceBinding
		if err := json.Unmarshal([]byte(sourceBinding), &binding); err != nil {
			return Session{}, fmt.Errorf("decode source binding: %w", err)
		}
		sess.Source = &binding
	}
	if responderEndpointValue != "" {
		sess.ControllerTools = &ControllerTools{Endpoint: responderEndpointValue, Token: responderTokenValue}
		sess.ControllerToolsDigest = ControllerToolsDigest(sess.ControllerTools)
	}
	if workspaceTaskValue != "" {
		var binding WorkspaceTaskBinding
		if err := json.Unmarshal([]byte(workspaceTaskValue), &binding); err != nil {
			return Session{}, fmt.Errorf("decode workspace task binding: %w", err)
		}
		sess.WorkspaceTask = &binding
	}
	sess.State = SessionState(state)
	sess.Activity = ActivityState(activity)
	sess.TurnTimeout = time.Duration(turnTimeout)
	sess.ActiveTurnID = active
	sess.CreatedAt = fromUnixNano(createdAt)
	sess.UpdatedAt = fromUnixNano(updatedAt)
	return sess, nil
}

// CloneSourceBinding copies the immutable binding so a caller can never mutate a stored session's
// source through a shared pointer.
func CloneSourceBinding(value *SourceBinding) *SourceBinding { return cloneSourceBinding(value) }

func cloneSourceBinding(value *SourceBinding) *SourceBinding {
	if value == nil {
		return nil
	}
	clone := *value
	if value.SelectedRef != nil {
		selected := *value.SelectedRef
		clone.SelectedRef = &selected
	}
	return &clone
}

func encodeSourceBinding(value *SourceBinding) (string, error) {
	if value == nil {
		return "", nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode source binding: %w", err)
	}
	if len(encoded) > MaxBindingBytes {
		return "", &Error{Code: CodeInvalidRequest, Detail: "source binding is outside bounds"}
	}
	return string(encoded), nil
}

// CloneControllerTools copies value, so a later change to one copy cannot reach the other.
func CloneControllerTools(value *ControllerTools) *ControllerTools {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func responderEndpoint(value *ControllerTools) string {
	if value == nil {
		return ""
	}
	return value.Endpoint
}

func responderToken(value *ControllerTools) string {
	if value == nil {
		return ""
	}
	return value.Token
}

// ValidateControllerTools validates the one controller-owned MCP binding a
// session may carry. The service layer calls this before doing repository work;
// the store repeats it as the final durable boundary.
func ValidateControllerTools(value *ControllerTools) error {
	if value == nil {
		return nil
	}
	if !validBoundedText(value.Endpoint, 2048) || !validResponderToken(value.Token) {
		return &Error{Code: CodeInvalidRequest, Detail: "controller tools binding is outside bounds"}
	}
	endpoint, err := url.Parse(value.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Opaque != "" {
		return &Error{Code: CodeInvalidRequest, Detail: "controller tools endpoint must be an HTTPS URL without credentials, query or fragment"}
	}
	return nil
}

func validResponderToken(value string) bool {
	if len(value) < 32 || len(value) > 256 {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && char != '-' && char != '_' {
			return false
		}
	}
	return true
}

func (s *Store) SubmitTurn(ctx context.Context, key string, req SubmitTurnRequest) (Turn, error) {
	hash, err := CanonicalRequestHash(req)
	if err != nil {
		return Turn{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin turn admission: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, "SubmitTurn", key, hash)
	if err != nil {
		return Turn{}, err
	}
	if replay {
		if err := tx.Commit(); err != nil {
			return Turn{}, fmt.Errorf("commit operation replay: %w", err)
		}
		return s.replayTurn(op)
	}
	var restoring bool
	if err := tx.QueryRowContext(ctx, pendingWorkspaceRestore, "", req.SessionID).Scan(&restoring); err != nil {
		return Turn{}, err
	}
	if restoring {
		// Roll back admission as well: this same key may retry after recovery.
		return Turn{}, &Error{Code: CodeInvalidSessionState, Detail: "a workspace restore is in progress on this session"}
	}
	if err := validateSubmitRequest(req); err != nil {
		return Turn{}, s.failAndCommit(tx, op.ID, err)
	}
	var sess Session
	if sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID)); errors.Is(err, sql.ErrNoRows) {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrSessionNotFound)
	} else if err != nil {
		return Turn{}, fmt.Errorf("read session for turn: %w", err)
	}
	// A signed input is installed under the workspace mutation fence. The task
	// binding is its durable completion receipt, also set by checkpoint restore.
	if sess.WorkspaceTask == nil && len(sess.JobDocument) > 0 {
		var job struct {
			Input json.RawMessage `json:"workspace_input"`
		}
		if err := json.Unmarshal(sess.JobDocument, &job); err != nil {
			return Turn{}, err
		}
		if len(job.Input) > 0 {
			return Turn{}, &Error{Code: CodeInvalidSessionState, Detail: "initialize the submitted workspace before starting a turn"}
		}
	}
	if err := validateRevision(sess, req.ExpectedRevision); err != nil {
		return Turn{}, s.failAndCommit(tx, op.ID, err)
	}
	// The turn that spends the budget also closes the session as exhausted, so say which it was
	// before the general state refusal: a controller should not have to read the session to learn it.
	if sess.State == SessionExhausted && sess.TurnsUsed >= sess.MaxTurns {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrBudgetExhausted)
	}
	if sess.State != SessionOpen {
		return Turn{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidSessionState, Detail: "session does not accept turns"})
	}
	if sess.TurnsUsed >= sess.MaxTurns {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrBudgetExhausted)
	}
	promptBytes := len(req.Prompt)
	if sess.QueuedTurnCount >= sess.MaxQueuedTurns || sess.QueuedPromptBytes > sess.MaxQueuedBytes-promptBytes {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrQueueFull)
	}
	now := s.now()
	var ordinal int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(ordinal), 0) + 1 FROM turns WHERE session_id = ?", req.SessionID).Scan(&ordinal); err != nil {
		return Turn{}, fmt.Errorf("reserve turn ordinal: %w", err)
	}
	turn := Turn{
		ID:              s.id("turn"),
		SessionID:       req.SessionID,
		Ordinal:         ordinal,
		IdempotencyKey:  key,
		RequestHash:     hash,
		State:           TurnQueued,
		SendState:       SendStateNone,
		Prompt:          req.Prompt,
		QueuedAt:        now,
		MinTargetIndex:  req.MinTargetIndex,
		RewindTarget:    req.RewindTarget,
		OutputContract:  cloneOutputContract(req.OutputContract),
		ControllerTools: CloneControllerTools(req.ControllerTools),
	}
	outputSchema := []byte{}
	var outputSchemaSHA256 string
	var outputSemanticValidation bool
	if turn.OutputContract != nil {
		outputSchema = turn.OutputContract.JSONSchema
		outputSchemaSHA256 = turn.OutputContract.SHA256
		outputSemanticValidation = turn.OutputContract.RequireSemanticValidation
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO turns (id, session_id, ordinal, idempotency_key, request_hash, state, send_state, prompt, queued_at, min_target_index, rewind_target, output_schema, output_schema_sha256, output_semantic_validation, responder_endpoint, responder_token)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, turn.ID, turn.SessionID, turn.Ordinal, turn.IdempotencyKey,
		turn.RequestHash, string(turn.State), string(turn.SendState), turn.Prompt, now.UnixNano(),
		turn.MinTargetIndex, turn.RewindTarget, outputSchema, outputSchemaSHA256, outputSemanticValidation,
		responderEndpoint(turn.ControllerTools), responderToken(turn.ControllerTools)); err != nil {
		return Turn{}, fmt.Errorf("insert turn: %w", err)
	}
	for ordinal, artifact := range req.Artifacts {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO turn_artifacts (turn_id, ordinal, name, media_type, sha256, data)
			VALUES (?, ?, ?, ?, ?, ?)`,
			turn.ID, ordinal, artifact.Name, artifact.MediaType, artifact.SHA256, artifact.Data,
		); err != nil {
			return Turn{}, fmt.Errorf("insert turn artifact: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET next_ordinal = next_ordinal + 1, queued_turn_count = queued_turn_count + 1,
		queued_prompt_bytes = queued_prompt_bytes + ?, updated_at = ? WHERE id = ?`, promptBytes,
		now.UnixNano(), sess.ID); err != nil {
		return Turn{}, fmt.Errorf("reserve turn queue: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, turn.SessionID, turn.ID, EventTurnQueued, 1,
		mustJSON(map[string]any{"ordinal": turn.Ordinal})); err != nil {
		return Turn{}, fmt.Errorf("append turn.queued: %w", err)
	}
	result, err := EncodeTurnOperationResult(turn)
	if err != nil {
		return Turn{}, fmt.Errorf("encode turn result: %w", err)
	}
	if err := s.completeOperationTx(ctx, tx, op.ID, "turn", turn.ID, result); err != nil {
		return Turn{}, err
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit turn admission: %w", err)
	}
	return turn, nil
}

func validateSubmitRequest(req SubmitTurnRequest) error {
	if req.SessionID == "" || len(req.SessionID) > MaxIDBytes || strings.IndexByte(req.SessionID, 0) >= 0 || req.ExpectedRevision <= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid session or revision"}
	}
	if req.Prompt == "" || len(req.Prompt) > MaxPromptBytes || !utf8.ValidString(req.Prompt) || strings.IndexByte(req.Prompt, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "prompt must be bounded UTF-8 text"}
	}
	// The store owns only the shape of the index. Whether the rung exists is a
	// question about the job's target ladder, which this layer never sees;
	// the service checks it there, where the answer can name the ladder's size.
	if req.MinTargetIndex < 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "min_target_index must not be negative"}
	}
	if req.RewindTarget && req.MinTargetIndex > 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "rewind_target cannot be combined with min_target_index"}
	}
	if _, err := CompileOutputContract(req.OutputContract); err != nil {
		return err
	}
	if err := ValidateControllerTools(req.ControllerTools); err != nil {
		return err
	}
	if len(req.Artifacts) > MaxTurnArtifacts {
		return &Error{Code: CodeInvalidRequest, Detail: "turn has too many artifacts"}
	}
	total := 0
	for _, artifact := range req.Artifacts {
		if err := validateInputArtifact(artifact); err != nil {
			return err
		}
		if total > MaxTurnArtifactBytes-len(artifact.Data) {
			return &Error{Code: CodeInvalidRequest, Detail: "turn artifact content exceeds its bound"}
		}
		total += len(artifact.Data)
	}
	return nil
}

func validateInputArtifact(artifact InputArtifact) error {
	if artifact.Name == "" || len(artifact.Name) > MaxArtifactNameBytes ||
		filepath.Base(artifact.Name) != artifact.Name || artifact.Name == "." ||
		!utf8.ValidString(artifact.Name) || strings.IndexByte(artifact.Name, 0) >= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "artifact name is invalid"}
	}
	for _, r := range artifact.Name {
		if unicode.IsControl(r) {
			return &Error{Code: CodeInvalidRequest, Detail: "artifact name is invalid"}
		}
	}
	switch artifact.MediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif",
		"text/plain", "text/markdown", "text/csv", "application/json",
		"application/yaml", "application/x-yaml", "application/pdf":
	default:
		return &Error{Code: CodeInvalidRequest, Detail: "artifact media type is unsupported"}
	}
	if len(artifact.Data) == 0 || len(artifact.Data) > MaxArtifactBytes {
		return &Error{Code: CodeInvalidRequest, Detail: "artifact content exceeds its bound"}
	}
	if !artifactMediaMatches(artifact.MediaType, artifact.Data) {
		return &Error{Code: CodeInvalidRequest, Detail: "artifact content does not match its media type"}
	}
	digest := sha256.Sum256(artifact.Data)
	if artifact.SHA256 != hex.EncodeToString(digest[:]) {
		return &Error{Code: CodeInvalidRequest, Detail: "artifact digest does not match its content"}
	}
	return nil
}

func validateOutputArtifact(artifact OutputArtifact) error {
	if artifact.ID == "" || !validBoundedText(artifact.ID, MaxIDBytes) {
		return &Error{Code: CodeInvalidRequest, Detail: "output artifact id is invalid"}
	}
	input := InputArtifact{Name: artifact.Name, MediaType: artifact.MediaType, SHA256: artifact.SHA256, Data: artifact.Data}
	if err := validateInputArtifact(input); err != nil {
		return err
	}
	if artifact.MediaType != "image/png" && artifact.MediaType != "image/jpeg" &&
		artifact.MediaType != "image/webp" && artifact.MediaType != "image/gif" {
		return &Error{Code: CodeInvalidRequest, Detail: "output artifact media type is unsupported"}
	}
	if artifact.Bytes != int64(len(artifact.Data)) {
		return &Error{Code: CodeInvalidRequest, Detail: "output artifact byte count does not match its content"}
	}
	return nil
}

func artifactMediaMatches(mediaType string, data []byte) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif":
		return http.DetectContentType(data) == mediaType
	case "image/webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	case "application/pdf":
		return len(data) >= 5 && string(data[:5]) == "%PDF-"
	default:
		return utf8.Valid(data) && strings.IndexByte(string(data), 0) < 0
	}
}

func validateRevision(sess Session, expected int64) error {
	if expected != sess.Revision {
		return RevisionConflict(expected, sess.Revision)
	}
	return nil
}

// RevisionConflict refuses a stale expected revision and names both numbers, so a controller can
// tell how far behind it read.
func RevisionConflict(expected, current int64) error {
	return &Error{Code: CodeRevisionConflict, Detail: fmt.Sprintf("expected revision %d, current revision %d", expected, current)}
}

func (s *Store) replayTurn(op Operation) (Turn, error) {
	if op.State == OperationFailed {
		return Turn{}, operationError(op)
	}
	if op.State != OperationSucceeded {
		return Turn{}, ErrOperationUncertain
	}
	return DecodeTurnOperationResult(op.Result)
}

// Leases returned at admission and at target rotation carry executable artifact bytes.
func loadLeasedArtifacts(ctx context.Context, tx *sql.Tx, turn *Turn) error {
	var err error
	turn.Artifacts, err = loadTurnArtifacts(ctx, tx, turn.ID)
	if err == nil && turn.OutputContract != nil && turn.OutputContract.RequireSemanticValidation && turn.ValidationAttempt > 0 {
		turn.OutputArtifacts, err = readOutputArtifacts(ctx, tx, turn.ID)
	}
	return err
}

func (s *Store) LeaseNextTurn(ctx context.Context, sessionID string) (Turn, bool, error) {
	if sessionID == "" {
		return Turn{}, false, &Error{Code: CodeInvalidRequest, Detail: "session id is required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, false, fmt.Errorf("begin turn lease: %w", err)
	}
	defer tx.Rollback()
	var sess Session
	if sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID)); errors.Is(err, sql.ErrNoRows) {
		return Turn{}, false, ErrSessionNotFound
	} else if err != nil {
		return Turn{}, false, fmt.Errorf("read session for lease: %w", err)
	}
	if sess.ActiveTurnID != "" || sess.Activity != ActivityParked {
		return Turn{}, false, nil
	}
	if sess.State == SessionClosed || sess.State == SessionDiscarded {
		return Turn{}, false, nil
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+` WHERE session_id = ? AND state = ? ORDER BY ordinal LIMIT 1`, sessionID, string(TurnQueued)))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, false, nil
	}
	if err != nil {
		return Turn{}, false, fmt.Errorf("find queued turn: %w", err)
	}
	if err := loadLeasedArtifacts(ctx, tx, &turn); err != nil {
		return Turn{}, false, err
	}
	now := s.now()
	nextState, nextSend, nextActivity := TurnStarting, SendStateNone, ActivityStarting
	if turn.OutputContract != nil && turn.OutputContract.RequireSemanticValidation && turn.ValidationAttempt > 0 && turn.SendState == SendStateSent {
		nextState, nextSend, nextActivity = TurnRunning, SendStateSent, ActivityRunning
	}
	// A semantic repair belongs to the same logical turn. Keep its first start
	// so prior execution is never reported as queue wait; events retain each lease.
	startedAt := turn.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, send_state = ?, started_at = ? WHERE id = ?`, string(nextState), string(nextSend), startedAt.UnixNano(), turn.ID); err != nil {
		return Turn{}, false, fmt.Errorf("lease turn: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = ?, activity = ?, queued_turn_count = queued_turn_count - 1, queued_prompt_bytes = queued_prompt_bytes - ?, updated_at = ? WHERE id = ?`, turn.ID, string(nextActivity), len(turn.Prompt), now.UnixNano(), sessionID); err != nil {
		return Turn{}, false, fmt.Errorf("mark active turn: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, sessionID, turn.ID, EventTurnStarted, 1, mustJSON(map[string]any{"ordinal": turn.Ordinal})); err != nil {
		return Turn{}, false, fmt.Errorf("append turn.started: %w", err)
	}
	turn.State = nextState
	turn.SendState = nextSend
	turn.StartedAt = startedAt
	if err := tx.Commit(); err != nil {
		return Turn{}, false, fmt.Errorf("commit turn lease: %w", err)
	}
	return turn, true, nil
}

func (s *Store) MarkTurnSendIntent(ctx context.Context, sessionID, turnID string) (Turn, error) {
	return s.markTurnSendState(ctx, sessionID, turnID, SendStateIntent)
}

func (s *Store) MarkTurnSent(ctx context.Context, sessionID, turnID string) (Turn, error) {
	return s.markTurnSendState(ctx, sessionID, turnID, SendStateSent)
}

// BindTurnRuntime records the exact runtime that owns an in-flight turn. expectedRunID is a
// compare-and-swap guard: rotation may replace only the runtime it just reaped, while a first
// launch must still observe an empty receipt.
func (s *Store) BindTurnRuntime(ctx context.Context, sessionID, turnID, expectedRunID, runtimeRunID string) error {
	if !validRuntimeBinding(sessionID, turnID, runtimeRunID) ||
		expectedRunID != "" && !validBoundedText(expectedRunID, MaxIDBytes) {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid turn runtime binding"}
	}
	result, err := s.db.ExecContext(ctx, `UPDATE turns SET runtime_run_id = ?
		WHERE session_id = ? AND id = ? AND runtime_run_id = ? AND state IN (?, ?)`,
		runtimeRunID, sessionID, turnID, expectedRunID, string(TurnStarting), string(TurnRunning))
	if err != nil {
		return fmt.Errorf("bind turn runtime: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect turn runtime binding: %w", err)
	}
	if changed == 1 {
		return nil
	}
	var current, state string
	if err := s.db.QueryRowContext(ctx, `SELECT runtime_run_id, state FROM turns WHERE session_id = ? AND id = ?`,
		sessionID, turnID).Scan(&current, &state); errors.Is(err, sql.ErrNoRows) {
		return ErrTurnNotFound
	} else if err != nil {
		return fmt.Errorf("read turn runtime binding: %w", err)
	}
	if current == runtimeRunID && (TurnState(state) == TurnStarting || TurnState(state) == TurnRunning) {
		return nil
	}
	return &Error{Code: CodeRevisionConflict, Detail: "turn runtime binding changed"}
}

// ClearTurnRuntime retires one exact cleanup receipt. It is intentionally valid in every turn
// state: process teardown can fail after the answer has already become terminal.
func (s *Store) ClearTurnRuntime(ctx context.Context, sessionID, turnID, expectedRunID string) error {
	if !validRuntimeBinding(sessionID, turnID, expectedRunID) {
		return &Error{Code: CodeInvalidRequest, Detail: "invalid turn runtime binding"}
	}
	result, err := s.db.ExecContext(ctx, `UPDATE turns SET runtime_run_id = ''
		WHERE session_id = ? AND id = ? AND runtime_run_id = ?`, sessionID, turnID, expectedRunID)
	if err != nil {
		return fmt.Errorf("clear turn runtime: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect cleared turn runtime: %w", err)
	}
	if changed == 1 {
		return nil
	}
	var current string
	if err := s.db.QueryRowContext(ctx, `SELECT runtime_run_id FROM turns WHERE session_id = ? AND id = ?`,
		sessionID, turnID).Scan(&current); errors.Is(err, sql.ErrNoRows) {
		return ErrTurnNotFound
	} else if err != nil {
		return fmt.Errorf("read cleared turn runtime: %w", err)
	}
	if current == "" {
		return nil
	}
	return &Error{Code: CodeRevisionConflict, Detail: "turn runtime binding changed"}
}

func validRuntimeBinding(sessionID, turnID, runtimeRunID string) bool {
	return sessionID != "" && turnID != "" && runtimeRunID != "" &&
		validBoundedText(sessionID, MaxIDBytes) && validBoundedText(turnID, MaxIDBytes) &&
		validBoundedText(runtimeRunID, MaxIDBytes)
}

func (s *Store) markTurnSendState(ctx context.Context, sessionID, turnID string, next SendState) (Turn, error) {
	if sessionID == "" || turnID == "" || !validBoundedText(sessionID, MaxIDBytes) || !validBoundedText(turnID, MaxIDBytes) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "session and turn are required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin turn send checkpoint: %w", err)
	}
	defer tx.Rollback()
	var sess Session
	if sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID)); errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrSessionNotFound
	} else if err != nil {
		return Turn{}, fmt.Errorf("read session for turn send checkpoint: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", sessionID, turnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read turn for send checkpoint: %w", err)
	}
	if sess.ActiveTurnID != turn.ID || sess.Activity != ActivityStarting || turn.State != TurnStarting {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn is not the active starting turn"}
	}
	want := SendStateNone
	if next == SendStateSent {
		want = SendStateIntent
	}
	if turn.SendState != want {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn send checkpoint is out of order"}
	}
	now := s.now()
	if next == SendStateSent {
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, send_state = ? WHERE id = ?`, string(TurnRunning), string(next), turn.ID); err != nil {
			return Turn{}, fmt.Errorf("mark turn sent: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET activity = ?, updated_at = ? WHERE id = ?`, string(ActivityRunning), now.UnixNano(), sessionID); err != nil {
			return Turn{}, fmt.Errorf("mark session running: %w", err)
		}
		turn.State = TurnRunning
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET send_state = ? WHERE id = ?`, string(next), turn.ID); err != nil {
			return Turn{}, fmt.Errorf("mark turn send intent: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, now.UnixNano(), sessionID); err != nil {
			return Turn{}, fmt.Errorf("record turn send intent: %w", err)
		}
	}
	turn.SendState = next
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit turn send checkpoint: %w", err)
	}
	return turn, nil
}

func (s *Store) BindNativeSession(ctx context.Context, sessionID, nativeID string) (Session, error) {
	if sessionID == "" || nativeID == "" || !validBoundedText(sessionID, MaxIDBytes) || !validBoundedText(nativeID, MaxIDBytes) {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "session and native session ids are required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin native session binding: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for native binding: %w", err)
	}
	if sess.NativeSessionID != "" && sess.NativeSessionID != nativeID {
		return Session{}, &Error{Code: CodeNativeSessionConflict, Detail: "session is already bound to another native session"}
	}
	if sess.NativeSessionID == "" {
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET native_session_id = ?, updated_at = ? WHERE id = ?`, nativeID, now.UnixNano(), sessionID); err != nil {
			return Session{}, fmt.Errorf("bind native session: %w", err)
		}
		sess.NativeSessionID = nativeID
		sess.UpdatedAt = now
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit native session binding: %w", err)
	}
	return sess, nil
}

// BindWorkspaceTask immutably attaches one host-approved durable task to a session before any
// model turn is admitted. An exact existing binding is the crash-recovery path after the
// filesystem projection and session update committed but the outer operation receipt did not.
func (s *Store) BindWorkspaceTask(
	ctx context.Context,
	sessionID string,
	expectedRevision int64,
	binding WorkspaceTaskBinding,
) (Session, error) {
	if sessionID == "" || expectedRevision <= 0 || validateWorkspaceTaskBinding(binding) != nil {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "workspace task binding is invalid"}
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "workspace task binding cannot be encoded"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin workspace task binding: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for workspace task binding: %w", err)
	}
	if sess.WorkspaceTask != nil {
		if *sess.WorkspaceTask != binding {
			return Session{}, &Error{Code: CodeInvalidRequest, Detail: "session is already bound to another workspace task"}
		}
		if err := tx.Commit(); err != nil {
			return Session{}, fmt.Errorf("commit workspace task replay: %w", err)
		}
		return sess, nil
	}
	if err := validateRevision(sess, expectedRevision); err != nil {
		return Session{}, err
	}
	if sess.State != SessionOpen || sess.RepositoryReadOnly || sess.Activity != ActivityParked ||
		sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 || sess.TurnsUsed != 0 {
		return Session{}, &Error{Code: CodeInvalidSessionState, Detail: "workspace task requires an unused writable open session"}
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET workspace_task = ?, revision = revision + 1, updated_at = ? WHERE id = ?`,
		string(encoded), now.UnixNano(), sessionID); err != nil {
		return Session{}, fmt.Errorf("bind workspace task: %w", err)
	}
	payload := mustJSON(map[string]any{
		"draft_sha256": binding.DraftSHA256,
		"id":           binding.ID,
		"offer_ref":    binding.OfferRef,
		"queue_id":     binding.QueueID,
		"task_id":      binding.TaskID,
	})
	event, err := s.appendEventTx(ctx, tx, sessionID, "", EventWorkspaceTaskBound, 1, payload)
	if err != nil {
		return Session{}, fmt.Errorf("append workspace task binding: %w", err)
	}
	sess.WorkspaceTask = &binding
	sess.Revision++
	sess.LastEventSequence = event.Sequence
	sess.UpdatedAt = event.OccurredAt
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit workspace task binding: %w", err)
	}
	return sess, nil
}

// RestoreWorkspaceTask atomically binds a verified portable task projection and its captured
// repository base to an otherwise-unused replacement session. An exact existing binding is the
// crash-recovery path after the filesystem restore and row update committed but the outer service
// operation receipt did not.
func (s *Store) RestoreWorkspaceTask(
	ctx context.Context,
	sessionID string,
	expectedRevision int64,
	baseCommit string,
	binding WorkspaceTaskBinding,
) (Session, error) {
	if sessionID == "" || expectedRevision <= 0 || validateWorkspaceTaskBinding(binding) != nil ||
		!validGitObjectID(baseCommit) {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "restored workspace task binding is invalid"}
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "restored workspace task binding cannot be encoded"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin restored workspace task binding: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for restored workspace task binding: %w", err)
	}
	if sess.WorkspaceTask != nil {
		if *sess.WorkspaceTask != binding || sess.BaseCommit != baseCommit {
			return Session{}, &Error{Code: CodeInvalidRequest, Detail: "session is already bound to another restored workspace task"}
		}
		if err := tx.Commit(); err != nil {
			return Session{}, fmt.Errorf("commit restored workspace task replay: %w", err)
		}
		return sess, nil
	}
	if err := validateRevision(sess, expectedRevision); err != nil {
		return Session{}, err
	}
	if sess.State != SessionOpen || sess.RepositoryReadOnly || sess.Activity != ActivityParked ||
		sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 || sess.TurnsUsed != 0 {
		return Session{}, &Error{Code: CodeInvalidSessionState, Detail: "restored workspace task requires an unused writable open session"}
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET base_commit = ?, workspace_task = ?, revision = revision + 1, updated_at = ? WHERE id = ?`,
		baseCommit, string(encoded), now.UnixNano(), sessionID); err != nil {
		return Session{}, fmt.Errorf("bind restored workspace task: %w", err)
	}
	payload := mustJSON(map[string]any{
		"base_commit": baseCommit, "draft_sha256": binding.DraftSHA256, "id": binding.ID,
		"offer_ref": binding.OfferRef, "queue_id": binding.QueueID, "restored": true,
		"task_id": binding.TaskID,
	})
	event, err := s.appendEventTx(ctx, tx, sessionID, "", EventWorkspaceTaskBound, 1, payload)
	if err != nil {
		return Session{}, fmt.Errorf("append restored workspace task binding: %w", err)
	}
	sess.BaseCommit = baseCommit
	sess.WorkspaceTask = &binding
	sess.Revision++
	sess.LastEventSequence = event.Sequence
	sess.UpdatedAt = event.OccurredAt
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit restored workspace task binding: %w", err)
	}
	return sess, nil
}

func validateWorkspaceTaskBinding(binding WorkspaceTaskBinding) error {
	if len(binding.QueueID) != 32 || len(binding.TaskID) != 32 ||
		len(binding.DraftSHA256) != 64 || !validBoundedText(binding.ID, MaxIDBytes) ||
		!validBoundedText(binding.OfferRef, MaxBindingBytes) {
		return errors.New("workspace task binding is outside bounds")
	}
	for _, value := range []string{binding.QueueID, binding.TaskID, binding.DraftSHA256} {
		if _, err := hex.DecodeString(value); err != nil {
			return errors.New("workspace task binding digest is invalid")
		}
	}
	return nil
}

// RotateTurnTarget moves a session onto another rung of its job's target ladder — because the
// active rung rate limited the in-flight turn, or because that turn was admitted with an
// escalation floor above it — and rewinds the turn so it can be delivered again. It
// compare-and-swaps on the active target, so a rotation can never double-advance past a rung
// something else already moved off.
//
// The rewind is the reason this is one transaction rather than two. SendState is the delivery
// ledger: `sent` means a prompt reached a provider and may have had effects, which is why
// MarkTurnSendIntent refuses a second delivery. A rate-limited prompt is the one refusal that
// provably did no work — no tools ran, no tokens were produced — so the rotation un-sends it
// back to the state LeaseNextTurn leaves behind (a turn escalated before its first delivery has
// nothing to un-send). Splitting the two would let a crash strand a turn that is rotated but
// still marked delivered, or delivered but still on the limited rung.
//
// resetNativeSession drops the bound native session id. The caller decides, because only it knows
// the target grammar and transcript custody. Dropping that identity also resets its cost
// counter; already-accounted logical-turn spend survives the provider change.
func (s *Store) RotateTurnTarget(ctx context.Context, sessionID, turnID, from, to string, resetNativeSession bool) (Session, Turn, error) {
	if sessionID == "" || turnID == "" ||
		!validBoundedText(sessionID, MaxIDBytes) || !validBoundedText(turnID, MaxIDBytes) {
		return Session{}, Turn{}, &Error{Code: CodeInvalidRequest, Detail: "session and turn are required"}
	}
	if from == to || !validBoundedText(from, MaxTargetBytes) || !validBoundedText(to, MaxTargetBytes) {
		return Session{}, Turn{}, &Error{Code: CodeInvalidRequest, Detail: "rotation requires two different bounded targets"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, Turn{}, fmt.Errorf("begin target rotation: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, Turn{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, Turn{}, fmt.Errorf("read session for target rotation: %w", err)
	}
	if sess.Target != from {
		return Session{}, Turn{}, &Error{Code: CodeRevisionConflict, Detail: "session is no longer on the rotating target"}
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", sessionID, turnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Session{}, Turn{}, fmt.Errorf("read turn for target rotation: %w", err)
	}
	if sess.ActiveTurnID != turn.ID || (turn.State != TurnStarting && turn.State != TurnRunning) {
		return Session{}, Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn is not the session's in-flight turn"}
	}
	if err := loadLeasedArtifacts(ctx, tx, &turn); err != nil {
		return Session{}, Turn{}, err
	}
	now := s.now()
	native := sess.NativeSessionID
	if resetNativeSession {
		native = ""
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET target = ?, native_session_id = ?, activity = ?,
 usage_cumulative_cost_usd = CASE WHEN ? THEN 0 ELSE usage_cumulative_cost_usd END,
 usage_cost_recorded = CASE WHEN ? THEN 0 ELSE usage_cost_recorded END,
 revision = revision + 1, updated_at = ? WHERE id = ?`,
		to, native, string(ActivityStarting), resetNativeSession, resetNativeSession, now.UnixNano(), sessionID); err != nil {
		return Session{}, Turn{}, fmt.Errorf("rotate session target: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, send_state = ? WHERE id = ?`,
		string(TurnStarting), string(SendStateNone), turn.ID); err != nil {
		return Session{}, Turn{}, fmt.Errorf("rewind rotated turn: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, sessionID, turn.ID, EventSessionTargetRotated, 1,
		mustJSON(map[string]any{
			"from": from, "to": to, "native_session_reset": resetNativeSession,
		})); err != nil {
		return Session{}, Turn{}, fmt.Errorf("append session.target_rotated: %w", err)
	}
	sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if err != nil {
		return Session{}, Turn{}, fmt.Errorf("read rotated session: %w", err)
	}
	turn.State, turn.SendState = TurnStarting, SendStateNone
	if err := tx.Commit(); err != nil {
		return Session{}, Turn{}, fmt.Errorf("commit target rotation: %w", err)
	}
	return sess, turn, nil
}

// ReconcileInterruptedTurns recovers interrupted turns except for sessions whose external
// workspace authority is deliberately quarantined by the caller. Exclusion happens inside the
// same transaction as reconciliation, so startup can leave an unproven session byte-for-byte
// intact while continuing to recover every independently-authorized session.
func (s *Store) ReconcileInterruptedTurns(ctx context.Context, excludedSessionIDs ...string) ([]Turn, error) {
	excluded := make(map[string]struct{}, len(excludedSessionIDs))
	for _, sessionID := range excludedSessionIDs {
		if !validBoundedText(sessionID, MaxIDBytes) || sessionID == "" {
			return nil, &Error{Code: CodeInvalidRequest, Detail: "excluded session id is invalid"}
		}
		excluded[sessionID] = struct{}{}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin interrupted turn reconciliation: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, turnSelect+` WHERE state IN (?, ?) ORDER BY session_id, ordinal`, string(TurnStarting), string(TurnRunning))
	if err != nil {
		return nil, fmt.Errorf("find interrupted turns: %w", err)
	}
	var turns []Turn
	var sessionIDs []string
	seenSessions := make(map[string]bool)
	for rows.Next() {
		turn, scanErr := scanTurn(rows)
		if scanErr != nil {
			rows.Close()
			return nil, fmt.Errorf("scan interrupted turn: %w", scanErr)
		}
		if _, skip := excluded[turn.SessionID]; skip {
			continue
		}
		turns = append(turns, turn)
		if !seenSessions[turn.SessionID] {
			seenSessions[turn.SessionID] = true
			sessionIDs = append(sessionIDs, turn.SessionID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read interrupted turns: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close interrupted turn rows: %w", err)
	}
	now := s.now()
	const detail = "daemon restart interrupted active turn"
	requeuedCounts := make(map[string]int)
	requeuedBytes := make(map[string]int)
	for i := range turns {
		turn := &turns[i]
		if turn.SendState == SendStateNone {
			// An undelivered rotation still belongs to an already-started repair.
			var startedAt any
			if turn.ValidationAttempt > 0 {
				startedAt = turn.StartedAt.UnixNano()
			} else {
				turn.StartedAt = time.Time{}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, started_at = ?, finished_at = NULL, stop_reason = '', error_code = '', error_detail = '' WHERE id = ?`, string(TurnQueued), startedAt, turn.ID); err != nil {
				return nil, fmt.Errorf("requeue interrupted turn: %w", err)
			}
			turn.State = TurnQueued
			turn.FinishedAt = time.Time{}
			turn.StopReason = ""
			turn.ErrorCode = ""
			turn.ErrorDetail = ""
			requeuedCounts[turn.SessionID]++
			requeuedBytes[turn.SessionID] += len(turn.Prompt)
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?, candidate_message = '', error_code = ?, error_detail = ? WHERE id = ?`, string(TurnInterrupted), now.UnixNano(), string(StopInterrupted), string(CodeTurnInterrupted), detail, turn.ID); err != nil {
			return nil, fmt.Errorf("interrupt turn: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, turn.SessionID, turn.ID, EventTurnInterrupted, 1, mustJSON(map[string]any{
			"ordinal": turn.Ordinal, "send_state": string(turn.SendState), "error_code": string(CodeTurnInterrupted),
		})); err != nil {
			return nil, fmt.Errorf("append turn.interrupted: %w", err)
		}
		if err := deleteTurnArtifacts(ctx, tx, turn.ID); err != nil {
			return nil, err
		}
		turn.RejectedCandidate = ""
		turn.State = TurnInterrupted
		turn.FinishedAt = now
		turn.StopReason = StopInterrupted
		turn.ErrorCode = CodeTurnInterrupted
		turn.ErrorDetail = detail
	}
	for _, sessionID := range sessionIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?, queued_turn_count = queued_turn_count + ?, queued_prompt_bytes = queued_prompt_bytes + ?, updated_at = ? WHERE id = ?`, string(ActivityParked), requeuedCounts[sessionID], requeuedBytes[sessionID], now.UnixNano(), sessionID); err != nil {
			return nil, fmt.Errorf("park interrupted session: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, sessionID, "", EventSessionParked, 1, mustJSON(map[string]any{"reason": string(StopInterrupted)})); err != nil {
			return nil, fmt.Errorf("append session.parked: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit interrupted turn reconciliation: %w", err)
	}
	return turns, nil
}

const turnSelect = `SELECT id, session_id, ordinal, idempotency_key, request_hash, state, send_state,
	   prompt, queued_at, started_at, finished_at, stop_reason, assistant_message, error_code, error_detail,
	   usage_input_tokens, usage_cached_input_tokens, usage_output_tokens, usage_reasoning_tokens,
	   usage_cost_usd, usage_cost_recorded, min_target_index, rewind_target,
	   output_schema, output_schema_sha256, output_semantic_validation,
	   candidate_message, candidate_sha256, validation_attempt, validation_error, validation_receipt,
	   runtime_run_id, responder_endpoint, responder_token
FROM turns`

func (s *Store) GetTurn(ctx context.Context, sessionID, turnID string) (Turn, error) {
	turn, err := scanTurn(s.db.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", sessionID, turnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("get turn: %w", err)
	}
	turn.OutputArtifacts, err = readOutputArtifactMetadata(ctx, s.db, turn.ID)
	if err != nil {
		return Turn{}, err
	}
	return turn, nil
}

func (s *Store) ListTurns(ctx context.Context, sessionID string, afterOrdinal int64, limit int) ([]Turn, error) {
	if sessionID == "" || !validBoundedText(sessionID, MaxIDBytes) || afterOrdinal < 0 {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "invalid turn cursor"}
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 0 || limit > 1000 {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "turn list limit is outside bounds"}
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", sessionID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	} else if err != nil {
		return nil, fmt.Errorf("check turn session: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, turnSelect+` WHERE session_id = ? AND ordinal > ? ORDER BY ordinal LIMIT ?`, sessionID, afterOrdinal, limit)
	if err != nil {
		return nil, fmt.Errorf("list turns: %w", err)
	}
	defer rows.Close()
	var turns []Turn
	for rows.Next() {
		turn, err := scanTurn(rows)
		if err != nil {
			return nil, fmt.Errorf("scan listed turn: %w", err)
		}
		turns = append(turns, turn)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list turns: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close listed turns: %w", err)
	}
	if err := readPageArtifactMetadata(ctx, s.db, turns); err != nil {
		return nil, err
	}
	return turns, nil
}

func (s *Store) GetOutputArtifact(ctx context.Context, sessionID, turnID, artifactID string) (OutputArtifact, error) {
	if !validBoundedText(sessionID, MaxIDBytes) || !validBoundedText(turnID, MaxIDBytes) || !validBoundedText(artifactID, MaxIDBytes) {
		return OutputArtifact{}, &Error{Code: CodeInvalidRequest, Detail: "invalid output artifact identity"}
	}
	var artifact OutputArtifact
	err := s.db.QueryRowContext(ctx, `SELECT a.id, a.name, a.media_type, a.sha256, length(a.data), a.data
		FROM turn_output_artifacts a JOIN turns t ON t.id = a.turn_id
		WHERE t.session_id = ? AND t.id = ? AND a.id = ?`, sessionID, turnID, artifactID).
		Scan(&artifact.ID, &artifact.Name, &artifact.MediaType, &artifact.SHA256, &artifact.Bytes, &artifact.Data)
	if errors.Is(err, sql.ErrNoRows) {
		// Name what is missing. The code stays turn_not_found, the 404 clients already handle.
		var exists int
		err = s.db.QueryRowContext(ctx, `SELECT 1 FROM turns WHERE session_id = ? AND id = ?`, sessionID, turnID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return OutputArtifact{}, ErrTurnNotFound
		}
		if err != nil {
			return OutputArtifact{}, fmt.Errorf("get output artifact turn: %w", err)
		}
		return OutputArtifact{}, &Error{Code: CodeTurnNotFound, Detail: "output artifact not found"}
	}
	if err != nil {
		return OutputArtifact{}, fmt.Errorf("get output artifact: %w", err)
	}
	return artifact, nil
}

type queryContexter interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readOutputArtifactMetadata(ctx context.Context, db queryContexter, turnID string) ([]OutputArtifact, error) {
	page := [1]Turn{{ID: turnID}}
	err := readPageArtifactMetadata(ctx, db, page[:])
	return page[0].OutputArtifacts, err
}

func readPageArtifactMetadata(ctx context.Context, db queryContexter, turns []Turn) error {
	if len(turns) == 0 {
		return nil
	}
	query := `SELECT 0, id, name, media_type, sha256, length(data)
		FROM turn_output_artifacts WHERE turn_id=? ORDER BY ordinal`
	arg := turns[0].ID
	if len(turns) > 1 {
		// The JSON array key is the position in the page. Fetch metadata for
		// those turns only, without joining before the cursor and limit.
		ids := make([]string, len(turns))
		for i := range turns {
			ids[i] = turns[i].ID
		}
		page, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		query = `SELECT p.key, a.id, a.name, a.media_type, a.sha256, length(a.data)
		FROM json_each(?) p JOIN turn_output_artifacts a ON a.turn_id=p.value
		ORDER BY p.key, a.ordinal`
		arg = string(page)
	}
	rows, err := db.QueryContext(ctx, query, arg)
	if err != nil {
		return fmt.Errorf("read output artifacts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var a OutputArtifact
		if err := rows.Scan(&i, &a.ID, &a.Name, &a.MediaType, &a.SHA256, &a.Bytes); err != nil {
			return fmt.Errorf("scan output artifact: %w", err)
		}
		turns[i].OutputArtifacts = append(turns[i].OutputArtifacts, a)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read output artifacts: %w", err)
	}
	return nil
}

func readOutputArtifacts(ctx context.Context, db queryContexter, turnID string) ([]OutputArtifact, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, name, media_type, sha256, length(data), data
		FROM turn_output_artifacts WHERE turn_id = ? ORDER BY ordinal`, turnID)
	if err != nil {
		return nil, fmt.Errorf("read output artifact content: %w", err)
	}
	defer rows.Close()
	var artifacts []OutputArtifact
	for rows.Next() {
		var artifact OutputArtifact
		if err := rows.Scan(&artifact.ID, &artifact.Name, &artifact.MediaType, &artifact.SHA256, &artifact.Bytes, &artifact.Data); err != nil {
			return nil, fmt.Errorf("scan output artifact content: %w", err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read output artifact content: %w", err)
	}
	return artifacts, nil
}

func scanTurn(row rowScanner) (Turn, error) {
	var turn Turn
	var state, sendState, stopReason, errorCode string
	var queuedAt, startedAt, finishedAt sql.NullInt64
	var outputSchema []byte
	var outputSchemaSHA256 string
	var outputSemanticValidation bool
	var candidateMessage, candidateSHA256, validationError, validationReceipt string
	var responderEndpointValue, responderTokenValue string
	if err := row.Scan(&turn.ID, &turn.SessionID, &turn.Ordinal, &turn.IdempotencyKey,
		&turn.RequestHash, &state, &sendState, &turn.Prompt, &queuedAt, &startedAt, &finishedAt,
		&stopReason, &turn.AssistantMessage, &errorCode, &turn.ErrorDetail,
		&turn.Usage.InputTokens, &turn.Usage.CachedInputTokens,
		&turn.Usage.OutputTokens, &turn.Usage.ReasoningTokens,
		&turn.Usage.CostUSD, &turn.Usage.CostRecorded, &turn.MinTargetIndex,
		&turn.RewindTarget, &outputSchema, &outputSchemaSHA256, &outputSemanticValidation,
		&candidateMessage, &candidateSHA256, &turn.ValidationAttempt,
		&validationError, &validationReceipt, &turn.RuntimeRunID,
		&responderEndpointValue, &responderTokenValue); err != nil {
		return Turn{}, err
	}
	if responderEndpointValue != "" || responderTokenValue != "" {
		turn.ControllerTools = &ControllerTools{Endpoint: responderEndpointValue, Token: responderTokenValue}
	}
	if len(outputSchema) > 0 || outputSchemaSHA256 != "" {
		turn.OutputContract = &OutputContract{
			JSONSchema:                append(json.RawMessage(nil), outputSchema...),
			SHA256:                    outputSchemaSHA256,
			RequireSemanticValidation: outputSemanticValidation,
		}
	}
	if candidateSHA256 != "" {
		turn.CandidateSHA256 = candidateSHA256
		if TurnState(state) == TurnAwaitingValidation {
			turn.Candidate = &TurnCandidate{Message: candidateMessage, SHA256: candidateSHA256, Attempt: turn.ValidationAttempt}
		} else if validationError != "" && !isTerminal(TurnState(state)) {
			turn.RejectedCandidate = candidateMessage
		}
	}
	turn.ValidationError = validationError
	turn.ValidationReceipt = validationReceipt
	turn.State = TurnState(state)
	turn.SendState = SendState(sendState)
	turn.StopReason = StopReason(stopReason)
	turn.ErrorCode = ErrorCode(errorCode)
	if queuedAt.Valid {
		turn.QueuedAt = fromUnixNano(queuedAt.Int64)
	}
	if startedAt.Valid {
		turn.StartedAt = fromUnixNano(startedAt.Int64)
	}
	if finishedAt.Valid {
		turn.FinishedAt = fromUnixNano(finishedAt.Int64)
	}
	return turn, nil
}

func (s *Store) CancelTurn(ctx context.Context, key string, req CancelTurnRequest) (Turn, error) {
	return s.cancelTurn(ctx, key, req, false)
}

// CompleteTurnCancellation is reserved for the runtime owner after cleanup and usage
// settlement. It can resolve an uncertain waiter using the original request identity;
// ordinary CancelTurn retries cannot supply that proof.
func (s *Store) CompleteTurnCancellation(ctx context.Context, key string, req CancelTurnRequest) (Turn, error) {
	return s.cancelTurn(ctx, key, req, true)
}

func (s *Store) cancelTurn(ctx context.Context, key string, req CancelTurnRequest, cleanupSettled bool) (Turn, error) {

	hash, err := CanonicalRequestHash(req)
	if err != nil {
		return Turn{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin turn cancellation: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, "CancelTurn", key, hash)
	if err != nil {
		return Turn{}, err
	}
	resumable := op.State == OperationReserved || op.State == OperationRunning || cleanupSettled && op.State == OperationUncertain
	if replay && !resumable {
		if err := tx.Commit(); err != nil {
			return Turn{}, fmt.Errorf("commit operation replay: %w", err)
		}
		return s.replayTurn(op)
	}
	if req.SessionID == "" || req.TurnID == "" || req.ExpectedRevision <= 0 {
		return Turn{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidRequest, Detail: "session, turn, and revision are required"})
	}
	var sess Session
	if sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID)); errors.Is(err, sql.ErrNoRows) {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrSessionNotFound)
	} else if err != nil {
		return Turn{}, fmt.Errorf("read session for cancellation: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", req.SessionID, req.TurnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, s.failAndCommit(tx, op.ID, ErrTurnNotFound)
	} else if err != nil {
		return Turn{}, fmt.Errorf("read turn for cancellation: %w", err)
	}
	if isTerminal(turn.State) {
		if replay && resumable {
			result, err := EncodeTurnOperationResult(turn)
			if err != nil {
				return Turn{}, fmt.Errorf("encode observed terminal turn: %w", err)
			}
			if err := s.completeOperationTx(ctx, tx, op.ID, "turn", turn.ID, result); err != nil {
				return Turn{}, err
			}
			if err := tx.Commit(); err != nil {
				return Turn{}, fmt.Errorf("commit observed terminal cancellation: %w", err)
			}
			return turn, nil
		}
		return Turn{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeTurnNotRunnable, Detail: "turn is already terminal"})
	}
	if err := validateRevision(sess, req.ExpectedRevision); err != nil {
		return Turn{}, s.failAndCommit(tx, op.ID, err)
	}
	previousState := turn.State
	now := s.now()
	turn.Candidate, turn.RejectedCandidate = nil, ""
	turn.State = TurnCancelled
	turn.FinishedAt = now
	turn.StopReason = StopCancelled
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?, candidate_message = '' WHERE id = ?`, string(turn.State), now.UnixNano(), string(turn.StopReason), turn.ID); err != nil {
		return Turn{}, fmt.Errorf("cancel turn: %w", err)
	}
	if err := s.recordTurnUsageTx(ctx, tx, req.SessionID, &turn, req.Usage, req.CumulativeCostUSD, req.CostRecorded); err != nil {
		return Turn{}, err
	}
	if err := deleteTurnArtifacts(ctx, tx, turn.ID); err != nil {
		return Turn{}, err
	}
	if previousState == TurnQueued {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET queued_turn_count = queued_turn_count - 1, queued_prompt_bytes = queued_prompt_bytes - ?, revision = revision + 1, updated_at = ? WHERE id = ?`, len(turn.Prompt), now.UnixNano(), sess.ID); err != nil {
			return Turn{}, fmt.Errorf("release cancelled queue slot: %w", err)
		}
	} else {
		if sess.ActiveTurnID == turn.ID {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?, revision = revision + 1, updated_at = ? WHERE id = ?`, string(ActivityParked), now.UnixNano(), sess.ID); err != nil {
				return Turn{}, fmt.Errorf("park cancelled session: %w", err)
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revision = revision + 1, updated_at = ? WHERE id = ?`, now.UnixNano(), sess.ID); err != nil {
			return Turn{}, fmt.Errorf("advance cancelled session revision: %w", err)
		}
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventTurnCancelled, 1, mustJSON(map[string]any{"stop_reason": string(turn.StopReason)})); err != nil {
		return Turn{}, fmt.Errorf("append turn.cancelled: %w", err)
	}
	result, err := EncodeTurnOperationResult(turn)
	if err != nil {
		return Turn{}, fmt.Errorf("encode cancelled turn: %w", err)
	}
	if err := s.completeOperationTx(ctx, tx, op.ID, "turn", turn.ID, result); err != nil {
		return Turn{}, err
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit turn cancellation: %w", err)
	}
	return turn, nil
}

func isTerminal(state TurnState) bool {
	switch state {
	case TurnCompleted, TurnFailed, TurnCancelled, TurnInterrupted, TurnBudgetExhausted:
		return true
	default:
		return false
	}
}

// StageTurnCandidate durably separates a schema-valid model result from a
// completed assistant message. Callers that own semantic rules can inspect the
// candidate without any consumer mistaking it for an accepted answer.
func (s *Store) StageTurnCandidate(ctx context.Context, req StageTurnCandidateRequest) (Turn, error) {
	if !validBoundedText(req.SessionID, MaxIDBytes) || !validBoundedText(req.TurnID, MaxIDBytes) ||
		req.Message == "" || len(req.Message) > MaxEventPayloadBytes || !utf8.ValidString(req.Message) ||
		req.Attempt < 1 || req.Attempt > MaxOutputContractAttempts || !CompletedStopReason(req.StopReason) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "semantic candidate is outside bounds"}
	}
	// The candidate's stop reason waits with it; an ordinary end_turn stays empty until acceptance.
	stagedStop := req.StopReason
	if stagedStop == StopEndTurn {
		stagedStop = ""
	}
	digest := sha256.Sum256([]byte(req.Message))
	if req.SHA256 != hex.EncodeToString(digest[:]) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "semantic candidate digest does not match its message"}
	}
	if req.CostRecorded && (req.CumulativeCostUSD < 0 || math.IsNaN(req.CumulativeCostUSD) || math.IsInf(req.CumulativeCostUSD, 0)) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn cost is outside bounds"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin semantic candidate staging: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrSessionNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read candidate session: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", req.SessionID, req.TurnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read candidate turn: %w", err)
	}
	if turn.OutputContract == nil || !turn.OutputContract.RequireSemanticValidation ||
		turn.State != TurnRunning || turn.SendState != SendStateSent ||
		sess.ActiveTurnID != turn.ID || sess.Activity != ActivityRunning {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn does not await semantic validation"}
	}
	validator, err := CompileOutputContract(turn.OutputContract)
	if err != nil || validator.Validate([]byte(req.Message)) != nil {
		return Turn{}, &Error{Code: CodeOutputContractFailed, Detail: "semantic candidate does not satisfy its durable schema"}
	}
	if err := replaceOutputArtifactsTx(ctx, tx, turn.ID, req.Artifacts); err != nil {
		return Turn{}, err
	}
	if err := s.recordTurnUsageTx(ctx, tx, req.SessionID, &turn, req.Usage, req.CumulativeCostUSD, req.CostRecorded); err != nil {
		return Turn{}, err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, candidate_message = ?, candidate_sha256 = ?,
		validation_attempt = ?, validation_error = '', validation_receipt = '', stop_reason = ?,
		usage_input_tokens = ?, usage_cached_input_tokens = ?, usage_output_tokens = ?,
		usage_reasoning_tokens = ?, usage_cost_usd = ?, usage_cost_recorded = ? WHERE id = ?`,
		string(TurnAwaitingValidation), req.Message, req.SHA256, req.Attempt, string(stagedStop),
		turn.Usage.InputTokens, turn.Usage.CachedInputTokens, turn.Usage.OutputTokens,
		turn.Usage.ReasoningTokens, turn.Usage.CostUSD, turn.Usage.CostRecorded, turn.ID); err != nil {
		return Turn{}, fmt.Errorf("stage semantic candidate: %w", err)
	}
	turn.State = TurnAwaitingValidation
	turn.StopReason = stagedStop
	turn.RejectedCandidate, turn.ValidationError = "", ""
	turn.Candidate = &TurnCandidate{Message: req.Message, SHA256: req.SHA256, Attempt: req.Attempt}
	turn.CandidateSHA256 = req.SHA256
	turn.ValidationAttempt = req.Attempt
	turn.OutputArtifacts = outputArtifactMetadata(req.Artifacts)
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventTurnAwaitingValidation, 1,
		mustJSON(map[string]any{"candidate_sha256": req.SHA256, "attempt": req.Attempt})); err != nil {
		return Turn{}, fmt.Errorf("append turn.awaiting_validation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit semantic candidate: %w", err)
	}
	return turn, nil
}

func replaceOutputArtifactsTx(ctx context.Context, tx *sql.Tx, turnID string, artifacts []OutputArtifact) error {
	if len(artifacts) > MaxTurnArtifacts {
		return &Error{Code: CodeInvalidRequest, Detail: "turn has too many output artifacts"}
	}
	total := 0
	seenIDs := make(map[string]bool, len(artifacts))
	seenDigests := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		if err := validateOutputArtifact(artifact); err != nil {
			return err
		}
		if seenIDs[artifact.ID] || seenDigests[artifact.SHA256] {
			return &Error{Code: CodeInvalidRequest, Detail: "turn has duplicate output artifacts"}
		}
		seenIDs[artifact.ID], seenDigests[artifact.SHA256] = true, true
		if total > MaxTurnArtifactBytes-len(artifact.Data) {
			return &Error{Code: CodeInvalidRequest, Detail: "turn output artifact content exceeds its bound"}
		}
		total += len(artifact.Data)
	}
	if err := deleteTurnOutputArtifacts(ctx, tx, turnID); err != nil {
		return err
	}
	for i, artifact := range artifacts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_output_artifacts(turn_id, ordinal, id, name, media_type, sha256, data)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, turnID, i, artifact.ID, artifact.Name, artifact.MediaType, artifact.SHA256, artifact.Data); err != nil {
			return fmt.Errorf("store output artifact: %w", err)
		}
	}
	return nil
}

func outputArtifactMetadata(artifacts []OutputArtifact) []OutputArtifact {
	result := make([]OutputArtifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		artifact.Bytes = int64(len(artifact.Data))
		artifact.Data = nil
		result = append(result, artifact)
	}
	return result
}

// RejectTurnCandidate records caller-owned semantic violations and either
// requeues the same logical turn for repair or fails it at the shared
// three-candidate bound. The rejected bytes never become an assistant message.
func (s *Store) RejectTurnCandidate(ctx context.Context, req RejectTurnCandidateRequest) (Turn, error) {
	if !validBoundedText(req.SessionID, MaxIDBytes) || !validBoundedText(req.TurnID, MaxIDBytes) ||
		len(req.CandidateSHA256) != sha256.Size*2 || len(req.Violations) == 0 || len(req.Violations) > 20 {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "semantic rejection is outside bounds"}
	}
	violations := make([]string, 0, len(req.Violations))
	// The stored detail has one newline between adjacent violations.
	total := len(req.Violations) - 1
	for _, violation := range req.Violations {
		violation = strings.TrimSpace(strings.ToValidUTF8(violation, "�"))
		if violation == "" || len(violation) > MaxErrorDetailBytes || total > MaxErrorDetailBytes-len(violation) {
			return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "semantic violation is outside bounds"}
		}
		total += len(violation)
		violations = append(violations, violation)
	}
	detail := strings.Join(violations, "\n")
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin semantic candidate rejection: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrSessionNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read candidate session for rejection: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", req.SessionID, req.TurnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read candidate turn for rejection: %w", err)
	}
	if turn.SemanticRejectionApplied(req.CandidateSHA256) {
		return turn, nil
	}
	if turn.State != TurnAwaitingValidation || turn.Candidate == nil || sess.ActiveTurnID != turn.ID {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn has no semantic candidate awaiting rejection"}
	}
	if turn.Candidate.SHA256 != req.CandidateSHA256 {
		return Turn{}, &Error{Code: CodeRevisionConflict, Detail: "semantic candidate digest is stale"}
	}
	now := s.now()
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventOutputContractRejected, 1, mustJSON(map[string]any{
		"attempt": turn.ValidationAttempt, "candidate_sha256": req.CandidateSHA256,
		"semantic": true, "violations": violations,
	})); err != nil {
		return Turn{}, fmt.Errorf("append semantic output rejection: %w", err)
	}
	turn.Candidate = nil
	turn.ValidationError = detail
	if turn.ValidationAttempt >= MaxOutputContractAttempts {
		if err := deleteTurnArtifacts(ctx, tx, turn.ID); err != nil {
			return Turn{}, err
		}
		if err := deleteTurnOutputArtifacts(ctx, tx, turn.ID); err != nil {
			return Turn{}, err
		}
		turn.OutputArtifacts = nil
		failureDetail := fmt.Sprintf("caller rejected semantic output after %d attempts", turn.ValidationAttempt)
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?,
			assistant_message = '', candidate_message = '',
			validation_error = ?, error_code = ?, error_detail = ? WHERE id = ?`,
			string(TurnFailed), now.UnixNano(), string(StopError), detail,
			string(CodeOutputContractFailed), failureDetail, turn.ID); err != nil {
			return Turn{}, fmt.Errorf("fail rejected semantic turn: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?,
			turns_used = turns_used + 1, updated_at = ? WHERE id = ?`,
			string(ActivityParked), now.UnixNano(), sess.ID); err != nil {
			return Turn{}, fmt.Errorf("park rejected semantic turn: %w", err)
		}
		turn.State, turn.FinishedAt, turn.StopReason = TurnFailed, now, StopError
		turn.ErrorCode, turn.ErrorDetail = CodeOutputContractFailed, failureDetail
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventTurnFailed, 1,
			mustJSON(map[string]any{"error_code": string(turn.ErrorCode), "detail": failureDetail, "ordinal": turn.Ordinal})); err != nil {
			return Turn{}, fmt.Errorf("append rejected semantic turn failure: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionParked, 1,
			mustJSON(map[string]any{"reason": string(StopError)})); err != nil {
			return Turn{}, fmt.Errorf("append rejected semantic session parked: %w", err)
		}
		if sess.TurnsUsed+1 >= sess.MaxTurns {
			if err := s.exhaustQueuedTx(ctx, tx, req.SessionID, now); err != nil {
				return Turn{}, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, revision = revision + 1 WHERE id = ?`, string(SessionExhausted), req.SessionID); err != nil {
				return Turn{}, fmt.Errorf("mark max-turn budget exhausted: %w", err)
			}
			if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionStateChanged, 1, mustJSON(map[string]any{"state": string(SessionExhausted)})); err != nil {
				return Turn{}, fmt.Errorf("append max-turn session.state_changed: %w", err)
			}
			if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventBudgetExhausted, 1, mustJSON(map[string]any{"reason": string(StopBudget)})); err != nil {
				return Turn{}, fmt.Errorf("append max-turn budget.exhausted: %w", err)
			}
		}
	} else {
		turn.OutputArtifacts, err = readOutputArtifactMetadata(ctx, tx, turn.ID)
		if err != nil {
			return Turn{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, send_state = ?,
			validation_error = ?, validation_receipt = '' WHERE id = ?`,
			string(TurnQueued), string(SendStateSent), detail, turn.ID); err != nil {
			return Turn{}, fmt.Errorf("requeue rejected semantic turn: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?,
			queued_turn_count = queued_turn_count + 1, queued_prompt_bytes = queued_prompt_bytes + ?, updated_at = ? WHERE id = ?`,
			string(ActivityParked), len(turn.Prompt), now.UnixNano(), sess.ID); err != nil {
			return Turn{}, fmt.Errorf("requeue rejected semantic session: %w", err)
		}
		// Preserve delivery to this transcript. A rotation resets send_state and
		// crash recovery must then replay the full repair on its unsent lease.
		turn.State, turn.SendState = TurnQueued, SendStateSent
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit semantic candidate rejection: %w", err)
	}
	return turn, nil
}

func (s *Store) CompleteTurn(ctx context.Context, req CompleteTurnRequest) (Turn, error) {
	if req.SessionID == "" || req.TurnID == "" {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "session and turn are required"}
	}
	if len(req.Message) > MaxEventPayloadBytes || !utf8.ValidString(req.Message) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "assistant message is outside bounds"}
	}
	if len(req.Artifacts) > MaxTurnArtifacts {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn has too many output artifacts"}
	}
	if req.CostRecorded && (req.CumulativeCostUSD < 0 || math.IsNaN(req.CumulativeCostUSD) || math.IsInf(req.CumulativeCostUSD, 0)) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn cost is outside bounds"}
	}
	if !CompletedStopReason(req.StopReason) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn stop reason cannot complete a turn"}
	}
	total := 0
	seenIDs := make(map[string]bool, len(req.Artifacts))
	seenDigests := make(map[string]bool, len(req.Artifacts))
	for _, artifact := range req.Artifacts {
		if err := validateOutputArtifact(artifact); err != nil {
			return Turn{}, err
		}
		if seenIDs[artifact.ID] || seenDigests[artifact.SHA256] {
			return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn has duplicate output artifacts"}
		}
		seenIDs[artifact.ID], seenDigests[artifact.SHA256] = true, true
		if total > MaxTurnArtifactBytes-len(artifact.Data) {
			return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn output artifact content exceeds its bound"}
		}
		total += len(artifact.Data)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin turn completion: %w", err)
	}
	defer tx.Rollback()
	var sess Session
	if sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID)); errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrSessionNotFound
	} else if err != nil {
		return Turn{}, fmt.Errorf("read session for completion: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", req.SessionID, req.TurnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	} else if err != nil {
		return Turn{}, fmt.Errorf("read turn for completion: %w", err)
	}
	semanticAcceptance := turn.OutputContract != nil && turn.OutputContract.RequireSemanticValidation
	if semanticAcceptance {
		if turn.State == TurnCompleted && turn.ValidationReceipt != "" {
			digest := sha256.Sum256([]byte(turn.AssistantMessage))
			if req.CandidateSHA256 == hex.EncodeToString(digest[:]) {
				return turn, nil
			}
			return Turn{}, &Error{Code: CodeRevisionConflict, Detail: "semantic candidate digest is stale"}
		}
		if turn.State != TurnAwaitingValidation || turn.Candidate == nil {
			return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn has no semantic candidate awaiting acceptance"}
		}
		if req.CandidateSHA256 == "" || req.CandidateSHA256 != turn.Candidate.SHA256 {
			return Turn{}, &Error{Code: CodeRevisionConflict, Detail: "semantic candidate digest is stale"}
		}
		if req.Message != "" || len(req.Artifacts) != 0 || req.StopReason != "" {
			return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "semantic acceptance uses the stored candidate"}
		}
		req.Message = turn.Candidate.Message
		req.StopReason = turn.StopReason
		req.Usage = turn.Usage
		req.CumulativeCostUSD, req.CostRecorded = 0, false
	} else if turn.State != TurnRunning || turn.SendState != SendStateSent || req.CandidateSHA256 != "" {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn is not running after send"}
	}
	if sess.ActiveTurnID != turn.ID || sess.Activity != ActivityRunning {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn is not the session's active turn"}
	}
	now := s.now()
	turn.State = TurnCompleted
	turn.FinishedAt = now
	turn.StopReason = req.StopReason
	if turn.StopReason == "" {
		turn.StopReason = StopEndTurn
	}
	turn.AssistantMessage = req.Message
	if semanticAcceptance {
		turn.ValidationReceipt = s.id("validation")
	}
	turn.Candidate = nil
	if err := s.recordTurnUsageTx(ctx, tx, req.SessionID, &turn, req.Usage, req.CumulativeCostUSD, req.CostRecorded); err != nil {
		return Turn{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?,
	    assistant_message = ?, usage_input_tokens = ?, usage_cached_input_tokens = ?,
	    usage_output_tokens = ?, usage_reasoning_tokens = ?, usage_cost_usd = ?,
	    usage_cost_recorded = ?, candidate_message = '', validation_receipt = ? WHERE id = ?`,
		string(turn.State), now.UnixNano(), string(turn.StopReason), turn.AssistantMessage,
		turn.Usage.InputTokens, turn.Usage.CachedInputTokens,
		turn.Usage.OutputTokens, turn.Usage.ReasoningTokens,
		turn.Usage.CostUSD, turn.Usage.CostRecorded, turn.ValidationReceipt, turn.ID); err != nil {
		return Turn{}, fmt.Errorf("complete turn: %w", err)
	}
	if err := deleteTurnArtifacts(ctx, tx, turn.ID); err != nil {
		return Turn{}, err
	}
	for i, artifact := range req.Artifacts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_output_artifacts(turn_id, ordinal, id, name, media_type, sha256, data)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, turn.ID, i, artifact.ID, artifact.Name, artifact.MediaType, artifact.SHA256, artifact.Data); err != nil {
			return Turn{}, fmt.Errorf("store output artifact: %w", err)
		}
		artifact.Data = nil
		turn.OutputArtifacts = append(turn.OutputArtifacts, artifact)
	}
	if req.Message != "" {
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventAssistantMessage, 1, mustJSON(map[string]any{"text": req.Message, "final": true})); err != nil {
			return Turn{}, fmt.Errorf("append assistant.message: %w", err)
		}
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventTurnCompleted, 1, mustJSON(map[string]any{"stop_reason": string(turn.StopReason)})); err != nil {
		return Turn{}, fmt.Errorf("append turn.completed: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?,
	    turns_used = turns_used + 1, updated_at = ? WHERE id = ?`,
		string(ActivityParked), now.UnixNano(), req.SessionID); err != nil {
		return Turn{}, fmt.Errorf("park session after turn: %w", err)
	}
	if sess.TurnsUsed+1 >= sess.MaxTurns {
		if err := s.exhaustQueuedTx(ctx, tx, req.SessionID, now); err != nil {
			return Turn{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, revision = revision + 1 WHERE id = ?`, string(SessionExhausted), req.SessionID); err != nil {
			return Turn{}, fmt.Errorf("mark max-turn budget exhausted: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionStateChanged, 1, mustJSON(map[string]any{"state": string(SessionExhausted)})); err != nil {
			return Turn{}, fmt.Errorf("append max-turn session.state_changed: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventBudgetExhausted, 1, mustJSON(map[string]any{"reason": string(StopBudget)})); err != nil {
			return Turn{}, fmt.Errorf("append max-turn budget.exhausted: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit turn completion: %w", err)
	}
	if semanticAcceptance {
		turn.OutputArtifacts, err = readOutputArtifactMetadata(ctx, s.db, turn.ID)
		if err != nil {
			return Turn{}, err
		}
	}
	return turn, nil
}

// recordTurnUsageTx keeps turn totals and the current native-session cost cursor
// in one transaction. Unknown cost leaves the cursor untouched; a lower observed
// counter starts a new segment while retaining spend already recorded on the turn.
func (s *Store) recordTurnUsageTx(ctx context.Context, tx *sql.Tx, sessionID string, turn *Turn, usage Usage, cumulativeCost float64, costRecorded bool) error {
	if costRecorded && (cumulativeCost < 0 || math.IsNaN(cumulativeCost) || math.IsInf(cumulativeCost, 0)) {
		return &Error{Code: CodeInvalidRequest, Detail: "turn cost is outside bounds"}
	}

	if !usage.Recorded() && !costRecorded {
		return nil
	}
	turn.Usage.InputTokens = max(turn.Usage.InputTokens, usage.InputTokens)
	turn.Usage.CachedInputTokens = max(turn.Usage.CachedInputTokens, usage.CachedInputTokens)
	turn.Usage.OutputTokens = max(turn.Usage.OutputTokens, usage.OutputTokens)
	turn.Usage.ReasoningTokens = max(turn.Usage.ReasoningTokens, usage.ReasoningTokens)
	if costRecorded {
		var previous float64
		var recorded bool
		if err := tx.QueryRowContext(ctx, `SELECT usage_cumulative_cost_usd, usage_cost_recorded FROM sessions WHERE id = ?`, sessionID).
			Scan(&previous, &recorded); err != nil {
			return fmt.Errorf("read cumulative session cost: %w", err)
		}
		cost := cumulativeCost
		if recorded && cumulativeCost >= previous {
			cost -= previous
		}
		turn.Usage.CostUSD += cost
		turn.Usage.CostRecorded = true
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET usage_cumulative_cost_usd = ?,
		    usage_cost_recorded = 1 WHERE id = ?`, cumulativeCost, sessionID); err != nil {
			return fmt.Errorf("record cumulative session cost: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET usage_input_tokens = ?, usage_cached_input_tokens = ?,
	    usage_output_tokens = ?, usage_reasoning_tokens = ?, usage_cost_usd = ?, usage_cost_recorded = ? WHERE id = ?`,
		turn.Usage.InputTokens, turn.Usage.CachedInputTokens, turn.Usage.OutputTokens, turn.Usage.ReasoningTokens,
		turn.Usage.CostUSD, turn.Usage.CostRecorded, turn.ID); err != nil {
		return fmt.Errorf("record usage of an unfinished turn: %w", err)
	}
	return nil
}

func (s *Store) FailTurn(ctx context.Context, req FailTurnRequest) (Turn, error) {
	if req.SessionID == "" || req.TurnID == "" || !validBoundedText(req.SessionID, MaxIDBytes) || !validBoundedText(req.TurnID, MaxIDBytes) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "session and turn are required"}
	}
	if !validErrorCode(req.ErrorCode) || len(req.ErrorDetail) > MaxErrorDetailBytes || !utf8.ValidString(req.ErrorDetail) {
		return Turn{}, &Error{Code: CodeInvalidRequest, Detail: "turn failure code and detail are outside bounds"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Turn{}, fmt.Errorf("begin turn failure: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrSessionNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read session for turn failure: %w", err)
	}
	turn, err := scanTurn(tx.QueryRowContext(ctx, turnSelect+" WHERE session_id = ? AND id = ?", req.SessionID, req.TurnID))
	if errors.Is(err, sql.ErrNoRows) {
		return Turn{}, ErrTurnNotFound
	}
	if err != nil {
		return Turn{}, fmt.Errorf("read turn for failure: %w", err)
	}
	if sess.ActiveTurnID != turn.ID || (turn.State != TurnStarting && turn.State != TurnRunning) {
		return Turn{}, &Error{Code: CodeTurnNotRunnable, Detail: "turn is not the active starting or running turn"}
	}
	now := s.now()
	turn.RejectedCandidate = ""
	turn.State = TurnFailed
	turn.FinishedAt = now
	turn.StopReason = StopError
	turn.ErrorCode = req.ErrorCode
	turn.ErrorDetail = req.ErrorDetail
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?, candidate_message = '', error_code = ?, error_detail = ? WHERE id = ?`, string(turn.State), now.UnixNano(), string(turn.StopReason), string(turn.ErrorCode), turn.ErrorDetail, turn.ID); err != nil {
		return Turn{}, fmt.Errorf("fail turn: %w", err)
	}
	if err := s.recordTurnUsageTx(ctx, tx, req.SessionID, &turn, req.Usage, req.CumulativeCostUSD, req.CostRecorded); err != nil {
		return Turn{}, err
	}
	if err := deleteTurnArtifacts(ctx, tx, turn.ID); err != nil {
		return Turn{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_turn_id = '', activity = ?, turns_used = turns_used + 1, updated_at = ? WHERE id = ?`, string(ActivityParked), now.UnixNano(), req.SessionID); err != nil {
		return Turn{}, fmt.Errorf("park failed turn session: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, EventTurnFailed, 1, mustJSON(map[string]any{
		"error_code": string(turn.ErrorCode), "detail": turn.ErrorDetail, "ordinal": turn.Ordinal,
	})); err != nil {
		return Turn{}, fmt.Errorf("append turn.failed: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionParked, 1, mustJSON(map[string]any{"reason": string(turn.StopReason)})); err != nil {
		return Turn{}, fmt.Errorf("append session.parked: %w", err)
	}
	if sess.TurnsUsed+1 >= sess.MaxTurns {
		if err := s.exhaustQueuedTx(ctx, tx, req.SessionID, now); err != nil {
			return Turn{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, revision = revision + 1, updated_at = ? WHERE id = ?`, string(SessionExhausted), now.UnixNano(), req.SessionID); err != nil {
			return Turn{}, fmt.Errorf("exhaust failed-turn budget: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionStateChanged, 1, mustJSON(map[string]any{"state": string(SessionExhausted)})); err != nil {
			return Turn{}, fmt.Errorf("append failed-turn state change: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventBudgetExhausted, 1, mustJSON(map[string]any{"reason": string(StopBudget)})); err != nil {
			return Turn{}, fmt.Errorf("append failed-turn budget exhaustion: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit turn failure: %w", err)
	}
	return turn, nil
}

func validErrorCode(code ErrorCode) bool {
	return code != "" && validBoundedText(string(code), MaxMethodBytes)
}

func (s *Store) CloseSession(ctx context.Context, key string, req CloseSessionRequest) (Session, error) {
	hash, err := CanonicalRequestHash(req)
	if err != nil {
		return Session{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin session close: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, "CloseSession", key, hash)
	if err != nil {
		return Session{}, err
	}
	if replay {
		if err := tx.Commit(); err != nil {
			return Session{}, fmt.Errorf("commit close replay: %w", err)
		}
		return s.replaySession(op)
	}
	if req.SessionID == "" || !validBoundedText(req.SessionID, MaxIDBytes) || req.ExpectedRevision <= 0 {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidRequest, Detail: "session and revision are required"})
	}
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, s.failAndCommit(tx, op.ID, ErrSessionNotFound)
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for close: %w", err)
	}
	if err := validateRevision(sess, req.ExpectedRevision); err != nil {
		return Session{}, s.failAndCommit(tx, op.ID, err)
	}
	if sess.State == SessionClosed || sess.State == SessionDiscarded {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidSessionState, Detail: "session is already terminal"})
	}
	var activeOrQueued int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE session_id = ? AND state IN (?, ?, ?)`, req.SessionID, string(TurnQueued), string(TurnStarting), string(TurnRunning)).Scan(&activeOrQueued); err != nil {
		return Session{}, fmt.Errorf("check session turn queue for close: %w", err)
	}
	if sess.ActiveTurnID != "" || activeOrQueued != 0 {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidSessionState, Detail: "session must have no active or queued turns"})
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, activity = ?, revision = revision + 1, updated_at = ? WHERE id = ?`, string(SessionClosed), string(ActivityParked), now.UnixNano(), req.SessionID); err != nil {
		return Session{}, fmt.Errorf("close session: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionClosed, 1, mustJSON(map[string]any{"state": string(SessionClosed)})); err != nil {
		return Session{}, fmt.Errorf("append session.closed: %w", err)
	}
	sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if err != nil {
		return Session{}, fmt.Errorf("read closed session: %w", err)
	}
	result, err := json.Marshal(sess)
	if err != nil {
		return Session{}, fmt.Errorf("encode closed session: %w", err)
	}
	if err := s.completeOperationTx(ctx, tx, op.ID, "session", sess.ID, result); err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit session close: %w", err)
	}
	return sess, nil
}

func (s *Store) ExtendBudget(ctx context.Context, key string, req ExtendBudgetRequest) (Session, error) {
	hash, err := CanonicalRequestHash(req)
	if err != nil {
		return Session{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin budget extension: %w", err)
	}
	defer tx.Rollback()
	op, replay, err := s.reserveOperationTx(ctx, tx, "ExtendBudget", key, hash)
	if err != nil {
		return Session{}, err
	}
	if replay {
		if err := tx.Commit(); err != nil {
			return Session{}, fmt.Errorf("commit budget extension replay: %w", err)
		}
		return s.replaySession(op)
	}
	if req.SessionID == "" || !validBoundedText(req.SessionID, MaxIDBytes) || req.ExpectedRevision <= 0 || req.AdditionalTurns <= 0 {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidRequest, Detail: "session, revision, and positive budget addition are required"})
	}
	if req.AdditionalTurns > MaxTurnsLimit {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidRequest, Detail: fmt.Sprintf("budget addition is above the limit of %d turns", MaxTurnsLimit)})
	}
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, s.failAndCommit(tx, op.ID, ErrSessionNotFound)
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for budget extension: %w", err)
	}
	if err := validateRevision(sess, req.ExpectedRevision); err != nil {
		return Session{}, s.failAndCommit(tx, op.ID, err)
	}
	if sess.State == SessionClosed || sess.State == SessionDiscarded {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidSessionState, Detail: "terminal session cannot extend budget"})
	}
	if req.AdditionalTurns > MaxTurnsLimit-sess.MaxTurns {
		return Session{}, s.failAndCommit(tx, op.ID, &Error{Code: CodeInvalidRequest, Detail: "extended budget exceeds the maximum turn limit"})
	}
	newMax := sess.MaxTurns + req.AdditionalTurns
	state := SessionExhausted
	if sess.TurnsUsed < newMax {
		state = SessionOpen
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET max_turns = ?, state = ?, revision = revision + 1, updated_at = ? WHERE id = ?`, newMax, string(state), now.UnixNano(), req.SessionID); err != nil {
		return Session{}, fmt.Errorf("extend session budget: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, req.SessionID, "", EventSessionStateChanged, 1, mustJSON(map[string]any{
		"state": string(state), "max_turns": newMax, "additional_turns": req.AdditionalTurns,
	})); err != nil {
		return Session{}, fmt.Errorf("append budget state change: %w", err)
	}
	sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", req.SessionID))
	if err != nil {
		return Session{}, fmt.Errorf("read extended session: %w", err)
	}
	result, err := json.Marshal(sess)
	if err != nil {
		return Session{}, fmt.Errorf("encode extended session: %w", err)
	}
	if err := s.completeOperationTx(ctx, tx, op.ID, "session", sess.ID, result); err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit budget extension: %w", err)
	}
	return sess, nil
}

// MarkSessionDiscarded records the controller tombstone after the workspace removal has been
// proven. It intentionally leaves the session row and its event history available for operation
// replay and audit.
func (s *Store) MarkSessionDiscarded(ctx context.Context, sessionID string) (Session, error) {
	if sessionID == "" || !validBoundedText(sessionID, MaxIDBytes) {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "session id is required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin session discard: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for discard: %w", err)
	}
	if sess.State == SessionDiscarded {
		return sess, nil
	}
	if sess.State != SessionClosed || sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 {
		return Session{}, &Error{Code: CodeInvalidSessionState, Detail: "session must be closed with no active or queued turns"}
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, activity = ?, revision = revision + 1, updated_at = ? WHERE id = ?`,
		string(SessionDiscarded), string(ActivityParked), now.UnixNano(), sessionID); err != nil {
		return Session{}, fmt.Errorf("mark session discarded: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, sessionID, "", EventWorkspaceDiscarded, 1,
		mustJSON(map[string]any{"state": string(SessionDiscarded)})); err != nil {
		return Session{}, fmt.Errorf("append workspace.discarded: %w", err)
	}
	sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if err != nil {
		return Session{}, fmt.Errorf("read discarded session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit session discard: %w", err)
	}
	return sess, nil
}

// RetireQuarantinedSession tombstones a session the daemon quarantined at start. Unlike
// MarkSessionDiscarded it accepts any live state: a quarantined session can never run, so its
// queued turns are exhausted the way a discard exhausts them and a turn that was active when the
// daemon lost authority stays in history as it was, with the session's active pointer cleared.
// Nothing on disk is touched here; the caller has already established that Coop holds no
// authority over the workspace.
func (s *Store) RetireQuarantinedSession(ctx context.Context, sessionID string) (Session, error) {
	if sessionID == "" || !validBoundedText(sessionID, MaxIDBytes) {
		return Session{}, &Error{Code: CodeInvalidRequest, Detail: "session id is required"}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin quarantined session retirement: %w", err)
	}
	defer tx.Rollback()
	sess, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session for retirement: %w", err)
	}
	if sess.State == SessionDiscarded {
		return sess, nil
	}
	now := s.now()
	if err := s.exhaustQueuedTx(ctx, tx, sessionID, now); err != nil {
		return Session{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, activity = ?, active_turn_id = '', revision = revision + 1, updated_at = ? WHERE id = ?`,
		string(SessionDiscarded), string(ActivityParked), now.UnixNano(), sessionID); err != nil {
		return Session{}, fmt.Errorf("retire quarantined session: %w", err)
	}
	if _, err := s.appendEventTx(ctx, tx, sessionID, "", EventWorkspaceDiscarded, 1,
		mustJSON(map[string]any{"state": string(SessionDiscarded), "retired": true})); err != nil {
		return Session{}, fmt.Errorf("append workspace.discarded: %w", err)
	}
	sess, err = scanSession(tx.QueryRowContext(ctx, sessionSelect+" WHERE id = ?", sessionID))
	if err != nil {
		return Session{}, fmt.Errorf("read retired session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit quarantined session retirement: %w", err)
	}
	return sess, nil
}

func (s *Store) exhaustQueuedTx(ctx context.Context, tx *sql.Tx, sessionID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, ordinal FROM turns WHERE session_id = ? AND state = ? ORDER BY ordinal`, sessionID, string(TurnQueued))
	if err != nil {
		return fmt.Errorf("find queued turns for budget: %w", err)
	}
	defer rows.Close()
	type queued struct {
		id      string
		ordinal int64
	}
	var queuedTurns []queued
	for rows.Next() {
		var item queued
		if err := rows.Scan(&item.id, &item.ordinal); err != nil {
			return fmt.Errorf("scan queued turn for budget: %w", err)
		}
		queuedTurns = append(queuedTurns, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read queued turns for budget: %w", err)
	}
	for _, item := range queuedTurns {
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, finished_at = ?, stop_reason = ?, candidate_message = '', error_code = ?, error_detail = ? WHERE id = ?`, string(TurnBudgetExhausted), now.UnixNano(), string(StopBudget), string(CodeBudgetExhausted), "budget exhausted", item.id); err != nil {
			return fmt.Errorf("terminalize queued turn: %w", err)
		}
		if _, err := s.appendEventTx(ctx, tx, sessionID, item.id, EventTurnFailed, 1, mustJSON(map[string]any{"error_code": string(CodeBudgetExhausted), "ordinal": item.ordinal})); err != nil {
			return fmt.Errorf("append queued budget event: %w", err)
		}
		if err := deleteTurnArtifacts(ctx, tx, item.id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET queued_turn_count = 0, queued_prompt_bytes = 0, updated_at = ? WHERE id = ?`, now.UnixNano(), sessionID); err != nil {
		return fmt.Errorf("clear queued budget counters: %w", err)
	}
	return nil
}

func loadTurnArtifacts(ctx context.Context, tx *sql.Tx, turnID string) ([]InputArtifact, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT name, media_type, sha256, data
		FROM turn_artifacts WHERE turn_id = ? ORDER BY ordinal`, turnID)
	if err != nil {
		return nil, fmt.Errorf("read turn artifacts: %w", err)
	}
	defer rows.Close()
	var artifacts []InputArtifact
	for rows.Next() {
		var artifact InputArtifact
		if err := rows.Scan(&artifact.Name, &artifact.MediaType, &artifact.SHA256, &artifact.Data); err != nil {
			return nil, fmt.Errorf("scan turn artifact: %w", err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read turn artifacts: %w", err)
	}
	return artifacts, nil
}

func deleteTurnArtifacts(ctx context.Context, tx *sql.Tx, turnID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_artifacts WHERE turn_id = ?`, turnID); err != nil {
		return fmt.Errorf("delete terminal turn artifacts: %w", err)
	}
	return nil
}

func deleteTurnOutputArtifacts(ctx context.Context, tx *sql.Tx, turnID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_output_artifacts WHERE turn_id = ?`, turnID); err != nil {
		return fmt.Errorf("delete turn output artifacts: %w", err)
	}
	return nil
}

func (s *Store) AppendEvent(ctx context.Context, req AppendEventRequest) (Event, error) {
	if err := validateEventRequest(req); err != nil {
		return Event{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Event{}, fmt.Errorf("begin event append: %w", err)
	}
	defer tx.Rollback()
	event, err := s.appendEventTx(ctx, tx, req.SessionID, req.TurnID, req.Type, req.Version, req.Payload)
	if err != nil {
		return Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, fmt.Errorf("commit event append: %w", err)
	}
	return event, nil
}

func validateEventRequest(req AppendEventRequest) error {
	if req.SessionID == "" || req.Type == "" || len(req.Type) > MaxMethodBytes || strings.IndexByte(string(req.Type), 0) >= 0 || req.Version <= 0 {
		return &Error{Code: CodeInvalidRequest, Detail: "event session, type, and version are required"}
	}
	if len(req.Payload) == 0 || len(req.Payload) > MaxEventPayloadBytes || !json.Valid(req.Payload) {
		return &Error{Code: CodeEventPayloadTooLarge, Detail: "event payload must be bounded JSON"}
	}
	return nil
}

func (s *Store) appendEventTx(ctx context.Context, tx *sql.Tx, sessionID, turnID string, eventType EventType, version int, payload []byte) (Event, error) {
	if len(payload) == 0 || len(payload) > MaxEventPayloadBytes || !json.Valid(payload) {
		return Event{}, &Error{Code: CodeEventPayloadTooLarge, Detail: "event payload must be bounded JSON"}
	}
	now := s.now()
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET last_event_sequence = last_event_sequence + 1, updated_at = ? WHERE id = ?`, now.UnixNano(), sessionID)
	if err != nil {
		return Event{}, fmt.Errorf("advance event sequence: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Event{}, fmt.Errorf("check event sequence: %w", err)
	} else if affected != 1 {
		return Event{}, ErrSessionNotFound
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, "SELECT last_event_sequence FROM sessions WHERE id = ?", sessionID).Scan(&sequence); err != nil {
		return Event{}, fmt.Errorf("read event sequence: %w", err)
	}
	event := Event{ID: s.id("evt"), SessionID: sessionID, Sequence: sequence, TurnID: turnID, Type: eventType, Version: version, OccurredAt: now, Payload: append([]byte(nil), payload...)}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events (id, session_id, sequence, turn_id, type, version, occurred_at, payload) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, event.ID, event.SessionID, event.Sequence, event.TurnID, string(event.Type), event.Version, event.OccurredAt.UnixNano(), event.Payload); err != nil {
		return Event{}, fmt.Errorf("insert event: %w", err)
	}
	return event, nil
}

func (s *Store) ListEvents(ctx context.Context, sessionID string, after int64, limit int) ([]Event, error) {
	return s.ListEventPage(ctx, sessionID, after, limit, 0)
}

// ListEventPage is ListEvents bounded by payload bytes too: it stops reading rows once the next
// payload would pass maxBytes, so a page of large events no longer reads rows only to drop them.
// The first row is always returned, or one large payload would stall the cursor. A maxBytes of 0
// means no byte bound.
func (s *Store) ListEventPage(ctx context.Context, sessionID string, after int64, limit, maxBytes int) ([]Event, error) {
	if sessionID == "" || after < 0 || maxBytes < 0 {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "invalid event cursor"}
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 0 || limit > 1000 {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "event replay limit is outside bounds"}
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", sessionID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	} else if err != nil {
		return nil, fmt.Errorf("check event session: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, session_id, sequence, turn_id, type, version, occurred_at, payload FROM events WHERE session_id = ? AND sequence > ? ORDER BY sequence LIMIT ?`, sessionID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()
	var events []Event
	budget := maxBytes
	for rows.Next() {
		if s.eventRowScanned != nil {
			s.eventRowScanned()
		}
		var event Event
		var eventType string
		var occurredAt int64
		if err := rows.Scan(&event.ID, &event.SessionID, &event.Sequence, &event.TurnID, &eventType, &event.Version, &occurredAt, &event.Payload); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		if maxBytes > 0 {
			if len(events) > 0 && budget < len(event.Payload) {
				break
			}
			budget -= len(event.Payload)
		}
		event.Type = EventType(eventType)
		event.OccurredAt = fromUnixNano(occurredAt)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return events, nil
}

func (s *Store) completeOperationTx(ctx context.Context, tx *sql.Tx, id, resourceType, resourceID string, result []byte) error {
	if len(result) > MaxOperationResultBytes {
		return &Error{Code: CodeInternal, Detail: "operation result is too large"}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operations SET state = ?, resource_type = ?, resource_id = ?, result = ?, error_code = '', error_detail = '', updated_at = ? WHERE id = ?`, string(OperationSucceeded), resourceType, resourceID, result, s.now().UnixNano(), id); err != nil {
		return fmt.Errorf("complete operation: %w", err)
	}
	return nil
}

func (s *Store) failAndCommit(tx *sql.Tx, id string, err error) error {
	code := CodeOf(err)
	if code == "" {
		code = CodeInternal
	}
	detail := persistedErrorDetail(err)
	if updateErr := s.completeFailureTx(tx, id, code, detail); updateErr != nil {
		return updateErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return fmt.Errorf("commit failed operation: %w", commitErr)
	}
	return err
}

func (s *Store) completeFailureTx(tx *sql.Tx, id string, code ErrorCode, detail string) error {
	detail = boundedErrorDetail(detail)
	if _, err := tx.Exec(`UPDATE operations SET state = ?, error_code = ?, error_detail = ?, updated_at = ? WHERE id = ?`, string(OperationFailed), string(code), detail, s.now().UnixNano(), id); err != nil {
		return fmt.Errorf("fail operation: %w", err)
	}
	return nil
}

func persistedErrorDetail(err error) string {
	var storeErr *Error
	if errors.As(err, &storeErr) {
		return boundedErrorDetail(storeErr.Detail)
	}
	return boundedErrorDetail(err.Error())
}

func boundedErrorDetail(detail string) string {
	if !utf8.ValidString(detail) {
		detail = strings.ToValidUTF8(detail, "\uFFFD")
	}
	if len(detail) <= MaxErrorDetailBytes {
		return detail
	}
	detail = detail[:MaxErrorDetailBytes]
	for !utf8.ValidString(detail) {
		detail = detail[:len(detail)-1]
	}
	return detail
}

func operationError(op Operation) error {
	if op.ErrorCode == "" {
		return &Error{Code: CodeInternal, Detail: "operation failed without an error code"}
	}
	return &Error{Code: op.ErrorCode, Detail: op.ErrorDetail}
}

func mustJSON(value any) []byte {
	b, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return b
}

func fromUnixNano(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.Unix(0, value).UTC()
}
