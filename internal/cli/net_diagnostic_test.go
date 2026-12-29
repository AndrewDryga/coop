package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/ui"
)

const netTestEventID = "0123456789abcdef0123456789abcdef"

// Acceptance: check accepts an HTTPS URL or an exact host and reduces it to
// the hostname and effective port; --run is optional; an address still needs
// its transport and a recorded run. explain takes the host a person
// recognizes, or an exact event id with its run.
func TestDiagnosticArgsAcceptURLsHostsAndOptionalRuns(t *testing.T) {
	opts, err := parseNetDiagnosticArgs("check", []string{"https://Docs.Example.COM:8443/path?x=1", "--json"})
	if err != nil {
		t.Fatalf("parseNetDiagnosticArgs: %v", err)
	}
	if opts.query != "docs.example.com" || opts.policy.Port != 8443 || opts.policy.Protocol != "tls" || opts.run != "" || !opts.json {
		t.Errorf("parsed = %+v", opts)
	}
	if opts, err := parseNetDiagnosticArgs("check", []string{"example.com", "--run", "e644"}); err != nil || opts.policy.Port != 443 || opts.run != "e644" {
		t.Errorf("host with a run = (%+v, %v)", opts, err)
	}
	if opts, err := parseNetDiagnosticArgs("check", []string{"example.com:853"}); err != nil || opts.policy.Port != 853 {
		t.Errorf("host:port = (%+v, %v)", opts, err)
	}
	for _, bad := range [][]string{
		{"http://example.com"}, {"*.example.com"}, {}, {"10.0.0.1", "--protocol", "tcp", "--port", "22"}, {"10.0.0.1", "--run", "abc"},
		{"example.com", "--redact"}, {"example.com", "example.org"},
	} {
		if _, err := parseNetDiagnosticArgs("check", bad); err == nil {
			t.Errorf("check accepted %q", bad)
		}
	}
	if opts, err := parseNetDiagnosticArgs("check", []string{"10.0.0.1", "--protocol", "tcp", "--port", "22", "--run", "abc"}); err != nil || !opts.policy.Address.IsValid() {
		t.Errorf("an address against a run = (%+v, %v)", opts, err)
	}
	if opts, err := parseNetDiagnosticArgs("explain", []string{"https://Registry.Example.com/"}); err != nil || opts.query != "registry.example.com" || opts.run != "" {
		t.Errorf("explain by host = (%+v, %v)", opts, err)
	}
	if _, err := parseNetDiagnosticArgs("explain", []string{netTestEventID}); err == nil {
		t.Error("an event id without its run was accepted")
	}
	if opts, err := parseNetDiagnosticArgs("explain", []string{netTestEventID, "--run", "abc"}); err != nil || opts.query != netTestEventID {
		t.Errorf("explain by event = (%+v, %v)", opts, err)
	}
	if _, err := parseNetDiagnosticArgs("explain", []string{"example.com", "--port", "443"}); err == nil {
		t.Error("explain accepted a check-only flag")
	}
}

// Acceptance: a current check answers for a normal new run — an approved
// project rule, or the provider access a named agent brings — with one verdict
// and one cause; a pending request refuses to answer against a policy that
// cannot launch; nothing is appended after the cause.
func TestCurrentCheckAnswersForANewRun(t *testing.T) {
	rule := func(domain string, ports ...int) egress.Rule {
		return egress.Rule{To: egress.Destination{Domain: domain}, Protocol: "tls", Ports: ports}
	}
	bundles := map[string]egress.Bundle{
		"claude": {Provider: "claude", Core: []egress.Rule{rule("api.anthropic.com", 443), rule("platform.claude.com", 443)}},
		"codex":  {Provider: "codex", Core: []egress.Rule{rule("api.openai.com", 443), rule("platform.claude.com", 443)}},
	}
	filtered := box.NetworkAccess{Mode: egress.Filtered, Source: box.AccessFromProject,
		Approval: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{rule("*.example.com", 443, 8443)}}}
	render := func(answer netCheckAnswer) string {
		var b bytes.Buffer
		writeNetCheck(&b, ui.Palette{}, answer)
		return b.String()
	}
	cases := []struct {
		name   string
		access box.NetworkAccess
		host   string
		port   int
		want   string
	}{
		{"approved rule", filtered, "docs.example.com", 8443, "✓ docs.example.com:8443 is allowed by an approved project rule.\n"},
		// A refusal carries the rule that would allow THIS destination and port, ready to paste —
		// the same draft `coop net blocked` prints, because a check knows exactly as much.
		{"wrong port", filtered, "docs.example.com", 853, "✗ docs.example.com:853 is blocked — no approved rule allows it.\n\n" +
			"Add this rule under box.egress_rules in .agent/project.yaml:\n\n" +
			"  - to: {domain: \"docs.example.com\"}\n    protocol: tls\n    ports: [853]\n\nThen run:\n  coop approve\n"},
		{"one agent", filtered, "api.anthropic.com", 443, "✓ api.anthropic.com:443 is allowed by Claude's provider access.\n"},
		{"two agents", filtered, "platform.claude.com", 443, "✓ platform.claude.com:443 is allowed for Claude and Codex.\n  Their provider access is included automatically.\n"},
		{"open", box.NetworkAccess{Mode: egress.Open}, "anything.example", 443, "✓ anything.example:443 is allowed — network access is unrestricted.\n"},
		{"offline", box.NetworkAccess{Mode: egress.None}, "api.anthropic.com", 443, "✗ api.anthropic.com:443 is blocked — network access is disabled.\n"},
		{"pending", box.NetworkAccess{Mode: egress.Filtered, Add: []egress.Rule{rule("new.example", 443)}, Pending: &networkstate.PendingApproval{Reason: "the network rules are not approved yet"}}, "api.anthropic.com", 443,
			"✗ New runs need your approval\n  " + netPendingReview + "\n"},
	}
	for _, tc := range cases {
		got := render(netCurrentCheck(tc.access, tc.host, tc.port, bundles))
		if got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
		for _, forbidden := range []string{"No connection was made", "Other runs", "fingerprint", "rule_allowed", "unapproved_name"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("%s appended a disclaimer %q:\n%s", tc.name, forbidden, got)
			}
		}
	}
}

