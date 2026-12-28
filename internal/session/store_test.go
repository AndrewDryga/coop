package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testJobDocument = json.RawMessage(`{"job_ref":"job:test","version":1}`)

const testJobDigest = "23b2f09de62f9a1b0e915c955ae2a29cf30b386d55491b9b3451b70bf954d960"

func TestSessionStoreIdentitySurvivesReopenAndRelocation(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "old-state")
	store := openTestStore(t, root)
	identity := store.ID()
	if !validStoreID(identity) {
		t.Fatalf("invalid new store identity %q", identity)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, root)
	if reopened.ID() != identity {
		t.Fatalf("reopen changed store identity: %q != %q", reopened.ID(), identity)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(parent, "moved-state")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	relocated := openTestStore(t, moved)
	defer relocated.Close()
	if relocated.ID() != identity {
		t.Fatalf("relocation changed store identity: %q != %q", relocated.ID(), identity)
	}
}

func TestSessionStoreIdentityIsNeverRegeneratedWhenMissingOrCorrupt(t *testing.T) {
	for _, test := range []struct {
		name, query string
	}{
		{"missing", `DELETE FROM store_identity`},
		{"corrupt", `UPDATE store_identity SET id = 'not-a-store-id'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "state")
			store := openTestStore(t, root)
			if _, err := store.db.Exec(test.query); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := Open(root); err == nil {
				_ = reopened.Close()
				t.Fatal("Open regenerated an established store identity")
			}
		})
	}
}

func TestOpenProtectsRootDatabaseAndRejectsUnsafeRoots(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	assertMode(t, root, 0o700)
	assertMode(t, filepath.Join(root, databaseName), 0o600)
	store = openTestStore(t, root)
	defer store.Close()
	var foreignKeys int
	if err := store.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, err=%v", foreignKeys, err)
	}
	var journalMode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil || journalMode != "wal" {
		t.Fatalf("journal_mode = %q, err=%v", journalMode, err)
	}
	var timeout int
	if err := store.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != busyTimeout {
		t.Fatalf("busy_timeout = %d, err=%v", timeout, err)
	}

	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(link); err == nil {
		t.Fatal("Open accepted a symlink state root")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(file); err == nil {
		t.Fatal("Open accepted a non-directory state root")
	}
}

// The driver discards a connection whose call a context interrupted. Its replacement once came
// up with busy_timeout 0, so the next contended write failed at once with SQLITE_BUSY.
func TestInterruptedCallKeepsConnectionPragmas(t *testing.T) {
	store := openTestStore(t, t.TempDir())
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var rows int
	err := store.db.QueryRowContext(ctx,
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c").Scan(&rows)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("endless query = %v, want an interrupted call", err)
	}
	var timeout, foreignKeys int
	if err := store.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != busyTimeout {
		t.Fatalf("busy_timeout after interrupt = %d, err=%v", timeout, err)
	}
	if err := store.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys after interrupt = %d, err=%v", foreignKeys, err)
	}
}

// Separate open descriptions must conflict on one root, never on another;
// Close releases that kernel authority even when called twice.
func TestOpenExclusivelyOwnsStateRootLockAndReopensAfterClose(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	t.Cleanup(func() { _ = store.Close() })
	assertMode(t, filepath.Join(root, lockName), 0o600)
	second, err := Open(root)
	if second != nil {
		t.Cleanup(func() { _ = second.Close() })
	}
	if err == nil || !strings.Contains(err.Error(), "another session daemon owns this state root") {
		t.Fatalf("second state-root open error = %v", err)
	}
	other := openTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = other.Close() })
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, root)
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	unsafeRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(unsafeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(unsafeRoot, lockName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(unsafeRoot); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory lock error = %v", err)
	}

	linkRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(linkRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), filepath.Join(linkRoot, lockName)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(linkRoot); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink lock error = %v", err)
	}
}

func TestPersistenceAndOperationReplayBeforeRevisionValidation(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "create-1", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "turn-1", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "durable prompt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTestStore(t, root)
	defer store.Close()
	gotSession, err := store.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSession.Target != sess.Target || gotSession.LastEventSequence != 2 {
		t.Fatalf("reopened session = %+v", gotSession)
	}
	gotTurn, err := store.GetTurn(ctx, sess.ID, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTurn.Prompt != "durable prompt" || gotTurn.Ordinal != 1 {
		t.Fatalf("reopened turn = %+v", gotTurn)
	}

	// Cancellation advances the control revision. The exact retry must replay before
	// checking that stale revision, and must not create a second turn.
	if _, err := store.CancelTurn(ctx, "cancel-1", CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.SubmitTurn(ctx, "turn-1", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "durable prompt"})
	if err != nil {
		t.Fatal(err)
	}
	if replayed.ID != turn.ID {
		t.Fatalf("replayed turn ID = %q, want %q", replayed.ID, turn.ID)
	}
	if op, err := store.GetOperation(ctx, "turn-1"); err != nil || op.State != OperationSucceeded || op.ResourceID != turn.ID {
		t.Fatalf("turn operation = %+v, %v", op, err)
	} else if strings.Contains(string(op.Result), "durable prompt") || !strings.Contains(string(op.Result), `"receipt_version":1`) {
		t.Fatalf("turn operation kept a full turn result: %s", op.Result)
	}
}

func TestTurnRuntimeBindingSurvivesCompletionUntilExactCleanup(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "runtime-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SubmitTurn(ctx, "runtime-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", turn, ok, err)
	}
	first, second := "session-111111111111111111111111", "session-222222222222222222222222"
	if err := store.BindTurnRuntime(ctx, sess.ID, turn.ID, "", first); err != nil {
		t.Fatal(err)
	}
	if err := store.BindTurnRuntime(ctx, sess.ID, turn.ID, "", second); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("stale runtime replacement error = %v", err)
	}
	if err := store.BindTurnRuntime(ctx, sess.ID, turn.ID, first, second); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	completed, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: "done",
	})
	if err != nil {
		t.Fatal(err)
	}
	if completed.RuntimeRunID != second {
		t.Fatalf("completed runtime receipt = %q, want %q", completed.RuntimeRunID, second)
	}
	cleanup, err := store.ListRuntimeCleanupTurns(ctx)
	if err != nil || len(cleanup) != 1 || cleanup[0].State != TurnCompleted || cleanup[0].RuntimeRunID != second {
		t.Fatalf("terminal runtime cleanup = %+v, err=%v", cleanup, err)
	}
	if err := store.ClearTurnRuntime(ctx, sess.ID, turn.ID, first); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("stale runtime clear error = %v", err)
	}
	if err := store.ClearTurnRuntime(ctx, sess.ID, turn.ID, second); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearTurnRuntime(ctx, sess.ID, turn.ID, second); err != nil {
		t.Fatalf("idempotent runtime clear: %v", err)
	}
	if cleanup, err := store.ListRuntimeCleanupTurns(ctx); err != nil || len(cleanup) != 0 {
		t.Fatalf("runtime cleanup after receipt retirement = %+v, err=%v", cleanup, err)
	}
}

func TestTurnArtifactsAreDurableBoundAndRemovedAfterCompletion(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "artifact-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("\x89PNG\r\n\x1a\nartifact")
	digest := sha256.Sum256(data)
	artifact := InputArtifact{
		Name: "bug.png", MediaType: "image/png",
		SHA256: hex.EncodeToString(digest[:]), Data: data,
	}
	turn, err := store.SubmitTurn(ctx, "artifact-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "inspect",
		Artifacts: []InputArtifact{artifact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Artifacts) != 0 {
		t.Fatal("admission response exposed artifact bytes")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || len(leased.Artifacts) != 1 {
		t.Fatalf("durable artifact lease = %+v, ok=%v, err=%v", leased.Artifacts, ok, err)
	}
	if string(leased.Artifacts[0].Data) != string(data) {
		t.Fatalf("leased artifact data = %q", leased.Artifacts[0].Data)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: leased.ID, Message: "done",
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM turn_artifacts WHERE turn_id = ?`, leased.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("terminal artifact rows = %d, want 0", count)
	}
}

func TestTurnOutputContractIsDurableAndRejectsTheWrongSchemaDigest(t *testing.T) {
	// A malformed Responder result previously reached the caller because its schema
	// was only an input artifact. The completion boundary needs the contract after a
	// daemon restart, not merely while admitting the HTTP request.
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "contract-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	digest := sha256.Sum256(schema)
	contract := &OutputContract{JSONSchema: schema, SHA256: hex.EncodeToString(digest[:])}
	turn, err := store.SubmitTurn(ctx, "contract-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: contract,
	})
	if err != nil {
		t.Fatal(err)
	}
	if turn.OutputContract == nil || turn.OutputContract.SHA256 != contract.SHA256 {
		t.Fatalf("admitted output contract = %+v", turn.OutputContract)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || leased.OutputContract == nil {
		t.Fatalf("durable output contract lease = %+v, ok=%v, err=%v", leased.OutputContract, ok, err)
	}
	if got := string(leased.OutputContract.JSONSchema); got != string(schema) || leased.OutputContract.SHA256 != contract.SHA256 {
		t.Fatalf("leased output contract = %+v", leased.OutputContract)
	}

	bad := *contract
	bad.SHA256 = strings.Repeat("0", 64)
	if _, err := store.SubmitTurn(ctx, "bad-contract-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: &bad,
	}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("wrong output-contract digest error = %v", err)
	}
}

