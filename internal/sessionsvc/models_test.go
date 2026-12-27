package sessionsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

type scriptedModelAccess struct{ grants atomic.Int32 }

func TestControllerModelJobRequiresWorkerModelTransport(t *testing.T) {
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.Job.ModelCredentials = "controller"
	_, err := f.CreateRemoteSessionAsync(t.Context(), "missing-relay", f.request(t, "central-job"))
	var refused *session.Error
	if !errors.As(err, &refused) || refused.Code != session.CodeInvalidRequest {
		t.Fatalf("job without controller model transport was admitted: %v", err)
	}
}

func (s *scriptedModelAccess) ModelGrant(_ context.Context, _ string, b workerproto.ModelGrantRequest) (workerproto.ModelGrant, error) {
	s.grants.Add(1)
	return workerproto.ModelGrant{ModelGrantRequest: b, Token: strings.Repeat("proxy-", 8), Epoch: 1, Selection: "apikey", ExpiresAt: time.Now().Add(time.Minute)}, nil
}
func (s *scriptedModelAccess) ForwardModel(_ context.Context, _, _, _, _ string, _ *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: response\n\n"))}, nil
}

func TestModelRelayRequiresFrozenAccountAndRuntimeCustody(t *testing.T) {
	access := &scriptedModelAccess{}
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), SourceConfig: &config.Config{ConfigDir: t.TempDir()},
		ModelAccess: access, Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.Job.ModelCredentials = "controller"
	f.Job.Targets = []string{"claude:sonnet@work"}
	bound, err := f.CreateRemoteSession(t.Context(), "create", f.request(t, "central-job"))
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(NewHTTPHandler(f.Service))
	defer web.Close()
	post := func(account, digest string) int {
		t.Helper()
		body, _ := json.Marshal(workerproto.ModelGrantRequest{JobDigest: digest, RunID: "run", Provider: "claude", Account: account})
		resp, err := web.Client().Post(web.URL+"/v1/model-access/"+bound.ID+"/grant", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if got := post("work", bound.JobDigest); got != 403 {
		t.Fatalf("unreserved runtime received grant: %d", got)
	}
	if ok, _ := f.reserveRuntimeResources(bound.ID, f.Job.Resources); !ok {
		t.Fatal("could not reserve runtime")
	}
	if got := post("other", bound.JobDigest); got != 403 {
		t.Fatalf("wrong account: %d", got)
	}
	if got := post("work", strings.Repeat("f", 64)); got != 403 {
		t.Fatalf("wrong job digest: %d", got)
	}
	if access.grants.Load() != 0 {
		t.Fatal("refused request reached controller")
	}
	if got := post("work", bound.JobDigest); got != 200 {
		t.Fatalf("selected account refused: %d", got)
	}
	if access.grants.Load() != 1 {
		t.Fatal("grant was not acquired")
	}
	f.runtimeCleanupFailed(bound.ID)
	if got := post("work", bound.JobDigest); got != 403 {
		t.Fatalf("uncertain runtime received grant: %d", got)
	}
}

type failingModelAccess struct{ scriptedModelAccess }

func (*failingModelAccess) ForwardModel(context.Context, string, string, string, string, *http.Request) (*http.Response, error) {
	return nil, errors.New("http2: client connection force closed via ClientConn.Close")
}

func TestModelForwardFailureIsLogged(t *testing.T) {
	var logs bytes.Buffer
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), SourceConfig: &config.Config{ConfigDir: t.TempDir()},
		ModelAccess: &failingModelAccess{}, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.Job.ModelCredentials = "controller"
	f.Job.Targets = []string{"claude:sonnet@work"}
	bound, err := f.CreateRemoteSession(t.Context(), "create", f.request(t, "central-job"))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.reserveRuntimeResources(bound.ID, f.Job.Resources); !ok {
		t.Fatal("could not reserve runtime")
	}
	web := httptest.NewServer(NewHTTPHandler(f.Service))
	defer web.Close()
	grant := strings.Repeat("grant-", 8)
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost,
		web.URL+"/v1/model-access/"+bound.ID+"/forward/claude/api.anthropic.com/v1/messages", strings.NewReader("{}"))
	request.Header.Set("X-Coop-Model-Grant", grant)
	resp, err := web.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed forward = %d", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), `"msg":"controller model forward failed"`) ||
		!strings.Contains(logs.String(), "force closed via ClientConn.Close") || strings.Contains(logs.String(), grant) {
		t.Fatalf("forward failure log = %s", logs.String())
	}
}

// Filtered controller sessions used to fail here before a runtime existed,
// because the worker looked up its own, often removed, provider account.
func TestFilteredControllerAdmissionNeedsNeitherLocalLoginNorRuntimeGrant(t *testing.T) {
	access := &scriptedModelAccess{}
	cfg := &config.Config{ConfigDir: t.TempDir(), Egress: "filtered"}
	f := newSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), SourceConfig: cfg,
		ModelAccess: access, Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil })}, "")
	defer f.Stop()
	f.Job.ModelCredentials = "controller"
	f.Job.Egress.Mode = "filtered"
	f.Job.Targets = []string{"codex:gpt-5@work"}
	f.Job.RepositoryReadOnly = true
	f.Job.Preset = &workerproto.JobPreset{Version: 1, Name: "review", Roles: []workerproto.JobPresetRole{
		{Name: "reader", Mode: "consult", When: []string{}, Targets: []string{"claude:opus@review"}, Prompt: "Read the change."},
	}}
	policy, err := f.resolveJobExecution(t.Context(), f.Job)
	if err != nil {
		t.Fatal(err)
	}
	spec := sessionNetworkAdmissionSpec(cfg, policy, t.TempDir(), "review", nil)
	if bundles, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err != nil || len(bundles) != 0 {
		t.Fatalf("broker-only admission produced direct grants or required a login: %v %v", bundles, err)
	}
	req := f.request(t, "central-job")
	bound := session.Session{ID: "remote_one", Repository: policy.Repository, JobDigest: req.ExpectedJobDigest, JobDocument: req.Job, NetworkMode: "filtered",
		NetworkFingerprint: strings.Repeat("a", 64), NetworkQualification: strings.Repeat("b", 64)}
	env, err := networkChildEnvironment(bound, "turn_one")
	if err != nil || len(env) != 3 {
		t.Fatal("filtered controller child did not receive a capture", err)
	}
	var reference box.SessionNetworkCapture
	if json.Unmarshal([]byte(strings.TrimPrefix(env[2], box.SessionNetworkCaptureEnv+"=")), &reference) != nil || !reference.ControllerModels ||
		reference.JobDigest != bound.JobDigest || reference.SessionID != bound.ID {
		t.Fatal("controller-only model authority lost in host handoff")
	}
	spec.Peers[0].Accounts = nil
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err == nil {
		t.Fatal("controller job selected an implicit worker account")
	}
	if access.grants.Load() != 0 {
		t.Fatal("network admission obtained a model token")
	}
	// Worker-managed accounts still need the preset's pinned helper. A
	// missing helper must fail before an unrelated lead profile is checked.
	f.Job.ModelCredentials = ""
	f.Job.Targets = []string{"claude:opus@work"}
	f.Job.Preset.Roles[0].Targets = []string{"codex:gpt-5@review"}
	local, err := f.resolveJobExecution(t.Context(), f.Job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, sessionNetworkAdmissionSpec(cfg, local, t.TempDir(), "review", nil)); err == nil || !strings.Contains(err.Error(), "helper reader needs Codex account") {
		t.Fatalf("local job skipped the pinned helper account check: %v", err)
	}
}