// A check's exit status is its answer, so a script needs no prose: 0 when the rules allow the
// connection, 3 when they block it or new runs wait for approval. 1 stays "the check could not
// finish" and 2 rejected input, as everywhere else; --json and --run answer the same way.
func TestNetCheckExitStatusIsTheAnswer(t *testing.T) {
	store := netHostFixture(t)
	cfg := freshConfig(t)
	project, err := filepath.EvalSymlinks(cfg.RepoOverride)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RepoOverride = project
	a := &app{cfg: cfg}
	check := func(args ...string) (int, string) {
		t.Helper()
		code := -1
		out := captureStdout(t, func() {
			var err error
			if code, err = a.netDiagnostic("check", args); err != nil {
				t.Errorf("coop net check %v = (%d, %v)", args, code, err)
			}
		})
		return code, out
	}
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"api.anthropic.com"}, 0, "✓ api.anthropic.com:443 is allowed"},
		{[]string{"example.com"}, 3, "✗ example.com:443 is blocked"},
		{[]string{"example.com", "--json"}, 3, `"allowed_by_policy":false`},
	} {
		if code, out := check(tc.args...); code != tc.code || !strings.Contains(out, tc.want) {
			t.Errorf("coop net check %v exited %d, want %d:\n%s", tc.args, code, tc.code, out)
		}
	}
	run := netSealRun(t, store, netRecordRun(t, store, project))
	if code, out := check("example.com", "--run", run.ID[:8]); code != 3 || !strings.Contains(out, "would be blocked") {
		t.Errorf("a check against a run that blocked it exited %d:\n%s", code, out)
	}
	if err := os.MkdirAll(filepath.Join(project, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".agent", "project.yaml"),
		[]byte("box:\n  egress_rules:\n    - to: {domain: docs.example.com}\n      protocol: tls\n      ports: [443]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := check("api.anthropic.com"); code != 3 || !strings.Contains(out, "New runs need your approval") {
		t.Errorf("a check while approval is pending exited %d:\n%s", code, out)
	}
	if code, err := a.netDiagnostic("check", []string{"example.com", "--port", "0"}); code != 2 || err == nil {
		t.Errorf("rejected input = (%d, %v), want exit 2", code, err)
	}
	if allowed, blocked := netCheckExit(true), netCheckExit(false); allowed != 0 || blocked != 3 {
		t.Errorf("netCheckExit = %d allowed, %d blocked", allowed, blocked)
	}
}

// Acceptance: a historical check names the run whose frozen rules answered.
func TestHistoricalCheckNamesTheRunAndStops(t *testing.T) {
	allowed := networkstate.PolicyExplanation{RunID: netTestRun, Domain: "example.com", Protocol: "tls", Port: 443, Allowed: true, Reason: "rule_allowed",
		Message: "a rule in this run allows this name and port; whether the host answered is another question",
		Origins: []networkstate.PolicyOrigin{{Kind: "operator", Name: "allow-domain"}}}
	var b bytes.Buffer
	writeNetHistoricalCheck(&b, ui.Palette{}, allowed)
	if want := "✓ example.com:443 would be allowed by your allow-domain flag in run e644f07a.\n"; b.String() != want {
		t.Errorf("allowed:\n%s\nwant:\n%s", b.String(), want)
	}
	denied := networkstate.PolicyExplanation{RunID: netTestRun, Domain: "registry.npmjs.org", Protocol: "tls", Port: 443, Reason: "unapproved_name",
		Message: "no rule in this run allows this name — a rule you approve now applies to the next run"}
	b.Reset()
	writeNetHistoricalCheck(&b, ui.Palette{}, denied)
	if want := "✗ registry.npmjs.org:443 would be blocked as an unapproved remote address in run e644f07a.\n"; b.String() != want {
		t.Errorf("denied:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	writeNetHistoricalCheck(&b, ui.Palette{}, networkstate.PolicyExplanation{RunID: netTestRun, Protocol: "tls", Port: 443, Withheld: true, Reason: "unapproved_name", Message: "x"})
	if !strings.Contains(b.String(), "the withheld remote address:443 would be blocked") {
		t.Errorf("withheld remote address view:\n%s", b.String())
	}
	// An IPv6 address and its port read in brackets, so the port is never taken for part of it.
	b.Reset()
	writeNetHistoricalCheck(&b, ui.Palette{}, networkstate.PolicyExplanation{RunID: netTestRun, Peer: "2606:4700::1", Protocol: "tcp", Port: 22, Reason: "unapproved_name", Message: "x"})
	if !strings.Contains(b.String(), "[2606:4700::1]:22 over TCP would be blocked") {
		t.Errorf("IPv6 view:\n%s", b.String())
	}
	if got := netCurrentCheck(box.NetworkAccess{Mode: egress.None}, "2606:4700::1", 22, nil).Verdict; !strings.HasPrefix(got, "[2606:4700::1]:22 is blocked") {
		t.Errorf("current IPv6 check = %q", got)
	}
}

func TestNetQueryHostUsesNetworkAccessWording(t *testing.T) {
	_, _, err := netQueryHost("http://example.com")
	if err == nil || err.Error() != "only https:// URLs are supported for filtered network access" {
		t.Fatalf("unsupported URL = %v", err)
	}
}

// Acceptance: when the evidence proves hostname, protocol and port, explain
// prints the smallest exact YAML list item ready to paste under
// box.egress_rules, then the approve command; the run and time are named.
func TestExplainRendersTheExactRuleToPaste(t *testing.T) {
	port := 443
	now := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	explanation := netExplanation{RunID: netTestRunTwo, Host: "registry.example.com", Causes: []netExplainCause{{Count: 2,
		Explanation: networkstate.EventExplanation{RunID: netTestRunTwo, CandidateState: "draft_not_approved",
			Message: "no rule in this run allows this name — a rule you approve now applies to the next run",
			Event: networkview.Denial{ID: netTestEventID, Source: "guard", Basis: "observed", Kind: "tls_denied",
				Reason: "unapproved_name", Name: "registry.example.com", Port: &port, At: time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC),
				Candidate: &networkview.Candidate{ID: "c1", EvidenceID: netTestEventID, AppliesTo: "next_run",
					Rule: egress.Rule{To: egress.Destination{Domain: "registry.example.com"}, Protocol: "tls", Ports: []int{443}}}}}}}}
	var b bytes.Buffer
	writeNetExplanation(&b, ui.Palette{}, now, explanation)
	want := "registry.example.com:443 was blocked\n" +
		"  Run cb375d22 · today at 16:03\n" +
		"\n" +
		"No approved rule allowed this TLS connection. It happened 2 times.\n" +
		"\n" +
		"Add this rule under box.egress_rules in .agent/project.yaml:\n" +
		"\n" +
		"  - to: {domain: \"registry.example.com\"}\n" +
		"    protocol: tls\n" +
		"    ports: [443]\n" +
		"\n" +
		"Then run:\n" +
		"  coop approve\n"
	if b.String() != want {
		t.Errorf("explain:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestExplainNamesTheOriginatingService(t *testing.T) {
	port := 443
	explanation := netExplanation{RunID: netTestRunTwo, Host: "registry.example.com", Causes: []netExplainCause{{Count: 1,
		Explanation: networkstate.EventExplanation{RunID: netTestRunTwo, CandidateState: "none", Message: "blocked",
			Event: networkview.Denial{ID: netTestEventID, Kind: "tls_denied", Reason: "unapproved_name", Name: "registry.example.com", Service: "web", Port: &port, At: time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)}}}}}
	var b bytes.Buffer
	writeNetExplanation(&b, ui.Palette{}, time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC), explanation)
	if !strings.Contains(b.String(), "  Run cb375d22 · today at 16:03 · service web\n") {
		t.Fatalf("service attribution missing:\n%s", b.String())
	}
}

// The refusal classes mean different things and must not be blurred: a boundary
// no rule can cross, a failure that was no refusal, and evidence too thin to
// name a transport. None of them fabricates YAML. A lookup refused because no
// rule names the host gets one draft, labelled as the likely fix because a
// lookup records no port; anything else that names no port says there is
// nothing to copy — saying it over a protected address would imply the
// destination should be allowed.
func TestExplainNeverFabricatesARuleFromThinEvidence(t *testing.T) {
	render := func(kind, reason string, truncated bool) string {
		var b bytes.Buffer
		writeNetExplanation(&b, ui.Palette{}, time.Now(), netExplanation{RunID: netTestRun, Host: "example.org", Causes: []netExplainCause{{Count: 1,
			Explanation: networkstate.EventExplanation{RunID: netTestRun, CandidateState: "none", DetailTruncated: truncated,
				Message: networkstate.DiagnosticReason(reason),
				Event:   networkview.Denial{ID: netTestEventID, Kind: kind, Reason: reason, Name: "example.org", At: time.Unix(1, 0).UTC()}}}}})
		return b.String()
	}
	const (
		protected  = "This address is protected. Project rules cannot allow it."
		notRefused = "The upstream connection failed."
		tooThin    = "The record has no connection type or port to use in a rule."
	)
	for _, tc := range []struct {
		kind, reason, want string
		thin               bool
	}{
		{kind: "dns_denied", reason: "protected_destination", want: protected},
		{kind: "dns_denied", reason: "unsafe_dns_answer", want: protected},
		{kind: "tls_denied", reason: "tls_ech_unsupported", want: "This connection uses encrypted TLS names, which filtered networking does not support."},
		{kind: "tls_denied", reason: "unsupported_capability", want: networkstate.DiagnosticReason("unsupported_capability")},
		{kind: "tls_denied", reason: "tls_name_missing", want: networkstate.DiagnosticReason("tls_name_missing")},
		{kind: "tls_denied", reason: "upstream_unreachable", want: notRefused},
		{kind: "tls_denied", reason: "observation_unavailable", want: "co:op could not record enough information to explain this attempt."},
		{kind: "dns_denied", reason: "dns_name_invalid", want: networkstate.DiagnosticReason("dns_name_invalid"), thin: true},
	} {
		got := render(tc.kind, tc.reason, false)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s:\n%s\nwant to contain:\n%s", tc.reason, got, tc.want)
		}
		if strings.Contains(got, "- to:") || strings.Contains(got, "coop approve") {
			t.Errorf("%s fabricated a rule to paste:\n%s", tc.reason, got)
		}
		if thin := strings.Contains(got, tooThin); thin != tc.thin {
			t.Errorf("%s said %q: %v, want %v\n%s", tc.reason, tooThin, thin, tc.thin, got)
		}
	}
	// The one draft a port-less record earns: the lookup proves the name and that no rule named it,
	// so TLS on 443 is offered as the likely fix, never as what the record proved.
	likely := render("dns_denied", "unapproved_name", false)
	if want := "No approved rule allowed this DNS lookup.\n\nLikely fix: most programs look up a name to connect over HTTPS on port 443.\n" +
		"If this one did, add this rule under box.egress_rules in .agent/project.yaml:\n\n" +
		"  - to: {domain: \"example.org\"}\n    protocol: tls\n    ports: [443]\n\nThen run:\n  coop approve\n"; !strings.HasSuffix(likely, want) {
		t.Errorf("a refused lookup did not offer the likely fix:\n%s\nwant to end with:\n%s", likely, want)
	}
	// A run that kept only part of its detail says so, so a cause that is not
	// here does not read as proof that nothing else was blocked.
	if got := render("dns_denied", "unapproved_name", true); !strings.Contains(got, "⚠ "+netIncompleteRecording+"\n") {
		t.Errorf("a truncated run does not say what it lost:\n%s", got)
	}
	if got := render("dns_denied", "unapproved_name", false); strings.Contains(got, netIncompleteRecording) {
		t.Errorf("a complete run claimed missing detail:\n%s", got)
	}
	// A record that lost detail cannot prove why no rule fits, so neither view gives a reason.
	thin := func(truncated bool) netExplanation {
		return netExplanation{RunID: netTestRun, Host: "example.org", Causes: []netExplainCause{{Count: 1,
			Explanation: networkstate.EventExplanation{RunID: netTestRun, DetailTruncated: truncated, Message: networkstate.DiagnosticReason("dns_name_invalid"),
				Event: networkview.Denial{ID: netTestEventID, Kind: "dns_denied", Reason: "dns_name_invalid", Name: "example.org", At: time.Unix(1, 0).UTC()}}}}}
	}
	if got := netExplanationNoFix(thin(false)); got != tooThin {
		t.Errorf("no_fix for a complete record = %q", got)
	}
	if got := netExplanationNoFix(thin(true)); got != "" {
		t.Errorf("no_fix for a record that lost detail = %q", got)
	}
	if got := render("dns_denied", "dns_name_invalid", true); strings.Contains(got, tooThin) {
		t.Errorf("the person view gave a reason for a record that lost detail:\n%s", got)
	}
}

