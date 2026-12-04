package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type quiescenceValidationFixture struct {
	root       string
	store      *Store
	session    Session
	turn       Turn
	digest     string
	validation Operation
}

func newQuiescenceCandidate(t *testing.T) *quiescenceValidationFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	store := openTestStore(t, root)
	t.Cleanup(func() { _ = store.Close() })
	sess, err := store.CreateSession(ctx, "quiescence-validation-session", CreateSessionRequest{
		JobDocument: testJobDocument, JobDigest: testJobDigest, Target: "codex:model",
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	schemaDigest := sha256.Sum256(schema)
	_, err = store.SubmitTurn(ctx, "quiescence-validation-turn", SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: &OutputContract{
			JSONSchema: schema, SHA256: hex.EncodeToString(schemaDigest[:]), RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, ok, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease turn = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	message := `{"reply":"safe"}`
	candidateDigest := sha256.Sum256([]byte(message))
	digest := hex.EncodeToString(candidateDigest[:])
	turn, err = store.StageTurnCandidate(ctx, StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: message, SHA256: digest, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &quiescenceValidationFixture{root: root, store: store, session: sess, turn: turn, digest: digest}
}

func validationCandidateRequest(sessionID, turnID, digest, verdict string) any {
	if verdict == "reject" {
		return struct {
			Request RejectTurnCandidateRequest
			Verdict string
		}{RejectTurnCandidateRequest{SessionID: sessionID, TurnID: turnID, CandidateSHA256: digest, Violations: []string{"needs repair"}}, verdict}
	}
	return struct {
		SessionID, TurnID, Digest, Verdict string
	}{sessionID, turnID, digest, verdict}
}

func newQuiescentValidationFixture(t *testing.T, verdict string, state OperationState) *quiescenceValidationFixture {
	t.Helper()
	ctx := context.Background()
	fixture := newQuiescenceCandidate(t)
	request := validationCandidateRequest(fixture.session.ID, fixture.turn.ID, fixture.digest, verdict)
	op, replay, err := fixture.store.ReserveOperation(ctx, "ValidateTurnCandidate", "quiescence-validation", request)
	if err != nil || replay {
		t.Fatalf("reserve validation = %+v, replay=%v, err=%v", op, replay, err)
	}
	if state == OperationRunning || state == OperationUncertain {
		if err := fixture.store.MarkOperationRunning(ctx, op.ID, mustJSON(request)); err != nil {
			t.Fatal(err)
		}
	}
	if state == OperationUncertain {
		if err := fixture.store.MarkOperationUncertain(ctx, op.ID); err != nil {
			t.Fatal(err)
		}
	}
	if state != OperationReserved && state != OperationRunning && state != OperationUncertain {
		t.Fatalf("unsupported validation fixture state %q", state)
	}
	fixture.validation = op
	quiesceCandidateSession(t, fixture)
	return fixture
}

func quiesceCandidateSession(t *testing.T, fixture *quiescenceValidationFixture) {
	t.Helper()
	ctx := context.Background()
	sess, err := fixture.store.GetSession(ctx, fixture.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := fixture.store.CancelTurn(ctx, "quiescence-cancel-candidate", CancelTurnRequest{
		SessionID: sess.ID, TurnID: fixture.turn.ID, ExpectedRevision: sess.Revision,
	})
	if err != nil {
		t.Fatalf("cancel candidate turn: %v", err)
	}
	if cancelled.State != TurnCancelled || cancelled.CandidateSHA256 != fixture.digest {
		t.Fatalf("cancelled candidate turn = %+v", cancelled)
	}
	sess, err = fixture.store.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := fixture.store.CloseSession(ctx, "quiescence-close-session", CloseSessionRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
	})
	if err != nil {
		t.Fatalf("close parked session: %v", err)
	}
	discarded, err := fixture.store.MarkSessionDiscarded(ctx, closed.ID)
	if err != nil {
		t.Fatalf("discard closed session: %v", err)
	}
	if discarded.State != SessionDiscarded || discarded.Activity != ActivityParked ||
		discarded.ActiveTurnID != "" || discarded.QueuedTurnCount != 0 {
		t.Fatalf("discarded session retains work: %+v", discarded)
	}
}

func assertQuiescenceCounts(t *testing.T, got Quiescence, turns, operations, sessions int) {
	t.Helper()
	wantIdle := turns == 0 && operations == 0 && sessions == 0
	if got.ActiveTurns != turns || got.ActiveOperations != operations || got.ActiveSessions != sessions || got.Idle != wantIdle {
		t.Fatalf("quiescence = %+v, want turns=%d operations=%d sessions=%d idle=%v",
			got, turns, operations, sessions, wantIdle)
	}
}

func assertFixtureBusy(t *testing.T, fixture *quiescenceValidationFixture) {
	t.Helper()
	got, err := ReadQuiescence(context.Background(), fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	assertQuiescenceCounts(t, got, 0, 1, 0)
}

func replaceValidationEvidence(t *testing.T, fixture *quiescenceValidationFixture, request any) {
	t.Helper()
	hash, err := CanonicalRequestHash(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.db.ExecContext(context.Background(),
		`UPDATE operations SET result = ?, request_hash = ? WHERE id = ?`, mustJSON(request), hash, fixture.validation.ID); err != nil {
		t.Fatal(err)
	}
}

func TestQuiescenceDormantUncertainValidationAcceptanceIsIdle(t *testing.T) {
	fixture := newQuiescentValidationFixture(t, "accept", OperationUncertain)
	ctx := context.Background()
	request := validationCandidateRequest(fixture.session.ID, fixture.turn.ID, fixture.digest, "accept")
	wantIntent := mustJSON(request)
	wantHash, err := CanonicalRequestHash(request)
	if err != nil {
		t.Fatal(err)
	}
	before, err := fixture.store.GetOperationByID(ctx, fixture.validation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.State != OperationUncertain || before.Method != "ValidateTurnCandidate" ||
		before.RequestHash != wantHash || !reflect.DeepEqual(before.Result, wantIntent) {
		t.Fatalf("saved uncertain validation intent = %+v, want exact acceptance intent %s", before, wantIntent)
	}

	got, err := ReadQuiescence(ctx, fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	after, err := fixture.store.GetOperationByID(ctx, fixture.validation.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("quiescence changed the validation receipt: before=%+v after=%+v err=%v", before, after, err)
	}

	beforeFiles := quiescenceFiles(t, fixture.root)
	processSnapshot, err := readQuiescenceProcess(fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	afterFiles := quiescenceFiles(t, fixture.root)
	if !reflect.DeepEqual(beforeFiles, afterFiles) {
		t.Fatal("separate-process inspection changed the database, WAL, or SHM bytes")
	}
	assertQuiescenceCounts(t, got, 0, 0, 0)
	assertQuiescenceCounts(t, processSnapshot, 0, 0, 0)
}

func TestQuiescenceLiveAwaitingValidationCandidateIsBusy(t *testing.T) {
	fixture := newQuiescenceCandidate(t)
	ctx := context.Background()
	request := validationCandidateRequest(fixture.session.ID, fixture.turn.ID, fixture.digest, "accept")
	op, _, err := fixture.store.ReserveOperation(ctx, "ValidateTurnCandidate", "live-validation", request)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.MarkOperationRunning(ctx, op.ID, mustJSON(request)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.MarkOperationUncertain(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	got, err := ReadQuiescence(context.Background(), fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	assertQuiescenceCounts(t, got, 1, 1, 1)
	// Session markers alone cannot prove that its candidate is no longer recoverable.
	if _, err := fixture.store.db.Exec(`UPDATE sessions SET state='discarded', activity='parked', active_turn_id='' WHERE id=?`, fixture.session.ID); err != nil {
		t.Fatal(err)
	}
	got, err = ReadQuiescence(ctx, fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	assertQuiescenceCounts(t, got, 1, 1, 0)
}

func TestQuiescenceValidationRequiresDiscardedParkedSession(t *testing.T) {
	for _, tc := range []struct {
		name, update string
		sessions     int
	}{
		{"open", "state='open'", 0},
		{"closed", "state='closed'", 0},
		{"unknown state", "state='unknown'", 1},
		{"running", "activity='running'", 1},
		{"active turn", "active_turn_id='another-turn'", 1},
		{"queued turn", "queued_turn_count=1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newQuiescentValidationFixture(t, "accept", OperationUncertain)
			if _, err := fixture.store.db.Exec("UPDATE sessions SET "+tc.update+" WHERE id=?", fixture.session.ID); err != nil {
				t.Fatal(err)
			}
			got, err := ReadQuiescence(context.Background(), fixture.root)
			if err != nil {
				t.Fatal(err)
			}
			assertQuiescenceCounts(t, got, 0, 1, tc.sessions)
		})
	}
}

func TestQuiescenceReservedRunningAndUnknownValidationRemainBusy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  OperationState
		mutate bool
	}{
		{name: "reserved", state: OperationReserved},
		{name: "running", state: OperationRunning},
		{name: "unknown", state: OperationUncertain, mutate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newQuiescentValidationFixture(t, "accept", tc.state)
			if tc.mutate {
				if _, err := fixture.store.db.ExecContext(context.Background(),
					`UPDATE operations SET state = 'unknown' WHERE id = ?`, fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			}
			assertFixtureBusy(t, fixture)
		})
	}
}

func TestQuiescenceUncertainCancelTurnForValidationCandidateRemainsBusy(t *testing.T) {
	fixture := newQuiescenceCandidate(t)
	quiesceCandidateSession(t, fixture)
	op, err := fixture.store.GetOperation(context.Background(), "quiescence-cancel-candidate")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.db.ExecContext(context.Background(),
		`UPDATE operations SET state = ? WHERE id = ?`, string(OperationUncertain), op.ID); err != nil {
		t.Fatal(err)
	}
	got, err := ReadQuiescence(context.Background(), fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	assertQuiescenceCounts(t, got, 0, 1, 0)
}

func TestQuiescenceUncertainValidationRequiresExactEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *quiescenceValidationFixture)
	}{
		{
			name: "inconsistent resource identity",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				if _, err := fixture.store.db.Exec(`UPDATE operations SET resource_type='turn_validation', resource_id=? WHERE id=?`, fixture.turn.ID, fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing intent",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				if _, err := fixture.store.db.ExecContext(context.Background(),
					`UPDATE operations SET result = NULL WHERE id = ?`, fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "malformed intent",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				if _, err := fixture.store.db.ExecContext(context.Background(),
					`UPDATE operations SET result = ? WHERE id = ?`, []byte(`{"SessionID":`), fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "duplicate session key",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				intent := fmt.Sprintf(`{"SessionID":"other","SessionID":%q,"TurnID":%q,"Digest":%q,"Verdict":"accept"}`,
					fixture.session.ID, fixture.turn.ID, fixture.digest)
				if _, err := fixture.store.db.ExecContext(context.Background(),
					`UPDATE operations SET result = ? WHERE id = ?`, []byte(intent), fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "duplicate identical verdict",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				intent := mustJSON(validationCandidateRequest(fixture.session.ID, fixture.turn.ID, fixture.digest, "accept"))
				intent = append([]byte(`{"Verdict":"accept",`), intent[1:]...)
				if _, err := fixture.store.db.Exec(`UPDATE operations SET result=? WHERE id=?`, intent, fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing session evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest("", fixture.turn.ID, fixture.digest, "accept"))
			},
		},
		{
			name: "mismatched session evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest("other-session", fixture.turn.ID, fixture.digest, "accept"))
			},
		},
		{
			name: "missing turn evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest(fixture.session.ID, "", fixture.digest, "accept"))
			},
		},
		{
			name: "mismatched turn evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest(fixture.session.ID, "other-turn", fixture.digest, "accept"))
			},
		},
		{
			name: "missing digest evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest(fixture.session.ID, fixture.turn.ID, "", "accept"))
			},
		},
		{
			name: "mismatched digest evidence",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				replaceValidationEvidence(t, fixture, validationCandidateRequest(fixture.session.ID, fixture.turn.ID, strings.Repeat("0", 64), "accept"))
			},
		},
		{
			name: "request hash mismatch",
			mutate: func(t *testing.T, fixture *quiescenceValidationFixture) {
				if _, err := fixture.store.db.ExecContext(context.Background(),
					`UPDATE operations SET request_hash = ? WHERE id = ?`, strings.Repeat("0", 64), fixture.validation.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newQuiescentValidationFixture(t, "accept", OperationUncertain)
			tc.mutate(t, fixture)
			assertFixtureBusy(t, fixture)
		})
	}
}

func TestQuiescenceOtherTerminalTurnsKeepUncertainValidationBusy(t *testing.T) {
	for _, state := range []TurnState{TurnCompleted, TurnFailed, TurnInterrupted, TurnBudgetExhausted} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newQuiescentValidationFixture(t, "accept", OperationUncertain)
			if _, err := fixture.store.db.ExecContext(context.Background(),
				`UPDATE turns SET state = ? WHERE id = ?`, string(state), fixture.turn.ID); err != nil {
				t.Fatal(err)
			}
			assertFixtureBusy(t, fixture)
		})
	}
}

func TestQuiescenceUncertainRejectValidationRemainsBusy(t *testing.T) {
	fixture := newQuiescentValidationFixture(t, "reject", OperationUncertain)
	assertFixtureBusy(t, fixture)
}

func TestSemanticFeedbackByteLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		violations []string
		valid      bool
	}{
		{"single exact", []string{strings.Repeat("x", 4096)}, true},
		{"single over", []string{strings.Repeat("x", 4097)}, false},
		{"joined exact", []string{strings.Repeat("x", 4094), "y"}, true},
		{"joined over", []string{strings.Repeat("x", 4095), "y"}, false},
		{"blank", []string{" "}, false},
		{"too many", strings.Fields(strings.Repeat("x ", 21)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuiescenceCandidate(t)
			turn, err := f.store.RejectTurnCandidate(context.Background(), RejectTurnCandidateRequest{SessionID: f.session.ID, TurnID: f.turn.ID, CandidateSHA256: f.digest, Violations: tc.violations})
			if tc.valid {
				if err != nil || turn.State != TurnQueued || turn.ValidationError != strings.Join(tc.violations, "\n") {
					t.Fatalf("rejection state=%s, stored %d bytes, err=%v", turn.State, len(turn.ValidationError), err)
				}
			} else if CodeOf(err) != CodeInvalidRequest {
				t.Fatalf("rejection err=%v, want invalid_request", err)
			}
		})
	}
}
