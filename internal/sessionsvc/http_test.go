package sessionsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/AndrewDryga/coop/internal/config"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestSessionHTTPUnixSocketOwnershipAndStalePaths(t *testing.T) {
	root := shortSessionSocketRoot(t)
	listener, cleanup, err := ListenSocket(root, filepath.Join(root, "nested", "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "nested", "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("socket mode = %o, want 600", got)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, want socket", info.Mode())
	}
	if got, err := os.Stat(filepath.Join(root, "nested")); err != nil || got.Mode().Perm() != 0o700 {
		t.Fatalf("socket parent = %v, err=%v, want 700 directory", got, err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = server.Serve(listener) }()
	response, err := sessionUnixHTTPClient(filepath.Join(root, "nested", "control.sock")).Get("http://unix/healthz")
	if err != nil || response.StatusCode != http.StatusOK {
		if response != nil {
			_ = response.Body.Close()
		}
		t.Fatalf("Unix HTTP request status=%v err=%v", responseStatus(response), err)
	}
	_ = response.Body.Close()
	_ = server.Close()
	cleanup()
	if _, err := os.Lstat(filepath.Join(root, "nested", "control.sock")); !os.IsNotExist(err) {
		t.Fatalf("owned socket after cleanup: err=%v", err)
	}

	staleListener, staleCleanup, err := ListenSocket(root, filepath.Join(root, "stale.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := staleListener.Close(); err != nil {
		t.Fatal(err)
	}
	// Keep the exact stale socket in place; the next owner may unlink a socket only.
	_ = staleCleanup
	newListener, newCleanup, err := ListenSocket(root, filepath.Join(root, "stale.sock"))
	if err != nil {
		t.Fatal(err)
	}
	_ = newListener.Close()
	newCleanup()

	symlink := filepath.Join(root, "symlink.sock")
	if err := os.Symlink(filepath.Join(root, "missing.sock"), symlink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ListenSocket(root, symlink); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink socket error = %v", err)
	}

	nonSocket := filepath.Join(root, "regular.sock")
	if err := os.WriteFile(nonSocket, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ListenSocket(root, nonSocket); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("non-socket error = %v", err)
	}

	realRoot := t.TempDir()
	symlinkRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ListenSocket(symlinkRoot, filepath.Join(symlinkRoot, "control.sock")); err == nil || !strings.Contains(err.Error(), "state root") {
		t.Fatalf("symlink state root error = %v", err)
	}
}

// The daemon proves each supported contract version independently, so a connector claims only
// what its daemon answers.
func TestDocsSessionHTTPCapabilitiesAdvertiseSupportedVersions(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	response := sessionHTTPTestRequest(
		t, NewHTTPHandler(service.Service), http.MethodGet, "/v1/capabilities", "", "", "",
	)
	if response.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d body=%s", response.Code, response.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	versions, ok := document["repository_freshness_receipt_versions"].([]any)
	if !ok || len(document) != 14 || len(versions) != 1 || versions[0] != float64(2) {
		t.Fatalf("capabilities = %#v", document)
	}
	if override, ok := document["existing_pr_check_override_versions"].([]any); !ok || len(override) != 1 || override[0] != float64(1) {
		t.Fatalf("existing PR check override versions = %#v", override)
	}
	if secrets, ok := document["project_secrets_versions"].([]any); !ok || len(secrets) != 1 || secrets[0] != float64(1) {
		t.Fatalf("capabilities do not prove project secrets: %#v", document)
	}
	if version, ok := document["project_service_memory_versions"].([]any); !ok || len(version) != 1 || version[0] != float64(1) {
		t.Fatal("service memory not advertised")
	}
	serviceBudget, ok := document["project_service_budget_versions"].([]any)
	if !ok || len(serviceBudget) != 1 || serviceBudget[0] != float64(1) || document["model_proxy_versions"] != nil {
		t.Fatalf("unconfigured model proxy or service budget = %#v", document)
	}
	jobs, ok := document["job_spec_versions"].([]any)
	if !ok || len(jobs) != 1 || jobs[0] != float64(2) {
		t.Fatalf("job spec versions = %#v", document["job_spec_versions"])
	}
	projectRuntime, ok := document["project_runtime_versions"].([]any)
	if !ok || len(projectRuntime) != 1 || projectRuntime[0] != float64(1) {
		t.Fatalf("project runtime versions = %#v", document["project_runtime_versions"])
	}
	presets, ok := document["job_preset_versions"].([]any)
	if !ok || len(presets) != 1 || presets[0] != float64(1) {
		t.Fatalf("job preset versions = %#v", document["job_preset_versions"])
	}
	evidence, ok := document["session_evidence_versions"].([]any)
	if !ok || len(evidence) != 1 || evidence[0] != float64(workerproto.SessionEvidenceVersion) {
		t.Fatalf("capabilities session evidence versions = %#v", document["session_evidence_versions"])
	}
	tools, ok := document["controller_tools_versions"].([]any)
	if !ok || len(tools) != 1 || tools[0] != float64(1) {
		t.Fatalf("controller tools versions = %#v", document["controller_tools_versions"])
	}
	messages, ok := document["review_commit_message_versions"].([]any)
	if !ok || len(messages) != 1 || messages[0] != float64(1) {
		t.Fatalf("review commit message versions = %#v", document["review_commit_message_versions"])
	}
	upstream, ok := document["checkpoint_upstream_versions"].([]any)
	if !ok || len(upstream) != 1 || upstream[0] != float64(1) {
		t.Fatalf("checkpoint upstream versions = %#v", document["checkpoint_upstream_versions"])
	}
	fast, ok := document["fast_target_versions"].([]any)
	if !ok || len(fast) != 1 || fast[0] != float64(1) {
		t.Fatalf("fast target versions = %#v", document["fast_target_versions"])
	}
	// The documented example is what a controller author copies; it must be the whole answer.
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "session-api.md"))
	if err != nil {
		t.Fatal(err)
	}
	example := regexp.MustCompile("(?s)`GET /v1/capabilities` returns:\n\n```json\n(.*?)\n```").FindSubmatch(reference)
	var documented map[string]any
	if example == nil || json.Unmarshal(example[1], &documented) != nil || !reflect.DeepEqual(documented, document) {
		t.Fatalf("docs/session-api.md capabilities example = %s, daemon answers %s", example, response.Body.String())
	}
}

// What a daemon advertises has to be what a create would accept RIGHT NOW. Approving a change on
// the host is not a restart, and a caller told the old value would pin something every create then
// refuses — a fleet that bounces until somebody notices the daemon is stale.