// The janitor's list leaves out discarded sessions except the ones it still has to clean, and
// keeps the recovery order.
func TestListLiveSessionsForRecoverySkipsDiscardedSessions(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer func() { _ = store.Close() }()
	var ids []string
	for _, key := range []string{"live", "discarded", "pending"} {
		sess, err := store.CreateSession(ctx, "live-recovery-"+key, CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
			Target: "codex:model", MaxTurns: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sess.ID)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id IN (?, ?)`, string(SessionDiscarded), ids[1], ids[2]); err != nil {
		t.Fatal(err)
	}
	all, err := store.ListSessionsForRecovery(ctx)
	if err != nil || len(all) != 3 {
		t.Fatalf("recovery list = %d sessions, %v", len(all), err)
	}
	for _, tc := range []struct {
		include, want []string
	}{
		{nil, ids[:1]},
		{[]string{ids[2], "remote_unknown"}, []string{ids[0], ids[2]}},
	} {
		live, err := store.ListLiveSessionsForRecovery(ctx, tc.include)
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, sess := range live {
			got = append(got, sess.ID)
		}
		for _, sess := range all {
			if slices.Contains(tc.want, sess.ID) {
				want = append(want, sess.ID)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("live recovery list with %v = %v, want %v", tc.include, got, want)
		}
	}
}

// The storage pass must still see a discarded session, whose workspace may remain on disk, and
// must see every other session exactly as startup recovery does.
func TestListSessionsForStorageLeavesOutOnlyDiscardedJobs(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer func() { _ = store.Close() }()
	for _, key := range []string{"live", "discarded"} {
		if _, err := store.CreateSession(ctx, key, CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
			Target: "codex:model", MaxTurns: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	want, err := store.ListSessionsForRecovery(ctx)
	if err != nil || len(want) != 2 {
		t.Fatalf("recovery list = %d sessions, %v", len(want), err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, string(SessionDiscarded), want[1].ID); err != nil {
		t.Fatal(err)
	}
	want[1].State, want[1].JobDocument, want[1].JobRef = SessionDiscarded, nil, ""
	got, err := store.ListSessionsForStorage(ctx)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("storage list = %+v, %v\nwant %+v", got, err, want)
	}
}

// The restore fence, the artifact lookup and the retired-quarantine scan run on every janitor tick
// or restore; each must search its index rather than scan every operation or event ever stored.
func TestJanitorLookupsUseTheirIndexes(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer func() { _ = store.Close() }()
	for _, tc := range []struct {
		name, query, index string
		args               []any
	}{
		{"pending workspace restore", pendingWorkspaceRestore, "operations_method_state", []any{"op", "session"}},
		{"session artifact operations", sessionArtifactOperationIDs, "operations_method_state", []any{"Method", "session"}},
		{"retired quarantined sessions", retiredQuarantinedSessions, "events_type", []any{string(EventWorkspaceDiscarded)}},
	} {
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(plan, func(step string) bool {
			return strings.HasPrefix(step, "SEARCH ") && strings.Contains(step, "INDEX "+tc.index+" ")
		}) {
			t.Errorf("%s plan = %q, want a search of %s", tc.name, plan, tc.index)
		}
	}
}

// A semantic candidate the agent cut short keeps its stop reason through acceptance, so the
// accepted turn tells the controller the same thing an ordinary completed turn would.
func TestSemanticCandidateKeepsItsStopReasonThroughAcceptance(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer func() { _ = store.Close() }()
	sess, err := store.CreateSession(ctx, "semantic-stop-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		Target: "codex:model", MaxTurns: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"]}`)
	digest := sha256.Sum256(schema)
	if _, err := store.SubmitTurn(ctx, "semantic-stop-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: &OutputContract{JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]), RequireSemanticValidation: true},
	}); err != nil {
		t.Fatal(err)
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	candidate := `{"reply":"partial"}`
	candidateDigest := sha256.Sum256([]byte(candidate))
	staged, err := store.StageTurnCandidate(ctx, StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: candidate,
		SHA256: hex.EncodeToString(candidateDigest[:]), Attempt: 1, StopReason: StopMaxTokens,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: staged.Candidate.SHA256, StopReason: StopRefusal,
	}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("acceptance that rewrites the stop reason = %v", err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: "x", StopReason: StopCancelled,
	}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("completion with a failure stop reason = %v", err)
	}
	completed, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: staged.Candidate.SHA256,
	})
	if err != nil || completed.State != TurnCompleted || completed.StopReason != StopMaxTokens {
		t.Fatalf("accepted cut-off candidate = %+v, %v", completed, err)
	}
}

