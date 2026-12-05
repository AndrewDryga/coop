package sessionsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestInterruptedObjectVerificationIsStillARetryableRestore(t *testing.T) {
	// A connector disconnect during verification used to burn a restore attempt as invalid Git data.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validatePortableRepository(ctx, t.TempDir(), "base", "head", "tree", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted verification must retain cancellation, got %v", err)
	}
}

func TestSessionHTTPRestoreChecksBinaryMutationPreflight(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	ctx := t.Context()
	const offer = "record:task_offer:http-restore"
	source, err := service.CreateRemoteSession(ctx, "http-restore-source", service.request(t, offer))
	if err != nil {
		t.Fatal(err)
	}
	source, err = service.EnsureWorkspaceTask(ctx, "http-restore-task", EnsureWorkspaceTaskRequest{SessionID: source.ID, ExpectedRevision: source.Revision, Task: tasks.ControllerTaskDraft{OfferRef: offer, Title: "Restore HTTP checkpoint", Prompt: "Keep the saved work.", SuccessChecks: []string{"saved content restored"}}})
	if err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceWrite(t, filepath.Join(source.Workspace, "saved.txt"), "saved through binary HTTP\n")
	sessionWorkspaceGit(t, source.Workspace, "add", "saved.txt")
	sessionWorkspaceGit(t, source.Workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "saved work")
	captured, err := service.CheckpointWorkspace(ctx, "http-restore-capture", CheckpointWorkspaceRequest{SessionID: source.ID, SessionRef: "http-source", ExpectedRevision: source.Revision, PlacementGeneration: 1, RepositoryRef: "repository"})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := readCheckpointBundle(t, service.Service, captured.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := json.Marshal(captured.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	target, err := service.CreateRemoteSession(ctx, "http-restore-target", service.request(t, offer))
	if err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(target.Workspace, "untouched.txt")
	sessionWorkspaceWrite(t, canary, "preflight must not mutate\n")
	handler := NewHTTPHandler(service.Service)
	path := "/v1/sessions/" + target.ID + "/workspace/restore"
	request := func(key string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bundle))
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Content-Type", captured.Checkpoint.Bundle.MediaType)
		r.Header.Set("X-Coop-Expected-Revision", strconv.FormatInt(target.Revision, 10))
		r.Header.Set("X-Coop-Workspace-Checkpoint", base64.StdEncoding.EncodeToString(descriptor))
		return r
	}
	type refusal struct {
		name   string
		change func(*http.Request)
		status int
	}
	otherMedia := workerproto.LegacyWorkspaceCheckpointMediaType
	if captured.Checkpoint.Bundle.MediaType == otherMedia {
		otherMedia = workerproto.WorkspaceCheckpointBundleMediaType
	}
	cases := []refusal{{"query", func(r *http.Request) { r.URL.RawQuery = "unexpected=1" }, 400}, {"media", func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }, 415},
		// These two used to answer 413 "too large", which named a fault the request did not have.
		{"media-differs-from-descriptor", func(r *http.Request) { r.Header.Set("Content-Type", otherMedia) }, 415},
		{"length", func(r *http.Request) { r.ContentLength++ }, 400},
		{"no-length", func(r *http.Request) { r.ContentLength = -1 }, 400}}
	for _, header := range []string{"Idempotency-Key", "Content-Type", "X-Coop-Expected-Revision", "X-Coop-Workspace-Checkpoint"} {
		cases = append(cases, refusal{"duplicate-" + header, func(r *http.Request) { r.Header.Add(header, r.Header.Get(header)) }, 400})
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			key := "http-restore-reject-" + test.name
			r := request(key)
			test.change(r)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, r)
			if response.Code != test.status || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("preflight=%d %s want %d", response.Code, response.Body.String(), test.status)
			}
			if _, err := service.GetOperation(ctx, key); session.CodeOf(err) != session.CodeOperationNotFound {
				t.Fatalf("preflight reserved operation: %v", err)
			}
			current := mustSession(t, service, target.ID)
			if current.Revision != target.Revision || current.WorkspaceTask != nil {
				t.Fatalf("preflight changed session: %+v", current)
			}
			if raw, err := os.ReadFile(canary); err != nil || string(raw) != "preflight must not mutate\n" {
				t.Fatalf("preflight changed workspace: %q %v", raw, err)
			}
			if head := sessionWorkspaceGit(t, target.Workspace, "rev-parse", "HEAD"); head != target.BaseCommit {
				t.Fatalf("preflight moved HEAD: %s", head)
			}
		})
	}
	var first sessionMutationSessionResponse
	for attempt := range 2 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request("http-restore-valid"))
		if response.Code != 200 {
			t.Fatalf("restore=%d %s", response.Code, response.Body.String())
		}
		var got sessionMutationSessionResponse
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Operation.State != session.OperationSucceeded || got.Session.ID != target.ID {
			t.Fatalf("restore receipt: %+v", got)
		}
		if attempt == 0 {
			first = got
		} else if got.Operation.ID != first.Operation.ID || got.Session.Revision != first.Session.Revision {
			t.Fatal("restore replay changed receipt")
		}
	}
	restored := mustSession(t, service, target.ID)
	if restored.WorkspaceTask == nil || *restored.WorkspaceTask != *source.WorkspaceTask {
		t.Fatalf("restored task=%+v want %+v", restored.WorkspaceTask, source.WorkspaceTask)
	}
	if raw, err := os.ReadFile(filepath.Join(restored.Workspace, "saved.txt")); err != nil || string(raw) != "saved through binary HTTP\n" {
		t.Fatalf("restored content: %q %v", raw, err)
	}
	if head := sessionWorkspaceGit(t, restored.Workspace, "rev-parse", "HEAD"); head != captured.Checkpoint.CommittedRevision {
		t.Fatalf("restored HEAD=%s want %s", head, captured.Checkpoint.CommittedRevision)
	}

	// The bundle download names what is wrong: a bundle cleanup removed is gone (404 with the
	// reason, not a 500 the caller retries), and a store that cannot answer is a server fault
	// (500, not a 404 the caller gives up on).
	bundlePath := "/v1/operations/" + captured.OperationID + "/checkpoint-bundle"
	if got := sessionHTTPTestRequest(t, handler, http.MethodGet, bundlePath, "", "", ""); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), bundle) {
		t.Fatalf("bundle download = %d, %d bytes", got.Code, got.Body.Len())
	}
	stored := filepath.Join(service.stateRoot, "workspace-checkpoints", captured.OperationID+".checkpoint")
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	if got := sessionHTTPTestRequest(t, handler, http.MethodGet, bundlePath, "", "", ""); got.Code != http.StatusNotFound ||
		!strings.Contains(got.Body.String(), `"code":"operation_not_found"`) || !strings.Contains(got.Body.String(), "no longer stored") {
		t.Fatalf("removed bundle = %d %s; want 404 with the reason", got.Code, got.Body.String())
	}
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := sessionHTTPTestRequest(t, handler, http.MethodGet, bundlePath, "", "", ""); got.Code != http.StatusInternalServerError {
		t.Fatalf("bundle download with the store closed = %d %s; want 500", got.Code, got.Body.String())
	}
	// The same closed store used to make a submit report a workspace restore that did not exist.
	_, err = service.SubmitTurn(ctx, "submit-store-closed", session.SubmitTurnRequest{SessionID: restored.ID, ExpectedRevision: restored.Revision, Prompt: "x"})
	if err == nil || session.CodeOf(err) == session.CodeInvalidSessionState || strings.Contains(err.Error(), "restore is in progress") {
		t.Fatalf("submit with the store closed = %v; want the store's error", err)
	}
	if code, status, _ := sessionHTTPError(err); status != http.StatusInternalServerError || code != "internal_error" {
		t.Fatalf("submit with the store closed answers %d %s; want 500", status, code)
	}
}