func TestSessionHTTPStrictBodiesAndRedaction(t *testing.T) {
	service, repo := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	validBody := service.body(t, "strict-control")
	control := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", validBody, "strict-control", "application/json")
	if control.Code != http.StatusOK {
		t.Fatalf("valid body rejected: %d %s", control.Code, control.Body.String())
	}

	response := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", service.body(t, "task"), "", "application/json")
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("missing idempotency response = %d %s", response.Code, response.Body.String())
	}
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", strings.TrimSuffix(validBody, "}")+`,"extra":true}`, "create-unknown", "application/json")
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) || !strings.Contains(response.Body.String(), "request body has an unknown field") {
		t.Fatalf("unknown body field status = %d body=%s", response.Code, response.Body.String())
	}
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", validBody, "create-content", "text/plain")
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) || !strings.Contains(response.Body.String(), "Content-Type must be application/json") {
		t.Fatalf("content type status = %d body=%s", response.Code, response.Body.String())
	}
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", validBody+" {}", "create-two", "application/json")
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) || !strings.Contains(response.Body.String(), "request body must contain exactly one JSON value") {
		t.Fatalf("multiple values status = %d body=%s", response.Code, response.Body.String())
	}
	padded := validBody + strings.Repeat(" ", sessionHTTPMaxBody-len(validBody))
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", padded, "strict-control", "application/json")
	if response.Code != http.StatusOK {
		t.Fatalf("valid exact-limit body rejected: %d %s", response.Code, response.Body.String())
	}
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", padded+" ", "create-large", "application/json")
	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), `"code":"request_too_large"`) || !strings.Contains(response.Body.String(), "request body exceeds 131072 bytes") {
		t.Fatalf("oversize status = %d body=%s", response.Code, response.Body.String())
	}
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions?unexpected=true", service.body(t, "task"), "create-query", "application/json")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("mutation query status = %d body=%s", response.Code, response.Body.String())
	}
	duplicate := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(service.body(t, "task")))
	duplicate.Header.Add("Idempotency-Key", "first")
	duplicate.Header.Add("Idempotency-Key", "second")
	duplicate.Header.Set("Content-Type", "application/json")
	duplicateResponse := httptest.NewRecorder()
	handler.ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != http.StatusBadRequest {
		t.Fatalf("duplicate idempotency status = %d body=%s", duplicateResponse.Code, duplicateResponse.Body.String())
	}
	response = sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		strings.Replace(service.body(t, "unknown-job-field"), `"job":{`, `"job":{"unknown":true,`, 1),
		"create-bad-source", "application/json",
	)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unknown job field status = %d body=%s", response.Code, response.Body.String())
	}

	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", service.body(t, "task"), "create", "application/json")
	if response.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", response.Code, response.Body.String())
	}
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Session.ID == "" || created.Operation.ID == "" {
		t.Fatalf("create response = %+v", created)
	}
	if created.Session.RepositoryFreshnessStatus != "recorded" ||
		len(created.Session.RepositoryFreshness) != 1 ||
		created.Session.RepositoryFreshness[0].Name != "primary" ||
		created.Session.RepositoryFreshness[0].StaleBaseStatus != "not_applicable" {
		t.Fatalf("create response freshness = %+v", created.Session)
	}
	// workspace_base_revision is public evidence, not a host path. Reject the
	// private workspace field exactly so adding public provenance cannot disable this gate.
	if strings.Contains(response.Body.String(), repo) || strings.Contains(response.Body.String(), `"workspace":`) {
		t.Fatalf("create response leaked host data: %s", response.Body.String())
	}
	redacted, err := json.Marshal(struct {
		Operation OperationDTO     `json:"operation"`
		Turn      TurnDTO          `json:"turn"`
		Review    SessionReviewDTO `json:"review"`
	}{
		Operation: publicOperation(session.Operation{ErrorCode: session.CodeInternal, ErrorDetail: "/secret/host/path"}),
		Turn:      publicTurn(session.Turn{ErrorCode: session.CodeInternal, ErrorDetail: "/secret/host/path"}),
		Review:    publicReview(ReviewDossier{GateError: "/secret/host/path"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redacted), "/secret/host/path") {
		t.Fatalf("public error DTO leaked host path: %s", redacted)
	}

	if _, err := service.Store().BindNativeSession(context.Background(), created.Session.ID, "native-secret"); err != nil {
		t.Fatal(err)
	}
	contractSchema := []byte(`{"type":"object"}`)
	contractDigest := sha256.Sum256(contractSchema)
	response = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns", fmt.Sprintf(
		`{"expected_revision":1,"prompt":"secret prompt","output_contract":{"json_schema":%s,"sha256":"%x"}}`,
		contractSchema, contractDigest,
	), "turn", "application/json")
	if response.Code != http.StatusOK {
		t.Fatalf("turn status = %d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "secret prompt") || strings.Contains(response.Body.String(), "turn") && strings.Contains(response.Body.String(), "idempotency") {
		t.Fatalf("turn response leaked private data: %s", response.Body.String())
	}
	var turnResponse sessionMutationTurnResponse
	if err := json.Unmarshal(response.Body.Bytes(), &turnResponse); err != nil {
		t.Fatal(err)
	}
	durableTurn, err := service.Store().GetTurn(context.Background(), created.Session.ID, turnResponse.Turn.ID)
	if err != nil || durableTurn.OutputContract == nil || durableTurn.OutputContract.SHA256 != fmt.Sprintf("%x", contractDigest) {
		t.Fatalf("HTTP output contract was not durable: %+v, err=%v", durableTurn.OutputContract, err)
	}
	if strings.Contains(response.Body.String(), string(contractSchema)) || strings.Contains(response.Body.String(), fmt.Sprintf("%x", contractDigest)) {
		t.Fatalf("turn response exposed output contract: %s", response.Body.String())
	}
	invalidTurn := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":999,"prompt":"stale"}`, "turn-invalid", "application/json",
	)
	if invalidTurn.Code != http.StatusConflict ||
		!strings.Contains(invalidTurn.Body.String(), `"operation_id":"`) ||
		!strings.Contains(invalidTurn.Body.String(), `"code":"revision_conflict"`) {
		t.Fatalf("correlated turn failure status=%d body=%s", invalidTurn.Code, invalidTurn.Body.String())
	}
	operationResponse := sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/operations/"+created.Operation.ID, "", "", "")
	if operationResponse.Code != http.StatusOK {
		t.Fatalf("operation status = %d body=%s", operationResponse.Code, operationResponse.Body.String())
	}
	if strings.Contains(operationResponse.Body.String(), "native-secret") || strings.Contains(operationResponse.Body.String(), "secret prompt") || strings.Contains(operationResponse.Body.String(), "request_hash") || strings.Contains(operationResponse.Body.String(), "result") {
		t.Fatalf("operation response leaked private data: %s", operationResponse.Body.String())
	}
	operationByKey := sessionHTTPTestRequest(
		t, handler, http.MethodGet, "/v1/operations?key=create", "", "", "",
	)
	if operationByKey.Code != http.StatusOK ||
		!strings.Contains(operationByKey.Body.String(), created.Operation.ID) ||
		strings.Contains(operationByKey.Body.String(), "idempotency_key") {
		t.Fatalf("operation-by-key status=%d body=%s", operationByKey.Code, operationByKey.Body.String())
	}
	missingOperation := sessionHTTPTestRequest(
		t, handler, http.MethodGet, "/v1/operations?key=missing-operation", "", "", "",
	)
	if missingOperation.Code != http.StatusNotFound ||
		!strings.Contains(missingOperation.Body.String(), `"code":"operation_not_found"`) ||
		!strings.Contains(missingOperation.Body.String(), `"detail":"operation not found"`) {
		t.Fatalf("missing operation status=%d body=%s", missingOperation.Code, missingOperation.Body.String())
	}
	getResponse := sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", "", "")
	if getResponse.Code != http.StatusOK || strings.Contains(getResponse.Body.String(), repo) || strings.Contains(getResponse.Body.String(), "native-secret") {
		t.Fatalf("session response leaked private data: %d %s", getResponse.Code, getResponse.Body.String())
	}
}

func TestSessionHTTPPublishRequiresMutationHeadersAndNoQuery(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	path := "/v1/sessions/missing/reviews/missing/publish"
	requestBody, err := json.Marshal(workerproto.PublishRequest{
		AuthorizationRef: "approved", CandidateHead: strings.Repeat("a", 40), CandidateTree: strings.Repeat("b", 40),
		Branch: "coop/fix", BaseBranch: "main", Title: "Fix", Body: "Reviewed work",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, contentType string
	}{
		{"unexpected query", path + "?unexpected=1", "application/json"},
		{"wrong media type", path, "text/plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := sessionHTTPTestRequest(t, handler, http.MethodPost, tc.path, string(requestBody), "publish", tc.contentType)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("publication preflight = %d %s", response.Code, response.Body.String())
			}
		})
	}
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(requestBody))
	request.Header.Add("Idempotency-Key", "first")
	request.Header.Add("Idempotency-Key", "second")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("duplicate publication key = %d %s", response.Code, response.Body.String())
	}
	valid := sessionHTTPTestRequest(t, handler, http.MethodPost, path, string(requestBody), "publish-valid", "application/json")
	if valid.Code == http.StatusBadRequest {
		t.Fatalf("valid publication headers were rejected before session lookup: %d %s", valid.Code, valid.Body.String())
	}
}

// The workspace and checkpoint mutations get the same preflight as every other JSON mutation: one
// Idempotency-Key, an application/json body and no query string. The restore route is not here;
// its body is the checkpoint bundle and it checks that media type itself.
func TestSessionHTTPWorkspaceAndCheckpointRequireMutationHeadersAndNoQuery(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	for _, route := range []struct{ path, body string }{
		{"/v1/sessions/missing/workspace", `{"expected_revision":1,"task":{"offer_ref":"record:task_offer:preflight","title":"Preflight","prompt":"Check the headers.","success_checks":["headers checked"],"authority_limits":[],"source_refs":[]}}`},
		{"/v1/sessions/missing/checkpoint", `{"session_ref":"missing","expected_revision":1,"placement_generation":1,"repository_ref":"repository"}`},
	} {
		for _, tc := range []struct{ name, path, contentType, want string }{
			{"unexpected query", route.path + "?unexpected=1", "application/json", "unknown query parameter"},
			{"wrong media type", route.path, "text/plain", "Content-Type must be application/json"},
		} {
			t.Run(route.path+" "+tc.name, func(t *testing.T) {
				response := sessionHTTPTestRequest(t, handler, http.MethodPost, tc.path, route.body, "preflight", tc.contentType)
				if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), tc.want) {
					t.Fatalf("preflight = %d %s, want 400 %q", response.Code, response.Body.String(), tc.want)
				}
			})
		}
		request := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(route.body))
		request.Header.Add("Idempotency-Key", "first")
		request.Header.Add("Idempotency-Key", "second")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "Idempotency-Key must be specified once") {
			t.Fatalf("%s duplicate key = %d %s", route.path, response.Code, response.Body.String())
		}
		valid := sessionHTTPTestRequest(t, handler, http.MethodPost, route.path, route.body, "preflight-valid", "application/json")
		if valid.Code == http.StatusBadRequest {
			t.Fatalf("%s valid headers were rejected before session lookup: %d %s", route.path, valid.Code, valid.Body.String())
		}
	}
}