// A refusal by the agent's sign-in broker names the request it refused, one row per request, and
// offers no rule: no rule changes what a sign-in may carry. It used to end on "The record has no
// connection type or port to use in a rule.", which sent people looking for one.
func TestExplainNamesTheRequestASignInBrokerRefused(t *testing.T) {
	refusal := func(request string) netExplainCause {
		return netExplainCause{Count: 1, Explanation: networkstate.EventExplanation{RunID: netTestRun, CandidateState: "none",
			Message: networkstate.DiagnosticReason("native_broker_request_refused"),
			Event: networkview.Denial{ID: netTestEventID, Kind: "admission_failed", Reason: "native_broker_request_refused",
				Name: "chatgpt.com", Request: request, At: time.Unix(1, 0).UTC()}}}
	}
	render := func(causes ...netExplainCause) string {
		var b bytes.Buffer
		writeNetExplanation(&b, ui.Palette{}, time.Now(), netExplanation{RunID: netTestRun, Host: "chatgpt.com", Causes: causes})
		return b.String()
	}
	page, probe := "GET /backend-api/ps/plugins/list?limit&pageToken&scope", "GET /"
	one := render(refusal(page))
	if !strings.Contains(one, " · request "+page+"\n\nco:op refused this request to the agent's provider because it was not one the sign-in may carry.\n") {
		t.Errorf("the refused request is not named:\n%s", one)
	}
	two := render(refusal(page), refusal(probe))
	for _, request := range []string{page, probe} {
		if !strings.Contains(two, "  admission · request "+request+" · 1 attempt\n") {
			t.Errorf("%s has no row of its own:\n%s", request, two)
		}
	}
	for _, got := range []string{one, two} {
		if strings.Contains(got, "no connection type or port") || strings.Contains(got, "coop approve") {
			t.Errorf("a sign-in refusal sent the reader to a rule:\n%s", got)
		}
	}
}

