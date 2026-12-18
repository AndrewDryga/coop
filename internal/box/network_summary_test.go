package box

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
)

func denial(id, name, kind string, candidate bool) networkview.Denial {
	d := networkview.Denial{ID: id, Source: "guard", Sequence: 1, Basis: "observed", At: time.Unix(1, 0).UTC(),
		Kind: kind, Reason: "unapproved_name", Name: name}
	if candidate {
		d.Candidate = &networkview.Candidate{ID: id, EvidenceID: id, AppliesTo: "next_run",
			Rule: egress.Rule{To: egress.Destination{Domain: name}, Protocol: "tls", Ports: []int{443}}}
	}
	return d
}

func TestRunReportGroupsRefusalsByDestinationAndBasis(t *testing.T) {
	snapshot := networkview.Snapshot{Denials: []networkview.Denial{
		denial("a1", "example.org", "dns_denied", false),
		denial("a2", "example.org", "dns_denied", false),
		denial("a3", "example.org", "tls_denied", true),
		denial("a4", "other.example", "dns_denied", false),
	}}
	report := networkRunReport("run1", snapshot)
	want := []string{"example.org (dns) ×2", "example.org (tls)", "other.example (dns)"}
	// The count stays a number, so the loop's closing summary can add it up
	// across runs instead of parsing a rendered line.
	if report.Denials[0].Count != 2 || report.Denials[0].Destination != "example.org" || report.Denials[0].Basis != "dns" {
		t.Errorf("grouped denial = %+v, want example.org/dns counted twice", report.Denials[0])
	}
	if len(report.Denials) != len(want) {
		t.Fatalf("denial lines = %q, want %q", report.Denials, want)
	}
	for i, line := range want {
		if got := report.Denials[i].String(); got != line {
			t.Errorf("denial line %d = %q, want %q", i, got, line)
		}
	}
	// The refusal that carries a draft rule is the one worth opening, even
	// though an earlier event was retained first.
	if report.Event != "a3" {
		t.Errorf("explain pointer = %q, want the drafted event a3", report.Event)
	}
	if report.Quiet() {
		t.Error("a run with refusals must not report as quiet")
	}
}

// Coop's credential broker refuses a provider request that overlaps a slow read of the agent's
// sign-in, and keeps the provider allowed. Those refusals are tagged so the loop can say so, and
// still reported. One refusal for any other reason keeps a destination a real block, and neither
// the explain pointer nor the destination bound is spent on a slow read.
func TestRunReportTagsRefusalsFromASlowSignInRead(t *testing.T) {
	slow := func(id, name string) networkview.Denial {
		d := denial(id, name, "admission_failed", false)
		d.Reason = "native_account_unavailable"
		return d
	}
	revoked := denial("r1", "api.anthropic.com", "admission_failed", false)
	revoked.Reason = "native_broker_revoked"
	report := networkRunReport("run1", networkview.Snapshot{Denials: []networkview.Denial{
		slow("s1", "chatgpt.com"), slow("s2", "chatgpt.com"), slow("s3", "api.anthropic.com"), revoked,
	}})
	want := []NetworkDenial{
		{Destination: "chatgpt.com", Name: "chatgpt.com", Basis: "admission", Count: 2, SlowSignIn: true},
		{Destination: "api.anthropic.com", Name: "api.anthropic.com", Basis: "admission", Count: 2},
	}
	if !reflect.DeepEqual(report.Denials, want) {
		t.Fatalf("denials = %+v, want %+v", report.Denials, want)
	}
	if report.Event != "r1" {
		t.Errorf("explain pointer = %q, want the revoked refusal r1, not a slow read", report.Event)
	}
	only := networkRunReport("run1", networkview.Snapshot{Denials: []networkview.Denial{slow("s1", "chatgpt.com")}})
	if only.Quiet() || len(only.Denials) != 1 || !only.Denials[0].SlowSignIn || only.Event != "" {
		t.Errorf("slow-read-only report = %+v, want one tagged refusal, still reported, with nothing to open", only)
	}
	var full []networkview.Denial
	for i := range maxSummaryDenials + 1 {
		full = append(full, denial("id"+strconv.Itoa(i), "host"+strconv.Itoa(i)+".example", "dns_denied", false))
	}
	bounded := networkRunReport("run1", networkview.Snapshot{Denials: append(full, slow("s9", "chatgpt.com"))})
	if len(bounded.Denials) != maxSummaryDenials+1 || bounded.Omitted != 1 || !bounded.Denials[maxSummaryDenials].SlowSignIn {
		t.Errorf("bounded denials = %+v, omitted %d, want %d blocked destinations, the slow read and 1 omitted",
			bounded.Denials, bounded.Omitted, maxSummaryDenials)
	}
}