// A create hashes its job in canonical (sorted-key) form. The fence hashed the job as sent, so a
// controller that marshals its job from a struct could not fence its own create: the fence after
// an accepted create, and the create after a fence, both answered idempotency_conflict.
func TestSessionHTTPCreateFenceMatchesWhateverOrderTheJobKeysCameIn(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	structOrder := func(task string) string {
		req := service.request(t, task)
		job, err := workerproto.DecodeJobSpec(req.Job)
		if err != nil {
			t.Fatal(err)
		}
		if req.Job, err = json.Marshal(job); err != nil {
			t.Fatal(err)
		}
		canonical, err := job.CanonicalDocument()
		if err != nil || bytes.Equal(canonical, req.Job) {
			t.Fatalf("struct order is the canonical order, so this test proves nothing: %v", err)
		}
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	created := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", service.body(t, "accepted"), "accepted-create", "application/json")
	if created.Code != http.StatusOK {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	fence := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/operations/fence",
		`{"method":"CreateRemoteSession","request":`+structOrder("accepted")+`}`, "accepted-create", "application/json")
	if fence.Code != http.StatusOK || !strings.Contains(fence.Body.String(), `"state":"succeeded"`) {
		t.Fatalf("fence after an accepted create = %d %s", fence.Code, fence.Body.String())
	}

	fence = sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/operations/fence",
		`{"method":"CreateRemoteSession","request":`+structOrder("stopped")+`}`, "stopped-create", "application/json")
	if fence.Code != http.StatusOK || !strings.Contains(fence.Body.String(), `"error_code":"operation_fenced"`) {
		t.Fatalf("fence before the create = %d %s", fence.Code, fence.Body.String())
	}
	stale := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", structOrder("stopped"), "stopped-create", "application/json")
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), `"code":"operation_fenced"`) {
		t.Fatalf("create after a fence = %d %s", stale.Code, stale.Body.String())
	}
}

func TestSessionHTTPListContinuesAfterTheLastSessionSeen(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	for _, task := range []string{"first", "second"} {
		if created := sessionHTTPTestRequest(t, handler, http.MethodPost, "/v1/sessions", service.body(t, task), task, "application/json"); created.Code != http.StatusOK {
			t.Fatalf("create %s = %d %s", task, created.Code, created.Body.String())
		}
	}
	list := func(query string) (int, []SessionDTO) {
		response := sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/sessions"+query, "", "", "")
		var page []SessionDTO
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return response.Code, page
	}
	code, first := list("?limit=1")
	if code != http.StatusOK || len(first) != 1 || first[0].ExternalRef != "first" {
		t.Fatalf("first page = %d %+v", code, first)
	}
	code, second := list("?limit=1&after=" + first[0].ID)
	if code != http.StatusOK || len(second) != 1 || second[0].ExternalRef != "second" {
		t.Fatalf("second page = %d %+v", code, second)
	}
	if code, rest := list("?after=" + second[0].ID); code != http.StatusOK || len(rest) != 0 {
		t.Fatalf("page after the last session = %d %+v", code, rest)
	}
	if code, _ := list("?after=no-such-session"); code != http.StatusBadRequest {
		t.Fatalf("unknown cursor = %d, want 400", code)
	}
}

// Responder records remote mutation intent before the socket send. If Stop
// wins in that gap, the owner-only fence must occupy the exact Coop operation
// key without creating the session or model turn it is trying to stop.
func TestSessionHTTPOperationFenceLinearizesStopAgainstAdmission(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)

	createBody := `{"method":"CreateRemoteSession","request":` + service.body(t, "stopped-before-send") + `}`
	fencedCreate := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence", createBody,
		"fenced-http-create", "application/json",
	)
	if fencedCreate.Code != http.StatusOK ||
		!strings.Contains(fencedCreate.Body.String(), `"method":"CreateRemoteSession"`) ||
		!strings.Contains(fencedCreate.Body.String(), `"state":"failed"`) ||
		!strings.Contains(fencedCreate.Body.String(), `"error_code":"operation_fenced"`) {
		t.Fatalf("fenced create = %d %s", fencedCreate.Code, fencedCreate.Body.String())
	}
	staleCreate := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		service.body(t, "stopped-before-send"),
		"fenced-http-create", "application/json",
	)
	if staleCreate.Code != http.StatusConflict ||
		!strings.Contains(staleCreate.Body.String(), `"code":"operation_fenced"`) {
		t.Fatalf("create after fence = %d %s", staleCreate.Code, staleCreate.Body.String())
	}

	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		service.body(t, "turn-fence-owner"),
		"turn-fence-session", "application/json",
	)
	if createdResponse.Code != http.StatusOK {
		t.Fatalf("create turn-fence session = %d %s", createdResponse.Code, createdResponse.Body.String())
	}
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	winningCreate := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence",
		`{"method":"CreateRemoteSession","request":`+service.body(t, "turn-fence-owner")+`}`,
		"turn-fence-session", "application/json",
	)
	if winningCreate.Code != http.StatusOK ||
		!strings.Contains(winningCreate.Body.String(), `"state":"succeeded"`) ||
		!strings.Contains(winningCreate.Body.String(), `"resource_type":"session"`) ||
		!strings.Contains(winningCreate.Body.String(), created.Session.ID) {
		t.Fatalf("winning create fence = %d %s", winningCreate.Code, winningCreate.Body.String())
	}
	turnRequest := fmt.Sprintf(
		`{"method":"SubmitTurn","request":{"session_id":%q,"expected_revision":%d,"prompt":"stopped prompt"}}`,
		created.Session.ID, created.Session.Revision,
	)
	fencedTurn := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence", turnRequest,
		"fenced-http-turn", "application/json",
	)
	if fencedTurn.Code != http.StatusOK ||
		!strings.Contains(fencedTurn.Body.String(), `"method":"SubmitTurn"`) ||
		!strings.Contains(fencedTurn.Body.String(), `"state":"failed"`) {
		t.Fatalf("fenced turn = %d %s", fencedTurn.Code, fencedTurn.Body.String())
	}
	staleTurn := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		fmt.Sprintf(`{"expected_revision":%d,"prompt":"stopped prompt"}`, created.Session.Revision),
		"fenced-http-turn", "application/json",
	)
	if staleTurn.Code != http.StatusConflict ||
		!strings.Contains(staleTurn.Body.String(), `"code":"operation_fenced"`) {
		t.Fatalf("turn after fence = %d %s", staleTurn.Code, staleTurn.Body.String())
	}
	turns, err := service.Store().ListTurns(context.Background(), created.Session.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("turns after HTTP fence = %+v", turns)
	}

	winningBody := fmt.Sprintf(`{"expected_revision":%d,"prompt":"admitted first"}`, created.Session.Revision)
	winning := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		winningBody, "winning-http-turn", "application/json",
	)
	if winning.Code != http.StatusOK {
		t.Fatalf("winning turn = %d %s", winning.Code, winning.Body.String())
	}
	winningFenceBody := fmt.Sprintf(
		`{"method":"SubmitTurn","request":{"session_id":%q,"expected_revision":%d,"prompt":"admitted first"}}`,
		created.Session.ID, created.Session.Revision,
	)
	winningFence := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence", winningFenceBody,
		"winning-http-turn", "application/json",
	)
	if winningFence.Code != http.StatusOK ||
		!strings.Contains(winningFence.Body.String(), `"state":"succeeded"`) ||
		!strings.Contains(winningFence.Body.String(), `"resource_type":"turn"`) {
		t.Fatalf("winning fence = %d %s", winningFence.Code, winningFence.Body.String())
	}
}