// A secret refused because no box.secrets line lists the request names the line to add, as the 403
// inside the box does. A part of the path the record withheld stays a "*", and a refusal no line
// can settle (an unplain path, a truncated request) gets no line.
func TestExplainNamesTheSecretLineToAdd(t *testing.T) {
	refusal := func(reason, request string) netExplainCause {
		return netExplainCause{Count: 1, Explanation: networkstate.EventExplanation{RunID: netTestRun, CandidateState: "none",
			Message: networkstate.DiagnosticReason(reason),
			Event: networkview.Denial{ID: netTestEventID, Kind: "admission_failed", Reason: reason,
				Name: "httpbin.org", Request: request, At: time.Unix(1, 0).UTC()}}}
	}
	render := func(causes ...netExplainCause) string {
		var b bytes.Buffer
		writeNetExplanation(&b, ui.Palette{}, time.Now(), netExplanation{RunID: netTestRun, Host: "httpbin.org", Causes: causes})
		return b.String()
	}
	got := render(refusal("secret_request_refused", "GET /bearer"))
	want := "\nco:op refused to use a project secret on this request because box.secrets does not list it.\n" +
		"\nTo use the secret on this request, add this line under the secret's name in box.secrets in .agent/project.yaml:\n\n" +
		"  - GET https://httpbin.org/bearer\n" +
		"\nThen run:\n  coop approve\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("no line to add:\n%s\nwant to end with:\n%s", got, want)
	}
	got = render(refusal("secret_request_refused", "POST /repos/*/issues/?page"))
	if !strings.Contains(got, "  - POST https://httpbin.org/repos/*/issues\n") || !strings.Contains(got, "A * stands for a part of the path") {
		t.Errorf("a withheld path part:\n%s", got)
	}
	for _, c := range []struct{ reason, request string }{
		{"secret_path_refused", "GET /a/*/b"},
		{"secret_request_refused", "GET /a/b/c/d/e/f/g/h/…"},
		{"secret_request_refused", "OTHER /a"},
	} {
		if got := render(refusal(c.reason, c.request)); strings.Contains(got, "box.secrets in .agent/project.yaml") {
			t.Errorf("%s %s earned a line:\n%s", c.reason, c.request, got)
		}
	}
	// A request that carried no secret passes the secret's host when a network rule allows the
	// host on 443, so that refusal names the rule. Beside a secret refusal, each gets its own fix.
	got = render(refusal("secret_request_refused", "POST /anything"), refusal("secret_host_request_refused", "GET /get"))
	want = "\nTo use the secret on this request, add this line under the secret's name in box.secrets in .agent/project.yaml:\n\n" +
		"  - POST https://httpbin.org/anything\n" +
		"\nTo allow a request that carries no secret, add this rule under box.egress_rules in .agent/project.yaml:\n\n" +
		"  - to: {domain: \"httpbin.org\"}\n    protocol: tls\n    ports: [443]\n\n" +
		"It allows every request to httpbin.org.\n" +
		"\nThen run:\n  coop approve\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("a secret refusal beside a host refusal:\n%s\nwant to end with:\n%s", got, want)
	}
	got = render(refusal("secret_host_request_refused", "GET /get"))
	if !strings.Contains(got, "box.egress_rules") || strings.Contains(got, "box.secrets in .agent/project.yaml") {
		t.Errorf("a host refusal alone:\n%s", got)
	}
}

// netDenial is one retained refusal of host, in the shape the guard records
// it: an id, its producer sequence and the time it happened.
func netDenial(id string, seq networkview.Count, kind, reason, host string, at time.Time) networkview.Denial {
	return networkview.Denial{ID: strings.Repeat(id, 32/len(id)), Source: "guard", Basis: "observed",
		Sequence: seq, Kind: kind, Reason: reason, Name: host, At: at}
}

// Acceptance: `coop net blocked <host>` with no run answers from THIS project's
// most recent run that blocked it, groups that run's repeats into one counted
// cause, keeps a materially different cause separate, and never reaches into
// another project's box. `--run` pins the run instead.
func TestExplainChoosesThisProjectsNewestBlockingRunAndGroupsRepeats(t *testing.T) {
	store := netHostFixture(t)
	project, elsewhere := netFixtureProject(t), netFixtureProject(t)
	base := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	older := netSealRun(t, store, netRecordRun(t, store, project),
		netDenial("a1", 1, "dns_denied", "unapproved_name", "example.org", base))
	newer := netSealRun(t, store, netRecordRun(t, store, project),
		netDenial("b1", 1, "dns_denied", "unapproved_name", "example.org", base.Add(time.Minute)),
		netDenial("b2", 2, "dns_denied", "unapproved_name", "example.org", base.Add(2*time.Minute)),
		netDenial("b3", 3, "dns_denied", "unapproved_name", "example.org", base.Add(3*time.Minute)),
		netDenial("b4", 4, "dns_denied", "protected_destination", "example.org", base.Add(4*time.Minute)),
		netDenial("b5", 5, "dns_denied", "unapproved_name", "other.example", base.Add(5*time.Minute)))
	foreign := netSealRun(t, store, netRecordRun(t, store, elsewhere),
		netDenial("c1", 1, "dns_denied", "unapproved_name", "example.org", base.Add(6*time.Minute)))

	// "Newest" is what the retained records say, so a fixture that recorded them
	// out of order must fail here rather than pick a run at random below.
	if !newer.StartedAt.After(older.StartedAt) || !foreign.StartedAt.After(newer.StartedAt) {
		t.Fatalf("the fixture did not record its runs in order: %v %v %v", older.StartedAt, newer.StartedAt, foreign.StartedAt)
	}
	a := &app{cfg: &config.Config{RepoOverride: project}}
	explain := func(t *testing.T, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.netDiagnostic("blocked", args); code != 0 || err != nil {
				t.Fatalf("coop net blocked %v = (%d, %v)", args, code, err)
			}
		})
	}
	got := explain(t, "example.org")
	if !strings.Contains(got, "Run "+networkreport.ShortID(newer.ID)+" ") {
		t.Fatalf("explain did not answer from this project's newest blocking run (%s):\n%s", networkreport.ShortID(newer.ID), got)
	}
	for _, wrong := range []string{networkreport.ShortID(foreign.ID), networkreport.ShortID(older.ID)} {
		if strings.Contains(got, wrong) {
			t.Errorf("explain reached run %s:\n%s", wrong, got)
		}
	}
	for _, want := range []string{"  DNS · 3 attempts\n", "  DNS · 1 attempt\n",
		"    No approved rule allowed the lookup.\n", "    This address is protected. Project rules cannot allow it.\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("blocked lost the grouping %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "other.example") {
		t.Errorf("explain answered about a host nobody asked for:\n%s", got)
	}

	// --run pins the run, however old it is.
	if got := explain(t, "example.org", "--run", older.ID[:8]); !strings.Contains(got, "Run "+networkreport.ShortID(older.ID)+" ") {
		t.Errorf("--run did not pin the run:\n%s", got)
	}
	// A host this project never had blocked is a note, not an invented cause, and it exits 1 the
	// way grep does when nothing matches — with --run and --json too.
	note := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"never.example"}); code != 1 || err != nil {
			t.Fatalf("blocked with an unblocked host = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(note, "No recorded block for never.example in this project's runs.") {
		t.Errorf("an unblocked host:\n%s", note)
	}
	captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"never.example", "--run", newer.ID[:8]}); code != 1 || err != nil {
			t.Errorf("blocked with an unblocked host in one run = (%d, %v)", code, err)
		}
	})
	var none netExplanation
	if err := json.Unmarshal([]byte(captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"never.example", "--json"}); code != 1 || err != nil {
			t.Fatalf("blocked --json with an unblocked host = (%d, %v)", code, err)
		}
	})), &none); err != nil || none.Host != "never.example" || none.Causes == nil || len(none.Causes) != 0 {
		t.Errorf("blocked --json with an unblocked host = %+v, %v", none, err)
	}
	// A folder outside Git is the project `coop run` uses there, so it is searched as one; the home
	// folder is never a project, so there is no scope to search.
	t.Chdir(netFixtureProject(t))
	outside := &app{cfg: &config.Config{}}
	note = captureStdout(t, func() {
		if code, err := outside.netDiagnostic("blocked", []string{"example.org"}); code != 1 || err != nil {
			t.Fatalf("blocked in a folder outside Git = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(note, "No recorded block for example.org in this project's runs.") {
		t.Errorf("blocked in a folder outside Git:\n%s", note)
	}
	home := netFixtureProject(t)
	t.Setenv("HOME", home)
	t.Chdir(home)
	if code, err := outside.netDiagnostic("blocked", []string{"example.org"}); code != 1 || err == nil ||
		!strings.Contains(err.Error(), "Could not select a network run") {
		t.Errorf("blocked in the home folder = (%d, %v)", code, err)
	}
}

// A direct connection the run's resolver attributed to a name — `curl http://example.com` where only
// TLS was approved — is found by that name. The address it was seen going to stays beside it, so the
// attribution never reads as a connection made by name, and the cause says why an approved name was
// still blocked. The record proves no rule a hostname could carry, so none is drafted.
func TestBlockedFindsADirectConnectionByTheNameTheRunResolved(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	port := 80
	direct := networkview.Denial{ID: strings.Repeat("d7", 16), Source: "socket-inventory", Basis: "observed-socket-and-captured-policy",
		Sequence: 1, Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Name: "example.com", Peer: "104.20.23.154:80",
		Port: &port, At: time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)}
	netSealRun(t, store, netRecordRun(t, store, project), direct)
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"example.com"}); code != 0 || err != nil {
			t.Fatalf("coop net blocked example.com = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"example.com:80 was blocked\n", " · address 104.20.23.154\n",
		"\nNo approved rule allowed this direct connection. A rule for a hostname covers TLS only, on the ports it lists.\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("blocked lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "- to:") || strings.Contains(got, "No recorded block") {
		t.Errorf("an attributed direct connection was missed or drafted a rule:\n%s", got)
	}
}