func TestRunReportBoundsDestinationsAndCountsTheRest(t *testing.T) {
	var denials []networkview.Denial
	for i := range maxSummaryDenials + 3 {
		denials = append(denials, denial("id"+strconv.Itoa(i), "host"+strconv.Itoa(i)+".example", "dns_denied", false))
	}
	report := networkRunReport("run1", networkview.Snapshot{Denials: denials})
	if len(report.Denials) != maxSummaryDenials {
		t.Fatalf("printed %d destinations, want the %d-line bound", len(report.Denials), maxSummaryDenials)
	}
	if report.Omitted != 3 {
		t.Errorf("omitted = %d, want 3", report.Omitted)
	}
}

// A metric nobody measured is UNKNOWN. Printing 0 would claim the run sent
// nothing, which is a different statement from "no counter was retained".
func TestRunReportNeverFabricatesZeroTraffic(t *testing.T) {
	report := networkRunReport("run1", networkview.Snapshot{})
	if !strings.Contains(report.Allowed, "UNKNOWN") {
		t.Fatalf("allowed line = %q, want UNKNOWN with no counters", report.Allowed)
	}
	if !report.Quiet() {
		t.Error("a run with no refusals and no alerts must be quiet")
	}
	sent := networkview.Count(12)
	partial := networkRunReport("run1", networkview.Snapshot{Counters: &networkview.Counters{SentBytes: &sent}})
	if !strings.Contains(partial.Allowed, "12 B sent") || !strings.Contains(partial.Allowed, "UNKNOWN received") {
		t.Errorf("allowed line = %q, want the measured value and UNKNOWN for the rest", partial.Allowed)
	}
}

func TestRunReportSummarizesAlerts(t *testing.T) {
	snapshot := networkview.Snapshot{Alerts: []networkview.Alert{
		{ID: "x", Category: "denial_burst_dns", Severity: "warning", State: "open", WindowMillis: 5000,
			Threshold: networkview.AlertThreshold{Value: 20, Unit: "denied_dns_queries"}, Facts: networkview.AlertFacts{DNSQueries: 24}},
		{ID: "y", Category: "health_resolver", Severity: "warning", State: "open", WindowMillis: 5000,
			Threshold: networkview.AlertThreshold{Value: 5000, Unit: "unhealthy_milliseconds"},
			Facts:     networkview.AlertFacts{HealthStatus: "degraded", Reason: "last_lookup_exchange_failed"}},
	}}
	report := networkRunReport("run1", snapshot)
	if len(report.Alerts) != 2 {
		t.Fatalf("alerts = %q", report.Alerts)
	}
	for _, want := range []string{"a burst of blocked DNS lookups", "warning", "24 in 5s", "over a threshold of 20"} {
		if !strings.Contains(report.Alerts[0], want) {
			t.Errorf("alert line %q is missing %q", report.Alerts[0], want)
		}
	}
	if want := "DNS resolution was degraded for at least 5s (warning) — its last lookup failed"; report.Alerts[1] != want {
		t.Errorf("health alert = %q, want %q", report.Alerts[1], want)
	}
	for _, alert := range report.Alerts {
		if strings.Contains(alert, "_") {
			t.Errorf("alert line %q still carries a raw code", alert)
		}
	}
	if report.Quiet() {
		t.Error("an alert alone must break the quiet line")
	}
}

