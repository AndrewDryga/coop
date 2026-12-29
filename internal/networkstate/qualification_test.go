package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/randid"
)

const smokeDomain = "example.com"

func qualifiedClientsFixture() []QualifiedClient {
	return []QualifiedClient{
		{Provider: "claude", Client: egress.ClientCLI, Version: "2.1.260"},
		{Provider: "claude", Client: egress.ClientACP, Version: "0.75.1"},
	}
}

func qualificationExecutionSpec(t *testing.T, smoke *QualificationSmoke) ExecutionSpec {
	t.Helper()
	mode := egress.Filtered
	project := t.TempDir()
	policy, err := smoke.store.Admit(project, Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	spec := smoke.candidate
	return ExecutionSpec{Project: project, PolicyFingerprint: policy.Fingerprint, Runtime: "docker",
		DaemonID: spec.Runtime.DaemonID, Endpoint: spec.Runtime.Endpoint, ClientImage: spec.ClientImage, GatewayImage: spec.GatewayImage}
}

// This is a deliberately synthetic storage fixture, not runtime qualification.
// Only a real host preflight may establish these causal facts for an actual image.
func qualificationFixture(t *testing.T) (*QualificationSmoke, ExecutionSpec) {
	t.Helper()
	smoke := executionSmoke(t, openStore(t))
	spec := qualificationExecutionSpec(t, smoke)
	r, err := smoke.CreateExecution(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	r, err = smoke.store.mutateExecution(context.Background(), r.ID, r.Revision, func(r *Execution) (bool, error) {
		for i := range r.Resources {
			r.Resources[i].State = "gone"
		}
		r.Artifact.State = "gone"
		r.Snapshot.Terminal, r.WorkloadStarted, r.ObserverAfterWorkload = true, true, true
		r.ReadySequence, r.Snapshot.Sequence = 1, 1
		exact := networkview.MetricCoverage{Status: "exact"}
		r.Snapshot.Coverage = networkview.Coverage{ProxyBytes: exact, Connections: exact, UpstreamFailures: exact, KernelPackets: exact,
			GuardDenials: exact, MaintenanceQueries: exact, MaintenanceBytes: exact, SocketInventory: exact, BoundaryAttribution: exact}
		setSmokeObservationFixture(&r.Snapshot)
		return sealExecution(r, "exited", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	return smoke, spec
}

func executionSmoke(t testing.TB, s *Store) *QualificationSmoke {
	t.Helper()
	spec := candidateFixture()
	spec.ClientImage, spec.GatewayImage = spec.GatewayImage, spec.ClientImage
	smoke, err := s.BeginQualification(spec, qualifiedClientsFixture())
	if err != nil {
		t.Fatal(err)
	}
	return smoke
}

func setSmokeObservationFixture(s *networkview.Snapshot) {
	s.AsOf = time.Now().UTC()
	s.Scope, s.Availability = "proxy-streams-and-sampled-tcp-sockets", "available"
	s.Health = networkview.HealthLayers{Enforcer: networkview.Health{Status: "ready"}, Gateway: networkview.Health{Status: "stopped"},
		Resolver: networkview.Health{Status: "ready"}, Collector: networkview.Health{Status: "ready"}}
	s.LiveConnections, s.UnknownConnections, s.KernelClosingSockets = networkview.Value(0), networkview.Value(0), networkview.Value(0)
	s.Loss = networkview.Loss{OmittedDetails: networkview.Value(0)}
	s.Counters = &networkview.Counters{SentBytes: networkview.Value(0), ReceivedBytes: networkview.Value(0), Connections: networkview.Value(0),
		UpstreamFailures: networkview.Value(0), DeniedPackets: networkview.Value(0), ProtectedPackets: networkview.Value(0),
		DeniedDNSQueries: networkview.Value(0), DeniedTLS: networkview.Value(0), MaintenanceQueries: networkview.Value(0),
		MaintenanceFailures: networkview.Value(0), IngressDenials: networkview.Value(0), MaintenanceSentBytes: networkview.Value(0), MaintenanceReceivedBytes: networkview.Value(0)}
	s.Sources = []networkview.Source{{ID: "guard", ObservedAt: &s.AsOf, Status: "live"},
		{ID: "proxy", ObservedAt: &s.AsOf, Status: "stopped", Reason: "drained"}, {ID: "kernel", ObservedAt: &s.AsOf, Status: "live"},
		{ID: "socket-inventory", ObservedAt: &s.AsOf, Status: "sampled", Reason: "sampled-not-packet-correlated"}}
	s.Connections = []networkview.Connection{{ID: "c1", DestinationID: "d1", State: "closed", Transport: "tls", Name: smokeDomain,
		NameSource: "sni", RuleID: "r1", ObservedAt: s.AsOf, StartedAt: &s.AsOf, SentBytes: networkview.Value(517), ReceivedBytes: networkview.Value(1024)}}
	s.Denials = []networkview.Denial{{ID: "n1", Source: "guard", Sequence: 1, Basis: "observed", At: s.AsOf,
		Kind: "dns_denied", Reason: "unapproved_name", Name: "example.org"}}
}

func TestNetworkQualificationRequiresACompletedSmoke(t *testing.T) {
	smoke, spec := qualificationFixture(t)
	if got, err := smoke.store.CreateExecution(context.Background(), spec); err == nil || got.ID != "" {
		t.Fatal("candidate alone authorized a workload")
	}
	if got, err := smoke.CreateExecution(context.Background(), spec); err == nil || got.ID != "" {
		t.Fatal("one preflight ran a second smoke attempt")
	}
	q, err := smoke.Complete(smokeDomain)
	if err != nil {
		t.Fatal(err)
	}
	again, err := smoke.Complete(smokeDomain)
	if err != nil || again.ID != q.ID {
		t.Fatal("qualification publication is not idempotent", err)
	}
	canonical, err := canonicalQualifiedClients(qualifiedClientsFixture())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q.Clients, canonical) || q.SmokeRun == "" || q.CompletedAt.IsZero() {
		t.Fatalf("record lost its client or smoke identity: %#v", q)
	}
	spec.QualificationID = q.ID
	r, err := smoke.store.CreateExecution(context.Background(), spec)
	if err != nil || r.Purpose != "workload" || r.ClientImage != spec.ClientImage {
		t.Fatal("qualified launch lost exact binding", err)
	}
	for _, change := range []func(*ExecutionSpec){
		func(s *ExecutionSpec) { s.ClientImage = "coop:latest" },
		func(s *ExecutionSpec) { s.GatewayImage = "sha256:" + strings.Repeat("f", 64) },
		func(s *ExecutionSpec) { s.DaemonID = "another-daemon" },
		func(s *ExecutionSpec) { s.Endpoint = "unix:///another.sock" },
	} {
		changed := spec
		change(&changed)
		if got, err := smoke.store.CreateExecution(context.Background(), changed); err == nil || got.ID != "" {
			t.Fatal("foreign image/runtime launch accepted")
		}
	}
	// Once sealed, the immutable summary survives execution/receipt expiry.
	if err := smoke.store.root.Remove("execution-" + q.SmokeRun + ".json"); err != nil {
		t.Fatal(err)
	}
	if got, err := smoke.store.Qualification(q.ID); err != nil || !equalJSON(got, q) {
		t.Fatal("receipt expiry erased the completed record", err)
	}
	listed, err := smoke.store.Qualifications(context.Background())
	if err != nil || len(listed) != 1 || listed[0].ID != q.ID {
		t.Fatal("published record is absent from the host index", err)
	}
}

func TestNetworkSmokeRejectsWrongOutcomeUnresolvedCustodyAndUnprovenTraffic(t *testing.T) {
	smoke, _ := qualificationFixture(t)
	r, err := smoke.store.Execution(smoke.runID)
	if err != nil {
		t.Fatal(err)
	}
	for reason, change := range map[string]func(*Execution){
		"wrong workload":       func(r *Execution) { r.Receipt.Workload = "cancelled" },
		"partial completeness": func(r *Execution) { r.Receipt.Completeness = "partial" },
		"live resource":        func(r *Execution) { r.Resources[0].State = "started" },
		"remaining files":      func(r *Execution) { r.Artifact.State = "planned" },
		"never started":        func(r *Execution) { r.WorkloadStarted = false },
		"never ready":          func(r *Execution) { r.ReadySequence = 0 },
		"inexact proxy bytes": func(r *Execution) {
			r.Receipt.Snapshot.Coverage.ProxyBytes = networkview.MetricCoverage{Status: "lower-bound", Reason: "collector_gap"}
		},
		"no allowed connection": func(r *Execution) { r.Receipt.Snapshot.Connections = nil },
		"unattributed connection": func(r *Execution) {
			r.Receipt.Snapshot.Connections[0].RuleID = ""
		},
		"another destination": func(r *Execution) { r.Receipt.Snapshot.Connections[0].Name = "other.example" },
		"no measured bytes":   func(r *Execution) { r.Receipt.Snapshot.Connections[0].ReceivedBytes = networkview.Value(0) },
		"no denial":           func(r *Execution) { r.Receipt.Snapshot.Denials = nil },
		"unobserved denial":   func(r *Execution) { r.Receipt.Snapshot.Denials[0].Basis = "inferred" },
	} {
		var changed Execution
		data, _ := json.Marshal(r)
		_ = json.Unmarshal(data, &changed)
		change(&changed)
		if err := validateSmokeOutcome(changed, smokeDomain); err == nil {
			t.Errorf("%s accepted", reason)
		}
	}
	if err := validateSmokeOutcome(r, smokeDomain); err != nil {
		t.Fatal("a clean smoke run was refused", err)
	}
}

func TestNetworkQualificationCoversOnlyTheClientsInItsImage(t *testing.T) {
	smoke, _ := qualificationFixture(t)
	q, err := smoke.Complete(smokeDomain)
	if err != nil {
		t.Fatal(err)
	}
	dependency := egress.Dependency{Provider: "claude", Client: egress.ClientCLI, Backend: "direct", AuthMode: "oauth-file", Version: "2026-09-09.1"}
	policy := egress.Snapshot{Mode: egress.Filtered, Dependencies: []egress.Dependency{dependency}}
	if err := q.RequireLaunch(policy); err != nil {
		t.Fatal("the image's own client was refused", err)
	}
	// The release's bundle metadata is the version claim; a per-host record
	// must not force requalification for a new endpoint release or auth variant.
	for _, change := range []func(*egress.Dependency){
		func(d *egress.Dependency) { d.Version = "2027-01-01.1" },
		func(d *egress.Dependency) { d.Backend = "bedrock" },
		func(d *egress.Dependency) { d.AuthMode = "api-key" },
	} {
		widened := dependency
		change(&widened)
		if err := q.RequireLaunch(egress.Snapshot{Mode: egress.Filtered, Dependencies: []egress.Dependency{widened}}); err != nil {
			t.Fatal("per-host record was mistaken for the release version claim", err)
		}
	}
	for _, absent := range []egress.Dependency{
		{Provider: "antigravity", Client: egress.ClientCLI}, {Provider: "grok", Client: egress.ClientACP},
	} {
		if err := q.RequireLaunch(egress.Snapshot{Mode: egress.Filtered, Dependencies: []egress.Dependency{absent}}); err == nil {
			t.Fatal("a provider the image does not contain borrowed coverage")
		}
	}
	q.Contract = "another-contract"
	if err := q.RequireLaunch(policy); err == nil {
		t.Fatal("a record from another enforcement contract launched")
	}
}

func TestNetworkQualificationRejectsTamper(t *testing.T) {
	for _, kind := range []string{"content", "noncanonical", "key-loss"} {
		t.Run(kind, func(t *testing.T) {
			smoke, _ := qualificationFixture(t)
			q, err := smoke.Complete(smokeDomain)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(smoke.store.Path(), "qualification-"+q.ID+".json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "content":
				q.Candidate.ClientImage = "sha256:" + strings.Repeat("f", 64)
				data, _ = json.Marshal(q)
			case "noncanonical":
				slices.Reverse(q.Clients)
				data, _ = json.Marshal(q)
			case "key-loss":
				if err := smoke.store.root.Remove("owner.key"); err != nil {
					t.Fatal(err)
				}
			}
			if slices.Contains([]string{"content", "noncanonical"}, kind) {
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := smoke.store.Qualification(q.ID); err == nil || got.ID != "" {
				t.Fatal("invalid qualification became authority")
			}
		})
	}
}

func TestNetworkQualificationPublicationFailureReturnsNoAuthority(t *testing.T) {
	smoke, _ := qualificationFixture(t)
	wanted := errors.New("interrupted qualification publication")
	smoke.store.afterPublish = func(name string) error {
		id := strings.TrimSuffix(strings.TrimPrefix(name, "qualification-"), ".json")
		if strings.HasPrefix(name, "qualification-") && randid.IsHex(id, 64) {
			return wanted
		}
		return nil
	}
	if q, err := smoke.Complete(smokeDomain); !errors.Is(err, wanted) || q.ID != "" {
		t.Fatal("an interrupted publication returned authority", err)
	}
	smoke.store.afterPublish = nil
	if q, err := smoke.Complete(smokeDomain); err != nil || q.ID == "" {
		t.Fatal("retry did not complete the qualification", err)
	}
}

func TestNetworkQualificationSmokeIsAPrivateHostCapability(t *testing.T) {
	s := openStore(t)
	smoke := executionSmoke(t, s)
	// A containing DTO must not accidentally serialize the host capability.
	data, _ := json.Marshal(struct {
		Smoke *QualificationSmoke `json:"smoke"`
	}{Smoke: smoke})
	if string(data) != `{"smoke":{}}` {
		t.Fatal("preflight capability serialized")
	}
	var empty QualificationSmoke
	if _, err := empty.CreateExecution(context.Background(), ExecutionSpec{}); err == nil {
		t.Fatal("zero capability authorized a smoke run")
	}
	if _, err := empty.Complete(smokeDomain); err == nil {
		t.Fatal("zero capability published a record")
	}
	// A crashed setup is rerun, never resumed: nothing recovers a preflight.
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	for _, value := range []any{s, evidence} {
		if _, exists := reflect.TypeOf(value).MethodByName("RecoverQualification"); exists {
			t.Fatal("a departed preflight can be resumed")
		}
	}
}

func TestQualifiedClientsRejectInvalidOrRepeatedBuilds(t *testing.T) {
	s := openStore(t)
	for name, clients := range map[string][]QualifiedClient{
		"empty":          nil,
		"unknown client": {{Provider: "claude", Client: "sdk", Version: "1.0.0"}},
		"no provider":    {{Client: egress.ClientCLI, Version: "1.0.0"}},
		"no version":     {{Provider: "claude", Client: egress.ClientCLI}},
		"duplicate": {{Provider: "claude", Client: egress.ClientCLI, Version: "1.0.0"},
			{Provider: "claude", Client: egress.ClientCLI, Version: "1.0.0"}},
	} {
		if _, err := s.BeginQualification(candidateFixture(), clients); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Every setup adds a record and nothing removes one, so a host set up more than 256 times must
// still list its newest proofs instead of failing every filtered launch.
func TestQualificationsKeepTheNewestRecordsPastTheLimit(t *testing.T) {
	smoke, _ := qualificationFixture(t)
	newest, err := smoke.Complete(smokeDomain)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 300; i++ {
		older := newest
		older.CompletedAt = newest.CompletedAt.Add(-time.Duration(i) * time.Minute)
		older.ID = qualificationID(older)
		data, err := json.Marshal(older)
		if err != nil {
			t.Fatal(err)
		}
		if err := smoke.store.publish("qualification-"+older.ID+".json", data, false); err != nil {
			t.Fatal(err)
		}
	}
	records, err := smoke.store.Qualifications(context.Background())
	if err != nil {
		t.Fatalf("300 setup records failed the listing: %v", err)
	}
	if len(records) != retainedQualifications || records[0].ID != newest.ID {
		t.Fatalf("listing = %d records, newest %q; want %d, newest %q", len(records), records[0].ID, retainedQualifications, newest.ID)
	}
	for i := 1; i < len(records); i++ {
		if records[i].CompletedAt.After(records[i-1].CompletedAt) {
			t.Fatalf("record %d is newer than the one before it", i)
		}
	}
}

func TestQualificationsSkipARecordFromARetiredContract(t *testing.T) {
	store := openStore(t)
	stale := []byte(`{"version":2,"id":"` + strings.Repeat("a", 64) + `","contract":"visible-sni-tls443-v2","candidate":{},"clients":[],"smoke":{},"completed_at":"2026-09-09T00:00:00Z"}`)
	if err := store.publish("qualification-"+strings.Repeat("a", 64)+".json", stale, false); err != nil {
		t.Fatal(err)
	}
	records, err := store.Qualifications(context.Background())
	if err != nil {
		t.Fatalf("a retired-contract record aborted the listing: %v", err)
	}
	for _, q := range records {
		if q.Contract != QualificationContract {
			t.Fatalf("listing returned a retired-contract record %q", q.Contract)
		}
	}
}

// A setup record of another version is not read: loading it names the file, both versions and the
// fix, and the listing skips it instead of failing.
func TestASetupRecordOfAnotherVersionIsRefused(t *testing.T) {
	store := openStore(t)
	id := strings.Repeat("b", 64)
	record := []byte(`{"version":1,"id":"` + id + `","contract":"` + QualificationContract + `","candidate":{},"clients":[],` +
		`"smoke":{"run_id":"` + strings.Repeat("c", 32) + `"},"completed_at":"2026-10-01T00:00:00Z"}`)
	if err := store.publish("qualification-"+id+".json", record, false); err != nil {
		t.Fatal(err)
	}
	want := "network setup record " + filepath.Join(store.Path(), "qualification-"+id+".json") + " is version 1; this co:op reads version 2 — run 'coop net setup'"
	if _, err := store.Qualification(id); err == nil || err.Error() != want {
		t.Fatalf("a setup record of version 1 = %v; want %q", err, want)
	}
	if records, err := store.Qualifications(context.Background()); err != nil || len(records) != 0 {
		t.Fatalf("listing with a version 1 setup record = %v, %v; want it skipped", records, err)
	}
}

// Only a record a newer equal one replaced is pruned, and only once it is old: a lone record of its
// kind stays however old, a recent superseded one stays, and a use mark whose record is gone goes.
func TestRemoveSupersededQualificationsKeepsEachKindsNewest(t *testing.T) {
	smoke, _ := qualificationFixture(t)
	newest, err := smoke.Complete(smokeDomain)
	if err != nil {
		t.Fatal(err)
	}
	now := newest.CompletedAt.Add(time.Minute)
	write := func(q Qualification) Qualification {
		t.Helper()
		q.ID = qualificationID(q)
		data, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		if err := smoke.store.publish("qualification-"+q.ID+".json", data, false); err != nil {
			t.Fatal(err)
		}
		return q
	}
	stale := newest
	stale.CompletedAt = now.Add(-ExecutionRetention - time.Hour)
	stale = write(stale)
	recent := newest
	recent.CompletedAt = now.Add(-time.Hour)
	recent = write(recent)
	lone := newest
	lone.Clients = lone.Clients[:1]
	lone.CompletedAt = stale.CompletedAt
	lone = write(lone)
	orphan := strings.Repeat("c", 64)
	if err := smoke.store.publish(qualificationHeldRecord(orphan), []byte("{}"), false); err != nil {
		t.Fatal(err)
	}
	if err := smoke.store.setRecordTime(qualificationHeldRecord(orphan), stale.CompletedAt); err != nil {
		t.Fatal(err)
	}
	removed, err := smoke.store.RemoveSupersededQualifications(context.Background(), now)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v; want the one stale superseded record", removed, err)
	}
	if _, err := smoke.store.Qualification(stale.ID); err == nil {
		t.Fatal("the stale superseded record survived")
	}
	for _, id := range []string{newest.ID, recent.ID, lone.ID} {
		if _, err := smoke.store.Qualification(id); err != nil {
			t.Fatalf("record %s was removed: %v", id, err)
		}
	}
	if _, err := smoke.store.root.Lstat(qualificationHeldRecord(orphan)); err == nil {
		t.Fatal("a use mark without its record survived")
	}
}