// A connection to a port the name's rule does not list — `curl https://example.com:8443` with only
// 443 approved — is refused by the filter, which records it with the name the run resolved. TLS on
// that port is the one rule a hostname can carry, so it is drafted as the likely fix: the record
// proves the name and port, not that the program spoke TLS.
func TestBlockedDraftsTheUnlistedPortOfAResolvedName(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	at := time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)
	refused := func(id string, sequence networkview.Count, port int) networkview.Denial {
		return networkview.Denial{ID: strings.Repeat(id, 16), Source: "kernel", Basis: "observed-socket-and-captured-policy", Sequence: sequence,
			Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Name: "example.com", Peer: "104.20.23.154:" + strconv.Itoa(port), Port: &port, At: at}
	}
	run := netSealRun(t, store, netRecordRun(t, store, project), refused("e1", 1, 8443), refused("e2", 2, 8443))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"example.com", "--run", run.ID[:8]}); code != 0 || err != nil {
			t.Fatalf("coop net blocked example.com --run = (%d, %v)", code, err)
		}
	})
	want := "example.com:8443 was blocked\n  Run " + networkreport.ShortID(run.ID) + " · " + networkreport.WhenAt(time.Now(), at) + " · address 104.20.23.154\n\n" +
		"No approved rule allowed this direct connection. A rule for a hostname covers TLS only, on the ports it lists. It happened 2 times.\n\n" +
		"Likely fix: if the program used TLS, as https:// does, add this rule under box.egress_rules in .agent/project.yaml:\n\n" +
		"  - to: {domain: \"example.com\"}\n    protocol: tls\n    ports: [8443]\n\nThen run:\n  coop approve\n"
	if got != want {
		t.Errorf("blocked for an unlisted port:\n%s\nwant:\n%s", got, want)
	}
	// Two unlisted ports draft one rule for both; plain HTTP's port 80 beside them joins no draft,
	// because no rule for a hostname could have allowed that, but leaves the other port's standing.
	var b bytes.Buffer
	causes := func(ports ...int) netExplanation {
		explanation := netExplanation{RunID: netTestRun, Host: "example.com"}
		for i, port := range ports {
			event := refused("f"+strconv.Itoa(i), networkview.Count(i+1), port)
			explanation.Causes = append(explanation.Causes, netExplainCause{Count: 1, Explanation: networkstate.EventExplanation{RunID: netTestRun, Event: event}})
		}
		return explanation
	}
	writeNetExplanation(&b, ui.Palette{}, time.Now(), causes(9443, 8443))
	if !strings.Contains(b.String(), "  - to: {domain: \"example.com\"}\n    protocol: tls\n    ports: [8443, 9443]\n") {
		t.Errorf("two unlisted ports did not draft one rule:\n%s", b.String())
	}
	b.Reset()
	writeNetExplanation(&b, ui.Palette{}, time.Now(), causes(80, 8443))
	if !strings.HasPrefix(b.String(), "example.com was blocked\n") ||
		!strings.Contains(b.String(), "  - to: {domain: \"example.com\"}\n    protocol: tls\n    ports: [8443]\n") {
		t.Errorf("a plain HTTP attempt beside an unlisted port did not draft that port alone:\n%s", b.String())
	}
	b.Reset()
	writeNetExplanation(&b, ui.Palette{}, time.Now(), causes(80))
	if strings.Contains(b.String(), "- to:") {
		t.Errorf("a plain HTTP attempt alone drafted a rule:\n%s", b.String())
	}
}

// One run that was refused example.com on port 80 and on 8443: the bare name shows both and drafts
// the rule for 8443, and example.com:8443 narrows the answer to that port.
func TestBlockedHostOnTwoPorts(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	at := time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)
	refused := func(id string, sequence networkview.Count, port int) networkview.Denial {
		return networkview.Denial{ID: strings.Repeat(id, 16), Source: "kernel", Basis: "observed-socket-and-captured-policy", Sequence: sequence,
			Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Name: "example.com", Peer: "104.20.23.154:" + strconv.Itoa(port), Port: &port, At: at}
	}
	run := netSealRun(t, store, netRecordRun(t, store, project), refused("e1", 1, 80), refused("e2", 2, 8443))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	blocked := func(query string) string {
		return captureStdout(t, func() {
			if code, err := a.netDiagnostic("blocked", []string{query}); code != 0 || err != nil {
				t.Fatalf("coop net blocked %s = (%d, %v)", query, code, err)
			}
		})
	}
	got := blocked("example.com")
	for _, want := range []string{"example.com was blocked\n", "direct connection on port 80 · 1 attempt", "direct connection on port 8443 · 1 attempt",
		"Likely fix: if the program used TLS", "  - to: {domain: \"example.com\"}\n    protocol: tls\n    ports: [8443]\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("blocked example.com lost %q:\n%s", want, got)
		}
	}
	want := "example.com:8443 was blocked\n  Run " + networkreport.ShortID(run.ID) + " · " + networkreport.WhenAt(time.Now(), at) + " · address 104.20.23.154\n\n" +
		"No approved rule allowed this direct connection. A rule for a hostname covers TLS only, on the ports it lists.\n\n" +
		"Likely fix: if the program used TLS, as https:// does, add this rule under box.egress_rules in .agent/project.yaml:\n\n" +
		"  - to: {domain: \"example.com\"}\n    protocol: tls\n    ports: [8443]\n\nThen run:\n  coop approve\n"
	for _, query := range []string{"example.com:8443", "https://example.com:8443"} {
		if got := blocked(query); got != want {
			t.Errorf("blocked %s:\n%s\nwant:\n%s", query, got, want)
		}
	}
	if got := blocked("example.com:80"); !strings.HasPrefix(got, "example.com:80 was blocked\n") || strings.Contains(got, "8443") {
		t.Errorf("blocked example.com:80 did not narrow to port 80:\n%s", got)
	}
	note := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"example.com:9443"}); code != 1 || err != nil {
			t.Fatalf("blocked on a port never refused = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(note, "No recorded block for example.com:9443 in this project's runs.") || !strings.Contains(note, "coop net check example.com:9443") {
		t.Errorf("blocked on a port never refused:\n%s", note)
	}

	// A lookup records no port, so it matches any port asked for, and the likely fix takes that port.
	var b bytes.Buffer
	explanation := netExplanation{RunID: netTestRun, Host: "example.com", port: 8443,
		Causes: []netExplainCause{netBlockedFixture("example.com", "dns_denied", "unapproved_name", nil, 1, nil)}}
	writeNetExplanation(&b, ui.Palette{}, time.Now(), explanation)
	if !strings.Contains(b.String(), "    protocol: tls\n    ports: [8443]\n") {
		t.Errorf("a lookup asked about on port 8443 drafted another port:\n%s", b.String())
	}
}