func TestInstructionNoteStatesPolicyAndTheWayToAsk(t *testing.T) {
	policy := egress.Snapshot{Mode: egress.Filtered, Grants: []egress.Grant{
		{ID: "1", Rule: egress.Rule{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{443}},
			Origins: []egress.Origin{{Kind: "operator", Name: "allow-domain"}}},
		{ID: "2", Rule: egress.Rule{To: egress.Destination{Domain: "api.anthropic.com"}, Protocol: "tls", Ports: []int{443}},
			Origins: []egress.Origin{{Kind: "provider", Provider: "claude"}}},
		{ID: "3", Rule: egress.Rule{To: egress.Destination{Domain: "statsig.anthropic.com"}, Protocol: "tls", Ports: []int{443}},
			Origins: []egress.Origin{{Kind: "provider", Provider: "claude"}}},
	}}
	note := networkInstructionNote(policy, false)
	for _, want := range []string{"# Network (coop restricted egress)", "example.com tls/443", "claude core endpoints",
		"box.egress_rules", "coop approve"} {
		if !strings.Contains(note, want) {
			t.Errorf("instruction note is missing %q:\n%s", want, note)
		}
	}
	// A provider's maintained hostnames are the release's business; repeating
	// each one is context every turn pays for.
	if strings.Contains(note, "statsig.anthropic.com") || strings.Contains(note, "api.anthropic.com") {
		t.Errorf("note expands a provider bundle instead of summarizing it:\n%s", note)
	}
	if lines := strings.Count(strings.TrimSpace(note), "\n") + 1; lines > 12 {
		t.Errorf("instruction note is %d lines; it is context every turn pays for:\n%s", lines, note)
	}
}

// A controller job reads neither the project file nor this host's approvals, so its agent is not
// sent to either; it still learns that nothing in the box can widen the list.
func TestInstructionNoteForAControllerJobNamesNoProjectRemedy(t *testing.T) {
	policy := egress.Snapshot{Mode: egress.Filtered, Grants: []egress.Grant{
		{ID: "1", Rule: egress.Rule{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{443}},
			Origins: []egress.Origin{{Kind: "operator", Name: "allow-domain"}}},
	}}
	note := networkInstructionNote(policy, true)
	for _, banned := range []string{"project.yaml", "egress_rules", "coop approve"} {
		if strings.Contains(note, banned) {
			t.Errorf("controller-job note names %q, which cannot change its rules:\n%s", banned, note)
		}
	}
	for _, want := range []string{"example.com tls/443", "came with this job", "nothing in here can allow"} {
		if !strings.Contains(note, want) {
			t.Errorf("controller-job note is missing %q:\n%s", want, note)
		}
	}
}

// A brokered account's provider has no grant, so a run with no project rules still lists it, and the
// list is never empty; a provider bundle in the policy names the provider itself.
func TestInstructionNoteNamesTheBrokeredProvider(t *testing.T) {
	note := networkInstructionNote(egress.Snapshot{Mode: egress.Filtered}, false)
	if !strings.Contains(note, "- the agent's own provider, which co:op reaches for it\n") {
		t.Errorf("a run with no rules lists nothing it can reach:\n%s", note)
	}
	withBundle := networkInstructionNote(egress.Snapshot{Mode: egress.Filtered, Grants: []egress.Grant{
		{ID: "1", Rule: egress.Rule{To: egress.Destination{Domain: "api.anthropic.com"}, Protocol: "tls", Ports: []int{443}},
			Origins: []egress.Origin{{Kind: "provider", Provider: "claude"}}},
	}}, false)
	if strings.Contains(withBundle, "agent's own provider") || !strings.Contains(withBundle, "claude core endpoints") {
		t.Errorf("a provider bundle should name the provider once:\n%s", withBundle)
	}
}

func TestInstructionNoteIsOnlyForFilteredRuns(t *testing.T) {
	for _, mode := range []egress.Mode{egress.Open, egress.None, ""} {
		if note := networkInstructionNote(egress.Snapshot{Mode: mode}, false); note != "" {
			t.Errorf("mode %q produced a network note: %q", mode, note)
		}
	}
}

func TestInstructionNoteBoundsTheDestinationList(t *testing.T) {
	var grants []egress.Grant
	for i := range maxNoteGrants + 4 {
		name := "host" + strconv.Itoa(i) + ".example"
		grants = append(grants, egress.Grant{ID: name, Rule: egress.Rule{To: egress.Destination{Domain: name},
			Protocol: "tls", Ports: []int{443}}, Origins: []egress.Origin{{Kind: "project"}}})
	}
	note := networkInstructionNote(egress.Snapshot{Mode: egress.Filtered, Grants: grants}, false)
	if !strings.Contains(note, "and 4 more allowed destination(s)") {
		t.Errorf("note does not bound its list:\n%s", note)
	}
}