func TestSessionHTTPTurnBindingIsPrivateAndBoundToTheExactTurn(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)

	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		service.body(t, "turn-bound-authority"),
		"turn-binding-session", "application/json",
	)
	if createdResponse.Code != http.StatusOK {
		t.Fatalf("create session = %d %s", createdResponse.Code, createdResponse.Body.String())
	}
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	binding := session.ControllerTools{
		Endpoint: "https://other-product.example/tenant/tools",
		Token:    strings.Repeat("t", 48),
	}
	body := fmt.Sprintf(
		`{"expected_revision":%d,"prompt":"bound turn","controller_tools":{"endpoint":%q,"token":%q}}`,
		created.Session.Revision, binding.Endpoint, binding.Token,
	)
	submitted := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		body, "turn-binding-submit", "application/json",
	)
	wantDigest := session.ControllerToolsDigest(&binding)
	if submitted.Code != http.StatusOK ||
		!strings.Contains(submitted.Body.String(), `"controller_tools_digest":"`+wantDigest+`"`) ||
		strings.Contains(submitted.Body.String(), binding.Token) ||
		strings.Contains(submitted.Body.String(), `"controller_tools"`) {
		t.Fatalf("submit turn binding response = %d %s", submitted.Code, submitted.Body.String())
	}
	var turnResponse sessionMutationTurnResponse
	if err := json.Unmarshal(submitted.Body.Bytes(), &turnResponse); err != nil {
		t.Fatal(err)
	}
	get := sessionHTTPTestRequest(
		t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/turns/"+turnResponse.Turn.ID,
		"", "", "",
	)
	if get.Code != http.StatusOK ||
		!strings.Contains(get.Body.String(), `"controller_tools_digest":"`+wantDigest+`"`) ||
		strings.Contains(get.Body.String(), binding.Token) ||
		strings.Contains(get.Body.String(), `"controller_tools"`) {
		t.Fatalf("get turn binding response = %d %s", get.Code, get.Body.String())
	}
	fenceBody := fmt.Sprintf(
		`{"method":"SubmitTurn","request":{"session_id":%q,"expected_revision":%d,"prompt":"bound turn","controller_tools":{"endpoint":%q,"token":%q}}}`,
		created.Session.ID, created.Session.Revision, binding.Endpoint, binding.Token,
	)
	fenced := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence", fenceBody,
		"turn-binding-submit", "application/json",
	)
	if fenced.Code != http.StatusOK ||
		!strings.Contains(fenced.Body.String(), `"resource_type":"turn"`) ||
		!strings.Contains(fenced.Body.String(), turnResponse.Turn.ID) ||
		strings.Contains(fenced.Body.String(), binding.Token) {
		t.Fatalf("fence turn binding response = %d %s", fenced.Code, fenced.Body.String())
	}

	malformed := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		fmt.Sprintf(`{"expected_revision":%d,"prompt":"bad binding","controller_tools":{"endpoint":"http://localhost/v1/state-tools/mcp","token":%q}}`, created.Session.Revision, binding.Token),
		"turn-binding-invalid", "application/json",
	)
	if malformed.Code != http.StatusBadRequest || !strings.Contains(malformed.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("malformed turn binding = %d %s", malformed.Code, malformed.Body.String())
	}
	// An unknown field can carry a bearer token, so every route that takes one refuses it and keeps nothing.
	for _, test := range []struct{ path, body string }{
		{"/v1/sessions/" + created.Session.ID + "/turns", strings.ReplaceAll(body, "controller_tools", "unknown_binding")},
		{"/v1/operations/fence", strings.ReplaceAll(fenceBody, "controller_tools", "unknown_binding")},
		{"/v1/sessions", strings.TrimSuffix(service.body(t, "unknown-binding"), "}") + `,"unknown_binding":{"endpoint":"https://controller.example/mcp","token":"` + binding.Token + `"}}`},
	} {
		response := sessionHTTPTestRequest(t, handler, http.MethodPost, test.path, test.body, "unknown-binding", "application/json")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("unknown field accepted at %s: %d %s", test.path, response.Code, response.Body.String())
		}
	}
	if rows, err := service.ListSessions(context.Background(), "", 10); err != nil || len(rows) != 1 {
		t.Fatalf("a refused create wrote sessions: %v, %v", rows, err)
	}
}

