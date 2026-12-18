package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
)

func diagnosticFixture(t *testing.T) (*Store, *Evidence, Execution) {
	t.Helper()
	s, old := executionFixture(t)
	mode := egress.Filtered
	policy, err := s.Admit(old.Project, Admission{InvocationMode: &mode, Operator: []egress.Input{{
		Rules: []egress.Rule{{To: egress.Destination{Domain: "api.example.com"}, Protocol: "tls", Ports: []int{443}},
			{To: egress.Destination{Domain: "*.example.net"}, Protocol: "tls", Ports: []int{443}}},
		Origin: egress.Origin{Kind: "operator", Name: "private-origin"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: old.Project, PolicyFingerprint: policy.Fingerprint,
		Runtime: "docker", DaemonID: "fixture-daemon", Endpoint: "unix:///fixture.sock",
		GatewayImage: old.GatewayImage, ClientImage: old.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	return s, fixtureEvidence(t, s), record
}

func TestNetworkWhyUsesOnlyRetainedPolicyAfterKeyAndProjectLoss(t *testing.T) {
	s, evidence, record := diagnosticFixture(t)
	// A new approval is not the captured run's policy, even when it denies all.
	if err := approve(s, record.Project, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Path(), "owner.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(record.Project); err != nil {
		t.Fatal(err)
	}
	before := inventory(t, s)
	for _, row := range []struct {
		domain  string
		allowed bool
	}{{"API.EXAMPLE.COM.", true}, {"child.example.net", true}, {"example.net", false}, {"denied.example.org", false}} {
		got, err := evidence.Why(record.ID, tlsQuery(row.domain), true)
		if err != nil || got.Allowed != row.allowed || got.Kind != "hypothetical" || got.Resolution != "not_evaluated" || got.CurrentPolicy != "not_evaluated" || got.Integrity != retainedIntegrity {
			t.Fatalf("wrong captured decision for %s: %+v %v", row.domain, got, err)
		}
		if row.allowed && (got.Rule == nil || len(got.Origins) != 1) {
			t.Fatal("matched captured provenance missing")
		}
	}
	redacted, err := evidence.Why(record.ID, tlsQuery("api.example.com"), false)
	if err != nil || !redacted.Withheld || redacted.Domain != "" || redacted.RuleID != "" || redacted.Rule != nil || len(redacted.Origins) != 0 {
		t.Fatal("hypothetical projection leaked destinations", redacted, err)
	}
	data, _ := json.Marshal(redacted)
	for _, secret := range []string{"api.example.com", "private-origin", record.Project, record.Endpoint} {
		if strings.Contains(string(data), secret) {
			t.Fatal("redacted explanation leaked private data")
		}
	}
	if !reflect.DeepEqual(before, inventory(t, s)) {
		t.Fatal("diagnostics wrote or regenerated state")
	}
}

func TestNetworkWhyRefusesCorruptOrSubstitutedPolicy(t *testing.T) {
	for _, change := range []string{"scope", "fingerprint", "mode", "duplicate-key", "missing"} {
		t.Run(change, func(t *testing.T) {
			s, evidence, record := diagnosticFixture(t)
			path := filepath.Join(s.Path(), "snapshot-"+record.Snapshot.PolicyFingerprint+".json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var policy egress.Snapshot
			if err := json.Unmarshal(data, &policy); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "scope":
				policy.Scope = strings.Repeat("f", 64)
			case "fingerprint":
				policy.Fingerprint = strings.Repeat("f", 64)
			case "mode":
				policy.Mode = egress.Open
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if change != "missing" {
				data, _ = json.Marshal(policy)
				if change == "duplicate-key" {
					data = append([]byte(`{"version":1,`), data[1:]...)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := evidence.Why(record.ID, tlsQuery("api.example.com"), true); err == nil {
				t.Fatal("substituted policy evidence accepted")
			}
		})
	}
}

func tlsQuery(domain string) PolicyQuery {
	return PolicyQuery{Domain: domain, Protocol: "tls", Port: 443}
}

func TestNetworkExplainPreservesObservedFactsAndDraftBoundary(t *testing.T) {
	s, evidence, record := diagnosticFixture(t)
	port := 443
	id := strings.Repeat("d", 32)
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.AsOf = 1, time.Now().UTC()
	snapshot.Denials = []networkview.Denial{{ID: id, Source: "guard", Sequence: 1, Basis: "observed", Kind: "tls_denied",
		Reason: "unapproved_name", Name: "denied.example.org", Service: "web", Port: &port, At: snapshot.AsOf,
		Candidate: &networkview.Candidate{ID: strings.Repeat("c", 32), EvidenceID: id, PolicyFingerprint: snapshot.PolicyFingerprint,
			Rule: egress.Rule{To: egress.Destination{Domain: "denied.example.org"}, Protocol: "tls", Ports: []int{443}}, AppliesTo: "next_run"}}}
	if _, err := s.AcceptSnapshot(context.Background(), record.ID, record.Revision, snapshot); err != nil {
		t.Fatal(err)
	}
	got, err := evidence.Explain(record.ID, id, true)
	if err != nil || got.CandidateState != "draft_not_approved" || got.Event.Candidate == nil || got.Event.Service != "web" || got.Kind != "observed" || got.Event.At != snapshot.AsOf || got.PolicyFingerprint != snapshot.PolicyFingerprint {
		t.Fatal("observed explanation lost its binding", got, err)
	}
	redacted, err := evidence.Explain(record.ID, id, false)
	data, _ := json.Marshal(redacted)
	if err != nil || redacted.CandidateState != "withheld" || redacted.Event.Candidate != nil || redacted.Event.Service != "web" || strings.Contains(string(data), "denied.example.org") {
		t.Fatal("redacted explanation leaked a draft", err)
	}
	if _, err := evidence.Explain(record.ID, strings.Repeat("e", 32), true); !errors.Is(err, ErrEventNotRetained) {
		t.Fatal("missing detail invented an explanation", err)
	}
	// Recorded event explanations need neither a current key nor retained policy detail.
	if err := os.Remove(filepath.Join(s.Path(), "snapshot-"+snapshot.PolicyFingerprint+".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.Explain(record.ID, id, true); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"dns", "protected", "evidence", "policy", "wildcard", "port"} {
		copy := snapshot.Project(true).Denials[0]
		switch change {
		case "dns":
			copy.Kind, copy.Port = "dns_denied", nil
		case "protected":
			copy.Reason = "protected_destination"
		case "evidence":
			copy.Candidate.EvidenceID = strings.Repeat("e", 32)
		case "policy":
			copy.Candidate.PolicyFingerprint = strings.Repeat("f", 64)
		case "wildcard":
			copy.Candidate.Rule.To.Domain = "*.example.org"
		case "port":
			copy.Candidate.Rule.Ports = []int{8443}
		}
		if validateDiagnosticDenial(copy, snapshot.PolicyFingerprint) == nil {
			t.Fatalf("accepted invalid %s draft", change)
		}
	}
	dns := snapshot.Project(true).Denials[0]
	dns.Kind, dns.Port, dns.Candidate = "dns_denied", nil, nil
	if err := validateDiagnosticDenial(dns, snapshot.PolicyFingerprint); err != nil || dns.Port != nil {
		t.Fatal("DNS-only evidence invented a transport", err)
	}
}

// A sign-in broker refusal keeps the class of the request it refused, so `coop net blocked` can say
// which one. The class goes with the destination when destinations are withheld, and a retained one
// that the broker's classifier could not have written is not evidence.
func TestNetworkExplainKeepsTheRefusedRequestClass(t *testing.T) {
	s, evidence, record := diagnosticFixture(t)
	id := strings.Repeat("d", 32)
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.AsOf = 1, time.Now().UTC()
	class := "GET /backend-api/ps/plugins/list?limit&pageToken&scope"
	snapshot.Denials = []networkview.Denial{{ID: id, Source: "guard", Sequence: 1, Basis: "observed", Kind: "admission_failed",
		Reason: "native_broker_request_refused", Name: "chatgpt.com", Request: class, At: snapshot.AsOf}}
	if _, err := s.AcceptSnapshot(context.Background(), record.ID, record.Revision, snapshot); err != nil {
		t.Fatal(err)
	}
	got, err := evidence.Explain(record.ID, id, true)
	if err != nil || got.Event.Request != class || got.Message != DiagnosticReason("native_broker_request_refused") {
		t.Fatalf("the refused request was lost: %+v %v", got, err)
	}
	if redacted, err := evidence.Explain(record.ID, id, false); err != nil || redacted.Event.Request != "" {
		t.Fatalf("a withheld destination kept its request: %+v %v", redacted, err)
	}
	for name, change := range map[string]func(*networkview.Denial){
		"another kind": func(d *networkview.Denial) { d.Kind = "dns_denied" },
		"an escape":    func(d *networkview.Denial) { d.Request = "GET /\x1b[31m" },
		"a quote":      func(d *networkview.Denial) { d.Request = `GET /"x"` },
		"too long":     func(d *networkview.Denial) { d.Request = "GET /" + strings.Repeat("a", networkview.MaxRequestClass) },
	} {
		denial := snapshot.Denials[0]
		change(&denial)
		if validateDiagnosticDenial(denial, snapshot.PolicyFingerprint) == nil {
			t.Errorf("accepted a request class with %s: %q", name, denial.Request)
		}
	}
}

// The filter records each IPv4 connection it refuses, and a socket caught connecting is the record
// for the rest: either is a direct TCP attempt, and it carries the port it was refused on.
func TestDirectAttemptsFromTheFilterOrASocketSampleAreExplainable(t *testing.T) {
	port := 8443
	for _, source := range []string{"kernel", "socket-inventory"} {
		attempt := networkview.Denial{ID: strings.Repeat("d", 32), Source: source, Sequence: 1, Basis: "observed-socket-and-captured-policy",
			Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Name: "example.com", Peer: "104.20.23.154:8443", Port: &port, At: time.Now().UTC()}
		if err := validateDiagnosticDenial(attempt, strings.Repeat("f", 64)); err != nil {
			t.Errorf("a %s direct attempt was refused: %v", source, err)
		}
		for name, change := range map[string]func(*networkview.Denial){
			"kind":  func(d *networkview.Denial) { d.Kind = "tls_denied" },
			"basis": func(d *networkview.Denial) { d.Basis = "observed" },
			"port":  func(d *networkview.Denial) { d.Port = nil },
			"peer":  func(d *networkview.Denial) { d.Peer = "104.20.23.154:443" },
		} {
			changed := attempt
			change(&changed)
			if validateDiagnosticDenial(changed, strings.Repeat("f", 64)) == nil {
				t.Errorf("a %s direct attempt with a wrong %s was accepted", source, name)
			}
		}
	}
}

func TestNetworkWhyRawAddressUsesRetainedPolicyAndRedacts(t *testing.T) {
	s, old := executionFixture(t)
	mode := egress.Filtered
	policy, err := s.Admit(old.Project, Admission{InvocationMode: &mode, Operator: []egress.Input{{Rules: []egress.Rule{
		{To: egress.Destination{CIDR: "10.0.0.0/8"}, Protocol: "tcp", Ports: []int{5432}},
		{To: egress.Destination{CIDR: "10.0.0.0/8"}, Protocol: "udp", Ports: []int{5353}},
		{To: egress.Destination{CIDR: "10.0.0.0/8"}, Protocol: "icmp", Types: []string{"echo-request"}},
	}, Origin: egress.Origin{Kind: "operator", Name: "private-raw-origin"}}}})
	if err != nil {
		t.Fatal(err)
	}
	var records []Execution
	for _, protected := range [][]netip.Prefix{nil, {netip.MustParsePrefix("10.42.0.0/16")}} {
		record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: old.Project, PolicyFingerprint: policy.Fingerprint, Runtime: "docker", DaemonID: "fixture-daemon", Endpoint: "unix:///fixture.sock", GatewayImage: old.GatewayImage, ClientImage: old.ClientImage, Protected: protected})
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	evidence := fixtureEvidence(t, s)
	if err := approve(s, old.Project, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Path(), "owner.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(old.Project); err != nil {
		t.Fatal(err)
	}
	before := inventory(t, s)
	for _, record := range records {
		scope := "not-retained"
		if len(record.Protected) != 0 {
			scope = "run-host-inventory"
		}
		for _, row := range []struct {
			address, protocol string
			port              int
			allowed           bool
			reason            string
		}{
			{"10.1.2.3", "tcp", 5432, true, "rule_allowed"}, {"10.1.2.3", "udp", 5353, true, "rule_allowed"}, {"10.1.2.3", "icmp", 0, true, "rule_allowed"},
			{"10.1.2.3", "tcp", 5433, false, "port_not_allowed"}, {"11.1.2.3", "tcp", 5432, false, "address_not_allowed"}, {"127.0.0.1", "tcp", 5432, false, "protected_destination"},
		} {
			q := PolicyQuery{Address: netip.MustParseAddr(row.address), Protocol: row.protocol, Port: row.port}
			got, err := evidence.Why(record.ID, q, true)
			if err != nil || got.Allowed != row.allowed || got.Reason != row.reason || got.Peer != row.address || got.ProtectedScope != scope || got.Protocol != row.protocol || got.Port != row.port || got.PolicyFingerprint != policy.Fingerprint || got.CurrentPolicy != "not_evaluated" || got.Integrity != retainedIntegrity {
				t.Fatalf("raw decision: %+v %v", got, err)
			}
			if row.allowed && (got.Rule == nil || got.Rule.To.CIDR != "10.0.0.0/8" || got.Rule.Protocol != row.protocol || len(got.Origins) != 1 || got.Origins[0].Name != "private-raw-origin") {
				t.Fatalf("missing provenance: %+v", got)
			}
			redacted, err := evidence.Why(record.ID, q, false)
			if err != nil || !redacted.Withheld || redacted.Peer != "" || redacted.Domain != "" || redacted.RuleID != "" || redacted.Rule != nil || len(redacted.Origins) != 0 || redacted.Allowed != got.Allowed || redacted.Reason != got.Reason {
				t.Fatalf("raw disclosure: %+v %v", redacted, err)
			}
		}
		got, err := evidence.Why(record.ID, PolicyQuery{Address: netip.MustParseAddr("10.42.1.1"), Protocol: "tcp", Port: 5432}, true)
		if err != nil || got.Allowed != (len(record.Protected) == 0) || len(record.Protected) != 0 && got.Reason != "protected_destination" {
			t.Fatalf("retained host protection: %+v %v", got, err)
		}
	}
	if !reflect.DeepEqual(before, inventory(t, s)) {
		t.Fatal("diagnostics wrote state")
	}
}

// A `service:` rule names no address: the gateway grants the one the launch bound to it, before the
// protected drop. The run record keeps that binding, so `coop net check` answers what the kernel
// allowed, and every other query keeps the reason a run without the binding gives.
func TestNetworkWhyAllowsAnApprovedServiceAddress(t *testing.T) {
	s, old := executionFixture(t)
	mode := egress.Filtered
	policy, err := s.Admit(old.Project, Admission{InvocationMode: &mode, Operator: []egress.Input{{Rules: []egress.Rule{
		{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
		{To: egress.Destination{Service: "stats"}, Protocol: "udp", Ports: []int{8125}},
	}, Origin: egress.Origin{Kind: "operator", Name: "private-service-origin"}}}})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, grant := range policy.Grants {
		ids[grant.Rule.To.Service] = grant.ID
	}
	bindings := []ServiceAddress{{Name: "db", RuleID: ids["db"], Address: netip.MustParseAddr("172.30.0.5")},
		{Name: "stats", RuleID: ids["stats"], Address: netip.MustParseAddr("172.30.0.6")}}
	// The services live in the runtime's own subnet, which the run protects.
	spec := ExecutionSpec{Project: old.Project, PolicyFingerprint: policy.Fingerprint, Runtime: "docker", DaemonID: "fixture-daemon", Endpoint: "unix:///fixture.sock",
		GatewayImage: old.GatewayImage, ClientImage: old.ClientImage, Protected: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/16")}}
	unbound, err := executionSmoke(t, s).CreateExecution(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Services = bindings
	bound, err := executionSmoke(t, s).CreateExecution(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	evidence := fixtureEvidence(t, s)
	for _, row := range []struct {
		address, protocol string
		port              int
		service           string // the rule that allows it, "" for a refusal
	}{
		{"172.30.0.5", "tcp", 5432, "db"}, {"172.30.0.6", "udp", 8125, "stats"},
		{"172.30.0.5", "tcp", 5433, ""}, {"172.30.0.5", "udp", 5432, ""}, {"172.30.0.5", "icmp", 0, ""}, {"172.30.0.5", "tcp", 8125, ""},
		{"172.30.0.7", "tcp", 5432, ""}, {"172.30.0.6", "tcp", 8125, ""}, {"172.30.0.6", "tcp", 5432, ""},
	} {
		q := PolicyQuery{Address: netip.MustParseAddr(row.address), Protocol: row.protocol, Port: row.port}
		before, err := evidence.Why(unbound.ID, q, true)
		if err != nil || before.Allowed || before.Reason != "protected_destination" {
			t.Fatalf("%+v without a binding: %+v %v", row, before, err)
		}
		got, err := evidence.Why(bound.ID, q, true)
		if err != nil {
			t.Fatal(err)
		}
		if row.service == "" {
			if got.Allowed || got.Reason != before.Reason || got.RuleID != "" || got.Rule != nil {
				t.Fatalf("%+v: a binding changed the refusal: %+v", row, got)
			}
			continue
		}
		if !got.Allowed || got.Reason != "rule_allowed" || got.RuleID != ids[row.service] || got.Rule == nil || got.Rule.To.Service != row.service ||
			got.Rule.Protocol != row.protocol || len(got.Origins) != 1 || got.Origins[0].Name != "private-service-origin" || got.Peer != row.address {
			t.Fatalf("%+v: the bound service address was not allowed by its rule: %+v", row, got)
		}
		redacted, err := evidence.Why(bound.ID, q, false)
		if err != nil || !redacted.Allowed || redacted.Reason != "rule_allowed" || redacted.Peer != "" || redacted.RuleID != "" || redacted.Rule != nil || len(redacted.Origins) != 0 {
			t.Fatalf("%+v: service disclosure: %+v %v", row, redacted, err)
		}
	}

	// A record written before runs kept their bindings reads, and answers as before.
	data, err := os.ReadFile(filepath.Join(s.Path(), "execution-"+unbound.ID+".json"))
	if err != nil || strings.Contains(string(data), `"services"`) {
		t.Fatalf("a run without services wrote a services field: %s %v", data, err)
	}
	if read, err := evidence.Execution(unbound.ID); err != nil || read.Services != nil {
		t.Fatalf("an older record did not read: %+v %v", read.Services, err)
	}
	if read, err := evidence.Execution(bound.ID); err != nil || !reflect.DeepEqual(read.Services, bindings) {
		t.Fatalf("the bindings did not survive the record: %+v %v", read.Services, err)
	}

	// The record accepts only bindings the gateway's launch check would.
	for name, change := range map[string]func(*ServiceAddress){
		"no name":          func(b *ServiceAddress) { b.Name = "" },
		"a bad rule id":    func(b *ServiceAddress) { b.RuleID = "db" },
		"an IPv6 address":  func(b *ServiceAddress) { b.Address = netip.MustParseAddr("fd00::5") },
		"a fixed denial":   func(b *ServiceAddress) { b.Address = netip.MustParseAddr("127.0.0.5") },
		"a duplicate rule": func(b *ServiceAddress) { b.RuleID = ids["stats"] },
	} {
		spec.Services = slices.Clone(bindings)
		change(&spec.Services[0])
		if _, err := executionSmoke(t, s).CreateExecution(context.Background(), spec); err == nil {
			t.Errorf("a record took a service binding with %s", name)
		}
	}
}

func TestPolicyQueryRejectsAmbiguousRawAddress(t *testing.T) {
	for _, query := range []PolicyQuery{
		{Domain: "example.com", Address: netip.MustParseAddr("10.1.2.3"), Protocol: "tcp", Port: 22},
		{Address: netip.MustParseAddr("10.1.2.3"), Protocol: "unknown", Port: 22},
		{Address: netip.MustParseAddr("10.1.2.3"), Protocol: "icmp", Port: 22},
		{Address: netip.MustParseAddr("::ffff:10.1.2.3"), Protocol: "tcp", Port: 22},
		{Address: netip.MustParseAddr("fe80::1%en0"), Protocol: "tcp", Port: 22},
		{Address: netip.MustParseAddr("10.1.2.3"), Protocol: "tcp", Port: 0},
		{Address: netip.MustParseAddr("10.1.2.3"), Protocol: "udp", Port: 65536},
	} {
		if err := query.Validate(); err == nil {
			t.Errorf("accepted query: %+v", query)
		}
	}
}

// The gateway's SSH route records each refusal with the host and port its CONNECT named, and each
// cause explains itself; an SSH refusal never carries a network-rule draft.
func TestSSHRouteRefusalsAreExplainable(t *testing.T) {
	s, evidence, record := diagnosticFixture(t)
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.AsOf = 1, time.Now().UTC()
	port := 22
	for i, reason := range []string{"ssh_host_unapproved", "ssh_address_not_public", "ssh_address_literal", "ssh_request_invalid"} {
		denial := networkview.Denial{ID: strings.Repeat(string(rune('a'+i)), 32), Source: "guard", Sequence: networkview.Count(i + 1), Basis: "observed",
			Kind: "ssh_denied", Reason: reason, Port: &port, At: snapshot.AsOf}
		if reason == "ssh_host_unapproved" || reason == "ssh_address_not_public" {
			denial.Name = "deploy.example.com"
		}
		snapshot.Denials = append(snapshot.Denials, denial)
	}
	if _, err := s.AcceptSnapshot(context.Background(), record.ID, record.Revision, snapshot); err != nil {
		t.Fatal(err)
	}
	for _, denial := range snapshot.Denials {
		got, err := evidence.Explain(record.ID, denial.ID, true)
		if err != nil || got.Event.Reason != denial.Reason || got.Message != DiagnosticReason(denial.Reason) || !KnownReason(denial.Reason) ||
			got.Event.Port == nil || *got.Event.Port != 22 || got.CandidateState != "none" {
			t.Fatalf("%s: %+v %v", denial.Reason, got, err)
		}
	}
	if got := DiagnosticReason("ssh_host_unapproved"); got != "co:op refused SSH to this host because box.ssh does not list it." {
		t.Fatalf("unapproved host sentence = %q", got)
	}
	for name, change := range map[string]func(*networkview.Denial){
		"a port out of range": func(d *networkview.Denial) { bad := 0; d.Port = &bad },
		"a draft rule": func(d *networkview.Denial) {
			d.Candidate = &networkview.Candidate{ID: strings.Repeat("c", 32), EvidenceID: d.ID, PolicyFingerprint: snapshot.PolicyFingerprint,
				Rule: egress.Rule{To: egress.Destination{Domain: "deploy.example.com"}, Protocol: "tls", Ports: []int{22}}, AppliesTo: "next_run"}
		},
		"another basis": func(d *networkview.Denial) { d.Basis = "observed-socket-and-captured-policy" },
	} {
		denial := snapshot.Denials[0]
		change(&denial)
		if validateDiagnosticDenial(denial, snapshot.PolicyFingerprint) == nil {
			t.Errorf("accepted an SSH refusal with %s", name)
		}
	}
}
