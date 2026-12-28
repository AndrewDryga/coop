package sessionsvc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/session"
)

type scriptedControllerTools struct {
	scriptedModelAccess
	calls                 int
	endpoint, token, body string
}

func (s *scriptedControllerTools) ForwardControllerTools(_ context.Context, endpoint, token string, body []byte) (*http.Response, error) {
	s.calls++
	s.endpoint, s.token, s.body = endpoint, token, string(body)
	return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"private=1"}}, Body: io.NopCloser(strings.NewReader(`{"result":"ok"}`))}, nil
}

// Three filtered jobs stopped at launch because the controller's private port
// could not be a public MCP broker upstream. Only this turn may use the relay.
func TestControllerToolsRelayRequiresCurrentFilteredTurnAndRuntime(t *testing.T) {
	access := &scriptedControllerTools{}
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), ModelAccess: access,
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	f.Job.ModelCredentials = "controller"
	f.Job.Egress.Mode = "filtered"
	f.Job.RepositoryReadOnly = true
	req := f.request(t, "central-job")
	original := &session.ControllerTools{Endpoint: "https://controller.invalid:7443/v1/state-tools/mcp", Token: strings.Repeat("a", 64)}
	overlay := &session.ControllerTools{Endpoint: original.Endpoint, Token: strings.Repeat("b", 64)}
	ctx := t.Context()
	bound, err := f.store.CreateSession(ctx, "create", session.CreateSessionRequest{
		JobDocument: req.Job, JobDigest: req.ExpectedJobDigest, Target: f.Job.Targets[0], RepositoryReadOnly: true, ControllerTools: original,
		NetworkMode: "filtered", NetworkFingerprint: strings.Repeat("c", 64), NetworkQualification: strings.Repeat("d", 64)})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := f.store.SubmitTurn(ctx, "turn", session.SubmitTurnRequest{SessionID: bound.ID, ExpectedRevision: bound.Revision, Prompt: "Inspect", ControllerTools: overlay})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHTTPHandler(f.Service)
	path := "/v1/model-access/" + bound.ID + "/controller-tools"
	run := sessionTurnRunID(bound.ID, turn.ID)
	digest := session.ControllerToolsDigest(overlay)
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	payload := body
	post := func(method, route, id, hash string) *httptest.ResponseRecorder {
		t.Helper()
		in := httptest.NewRequest(method, route, strings.NewReader(payload))
		in.Header.Set("Content-Type", "application/json")
		in.Header.Set("X-Coop-Controller-Tools-Run", id)
		in.Header.Set("X-Coop-Controller-Tools-Digest", hash)
		in.Header.Set("Authorization", "Bearer untrusted")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, in)
		return w
	}
	refuse := func(method, route, id, hash string) {
		t.Helper()
		calls := access.calls
		if w := post(method, route, id, hash); w.Code < 400 || calls != access.calls {
			t.Fatalf("relayed a refused request: %d, calls=%d", w.Code, access.calls)
		}
	}
	refuse("POST", path, run, digest)
	if _, ok, err := f.store.LeaseNextTurn(ctx, bound.ID); err != nil || !ok {
		t.Fatal("lease", err)
	}
	f.active[turn.ID] = &activeSessionTurn{}
	defer delete(f.active, turn.ID)
	if err := f.store.BindTurnRuntime(ctx, bound.ID, turn.ID, "", run); err != nil {
		t.Fatal(err)
	}
	refuse("POST", path, run, digest)
	if ok, _ := f.reserveRuntimeResources(bound.ID, f.Job.Resources); !ok {
		t.Fatal("no runtime")
	}
	payload = strings.Repeat("x", 1<<20+1)
	refuse("POST", path, run, digest)
	payload = body
	refuse("GET", path, run, digest)
	refuse("POST", path+"?arg=1", run, digest)
	refuse("POST", path+"/other", run, digest)
	refuse("POST", path, sessionWarmRunID(bound.ID), digest)
	refuse("POST", path, run, session.ControllerToolsDigest(original))
	success := func() {
		t.Helper()
		before := access.calls
		w := post("POST", path, run, digest)
		if w.Code != 200 || access.calls != before+1 || access.endpoint != overlay.Endpoint || access.token != overlay.Token || access.body != body || w.Header().Get("Set-Cookie") != "" || w.Body.String() != `{"result":"ok"}` {
			t.Fatalf("current tool call was not relayed, status=%d calls=%d", w.Code, access.calls)
		}
	}
	success() // MCP initializes before the prompt goes out.
	if _, err := f.store.MarkTurnSendIntent(ctx, bound.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MarkTurnSent(ctx, bound.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	success()
	cold := run
	run = sessionWarmRunID(bound.ID)
	if err := f.store.BindTurnRuntime(ctx, bound.ID, turn.ID, cold, run); err != nil {
		t.Fatal(err)
	}
	refuse("POST", path, cold, digest)
	success()
	f.active[turn.ID].requested = true
	refuse("POST", path, run, digest)
	delete(f.active, turn.ID)
	refuse("POST", path, run, digest)
}

func TestControllerToolsRelayVersionRequiresWorkerTransport(t *testing.T) {
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	for _, tc := range []struct {
		access ModelAccess
		want   string
	}{{nil, ""}, {&scriptedModelAccess{}, ""}, {&scriptedControllerTools{}, "[2]"}} {
		f.modelAccess = tc.access
		w := httptest.NewRecorder()
		NewHTTPHandler(f.Service).ServeHTTP(w, httptest.NewRequest("GET", "/v1/capabilities", nil))
		var versions map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &versions) != nil || string(versions["controller_tools_relay_versions"]) != tc.want {
			t.Fatalf("got relay versions %s for %T", versions["controller_tools_relay_versions"], tc.access)
		}
	}
}