func TestSemanticCandidateIsAcceptedEndToEndByExactDigest(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	ctx := context.Background()
	sess, err := service.Store().CreateSession(ctx, "semantic-http-session", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest, Target: "codex:model"})
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object"}`)
	schemaDigest := sha256.Sum256(schema)
	_, err = service.Store().SubmitTurn(ctx, "semantic-http-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "answer",
		OutputContract: &session.OutputContract{
			JSONSchema: schema, SHA256: hex.EncodeToString(schemaDigest[:]),
			RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, ok, err := service.Store().LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease = %+v, ok=%v, err=%v", turn, ok, err)
	}
	if _, err := service.Store().MarkTurnSendIntent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().MarkTurnSent(ctx, sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	message := `{"reply":"accepted"}`
	messageDigest := sha256.Sum256([]byte(message))
	staged, err := service.Store().StageTurnCandidate(ctx, session.StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: message,
		SHA256: hex.EncodeToString(messageDigest[:]), Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	get := sessionHTTPTestRequest(t, handler, http.MethodGet,
		"/v1/sessions/"+sess.ID+"/turns/"+turn.ID, "", "", "")
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"state":"awaiting_validation"`) ||
		!strings.Contains(get.Body.String(), `"candidate"`) || strings.Contains(get.Body.String(), `"assistant_message"`) {
		t.Fatalf("candidate GET = %d %s", get.Code, get.Body.String())
	}
	body := fmt.Sprintf(`{"candidate_sha256":%q,"verdict":"accept"}`, staged.Candidate.SHA256)
	accepted := sessionHTTPTestRequest(t, handler, http.MethodPost,
		"/v1/sessions/"+sess.ID+"/turns/"+turn.ID+"/validation", body, "accept-candidate", "application/json")
	if accepted.Code != http.StatusOK || !strings.Contains(accepted.Body.String(), `"state":"completed"`) ||
		!strings.Contains(accepted.Body.String(), `"assistant_message":"{\"reply\":\"accepted\"}"`) ||
		!strings.Contains(accepted.Body.String(), `"validation_receipt":"validation_`) ||
		strings.Contains(accepted.Body.String(), `"candidate":`) {
		t.Fatalf("candidate acceptance = %d %s", accepted.Code, accepted.Body.String())
	}
	// A transport retry after Coop committed the receipt returns the same
	// accepted turn instead of turning a successful decision into a conflict.
	retry := sessionHTTPTestRequest(t, handler, http.MethodPost,
		"/v1/sessions/"+sess.ID+"/turns/"+turn.ID+"/validation", body, "accept-candidate", "application/json")
	if retry.Code != http.StatusOK || !strings.Contains(retry.Body.String(), `"validation_receipt":"validation_`) ||
		strings.Contains(retry.Body.String(), `"candidate":`) {
		t.Fatalf("candidate acceptance retry = %d %s", retry.Code, retry.Body.String())
	}
}

func TestSemanticCandidateCleanupFailureHasCorrelatedRetryGuidance(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &httpTestSessionRunner{}
	var logs bytes.Buffer
	service := newSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	}, repo)
	defer service.Stop()
	sess, turn, _ := stageAwaitingValidationTurn(t, service, "http_cleanup_failure")
	runner.reapErr = fmt.Errorf("runtime inventory under %s is unavailable", service.stateRoot)
	handler := NewHTTPHandler(service.Service)
	body := fmt.Sprintf(`{"candidate_sha256":%q,"verdict":"accept"}`, turn.Candidate.SHA256)

	request := func(key string) (*httptest.ResponseRecorder, string) {
		response := sessionHTTPTestRequest(t, handler, http.MethodPost,
			"/v1/sessions/"+sess.ID+"/turns/"+turn.ID+"/validation",
			body, key, "application/json")
		var decoded struct {
			Error struct {
				Code        string `json:"code"`
				Detail      string `json:"detail"`
				OperationID string `json:"operation_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusServiceUnavailable ||
			decoded.Error.Code != string(sessionACPCleanupError) ||
			decoded.Error.Detail != "session runtime cleanup is temporarily unavailable" ||
			decoded.Error.OperationID == "" || strings.Contains(response.Body.String(), service.stateRoot) {
			t.Fatalf("cleanup response = %d %s", response.Code, response.Body.String())
		}
		return response, decoded.Error.OperationID
	}

	_, operationID := request("accept-before-runtime-cleanup")
	if runner.reapCalls != 1 {
		t.Fatalf("initial cleanup calls = %d, want 1", runner.reapCalls)
	}
	if !strings.Contains(logs.String(), operationID) || !strings.Contains(logs.String(), "<state-root>") ||
		strings.Contains(logs.String(), service.stateRoot) {
		t.Fatalf("cleanup diagnostic was not correlated and sanitized: %s", logs.String())
	}
	operation := sessionHTTPTestRequest(t, handler, http.MethodGet,
		"/v1/operations/"+operationID, "", "", "")
	if operation.Code != http.StatusOK ||
		!strings.Contains(operation.Body.String(), `"error_code":"session_cleanup_error"`) ||
		!strings.Contains(operation.Body.String(), `"error_detail":"session runtime cleanup is temporarily unavailable"`) ||
		strings.Contains(operation.Body.String(), service.stateRoot) {
		t.Fatalf("cleanup operation projection = %d %s", operation.Code, operation.Body.String())
	}

	runner.reapErr = nil
	_, replayOperationID := request("accept-before-runtime-cleanup")
	if replayOperationID != operationID || runner.reapCalls != 1 {
		t.Fatalf("failed decision replay = operation %q calls %d; want %q and 1",
			replayOperationID, runner.reapCalls, operationID)
	}
	recovered := sessionHTTPTestRequest(t, handler, http.MethodPost,
		"/v1/sessions/"+sess.ID+"/turns/"+turn.ID+"/validation",
		body, "accept-after-runtime-cleanup", "application/json")
	if recovered.Code != http.StatusOK || !strings.Contains(recovered.Body.String(), `"state":"completed"`) ||
		runner.reapCalls != 2 {
		t.Fatalf("candidate recovery = %d %s calls=%d", recovered.Code, recovered.Body.String(), runner.reapCalls)
	}
}

func TestRepositoryUnavailableIsPublicAndRetryable(t *testing.T) {
	code, status, detail := sessionHTTPError(&session.Error{
		Code:   session.ErrorCode("repository_unavailable"),
		Detail: "workspace preparation could not refresh the configured blitz-core repository from origin/master; no model session was created",
	})
	if code != "repository_unavailable" || status != http.StatusServiceUnavailable ||
		!strings.Contains(detail, "blitz-core") {
		t.Fatalf("repository error = code %q status %d detail %q", code, status, detail)
	}
}

func TestSessionCleanupUnavailableIsPublicAndRetryable(t *testing.T) {
	code, status, detail := sessionHTTPError(&session.Error{
		Code: sessionACPCleanupError, Detail: "runtime cleanup failed: /secret/runtime/path",
	})
	if code != string(sessionACPCleanupError) || status != http.StatusServiceUnavailable ||
		detail != "session runtime cleanup is temporarily unavailable" || strings.Contains(detail, "/secret/") {
		t.Fatalf("cleanup error = code %q status %d detail %q", code, status, detail)
	}
}

func TestSessionHTTPAsyncCreateReturnsOperationAndCoalescesReplay(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	service, _ := newHTTPTestSessionService(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	service.testBeforeCreatePin = func() error {
		close(entered)
		<-release
		return nil
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)

	requestAsync := func(key string, payload CreateRemoteSessionRequest) *httptest.ResponseRecorder {
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(
			http.MethodPost, "http://unix/v1/sessions",
			bytes.NewReader(body),
		)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		request.Header.Set("Prefer", "wait=1, RESPOND-ASYNC")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	create := service.request(t, "cold-session")
	response := requestAsync("async-http-create", create)
	if response.Code != http.StatusAccepted {
		t.Fatalf("async create status=%d body=%s", response.Code, response.Body.String())
	}
	var admitted sessionAsyncOperationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &admitted); err != nil {
		t.Fatal(err)
	}
	if admitted.Operation.ID == "" || admitted.Operation.State != session.OperationRunning {
		t.Fatalf("async create response = %+v", admitted)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("asynchronous create did not begin")
	}
	replay := requestAsync("async-http-create", create)
	var replayed sessionAsyncOperationResponse
	if replay.Code != http.StatusAccepted || json.Unmarshal(replay.Body.Bytes(), &replayed) != nil ||
		replayed.Operation.ID != admitted.Operation.ID {
		t.Fatalf("async replay status=%d body=%s", replay.Code, replay.Body.String())
	}
	close(release)
	var operation OperationDTO
	waitForSessionTest(t, func() bool {
		got := sessionHTTPTestRequest(
			t, handler, http.MethodGet, "/v1/operations/"+admitted.Operation.ID, "", "", "",
		)
		if got.Code != http.StatusOK {
			return false
		}
		if err := json.Unmarshal(got.Body.Bytes(), &operation); err != nil {
			t.Fatal(err)
		}
		return sessionOperationReached(t, session.Operation{
			ID: operation.ID, State: operation.State,
			ErrorCode: operation.ErrorCode, ErrorDetail: operation.ErrorDetail,
		}, session.OperationSucceeded)
	})
	if operation.ResourceType != "session" || operation.ResourceID == "" {
		t.Fatalf("completed async operation = %+v", operation)
	}

	invalid := jobRequest(t, emptyWorkerJob(), "invalid-offline-binding")
	invalid.ControllerTools = &session.ControllerTools{Endpoint: "https://controller.example/v1/state-tools/mcp", Token: strings.Repeat("b", 48)}
	failure := requestAsync("async-http-invalid", invalid)
	if failure.Code != http.StatusBadRequest ||
		!strings.Contains(failure.Body.String(), `"operation_id":"`) ||
		!strings.Contains(failure.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("correlated failure status=%d body=%s", failure.Code, failure.Body.String())
	}
}

// A field on the durable session record stays invisible to API clients until the hand-written
// DTO carries it too, so this reads the binding back off the RESPONSE BYTES rather than through
// the DTO type it would otherwise compile against.
func TestSessionHTTPPublishesTheGenericSourceBindingThroughCreateAndReview(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	seed, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("branch", "-M", "main")
	remote := filepath.Join(t.TempDir(), "remote.git")
	runGitTest(t, "", "init", "-q", "--bare", remote)
	git("remote", "add", "origin", remote)
	git("push", "-q", "-u", "origin", "main")
	mergeBase := gitOut(seed, "rev-parse", "HEAD")
	git("checkout", "-qb", "pull-514")
	if err := os.WriteFile(filepath.Join(seed, "pull.txt"), []byte("pull request\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "pull.txt")
	git("commit", "-qm", "pull request")
	pullHead := gitOut(seed, "rev-parse", "HEAD")
	git("push", "-q", "origin", "HEAD:refs/pull/514/head")
	git("checkout", "-q", "main")
	git("commit", "-q", "--allow-empty", "-m", "base advanced")
	git("push", "-q", "origin", "main")
	baseHead := gitOut(seed, "rev-parse", "HEAD")

	checkout := filepath.Join(t.TempDir(), "checkout")
	runGitTest(t, "", "clone", "-q", "-b", "main", remote, checkout)
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), seed, nil)
	service.Job.Limits.MaxPatchBytes = 1024
	service.pullSource(t, seed, 514, pullHead, gitOut(seed, "rev-parse", "main"), gitOut(seed, "merge-base", "main", pullHead))
	service.reviewGate = ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: true, Passed: true}, nil
	})
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	create := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		service.body(t, "test:pull-request"),
		"create-pull-http", "application/json",
	)
	if create.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
	}
	wireSource := func(body []byte, path ...string) map[string]any {
		t.Helper()
		var document map[string]any
		if err := json.Unmarshal(body, &document); err != nil {
			t.Fatal(err)
		}
		cursor := document
		for _, key := range path {
			next, ok := cursor[key].(map[string]any)
			if !ok {
				t.Fatalf("response has no %v: %s", path, body)
			}
			cursor = next
		}
		return cursor
	}
	binding := wireSource(create.Body.Bytes(), "session", "source")
	if binding["version"] != float64(1) || binding["kind"] != "pull_request" ||
		binding["remote_identity"] != "origin" || binding["default_ref"] != "refs/heads/main" ||
		binding["default_commit"] != baseHead || binding["selected_ref"] != "refs/pull/514/head" ||
		binding["selected_commit"] != pullHead || binding["base_commit"] != mergeBase ||
		binding["pull_request_number"] != float64(514) ||
		binding["pull_request_expected_head"] != pullHead ||
		binding["admitted_tree"] == nil || binding["resolved_at"] == nil {
		t.Fatalf("created source binding on the wire = %v", binding)
	}
	requested, _ := binding["requested"].(map[string]any)
	if requested["kind"] != "pull_request" || requested["number"] != float64(514) {
		t.Fatalf("normalized request on the wire = %v", requested)
	}

	var created sessionMutationSessionResponse
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Session.BaseCommit != mergeBase || len(created.Session.RepositoryFreshness) != 2 ||
		created.Session.RepositoryFreshness[0].Name != "primary" ||
		created.Session.RepositoryFreshness[0].ResolvedRevision != baseHead ||
		created.Session.RepositoryFreshness[0].WorkspaceBaseRevision != mergeBase ||
		created.Session.RepositoryFreshness[1].Name != "source" ||
		created.Session.RepositoryFreshness[1].ResolvedRevision != pullHead {
		t.Fatalf("created source freshness = %+v", created.Session)
	}

	changes := sessionHTTPTestRequest(t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/changes", "", "", "")
	if changes.Code != http.StatusOK {
		t.Fatalf("changes status=%d body=%s", changes.Code, changes.Body.String())
	}
	var changesDocument map[string]any
	if err := json.Unmarshal(changes.Body.Bytes(), &changesDocument); err != nil {
		t.Fatal(err)
	}
	if changesDocument["admitted_source_tree"] != binding["admitted_tree"] {
		t.Fatalf("admitted_source_tree on the wire = %v, want %v",
			changesDocument["admitted_source_tree"], binding["admitted_tree"])
	}

	const pageSize = 32
	var whole SessionChangesDTO
	if err := json.Unmarshal(changes.Body.Bytes(), &whole); err != nil {
		t.Fatal(err)
	}
	if whole.Truncated || len(whole.Patch) <= 2*pageSize || whole.PatchBytes != int64(len(whole.Patch)) {
		t.Fatalf("fixture needs complete multi-page patch: %+v", whole)
	}
	digest := sha256.Sum256(whole.Patch)
	if whole.PatchDigest != hex.EncodeToString(digest[:]) {
		t.Fatal("patch digest differs from bytes")
	}
	page := func(offset int64, limit int) SessionChangesDTO {
		t.Helper()
		path := fmt.Sprintf("/v1/sessions/%s/changes?patch_offset=%d&patch_limit=%d", created.Session.ID, offset, limit)
		response := sessionHTTPTestRequest(t, handler, http.MethodGet, path, "", "", "")
		if response.Code != http.StatusOK {
			t.Fatalf("page status=%d body=%s", response.Code, response.Body.String())
		}
		var got SessionChangesDTO
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := page(0, pageSize)
	second := page(first.PatchNextOffset, pageSize)
	if first.PatchOffset != 0 || first.PatchNextOffset != pageSize || !first.PatchHasMore || !first.Truncated || second.PatchOffset != pageSize || second.PatchNextOffset != 2*pageSize || !second.PatchHasMore || !second.Truncated || !bytes.Equal(first.Patch, whole.Patch[:pageSize]) || !bytes.Equal(second.Patch, whole.Patch[pageSize:2*pageSize]) {
		t.Fatalf("page bytes/offsets: first=%+v second=%+v", first, second)
	}
	maximum := page(0, 1024)
	if maximum.Truncated || maximum.PatchHasMore || !bytes.Equal(maximum.Patch, whole.Patch) {
		t.Fatalf("max page lost bytes: %+v", maximum)
	}
	for _, got := range []SessionChangesDTO{first, second, maximum} {
		if got.PatchDigest != whole.PatchDigest || got.PatchBytes != whole.PatchBytes || got.AdmittedSourceTree != whole.AdmittedSourceTree || got.BaseCommit != whole.BaseCommit || got.ForkHead != whole.ForkHead {
			t.Fatalf("paging changed identity: %+v whole=%+v", got, whole)
		}
	}
	for _, query := range []string{"patch_offset=-1&patch_limit=32", "patch_offset=1", "patch_limit=0", "patch_limit=1025"} {
		response := sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/sessions/"+created.Session.ID+"/changes?"+query, "", "", "")
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
			t.Fatalf("invalid page %q = %d %s", query, response.Code, response.Body.String())
		}
	}

	review := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/review",
		fmt.Sprintf(`{"expected_revision":%d}`, created.Session.Revision),
		"review-pull-http", "application/json",
	)
	if review.Code != http.StatusOK {
		op, _ := service.Store().GetOperation(context.Background(), "review-pull-http")
		t.Fatalf("review status=%d body=%s operation error=%s: %s", review.Code, review.Body.String(), op.ErrorCode, op.ErrorDetail)
	}
	reviewed := wireSource(review.Body.Bytes(), "review", "source")
	if reviewed["kind"] != "pull_request" || reviewed["selected_commit"] != pullHead ||
		reviewed["pull_request_number"] != float64(514) {
		t.Fatalf("reviewed source binding on the wire = %v", reviewed)
	}
}