// The rule to paste is the normalized shape of exactly what the evidence
// named — a domain, an address, a range, a Compose service, an ICMP type — and
// never more keys than that destination needs.
func TestNetRuleYAMLIsTheSmallestPastableItem(t *testing.T) {
	for want, rule := range map[string]egress.Rule{
		"  - to: {domain: \"docs.example.com\"}\n    protocol: tls\n    ports: [443, 8443]\n": {
			To: egress.Destination{Domain: "docs.example.com"}, Protocol: "tls", Ports: []int{443, 8443}},
		"  - to: {ip: \"198.51.100.7\"}\n    protocol: tcp\n    ports: [5432]\n": {
			To: egress.Destination{IP: "198.51.100.7"}, Protocol: "tcp", Ports: []int{5432}},
		"  - to: {cidr: \"10.42.9.0/24\"}\n    protocol: udp\n    ports: [123]\n": {
			To: egress.Destination{CIDR: "10.42.9.0/24"}, Protocol: "udp", Ports: []int{123}},
		"  - to: {service: \"db\"}\n    protocol: tcp\n    ports: [5432]\n": {
			To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
		"  - to: {ip: \"10.42.8.12\"}\n    protocol: icmp\n    types: [echo-request]\n": {
			To: egress.Destination{IP: "10.42.8.12"}, Protocol: "icmp", Types: []string{"echo-request"}},
	} {
		if got := netRuleYAML(rule); got != want {
			t.Errorf("netRuleYAML:\n%s\nwant:\n%s", got, want)
		}
	}
}

// Materially different refusals of one host are shown as distinct causes with
// their counts, not silently reduced to one.
func TestExplainShowsDistinctCauses(t *testing.T) {
	port := 443
	explanation := netExplanation{RunID: netTestRun, Host: "example.org", Causes: []netExplainCause{
		{Count: 3, Explanation: networkstate.EventExplanation{Message: networkstate.DiagnosticReason("unapproved_name"),
			Event: networkview.Denial{ID: "a", Kind: "dns_denied", Reason: "unapproved_name", Name: "example.org", At: time.Unix(1, 0).UTC()}}},
		{Count: 1, Explanation: networkstate.EventExplanation{Message: networkstate.DiagnosticReason("tls_name_missing"),
			Event: networkview.Denial{ID: "b", Kind: "tls_denied", Reason: "tls_name_missing", Name: "example.org", Port: &port, At: time.Unix(2, 0).UTC()}}},
	}}
	var b bytes.Buffer
	writeNetExplanation(&b, ui.Palette{}, time.Now(), explanation)
	for _, want := range []string{
		"  DNS · 3 attempts\n    No approved rule allowed the lookup.\n",
		"  TLS on port 443 · 1 attempt\n    " + networkstate.DiagnosticReason("tls_name_missing") + "\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}

func TestOriginTextNamesWhereAGrantCameFrom(t *testing.T) {
	cases := map[string]networkstate.PolicyOrigin{
		"your allow-domain flag":                   {Kind: "operator", Name: "allow-domain"},
		"an approved project rule":                 {Kind: "project"},
		"Claude's provider access":                 {Kind: "provider", Provider: "claude", BundleVersion: "1"},
		"the MCP server emisar coop set up for th": {Kind: "mcp", Name: "emisar"},
	}
	for want, origin := range cases {
		if got := netOriginText(origin); !strings.Contains(got, want) {
			t.Errorf("netOriginText(%+v) = %q, want it to contain %q", origin, got, want)
		}
	}
	if got := netCheckOrigin(networkstate.PolicyExplanation{Rule: &networkstate.PolicyRule{}}); got != "a rule that run started with" {
		t.Errorf("netCheckOrigin without origins = %q", got)
	}
}

// A lookup for anything but an address is refused whatever the rules say. Its explanation said only
// that this Coop could not explain the code, and it drew a remark about a rule nobody could write.
func TestBlockedExplainsALookupNoRuleCanAllow(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	netSealRun(t, store, netRecordRun(t, store, project),
		netDenial("e1", 1, "dns_denied", "dns_type_unsupported", "example.com", time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"example.com"}); code != 0 || err != nil {
			t.Fatalf("coop net blocked example.com = (%d, %v)", code, err)
		}
	})
	if want := "\nThis lookup asked for something other than an address. Filtered networking answers only address lookups, so a rule cannot allow it.\n"; !strings.Contains(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	for _, unwanted := range []string{"cannot explain", "dns_type_unsupported", "no connection type"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("printed %q in:\n%s", unwanted, got)
		}
	}
}

// A service lookup such as _postgres._tcp.cache is answered once the run may reach the project's
// service cache, so its explanation must not say that no rule can allow it.
func TestBlockedExplainsALookupOfAServiceNobodyApproved(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netSealRun(t, store, netRecordRun(t, store, project),
		netDenial(netTestEventID, 1, "dns_denied", "service_not_approved", "cache", time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{netTestEventID, "--run", record.ID}); code != 0 || err != nil {
			t.Fatalf("coop net blocked <id> = (%d, %v)", code, err)
		}
	})
	if want := "\nThis run had no approved rule for a project service with this name.\n"; !strings.Contains(got, want) || strings.Contains(got, "cannot") {
		t.Errorf("want %q and no \"cannot\" in:\n%s", want, got)
	}
}