// A completed production task spent every retry on a credential refusal hidden
// as internal_error. Refusing export must preserve the answer and explain why.
func TestCheckpointCredentialRefusalIsDurableAndActionable(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	ctx := t.Context()
	const offer = "record:task_offer:checkpoint-refusal"
	source, err := service.CreateRemoteSession(ctx, "refused-source", service.request(t, offer))
	if err != nil {
		t.Fatal(err)
	}
	source, err = service.EnsureWorkspaceTask(ctx, "refused-task", EnsureWorkspaceTaskRequest{SessionID: source.ID, ExpectedRevision: source.Revision, Task: tasks.ControllerTaskDraft{OfferRef: offer, Title: "Preserve refused work", Prompt: "Keep the saved work.", SuccessChecks: []string{"saved work preserved"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The same harmless marker harvested from the failing Terraform fixture.
	secret := "-----BEGIN" + " PRIVATE KEY-----"
	path := filepath.Join(source.Workspace, "refused.txt")
	sessionWorkspaceWrite(t, path, secret)
	body, err := json.Marshal(map[string]any{"session_ref": "refused-source", "expected_revision": source.Revision, "placement_generation": 1, "repository_ref": "repository"})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHTTPHandler(service.Service)
	var operationID string
	for attempt := range 2 {
		request := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+source.ID+"/checkpoint", bytes.NewReader(body))
		request.Header.Set("Idempotency-Key", "refused-checkpoint")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusConflict {
			t.Fatalf("attempt %d: status=%d body=%s", attempt, response.Code, response.Body.String())
		}
		var got sessionHTTPErrorResponse
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Error.Code != "invalid_session_state" || !strings.Contains(got.Error.Detail, "workspace checkpoint contains a credential") || got.Error.OperationID == "" {
			t.Fatalf("unactionable refusal: %+v", got)
		}
		if strings.Contains(response.Body.String(), secret) || strings.Contains(response.Body.String(), source.Workspace) {
			t.Fatal("refusal exposed private content")
		}
		if attempt == 0 {
			operationID = got.Error.OperationID
		} else if got.Error.OperationID != operationID {
			t.Fatal("replay changed operation")
		}
	}
	operation, err := service.GetOperation(ctx, "refused-checkpoint")
	if err != nil || operation.State != session.OperationFailed || operation.ErrorCode != session.CodeInvalidSessionState {
		t.Fatalf("wrong durable refusal: %+v %v", operation, err)
	}
	if file, _, err := service.OpenWorkspaceCheckpointBundle(ctx, operationID); err == nil {
		file.Close()
		t.Fatal("refused export published a bundle")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != secret {
		t.Fatal("refusal changed the workspace")
	}
}

// Workspace states the caller can fix were plain errors, so a controller got 500 "internal
// operation failure" and could not tell them from a worker fault.
func TestCandidateCheckpointPreflightLeavesRefusedWorkAvailableForCorrection(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	ctx := t.Context()
	const offer = "record:task_offer:checkpoint-preflight"
	sess, err := service.CreateRemoteSession(ctx, "preflight-session", service.request(t, offer))
	if err != nil {
		t.Fatal(err)
	}
	sess, err = service.EnsureWorkspaceTask(ctx, "preflight-task", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
		Task: tasks.ControllerTaskDraft{OfferRef: offer, Title: "Check saved work", Prompt: "Preserve the work.", SuccessChecks: []string{"work is saved"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object"}`)
	schemaDigest := sha256.Sum256(schema)
	store := service.Store()
	if _, err := store.SubmitTurn(ctx, "preflight-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "finish",
		OutputContract: &session.OutputContract{JSONSchema: schema, SHA256: hex.EncodeToString(schemaDigest[:]), RequireSemanticValidation: true},
	}); err != nil {
		t.Fatal(err)
	}
	turn, leased, err := store.LeaseNextTurn(ctx, sess.ID)
	if err != nil || !leased {
		t.Fatalf("lease turn: %v, %v", leased, err)
	}
	if _, err := store.MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	const message = `{"reply":"finished"}`
	digest := sha256.Sum256([]byte(message))
	staged, err := store.StageTurnCandidate(ctx, session.StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: message, SHA256: hex.EncodeToString(digest[:]), Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A completed production task lost its checkpoint after candidate acceptance. The marker
	// is the harmless fixture already used by the final export refusal regression above.
	secret := "-----BEGIN" + " PRIVATE KEY-----"
	path := filepath.Join(sess.Workspace, "refused.txt")
	sessionWorkspaceWrite(t, path, secret)
	handler := NewHTTPHandler(service.Service)
	check := func(digest string) *httptest.ResponseRecorder {
		query := url.Values{"checkpoint_turn": {turn.ID}, "candidate_sha256": {digest}}
		return sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/sessions/"+sess.ID+"/changes?"+query.Encode(), "", "", "")
	}
	if got := check(strings.Repeat("0", 64)); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), `"code":"revision_conflict"`) {
		t.Fatalf("stale candidate = %d %s", got.Code, got.Body.String())
	}
	if got := check(staged.CandidateSHA256); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"checkpoint_preflight":"credential_refused"}` {
		t.Fatalf("expected only the preflight refusal classification, got %d %s", got.Code, got.Body.String())
	}
	if saved, err := store.GetTurn(ctx, sess.ID, turn.ID); err != nil || saved.State != session.TurnAwaitingValidation || saved.CandidateSHA256 != staged.CandidateSHA256 {
		t.Fatalf("preflight changed the candidate: %+v, %v", saved, err)
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != secret {
		t.Fatal("preflight changed the workspace")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := check(staged.CandidateSHA256); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"checkpoint_preflight":"clean"}` {
		t.Fatalf("corrected workspace did not pass preflight: %d %s", got.Code, got.Body.String())
	}
}

func TestCheckpointWorkspaceStateRefusalsAreConflictsWithTheirReason(t *testing.T) {
	commit := func(t *testing.T, workspace, content string) {
		sessionWorkspaceWrite(t, filepath.Join(workspace, "clash.txt"), content)
		sessionWorkspaceGit(t, workspace, "add", "clash.txt")
		sessionWorkspaceGit(t, workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", content)
	}
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, workspace string)
		detail  string
	}{
		"conflict": {func(t *testing.T, workspace string) {
			fork := sessionWorkspaceGit(t, workspace, "symbolic-ref", "--short", "HEAD")
			sessionWorkspaceGit(t, workspace, "checkout", "-qb", "side")
			commit(t, workspace, "side\n")
			sessionWorkspaceGit(t, workspace, "checkout", "-q", fork)
			commit(t, workspace, "fork\n")
			if out, err := sessionWorkspaceGitResult(workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "merge", "-q", "side"); err == nil {
				t.Fatalf("merge did not conflict:\n%s", out)
			}
		}, "checkpoint workspace contains unresolved Git conflicts"},
		"symlink": {func(t *testing.T, workspace string) {
			if err := os.Symlink("/etc/hosts", filepath.Join(workspace, "linked.txt")); err != nil {
				t.Fatal(err)
			}
		}, `checkpoint member "linked.txt" is not a regular file`},
	} {
		t.Run(name, func(t *testing.T) {
			service, _ := newHTTPTestSessionService(t)
			defer service.Stop()
			ctx := t.Context()
			offer := "record:task_offer:refusal-" + name
			source, err := service.CreateRemoteSession(ctx, "refusal-source", service.request(t, offer))
			if err != nil {
				t.Fatal(err)
			}
			source, err = service.EnsureWorkspaceTask(ctx, "refusal-task", EnsureWorkspaceTaskRequest{SessionID: source.ID, ExpectedRevision: source.Revision, Task: tasks.ControllerTaskDraft{OfferRef: offer, Title: "Refuse a checkpoint", Prompt: "Keep the work.", SuccessChecks: []string{"refusal named"}}})
			if err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, source.Workspace)
			body, err := json.Marshal(map[string]any{"session_ref": "refusal-source", "expected_revision": source.Revision, "placement_generation": 1, "repository_ref": "repository"})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+source.ID+"/checkpoint", bytes.NewReader(body))
			request.Header.Set("Idempotency-Key", "refusal-checkpoint")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			NewHTTPHandler(service.Service).ServeHTTP(response, request)
			var got sessionHTTPErrorResponse
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusConflict || got.Error.Code != "invalid_session_state" || got.Error.Detail != tc.detail {
				t.Fatalf("checkpoint = %d %+v, want 409 invalid_session_state %q", response.Code, got.Error, tc.detail)
			}
		})
	}
}