func TestSessionHTTPRouteWiring(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	post := func(path, body, key string) *httptest.ResponseRecorder {
		return sessionHTTPTestRequest(t, handler, http.MethodPost, path, body, key, "application/json")
	}
	get := func(path string) *httptest.ResponseRecorder {
		return sessionHTTPTestRequest(t, handler, http.MethodGet, path, "", "", "")
	}

	createdResponse := post("/v1/sessions", service.body(t, "routes"), "route-create")
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	sessionID := created.Session.ID
	if response := get("/v1/sessions"); response.Code != http.StatusOK {
		t.Fatalf("list sessions status = %d body=%s", response.Code, response.Body.String())
	}
	if response := get("/v1/sessions/" + sessionID); response.Code != http.StatusOK {
		t.Fatalf("get session status = %d body=%s", response.Code, response.Body.String())
	}
	workspaceResponse := post(
		"/v1/sessions/"+sessionID+"/workspace",
		`{"expected_revision":1,"task":{"offer_ref":"record:task_offer:routes","title":"Route task","prompt":"Exercise every route.","success_checks":["route passes"],"authority_limits":[],"source_refs":[]}}`,
		"route-workspace",
	)
	if workspaceResponse.Code != http.StatusOK {
		t.Fatalf("workspace status = %d body=%s", workspaceResponse.Code, workspaceResponse.Body.String())
	}
	var workspace sessionMutationSessionResponse
	if err := json.Unmarshal(workspaceResponse.Body.Bytes(), &workspace); err != nil ||
		workspace.Session.WorkspaceTask == nil || workspace.Session.Revision != 2 {
		t.Fatalf("workspace response = %+v, err=%v", workspace, err)
	}

	turnResponse := post("/v1/sessions/"+sessionID+"/turns", `{"expected_revision":2,"prompt":"queued"}`, "route-turn")
	var turnCreated sessionMutationTurnResponse
	if err := json.Unmarshal(turnResponse.Body.Bytes(), &turnCreated); err != nil {
		t.Fatal(err)
	}
	turnID := turnCreated.Turn.ID
	if response := get("/v1/sessions/" + sessionID + "/turns"); response.Code != http.StatusOK {
		t.Fatalf("list turns status = %d body=%s", response.Code, response.Body.String())
	}
	if response := get("/v1/sessions/" + sessionID + "/turns/" + turnID); response.Code != http.StatusOK {
		t.Fatalf("get turn status = %d body=%s", response.Code, response.Body.String())
	}
	if response := get("/v1/sessions/" + sessionID + "/events?after=0&limit=20"); response.Code != http.StatusOK {
		t.Fatalf("list events status = %d body=%s", response.Code, response.Body.String())
	}

	cancelResponse := post("/v1/sessions/"+sessionID+"/turns/"+turnID+"/cancel", `{"expected_revision":2}`, "route-cancel")
	if cancelResponse.Code != http.StatusOK {
		t.Fatalf("cancel status = %d body=%s", cancelResponse.Code, cancelResponse.Body.String())
	}
	budgetResponse := post("/v1/sessions/"+sessionID+"/budget", `{"expected_revision":3,"additional_turns":1}`, "route-budget")
	if budgetResponse.Code != http.StatusOK {
		t.Fatalf("budget status = %d body=%s", budgetResponse.Code, budgetResponse.Body.String())
	}
	if response := get("/v1/sessions/" + sessionID + "/changes"); response.Code != http.StatusOK {
		t.Fatalf("changes status = %d body=%s", response.Code, response.Body.String())
	}
	reviewResponse := post("/v1/sessions/"+sessionID+"/review", `{"expected_revision":4}`, "route-review")
	if reviewResponse.Code != http.StatusOK {
		t.Fatalf("review status = %d body=%s", reviewResponse.Code, reviewResponse.Body.String())
	}
	closeResponse := post("/v1/sessions/"+sessionID+"/close", `{"expected_revision":4}`, "route-close")
	if closeResponse.Code != http.StatusOK {
		t.Fatalf("close status = %d body=%s", closeResponse.Code, closeResponse.Body.String())
	}
	var closed sessionMutationSessionResponse
	if err := json.Unmarshal(closeResponse.Body.Bytes(), &closed); err != nil {
		t.Fatal(err)
	}
	planResponse := post("/v1/sessions/"+sessionID+"/discard-plan", `{"expected_revision":5}`, "route-plan")
	if planResponse.Code != http.StatusOK {
		t.Fatalf("discard plan status = %d body=%s", planResponse.Code, planResponse.Body.String())
	}
	var planned sessionMutationPlanResponse
	if err := json.Unmarshal(planResponse.Body.Bytes(), &planned); err != nil {
		t.Fatal(err)
	}
	if planned.Plan.OperationID == "" || planned.Plan.Plan.Workspace.Branch == "" {
		t.Fatalf("discard plan = %+v", planned)
	}
	discardResponse := post("/v1/sessions/"+sessionID+"/discard", fmt.Sprintf(`{"plan_operation_id":%q}`, planned.Plan.OperationID), "route-discard")
	if discardResponse.Code != http.StatusOK {
		t.Fatalf("discard status = %d body=%s", discardResponse.Code, discardResponse.Body.String())
	}
	// A discarded session's workspace is gone: reading its changes names the discard, not the
	// internal generation check that would otherwise refuse first.
	for _, path := range []string{"/changes", "/changes?patch_offset=0&patch_limit=32"} {
		discarded := get("/v1/sessions/" + sessionID + path)
		var body sessionHTTPErrorResponse
		if err := json.Unmarshal(discarded.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if discarded.Code != http.StatusConflict || body.Error.Code != string(session.CodeInvalidSessionState) ||
			body.Error.Detail != "session was discarded; its workspace and changes no longer exist" {
			t.Fatalf("changes%s after discard = %d %+v", path, discarded.Code, body.Error)
		}
	}
}

func TestSessionHTTPGeneratedArtifactIsSeparateFromTurnJSON(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions", service.body(t, "image"),
		"image-create", "application/json",
	)
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	turnResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":1,"prompt":"draw"}`, "image-turn", "application/json",
	)
	var submitted sessionMutationTurnResponse
	if err := json.Unmarshal(turnResponse.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	turn, found, err := service.store.LeaseNextTurn(context.Background(), created.Session.ID)
	if err != nil || !found {
		t.Fatalf("lease generated-image turn = %+v, %v, %v", turn, found, err)
	}
	if _, err := service.store.MarkTurnSendIntent(context.Background(), created.Session.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.MarkTurnSent(context.Background(), created.Session.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	data := []byte("\x89PNG\r\n\x1a\nchart")
	digest := sha256.Sum256(data)
	digestHex := hex.EncodeToString(digest[:])
	completed, err := service.store.CompleteTurn(context.Background(), session.CompleteTurnRequest{
		SessionID: created.Session.ID, TurnID: submitted.Turn.ID, Message: "Chart attached.",
		Artifacts: []session.OutputArtifact{{
			ID: "artifact_chart", Name: "load.png", MediaType: "image/png",
			SHA256: digestHex, Bytes: int64(len(data)), Data: data,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	turnGet := sessionHTTPTestRequest(
		t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/turns/"+completed.ID, "", "", "",
	)
	if turnGet.Code != http.StatusOK || !strings.Contains(turnGet.Body.String(), `"name":"load.png"`) ||
		strings.Contains(turnGet.Body.String(), "Y2hhcnQ=") {
		t.Fatalf("turn metadata response = %d %s", turnGet.Code, turnGet.Body.String())
	}
	artifactGet := sessionHTTPTestRequest(
		t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/turns/"+completed.ID+"/artifacts/artifact_chart",
		"", "", "",
	)
	if artifactGet.Code != http.StatusOK || artifactGet.Header().Get("Content-Type") != "image/png" ||
		artifactGet.Header().Get("ETag") != `"`+digestHex+`"` ||
		!strings.Contains(artifactGet.Header().Get("Content-Disposition"), "load.png") ||
		!bytes.Equal(artifactGet.Body.Bytes(), data) {
		t.Fatalf("artifact response = %d headers=%v bytes=%q", artifactGet.Code, artifactGet.Header(), artifactGet.Body.Bytes())
	}
	missing := sessionHTTPTestRequest(
		t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/turns/"+completed.ID+"/artifacts/nope",
		"", "", "",
	)
	if want := `{"error":{"code":"turn_not_found","detail":"output artifact not found"}}`; missing.Code != http.StatusNotFound ||
		strings.TrimSpace(missing.Body.String()) != want {
		t.Fatalf("unknown artifact = %d %s, want 404 %s", missing.Code, missing.Body.String(), want)
	}
}

// The store has recorded per-turn usage since schema v5, but TurnDTO had no field for it and
// publicTurn copied none, so every caller of the session API read a completed turn and got no
// numbers at all — the store was measuring turns nobody could see. Every commit this feature has
// had landed without touching this seam, because nothing in this file ever looked at it.
func TestSessionHTTPTurnPublishesRecordedUsage(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions", service.body(t, "usage"),
		"usage-create", "application/json",
	)
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	turnResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":1,"prompt":"measure me"}`, "usage-turn", "application/json",
	)
	var submitted sessionMutationTurnResponse
	if err := json.Unmarshal(turnResponse.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	leased, found, err := service.store.LeaseNextTurn(context.Background(), created.Session.ID)
	if err != nil || !found {
		t.Fatalf("lease measured turn = %+v, %v, %v", leased, found, err)
	}
	if _, err := service.store.MarkTurnSendIntent(context.Background(), created.Session.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.MarkTurnSent(context.Background(), created.Session.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	want := session.Usage{InputTokens: 8, CachedInputTokens: 979866, OutputTokens: 10939, ReasoningTokens: 512, CostUSD: 0.375, CostRecorded: true}
	completed, err := service.store.CompleteTurn(context.Background(), session.CompleteTurnRequest{
		SessionID: created.Session.ID, TurnID: submitted.Turn.ID, Message: "Measured.",
		Usage:             session.Usage{InputTokens: 8, CachedInputTokens: 979866, OutputTokens: 10939, ReasoningTokens: 512},
		CumulativeCostUSD: 0.375, CostRecorded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if completed.Usage != want {
		t.Fatalf("stored usage = %+v, want %+v", completed.Usage, want)
	}

	// Decoded off the wire rather than through TurnDTO, because what broke was the wire: a
	// client reading these tags found nothing while the database held the numbers.
	var fetched struct {
		Usage session.Usage `json:"usage"`
	}
	turnGet := sessionHTTPTestRequest(
		t, handler, http.MethodGet,
		"/v1/sessions/"+created.Session.ID+"/turns/"+completed.ID, "", "", "",
	)
	if turnGet.Code != http.StatusOK {
		t.Fatalf("get turn status = %d body=%s", turnGet.Code, turnGet.Body.String())
	}
	if err := json.Unmarshal(turnGet.Body.Bytes(), &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.Usage != want {
		t.Fatalf("turn usage on the wire = %+v, want %+v\nbody=%s", fetched.Usage, want, turnGet.Body.String())
	}

	// The list is the same projection, and a caller totalling what a session spent reads it
	// instead of fetching every turn one at a time.
	var listed []struct {
		Usage session.Usage `json:"usage"`
	}
	listGet := sessionHTTPTestRequest(t, handler, http.MethodGet, "/v1/sessions/"+created.Session.ID+"/turns", "", "", "")
	if err := json.Unmarshal(listGet.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Usage != want {
		t.Fatalf("listed turn usage = %+v, want one turn with %+v\nbody=%s", listed, want, listGet.Body.String())
	}

	// A turn nobody measured publishes no usage object at all. Zero is a real answer for a
	// trivial turn, so a caller pricing spend has to keep absence distinct from free.
	unmeasured, err := json.Marshal(publicTurn(session.Turn{ID: "turn_unmeasured"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unmeasured), "usage") {
		t.Fatalf("unmeasured turn published a usage object: %s", unmeasured)
	}
}

// The escalation floor is a request field, and the turn body decoder rejects
// unknown fields — so a parameter Coop's struct does not name is a 400 rather
// than a silently ignored hint, and "the wire accepts it" is a claim that has to
// be proven on the wire. It is deliberately not published back on the turn: a
// public turn carries no request data, and what a client can observe instead is
// the session's target and its session.target_rotated event.
func TestATurnSubmittedWithAnEscalationFloorCarriesItOffTheWire(t *testing.T) {
	service, _ := newHTTPTestSessionService(t, "codex@work", "codex:fallback-model@work")
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions", service.body(t, "escalation"),
		"floor-create", "application/json",
	)
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	turnResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":1,"prompt":"re-deliver higher","min_target_index":1}`,
		"floor-turn", "application/json",
	)
	if turnResponse.Code != http.StatusOK {
		t.Fatalf("floored turn status = %d body=%s", turnResponse.Code, turnResponse.Body.String())
	}
	var submitted sessionMutationTurnResponse
	if err := json.Unmarshal(turnResponse.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	stored, err := service.store.GetTurn(context.Background(), created.Session.ID, submitted.Turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.MinTargetIndex != 1 {
		t.Fatalf("turn admitted over HTTP has floor %d, want the requested 1", stored.MinTargetIndex)
	}

	offLadder := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":1,"prompt":"re-deliver higher","min_target_index":9}`,
		"floor-off-ladder", "application/json",
	)
	if offLadder.Code != http.StatusBadRequest ||
		!strings.Contains(offLadder.Body.String(), "2-rung") {
		t.Fatalf("off-ladder floor status = %d body=%s", offLadder.Code, offLadder.Body.String())
	}
}

func TestATurnSubmittedWithATargetRewindCarriesItOffTheWire(t *testing.T) {
	service, _ := newHTTPTestSessionService(t, "codex@work", "claude@work")
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions", service.body(t, "fallback"),
		"rewind-create", "application/json",
	)
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	turnResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/turns",
		`{"expected_revision":1,"prompt":"use codex","rewind_target":true}`,
		"rewind-turn", "application/json",
	)
	if turnResponse.Code != http.StatusOK {
		t.Fatalf("rewound turn status = %d body=%s", turnResponse.Code, turnResponse.Body.String())
	}
	var submitted sessionMutationTurnResponse
	if err := json.Unmarshal(turnResponse.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	stored, err := service.store.GetTurn(context.Background(), created.Session.ID, submitted.Turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.RewindTarget {
		t.Fatal("turn admitted over HTTP forgot its target rewind")
	}
}

type preparingHTTPRunner struct {
	calls atomic.Int32
	err   error
}

func (*preparingHTTPRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	return turn, nil
}

func (r *preparingHTTPRunner) PrepareSession(_ context.Context, _ session.Session, _ time.Duration) error {
	r.calls.Add(1)
	return r.err
}

func TestSessionHTTPPreparesAJobsWarmExecution(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &preparingHTTPRunner{}
	service := newSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
	}, repo)
	service.Job.Limits.WarmIdleTimeoutMS = int64((15 * time.Minute) / time.Millisecond)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	createdResponse := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions",
		service.body(t, "warm-route"), "warm-create", "application/json",
	)
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	prepared := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/prepare",
		fmt.Sprintf(`{"expected_revision":%d}`, created.Session.Revision),
		"warm-prepare", "application/json",
	)
	if prepared.Code != http.StatusOK || runner.calls.Load() != 1 {
		t.Fatalf("prepare status=%d calls=%d body=%s", prepared.Code, runner.calls.Load(), prepared.Body.String())
	}
}

// Prepare records no operation, so before it named its failures every one of them reached the
// caller as 500 "internal server error" and the cause was logged nowhere.
func TestSessionHTTPPrepareNamesWhyWarmExecutionFailed(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   string
		status int
		detail string
	}{
		{acpFailure(sessionACPWarmFull, "warm session limit reached"), "warm_limit_reached", http.StatusServiceUnavailable, "warm session limit reached"},
		{acpFailure(sessionACPRateLimited, "provider rate limit"), "rate_limited", http.StatusServiceUnavailable, "provider rate limit"},
		{acpFailure(sessionACPTimeoutError, "turn deadline exceeded"), "acp_timeout", http.StatusServiceUnavailable, "turn deadline exceeded"},
		{acpFailure(sessionACPCredentialError, "selected account needs host sign-in"), "credential_projection_error", http.StatusConflict, "selected account needs host sign-in"},
		{acpFailure(sessionACPInvalidTarget, "session target provider is unavailable"), "invalid_session_target", http.StatusConflict, "session target provider is unavailable"},
		{acpFailure(sessionACPProcessError, "ACP child exited with status 1"), "acp_process_error", http.StatusInternalServerError, "ACP child exited with status 1"},
		{errors.Join(acpFailure(sessionACPProcessError, "ACP child failed"), acpFailure(sessionACPCleanupError, "/private/state/box")),
			"session_cleanup_error", http.StatusServiceUnavailable, "session runtime cleanup is temporarily unavailable"},
		{errors.New("/private/state leaked"), "internal_error", http.StatusInternalServerError, "internal operation failure"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			var logs bytes.Buffer
			runner := &preparingHTTPRunner{err: tc.err}
			service := newSessionFixture(t, Config{
				StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
				Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
			}, repo)
			service.Job.Limits.WarmIdleTimeoutMS = int64((15 * time.Minute) / time.Millisecond)
			defer service.Stop()
			handler := NewHTTPHandler(service.Service)
			createdResponse := sessionHTTPTestRequest(
				t, handler, http.MethodPost, "/v1/sessions",
				service.body(t, "warm-fail"), "warm-fail-create", "application/json",
			)
			var created sessionMutationSessionResponse
			if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			prepared := sessionHTTPTestRequest(
				t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/prepare",
				fmt.Sprintf(`{"expected_revision":%d}`, created.Session.Revision),
				"warm-fail-prepare", "application/json",
			)
			var body sessionHTTPErrorResponse
			if err := json.Unmarshal(prepared.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if prepared.Code != tc.status || body.Error.Code != tc.code || body.Error.Detail != tc.detail {
				t.Fatalf("prepare = %d %+v, want %d %s %q", prepared.Code, body.Error, tc.status, tc.code, tc.detail)
			}
			if !strings.Contains(logs.String(), `"msg":"session prepare failed"`) ||
				!strings.Contains(logs.String(), `"error_code":"`+tc.code+`"`) {
				t.Fatalf("prepare failure was not logged with its cause:\n%s", logs.String())
			}
		})
	}
}

// newHTTPTestSessionService builds the handler's service on the one-rung test policy, or on the
// ladder given — which a test needs before it can name a rung above the first.
func newHTTPTestSessionService(t *testing.T, ladder ...string) (*sessionFixture, string) {
	t.Helper()
	repo, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agent/tasks/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("commit", "-q", "-m", "base")
	fixture := newSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    &httpTestSessionRunner{},
		ReviewGate: ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
			return ReviewGateResult{Configured: true, Passed: true}, nil
		}),
	}, repo)
	if len(ladder) > 0 {
		fixture.Job.Targets = ladder
	}
	staged, err := stagedJobRepository(fixture.stateRoot, *fixture.Job.Source)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, staged
}

type httpTestSessionRunner struct {
	reapErr   error
	reapCalls int
}

func (*httpTestSessionRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	return turn, nil
}

func (r *httpTestSessionRunner) ReapInterruptedTurn(context.Context, session.Session, session.Turn) error {
	r.reapCalls++
	return r.reapErr
}

func sessionHTTPTestRequest(t *testing.T, handler http.Handler, method, path, body, key, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "http://unix"+path, bytes.NewBufferString(body))
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func responseStatus(response *http.Response) any {
	if response == nil {
		return nil
	}
	return response.StatusCode
}

func shortSessionSocketRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "coop-session-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

// A fence that decoded but failed inside the service is the daemon's failure, not a malformed
// request: a controller revoking authority must keep retrying rather than stop on a false 400.
func TestSessionHTTPFenceReportsServiceFailuresAsInternal(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	handler := NewHTTPHandler(service.Service)
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	response := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence",
		`{"method":"CreateRemoteSession","request":`+service.body(t, "after-stop")+`}`,
		"fenced-after-stop", "application/json",
	)
	if response.Code == http.StatusBadRequest || strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("a service failure was reported as the caller's fault: %d %s", response.Code, response.Body.String())
	}
	if response.Code < 500 {
		t.Fatalf("fence after the service stopped = %d %s; want a 5xx", response.Code, response.Body.String())
	}
	malformed := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/operations/fence",
		`{"method":"CreateRemoteSession","request":{"policy":"responder","task":"x","bogus":1}}`,
		"fenced-malformed", "application/json",
	)
	if malformed.Code != http.StatusBadRequest || !strings.Contains(malformed.Body.String(), "fenced request is invalid") {
		t.Fatalf("an undecodable fence request = %d %s; want 400", malformed.Code, malformed.Body.String())
	}
}