// A run records a refused service under its one label, so that name finds it, with or without the
// port a person pastes, and the answer says which rule allows it.
func TestBlockedFindsAProjectServiceByItsName(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	netSealRun(t, store, netRecordRun(t, store, project),
		netDenial(netTestEventID, 1, "dns_denied", "service_not_approved", "cache", time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	const rule = `If "cache" is a service of this project, add a rule with to: {service: "cache"}, its protocol and its port under box.egress_rules in .agent/project.yaml. Then run coop approve.`
	for _, query := range []string{"cache", "Cache", "cache:6379"} {
		got := captureStdout(t, func() {
			if code, err := a.netDiagnostic("blocked", []string{query}); code != 0 || err != nil {
				t.Fatalf("coop net blocked %s = (%d, %v)", query, code, err)
			}
		})
		if !strings.Contains(got, "cache was blocked\n") || !strings.Contains(got, "\n"+rule+"\n") || strings.Contains(got, "no connection type") {
			t.Errorf("coop net blocked %s:\n%s", query, got)
		}
	}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"queue"}); code != 1 || err != nil {
			t.Fatalf("coop net blocked queue = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(got, "No recorded block for queue in this project's runs.") || strings.Contains(got, "coop net check") {
		t.Errorf("a service with no block:\n%s", got)
	}
	for _, invalid := range []string{"my_cache", "-cache", "cache/x", "http://cache"} {
		if code, err := a.netDiagnostic("blocked", []string{invalid}); code != 2 || err == nil {
			t.Errorf("coop net blocked %s = (%d, %v), want exit 2", invalid, code, err)
		}
	}
	if code, err := a.netDiagnostic("check", []string{"cache"}); code != 2 || err == nil {
		t.Errorf("coop net check cache = (%d, %v), want exit 2", code, err)
	}
}

// A refusal ID its run does not have fails as a command: it says what happened in words and names
// the one command that lists what the run kept. The machine code stays out of the person's view.
func TestBlockedByAnIDTheRunDoesNotHaveSaysSoInWords(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netSealRun(t, store, netRecordRun(t, store, project),
		netDenial("e1", 1, "dns_denied", "unapproved_name", "example.com", time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	code, err := a.netDiagnostic("blocked", []string{strings.Repeat("ab", 16), "--run", record.ID})
	if code != 1 || err == nil {
		t.Fatalf("coop net blocked <unknown id> = (%d, %v)", code, err)
	}
	usage := asUsage(err)
	if usage == nil {
		t.Fatalf("the refusal is not the shared block: %#v", err)
	}
	got := usage.Render(ui.Palette{})
	for _, want := range []string{"✗ Network run " + networkreport.ShortID(record.ID) + " has no record of that refusal\n",
		"coop net inspect " + networkreport.ShortID(record.ID) + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "event_not_retained") {
		t.Errorf("the machine code reached a person:\n%s", got)
	}
}

func TestDiagnosticRejectsExplicitEmptyOptions(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: "/nonexistent-quality-test-repository", ConfigDir: t.TempDir()}}
	for _, verb := range []string{"check", "blocked"} {
		options := []string{"--run"}
		if verb == "check" {
			options = append(options, "--protocol")
		}
		for _, option := range options {
			for _, args := range [][]string{{"example.com", option, ""}, {"example.com", option + "="}} {
				if code, err := a.netDiagnostic(verb, args); code != 2 || err == nil || !strings.Contains(err.Error(), option) {
					t.Errorf("%s %q: %d %v", verb, args, code, err)
				}
			}
		}
	}
}

// A run that trimmed its oldest refusals may have dropped the one asked about, so "no recorded
// block" comes with the incomplete-recording warning, never as a clean absence.
func TestBlockedWarnsWhenTheRunTrimmedItsRefusals(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netRecordRun(t, store, project)
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.Availability, snapshot.Terminal = 1, "available", true
	snapshot.Loss.DetailTruncated = true
	ctx := context.Background()
	record, err := store.AcceptSnapshot(ctx, record.ID, record.Revision, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SealExecution(ctx, record.ID, record.Revision, "exited"); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"early.example"}); code != 1 || err != nil {
			t.Fatalf("coop net blocked early.example = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(got, netIncompleteRecording) || !strings.Contains(got, "No recorded block for early.example") {
		t.Errorf("a trimmed run's absence read as complete:\n%s", got)
	}
}

// A refusal names the options that were typed: --icmp is stored as the protocol, yet a repeat of
// --icmp is a repeat, and --icmp with --protocol is a conflict in either order. coop net forget
// --project takes no option as its folder.
func TestNetOptionRefusalsNameWhatWasTyped(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"10.0.0.1", "--icmp", "--icmp"}, `Option "--icmp" can only be used once`},
		{[]string{"10.0.0.1", "--icmp", "--protocol", "tcp"}, "--icmp"},
		{[]string{"10.0.0.1", "--protocol", "tcp", "--icmp"}, "--icmp"},
	} {
		_, err := parseNetDiagnosticArgs("check", c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), `Option "--protocol" can only be used once`) {
			t.Errorf("check %q = %v, want a refusal naming %s", c.args, err, c.want)
		}
	}
	if _, err := parseNetForgetArgs([]string{"--project", "--x"}); err == nil || !strings.Contains(err.Error(), "Missing") {
		t.Errorf("net forget --project --x = %v, want a missing value", err)
	}
}

// An SSH host box.ssh did not list is fixed by a box.ssh entry, never a network rule; a host that
// resolved to a private address gets no entry, because adding one would change nothing.
func TestExplainOffersABoxSSHEntryForAnUnlistedSSHHost(t *testing.T) {
	render := func(reason string, port int) string {
		var b bytes.Buffer
		writeNetExplanation(&b, ui.Palette{}, time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC), netExplanation{RunID: netTestRunTwo, Host: "deploy.example.com",
			Causes: []netExplainCause{{Count: 1, Explanation: networkstate.EventExplanation{RunID: netTestRunTwo, CandidateState: "none",
				Message: networkstate.DiagnosticReason(reason),
				Event: networkview.Denial{ID: netTestEventID, Source: "guard", Basis: "observed", Kind: "ssh_denied", Reason: reason,
					Name: "deploy.example.com", Port: &port, At: time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)}}}}})
		return b.String()
	}
	want := "deploy.example.com:2222 was blocked\n" +
		"  Run cb375d22 · today at 16:03\n" +
		"\n" +
		"co:op refused SSH to this host because box.ssh does not list it.\n" +
		"\n" +
		"Add this host under box.ssh in .agent/project.yaml:\n" +
		"\n" +
		"  - host: deploy.example.com\n" +
		"    port: 2222\n" +
		"\n" +
		"Then run:\n" +
		"  coop approve\n"
	if got := render("ssh_host_unapproved", 2222); got != want {
		t.Errorf("explain:\n%s\nwant:\n%s", got, want)
	}
	if got := render("ssh_host_unapproved", 22); !strings.Contains(got, "  - host: deploy.example.com\n\nThen run:") {
		t.Errorf("port 22 is box.ssh's default and needs no port line:\n%s", got)
	}
	got := render("ssh_address_not_public", 22)
	if !strings.Contains(got, "resolves to a private or protected address") || strings.Contains(got, "box.ssh in .agent/project.yaml") ||
		strings.Contains(got, "egress_rules") || strings.Contains(got, "no connection type or port") {
		t.Errorf("a private-address refusal offered a fix:\n%s", got)
	}
}