func TestSemanticCandidateMustBeAcceptedByDigestBeforeTheTurnCompletes(t *testing.T) {
	// A schema-valid Responder result could still contradict the frozen episode.
	// Once Coop completed it, the caller could only bolt on another correction
	// turn. The candidate must stay unpublished and retryable until the caller
	// accepts these exact bytes.
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "semantic-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		Target: "codex:model", MaxTurns: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	digest := sha256.Sum256(schema)
	input := []byte("evidence for semantic validation")
	inputDigest := sha256.Sum256(input)
	turn, err := store.SubmitTurn(ctx, "semantic-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		Artifacts: []InputArtifact{{Name: "evidence.txt", MediaType: "text/plain", SHA256: hex.EncodeToString(inputDigest[:]), Data: input}},
		OutputContract: &OutputContract{
			JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]),
			RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertInputs := func(want int) {
		t.Helper()
		var count int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM turn_artifacts WHERE turn_id = ?`, turn.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("semantic input rows = %d, want %d", count, want)
		}
		if want > 0 {
			var data []byte
			if err := store.db.QueryRowContext(ctx, `SELECT data FROM turn_artifacts WHERE turn_id = ?`, turn.ID).Scan(&data); err != nil || !bytes.Equal(data, input) {
				t.Fatalf("semantic input custody changed: %q, %v", data, err)
			}
		}
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: `{"reply":"unsafe"}`,
	}); CodeOf(err) != CodeTurnNotRunnable {
		t.Fatalf("unaccepted semantic completion error = %v", err)
	}

	candidateBytes := `{"reply":"safe"}`
	candidateDigest := sha256.Sum256([]byte(candidateBytes))
	output := []byte("\x89PNG\r\n\x1a\nvalidated visual")
	outputDigest := sha256.Sum256(output)
	artifact := OutputArtifact{ID: "semantic-output", Name: "result.png", MediaType: "image/png",
		SHA256: hex.EncodeToString(outputDigest[:]), Bytes: int64(len(output)), Data: output}
	staged, err := store.StageTurnCandidate(ctx, StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: candidateBytes,
		SHA256: hex.EncodeToString(candidateDigest[:]), Attempt: 1, Artifacts: []OutputArtifact{artifact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if staged.State != TurnAwaitingValidation || staged.AssistantMessage != "" ||
		staged.Candidate == nil || staged.Candidate.Message != candidateBytes {
		t.Fatalf("staged semantic candidate = %+v", staged)
	}
	assertInputs(1)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer func() { _ = store.Close() }()
	assertInputs(1)
	staged, err = store.GetTurn(ctx, sess.ID, turn.ID)
	if err != nil || staged.State != TurnAwaitingValidation || staged.Candidate == nil ||
		staged.Candidate.Message != candidateBytes {
		t.Fatalf("recovered semantic candidate = %+v, err=%v", staged, err)
	}
	cleanupTurns, err := store.ListRuntimeCleanupTurns(ctx)
	if err != nil || len(cleanupTurns) != 1 || cleanupTurns[0].ID != turn.ID ||
		cleanupTurns[0].State != TurnAwaitingValidation {
		t.Fatalf("runtime cleanup turns = %+v, err=%v", cleanupTurns, err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID,
		CandidateSHA256: strings.Repeat("0", 64),
	}); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("stale candidate acceptance error = %v", err)
	}
	assertInputs(1)
	completed, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID,
		CandidateSHA256: staged.Candidate.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != TurnCompleted || completed.AssistantMessage != candidateBytes ||
		completed.Candidate != nil || completed.CandidateSHA256 != staged.Candidate.SHA256 ||
		completed.ValidationReceipt == "" {
		t.Fatalf("accepted semantic turn = %+v", completed)
	}
	assertInputs(0)
	var storedCandidate string
	if err := store.db.QueryRowContext(ctx, `SELECT candidate_message FROM turns WHERE id = ?`, turn.ID).Scan(&storedCandidate); err != nil {
		t.Fatal(err)
	}
	if storedCandidate != "" {
		t.Fatalf("accepted candidate_message = %q, want cleared", storedCandidate)
	}
	stored, err := store.GetTurn(ctx, sess.ID, turn.ID)
	if err != nil || stored.Candidate != nil || stored.CandidateSHA256 != staged.Candidate.SHA256 ||
		stored.ValidationReceipt != completed.ValidationReceipt {
		t.Fatalf("stored accepted semantic turn = %+v, err=%v", stored, err)
	}
	if cleanupTurns, err := store.ListRuntimeCleanupTurns(ctx); err != nil || len(cleanupTurns) != 0 {
		t.Fatalf("runtime cleanup turns after acceptance = %+v, err=%v", cleanupTurns, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	assertInputs(0)
	loaded, err := store.GetTurn(ctx, sess.ID, turn.ID)
	if err != nil || len(loaded.OutputArtifacts) != 1 || loaded.OutputArtifacts[0].SHA256 != artifact.SHA256 || len(loaded.OutputArtifacts[0].Data) != 0 {
		t.Fatalf("accepted output metadata lost after reopen: %+v, %v", loaded.OutputArtifacts, err)
	}
	gotOutput, err := store.GetOutputArtifact(ctx, sess.ID, turn.ID, artifact.ID)
	if err != nil || !bytes.Equal(gotOutput.Data, output) || gotOutput.SHA256 != artifact.SHA256 {
		t.Fatalf("accepted output content lost: %+v, %v", gotOutput, err)
	}
	beforeReplay, err := store.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.ListEvents(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	store.clock = func() time.Time { return completed.FinishedAt.Add(time.Hour) }
	replayed, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: completed.CandidateSHA256})
	if err != nil || replayed.ValidationReceipt != completed.ValidationReceipt || replayed.AssistantMessage != completed.AssistantMessage || !replayed.FinishedAt.Equal(completed.FinishedAt) {
		t.Fatalf("acceptance replay changed terminal proof: %+v, %v", replayed, err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: strings.Repeat("0", 64)}); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("wrong digest accepted after reopen: %v", err)
	}
	afterReplay, err := store.GetSession(ctx, sess.ID)
	if err != nil || !bytes.Equal(mustJSON(beforeReplay), mustJSON(afterReplay)) {
		t.Fatalf("acceptance replay changed session usage/state: %+v, %v", afterReplay, err)
	}
	afterEvents, err := store.ListEvents(ctx, sess.ID, 0, 100)
	if err != nil || len(afterEvents) != len(events) {
		t.Fatalf("acceptance replay emitted events: %d -> %d, %v", len(events), len(afterEvents), err)
	}
	assertInputs(0)
}

func TestRejectedSemanticCandidateRequeuesTheSameLogicalTurn(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	defer store.Close()
	now := time.Date(2026, 9, 5, 5, 4, 29, 0, time.UTC)
	store.clock = func() time.Time { return now }
	sess, err := store.CreateSession(ctx, "semantic-repair-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object"}`)
	digest := sha256.Sum256(schema)
	input := []byte("repair evidence")
	inputDigest := sha256.Sum256(input)
	admitted, err := store.SubmitTurn(ctx, "semantic-repair-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		Artifacts: []InputArtifact{{Name: "repair.txt", MediaType: "text/plain", SHA256: hex.EncodeToString(inputDigest[:]), Data: input}},
		OutputContract: &OutputContract{
			JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]),
			RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if len(leased.Artifacts) != 1 || !bytes.Equal(leased.Artifacts[0].Data, input) {
		t.Fatal("initial semantic lease lost input bytes")
	}
	firstStart := leased.StartedAt
	now = now.Add(26 * time.Second)
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	message := `{"reply":"healthy"}`
	messageDigest := sha256.Sum256([]byte(message))
	staged, err := store.StageTurnCandidate(ctx, StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: leased.ID, Message: message,
		SHA256: hex.EncodeToString(messageDigest[:]), Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	requeued, err := store.RejectTurnCandidate(ctx, RejectTurnCandidateRequest{
		SessionID: sess.ID, TurnID: leased.ID,
		CandidateSHA256: staged.Candidate.SHA256,
		Violations:      []string{"completion.status: contradicts current OOM evidence"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if requeued.ID != admitted.ID || requeued.State != TurnQueued || requeued.Candidate != nil ||
		requeued.ValidationAttempt != 1 || !strings.Contains(requeued.ValidationError, "contradicts current OOM evidence") {
		t.Fatalf("requeued semantic turn = %+v", requeued)
	}
	// A live greeting's 26 seconds of first-attempt execution were mislabeled
	// as queue wait when semantic repair erased and replaced its first start.
	if !requeued.StartedAt.Equal(firstStart) {
		t.Fatalf("semantic repair lost first start: got %v want %v", requeued.StartedAt, firstStart)
	}
	leasedAgain, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || leasedAgain.ID != admitted.ID || leasedAgain.ValidationAttempt != 1 {
		t.Fatalf("re-leased semantic turn = %+v, ok=%v, err=%v", leasedAgain, ok, err)
	}
	if leasedAgain.RejectedCandidate != message || leasedAgain.Candidate != nil {
		t.Fatal("rejected answer is unavailable for private repair or still exposed as a candidate")
	}
	if len(leasedAgain.Artifacts) != 1 || !bytes.Equal(leasedAgain.Artifacts[0].Data, input) {
		t.Fatal("repair lease lost input bytes")
	}
	if !leasedAgain.StartedAt.Equal(firstStart) {
		t.Fatalf("repair execution became queue wait: got %v want %v", leasedAgain.StartedAt, firstStart)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, root)
	defer reopened.Close()
	persisted, err := reopened.GetTurn(ctx, sess.ID, leased.ID)
	if err != nil || !persisted.StartedAt.Equal(firstStart) {
		t.Fatalf("persisted first start = %v, err=%v", persisted.StartedAt, err)
	}
	var kept []byte
	if err := reopened.db.QueryRowContext(ctx, `SELECT data FROM turn_artifacts WHERE turn_id = ?`, leased.ID).Scan(&kept); err != nil || !bytes.Equal(kept, input) {
		t.Fatalf("reopened repair input custody changed: %q, %v", kept, err)
	}
}

func TestThirdRejectedSemanticCandidateFailsWithoutPublishingItsMessage(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "semantic-exhaustion-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		Target: "codex:model", MaxTurns: 1, MaxQueuedTurns: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object"}`)
	digest := sha256.Sum256(schema)
	_, err = store.SubmitTurn(ctx, "semantic-exhaustion-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: &OutputContract{
			JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]),
			RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var successors []Turn
	for index := range 2 {
		body := []byte(fmt.Sprintf("queued input %d", index))
		digest := sha256.Sum256(body)
		queued, err := store.SubmitTurn(ctx, fmt.Sprintf("semantic-successor-%d", index), SubmitTurnRequest{
			SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "successor",
			Artifacts: []InputArtifact{{Name: "input.txt", MediaType: "text/plain", SHA256: hex.EncodeToString(digest[:]), Data: body}},
		})
		if err != nil {
			t.Fatal(err)
		}
		successors = append(successors, queued)
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	message := `{"reply":"still unsafe"}`
	messageDigest := sha256.Sum256([]byte(message))
	staged, err := store.StageTurnCandidate(ctx, StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: message,
		SHA256: hex.EncodeToString(messageDigest[:]), Attempt: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	failed, err := store.RejectTurnCandidate(ctx, RejectTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: staged.Candidate.SHA256,
		Violations: []string{"unsupported healthy completion"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != TurnFailed || failed.ErrorCode != CodeOutputContractFailed ||
		failed.AssistantMessage != "" || failed.Candidate != nil {
		t.Fatalf("exhausted semantic turn = %+v", failed)
	}
	// A retry after a lost response must find the rejection applied, not refuse a turn that no
	// longer awaits validation.
	replayed, err := store.RejectTurnCandidate(ctx, RejectTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: staged.Candidate.SHA256,
		Violations: []string{"unsupported healthy completion"},
	})
	if err != nil || replayed.State != TurnFailed || replayed.ErrorCode != CodeOutputContractFailed {
		t.Fatalf("final rejection replay = %+v, %v", replayed, err)
	}
	for _, successor := range successors {
		got, err := store.GetTurn(ctx, sess.ID, successor.ID)
		if err != nil || got.State != TurnBudgetExhausted || got.ErrorCode != CodeBudgetExhausted || !got.StartedAt.IsZero() {
			t.Fatalf("queued budget result = %+v, err=%v", got, err)
		}
		var retained int
		if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM turn_artifacts WHERE turn_id = ?", successor.ID).Scan(&retained); err != nil || retained != 0 {
			t.Fatalf("queued input artifacts retained = %d, err=%v", retained, err)
		}
	}
	current := mustGetSession(t, store, ctx, sess.ID)
	if current.State != SessionExhausted || current.Activity != ActivityParked || current.ActiveTurnID != "" ||
		current.TurnsUsed != 1 || current.QueuedTurnCount != 0 || current.QueuedPromptBytes != 0 || current.Revision != sess.Revision+1 {
		t.Fatalf("rejected budget session = %+v", current)
	}
	events, err := store.ListEvents(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[EventType]int)
	for _, event := range events {
		counts[event.Type]++
	}
	if counts[EventBudgetExhausted] != 1 || counts[EventSessionStateChanged] != 1 || counts[EventTurnFailed] != 3 || counts[EventAssistantMessage] != 0 {
		t.Fatalf("terminal rejection events = %v", counts)
	}
	if got, leased, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || leased {
		t.Fatalf("leased beyond terminal rejection budget: %+v, leased=%v, err=%v", got, leased, err)
	}
}

func TestAResponderTurnKeepsFourCustomerArtifactsAndItsContract(t *testing.T) {
	// Responder already accepts four customer files. Its result schema is a
	// required fifth input, so the transport must keep all five and still
	// reject an unbounded sixth.
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "five-artifact-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	artifacts := make([]InputArtifact, 0, 6)
	for index := 0; index < 6; index++ {
		data := []byte(fmt.Sprintf("artifact-%d", index))
		digest := sha256.Sum256(data)
		artifacts = append(artifacts, InputArtifact{
			Name: fmt.Sprintf("artifact-%d.txt", index), MediaType: "text/plain",
			SHA256: hex.EncodeToString(digest[:]), Data: data,
		})
	}
	if _, err := store.SubmitTurn(ctx, "five-artifacts", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "inspect",
		Artifacts: artifacts[:5],
	}); err != nil {
		t.Fatalf("five bounded input artifacts were rejected: %v", err)
	}
	if _, err := store.SubmitTurn(ctx, "six-artifacts", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "inspect",
		Artifacts: artifacts,
	}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("six input artifacts error = %v", err)
	}
}

func TestCompletedTurnOutputArtifactExposesMetadataAndExactBytes(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "output-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "output-turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "draw"})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || leased.ID != turn.ID {
		t.Fatalf("lease = %+v ok=%v err=%v", leased, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	data := []byte("\x89PNG\r\n\x1a\nvisual")
	digest := sha256.Sum256(data)
	artifact := OutputArtifact{
		ID: "artifact_123", Name: "load.png", MediaType: "image/png",
		SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(data)), Data: data,
	}
	completed, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID, Message: "done", Artifacts: []OutputArtifact{artifact}})
	if err != nil {
		t.Fatal(err)
	}
	if len(completed.OutputArtifacts) != 1 || len(completed.OutputArtifacts[0].Data) != 0 {
		t.Fatalf("completion exposed artifact data: %+v", completed.OutputArtifacts)
	}
	loaded, err := store.GetTurn(ctx, sess.ID, turn.ID)
	if err != nil || len(loaded.OutputArtifacts) != 1 || len(loaded.OutputArtifacts[0].Data) != 0 {
		t.Fatalf("loaded metadata = %+v err=%v", loaded.OutputArtifacts, err)
	}
	got, err := store.GetOutputArtifact(ctx, sess.ID, turn.ID, artifact.ID)
	if err != nil || string(got.Data) != string(data) || got.SHA256 != artifact.SHA256 {
		t.Fatalf("artifact = %+v err=%v", got, err)
	}
	// An unknown artifact on a real turn names the artifact; it read "turn not found". The code
	// stays turn_not_found (404), as a missing checkpoint bundle keeps operation_not_found.
	var missing *Error
	if _, err := store.GetOutputArtifact(ctx, sess.ID, turn.ID, "nope"); !errors.As(err, &missing) ||
		missing.Code != CodeTurnNotFound || missing.Detail != "output artifact not found" {
		t.Fatalf("unknown artifact on an existing turn = %v", err)
	}
	if _, err := store.GetOutputArtifact(ctx, sess.ID, "turn-missing", artifact.ID); !errors.As(err, &missing) ||
		missing.Code != CodeTurnNotFound || missing.Detail != "" {
		t.Fatalf("artifact on a missing turn = %v", err)
	}
}

func TestTurnArtifactValidationAndIdempotencyBinding(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "artifact-validation", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("hello")
	digest := sha256.Sum256(data)
	valid := InputArtifact{
		Name: "notes.txt", MediaType: "text/plain",
		SHA256: hex.EncodeToString(digest[:]), Data: data,
	}
	req := SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "inspect",
		Artifacts: []InputArtifact{valid},
	}
	first, err := store.SubmitTurn(ctx, "artifact-idempotency", req)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := store.SubmitTurn(ctx, "artifact-idempotency", req)
	if err != nil || replayed.ID != first.ID {
		t.Fatalf("artifact replay = %+v, err=%v", replayed, err)
	}
	changed := req
	changed.Artifacts = append([]InputArtifact(nil), req.Artifacts...)
	changed.Artifacts[0].Data = []byte("other")
	if _, err := store.SubmitTurn(ctx, "artifact-idempotency", changed); CodeOf(err) != CodeIdempotencyConflict {
		t.Fatalf("changed artifact replay error = %v", err)
	}
	bad := req
	bad.Artifacts = []InputArtifact{{
		Name: "../escape.png", MediaType: "image/png",
		SHA256: valid.SHA256, Data: data,
	}}
	if _, err := store.SubmitTurn(ctx, "bad-artifact", bad); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("invalid artifact error = %v", err)
	}
}

// The escalation floor is read by the runner when the turn is LEASED, which can
// be after a controller restart, so it has to come back off disk with the turn
// rather than living in the admitting process. A floor that survives only in
// memory would silently re-deliver a corrected turn on the rung the caller
// escalated past.
func TestAnEscalationFloorSurvivesTheStoreItWasAdmittedThrough(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "floor-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "floor-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "re-deliver higher", MinTargetIndex: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if turn.MinTargetIndex != 2 {
		t.Fatalf("admitted turn floor = %d, want 2", turn.MinTargetIndex)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTestStore(t, root)
	defer store.Close()
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if leased.MinTargetIndex != 2 {
		t.Fatalf("leased turn floor = %d, want the admitted 2", leased.MinTargetIndex)
	}
	if leased.ID != turn.ID {
		t.Fatalf("leased turn = %q, want %q", leased.ID, turn.ID)
	}
}

// Responder cannot recover a floor-one turn from a spent Claude quota by
// submitting an ordinary floor-zero turn: a floor is not a seat assignment,
// and the session remains durably parked on Claude. The explicit rewind must
// survive the asynchronous store boundary so the runner can move that one
// retry back to healthy Codex after a controller restart.
func TestATargetRewindSurvivesTheStoreItWasAdmittedThrough(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "rewind-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "claude:model"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "rewind-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "use the healthy fallback",
		RewindTarget: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !turn.RewindTarget {
		t.Fatal("admitted turn forgot its target rewind")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTestStore(t, root)
	defer store.Close()
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if !leased.RewindTarget {
		t.Fatal("leased turn forgot the persisted target rewind")
	}
}

func TestATargetRewindCannotAlsoDemandAHigherFloor(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "contradictory-target", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "claude:model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SubmitTurn(ctx, "contradictory-target-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "go down and up",
		MinTargetIndex: 1, RewindTarget: true,
	})
	if CodeOf(err) != CodeInvalidRequest || !strings.Contains(err.Error(), "rewind_target") {
		t.Fatalf("contradictory target error = %v, want invalid_request naming rewind_target", err)
	}
}

// A negative rung is not a rung. The store owns the shape of the index because
// it is the layer that writes it; the ladder's size is the service's question.
func TestANegativeEscalationFloorIsRefused(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "negative-floor", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SubmitTurn(ctx, "negative-floor-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "escalate", MinTargetIndex: -1,
	})
	if CodeOf(err) != CodeInvalidRequest || !strings.Contains(err.Error(), "min_target_index") {
		t.Fatalf("negative floor error = %v, want an invalid_request naming the field", err)
	}
}

// Responder holds idempotency keys across a Coop upgrade: a turn admitted before
// the floor existed, retried after it, must still REPLAY rather than conflict.
// CanonicalRequestHash marshals the request struct, so a new field without
// omitempty would have changed every hash in flight and turned each of those
// retries into a duplicate turn.
func TestATurnWithoutAFloorHashesAsThePreFloorRequestDid(t *testing.T) {
	preFloor := struct {
		SessionID        string
		ExpectedRevision int64
		Prompt           string
		Artifacts        []InputArtifact
	}{SessionID: "sess-1", ExpectedRevision: 3, Prompt: "investigate"}
	want, err := CanonicalRequestHash(preFloor)
	if err != nil {
		t.Fatal(err)
	}
	got, err := CanonicalRequestHash(SubmitTurnRequest{
		SessionID: "sess-1", ExpectedRevision: 3, Prompt: "investigate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("unfloored request hash = %s, want the pre-floor %s", got, want)
	}
	floored, err := CanonicalRequestHash(SubmitTurnRequest{
		SessionID: "sess-1", ExpectedRevision: 3, Prompt: "investigate", MinTargetIndex: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if floored == want {
		t.Fatal("a floored request hashes as an unfloored one; the same key would replay the wrong rung")
	}
	rewound, err := CanonicalRequestHash(SubmitTurnRequest{
		SessionID: "sess-1", ExpectedRevision: 3, Prompt: "investigate", RewindTarget: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rewound == want {
		t.Fatal("a rewound request hashes as an ordinary one; the same key would replay the wrong rung")
	}
}

func TestMarkOperationRunningIsBoundedIdempotentAndRaceSafe(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	op, replay, err := store.ReserveOperation(ctx, "create", "intent-key", map[string]string{"task": "one"})
	if err != nil || replay {
		t.Fatalf("reserve intent operation = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent := []byte(`{"base":"abc","fork":"fork-1"}`)
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- store.MarkOperationRunning(ctx, op.ID, intent)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("identical concurrent intent = %v", err)
		}
	}
	got, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || got.State != OperationRunning || string(got.Result) != string(intent) {
		t.Fatalf("running intent = %+v, err=%v", got, err)
	}
	if err := store.MarkOperationRunning(ctx, op.ID, []byte(`{"base":"different"}`)); CodeOf(err) != CodeOperationIntentConflict {
		t.Fatalf("different intent error = %v", err)
	}
	if err := store.CompleteOperation(ctx, op.ID, "session", "s1", []byte("result")); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOperationRunning(ctx, op.ID, intent); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("terminal intent error = %v", err)
	}
	if err := store.MarkOperationRunning(ctx, "missing", intent); CodeOf(err) != CodeOperationNotFound {
		t.Fatalf("unknown intent error = %v", err)
	}
}

func TestListIncompleteOperations(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	first, _, err := store.ReserveOperation(ctx, "CreateRemoteSession", "replace-first", map[string]string{"task": "one"})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := store.ReserveOperation(ctx, "RunReview", "replace-second", map[string]string{"task": "two"})
	if err != nil {
		t.Fatal(err)
	}
	firstIntent := []byte(`{"phase":"admitted"}`)
	secondIntent := []byte(`{"phase":"reviewing"}`)
	if err := store.MarkOperationRunning(ctx, first.ID, firstIntent); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOperationRunning(ctx, second.ID, secondIntent); err != nil {
		t.Fatal(err)
	}
	reserved, _, err := store.ReserveOperation(ctx, "CreateRemoteSession", "reserved-operation", map[string]string{"task": "not started"})
	if err != nil {
		t.Fatal(err)
	}
	running, err := store.ListIncompleteOperations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 3 {
		t.Fatalf("incomplete operations = %+v", running)
	}
	byID := make(map[string]Operation, len(running))
	for _, operation := range running {
		byID[operation.ID] = operation
	}
	if string(byID[first.ID].Result) != string(firstIntent) ||
		string(byID[second.ID].Result) != string(secondIntent) ||
		byID[reserved.ID].State != OperationReserved {
		t.Fatalf("incomplete operation intents = %+v", byID)
	}
	if err := store.CompleteOperation(ctx, first.ID, "session", "s1", []byte(`{"id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	running, err = store.ListIncompleteOperations(ctx)
	if err != nil || len(running) != 2 {
		t.Fatalf("incomplete operations after completion = %+v, err=%v", running, err)
	}
}

// A stopped host may have persisted a SubmitTurn intent before it sent any
// bytes. Cleanup must not create the privileged turn merely to discover that
// there was nothing to cancel. Claiming the exact operation identity as fenced
// makes the later stale submit replay a terminal fact instead.
func TestFenceOperationBeforeSubmitPreventsTheTurnFromStarting(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "fence-submit-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		ID: "session-fence-submit", Target: "codex:model", Repository: "/repo", Workspace: "/work",
		ForkName: "fork-fence-submit", BaseCommit: strings.Repeat("b", 40),
		MaxTurns: 3, MaxQueuedTurns: 3, MaxQueuedBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "do not start"}
	op, err := store.FenceOperation(ctx, "SubmitTurn", "fenced-submit", req)
	if err != nil {
		t.Fatal(err)
	}
	if op.State != OperationFailed || op.Method != "SubmitTurn" || op.ErrorCode != CodeOperationFenced {
		t.Fatalf("fenced operation = %+v", op)
	}
	if _, err := store.SubmitTurn(ctx, "fenced-submit", req); CodeOf(err) != CodeOperationFenced {
		t.Fatalf("submit after fence error = %v, want %s", err, CodeOperationFenced)
	}
	turns, err := store.ListTurns(ctx, sess.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("turns after fenced submit = %+v", turns)
	}
}

// If admission wins the operation-key race, Stop must receive the exact
// resource rather than overwriting history with an absence claim.
func TestFenceOperationAfterSubmitReturnsTheWinningResource(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "fence-race-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		ID: "session-fence-race", Target: "codex:model", Repository: "/repo", Workspace: "/work",
		ForkName: "fork-fence-race", BaseCommit: strings.Repeat("b", 40),
		MaxTurns: 3, MaxQueuedTurns: 3, MaxQueuedBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "already admitted"}
	turn, err := store.SubmitTurn(ctx, "winning-submit", req)
	if err != nil {
		t.Fatal(err)
	}
	op, err := store.FenceOperation(ctx, "SubmitTurn", "winning-submit", req)
	if err != nil {
		t.Fatal(err)
	}
	if op.State != OperationSucceeded || op.ResourceType != "turn" || op.ResourceID != turn.ID {
		t.Fatalf("winning operation = %+v, turn = %+v", op, turn)
	}
}

// Async creation commits a reserved operation before doing slow workspace
// work. The fence must still terminalize that pre-execution reservation, while
// refusing to confuse a changed request with the target that was stopped.
func TestFenceOperationStopsAnExactReservedCreateOnly(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	req := map[string]string{"policy": "responder", "task": "do not create"}
	reserved, replay, err := store.ReserveOperation(ctx, "CreateRemoteSession", "fenced-create", req)
	if err != nil || replay {
		t.Fatalf("reserve create = %+v, replay=%v, err=%v", reserved, replay, err)
	}
	fenced, err := store.FenceOperation(ctx, "CreateRemoteSession", "fenced-create", req)
	if err != nil {
		t.Fatal(err)
	}
	if fenced.ID != reserved.ID || fenced.State != OperationFailed || fenced.ErrorCode != CodeOperationFenced {
		t.Fatalf("fenced reserved create = %+v", fenced)
	}
	if _, err := store.FenceOperation(ctx, "CreateRemoteSession", "fenced-create", map[string]string{
		"policy": "responder", "task": "different",
	}); CodeOf(err) != CodeIdempotencyConflict {
		t.Fatalf("changed fence error = %v, want %s", err, CodeIdempotencyConflict)
	}
}

func TestReconcileOperationRejectsAStaleSnapshotWithTheSameClock(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	op, _, err := store.ReserveOperation(ctx, "CreateRemoteSession", "reconcile-cas", map[string]string{"task": "one"})
	if err != nil {
		t.Fatal(err)
	}
	admitted := []byte(`{"phase":"admitted"}`)
	if err := store.MarkOperationRunning(ctx, op.ID, admitted); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.GetOperationByID(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	pinned := []byte(`{"phase":"pinned","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	if _, err := store.db.ExecContext(ctx, "UPDATE operations SET result = ? WHERE id = ?", pinned, op.ID); err != nil {
		t.Fatal(err)
	}
	changed, err := store.ReconcileOperation(ctx, snapshot, OperationUncertain, CodeOperationUncertain, "stale watchdog")
	if err != nil || changed {
		t.Fatalf("stale reconcile = changed %t, %v", changed, err)
	}
	current, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || current.State != OperationRunning || string(current.Result) != string(pinned) {
		t.Fatalf("current operation = %+v, %v", current, err)
	}
	if err := store.CompleteOperation(ctx, op.ID, "session", "ses_1", []byte(`{"id":"ses_1"}`)); err != nil {
		t.Fatal(err)
	}
	changed, err = store.ReconcileOperation(ctx, current, OperationUncertain, CodeOperationUncertain, "late watchdog")
	if err != nil || changed {
		t.Fatalf("completed reconcile = changed %t, %v", changed, err)
	}
}

func TestPublicationRetryCannotOverwriteACompletedReceipt(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	op, _, err := store.ReserveOperation(ctx, "PublishReview", "retry-diagnostic", map[string]string{"task": "one"})
	if err != nil {
		t.Fatal(err)
	}
	intent := []byte(`{"candidate":"retained"}`)
	if err := store.MarkOperationRunning(ctx, op.ID, intent); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.GetOperationByID(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPublicationRetry(ctx, snapshot, "publication_grant_failed", "Publication stage: grant. HTTP status: 503."); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || current.State != OperationRunning || string(current.Result) != string(intent) || current.ErrorCode != "publication_grant_failed" {
		t.Fatalf("retry lost intent: %+v %v", current, err)
	}
	if err := store.CompleteOperation(ctx, op.ID, "publication", "session", []byte(`{"receipt":"published"}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPublicationRetry(ctx, current, "publication_grant_failed", "late retry"); err != nil {
		t.Fatal(err)
	}
	completed, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || completed.State != OperationSucceeded || completed.ErrorCode != "" || completed.ErrorDetail != "" || string(completed.Result) != `{"receipt":"published"}` {
		t.Fatalf("late diagnostic overwrote receipt: %+v %v", completed, err)
	}
}

func TestMarkOperationUncertainPreservesRunningIntent(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	op, replay, err := store.ReserveOperation(ctx, "RunReview", "uncertain-key", map[string]string{"session": "s1"})
	if err != nil || replay {
		t.Fatalf("reserve review operation = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent := []byte(`{"session_id":"s1","parent_head":"abc"}`)
	if err := store.MarkOperationRunning(ctx, op.ID, intent); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOperationUncertain(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || got.State != OperationUncertain || string(got.Result) != string(intent) || got.ErrorCode != CodeOperationUncertain {
		t.Fatalf("uncertain operation = %+v, err=%v", got, err)
	}
	if err := store.MarkOperationUncertain(ctx, op.ID); err != nil {
		t.Fatalf("idempotent uncertain transition = %v", err)
	}
	if err := store.CompleteOperation(ctx, op.ID, "review", "s1", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOperationUncertain(ctx, op.ID); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("terminal uncertain transition = %v", err)
	}
}

func TestFailOperationPreservesRunningIntentAndResourceIdentity(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	req := CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", TurnTimeout: time.Hour, MaxPatchBytes: DefaultMaxPatchBytes}
	op, replay, err := store.ReserveOperation(ctx, "CreateSession", "failure-preserve", req)
	if err != nil || replay {
		t.Fatalf("reserve operation = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent := []byte(`{"session_id":"session-intent","fork_name":"fork-intent"}`)
	if err := store.MarkOperationRunning(ctx, op.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE operations SET resource_type = ?, resource_id = ? WHERE id = ?`, "fork", "fork-intent", op.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailOperation(ctx, op.ID, CodeInternal, "workspace creation failed"); err != nil {
		t.Fatal(err)
	}
	failed, err := store.GetOperationByID(ctx, op.ID)
	if err != nil || failed.State != OperationFailed || string(failed.Result) != string(intent) || failed.ResourceType != "fork" || failed.ResourceID != "fork-intent" {
		t.Fatalf("failed operation lost intent = %+v, err=%v", failed, err)
	}
	if _, err := store.CreateSession(ctx, "failure-preserve", req); CodeOf(err) != CodeInternal {
		t.Fatalf("replayed failure = %v", err)
	}
}

func TestSessionPersistsJobAndExecutionFieldsAndRejectsMalformedReplay(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	sess, err := store.CreateSession(ctx, "job-fields", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		Target: "target", OmitEnv: true, OmitMCP: true,
		RepositoryReadOnly: true,
		TurnTimeout:        3 * time.Minute, MaxPatchBytes: 1234,
		ControllerTools: &ControllerTools{
			Endpoint: "https://responder.example/v1/state-tools/mcp",
			Token:    strings.Repeat("t", 48),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.JobDigest != testJobDigest || sess.JobRef != "job:test" || sess.ProjectEnv || sess.ProjectMCP ||
		!sess.RepositoryReadOnly ||
		sess.TurnTimeout != 3*time.Minute || sess.MaxPatchBytes != 1234 ||
		sess.ControllerTools == nil || sess.ControllerTools.Token != strings.Repeat("t", 48) {
		t.Fatalf("created job fields = %+v", sess)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()
	reopened, err := store.GetSession(ctx, sess.ID)
	if err != nil || reopened.JobDigest != sess.JobDigest || reopened.JobRef != sess.JobRef || reopened.ProjectEnv || reopened.ProjectMCP ||
		!reopened.RepositoryReadOnly ||
		reopened.TurnTimeout != sess.TurnTimeout || reopened.MaxPatchBytes != sess.MaxPatchBytes ||
		reopened.ControllerTools == nil || reopened.ControllerTools.Endpoint != sess.ControllerTools.Endpoint ||
		reopened.ControllerTools.Token != sess.ControllerTools.Token {
		t.Fatalf("reopened job fields = %+v, err=%v", reopened, err)
	}

	badSessionReq := CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"}
	badSessionOp, _, err := store.ReserveOperation(ctx, "CreateSession", "malformed-session-result", badSessionReq)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOperation(ctx, badSessionOp.ID, "session", "bad", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSession(ctx, "malformed-session-result", badSessionReq); err == nil {
		t.Fatal("empty session replay unexpectedly succeeded")
	}
	turnReq := SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "prompt"}
	badTurnOp, _, err := store.ReserveOperation(ctx, "SubmitTurn", "malformed-turn-result", turnReq)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOperation(ctx, badTurnOp.ID, "turn", "bad", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubmitTurn(ctx, "malformed-turn-result", turnReq); err == nil {
		t.Fatal("empty turn replay unexpectedly succeeded")
	}
}

func TestControllerToolsAcceptsOtherProductsWithoutWeakeningURLSafety(t *testing.T) {
	for _, endpoint := range []string{"https://other-product.example/mcp", "https://controller.example/tenant/tools", "https://controller.example:443/"} {
		if err := ValidateControllerTools(&ControllerTools{Endpoint: endpoint, Token: strings.Repeat("t", 48)}); err != nil {
			t.Fatalf("generic endpoint %q refused: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{"http://controller.example/mcp", "https://user:password@controller.example/mcp", "https://controller.example/mcp?token=secret", "https://controller.example/mcp#fragment", "https:opaque"} {
		if err := ValidateControllerTools(&ControllerTools{Endpoint: endpoint, Token: strings.Repeat("t", 48)}); err == nil {
			t.Fatalf("unsafe endpoint %q accepted", endpoint)
		}
	}
}

func TestEachTurnPersistsItsOwnPrivateControllerTools(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)

	sess, err := store.CreateSession(ctx, "turn-bindings", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	firstBinding := &ControllerTools{
		Endpoint: "https://responder.example/v1/state-tools/mcp",
		Token:    strings.Repeat("a", 48),
	}
	secondBinding := &ControllerTools{
		Endpoint: "https://responder.example/v1/state-tools/mcp",
		Token:    strings.Repeat("b", 48),
	}
	first, err := store.SubmitTurn(ctx, "turn-binding-1", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first",
		ControllerTools: firstBinding,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.SubmitTurn(ctx, "turn-binding-2", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "second",
		ControllerTools: secondBinding,
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.ControllerTools == nil || first.ControllerTools.Token != firstBinding.Token ||
		second.ControllerTools == nil || second.ControllerTools.Token != secondBinding.Token {
		t.Fatalf("submitted turn bindings = first:%+v second:%+v", first.ControllerTools, second.ControllerTools)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()

	first, err = store.GetTurn(ctx, sess.ID, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err = store.GetTurn(ctx, sess.ID, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.ControllerTools == nil || first.ControllerTools.Token != firstBinding.Token ||
		second.ControllerTools == nil || second.ControllerTools.Token != secondBinding.Token {
		t.Fatalf("reopened turn bindings = first:%+v second:%+v", first.ControllerTools, second.ControllerTools)
	}
	for _, turn := range []Turn{first, second} {
		public, err := json.Marshal(turn)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(public, []byte(turn.ControllerTools.Token)) || bytes.Contains(public, []byte("controller_tools")) {
			t.Fatalf("private turn binding leaked through durable JSON: %s", public)
		}
	}
}

func TestDiscardedSessionIsTerminal(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	sess, err := store.CreateSession(ctx, "create-terminal", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := store.CloseSession(ctx, "close-terminal", CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	discarded, err := store.MarkSessionDiscarded(ctx, closed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExtendBudget(ctx, "extend-discarded", ExtendBudgetRequest{
		SessionID: discarded.ID, ExpectedRevision: discarded.Revision, AdditionalTurns: 1,
	}); CodeOf(err) != CodeInvalidSessionState {
		t.Fatalf("extend discarded session = %v", err)
	}
	if _, err := store.CloseSession(ctx, "close-discarded", CloseSessionRequest{
		SessionID: discarded.ID, ExpectedRevision: discarded.Revision,
	}); CodeOf(err) != CodeInvalidSessionState {
		t.Fatalf("close discarded session = %v", err)
	}
	if _, ok, err := store.LeaseNextTurn(ctx, discarded.ID); err != nil || ok {
		t.Fatalf("lease discarded session = ok=%v err=%v", ok, err)
	}
	got, err := store.GetSession(ctx, discarded.ID)
	if err != nil || got.State != SessionDiscarded || got.Revision != discarded.Revision {
		t.Fatalf("discard tombstone changed = %+v, err=%v", got, err)
	}
}

func TestOperationKeyConflictsAndTerminalErrorsSurviveRestart(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	op, replay, err := store.ReserveOperation(ctx, "TestMethod", "same-key", map[string]any{"a": 1, "b": "x"})
	if err != nil || replay {
		t.Fatalf("reserve operation = %+v, replay=%v, err=%v", op, replay, err)
	}
	if err := store.CompleteOperation(ctx, op.ID, "thing", "thing-1", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReserveOperation(ctx, "OtherMethod", "same-key", map[string]any{"a": 1, "b": "x"}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("method conflict = %v", err)
	}
	if _, _, err := store.ReserveOperation(ctx, "TestMethod", "same-key", map[string]any{"a": 2, "b": "x"}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("hash conflict = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()
	replayed, replay, err := store.ReserveOperation(ctx, "TestMethod", "same-key", map[string]any{"b": "x", "a": 1})
	if err != nil || !replay || replayed.State != OperationSucceeded || string(replayed.Result) != `{"ok":true}` {
		t.Fatalf("replayed operation = %+v, replay=%v, err=%v", replayed, replay, err)
	}

	if _, err := store.CreateSession(ctx, "bad-create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest}); err == nil {
		t.Fatal("invalid create unexpectedly succeeded")
	}
	if _, err := store.CreateSession(ctx, "bad-create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("invalid create replay = %v", err)
	}
	failed, err := store.GetOperation(ctx, "bad-create")
	if err != nil || failed.State != OperationFailed || failed.ErrorCode != CodeInvalidRequest {
		t.Fatalf("failed operation = %+v, %v", failed, err)
	}
}

func TestConcurrentAdmissionsGetFIFOOrdinalsAndOneRunningTurn(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", MaxQueuedTurns: 4, MaxQueuedBytes: 100})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	turns := make(chan Turn, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			turn, err := store.SubmitTurn(ctx, fmt.Sprintf("turn-%d", i), SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: fmt.Sprintf("prompt-%d", i)})
			if err != nil {
				errs <- err
				return
			}
			turns <- turn
		}(i)
	}
	wg.Wait()
	close(turns)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var admitted []Turn
	for turn := range turns {
		admitted = append(admitted, turn)
	}
	sort.Slice(admitted, func(i, j int) bool { return admitted[i].Ordinal < admitted[j].Ordinal })
	if len(admitted) != 2 || admitted[0].Ordinal != 1 || admitted[1].Ordinal != 2 {
		t.Fatalf("FIFO ordinals = %+v", admitted)
	}

	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("first lease = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || ok {
		t.Fatalf("second lease while active = ok=%v, err=%v", ok, err)
	}
	if leased.Ordinal != 1 {
		t.Fatalf("leased ordinal = %d", leased.Ordinal)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: leased.ID, Message: "done"}); err != nil {
		t.Fatal(err)
	}
	next, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || next.Ordinal != 2 {
		t.Fatalf("second FIFO lease = %+v, ok=%v, err=%v", next, ok, err)
	}
}

func TestQueueBoundsQueuedCancellationAndBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", MaxTurns: 1, MaxQueuedTurns: 3, MaxQueuedBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.SubmitTurn(ctx, "first", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 1, Prompt: "12345"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubmitTurn(ctx, "too-large", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 1, Prompt: "x"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("queue bytes error = %v", err)
	}
	if _, err := store.CancelTurn(ctx, "cancel", CancelTurnRequest{SessionID: sess.ID, TurnID: first.ID, ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	second, err := store.SubmitTurn(ctx, "second", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 2, Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	third, err := store.SubmitTurn(ctx, "third", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 2, Prompt: "y"})
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := store.SubmitTurn(ctx, "fourth", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 2, Prompt: "z"})
	if err != nil {
		t.Fatal(err)
	}
	if leased, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || !ok || leased.ID != second.ID {
		t.Fatalf("lease the budget's last turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: second.ID, Message: "answer"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{third.ID, fourth.ID} {
		turn, err := store.GetTurn(ctx, sess.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if turn.State != TurnBudgetExhausted || turn.ErrorCode != CodeBudgetExhausted {
			t.Fatalf("budget turn = %+v", turn)
		}
	}
	got, err := store.GetSession(ctx, sess.ID)
	if err != nil || got.State != SessionExhausted || got.QueuedTurnCount != 0 || got.QueuedPromptBytes != 0 {
		t.Fatalf("exhausted session = %+v, err=%v", got, err)
	}
}

func TestEventOrderingAndCursorReplay(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 1, Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || leased.ID == "" {
		t.Fatalf("lease event turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID, Message: "answer"}); err != nil {
		t.Fatal(err)
	}
	events, err := store.ListEvents(ctx, sess.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	want := []EventType{EventSessionCreated, EventTurnQueued, EventTurnStarted, EventAssistantMessage, EventTurnCompleted}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for i, event := range events {
		if event.Sequence != int64(i+1) || event.Type != want[i] {
			t.Fatalf("event %d = %+v, want sequence/type %d/%s", i, event, i+1, want[i])
		}
	}
	partial, err := store.ListEvents(ctx, sess.ID, 2, 2)
	if err != nil || len(partial) != 2 || partial[0].Sequence != 3 || partial[1].Sequence != 4 {
		t.Fatalf("cursor replay = %+v, err=%v", partial, err)
	}
}

func TestSessionBindingPersistenceAndFixedIDValidation(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "state")
	store := openTestStore(t, root)
	pullBinding := testSourceBinding(SourcePullRequest)
	sess, err := store.CreateSession(ctx, "create-fixed", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		ID: "session-fixed", Target: "target", Repository: "/repo",
		Workspace: "/workspace", ForkName: "fork-fixed", BaseCommit: "0123456789abcdef",
		Source: &pullBinding,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.ID != "session-fixed" || sess.JobRef != "job:test" || sess.Repository != "/repo" || sess.Workspace != "/workspace" || sess.ForkName != "fork-fixed" || sess.BaseCommit != "0123456789abcdef" {
		t.Fatalf("created session binding = %+v", sess)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, root)
	defer store.Close()
	reopened, err := store.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.JobRef != sess.JobRef || reopened.Repository != sess.Repository || reopened.Workspace != sess.Workspace || reopened.ForkName != sess.ForkName || reopened.BaseCommit != sess.BaseCommit ||
		reopened.Source == nil || reopened.Source.PullRequestNumber != 514 ||
		reopened.Source.SelectedRefValue() != "refs/pull/514/head" ||
		reopened.Source.SelectedCommit != pullBinding.SelectedCommit {
		t.Fatalf("reopened session binding = %+v", reopened)
	}
	for name, req := range map[string]CreateSessionRequest{
		"partial binding": {ID: "partial", Target: "target", Repository: "/repo"},
		"invalid id":      {ID: "bad\x00id", Target: "target"},
		"long id":         {ID: strings.Repeat("x", MaxIDBytes+1), Target: "target"},
		"source binding without session bindings": {
			ID: "bad-source-bindings", Target: "target", Source: func() *SourceBinding { b := testSourceBinding(SourceBranch); return &b }(),
		},
	} {
		req.JobDocument, req.JobDigest = testJobDocument, testJobDigest
		if _, err := store.CreateSession(ctx, "invalid-"+name, req); CodeOf(err) != CodeInvalidRequest {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	if _, err := store.CreateSession(ctx, "duplicate-fixed", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, ID: sess.ID, Target: "target"}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("duplicate fixed ID error = %v", err)
	}
}

func TestRepositoryFreshnessReceiptBindsOnlyPrimaryWorkspaceBase(t *testing.T) {
	commit := strings.Repeat("a", 40)
	valid := RepositoryFreshnessReceipt{
		Version: 2, Name: "primary", RequestedRevision: "refs/heads/main",
		ResolvedRevision: commit, WorkspaceBaseRevision: commit, FetchedAt: time.Now().UTC(),
		RemoteIdentity: "origin", StaleBaseStatus: "current", StaleBaseRevision: commit,
	}
	if err := validateRepositoryFreshness([]RepositoryFreshnessReceipt{valid}); err != nil {
		t.Fatalf("valid primary freshness receipt: %v", err)
	}

	for name, mutate := range map[string]func(*RepositoryFreshnessReceipt){
		"legacy version":           func(receipt *RepositoryFreshnessReceipt) { receipt.Version = 1 },
		"missing workspace base":   func(receipt *RepositoryFreshnessReceipt) { receipt.WorkspaceBaseRevision = "" },
		"companion workspace base": func(receipt *RepositoryFreshnessReceipt) { receipt.Name = "topology" },
	} {
		receipt := valid
		mutate(&receipt)
		if err := validateRepositoryFreshness([]RepositoryFreshnessReceipt{receipt}); CodeOf(err) != CodeInvalidRequest {
			t.Fatalf("%s error = %v, want invalid_request", name, err)
		}
	}
}

func TestLeaseSendCheckpointsAndCompletion(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || turn.State != TurnStarting || turn.SendState != SendStateNone {
		t.Fatalf("leased turn = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if got := mustGetSession(t, store, ctx, sess.ID); got.Activity != ActivityStarting {
		t.Fatalf("leased activity = %s", got.Activity)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID}); CodeOf(err) != CodeTurnNotRunnable {
		t.Fatalf("completion before send error = %v", err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); CodeOf(err) != CodeTurnNotRunnable {
		t.Fatalf("sent before intent error = %v", err)
	}
	turn, err = store.MarkTurnSendIntent(ctx, sess.ID, turn.ID)
	if err != nil || turn.SendState != SendStateIntent || turn.State != TurnStarting {
		t.Fatalf("intent checkpoint = %+v, err=%v", turn, err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID}); CodeOf(err) != CodeTurnNotRunnable {
		t.Fatalf("completion before sent error = %v", err)
	}
	turn, err = store.MarkTurnSent(ctx, sess.ID, turn.ID)
	if err != nil || turn.SendState != SendStateSent || turn.State != TurnRunning {
		t.Fatalf("sent checkpoint = %+v, err=%v", turn, err)
	}
	completed, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID, Message: "answer"})
	if err != nil || completed.State != TurnCompleted || completed.SendState != SendStateSent {
		t.Fatalf("completed turn = %+v, err=%v", completed, err)
	}
}

func TestCompletedTurnsPersistProviderCostAsCumulativeDeltas(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "cost-session", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "claude:model"})
	if err != nil {
		t.Fatal(err)
	}
	complete := func(key string, cumulative float64) Turn {
		t.Helper()
		_, err := store.SubmitTurn(ctx, key, SubmitTurnRequest{
			SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		turn, found, err := store.LeaseNextTurn(ctx, sess.ID)
		if err != nil || !found {
			t.Fatalf("lease %s = %+v, found=%t, err=%v", key, turn, found, err)
		}
		if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
			t.Fatal(err)
		}
		turn, err = store.CompleteTurn(ctx, CompleteTurnRequest{
			SessionID: sess.ID, TurnID: turn.ID, Message: "done",
			CumulativeCostUSD: cumulative, CostRecorded: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return turn
	}

	first := complete("cost-turn-1", 0.25)
	second := complete("cost-turn-2", 0.40)
	reset := complete("cost-turn-3", 0.10)
	if !first.Usage.CostRecorded || first.Usage.CostUSD != 0.25 {
		t.Fatalf("first cost = %+v, want reported 0.25", first.Usage)
	}
	if !second.Usage.CostRecorded || second.Usage.CostUSD < 0.149999 || second.Usage.CostUSD > 0.150001 {
		t.Fatalf("second cost = %+v, want reported cumulative delta 0.15", second.Usage)
	}
	if !reset.Usage.CostRecorded || reset.Usage.CostUSD != 0.10 {
		t.Fatalf("reset cost = %+v, want new-segment cost 0.10", reset.Usage)
	}
	got, err := store.GetTurn(ctx, sess.ID, second.ID)
	if err != nil || !got.Usage.CostRecorded || got.Usage.CostUSD != second.Usage.CostUSD {
		t.Fatalf("reopened second cost = %+v, err=%v", got.Usage, err)
	}
}

func TestNativeSessionBindingIsImmutableAfterFirstValidID(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.BindNativeSession(ctx, sess.ID, "native-1")
	if err != nil || bound.NativeSessionID != "native-1" || bound.Revision != sess.Revision {
		t.Fatalf("first native binding = %+v, err=%v", bound, err)
	}
	repeat, err := store.BindNativeSession(ctx, sess.ID, "native-1")
	if err != nil || repeat.NativeSessionID != "native-1" || repeat.Revision != sess.Revision {
		t.Fatalf("repeat native binding = %+v, err=%v", repeat, err)
	}
	if _, err := store.BindNativeSession(ctx, sess.ID, "native-2"); CodeOf(err) != CodeNativeSessionConflict {
		t.Fatalf("native conflict error = %v", err)
	}
	if _, err := store.BindNativeSession(ctx, sess.ID, ""); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("empty native ID error = %v", err)
	}
}

func TestReconcileInterruptedTurnsRetainsSendEvidenceAndFIFO(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	makeSession := func(prefix string) (Session, Turn, Turn) {
		t.Helper()
		sess, err := store.CreateSession(ctx, prefix+"-create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
		if err != nil {
			t.Fatal(err)
		}
		first, err := store.SubmitTurn(ctx, prefix+"-first", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first"})
		if err != nil {
			t.Fatal(err)
		}
		second, err := store.SubmitTurn(ctx, prefix+"-second", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "second"})
		if err != nil {
			t.Fatal(err)
		}
		return sess, first, second
	}
	beforeSess, before, _ := makeSession("before")
	if _, ok, err := store.LeaseNextTurn(ctx, beforeSess.ID); err != nil || !ok {
		t.Fatalf("lease before intent = %v, ok=%v", err, ok)
	}
	afterSess, after, afterQueued := makeSession("after")
	if _, ok, err := store.LeaseNextTurn(ctx, afterSess.ID); err != nil || !ok {
		t.Fatalf("lease after intent = %v, ok=%v", err, ok)
	}
	if _, err := store.MarkTurnSendIntent(ctx, afterSess.ID, after.ID); err != nil {
		t.Fatal(err)
	}
	affected, err := store.ReconcileInterruptedTurns(ctx)
	if err != nil || len(affected) != 2 {
		t.Fatalf("interrupted turns = %+v, err=%v", affected, err)
	}
	gotBefore, err := store.GetTurn(ctx, beforeSess.ID, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBefore.State != TurnQueued || gotBefore.SendState != SendStateNone || gotBefore.ErrorCode != "" || !gotBefore.StartedAt.IsZero() {
		t.Fatalf("before-intent turn = %+v", gotBefore)
	}
	gotAfter, err := store.GetTurn(ctx, afterSess.ID, after.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAfter.State != TurnInterrupted || gotAfter.SendState != SendStateIntent {
		t.Fatalf("after-intent turn = %+v", gotAfter)
	}
	for _, tc := range []struct {
		sess  Session
		queue int
	}{
		{sess: beforeSess, queue: 2},
		{sess: afterSess, queue: 1},
	} {
		got := mustGetSession(t, store, ctx, tc.sess.ID)
		if got.Activity != ActivityParked || got.ActiveTurnID != "" || got.QueuedTurnCount != tc.queue {
			t.Fatalf("reconciled session = %+v", got)
		}
	}
	nextBefore, ok, err := store.LeaseNextTurn(ctx, beforeSess.ID)
	if err != nil || !ok || nextBefore.ID != before.ID || nextBefore.Ordinal != 1 {
		t.Fatalf("before FIFO after reconcile = %+v, ok=%v, err=%v", nextBefore, ok, err)
	}
	nextAfter, ok, err := store.LeaseNextTurn(ctx, afterSess.ID)
	if err != nil || !ok || nextAfter.ID != afterQueued.ID || nextAfter.Ordinal != 2 {
		t.Fatalf("after FIFO after reconcile = %+v, ok=%v, err=%v", nextAfter, ok, err)
	}
	events, err := store.ListEvents(ctx, afterSess.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !containsEvent(events, EventTurnInterrupted) || !containsEvent(events, EventSessionParked) {
		t.Fatalf("reconciliation events = %+v", events)
	}
}

func TestReconcileInterruptedTurnsLeavesExcludedSessionUntouched(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	makeInterrupted := func(key string) (Session, Turn) {
		t.Helper()
		sess, err := store.CreateSession(ctx, key+"-create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := store.SubmitTurn(ctx, key+"-turn", SubmitTurnRequest{
			SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
		if err != nil || !ok || leased.ID != turn.ID {
			t.Fatalf("lease %s = %+v, ok=%v, err=%v", key, leased, ok, err)
		}
		return mustGetSession(t, store, ctx, sess.ID), leased
	}
	excludedSession, excludedTurn := makeInterrupted("excluded")
	recoveredSession, recoveredTurn := makeInterrupted("recovered")
	wantSession, err := json.Marshal(excludedSession)
	if err != nil {
		t.Fatal(err)
	}
	wantTurn, err := json.Marshal(excludedTurn)
	if err != nil {
		t.Fatal(err)
	}

	affected, err := store.ReconcileInterruptedTurns(ctx, excludedSession.ID)
	if err != nil || len(affected) != 1 || affected[0].ID != recoveredTurn.ID {
		t.Fatalf("reconciled turns = %+v, err=%v", affected, err)
	}
	gotSession, err := json.Marshal(mustGetSession(t, store, ctx, excludedSession.ID))
	if err != nil {
		t.Fatal(err)
	}
	gotExcludedTurn, err := store.GetTurn(ctx, excludedSession.ID, excludedTurn.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotTurn, err := json.Marshal(gotExcludedTurn)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotSession, wantSession) || !bytes.Equal(gotTurn, wantTurn) {
		t.Fatalf("excluded session changed:\nwant session=%s turn=%s\n got session=%s turn=%s",
			wantSession, wantTurn, gotSession, gotTurn)
	}
	gotRecovered, err := store.GetTurn(ctx, recoveredSession.ID, recoveredTurn.ID)
	if err != nil || gotRecovered.State != TurnQueued {
		t.Fatalf("independent recovery = %+v, err=%v", gotRecovered, err)
	}
}

func TestFailTurnExhaustsQueuedTurnsAtBudget(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", MaxTurns: 1, MaxQueuedTurns: 3})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.SubmitTurn(ctx, "first", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.SubmitTurn(ctx, "second", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "second"})
	if err != nil {
		t.Fatal(err)
	}
	third, err := store.SubmitTurn(ctx, "third", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "third"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || !ok {
		t.Fatalf("lease failure turn = %v, ok=%v", err, ok)
	}
	failed, err := store.FailTurn(ctx, FailTurnRequest{SessionID: sess.ID, TurnID: first.ID, ErrorCode: CodeInternal, ErrorDetail: "provider stopped"})
	if err != nil || failed.State != TurnFailed || failed.ErrorCode != CodeInternal {
		t.Fatalf("failed turn = %+v, err=%v", failed, err)
	}
	for _, id := range []string{second.ID, third.ID} {
		turn, err := store.GetTurn(ctx, sess.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if turn.State != TurnBudgetExhausted || turn.ErrorCode != CodeBudgetExhausted {
			t.Fatalf("queued failed turn = %+v", turn)
		}
	}
	got := mustGetSession(t, store, ctx, sess.ID)
	if got.State != SessionExhausted || got.Activity != ActivityParked || got.ActiveTurnID != "" || got.TurnsUsed != 1 || got.QueuedTurnCount != 0 {
		t.Fatalf("failed budget session = %+v", got)
	}
}

func TestListTurnsCursorIsBounded(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	for i, prompt := range []string{"one", "two", "three"} {
		if _, err := store.SubmitTurn(ctx, fmt.Sprintf("turn-%d", i), SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: prompt}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := store.ListTurns(ctx, sess.ID, 0, 2)
	if err != nil || len(first) != 2 || first[0].Ordinal != 1 || first[1].Ordinal != 2 {
		t.Fatalf("first turn page = %+v, err=%v", first, err)
	}
	second, err := store.ListTurns(ctx, sess.ID, first[len(first)-1].Ordinal, 2)
	if err != nil || len(second) != 1 || second[0].Ordinal != 3 {
		t.Fatalf("second turn page = %+v, err=%v", second, err)
	}
	if turns, err := store.ListTurns(ctx, sess.ID, 3, 2); err != nil || len(turns) != 0 {
		t.Fatalf("empty turn page = %+v, err=%v", turns, err)
	}
	if _, err := store.ListTurns(ctx, sess.ID, -1, 1); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("negative turn cursor error = %v", err)
	}
	if _, err := store.ListTurns(ctx, sess.ID, 0, 1001); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("large turn limit error = %v", err)
	}
}

func TestTurnPageKeepsArtifactOrderAndOmitsContents(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		turn, err := store.SubmitTurn(ctx, fmt.Sprintf("turn-%d", i), SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "show results"})
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			continue
		}
		for _, ordinal := range []int{2, 1} {
			id := fmt.Sprintf("file-%d-%d", i, ordinal)
			_, err := store.db.ExecContext(ctx, `INSERT INTO turn_output_artifacts(turn_id,ordinal,id,name,media_type,sha256,data)
 VALUES(?,?,?,?,?,?,?)`, turn.ID, ordinal, id, "out.txt", "text/plain", id, []byte("content"))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	turns, err := store.ListTurns(ctx, sess.ID, 1, 3)
	if err != nil || len(turns) != 3 {
		t.Fatalf("page length = %d, err = %v", len(turns), err)
	}
	if turns[1].OutputArtifacts != nil {
		t.Fatal("artifacts attached to the wrong turn")
	}
	for _, i := range []int{0, 2} {
		a := turns[i].OutputArtifacts
		if len(a) != 2 || a[0].ID != fmt.Sprintf("file-%d-1", i+1) || a[1].ID != fmt.Sprintf("file-%d-2", i+1) || a[0].Bytes != 7 || a[0].Data != nil {
			t.Fatalf("turn %d artifacts = %+v", i, a)
		}
	}
}

func TestListTurnsReleasesConnectionOnMalformedRow(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubmitTurn(ctx, "turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE turns SET usage_input_tokens = 'invalid' WHERE session_id = ?", sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListTurns(ctx, sess.ID, 0, 10); err == nil || !strings.Contains(err.Error(), "scan listed turn") {
		t.Fatalf("malformed turn error = %v", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := store.GetSession(readCtx, sess.ID); err != nil {
		t.Fatalf("malformed row retained the store's connection: %v", err)
	}
}

func TestCloseRequiresEmptyQueueAndReplaysBeforeRevision(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, ID: "close-fixed", Target: "target", Repository: "/repo", Workspace: "/workspace", ForkName: "fork", BaseCommit: "base"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	closeReq := CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
	if _, err := store.CloseSession(ctx, "close-blocked", closeReq); CodeOf(err) != CodeInvalidSessionState {
		t.Fatalf("close with queued turn error = %v", err)
	}
	if _, err := store.CancelTurn(ctx, "cancel", CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}); err != nil {
		t.Fatal(err)
	}
	closeReq.ExpectedRevision = 2
	closed, err := store.CloseSession(ctx, "close", closeReq)
	if err != nil || closed.State != SessionClosed || closed.Activity != ActivityParked || closed.Revision != 3 {
		t.Fatalf("closed session = %+v, err=%v", closed, err)
	}
	replayed, err := store.CloseSession(ctx, "close", closeReq)
	if err != nil || replayed.Revision != closed.Revision || replayed.Workspace != "/workspace" || replayed.ForkName != "fork" {
		t.Fatalf("replayed close = %+v, err=%v", replayed, err)
	}
	if _, err := store.CloseSession(ctx, "close-again", CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision}); CodeOf(err) != CodeInvalidSessionState {
		t.Fatalf("new close on closed session error = %v", err)
	}
}

func TestExtendBudgetReopensAndReplays(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(ctx, "turn", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || !ok {
		t.Fatalf("lease budget turn = %v, ok=%v", err, ok)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{SessionID: sess.ID, TurnID: turn.ID}); err != nil {
		t.Fatal(err)
	}
	got := mustGetSession(t, store, ctx, sess.ID)
	if got.State != SessionExhausted || got.Revision != 2 {
		t.Fatalf("exhausted session before extension = %+v", got)
	}
	// A submit to the spent session says the budget ran out; it used to say only that the session
	// does not accept turns, the same answer a discarded session gives.
	if _, err := store.SubmitTurn(ctx, "turn-over-budget", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: got.Revision, Prompt: "two"}); CodeOf(err) != CodeBudgetExhausted {
		t.Fatalf("submit to a spent session = %v; want budget_exhausted", err)
	}
	req := ExtendBudgetRequest{SessionID: sess.ID, ExpectedRevision: got.Revision, AdditionalTurns: 2}
	extended, err := store.ExtendBudget(ctx, "extend", req)
	if err != nil || extended.State != SessionOpen || extended.MaxTurns != 3 || extended.Revision != 3 {
		t.Fatalf("extended session = %+v, err=%v", extended, err)
	}
	replayed, err := store.ExtendBudget(ctx, "extend", req)
	if err != nil || replayed.Revision != extended.Revision || replayed.MaxTurns != extended.MaxTurns {
		t.Fatalf("replayed extension = %+v, err=%v", replayed, err)
	}
	if next, err := store.SubmitTurn(ctx, "next", SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: extended.Revision, Prompt: "after reopen"}); err != nil || next.Ordinal != 2 {
		t.Fatalf("turn after budget extension = %+v, err=%v", next, err)
	}
	if _, err := store.ExtendBudget(ctx, "bad-addition", ExtendBudgetRequest{SessionID: sess.ID, ExpectedRevision: extended.Revision, AdditionalTurns: 0}); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("zero budget extension error = %v", err)
	}
}

func TestReplayedFailureDetailDoesNotDuplicateStableCode(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	defer store.Close()
	sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target"})
	if err != nil {
		t.Fatal(err)
	}
	req := SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: 99, Prompt: "bad revision"}
	if _, err := store.SubmitTurn(ctx, "bad-revision", req); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("first revision error = %v", err)
	}
	replayed, err := store.SubmitTurn(ctx, "bad-revision", req)
	if CodeOf(err) != CodeRevisionConflict || replayed.ID != "" || strings.Count(err.Error(), string(CodeRevisionConflict)) != 1 {
		t.Fatalf("replayed revision error = %v, turn=%+v", err, replayed)
	}
}

func mustGetSession(t *testing.T, store *Store, ctx context.Context, id string) Session {
	t.Helper()
	sess, err := store.GetSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func containsEvent(events []Event, want EventType) bool {
	for _, event := range events {
		if event.Type == want {
			return true
		}
	}
	return false
}

// Session rows are never deleted and the list had no cursor, so past 1000 sessions the newest
// could not be listed at all.
func TestListSessionsPagesThroughEverySession(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	const total = 1001
	created := map[string]bool{}
	for i := range total {
		sess, err := store.CreateSession(ctx, fmt.Sprintf("page-%d", i), CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model"})
		if err != nil {
			t.Fatal(err)
		}
		created[sess.ID] = true
	}
	seen, after, pages := map[string]bool{}, "", 0
	for {
		page, err := store.ListSessions(ctx, after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, sess := range page {
			if seen[sess.ID] {
				t.Fatalf("page %d repeated session %s", pages, sess.ID)
			}
			seen[sess.ID] = true
		}
		after, pages = page[len(page)-1].ID, pages+1
	}
	if pages != 2 || len(seen) != total || !maps.Equal(seen, created) {
		t.Fatalf("listed %d of %d sessions in %d pages", len(seen), total, pages)
	}
	if _, err := store.ListSessions(ctx, "no-such-session", 10); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("unknown cursor = %v, want invalid_request", err)
	}
}

func openTestStore(t *testing.T, root string) *Store {
	t.Helper()
	clock := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store.clock = func() time.Time { return clock }
	store.id = func(prefix string) string { return fmt.Sprintf("%s-%03d", prefix, testIDCounter.Add(1)) }
	return store
}

var testIDCounter atomic.Uint64

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

func TestRotateTurnTargetSwapsTheRungAndDropsAForeignTranscript(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, t.TempDir())
	defer store.Close()
	sess, err := store.CreateSession(ctx, "rotate-1", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:sol@oncall"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubmitTurn(ctx, "rotate-turn-1", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "investigate",
	}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %v, %v", ok, err)
	}
	if _, err := store.BindNativeSession(ctx, sess.ID, "native-1"); err != nil {
		t.Fatal(err)
	}
	// Drive the delivery ledger to where a rate limit actually lands: the prompt was handed to
	// the provider, which then refused it.
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}

	// Another credential on the same provider still reads the same transcript store.
	same, rewound, err := store.RotateTurnTarget(ctx, sess.ID, leased.ID, "codex:sol@oncall", "codex:sol@backup", false)
	if err != nil {
		t.Fatal(err)
	}
	if same.Target != "codex:sol@backup" || same.NativeSessionID != "native-1" ||
		same.Revision <= sess.Revision || same.Activity != ActivityStarting {
		t.Fatalf("same-provider rotation = %+v", same)
	}
	// The turn is deliverable again, in exactly the state a fresh lease leaves behind.
	if rewound.State != TurnStarting || rewound.SendState != SendStateNone {
		t.Fatalf("rewound turn = %+v", rewound)
	}
	stored, err := store.GetTurn(ctx, sess.ID, leased.ID)
	if err != nil || stored.State != TurnStarting || stored.SendState != SendStateNone {
		t.Fatalf("stored rewound turn = %+v, err=%v", stored, err)
	}
	// Proof the rewind is real and not just cosmetic: the next delivery is accepted.
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatalf("rotated turn could not be delivered again: %v", err)
	}

	// A cross-provider hop cannot: the id would outlive the store that can resolve it.
	hop, _, err := store.RotateTurnTarget(ctx, sess.ID, leased.ID, "codex:sol@backup", "claude@oncall", true)
	if err != nil {
		t.Fatal(err)
	}
	if hop.Target != "claude@oncall" || hop.NativeSessionID != "" || hop.Revision <= same.Revision {
		t.Fatalf("cross-provider rotation = %+v", hop)
	}

	events, err := store.ListEvents(ctx, sess.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	rotations := make([]string, 0, 2)
	for _, event := range events {
		if event.Type == EventSessionTargetRotated {
			rotations = append(rotations, string(event.Payload))
		}
	}
	// A client re-seeds context only when the transcript actually went away, so the event has
	// to carry that and not leave the client to re-derive it from the target grammar.
	want := []string{
		`{"from":"codex:sol@oncall","native_session_reset":false,"to":"codex:sol@backup"}`,
		`{"from":"codex:sol@backup","native_session_reset":true,"to":"claude@oncall"}`,
	}
	if len(rotations) != len(want) || rotations[0] != want[0] || rotations[1] != want[1] {
		t.Fatalf("rotation events = %q, want %q", rotations, want)
	}

	// Replaying a rotation someone else already applied must not advance the rung again.
	if _, _, err := store.RotateTurnTarget(
		ctx, sess.ID, leased.ID, "codex:sol@backup", "claude@oncall", true,
	); CodeOf(err) != CodeRevisionConflict {
		t.Fatalf("stale rotation error = %v", err)
	}
	if _, _, err := store.RotateTurnTarget(
		ctx, sess.ID, leased.ID, "claude@oncall", "claude@oncall", false,
	); CodeOf(err) != CodeInvalidRequest {
		t.Fatalf("self rotation error = %v", err)
	}
	if _, _, err := store.RotateTurnTarget(
		ctx, "missing-session", leased.ID, "codex@oncall", "claude@oncall", false,
	); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown session error = %v", err)
	}
	// Only the in-flight turn may be rewound; a settled one is not a rotation candidate.
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteTurn(ctx, CompleteTurnRequest{
		SessionID: sess.ID, TurnID: leased.ID, Message: "done",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RotateTurnTarget(
		ctx, sess.ID, leased.ID, "claude@oncall", "codex:sol@oncall", true,
	); CodeOf(err) != CodeTurnNotRunnable {
		t.Fatalf("settled turn rotation error = %v", err)
	}
}

// The bearer lives in the session row exactly once: an operation receipt, and any session
// replayed from it, carries only the binding digest.
func TestSessionReceiptsCarryTheBindingDigestNotTheBearer(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
	token := strings.Repeat("s", 48)
	sess, err := store.CreateSession(context.Background(), "create-receipt", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest,
		Target: "target", TurnTimeout: 3 * time.Minute, MaxPatchBytes: 1234,
		ControllerTools: &ControllerTools{Endpoint: "https://responder.example/v1/state-tools/mcp", Token: token},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.ControllerTools == nil || sess.ControllerTools.Token != token || sess.ControllerToolsDigest != ControllerToolsDigest(sess.ControllerTools) {
		t.Fatalf("created session binding/digest = %+v / %q", sess.ControllerTools, sess.ControllerToolsDigest)
	}
	op, err := store.GetOperation(context.Background(), "create-receipt")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(op.Result), token) {
		t.Fatalf("the create receipt duplicates the bearer:\n%s", op.Result)
	}
	if !strings.Contains(string(op.Result), `"controller_tools_digest":"`+sess.ControllerToolsDigest+`"`) {
		t.Fatalf("the create receipt lacks the binding digest:\n%s", op.Result)
	}
	var replayed Session
	if err := json.Unmarshal(op.Result, &replayed); err != nil {
		t.Fatal(err)
	}
	if replayed.ControllerTools != nil || replayed.ControllerToolsDigest != sess.ControllerToolsDigest {
		t.Fatalf("replayed session = binding %+v, digest %q", replayed.ControllerTools, replayed.ControllerToolsDigest)
	}
	reopened, err := store.GetSession(context.Background(), sess.ID)
	if err != nil || reopened.ControllerTools == nil || reopened.ControllerTools.Token != token {
		t.Fatalf("the canonical row must still hold the bearer: %+v, %v", reopened.ControllerTools, err)
	}
}

// An unfinished turn keeps what its finished rounds reported. Per column the greater of what an
// earlier candidate persisted and what the runner accumulated (usage only grows), the cost by the
// same session-cumulative rule completion applies, and nothing at all when nothing was reported.
func TestFailAndCancelKeepReportedUsage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		staged        *Usage // a candidate persisted before the failure, if any
		report        Usage
		cumulative    float64
		recorded      bool
		wantTokens    Usage
		wantCost      float64
		wantCostKnown bool
		cancel        bool
	}{
		{name: "failed after a repair round keeps tokens", report: Usage{InputTokens: 10, OutputTokens: 2},
			wantTokens: Usage{InputTokens: 10, OutputTokens: 2}},
		{name: "failed before any round reports none"},
		{name: "never lowers what a candidate persisted", staged: &Usage{InputTokens: 40, OutputTokens: 9},
			report: Usage{InputTokens: 10, OutputTokens: 12}, wantTokens: Usage{InputTokens: 40, OutputTokens: 12}},
		{name: "cost is this turn's share of the cumulative figure", report: Usage{InputTokens: 5},
			cumulative: 1.25, recorded: true, wantTokens: Usage{InputTokens: 5}, wantCost: 1.25, wantCostKnown: true},
		{name: "cancelled after a round keeps tokens", cancel: true, report: Usage{InputTokens: 7, OutputTokens: 1},
			wantTokens: Usage{InputTokens: 7, OutputTokens: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t, filepath.Join(t.TempDir(), "state"))
			defer store.Close()
			sess, err := store.CreateSession(ctx, "create", CreateSessionRequest{JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "target", MaxTurns: 3, MaxQueuedTurns: 3})
			if err != nil {
				t.Fatal(err)
			}
			submit := SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "go"}
			if tc.staged != nil {
				// A candidate can only be staged on a turn that awaits semantic validation.
				schema := []byte(`{"type":"object"}`)
				digest := sha256.Sum256(schema)
				submit.OutputContract = &OutputContract{JSONSchema: schema, SHA256: hex.EncodeToString(digest[:]), RequireSemanticValidation: true}
			}
			turn, err := store.SubmitTurn(ctx, "turn", submit)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || !ok {
				t.Fatalf("lease = %v, ok=%v", err, ok)
			}
			if tc.staged != nil {
				if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
					t.Fatal(err)
				}
				candidate := fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))
				if _, err := store.StageTurnCandidate(ctx, StageTurnCandidateRequest{SessionID: sess.ID, TurnID: turn.ID,
					Message: "{}", SHA256: candidate, Attempt: 1, Usage: *tc.staged}); err != nil {
					t.Fatal(err)
				}
				// The caller rejects the candidate: the turn goes back to the queue and is leased
				// again for its next attempt, and the usage the candidate persisted stays on the row.
				if _, err := store.RejectTurnCandidate(ctx, RejectTurnCandidateRequest{SessionID: sess.ID, TurnID: turn.ID,
					CandidateSHA256: candidate, Violations: []string{"not it"}}); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := store.LeaseNextTurn(ctx, sess.ID); err != nil || !ok {
					t.Fatalf("re-lease after rejection = %v, ok=%v", err, ok)
				}
			}
			var settled Turn
			if tc.cancel {
				current := mustGetSession(t, store, ctx, sess.ID)
				settled, err = store.CancelTurn(ctx, "cancel", CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: current.Revision,
					Usage: tc.report, CumulativeCostUSD: tc.cumulative, CostRecorded: tc.recorded})
			} else {
				settled, err = store.FailTurn(ctx, FailTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ErrorCode: CodeInternal, ErrorDetail: "provider stopped",
					Usage: tc.report, CumulativeCostUSD: tc.cumulative, CostRecorded: tc.recorded})
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.GetTurn(ctx, sess.ID, turn.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range []Turn{settled, got} {
				tokens := view.Usage
				tokens.CostUSD, tokens.CostRecorded = 0, false
				if tokens != tc.wantTokens {
					t.Fatalf("tokens = %+v, want %+v", tokens, tc.wantTokens)
				}
				if view.Usage.CostRecorded != tc.wantCostKnown || view.Usage.CostUSD != tc.wantCost {
					t.Fatalf("cost = %v recorded=%v, want %v recorded=%v", view.Usage.CostUSD, view.Usage.CostRecorded, tc.wantCost, tc.wantCostKnown)
				}
			}
		})
	}
}