func TestSessionHTTPDiscardRetireQuarantinedBody(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	handler := NewHTTPHandler(service.Service)
	response := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions", service.body(t, "retire-body"),
		"create-retire-body", "application/json",
	)
	if response.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", response.Code, response.Body.String())
	}
	var created sessionMutationSessionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	healthy := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/discard",
		`{"retire_quarantined":true,"expected_revision":`+strconv.FormatInt(created.Session.Revision, 10)+`}`,
		"retire-healthy", "application/json",
	)
	if healthy.Code != http.StatusConflict || !strings.Contains(healthy.Body.String(), `"code":"invalid_session_state"`) {
		t.Fatalf("retire of a healthy session over HTTP = %d %s", healthy.Code, healthy.Body.String())
	}
	mixed := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/discard",
		`{"retire_quarantined":true,"plan_operation_id":"op_x"}`,
		"retire-mixed", "application/json",
	)
	if mixed.Code != http.StatusBadRequest {
		t.Fatalf("retire mixed with a plan = %d %s; want 400", mixed.Code, mixed.Body.String())
	}
	// A plan id that can never work is the caller's mistake or a stale plan. Both used to answer
	// operation_uncertain, which tells a controller to wait and ask again.
	notAPlan := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/discard",
		fmt.Sprintf(`{"plan_operation_id":%q}`, created.Operation.ID), "discard-not-a-plan", "application/json",
	)
	if notAPlan.Code != http.StatusBadRequest || !strings.Contains(notAPlan.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("discard with a non-plan operation = %d %s; want 400 invalid_request", notAPlan.Code, notAPlan.Body.String())
	}
	unfinished, _, err := service.store.ReserveOperation(t.Context(), "PlanDiscard", "plan-never-finished", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	stale := sessionHTTPTestRequest(
		t, handler, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/discard",
		fmt.Sprintf(`{"plan_operation_id":%q}`, unfinished.ID), "discard-unfinished-plan", "application/json",
	)
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), `"code":"discard_plan_stale"`) {
		t.Fatalf("discard with an unfinished plan = %d %s; want 409 discard_plan_stale", stale.Code, stale.Body.String())
	}
}