// coop net blocked --json carries the entry the person view prints, and none where it prints none.
func TestBlockedJSONCarriesTheFixThePersonViewPrints(t *testing.T) {
	explain := func(reason string, truncated bool) netExplanation {
		return netExplanation{RunID: netTestRun, Host: "example.org", Causes: []netExplainCause{{Count: 1,
			Explanation: networkstate.EventExplanation{RunID: netTestRun, CandidateState: "none", DetailTruncated: truncated,
				Message: networkstate.DiagnosticReason(reason),
				Event:   networkview.Denial{ID: netTestEventID, Kind: "dns_denied", Reason: reason, Name: "example.org", At: time.Unix(1, 0).UTC()}}}}}
	}
	fix := netExplanationFix(explain("unapproved_name", false))
	want := netFix{File: ".agent/project.yaml", Key: "box.egress_rules", YAML: "  - to: {domain: \"example.org\"}\n    protocol: tls\n    ports: [443]\n", Likely: true, Then: "coop approve"}
	if fix == nil || *fix != want {
		t.Fatalf("fix = %+v, want %+v", fix, want)
	}
	for _, tc := range []struct {
		reason    string
		truncated bool
	}{{"unapproved_name", true}, {"protected_destination", false}} {
		if fix := netExplanationFix(explain(tc.reason, tc.truncated)); fix != nil {
			t.Errorf("%s (truncated %v) gave a fix %+v, want none", tc.reason, tc.truncated, fix)
		}
	}
}

// A run with no TLS rule has no draft from the gateway. A program refused by name on the HTTPS
// port, as npm is through the box's proxy, still gets the one rule that would allow it, marked
// as likely. Any other port, or a refusal for another reason, gets none.
func TestNetBlockedProposesALikelyRuleForARefusedHTTPSName(t *testing.T) {
	p443, p8443 := 443, 8443
	refused := netBlockedFixture("registry.npmjs.org", "tls_denied", "unapproved_name", &p443, 5, nil)
	lookup := netBlockedFixture("registry.npmjs.org", "dns_denied", "unapproved_name", nil, 2, nil)
	want := "  - to: {domain: \"registry.npmjs.org\"}\n    protocol: tls\n    ports: [443]\n"
	for name, causes := range map[string][]netExplainCause{"refused alone": {refused}, "with its lookup": {lookup, refused}} {
		fix := netExplanationFix(netExplanation{Host: "registry.npmjs.org", Causes: causes})
		if fix == nil || fix.YAML != want || !fix.Likely || fix.Key != "box.egress_rules" || fix.Then != "coop approve" {
			t.Fatalf("%s: fix = %+v, want the likely TLS 443 rule", name, fix)
		}
	}
	var out strings.Builder
	writeNetExplanation(&out, ui.Palette{}, time.Date(2026, 9, 11, 17, 30, 0, 0, time.UTC), netExplanation{RunID: netTestRunTwo, Host: "registry.npmjs.org", Causes: []netExplainCause{refused}})
	if text := out.String(); !strings.Contains(text, "Likely fix: if the program used TLS") || !strings.Contains(text, want) || !strings.Contains(text, "coop approve") {
		t.Fatalf("the person view has no likely rule:\n%s", text)
	}
	for name, cause := range map[string]netExplainCause{
		"another port":   netBlockedFixture("registry.npmjs.org", "tls_denied", "unapproved_name", &p8443, 1, nil),
		"another reason": netBlockedFixture("registry.npmjs.org", "tls_denied", "tls_ech_unsupported", &p443, 1, nil),
	} {
		if fix := netExplanationFix(netExplanation{Host: "registry.npmjs.org", Causes: []netExplainCause{cause}}); fix != nil {
			t.Fatalf("%s: proposed %+v, want no rule", name, fix)
		}
	}
}

// A direct connection to an address no name of the run resolved to, as a program configured with
// postgres://93.184.216.34:5432 makes, is found by that address. The record proves the address, the
// port and TCP, so the rule for that one public address is drafted, and coop net settings takes it as
// it is. A private address gets no draft, and neither does a protected one.
func TestBlockedFindsAndDraftsAnUnnamedAddress(t *testing.T) {
	a, repo := servicesProject(t, "box: {egress: filtered}\n", "")
	store := netHostFixture(t)
	at := time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC)
	refused := func(id, peer, reason string, port int) networkview.Denial {
		return networkview.Denial{ID: strings.Repeat(id, 16), Source: "kernel", Basis: "observed-socket-and-captured-policy", Sequence: 1,
			Kind: "direct_tcp_attempt", Reason: reason, Peer: peer + ":" + strconv.Itoa(port), Port: &port, At: at}
	}
	run := netSealRun(t, store, netRecordRun(t, store, repo),
		refused("a1", "93.184.216.34", "fixed_egress_policy", 5432), refused("a2", "93.184.216.34", "fixed_egress_policy", 443),
		refused("b1", "192.168.1.10", "fixed_egress_policy", 5432), refused("c1", "93.184.216.35", "protected_destination", 5432),
		refused("c2", "172.17.0.1", "protected_destination", 5432),
		refused("d1", "93.184.216.36", "fixed_egress_policy", 443), refused("d2", "93.184.216.36", "fixed_egress_policy", 53))
	blocked := func(args ...string) (netExplanation, string) {
		t.Helper()
		got := captureStdout(t, func() {
			if code, err := a.netDiagnostic("blocked", append(args, "--run", run.ID)); code != 0 || err != nil {
				t.Fatalf("coop net blocked %v = (%d, %v)", args, code, err)
			}
		})
		var info netExplanation
		if slices.Contains(args, "--json") {
			if err := json.Unmarshal([]byte(got), &info); err != nil {
				t.Fatal(err)
			}
		}
		return info, got
	}
	const rule = "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tcp\n    ports: [5432]\n"
	info, _ := blocked("93.184.216.34:5432", "--json")
	if info.Host != "93.184.216.34" || len(info.Causes) != 1 || info.Fix == nil || info.Fix.YAML != rule || info.Fix.Likely || info.NoFix != "" {
		t.Fatalf("explanation %+v fix %+v", info, info.Fix)
	}
	plan := settingsRun(t, a, "--json", "--add-rule", info.Host, info.Fix.YAML)
	if plan.Added == nil || plan.Added.To.CIDR != "93.184.216.34/32" {
		t.Fatalf("settings did not take the draft: %+v", plan)
	}
	// Port 443 belongs to the gateway, so the whole address drafts the other port only.
	if info, _ := blocked("93.184.216.34", "--json"); len(info.Causes) != 2 || info.Fix == nil || info.Fix.YAML != rule {
		t.Fatalf("both ports: %+v", info.Fix)
	}
	_, text := blocked("93.184.216.34:5432")
	for _, want := range []string{"93.184.216.34 was blocked\n", rule, netAddressRuleNote} {
		if !strings.Contains(text, want) {
			t.Errorf("blocked lost %q:\n%s", want, text)
		}
	}
	// Each address that gets no rule says why: once, where its cause does not already say it.
	for peer, reason := range map[string]string{
		"192.168.1.10":  "co:op offers rules for public addresses only.",
		"93.184.216.35": "",
		"172.17.0.1":    "",
		"93.184.216.36": "No rule is offered for ports 443 and 53. The gateway uses them itself.",
	} {
		info, _ := blocked(peer, "--json")
		if len(info.Causes) == 0 || info.Fix != nil || info.NoFix != reason {
			t.Errorf("%s: fix %+v, no_fix %q", peer, info.Fix, info.NoFix)
		}
		_, text := blocked(peer)
		if strings.Contains(text, "- to:") || reason != "" && !strings.Contains(text, "\n"+reason+"\n") {
			t.Errorf("%s printed:\n%s", peer, text)
		}
		if reason == "" && !strings.Contains(text, "This address is protected.") {
			t.Errorf("%s lost its cause:\n%s", peer, text)
		}
	}
}
