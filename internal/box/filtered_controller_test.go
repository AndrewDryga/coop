package box

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// The relay is authorized only for the exact job and the run the guard records.
func TestFilteredControllerGrantMatchesRecordedExecution(t *testing.T) {
	cfg, repo, root := admissionFixture(t)
	cfg.Egress = "filtered"
	cfg.SetActiveProfile("claude", "work")
	rt, _, candidate, images := qualificationInventoryFixture(t)
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	writeQualificationFixture(t, store, candidate, egress.ClientACP, time.Now())
	for _, id := range []string{candidate.ClientImage, candidate.GatewayImage} {
		writeQualificationImageFixture(t, images, id, id)
	}
	ref := networkstate.JobSnapshotRef{JobDigest: strings.Repeat("a", 64), SessionID: "remote_one"}
	spec := RunSpec{Repo: repo, Workdir: repo, ControllerJob: true, ControllerModels: true, Agent: "claude", Homes: true, NetworkClient: egress.ClientACP,
		Peers: []agent.Target{{Provider: "claude", Accounts: []string{"work"}}}}
	// The worker has no Codex login. Its frozen helper still needs its own
	// grant on the same run as the lead, even with no explicit peer list.
	cfg.SetActiveProfile("codex", "review")
	spec.Preset = &preset.Preset{Name: "team", Roles: []preset.Role{
		{Name: "reader", Mode: preset.ModeConsult, Targets: []agent.Target{{Provider: "codex", Model: "gpt-5", Accounts: []string{"review"}}}},
	}}
	job := ControllerJobNetwork{JobDigest: ref.JobDigest, SessionID: ref.SessionID, Mode: egress.Filtered}
	mode, admission, err := AdmitControllerJobNetwork(cfg, rt, spec, job)
	if err != nil || mode != egress.Filtered || admission == nil {
		t.Fatalf("broker-only job was not admitted filtered: %q %v", mode, err)
	}
	defer admission.Close()
	reference := SessionNetworkCapture{Project: repo, Fingerprint: admission.Fingerprint, Qualification: admission.QualificationID, JobDigest: ref.JobDigest, SessionID: ref.SessionID, AttemptID: "turn_one", ControllerModels: true}
	raw, err := reference.Encode()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(SessionNetworkCaptureEnv, raw)
	// The real fork child selects its active account, never the daemon's whole ladder.
	spec.ControllerModels = false
	spec.Peers = nil
	private, err := os.MkdirTemp("/tmp", "coop-filtered-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(private)
	socket := filepath.Join(private, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	grants := make(chan workerproto.ModelGrantRequest, 4)
	responses := make(chan string, 10)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req workerproto.ModelGrantRequest
		if r.URL.Path != "/v1/model-access/"+ref.SessionID+"/grant" || json.NewDecoder(r.Body).Decode(&req) != nil || req.JobDigest != ref.JobDigest ||
			!(req.Provider == "claude" && req.Account == "work" || req.Provider == "codex" && req.Account == "review") {
			w.WriteHeader(403)
			return
		}
		var response string
		select {
		case response = <-responses:
		default:
			t.Error("unexpected model grant request")
			w.WriteHeader(403)
			return
		}
		switch response {
		case "refused":
			w.WriteHeader(403)
			return
		case "wrong run":
			req.RunID = "another"
		case "wrong account":
			req.Account = "another"
		case "wrong provider":
			req.Provider = "codex"
		case "wrong job":
			req.JobDigest = strings.Repeat("f", 64)
		case "expired":
			_ = json.NewEncoder(w).Encode(workerproto.ModelGrant{ModelGrantRequest: req, Token: strings.Repeat("proxy-", 7), Epoch: 1, Selection: "apikey", ExpiresAt: time.Now().Add(-time.Minute)})
			return
		case "valid":
			grants <- req
		}
		_ = json.NewEncoder(w).Encode(workerproto.ModelGrant{ModelGrantRequest: req, Token: strings.Repeat("proxy-", 7) + req.RunID, Epoch: 1, Selection: "apikey", ExpiresAt: time.Now().Add(time.Minute)})
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	encoded, err := ControllerModelEnvironment(socket, ref.SessionID, ref.JobDigest)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(ControllerModelsEnv, encoded)
	t.Setenv(ControllerJobEnv, ref.JobDigest)
	capture, err := CapturedEgressFromEnvironment(cfg, spec)
	if err != nil || capture == nil {
		t.Fatal("failed to reopen the exact filtered job", err)
	}
	defer capture.Close()
	spec.CapturedEgress = capture
	for _, reason := range []string{"refused", "wrong account", "wrong provider", "wrong job", "wrong run", "expired"} {
		responses <- reason
		if plan, err := planNativeAccounts(t.Context(), cfg, rt, spec, false); err == nil || plan != nil {
			t.Fatalf("accepted %s model grant", reason)
		}
	}
	responses <- "valid"
	responses <- "valid"
	spec.native, err = planNativeAccounts(t.Context(), cfg, rt, spec, false)
	if err != nil {
		t.Fatal(err)
	}
	// Even an explicit controller rule cannot grant a direct path to a brokered model.
	overlap, err := store.CaptureJob(ref, []egress.Rule{{To: egress.Destination{Domain: "api.anthropic.com"}, Protocol: "tls", Ports: []int{443}}}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	direct := *capture
	direct.Fingerprint = overlap.Fingerprint
	if _, err := prepareFilteredExecution(t.Context(), cfg, rt, spec, &direct, "", nil, nil); err == nil || !strings.Contains(err.Error(), "directly accessible") {
		t.Fatalf("overlapping direct endpoint was not refused: %v", err)
	}
	run, err := prepareFilteredExecution(t.Context(), cfg, rt, spec, capture, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer run.docker.Close()
	account := spec.native.accounts[0]
	expires := account.remote.grant.ExpiresAt
	account.remote.grant.ExpiresAt = time.Now().Add(-time.Second)
	if err := spec.native.prepare(t.Context(), private); err == nil || spec.native.relay != nil {
		spec.native.close()
		t.Fatal("enabled relay after the model grant expired during setup")
	}
	account.remote.grant.ExpiresAt = expires
	if err := spec.native.prepare(t.Context(), private); err != nil {
		t.Fatal(err)
	}
	defer spec.native.close()
	data, err := os.ReadFile(filepath.Join(spec.native.dir, "claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var first networkgateway.NativeAccessSnapshot
	if json.Unmarshal(data, &first) != nil || first.Binding.RunID != run.record.ID || first.Credential != strings.Repeat("proxy-", 7)+run.record.ID {
		t.Fatal("first guard token is for a different execution")
	}
	if len(grants) != 2 {
		t.Fatalf("got %d grants, want one for each of lead and helper", len(grants))
	}
	for _, want := range []string{"claude", "codex"} {
		if got := <-grants; got.RunID != run.record.ID || got.Provider != want {
			t.Fatalf("expected %s on this execution, got %s on %s", want, got.Provider, got.RunID)
		}
	}
	if len(run.policy.Grants) != 0 || len(run.policy.Dependencies) != 0 || run.policy.ExportDestinations {
		t.Fatal("provider access entered the agent policy")
	}
}

func TestFilteredControllerCannotUseLocalCredentialsWhenItsRelayIsLost(t *testing.T) {
	digest := strings.Repeat("a", 64)
	t.Setenv(ControllerJobEnv, digest)
	t.Setenv(SessionNetworkCaptureEnv, `{"project":"/job","fingerprint":"f","qualification":"q","session_id":"session","attempt_id":"run","job_digest":"`+digest+`","controller_models":true}`)
	t.Setenv(ControllerModelsEnv, "")
	if controlled, err := ControllerModelAccount(t.Context(), "claude", "work"); !controlled || err == nil {
		t.Fatal("missing relay fell back to local lookup")
	}
	other, err := ControllerModelEnvironment("/tmp/unused.sock", "other", digest)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(ControllerModelsEnv, other)
	if _, err := controllerModels(); err == nil {
		t.Fatal("accepted another session's relay")
	}
}