// A queued turn has not started: its response leaves the times out, not Go's year 1.
func TestPublicTurnLeavesOutTimesNotReached(t *testing.T) {
	encoded, err := json.Marshal(publicTurn(session.Turn{ID: "turn", QueuedAt: time.Now()}))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(encoded); strings.Contains(text, "started_at") || strings.Contains(text, "finished_at") || strings.Contains(text, "0001-01-01") {
		t.Errorf("queued turn = %s", text)
	}
}

// Valid JSON of the wrong shape names the field; only JSON that does not parse is called invalid.
func TestSessionBodyProblemNamesTheField(t *testing.T) {
	var value struct {
		Task struct{ Offer string } `json:"task"`
	}
	if got := sessionBodyProblem(json.Unmarshal([]byte(`{"task":"x"}`), &value)); !strings.Contains(got, `"task"`) {
		t.Errorf("wrong type = %q", got)
	}
	if got := sessionBodyProblem(json.Unmarshal([]byte(`{`), &value)); got != "request body is invalid JSON" {
		t.Errorf("bad JSON = %q", got)
	}
}

// A session's child keeps the settings folder its worker uses; only COOP_HOME crosses of the worker's
// own COOP_ settings.
func TestSessionChildKeepsCoopHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "coop")
	t.Setenv("COOP_HOME", home)
	t.Setenv("COOP_EGRESS", "open")
	env := sessionACPChildEnvironment(nil, false, t.TempDir(), "run", &config.Config{}, "")
	if !slices.Contains(env, "COOP_HOME="+home) {
		t.Errorf("COOP_HOME did not reach the child: %q", env)
	}
	if slices.Contains(env, "COOP_EGRESS=open") {
		t.Errorf("the worker's own setting reached the child: %q", env)
	}
}