// A refused raw packet has no destination to name, so it produces no denial row
// — but a run that hit the boundary must never print "nothing was refused".
func TestRunReportCountsRawRefusalsAsHittingTheBoundary(t *testing.T) {
	denied, protected := networkview.Count(4), networkview.Count(1)
	report := networkRunReport("run1", networkview.Snapshot{Counters: &networkview.Counters{DeniedPackets: &denied, ProtectedPackets: &protected}})
	if report.Quiet() {
		t.Fatal("a run with refused packets reported as quiet")
	}
	if report.RawPackets != 4 {
		t.Errorf("RawPackets = %d, want 4", report.RawPackets)
	}
	if want := "4 packets were blocked, and co:op did not record where they were going"; report.Raw != want || report.RawAdvice == "" {
		t.Errorf("raw = %q with advice %q, want %q with advice", report.Raw, report.RawAdvice, want)
	}
	// Beside a direct connection's own row the count is a total, as coop net inspect says.
	direct := networkRunReport("run1", networkview.Snapshot{
		Counters: &networkview.Counters{DeniedPackets: &denied, ProtectedPackets: &protected},
		Denials:  []networkview.Denial{{ID: "d1", Kind: "direct_tcp_attempt", Peer: "10.0.0.5"}},
	})
	if want := "4 packets were dropped in all, direct connections included"; direct.Raw != want || direct.RawAdvice != "" {
		t.Errorf("raw beside a direct connection = %q with advice %q, want %q alone", direct.Raw, direct.RawAdvice, want)
	}
	// Zero refused packets is a measurement, not a boundary hit.
	zero := networkview.Count(0)
	quiet := networkRunReport("run1", networkview.Snapshot{Counters: &networkview.Counters{DeniedPackets: &zero, ProtectedPackets: &zero}})
	if !quiet.Quiet() || quiet.RawPackets != 0 {
		t.Error("a measured zero was reported as a refusal")
	}
}

// A refusal at Coop's OWN listeners is counted apart from the destinations a run
// could not reach: it names none. The summary still has something to say — an
// iteration that only hit the gateway is not quiet — and the destination it does
// list keeps the name a lookup command needs.
func TestRunReportKeepsCoopsOwnGatewayOutOfTheDestinations(t *testing.T) {
	port := 15443
	snapshot := networkview.Snapshot{Denials: []networkview.Denial{
		{ID: "d1", Kind: "tls_denied", Reason: "tls_direct_dial_refused", Port: &port},
		{ID: "d2", Kind: "tls_denied", Reason: "tls_direct_dial_refused", Port: &port},
		{ID: "d3", Kind: "dns_denied", Reason: "dns_query_invalid"},
		{ID: "d4", Kind: "dns_denied", Reason: "unapproved_name", Name: "blocked.example"},
	}}
	report := networkRunReport("run1", snapshot)
	if report.Gateway != 3 {
		t.Errorf("counted %d refusals at co:op's own gateway, want 3", report.Gateway)
	}
	if len(report.Denials) != 1 || report.Denials[0].Destination != "blocked.example" || report.Denials[0].Name != "blocked.example" {
		t.Fatalf("destinations = %+v, want only the named one", report.Denials)
	}
	for _, denial := range report.Denials {
		if denial.Destination == "name withheld" {
			t.Errorf("a refusal that named nothing was reported as a destination: %+v", denial)
		}
	}
	// Only the gateway's own refusals: still not quiet, still no destination.
	only := networkRunReport("run1", networkview.Snapshot{Denials: snapshot.Denials[:3]})
	if only.Quiet() || len(only.Denials) != 0 || only.Gateway != 3 {
		t.Errorf("gateway-only report = %+v, want 3 gateway refusals and no destinations", only)
	}
	// A destination the evidence withheld is still a destination, and carries no
	// name for a lookup to use.
	withheld := networkRunReport("run1", networkview.Snapshot{Denials: []networkview.Denial{
		{ID: "d5", Kind: "tls_denied", Reason: "tls_direct_dial_refused", DestinationID: "abc123", Port: &port}}})
	if withheld.Gateway != 0 || len(withheld.Denials) != 1 || withheld.Denials[0].Name != "" {
		t.Errorf("withheld destination = %+v, want one unnamed destination", withheld)
	}
}
