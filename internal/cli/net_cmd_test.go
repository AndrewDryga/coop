package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	containerruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	netTestRun    = "e644f07ab14f67cd3f5af72c89295488"
	netTestRunTwo = "cb375d22a1be564428a533a0a838e32a"
)

// netTestConnection is one proven workload connection the way the collector
// records it: named from the ClientHello, with the peer it resolved to.
func netTestConnection(id, name, peer string, sent, received uint64) networkview.Connection {
	return networkview.Connection{ID: id, State: "closed", Reason: "normal_close", Transport: "tls", Name: name,
		NameSource: "sni", Peer: peer, RuleID: "5f71e4ddc97da77473ce17091c856a0d",
		SentBytes: networkview.Value(sent), ReceivedBytes: networkview.Value(received)}
}

// netTestClean is the retained evidence of the reference clean run: one
// connection to example.com, exact coverage, a sealed complete receipt — and
// the historical kernel-closing remnant of coop's own resolver socket, which
// must not appear as workload traffic.
func netTestClean() networkstate.Inspection {
	exact := networkview.MetricCoverage{Status: "exact"}
	snapshot := networkview.Snapshot{Version: 1, RunID: netTestRun, Mode: egress.Filtered, Sequence: 7, Terminal: true,
		AsOf: time.Date(2026, 9, 10, 14, 49, 38, 0, time.UTC), Availability: "available", Scope: "proxy-streams-and-sampled-tcp-sockets",
		PolicyFingerprint: "48554b548acfd6df97395b6095b096fbef8af35a0f05c177f431864427faf7ab", Epoch: "e01c32e95e63de87bb6b87ee8a944d92",
		Health: networkview.HealthLayers{Enforcer: networkview.Health{Status: "ready"}, Gateway: networkview.Health{Status: "stopped"},
			Resolver: networkview.Health{Status: "ready", Reason: "last_lookup_succeeded"}, Collector: networkview.Health{Status: "ready"}},
		Coverage: networkview.Coverage{ProxyBytes: exact, Connections: exact, UpstreamFailures: exact, KernelPackets: exact, GuardDenials: exact,
			MaintenanceQueries: exact, MaintenanceBytes: exact, SocketInventory: exact, BoundaryAttribution: exact},
		Counters: &networkview.Counters{SentBytes: networkview.Value(773), ReceivedBytes: networkview.Value(5323), Connections: networkview.Value(1),
			UpstreamFailures: networkview.Value(0), DeniedPackets: networkview.Value(0), ProtectedPackets: networkview.Value(0),
			DeniedDNSQueries: networkview.Value(0), DeniedTLS: networkview.Value(0), MaintenanceQueries: networkview.Value(1),
			MaintenanceSentBytes: networkview.Value(1920), MaintenanceReceivedBytes: networkview.Value(4346)},
		Connections: []networkview.Connection{
			netTestConnection("1fc1b237d962565a1e016bed3716de47", "example.com", "104.20.23.154:443", 773, 5323),
			{ID: "a2dbb4553f8e958d1427c6e4a18b418d", State: "kernel-closing", Reason: "kernel_closing_remnant", Transport: "tcp",
				NameSource: "socket-inventory", Peer: "1.1.1.1:443", Partial: true},
		},
		Loss: networkview.Loss{OmittedDetails: networkview.Value(0)}, Projection: "destinations-included"}
	receipt := networkview.Receipt{Version: 1, ID: netTestRun, Snapshot: snapshot, Finality: "final", Completeness: "complete",
		Workload: "exited", Cleanup: "complete", Digest: "abc", DigestScope: "destinations-included"}
	return networkstate.Inspection{Version: 1, Observed: snapshot, Receipt: &receipt, Freshness: networkstate.FreshnessTerminal,
		ReadAt: time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC), Cleanup: "complete"}
}

// netTestCandidate is the one image/runtime pair every fixture run qualifies
// against: what it contains never matters here, only that each run is bound to
// an exact candidate the way a real launch is.
var netTestCandidate = networkstate.CandidateSpec{
	Runtime: networkstate.RuntimeBinding{HostFamily: "darwin", Endpoint: "unix:///fixture.sock", DaemonID: "fixture-daemon",
		OS: "linux", Architecture: "arm64", ServerVersion: "29.4.0", KernelVersion: "fixture"},
	ClientImage: "sha256:" + strings.Repeat("b", 64), GatewayImage: "sha256:" + strings.Repeat("a", 64),
	ClientDefinition: strings.Repeat("c", 64), ClientClosure: strings.Repeat("d", 64), GatewaySource: strings.Repeat("e", 64),
	Libc: "glibc", NodeBase: "node@sha256:" + strings.Repeat("f", 64), GoBase: "golang@sha256:" + strings.Repeat("0", 64),
}

// netHostFixture points every net command at retained state this test owns, and
// hands back the store a launch would write through.
func netHostFixture(t *testing.T) *networkstate.Store {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// netFixtureProject is a canonical project directory: the net commands compare
// resolved paths, so a symlinked temp dir must be resolved once here.
func netFixtureProject(t *testing.T) string {
	t.Helper()
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// netDepartSupervisor rewrites one retained run's supervisor identity so the
// kernel reports the launching process as departed — what a host crash, a
// SIGKILL or a reboot leaves behind.
func netDepartSupervisor(t *testing.T, store *networkstate.Store, id string) {
	t.Helper()
	path := filepath.Join(store.Path(), "execution-"+id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	supervisor, _ := record["supervisor"].(map[string]any)
	token, _ := supervisor["start_token"].(string)
	if token == "" {
		t.Fatal("the run recorded no supervisor identity")
	}
	// Same pid, a different start time in the same token format: the kernel
	// proves the process that launched this run is not the one holding that pid.
	supervisor["start_token"] = token + "9"
	updated, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		t.Fatal(err)
	}
}

// netRecordRun retains one filtered run of project the way a launch does:
// admitted policy, its own preflight, one execution record. Nothing is
// observed and nothing is sealed, so the run is exactly the interrupted shape
// an inspection has to settle.
func netRecordRun(t *testing.T, store *networkstate.Store, project string) networkstate.Execution {
	t.Helper()
	mode := egress.Filtered
	policy, err := store.Admit(project, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	smoke, err := store.BeginQualification(netTestCandidate,
		[]networkstate.QualifiedClient{{Provider: "claude", Client: egress.ClientCLI, Version: "2.1.260"}})
	if err != nil {
		t.Fatal(err)
	}
	// This host's identity, as a launch records it: recovery inside a container refuses to judge a
	// run that names no host.
	host, err := box.ThisHost()
	if err != nil {
		t.Fatal(err)
	}
	record, err := smoke.CreateExecution(context.Background(), networkstate.ExecutionSpec{
		Host: host, Project: project, PolicyFingerprint: policy.Fingerprint, Runtime: "docker",
		DaemonID: netTestCandidate.Runtime.DaemonID, Endpoint: netTestCandidate.Runtime.Endpoint,
		GatewayImage: netTestCandidate.GatewayImage, ClientImage: netTestCandidate.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// netSealRun gives a retained run one proven destination, whatever refusals the
// test needs, and a sealed receipt: the shape every shareable record is made
// from and every explanation is read out of.
func netSealRun(t *testing.T, store *networkstate.Store, record networkstate.Execution, denials ...networkview.Denial) networkstate.Execution {
	t.Helper()
	ctx := context.Background()
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.Availability, snapshot.Terminal = 1, "available", true
	snapshot.Connections = []networkview.Connection{
		netTestConnection("1fc1b237d962565a1e016bed3716de47", "example.com", "104.20.23.154:443", 773, 5323)}
	snapshot.Denials = denials
	record, err := store.AcceptSnapshot(ctx, record.ID, record.Revision, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	record, err = store.SealExecution(ctx, record.ID, record.Revision, "exited")
	if err != nil {
		t.Fatal(err)
	}
	if record.Receipt == nil {
		t.Fatal("the run was not sealed")
	}
	return record
}

func renderNetRun(view networkreport.View, inspection networkstate.Inspection) string {
	var b bytes.Buffer
	networkreport.WriteRun(&b, ui.Palette{}, view, inspection)
	return b.String()
}

// Acceptance: a complete, clean, terminal run prints only the title, the
// allowed aggregate, every proven destination beneath it and the exact footer.
// No glyph, no status, no zero, no healthy or invariant fact — and no ESC byte
// when the palette is off.
func TestInspectCleanRunIsDestinationFirstAndSilentAboutHealth(t *testing.T) {
	got := renderNetRun(networkreport.View{ID: netTestRun}, netTestClean())
	want := "Network run " + netTestRun + "\n" +
		"\n" +
		"  Allowed   1 connection · 773 B sent · 5.3 KB received\n" +
		"    example.com:443 · TLS\n" +
		"      104.20.23.154:443 · 1 connection · 773 B sent · 5.3 KB received\n" +
		"\n" +
		"Full details: coop net inspect " + netTestRun + " --json\n"
	if got != want {
		t.Fatalf("clean run rendered:\n%s\nwant:\n%s", got, want)
	}
	for _, forbidden := range []string{"Egress", "filtered", "Gateway", "epoch", "Observed", "Read at", "Now", "UNKNOWN",
		"Refused", "Alerts", "none", "Health", "ready", "stopped", "Cleanup", "complete", "Receipt", "final", "✓", "⚠",
		"1.1.1.1", "Other observed", "everything recorded", "\x1b"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("clean run printed %q — a healthy fact is not a line:\n%s", forbidden, got)
		}
	}
}

func TestNetworkViewsNameTheOriginatingService(t *testing.T) {
	port := 443
	inspection := netTestClean()
	inspection.Observed.Connections[0].Service = "web"
	inspection.Observed.Denials = []networkview.Denial{{ID: "d1", Source: "guard", Kind: "tls_denied", Reason: "unapproved_name", Name: "blocked.example.com", Service: "worker", Port: &port}}

	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	for _, want := range []string{
		"    example.com:443 · TLS · service web\n",
		"  blocked.example.com:443 · TLS · service worker\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	delta := netWatchDelta(networkstate.Inspection{}, inspection, netTestRun)
	joined := strings.Join(delta, "\n")
	for _, want := range []string{"Allowed example.com:443 · TLS · service web", "Blocked blocked.example.com:443 · TLS · service worker"} {
		if !strings.Contains(joined, want) {
			t.Errorf("watch is missing %q in:\n%s", want, joined)
		}
	}
}

// A run at the gateway's limits (128 connections, 128 refusals) printed 267 lines. Each group now
// lists 10 rows, then how many it left out and the command that lists them; a group of exactly 10
// gets no such row.
func TestInspectListsTenRowsPerGroupThenTheCount(t *testing.T) {
	render := func(n int) string {
		inspection := netTestClean()
		port := 443
		for i := range n {
			inspection.Observed.Connections = append(inspection.Observed.Connections,
				netTestConnection(fmt.Sprintf("c%d", i), "cdn.example.com", fmt.Sprintf("104.16.0.%d:443", 100+i), 10, 20),
				networkview.Connection{ID: fmt.Sprintf("u%d", i), State: "closed", Reason: "unattributed_socket", Transport: "tcp",
					NameSource: "unattributed", Peer: fmt.Sprintf("192.0.2.%d:80", 100+i)})
			inspection.Observed.Denials = append(inspection.Observed.Denials, networkview.Denial{ID: fmt.Sprintf("d%d", i),
				Source: "guard", Kind: "tls_denied", Reason: "unapproved_name", Name: fmt.Sprintf("h%d.example.com", 100+i), Port: &port})
		}
		return renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	}
	more := "+118 more · coop net inspect " + netTestRun + " --json"
	got := render(128)
	for _, want := range []string{
		"      104.16.0.109:443 · 1 connection · 10 B sent · 20 B received\n      " + more + "\n",
		"    192.0.2.109:80 · TCP · never matched to a connection\n    " + more + "\n",
		"  h109.example.com:443 · TLS\n  " + more + "\n",
		"⚠ Traffic to 128 remote addresses was blocked\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "104.16.0.110:") || strings.Contains(got, "192.0.2.110:") || strings.Contains(got, "h110.example.com") {
		t.Errorf("a row past the tenth was listed:\n%s", got)
	}
	if lines := strings.Count(got, "\n"); lines > 50 {
		t.Errorf("the report is %d lines:\n%s", lines, got)
	}
	if got := render(10); strings.Contains(got, "more ·") || !strings.Contains(got, "h109.example.com") {
		t.Errorf("a group of exactly 10 was cut:\n%s", got)
	}
}

// Acceptance: repeated connections to one host and peer aggregate into a count
// and exact totals; one name behind two peers keeps both; hosts sort
// deterministically whatever order the evidence arrived in.
func TestInspectGroupsRepeatsKeepsPeersAndSortsDeterministically(t *testing.T) {
	inspection := netTestClean()
	inspection.Observed.Connections = []networkview.Connection{
		netTestConnection("c1", "api.anthropic.com", "160.79.104.10:443", 100, 1000),
		netTestConnection("c2", "zeta.example", "203.0.113.9:8443", 5, 6),
		netTestConnection("c3", "api.anthropic.com", "160.79.104.10:443", 200, 2000),
		netTestConnection("c4", "api.anthropic.com", "160.79.104.11:443", 1, 2),
		netTestConnection("c5", "example.com", "104.20.23.154:443", 773, 5323),
		netTestConnection("c6", "example.com.au", "104.20.23.155:443", 7, 8),
	}
	inspection.Observed.Counters.Connections = networkview.Value(6)
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	body := strings.SplitN(got, "\n\n", 3)[1]
	want := "  Allowed   6 connections · 773 B sent · 5.3 KB received\n" +
		"    api.anthropic.com:443 · TLS\n" +
		"      160.79.104.10:443 · 2 connections · 300 B sent · 3.0 KB received\n" +
		"      160.79.104.11:443 · 1 connection · 1 B sent · 2 B received\n" +
		"    example.com:443 · TLS\n" +
		"      104.20.23.154:443 · 1 connection · 773 B sent · 5.3 KB received\n" +
		"    example.com.au:443 · TLS\n" +
		"      104.20.23.155:443 · 1 connection · 7 B sent · 8 B received\n" +
		"    zeta.example:8443 · TLS\n" +
		"      203.0.113.9:8443 · 1 connection · 5 B sent · 6 B received"
	if body != want {
		t.Fatalf("grouped destinations:\n%s\nwant:\n%s", body, want)
	}
}

// A policy that allowed a destination is not a host that answered: attempts
// the peer never accepted are counted as failed, with the reason, and never
// as connections; an attempt still being made is "connecting". Neither
// inflates the aggregate, which counts established connections only.
func TestInspectSeparatesFailedAndInFlightAttemptsFromConnections(t *testing.T) {
	inspection := netTestClean()
	failed := netTestConnection("f1", "api.example.com", "203.0.113.5:443", 0, 0)
	failed.State, failed.Reason, failed.SentBytes, failed.ReceivedBytes = "failed", "upstream_connection_failed", nil, nil
	failedAgain := failed
	failedAgain.ID = "f2"
	connecting := netTestConnection("c9", "example.com", "104.20.23.154:443", 0, 0)
	connecting.State, connecting.Reason, connecting.SentBytes, connecting.ReceivedBytes = "connecting", "", nil, nil
	inspection.Observed.Connections = append(inspection.Observed.Connections, failed, failedAgain, connecting)
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "  Allowed   1 connection · 773 B sent · 5.3 KB received\n" +
		"    api.example.com:443 · TLS\n" +
		"      203.0.113.5:443 · 2 attempts failed — the destination did not answer\n" +
		"    example.com:443 · TLS\n" +
		"      104.20.23.154:443 · 1 connection · 773 B sent · 5.3 KB received · 1 connecting\n"
	if !strings.Contains(got, want) {
		t.Errorf("failed and in-flight attempts:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "3 connections") || strings.Contains(got, "0 B sent") {
		t.Errorf("a failed attempt was counted as a connection:\n%s", got)
	}
}

// Acceptance: unmeasured values stay UNKNOWN. A nil member makes its group's
// total UNKNOWN rather than a precise number that counted it as zero, a
// saturated counter stays a lower bound, and missing counters never become a
// zero aggregate.
func TestInspectNeverInventsATotal(t *testing.T) {
	inspection := netTestClean()
	unknown := netTestConnection("c2", "example.com", "104.20.23.154:443", 0, 0)
	unknown.SentBytes, unknown.ReceivedBytes = nil, nil
	saturated := netTestConnection("c3", "big.example", "198.51.100.7:443", ^uint64(0), 1)
	inspection.Observed.Connections = []networkview.Connection{inspection.Observed.Connections[0], unknown, saturated}
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	for _, want := range []string{
		"      198.51.100.7:443 · 1 connection · ≥ 18446744.1 TB sent · 1 B received\n",
		"      104.20.23.154:443 · 2 connections · UNKNOWN sent · UNKNOWN received\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	inspection.Observed.Counters = nil
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if !strings.Contains(got, "  Allowed   UNKNOWN — no totals were recorded for this run\n") || strings.Contains(got, "0 B sent") {
		t.Errorf("missing counters were rendered as a number:\n%s", got)
	}
	empty := networkstate.Inspection{Freshness: networkstate.FreshnessNotObserved}
	got = renderNetRun(networkreport.View{ID: "run1"}, empty)
	if !strings.Contains(got, "  Allowed   UNKNOWN — nothing was recorded for this run\n") || !strings.Contains(got, "Full details: coop net inspect run1 --json") {
		t.Errorf("an unobserved run:\n%s", got)
	}
}

// Acceptance: maintenance, socket-inventory remnants and unattributed sockets
// never inflate or appear beneath Allowed. Coop's own resolver and an ownerless
// closing kernel block are explained internals and cost no line; a socket that
// genuinely could not be attributed is shown as such, with its reason, and
// never as allowed traffic.
func TestInspectKeepsNonWorkloadRowsOutOfAllowed(t *testing.T) {
	inspection := netTestClean()
	inspection.Observed.Connections = append(inspection.Observed.Connections,
		networkview.Connection{ID: "m1", State: "open", Transport: "tcp", NameSource: "trusted-maintenance", Peer: "1.1.1.1:443",
			SentBytes: networkview.Value(1920), ReceivedBytes: networkview.Value(4346)},
		networkview.Connection{ID: "u1", State: "unknown", Reason: "unattributed_socket", Transport: "tcp", NameSource: "unattributed", Peer: "198.51.100.9:443", Partial: true},
		networkview.Connection{ID: "u2", State: "unknown", Reason: "unattributed_socket", Transport: "tcp", NameSource: "unattributed-history", Peer: "198.51.100.9:443", Partial: true},
	)
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "  Allowed   1 connection · 773 B sent · 5.3 KB received\n" +
		"    example.com:443 · TLS\n" +
		"      104.20.23.154:443 · 1 connection · 773 B sent · 5.3 KB received\n" +
		"\n" +
		"  Other observed endpoints\n" +
		"    198.51.100.9:443 · TCP ×2 · never matched to a connection\n" +
		"\nFull details:"
	if !strings.Contains(got, want) {
		t.Fatalf("non-workload rows:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "1.1.1.1") || strings.Contains(got, "1.9 KB") {
		t.Errorf("coop's own resolver traffic surfaced as an endpoint or a total:\n%s", got)
	}
}

// Acceptance: raw grant traffic is per-rule kernel accounting, shown apart from
// destinations and only when a grant carried something — no host is invented
// inside a CIDR. A row names its rule the way the project file reads it; only a
// rule the run's policy no longer names keeps its keyed ID.
func TestInspectShowsRawTrafficPerRuleWithoutInventingHosts(t *testing.T) {
	inspection := netTestClean()
	inspection.Observed.AddressGrants = []networkview.AddressGrantObservation{
		{RuleID: "aaaa1111bbbb2222cccc3333dddd4444", Packets: 12, Bytes: 9000},
		{RuleID: "eeee5555ffff6666aaaa7777bbbb8888"},
		{RuleID: "9999aaaabbbbccccddddeeeeffff0000", Packets: 1, Bytes: 84},
	}
	inspection.AddressRules = map[string]egress.Rule{
		"aaaa1111bbbb2222cccc3333dddd4444": {To: egress.Destination{CIDR: "10.42.8.0/24"}, Protocol: "tcp", Ports: []int{5432}},
		"eeee5555ffff6666aaaa7777bbbb8888": {To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
	}
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "\n  Raw traffic — counted per rule, not per remote address\n" +
		"    10.42.8.0/24:5432 · TCP · 12 packets · 9.0 KB\n" +
		"    rule 9999aaaa · 1 packet · 84 B\n" +
		"\nFull details:"
	if !strings.Contains(got, want) {
		t.Errorf("raw traffic block:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "eeee5555") || strings.Contains(got, "service db") {
		t.Errorf("a grant that carried nothing got a row:\n%s", got)
	}
	inspection.Observed.AddressGrants = nil
	if got := renderNetRun(networkreport.View{ID: netTestRun}, inspection); strings.Contains(got, "Raw traffic") {
		t.Errorf("a run with no raw grants printed the raw block:\n%s", got)
	}
}

// Acceptance: zero allowed traffic is still a result, said in words, with no
// manufactured destination.
func TestInspectZeroTrafficIsStillAResult(t *testing.T) {
	inspection := netTestClean()
	inspection.Observed.Connections = nil
	inspection.Observed.Counters = &networkview.Counters{Connections: networkview.Value(0), SentBytes: networkview.Value(0), ReceivedBytes: networkview.Value(0), DeniedPackets: networkview.Value(0)}
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "Network run " + netTestRun + "\n\n  Allowed   no external connections\n\nFull details: coop net inspect " + netTestRun + " --json\n"
	if got != want {
		t.Errorf("zero-traffic run:\n%s\nwant:\n%s", got, want)
	}
	// Raw traffic is counted per rule, never as a connection: a run that sent only that did reach
	// the internet, and the line above its rows says so.
	inspection.Observed.AddressGrants = []networkview.AddressGrantObservation{{RuleID: "aaaa1111bbbb2222cccc3333dddd4444", Packets: 5, Bytes: 340}}
	inspection.AddressRules = map[string]egress.Rule{"aaaa1111bbbb2222cccc3333dddd4444": {To: egress.Destination{CIDR: "1.1.1.1/32"}, Protocol: "tcp", Ports: []int{80}}}
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want = "Network run " + netTestRun + "\n\n  Allowed   raw traffic only\n\n  Raw traffic — counted per rule, not per remote address\n" +
		"    1.1.1.1:80 · TCP · 5 packets · 340 B\n\nFull details: coop net inspect " + netTestRun + " --json\n"
	if got != want {
		t.Errorf("a run with only raw traffic:\n%s\nwant:\n%s", got, want)
	}
}

// Acceptance: refusals appear only when present, coalesced by destination,
// boundary and reason, with the real reason; a named refusal keeps the
// hostname-based explain action with the short run id; approval guidance is
// offered only when the evidence itself proves a rule; raw refused packets
// stay a count with no destination.
func TestInspectRefusalsCoalesceAndKeepTheExplainAction(t *testing.T) {
	port := 443
	inspection := netTestClean()
	inspection.Observed.Denials = []networkview.Denial{
		{ID: "d1", Source: "guard", Kind: "dns_denied", Reason: "unapproved_name", Name: "raw.githubusercontent.com"},
		{ID: "d2", Source: "guard", Kind: "dns_denied", Reason: "unapproved_name", Name: "raw.githubusercontent.com"},
		{ID: "d3", Source: "guard", Kind: "dns_denied", Reason: "unsafe_dns_answer", Name: "raw.githubusercontent.com"},
		{ID: "d4", Source: "socket-inventory", Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Peer: "203.0.113.5:8443", Port: &port},
	}
	inspection.Observed.Counters.DeniedPackets = networkview.Value(3)
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "\n⚠ Traffic to 2 remote addresses was blocked\n" +
		// One address refused for two reasons is listed once, so the count is the addresses shown.
		"  raw.githubusercontent.com\n" +
		"    DNS ×2\n" +
		"    DNS — a protected address\n" +
		"  203.0.113.5:8443 · direct connection — no rule allows that protocol and port\n" +
		// The kernel counted the direct connection's own packets, so beside its row the count is a
		// total, never a second set that recorded no address.
		"  3 packets were dropped in all, direct connections included\n" +
		"To see why: coop net blocked raw.githubusercontent.com --run e644f07a\n" +
		"\nFull details:"
	if !strings.Contains(got, want) {
		t.Fatalf("refusals:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "coop approve") {
		t.Errorf("DNS evidence proves no rule, yet approval guidance was offered:\n%s", got)
	}
	// A TLS refusal that carries an exact candidate earns the guidance, and the
	// explain action prefers that host: it is the one a human can act on.
	inspection.Observed.Denials = append(inspection.Observed.Denials, networkview.Denial{ID: "d5", Source: "guard", Kind: "tls_denied",
		Reason: "unapproved_name", Name: "registry.example.com", Port: &port,
		Candidate: &networkview.Candidate{ID: "c1", EvidenceID: "d5", AppliesTo: "next_run",
			Rule: egress.Rule{To: egress.Destination{Domain: "registry.example.com"}, Protocol: "tls", Ports: []int{443}}}})
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	for _, want := range []string{"⚠ Traffic to 3 remote addresses was blocked\n", "  registry.example.com:443 · TLS\n",
		"To see why: coop net blocked registry.example.com --run e644f07a\n",
		"  To allow it: add the rule shown by `coop net blocked`, then run `coop approve` on the host\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Refused raw packets alone are still the boundary being hit.
	inspection.Observed.Denials = nil
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if !strings.Contains(got, "\n⚠ 3 packets were blocked, and co:op did not record where they were going\n"+
		"  co:op only counts such packets. If a program failed because of this, check its own error for the address it wanted.\n") || strings.Contains(got, "coop net blocked") {
		t.Errorf("packet-only refusals:\n%s", got)
	}
	inspection.Observed.Counters.DeniedPackets = networkview.Value(1)
	if got = renderNetRun(networkreport.View{ID: netTestRun}, inspection); !strings.Contains(got, "\n⚠ 1 packet was blocked, and co:op did not record where it was going\n") {
		t.Errorf("one packet:\n%s", got)
	}
	// Beside a listed remote address the count is a row of its own, and says these are other packets.
	inspection.Observed.Counters.DeniedPackets = networkview.Value(3)
	inspection.Observed.Denials = []networkview.Denial{{ID: "d1", Source: "guard", Kind: "dns_denied", Reason: "dns_type_unsupported", Name: "example.com"}}
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	for _, want := range []string{"⚠ Traffic to 1 remote address was blocked\n", "  example.com · DNS — a lookup for something other than an address\n",
		"  3 other packets were blocked, and co:op did not record where they were going\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "raw packet") || strings.Contains(got, "dns_type_unsupported") {
		t.Errorf("the report kept internal wording:\n%s", got)
	}
}

// The run summary that once said "Traffic to 2 remote addresses was blocked" over three rows: a
// secret request refused for two reasons is one address, listed once with both reasons beneath it.
func TestInspectListsEachBlockedAddressOnce(t *testing.T) {
	port := 443
	inspection := netTestClean()
	inspection.Observed.Denials = []networkview.Denial{
		{ID: "d1", Source: "guard", Kind: "admission_failed", Reason: "secret_request_refused", Name: "httpbin.org"},
		{ID: "d2", Source: "guard", Kind: "admission_failed", Reason: "secret_host_request_refused", Name: "httpbin.org"},
		{ID: "d3", Source: "guard", Kind: "tls_denied", Reason: "unapproved_name", Name: "example.com", Port: &port},
	}
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "\n⚠ Traffic to 2 remote addresses was blocked\n" +
		"  httpbin.org\n" +
		"    admission — co:op refused to use a project secret on this request because box.secrets does not list it\n" +
		"    admission — co:op refused this request because neither box.secrets nor the network rules allow it\n" +
		"  example.com:443 · TLS\n"
	if !strings.Contains(got, want) {
		t.Fatalf("blocked addresses:\n%s\nwant to contain:\n%s", got, want)
	}
}

// A refusal at Coop's OWN listeners names no destination: a client in the box
// dialed the guard's port, or sent its DNS listener something it could not read
// as a query. Filing those under "traffic to a remote address was blocked" buries
// the rows that ARE about the internet behind a destination nobody can act on.
func TestInspectSeparatesRefusalsAtCoopsOwnListeners(t *testing.T) {
	port, from, alsoFrom := 15443, 51234, 51235
	inspection := netTestClean()
	inspection.Observed.Denials = []networkview.Denial{
		{ID: "d1", Source: "guard", Kind: "dns_denied", Reason: "dns_query_invalid", SourcePort: &from},
		{ID: "d2", Source: "guard", Kind: "dns_denied", Reason: "dns_query_invalid", SourcePort: &from},
		{ID: "d3", Source: "guard", Kind: "tls_denied", Reason: "tls_direct_dial_refused", Port: &port, SourcePort: &alsoFrom},
		{ID: "d4", Source: "guard", Kind: "tls_denied", Reason: "tls_direct_dial_refused", Port: &port},
		{ID: "d5", Source: "guard", Kind: "tls_denied", Reason: "tls_direct_dial_refused", Port: &port},
		{ID: "d6", Source: "guard", Kind: "dns_denied", Reason: "unapproved_name", Name: "unapproved.example.org"},
		// The reason alone never decides it: evidence that names where the attempt was
		// going is traffic, whatever the gateway could not read about it.
		{ID: "d7", Source: "guard", Kind: "dns_denied", Reason: "dns_query_invalid", Name: "named.example.org"},
	}
	got := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	want := "\n⚠ Traffic to 2 remote addresses was blocked\n" +
		"  unapproved.example.org · DNS\n" +
		"  named.example.org · DNS — a message the gateway could not read as a query\n" +
		"To see why: coop net blocked unapproved.example.org --run e644f07a\n" +
		"\n⚠ co:op's own gateway refused 5 requests from inside the box\n" +
		"  TLS — a connection made straight to the gateway's own port ×3\n" +
		"  DNS — a message the gateway could not read as a query ×2\n" +
		// The only handle on which client did it — and it is a SOURCE, never listed
		// among the destinations above. It comes before the line that closes the
		// section, because it is the one thing a reader can act on.
		"  from ports 51234, 51235 inside the box\n" +
		"  no destination was ever recorded, so no rule would have allowed these\n"
	if !strings.Contains(got, want) {
		t.Fatalf("local refusals:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "unknown destination") {
		t.Errorf("a refusal with no destination was still reported as one:\n%s", got)
	}
	// A destination the evidence WITHHELD is still a destination: only the id
	// survives projection, and that is what keeps a redacted run's traffic in the
	// traffic summary.
	inspection.Observed.Denials = append(inspection.Observed.Denials,
		networkview.Denial{ID: "d8", Source: "guard", Kind: "tls_denied", Reason: "tls_direct_dial_refused", DestinationID: "abc123", Port: &port})
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if !strings.Contains(got, "⚠ Traffic to 3 remote addresses was blocked\n") ||
		!strings.Contains(got, "⚠ co:op's own gateway refused 5 requests from inside the box\n") {
		t.Errorf("a withheld destination was swallowed as a local refusal:\n%s", got)
	}
	// Alone, they are the only exception — and still not "traffic". A refused raw
	// packet alongside is a kernel tally with no destination either, and keeps its
	// own sentence rather than joining them.
	inspection.Observed.Denials = inspection.Observed.Denials[:5]
	inspection.Observed.Counters.DeniedPackets = networkview.Value(2)
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if strings.Contains(got, "Traffic to") || strings.Contains(got, "coop net blocked") {
		t.Errorf("refusals at co:op's own listeners read as blocked traffic:\n%s", got)
	}
	for _, want := range []string{
		"⚠ 2 packets were blocked, and co:op did not record where they were going\n",
		"⚠ co:op's own gateway refused 5 requests from inside the box\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// One of each reads in the singular, without a repeat count — one port included.
	inspection.Observed.Denials = inspection.Observed.Denials[:1]
	inspection.Observed.Counters.DeniedPackets = networkview.Value(0)
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if !strings.Contains(got, "⚠ co:op's own gateway refused 1 request from inside the box\n") ||
		!strings.Contains(got, "  DNS — a message the gateway could not read as a query\n") ||
		!strings.Contains(got, "  from port 51234 inside the box\n") || strings.Contains(got, "×1") {
		t.Errorf("a single refusal did not read in the singular:\n%s", got)
	}
	// More ports than one row should carry: the rest are a count, not a wall.
	var many []networkview.Denial
	for i := range networkreport.MaxRefusalSources + 3 {
		source := 40000 + i
		many = append(many, networkview.Denial{ID: fmt.Sprintf("m%d", i), Source: "guard", Kind: "tls_denied",
			Reason: "tls_direct_dial_refused", Port: &port, SourcePort: &source})
	}
	inspection.Observed.Denials = many
	got = renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	if !strings.Contains(got, "  from ports 40000, 40001, 40002, 40003, 40004, 40005, and 3 more inside the box\n") {
		t.Errorf("a burst of sources did not bound its row:\n%s", got)
	}
}

// Acceptance: the interactive box's inline result and standalone inspect are
// ONE projection — the same aggregate, the same destinations and the same
// exception body from the same snapshot. Only the heading and the destination
// rows differ: the box says `Networking stats:` and carries each destination's
// own totals, because its reader just watched the run rather than choosing it.
func TestInlineRunViewIsTheStandaloneBody(t *testing.T) {
	port := 443
	inspection := netTestClean()
	inspection.Observed.Denials = []networkview.Denial{
		{ID: "d1", Source: "guard", Kind: "tls_denied", Reason: "unapproved_name", Name: "unapproved.example.org", Port: &port},
		{ID: "d2", Source: "guard", Kind: "tls_denied", Reason: "unapproved_name", Name: "unapproved.example.org", Port: &port},
	}
	standalone := renderNetRun(networkreport.View{ID: netTestRun}, inspection)
	inline := renderNetRun(networkreport.View{ID: netTestRun, Inline: true}, inspection)
	_, standaloneBody, _ := strings.Cut(standalone, "\n")
	_, inlineBody, _ := strings.Cut(inline, "\n")
	if !strings.HasPrefix(inline, "Networking stats:\n") || !strings.HasPrefix(standalone, "Network run "+netTestRun+"\n") {
		t.Fatalf("headings drifted:\n%s\n%s", inline, standalone)
	}
	// Everything from the exception block down is the same body, byte for byte.
	inlineExceptions := inlineBody[strings.Index(inlineBody, "\n⚠"):]
	if standaloneExceptions := standaloneBody[strings.Index(standaloneBody, "\n⚠"):]; inlineExceptions != standaloneExceptions {
		t.Fatalf("the inline exceptions are not the standalone body:\n%s\n%s", inlineExceptions, standaloneExceptions)
	}
	allowed, blocked := strings.Index(inline, "  Allowed   1 connection"), strings.Index(inline, "\n⚠ Traffic to 1 remote address was blocked\n")
	if allowed < 0 || blocked < allowed {
		t.Fatalf("allowed traffic must lead and the refusal follow:\n%s", inline)
	}
	for _, want := range []string{"    example.com:443 · TLS · 773 B sent · 5.3 KB received\n",
		"  unapproved.example.org:443 · TLS ×2\n", "To see why: coop net blocked unapproved.example.org --run e644f07a\n",
		"\nFull details: coop net inspect " + netTestRun + " --json\n"} {
		if !strings.Contains(inline, want) {
			t.Errorf("inline view is missing %q:\n%s", want, inline)
		}
	}
	if strings.Contains(inline, netTestRun+"\n") || strings.Contains(inline, "nothing was refused") || strings.Contains(inline, "\x1b") {
		t.Fatalf("inline view repeats the opaque id, the retired filler, or ANSI off a terminal:\n%s", inline)
	}
}

// Acceptance: live, unobserved, stale, partial, lossy, alerting and unhealthy
// runs each print only their applicable exception, in plain language; a
// terminal run's stopped gateway is never a warning.
func TestInspectLifecycleExceptionsAppearOnlyWhenPresent(t *testing.T) {
	live := netTestClean()
	live.Receipt, live.Observed.Terminal, live.Freshness, live.Cleanup = nil, false, networkstate.FreshnessFresh, "pending"
	live.Observed.Health.Gateway = networkview.Health{Status: "ready"}
	got := renderNetRun(networkreport.View{ID: netTestRun}, live)
	if !strings.HasPrefix(got, "Network run "+netTestRun+"\n● Live — totals are still changing\n\n  Allowed") {
		t.Errorf("a live run lacks its one context line:\n%s", got)
	}
	if strings.Contains(got, "⚠") {
		t.Errorf("a live run's expected state was reported as an exception:\n%s", got)
	}

	stale := live
	stale.Freshness = networkstate.FreshnessStale
	got = renderNetRun(networkreport.View{ID: netTestRun}, stale)
	if !strings.Contains(got, "\n⚠ Some network activity may be missing — no final record was sealed — the last observation was at 2026-09-10T14:49:38Z\n") || strings.Contains(got, "● Live") {
		t.Errorf("a stale unsealed run:\n%s", got)
	}
	// The same evidence while its supervisor is still running is a run in
	// progress, not a lost one: coop's recovery attempt learned that.
	owned := networkreport.View{ID: netTestRun, Cleanup: networkreport.Cleanup{Expected: true}}
	got = renderNetRun(owned, stale)
	if !strings.Contains(got, "\n● Live — last observed today 14:49\n") || strings.Contains(got, "⚠") {
		t.Errorf("a stale run with a live supervisor:\n%s", got)
	}
	starting := stale
	starting.Freshness, starting.Observed.Sequence = networkstate.FreshnessNotObserved, 0
	got = renderNetRun(owned, starting)
	if !strings.Contains(got, "\n● Live — nothing observed yet\n") || strings.Contains(got, "⚠") {
		t.Errorf("a starting run with a live supervisor:\n%s", got)
	}

	partial := netTestClean()
	partial.Receipt.Completeness = "partial"
	got = renderNetRun(networkreport.View{ID: netTestRun}, partial)
	if !strings.Contains(got, "\n⚠ Some network activity may be missing — the record was sealed with partial evidence\n") {
		t.Errorf("a partial receipt:\n%s", got)
	}

	lossy := netTestClean()
	lossy.Observed.Loss = networkview.Loss{Records: 2, DetailTruncated: true, OmittedDetails: networkview.Value(40), Reasons: []string{"kernel_terminal_sample_unavailable"}}
	lossy.Observed.Coverage.BoundaryAttribution = networkview.MetricCoverage{Status: "lower-bound", Reason: "unattributed_socket"}
	got = renderNetRun(networkreport.View{ID: netTestRun}, lossy)
	want := "\n⚠ Some network activity may be missing\n" +
		"  2 observation records were lost\n" +
		"  only part of the connection and blocked-attempt detail was kept (40 details dropped)\n" +
		"  the final observation was not recorded\n" +
		"  connection ownership are a lower bound — a socket could not be matched to a connection\n"
	if !strings.Contains(got, want) {
		t.Errorf("evidence gaps:\n%s\nwant to contain:\n%s", got, want)
	}

	alerting := netTestClean()
	alerting.Observed.Alerts = []networkview.Alert{{ID: "a1", Category: "denial_burst_dns", Severity: "warning", State: "active", WindowMillis: 60000,
		Threshold: networkview.AlertThreshold{Value: 20, Unit: "denied_dns_queries"}, Facts: networkview.AlertFacts{DNSQueries: 24}}}
	alerting.Observed.Loss.SuppressedAlerts = 1
	got = renderNetRun(networkreport.View{ID: netTestRun}, alerting)
	want = "\n⚠ 1 alert was raised\n" +
		"  a burst of blocked DNS lookups (warning) — 24 in 1m, over a threshold of 20\n" +
		"  1 more alert exceeded this run's alert budget and was not recorded\n"
	if !strings.Contains(got, want) {
		t.Errorf("alerts:\n%s\nwant to contain:\n%s", got, want)
	}

	unhealthy := live
	unhealthy.Observed.Health.Enforcer = networkview.Health{Status: "unknown", Reason: "unexpected_agent_connection"}
	got = renderNetRun(networkreport.View{ID: netTestRun}, unhealthy)
	if !strings.Contains(got, "\n⚠ The packet filter was unknown — the agent opened a connection outside the gateway's capture\n") {
		t.Errorf("an unhealthy enforcer:\n%s", got)
	}
	if got := renderNetRun(networkreport.View{ID: netTestRun}, netTestClean()); strings.Contains(got, "gateway") {
		t.Errorf("a terminal run's stopped gateway was reported:\n%s", got)
	}
}

// Acceptance: cleanup is never a success line; it is not an issue on a live
// run or while the supervisor still owns it; after coop's own recovery attempt
// a remaining problem names the external blocker with an exactly two-space
// continuation, and never tells the operator to run recovery.
func TestInspectCleanupIsReportedOnlyWhenStillOwed(t *testing.T) {
	clean := netTestClean()
	if got := renderNetRun(networkreport.View{ID: netTestRun}, clean); strings.Contains(got, "leanup") {
		t.Errorf("finished cleanup got a line:\n%s", got)
	}
	live := clean
	live.Receipt, live.Observed.Terminal, live.Freshness, live.Cleanup = nil, false, networkstate.FreshnessFresh, "pending"
	if got := renderNetRun(networkreport.View{ID: netTestRun}, live); strings.Contains(got, "leanup") {
		t.Errorf("a live run's pending cleanup got a warning:\n%s", got)
	}
	owed := clean
	owed.Cleanup = "pending"
	got := renderNetRun(networkreport.View{ID: netTestRun, Cleanup: networkreport.Cleanup{Blocker: "Docker is unavailable", Remedy: "Start Docker; co:op will retry automatically"}}, owed)
	want := "\n⚠ Cleanup incomplete — Docker is unavailable\n  Start Docker; co:op will retry automatically\n\nFull details:"
	if !strings.Contains(got, want) {
		t.Errorf("unresolved cleanup:\n%s\nwant to contain:\n%s", got, want)
	}
	if strings.Contains(got, "coop net recover") {
		t.Errorf("the operator was told to run routine recovery:\n%s", got)
	}
	if got := renderNetRun(networkreport.View{ID: netTestRun, Cleanup: networkreport.Cleanup{Expected: true}}, owed); strings.Contains(got, "leanup") {
		t.Errorf("a supervisor still cleaning up was reported as incomplete:\n%s", got)
	}
	// A view that made no attempt of its own (the watch's sealed projection)
	// still names who retries, never a bare headline.
	if got := renderNetRun(networkreport.View{ID: netTestRun}, owed); !strings.Contains(got, "\n⚠ Cleanup incomplete\n  co:op will retry automatically\n") {
		t.Errorf("cleanup owed with no attempt of this view's own:\n%s", got)
	}
	// The recovery result maps onto those terms: a live supervisor is expected,
	// a skipped daemon names itself, a failed removal keeps its cause.
	for _, tc := range []struct {
		result box.NetworkRecovery
		want   networkreport.Cleanup
	}{
		{box.NetworkRecovery{Live: true, Skipped: "its supervisor (pid 7) is still running or its identity is uncertain"}, networkreport.Cleanup{Expected: true}},
		{box.NetworkRecovery{Skipped: "the runtime it ran on is unavailable: Cannot connect to the Docker daemon"},
			networkreport.Cleanup{Blocker: "Docker is unavailable", Remedy: "Start Docker; co:op will retry automatically"}},
		{box.NetworkRecovery{Skipped: "the runtime at unix:///x.sock is a different daemon than the one this run used"},
			networkreport.Cleanup{Blocker: "Docker is connected to a different daemon than this run used", Remedy: "Reconnect to the original Docker daemon"}},
		{box.NetworkRecovery{Failures: []error{errors.New("guard: permission denied")}, Pending: []string{"guard"}},
			networkreport.Cleanup{Blocker: "guard: permission denied", Remedy: "co:op will retry automatically"}},
		{box.NetworkRecovery{Pending: []string{"ipc", "observations"}, PendingVolumes: 2},
			networkreport.Cleanup{Blocker: "2 temporary volumes are still in use", Remedy: "co:op will retry automatically"}},
		{box.NetworkRecovery{Removed: []string{"agent"}, Sealed: true}, networkreport.Cleanup{}},
	} {
		if got := netCleanupOf(tc.result); got != tc.want {
			t.Errorf("netCleanupOf(%+v) = %+v, want %+v", tc.result, got, tc.want)
		}
	}
}

func TestNetRunsFlagsRejectAnythingElse(t *testing.T) {
	opts, err := parseNetRunsFlags([]string{"--all", "--json"})
	if err != nil || !opts.all || !opts.json {
		t.Fatalf("parseNetRunsFlags = (%+v, %v)", opts, err)
	}
	if _, err := parseNetRunsFlags([]string{"--project", "/tmp"}); err == nil {
		t.Error("an unknown runs flag was accepted")
	}
	if _, err := parseNetRunsFlags([]string{"--all", "--all-projects"}); err == nil {
		t.Error("two scopes were accepted at once")
	}
}

func TestNetRunArgsTakeOneOptionalRun(t *testing.T) {
	opts, err := parseNetRunArgs("inspect", []string{"abc", "--json"})
	if err != nil || opts.id != "abc" || !opts.json {
		t.Fatalf("parseNetRunArgs = (%+v, %v)", opts, err)
	}
	// No run means the newest one recorded for this project, resolved later.
	if opts, err := parseNetRunArgs("inspect", []string{"--json"}); err != nil || opts.id != "" {
		t.Errorf("inspect without a run = (%+v, %v)", opts, err)
	}
	if _, err := parseNetRunArgs("inspect", []string{"a", "b"}); err == nil {
		t.Error("inspect with two runs was accepted")
	}
	if _, err := parseNetRunArgs("inspect", []string{"abc", "--destinations"}); err == nil {
		t.Error("inspect accepted an unknown flag")
	}
}

// Acceptance: every run command resolves a unique short prefix; an ambiguous
// one fails with the prefixes that would settle it, never a guess; a full id
// passes through; a listing that could not be read whole trusts no prefix.
func TestNetResolveRunAcceptsUniquePrefixesAndNeverGuesses(t *testing.T) {
	page := networkstate.ExecutionPage{Executions: []networkstate.ExecutionSummary{
		{ID: netTestRun}, {ID: netTestRunTwo}, {ID: "cb375d22ffffffffffffffffffffffff"}}}
	if got, err := netResolveRun(page, "e644", "coop net inspect"); err != nil || got != netTestRun {
		t.Errorf("unique prefix = (%q, %v)", got, err)
	}
	if got, err := netResolveRun(page, netTestRun, "coop net inspect"); err != nil || got != netTestRun {
		t.Errorf("full id = (%q, %v)", got, err)
	}
	_, err := netResolveRun(page, "cb375d22", "coop net inspect")
	if err == nil || !strings.Contains(err.Error(), "cb375d22a") || !strings.Contains(err.Error(), "cb375d22f") || strings.Contains(err.Error(), netTestRunTwo) {
		t.Errorf("ambiguous prefix = %v, want the two longer prefixes", err)
	}
	if _, err := netResolveRun(page, "0000", "coop net inspect"); err == nil || !strings.Contains(err.Error(), "coop net runs") {
		t.Errorf("unknown prefix = %v", err)
	}
	if _, err := netResolveRun(page, "not-hex", "coop net inspect"); err == nil {
		t.Error("a non-hex reference was accepted")
	}
	page.Incomplete = true
	if _, err := netResolveRun(page, "e644", "coop net inspect"); err == nil || !strings.Contains(err.Error(), "Use a full run ID") {
		t.Errorf("a prefix was trusted against an incomplete listing: %v", err)
	}
}

func TestExplicitNetRunWithoutHistoryNamesTheRequestedRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: &config.Config{}}
	for name, test := range map[string]struct {
		run  func() (int, error)
		code int
	}{
		"inspect": {func() (int, error) { return a.cmdNetRun("inspect", []string{"deadbeef"}) }, 2},
		"watch":   {func() (int, error) { return a.cmdNetRun("watch", []string{"deadbeef"}) }, 2},
		"export":  {func() (int, error) { return a.cmdNetExport([]string{"deadbeef"}) }, 2},
		"recover": {func() (int, error) { return a.cmdNetRecover([]string{"deadbeef"}) }, 2},
		"check":   {func() (int, error) { return a.netDiagnostic("check", []string{"example.com", "--run", "deadbeef"}) }, 2},
		"blocked": {func() (int, error) { return a.netDiagnostic("blocked", []string{"example.com", "--run", "deadbeef"}) }, 2},
	} {
		t.Run(name, func(t *testing.T) {
			code, err := test.run()
			if code != test.code || err == nil || !strings.Contains(err.Error(), `No network run matches "deadbeef"`) {
				t.Fatalf("explicit missing run = (%d, %v)", code, err)
			}
		})
	}
}

// A run ID nobody recorded is an unknown name, so every command that takes one exits 2 for it, short or
// full. Any other reason to show no run still exits 1.
func TestNetRunExitsTwoOnlyForAnUnknownRun(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	first, second := netRecordRun(t, store, project), netRecordRun(t, store, project)
	netSealRun(t, store, first)
	netSealRun(t, store, second)
	unknown := strings.Repeat("0", 32)
	if first.ID == unknown || second.ID == unknown {
		t.Fatal("the fixture recorded the run this test calls unknown")
	}
	a := &app{cfg: &config.Config{RepoOverride: project}}
	for verb, args := range map[string][]string{
		"inspect": nil, "watch": nil, "export": nil, "recover": nil,
		"check": {"example.com", "--run"}, "blocked": {"example.com", "--run"},
	} {
		for _, ref := range []string{"not-hex", unknown} {
			if code, err := a.cmdNet(append(append([]string{verb}, args...), ref)); code != 2 || err == nil || !strings.Contains(err.Error(), `No network run matches "`+ref+`"`) {
				t.Errorf("%s %s = (%d, %v), want exit 2 and the unknown run named", verb, ref, code, err)
			}
		}
	}
	if code, err := a.cmdNetRun("watch", nil); code != 1 || err == nil {
		t.Errorf("watch with nothing to follow = (%d, %v), want exit 1", code, err)
	}
}

func TestNetRecoverNeedsNoRuntimeWhenNothingNeedsCleanup(t *testing.T) {
	t.Run("no history", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		assertCleanRecoveryWithoutRuntime(t, nil)
	})
	t.Run("empty history", func(t *testing.T) {
		_ = netHostFixture(t)
		assertCleanRecoveryWithoutRuntime(t, nil)
	})
}

func assertCleanRecoveryWithoutRuntime(t *testing.T, args []string) {
	t.Helper()
	a := &app{cfg: &config.Config{RuntimeName: "definitely-not-a-runtime"}}
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdNetRecover(args) })
	if code != 0 || err != nil {
		t.Fatalf("clean recovery without a runtime = (%d, %v, %q)", code, err, out)
	}
	assertApprovedOutput(t, "26a-net-recover-nothing", out)
}

func TestNetRecoverStillRequiresRuntimeForPendingCleanup(t *testing.T) {
	store := netHostFixture(t)
	netRecordRun(t, store, netFixtureProject(t))
	a := &app{cfg: &config.Config{RuntimeName: "definitely-not-a-runtime"}}
	code, err := a.cmdNetRecover(nil)
	if code != -1 || err == nil || !strings.Contains(err.Error(), `runtime "definitely-not-a-runtime" not found`) {
		t.Fatalf("pending recovery without a runtime = (%d, %v)", code, err)
	}
}

// netCleanUpWithoutSeal settles a recorded run's resources and files the way its own teardown
// does, and stops before the seal: what a coop killed between its cleanup and its seal leaves.
func netCleanUpWithoutSeal(t *testing.T, store *networkstate.Store, record networkstate.Execution) networkstate.Execution {
	t.Helper()
	evidence, err := networkstate.OpenEvidence(store.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	ctx := context.Background()
	for _, resource := range record.Resources {
		if record, err = evidence.ConfirmResourceGone(ctx, record.ID, record.Revision, record.DaemonID, resource.Role, resource.Name); err != nil {
			t.Fatal(err)
		}
	}
	if record, err = evidence.CleanupArtifacts(ctx, record.ID, record.Revision); err != nil {
		t.Fatal(err)
	}
	return record
}

// A coop killed between its own cleanup and its seal leaves a run whose cleanup is complete and
// whose receipt is missing. `coop net recover` seals it, and needs no container runtime to do so,
// instead of reporting that nothing needs cleanup and leaving it unsealed.
func TestNetRecoverSealsARunWhoseCleanupFinishedBeforeItsSeal(t *testing.T) {
	store := netHostFixture(t)
	record := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, netFixtureProject(t)))
	netDepartSupervisor(t, store, record.ID)
	a := &app{cfg: &config.Config{RuntimeName: "definitely-not-a-runtime"}}
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNetRecover(nil) })
	want := "Network run " + networkreport.ShortID(record.ID) + " is already cleaned up.\n  Wrote its final record.\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("recover = (%d, %v, %q), want the run sealed: %q", code, err, out, want)
	}
	sealed, err := store.Execution(record.ID)
	if err != nil || sealed.Receipt == nil || sealed.Receipt.Workload != "supervisor_lost" || sealed.Receipt.Cleanup != "complete" {
		t.Fatalf("receipt = %+v, %v; want a supervisor_lost receipt with cleanup complete", sealed.Receipt, err)
	}
}

// The same run is `final record missing` in `coop net runs`, and inspecting it makes the same
// bounded attempt as for a pending cleanup, again without a container runtime. Recovery's own proof
// that the supervisor is gone decides: while it runs the run stays unsealed; once it is gone,
// inspect seals it.
func TestInspectSettlesADeadRunWhoseCleanupFinishedBeforeItsSeal(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, project))
	a := &app{cfg: &config.Config{RepoOverride: project, RuntimeName: "definitely-not-a-runtime"}}
	inspect := func() string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdNetRun("inspect", []string{record.ID}); code != 0 || err != nil {
				t.Fatalf("coop net inspect = (%d, %v)", code, err)
			}
		})
	}
	// This test is the run's supervisor, and it is still running.
	inspect()
	if again, err := store.Execution(record.ID); err != nil || again.Receipt != nil {
		t.Fatalf("inspect sealed a run its live supervisor owns: %+v %v", again.Receipt, err)
	}
	netDepartSupervisor(t, store, record.ID)
	out := inspect()
	sealed, err := store.Execution(record.ID)
	if err != nil || sealed.Receipt == nil || sealed.Receipt.Workload != "supervisor_lost" || sealed.Receipt.Cleanup != "complete" {
		t.Fatalf("receipt = %+v, %v; want inspect to seal a supervisor_lost receipt with cleanup complete:\n%s", sealed.Receipt, err, out)
	}
	for _, forbidden := range []string{"Cleanup incomplete", "no final record was sealed", "Live"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("inspect printed %q for the run it sealed:\n%s", forbidden, out)
		}
	}
}

// Acceptance: inspect without a run selects the newest recorded run of the
// current project only; watch selects the sole active one and refuses to pick
// among several.
func TestNetSelectRunDefaultsToThisProjectsNewestOrSoleActive(t *testing.T) {
	project := t.TempDir()
	a := &app{cfg: &config.Config{RepoOverride: project}}
	page := networkstate.ExecutionPage{Executions: []networkstate.ExecutionSummary{
		{ID: netTestRunTwo, Project: project, StartedAt: time.Unix(20, 0), Final: false},
		{ID: netTestRun, Project: project, StartedAt: time.Unix(10, 0), Final: true},
		{ID: "ffffffffffffffffffffffffffffffff", Project: "/elsewhere", StartedAt: time.Unix(30, 0), Final: false}}}
	if got, err := a.netSelectRun("inspect", page, ""); err != nil || got != netTestRunTwo {
		t.Errorf("inspect default = (%q, %v), want this project's newest", got, err)
	}
	if got, err := a.netSelectRun("watch", page, ""); err != nil || got != netTestRunTwo {
		t.Errorf("watch default = (%q, %v), want the sole active run", got, err)
	}
	page.Executions[1].Final = false
	if _, err := a.netSelectRun("watch", page, ""); err == nil || !strings.Contains(err.Error(), "Choose a network run to watch") {
		t.Errorf("two unfinished runs were not refused: %v", err)
	}
	page.Executions = page.Executions[2:]
	if _, err := a.netSelectRun("inspect", page, ""); err == nil || !strings.Contains(err.Error(), "No network run recorded for this project") {
		t.Errorf("another project's run was selected: %v", err)
	}
	if got, err := a.netSelectRun("inspect", page, "ffff"); err != nil || got != "ffffffffffffffffffffffffffffffff" {
		t.Errorf("an explicit prefix must still resolve anywhere: (%q, %v)", got, err)
	}
}

// Acceptance: `coop net runs` is this project's 25 newest runs and a pointer at
// the rest; --all widens how many are listed, never whose they are.
func TestNetRunsDefaultsToTheNewestOfThisProjectAndAllStaysInIt(t *testing.T) {
	store := netHostFixture(t)
	project, elsewhere := netFixtureProject(t), netFixtureProject(t)
	mine := map[string]bool{}
	for range netRecentRuns + 1 {
		mine[networkreport.ShortID(netRecordRun(t, store, project).ID)] = true
	}
	foreign := networkreport.ShortID(netRecordRun(t, store, elsewhere).ID)
	a := &app{cfg: &config.Config{RepoOverride: project}}
	listed := func(t *testing.T, args []string) (string, int) {
		t.Helper()
		out := captureStdout(t, func() {
			if code, err := a.cmdNetRuns(args); code != 0 || err != nil {
				t.Fatalf("coop net runs %v = (%d, %v)", args, code, err)
			}
		})
		if strings.Contains(out, foreign) {
			t.Fatalf("another project's run was listed:\n%s", out)
		}
		rows := 0
		for _, line := range strings.Split(out, "\n") {
			if id, _, found := strings.Cut(strings.TrimPrefix(line, "  "), "  "); found && mine[id] {
				rows++
			}
		}
		return out, rows
	}
	out, rows := listed(t, nil)
	if rows != netRecentRuns {
		t.Fatalf("default listing showed %d runs, want %d:\n%s", rows, netRecentRuns, out)
	}
	if !strings.Contains(out, "\nShowing 25 of 26 · coop net runs --all\n") {
		t.Errorf("the bounded listing does not point at the rest:\n%s", out)
	}
	if out, rows := listed(t, []string{"--all"}); rows != netRecentRuns+1 {
		t.Errorf("--all showed %d of this project's runs:\n%s", rows, out)
	}
	// --json says the same: how many runs there are, and whether it holds only the newest of them.
	for _, tc := range []struct {
		args        []string
		runs, total int
		more        bool
	}{
		{[]string{"--json"}, netRecentRuns, netRecentRuns + 1, true},
		{[]string{"--all", "--json"}, netRecentRuns + 1, netRecentRuns + 1, false},
		{[]string{"--all-projects", "--json"}, netRecentRuns + 2, netRecentRuns + 2, false},
	} {
		var listing netListingJSON
		if err := json.Unmarshal([]byte(captureStdout(t, func() {
			if code, err := a.cmdNetRuns(tc.args); code != 0 || err != nil {
				t.Fatalf("coop net runs %v = (%d, %v)", tc.args, code, err)
			}
		})), &listing); err != nil {
			t.Fatal(err)
		}
		if len(listing.Runs) != tc.runs || listing.Total != tc.total || listing.More != tc.more {
			t.Errorf("coop net runs %v = %d runs of %d, more %t; want %d of %d, more %t", tc.args, len(listing.Runs), listing.Total, listing.More, tc.runs, tc.total, tc.more)
		}
		for _, run := range listing.Runs {
			if all := tc.args[0] == "--all-projects"; all != (run.ProjectPath != "") || all && run.ProjectName != filepath.Base(run.ProjectPath) {
				t.Errorf("coop net runs %v named run %s's project as %q at %q", tc.args, run.ID, run.ProjectName, run.ProjectPath)
			}
		}
	}
	// --all-projects lists each project's 25 newest, under that project, with the count of the rest.
	out = captureStdout(t, func() {
		if code, err := a.cmdNetRuns([]string{"--all-projects"}); code != 0 || err != nil {
			t.Fatalf("coop net runs --all-projects = (%d, %v)", code, err)
		}
	})
	rows = 0
	for _, line := range strings.Split(out, "\n") {
		if id, _, found := strings.Cut(strings.TrimPrefix(line, "  "), "  "); found && mine[id] {
			rows++
		}
	}
	if rows != netRecentRuns || strings.Count(out, "Showing") != 1 || !strings.Contains(out, "\n  Showing 25 of 26 · coop net runs --all\n") || !strings.Contains(out, foreign) {
		t.Errorf("--all-projects showed %d of this project's runs:\n%s", rows, out)
	}
}

// Each project in the host listing keeps its own newest 25: a busy project neither hides a quiet
// one nor shows all of its history, and a project with exactly 25 gets no count.
func TestNetRunsAllProjectsListsTheNewestOfEachProject(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	var runs []netRun
	for i := range 120 {
		runs = append(runs, netRun{ExecutionSummary: networkstate.ExecutionSummary{ID: fmt.Sprintf("%032x", i),
			Project: "/work/busy", StartedAt: now.Add(-time.Duration(i) * time.Minute), Final: true}, Outcome: "1 connection"})
		if i < netRecentRuns {
			runs = append(runs, netRun{ExecutionSummary: networkstate.ExecutionSummary{ID: fmt.Sprintf("f%031x", i),
				Project: "/work/quiet", StartedAt: now.Add(-time.Duration(i)*time.Minute - time.Second), Final: true}, Outcome: "1 connection"})
		}
	}
	var b bytes.Buffer
	writeNetRuns(&b, ui.Palette{}, now, runs, len(runs), netRunsOptions{allProjects: true}, networkstate.ExecutionPage{})
	got := b.String()
	busy, quiet, _ := strings.Cut(got, "\nquiet\n")
	if n := strings.Count(busy, "1 connection"); n != netRecentRuns || !strings.HasSuffix(busy, "\n  Showing 25 of 120 · coop net runs --all\n") {
		t.Errorf("the busy project listed %d runs:\n%s", n, got)
	}
	if n := strings.Count(quiet, "1 connection"); n != netRecentRuns || strings.Contains(quiet, "Showing") {
		t.Errorf("the quiet project listed %d runs:\n%s", n, got)
	}
}

// The run index chooses the rows, but each row shown is its record: one whose record names another
// project or start than the index said, or that has no readable record, is not listed, so an index
// that gives this project another project's run never shows it here.
func TestNetRunsShowOnlyRunsTheirRecordsConfirm(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	row := func(id, project string) netRun {
		return netRun{ExecutionSummary: networkstate.ExecutionSummary{ID: id, Project: project, StartedAt: now}, Outcome: netActivityUnknown}
	}
	open := row("open", "/work/mine")
	open.sshMode = "open"
	runs := []netRun{row("confirmed", "/work/mine"), row("foreign", "/work/mine"), row("moved", "/work/mine"), row("gone", "/work/mine"), open}
	records := map[string]networkstate.ExecutionSummary{
		"confirmed": {ID: "confirmed", Project: "/work/mine", StartedAt: now, Final: true, Epoch: "e"},
		"foreign":   {ID: "foreign", Project: "/work/other", StartedAt: now},
		"moved":     {ID: "moved", Project: "/work/mine", StartedAt: now.Add(time.Second)},
	}
	got := netWithRecords(runs, records)
	if len(got) != 2 || got[0].ID != "confirmed" || !got[0].Final || got[0].Epoch != "e" || got[1].ID != "open" {
		t.Fatalf("listed %+v; want the confirmed run with its record's summary and the open run", got)
	}
}

// Every row a listing prints comes from a record it read: when one of a project's newest 25 cannot
// be read, the next run takes its place, and the counts leave it out, in text and JSON alike.
func TestNetRunsFillTheNewestFromReadRecords(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	var ids []string
	for range netRecentRuns + 2 {
		ids = append(ids, netRecordRun(t, store, project).ID)
	}
	a := &app{cfg: &config.Config{RepoOverride: project}}
	runs := func(t *testing.T, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdNetRuns(args); code != 0 || err != nil {
				t.Fatalf("coop net runs %v = (%d, %v)", args, code, err)
			}
		})
	}
	_ = runs(t, "--json") // the index names every run before the newest record is damaged
	broken := ids[len(ids)-1]
	if err := os.WriteFile(filepath.Join(store.Path(), "execution-"+broken+".json"), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	readable := map[string]bool{}
	for _, id := range ids[:len(ids)-1] {
		readable[networkreport.ShortID(id)] = true
	}
	for _, args := range [][]string{{"--all-projects"}, nil} {
		out := runs(t, args...)
		rows := 0
		for _, line := range strings.Split(out, "\n") {
			id, _, found := strings.Cut(strings.TrimPrefix(line, "  "), "  ")
			if !found || len(id) != networkreport.ShortIDLen || strings.Trim(id, "0123456789abcdef") != "" {
				continue
			}
			if !readable[id] {
				t.Fatalf("coop net runs %v printed run %s, whose record it did not read:\n%s", args, id, out)
			}
			rows++
		}
		if rows != netRecentRuns || !strings.Contains(out, "Showing 25 of 26 · coop net runs --all") ||
			!strings.Contains(out, "1 record could not be read") || strings.Contains(out, "final record missing") {
			t.Errorf("coop net runs %v showed %d rows:\n%s", args, rows, out)
		}
	}
	for _, tc := range []struct {
		args        []string
		runs, total int
	}{{[]string{"--json"}, netRecentRuns, netRecentRuns + 1}, {[]string{"--all", "--json"}, netRecentRuns + 1, netRecentRuns + 1}} {
		var listing netListingJSON
		if err := json.Unmarshal([]byte(runs(t, tc.args...)), &listing); err != nil {
			t.Fatal(err)
		}
		if len(listing.Runs) != tc.runs || listing.Total != tc.total || listing.Unreadable != 1 || !listing.Incomplete {
			t.Errorf("coop net runs %v = %d runs of %d, %d unreadable; want %d of %d, 1", tc.args, len(listing.Runs), listing.Total, listing.Unreadable, tc.runs, tc.total)
		}
	}
}

// A folder outside Git is the project `coop run` uses there, so every view reads that folder's runs
// and access from it, and the home folder, which Coop never uses as a project, is refused for that
// reason — never as records Coop could not read.
func TestNetViewsFindTheProjectCoopRunUsesOutsideGit(t *testing.T) {
	a, folder := servicesProject(t, "box:\n  egress: filtered\n", "")
	store := netHostFixture(t)
	a.cfg.RepoOverride = ""
	a.rt, a.rtSet = containerruntime.Runtime{Name: "fixture-runtime"}, true // inspect tries the run's cleanup once
	if _, err := os.Stat(filepath.Join(folder, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the fixture folder is in Git: %v", err)
	}
	finished := netSealRun(t, store, netRecordRun(t, store, folder))
	t.Chdir(folder)
	run := func(t *testing.T, name string, command func() (int, error)) (string, int, error) {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() { code, err = command() })
		return out, code, err
	}
	if out, code, err := run(t, "runs", func() (int, error) { return a.cmdNetRuns(nil) }); code != 0 || err != nil || !strings.Contains(out, networkreport.ShortID(finished.ID)) {
		t.Errorf("coop net runs = (%d, %v):\n%s", code, err, out)
	}
	if out, code, err := run(t, "inspect", func() (int, error) { return a.cmdNetRun("inspect", nil) }); code != 0 || err != nil || !strings.HasPrefix(out, "Network run "+finished.ID+"\n") {
		t.Errorf("coop net inspect = (%d, %v):\n%s", code, err, out)
	}
	if _, code, err := run(t, "watch", func() (int, error) { return a.cmdNetRun("watch", nil) }); code != 1 || err == nil || !strings.Contains(err.Error(), "No unfinished network run for this project") {
		t.Errorf("coop net watch = (%d, %v), want this project's own answer", code, err)
	}
	if out, code, err := run(t, "net", a.cmdNetAccess); code != 0 || err != nil || !strings.Contains(out, "For more details see:") {
		t.Errorf("coop net = (%d, %v):\n%s", code, err, out)
	}
	if _, code, err := run(t, "check", func() (int, error) { return a.netDiagnostic("check", []string{"example.com"}) }); err != nil || code != netCheckExit(false) {
		t.Errorf("coop net check example.com = (%d, %v), want the blocked answer", code, err)
	}
	home := netFixtureProject(t)
	t.Setenv("HOME", home)
	t.Chdir(home)
	for name, command := range map[string]func() (int, error){
		"runs":    func() (int, error) { return a.cmdNetRuns(nil) },
		"inspect": func() (int, error) { return a.cmdNetRun("inspect", nil) },
		"watch":   func() (int, error) { return a.cmdNetRun("watch", nil) },
		"net":     a.cmdNetAccess,
	} {
		if _, code, err := run(t, name, command); code != 1 || !errors.Is(err, box.ErrHomeProject) {
			t.Errorf("coop net %s in the home folder = (%d, %v), want the home folder refusal", name, code, err)
		}
	}
	// check names the other way it can answer, a recorded run.
	if _, code, err := run(t, "check", func() (int, error) { return a.netDiagnostic("check", []string{"example.com"}) }); code != 1 || err == nil ||
		!strings.Contains(err.Error(), "needs a project") || !strings.Contains(err.Error(), "--run") {
		t.Errorf("coop net check in the home folder = (%d, %v)", code, err)
	}
}

// A run with no final record whose supervisor still runs is live, as `coop net inspect` says, in
// the listing and its JSON; one whose supervisor is gone keeps the words for what it still owes.
func TestNetRunsShowsARunWhoseSupervisorRunsAsLive(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	live := netRecordRun(t, store, project)
	dead := netRecordRun(t, store, project)
	netDepartSupervisor(t, store, dead.ID)
	a := &app{cfg: &config.Config{RepoOverride: project}}
	out := captureStdout(t, func() {
		if code, err := a.cmdNetRuns(nil); code != 0 || err != nil {
			t.Fatalf("coop net runs = (%d, %v)", code, err)
		}
	})
	rows := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if id, _, found := strings.Cut(strings.TrimPrefix(line, "  "), "  "); found {
			rows[id] = line
		}
	}
	if row := rows[networkreport.ShortID(live.ID)]; !strings.HasSuffix(row, " · live") || strings.Contains(row, "missing") || strings.Contains(row, "pending") {
		t.Errorf("a running run's row = %q, want it live", row)
	}
	if row := rows[networkreport.ShortID(dead.ID)]; !strings.HasSuffix(row, " · final record missing · cleanup pending") {
		t.Errorf("a departed run's row = %q, want what it still owes", row)
	}
	var listing netListingJSON
	if err := json.Unmarshal([]byte(captureStdout(t, func() {
		if code, err := a.cmdNetRuns([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("coop net runs --json = (%d, %v)", code, err)
		}
	})), &listing); err != nil {
		t.Fatal(err)
	}
	for _, run := range listing.Runs {
		if want := run.ID == live.ID; run.Live != want || run.Final || !run.CleanupPending {
			t.Errorf("run %s in --json: live %t final %t cleanup_pending %t; want live %t, no final record, cleanup pending", run.ID, run.Live, run.Final, run.CleanupPending, want)
		}
	}
}

// Acceptance: inspecting an interrupted run makes coop's own bounded recovery
// attempt first. A runtime it cannot reach leaves the run exactly as pending as
// it found it, names the real blocker, and still renders the retained evidence.
func TestInspectSettlesADeadRunItselfAndKeepsItPendingWhenItCannot(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netRecordRun(t, store, project)
	netDepartSupervisor(t, store, record.ID)
	a := &app{cfg: &config.Config{RepoOverride: project}, rt: containerruntime.Runtime{Name: "fixture-runtime"}, rtSet: true}
	out := captureStdout(t, func() {
		if code, err := a.cmdNetRun("inspect", []string{record.ID}); code != 0 || err != nil {
			t.Fatalf("coop net inspect = (%d, %v)", code, err)
		}
	})
	want := "\n⚠ Cleanup incomplete — Docker is unavailable\n" +
		"  Start Docker; co:op will retry automatically\n"
	if !strings.Contains(out, want) {
		t.Fatalf("inspect made no recovery attempt of its own:\n%s\nwant to contain:\n%s", out, want)
	}
	for _, forbidden := range []string{"coop net recover", "\x1b"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("inspect printed %q:\n%s", forbidden, out)
		}
	}
	// The evidence coop did retain is still the report: the run, its allowed
	// block and the same footer every inspection ends with.
	for _, line := range []string{"Network run " + record.ID + "\n", "  Allowed   UNKNOWN — nothing was recorded for this run\n",
		"Full details: coop net inspect " + record.ID + " --json\n"} {
		if !strings.Contains(out, line) {
			t.Errorf("inspect dropped %q from the projection:\n%s", line, out)
		}
	}
	// Nothing was claimed settled: the next start still owes this cleanup.
	again, err := store.Execution(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Receipt != nil {
		t.Errorf("a run coop could not touch was sealed: %+v", again.Receipt)
	}
	page, err := netExecutions()
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Executions) != 1 || !page.Executions[0].CleanupPending {
		t.Errorf("the run stopped being pending after a failed attempt: %+v", page.Executions)
	}
}

// Acceptance: an export is the sealed receipt and nothing else, redacted unless
// the operator asks for the names on their own machine — and a run that has not
// sealed one is refused rather than exported as null.
func TestNetExportWithholdsDestinationsUnlessAsked(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	record := netSealRun(t, store, netRecordRun(t, store, project))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	export := func(t *testing.T, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdNetExport(args); code != 0 || err != nil {
				t.Fatalf("coop net export %v = (%d, %v)", args, code, err)
			}
		})
	}
	redacted := export(t, record.ID)
	for _, secret := range []string{"example.com", "104.20.23.154"} {
		if strings.Contains(redacted, secret) {
			t.Errorf("the default export carried %q — a blocked or allowed name can encode a secret:\n%s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, `"digest_scope":"destinations-withheld"`) {
		t.Errorf("the default export does not say what it withheld:\n%s", redacted)
	}
	included := export(t, record.ID, "--include-addresses")
	for _, want := range []string{`"example.com"`, `"104.20.23.154:443"`, `"digest_scope":"destinations-included"`} {
		if !strings.Contains(included, want) {
			t.Errorf("the asked-for export is missing %s:\n%s", want, included)
		}
	}

	// What it writes is the receipt contract, not this host's local inspection.
	var receipt networkview.Receipt
	if err := json.Unmarshal([]byte(included), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.ID != record.ID || receipt.Finality != "final" || receipt.Workload != "exited" {
		t.Errorf("exported receipt = %+v, want the sealed record of this run", receipt)
	}
	for _, local := range []string{`"read_at"`, `"freshness"`, `"observed"`, `"revision"`} {
		if strings.Contains(included, local) {
			t.Errorf("the export carried the local inspection field %s:\n%s", local, included)
		}
	}
	// The checksum is a fingerprint of what is in the file, and never claims to
	// be more than that.
	for _, overclaim := range []string{"signed", "signature", "attest", "proof", "tamper"} {
		if strings.Contains(strings.ToLower(included), overclaim) {
			t.Errorf("the export describes its checksum as %q:\n%s", overclaim, included)
		}
	}

	// A run with nothing sealed has no record to share.
	pending := netRecordRun(t, store, project)
	code, exportErr := a.cmdNetExport([]string{pending.ID})
	var usage *ui.UsageError
	if code != 1 || !errors.As(exportErr, &usage) {
		t.Fatalf("exporting unsealed run=%d %v", code, exportErr)
	}
	shortID := pending.ID[:8]
	if usage.Headline != "Network run "+shortID+" has no final record yet" || len(usage.Rows) != 1 || usage.Rows[0] != [2]string{"Current report:", "coop net inspect " + shortID} {
		t.Fatalf("unsealed export remedy=%+v", usage)
	}
	assertApprovedOutput(t, "24a-net-export-unfinished", strings.ReplaceAll(usage.Render(ui.Palette{}), shortID, "e644f07a"))
	for name, args := range map[string][]string{
		"no run":       nil,
		"two runs":     {record.ID, "cb375d22"},
		"unknown flag": {record.ID, "--destinations"},
	} {
		if code, err := a.cmdNetExport(args); code != 2 || err == nil {
			t.Errorf("coop net export with %s = (%d, %v), want a usage refusal", name, code, err)
		}
	}
}

func TestNetListingDTOPublishesOnlyItsAllowlist(t *testing.T) {
	runs := []netRun{{ExecutionSummary: networkstate.ExecutionSummary{ID: "a", Epoch: "e", Project: "/private/host/secret-project",
		StartedAt: time.Unix(1, 0).UTC(), Final: true}, Outcome: "1 connection"}}
	encode := func(dto netListingJSON) string {
		var buf bytes.Buffer
		if err := netWriteJSON(&buf, dto); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	data := encode(netListingDTO(runs, 27, networkstate.ExecutionPage{Unreadable: 2, Incomplete: true}, false))
	// The retained record carries the owner's project path. Publishing it by
	// growing into a serialized type is exactly what the allowlist prevents.
	if strings.Contains(data, "secret-project") || strings.Contains(data, "1 connection") {
		t.Errorf("listing DTO leaked the project path or the text view: %s", data)
	}
	for _, want := range []string{`"id":"a"`, `"final":true`, `"live":false`, `"total":27`, `"more":true`, `"unreadable":2`, `"incomplete":true`} {
		if !strings.Contains(data, want) {
			t.Errorf("listing DTO is missing %s: %s", want, data)
		}
	}
	// Every project's listing names each run's project, as its text does, so a script can group them.
	data = encode(netListingDTO(runs, 1, networkstate.ExecutionPage{}, true))
	for _, want := range []string{`"project_name":"secret-project"`, `"project_path":"/private/host/secret-project"`, `"total":1`, `"more":false`} {
		if !strings.Contains(data, want) {
			t.Errorf("the listing of every project is missing %s: %s", want, data)
		}
	}
}

func TestNetFilterProjectMatchesThroughSymlinks(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	project, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{project, alias}, {alias, project}} {
		runs := []networkstate.ExecutionSummary{{ID: "a", Project: pair[0]}, {ID: "b", Project: t.TempDir()}}
		got := netFilterProject(runs, pair[1])
		if len(got) != 1 || got[0].ID != "a" {
			t.Fatalf("real symlink identity=%+v", got)
		}
	}
	if got := netFilterProject([]networkstate.ExecutionSummary{{ID: "a", Project: project}}, t.TempDir()); got != nil {
		t.Fatalf("unrelated project matched: %+v", got)
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	// A vanished target has no symlink identity; only the same cleaned path matches.
	runs := []networkstate.ExecutionSummary{{ID: "a", Project: project}}
	if got := netFilterProject(runs, filepath.Join(project, ".")); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("nonexistent clean-path fallback=%+v", got)
	}
	if got := netFilterProject(runs, alias); got != nil {
		t.Fatalf("broken alias invented identity=%+v", got)
	}
}

// A watch opens with one heading and what the run already did, appends only
// what is new, and closes with the shared projection exactly once. It never
// repaints and never prints a heartbeat.
func TestWatchAppendsNewEventsAndRendersTheFinalProjectionOnce(t *testing.T) {
	reads := []networkstate.Inspection{
		{Freshness: networkstate.FreshnessNotObserved, Revision: 1},
		{Freshness: networkstate.FreshnessFresh, Revision: 2, Observed: networkview.Snapshot{Sequence: 1,
			Connections: []networkview.Connection{netTestConnection("c1", "example.com", "104.20.23.154:443", 1, 2)},
			Denials:     []networkview.Denial{{ID: "d1", Kind: "dns_denied", Name: "example.org", Reason: "unapproved_name"}}}},
		{Freshness: networkstate.FreshnessFresh, Revision: 3, Observed: networkview.Snapshot{Sequence: 2,
			Connections: []networkview.Connection{netTestConnection("c1", "example.com", "104.20.23.154:443", 1, 2)},
			Denials:     []networkview.Denial{{ID: "d1", Kind: "dns_denied", Name: "example.org", Reason: "unapproved_name"}}}},
		{Freshness: networkstate.FreshnessTerminal, Revision: 4, Observed: networkview.Snapshot{Sequence: 3, Terminal: true},
			Receipt: &networkview.Receipt{ID: "run1", Finality: "final", Completeness: "partial"}},
	}
	var out bytes.Buffer
	tick := make(chan time.Time, len(reads))
	for range reads {
		tick <- time.Unix(0, 0)
	}
	i := 0
	code, err := runNetWatch(netWatchDeps{
		ctx: context.Background(), tick: tick, now: func() time.Time { return time.Unix(int64(i), 0) },
		out: &out, id: "run1", palette: ui.Palette{},
		read: func(time.Time) (networkstate.Inspection, error) {
			value := reads[i]
			if i < len(reads)-1 {
				i++
			}
			return value, nil
		},
	})
	if code != 0 || err != nil {
		t.Fatalf("runNetWatch = (%d, %v)", code, err)
	}
	text := out.String()
	if headings := strings.Count(text, "Network run run1"); headings != 2 {
		t.Errorf("printed %d headings, want the opening one and the final projection:\n%s", headings, text)
	}
	for _, want := range []string{"Allowed example.com:443 · TLS\n", "Blocked example.org · DNS\n", "Full details: coop net inspect run1 --json\n",
		"⚠ Some network activity may be missing — the record was sealed with partial evidence\n"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("want exactly one %q in:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"so far", "fresh,", "not sealed yet"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("the stream printed a status ledger %q:\n%s", forbidden, text)
		}
	}
}

// Acceptance: --json is the same stream as NDJSON — one whole inspection per
// change, each on its own line carrying its own freshness and loss, none of the
// human view's prose, and every event bounded on its own.
func TestWatchJSONIsOneBoundedInspectionPerChange(t *testing.T) {
	reads := []networkstate.Inspection{
		{Freshness: networkstate.FreshnessNotObserved, Revision: 1},
		{Freshness: networkstate.FreshnessFresh, Revision: 2, Observed: networkview.Snapshot{Sequence: 1,
			Connections: []networkview.Connection{netTestConnection("c1", "example.com", "104.20.23.154:443", 1, 2)}}},
		{Freshness: networkstate.FreshnessFresh, Revision: 2, Observed: networkview.Snapshot{Sequence: 1,
			Connections: []networkview.Connection{netTestConnection("c1", "example.com", "104.20.23.154:443", 1, 2)}}},
		{Freshness: networkstate.FreshnessTerminal, Revision: 3, Observed: networkview.Snapshot{Sequence: 2, Terminal: true},
			Receipt: &networkview.Receipt{ID: "run1", Finality: "final", Completeness: "partial"}},
	}
	var out bytes.Buffer
	tick := make(chan time.Time, len(reads))
	for range reads {
		tick <- time.Unix(0, 0)
	}
	i := 0
	code, err := runNetWatch(netWatchDeps{
		ctx: context.Background(), tick: tick, now: func() time.Time { return time.Unix(int64(i), 0) },
		out: &out, json: true, id: "run1", palette: ui.Palette{},
		read: func(time.Time) (networkstate.Inspection, error) {
			value := reads[i]
			if i < len(reads)-1 {
				i++
			}
			return value, nil
		},
	})
	if code != 0 || err != nil {
		t.Fatalf("runNetWatch = (%d, %v)", code, err)
	}
	if !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("the NDJSON stream does not end its last event:\n%q", out.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	var events []networkstate.Inspection
	for n, line := range lines {
		var event networkstate.Inspection
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("line %d is not one whole inspection: %v\n%s", n, err, line)
		}
		if event.Freshness == "" {
			t.Errorf("line %d carries no freshness of its own: %s", n, line)
		}
		if n > 0 && line == lines[n-1] {
			t.Errorf("line %d repeats its predecessor — the stream heartbeats: %s", n, line)
		}
		events = append(events, event)
	}
	if len(events) < 2 || events[0].Freshness != networkstate.FreshnessNotObserved {
		t.Fatalf("the stream does not open with what the run had already done: %+v", events)
	}
	sealed := events[len(events)-1]
	if sealed.Receipt == nil || sealed.Receipt.Completeness != "partial" {
		t.Errorf("the stream does not close on the sealed record: %+v", sealed)
	}
	for _, event := range events[:len(events)-1] {
		if event.Receipt != nil {
			t.Errorf("a receipt was emitted before the run sealed one: %+v", event)
		}
	}
	for _, prose := range []string{"Network run", "● Live", "allowed example.com", "Full details:", "⚠"} {
		if strings.Contains(out.String(), prose) {
			t.Errorf("the NDJSON stream carries the human view's %q:\n%s", prose, out.String())
		}
	}

	// One anomalous read ends the stream instead of writing an unbounded event.
	oversized := networkstate.Inspection{Freshness: networkstate.FreshnessFresh,
		Observed: networkview.Snapshot{Denials: []networkview.Denial{{ID: "d1", Name: strings.Repeat("a", netEventMaxBytes)}}}}
	code, err = runNetWatch(netWatchDeps{
		ctx: context.Background(), tick: make(chan time.Time), now: time.Now, out: &bytes.Buffer{}, json: true,
		id: "run1", palette: ui.Palette{},
		read: func(time.Time) (networkstate.Inspection, error) { return oversized, nil },
	})
	if code != 1 || err == nil {
		t.Errorf("an oversized event = (%d, %v), want the watch to stop", code, err)
	}
}

func TestWatchExitsImmediatelyOnAnAlreadySealedRun(t *testing.T) {
	var out bytes.Buffer
	code, err := runNetWatch(netWatchDeps{
		ctx: context.Background(), tick: make(chan time.Time), now: time.Now, out: &out, id: "run1", palette: ui.Palette{},
		read: func(time.Time) (networkstate.Inspection, error) {
			return networkstate.Inspection{Receipt: &networkview.Receipt{ID: "run1", Finality: "final", Completeness: "complete"}}, nil
		},
	})
	if code != 0 || err != nil {
		t.Fatalf("runNetWatch = (%d, %v)", code, err)
	}
	if strings.Count(out.String(), "Network run run1") != 1 || strings.Contains(out.String(), "● Live") {
		t.Errorf("a sealed run printed more than its one projection:\n%s", out.String())
	}
}

func TestWatchReportsAReadFailureInsteadOfLoopingOnIt(t *testing.T) {
	for name, test := range map[string]struct {
		read error
		code int
		want string
	}{
		"a run nobody recorded": {networkstate.ErrEvidenceUnavailable, 2, "coop net runs"},
		"an unreadable record":  {fs.ErrPermission, 1, `network run "gone": permission denied`},
	} {
		t.Run(name, func(t *testing.T) {
			code, err := runNetWatch(netWatchDeps{
				ctx: context.Background(), tick: make(chan time.Time), now: time.Now, out: &bytes.Buffer{}, id: "gone",
				palette: ui.Palette{},
				read: func(time.Time) (networkstate.Inspection, error) {
					return networkstate.Inspection{}, test.read
				},
			})
			if code != test.code || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("runNetWatch = (%d, %v), want exit %d and %q", code, err, test.code, test.want)
			}
		})
	}
}

func TestWatchStopsWhenTheReaderCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	code, err := runNetWatch(netWatchDeps{
		ctx: ctx, tick: make(chan time.Time), now: time.Now, out: &bytes.Buffer{}, id: "run1", palette: ui.Palette{},
		read: func(time.Time) (networkstate.Inspection, error) { return networkstate.Inspection{}, nil },
	})
	if code != 0 || err != nil {
		t.Fatalf("cancelled watch = (%d, %v)", code, err)
	}
}

// The watch stamps use the reader's zone, as coop net runs and blocked do.
func TestWatchStampsUseLocalTime(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("away", -6*3600)
	t.Cleanup(func() { time.Local = saved })
	var b bytes.Buffer
	netWatchAppend(&b, ui.Palette{}, time.Date(2026, 11, 21, 15, 3, 27, 0, time.UTC), []string{"Allowed example.com:443 · TLS"})
	if got, want := b.String(), "09:03:27  Allowed example.com:443 · TLS\n"; got != want {
		t.Errorf("watch line = %q, want %q", got, want)
	}
}

func TestWatchDeltaCoalescesRepeatsAndBoundsItself(t *testing.T) {
	repeat := func(n int) networkstate.Inspection {
		var denials []networkview.Denial
		for i := range n {
			denials = append(denials, networkview.Denial{ID: string(rune('a' + i)), Kind: "dns_denied", Name: "example.org", Reason: "unapproved_name"})
		}
		return networkstate.Inspection{Observed: networkview.Snapshot{Denials: denials}}
	}
	lines := netWatchDelta(networkstate.Inspection{}, repeat(4), "e644f07a")
	if len(lines) != 1 || lines[0] != "Blocked example.org · DNS · 4 attempts" {
		t.Errorf("four retries of one name = %q, want one counted line", lines)
	}
	var many []networkview.Denial
	for i := range netWatchDeltaLines + 3 {
		many = append(many, networkview.Denial{ID: string(rune('a' + i)), Kind: "dns_denied", Name: "h" + string(rune('a'+i)) + ".example", Reason: "unapproved_name"})
	}
	lines = netWatchDelta(networkstate.Inspection{}, networkstate.Inspection{Observed: networkview.Snapshot{Denials: many}}, "e644f07a")
	if len(lines) != netWatchDeltaLines+1 || !strings.Contains(lines[len(lines)-1], "coop net inspect") {
		t.Errorf("a refusal storm was not bounded: %q", lines)
	}
	// Already-reported evidence never repeats: replay is idempotent.
	if lines := netWatchDelta(repeat(4), repeat(4), "e644f07a"); lines != nil {
		t.Errorf("unchanged evidence produced %q", lines)
	}
	// New connections are named by destination, coalesced, and only when the
	// workload proved them.
	opened := networkstate.Inspection{Observed: networkview.Snapshot{Connections: []networkview.Connection{
		netTestConnection("c1", "example.com", "104.20.23.154:443", 1, 1), netTestConnection("c2", "example.com", "104.20.23.154:443", 1, 1),
		{ID: "u1", NameSource: "unattributed", Transport: "tcp", Peer: "198.51.100.9:443"}}}}
	if lines := netWatchDelta(networkstate.Inspection{}, opened, "e644f07a"); len(lines) != 1 || lines[0] != "Allowed example.com:443 · TLS · 2 connections" {
		t.Errorf("new connections = %q", lines)
	}
	// One host can be both a granted destination and a broker origin.
	broker := netTestConnection("c3", "example.com", "104.20.23.154:443", 1, 1)
	broker.NameSource, broker.RuleID = "broker", ""
	opened.Observed.Connections = append(opened.Observed.Connections, broker)
	lines = netWatchDelta(networkstate.Inspection{}, opened, "e644f07a")
	if len(lines) != 2 || !slices.Contains(lines, "Allowed example.com:443 · TLS · broker") {
		t.Errorf("broker destination missing or merged: %q", lines)
	}
}

// Acceptance: the run listing says what happened in words — a measured zero is
// "no external connections", blocked attempts appear only when nonzero, and
// nothing unmeasured reads as zero.
func TestRunOutcomeSaysWhatHappenedInWords(t *testing.T) {
	if got := netRunOutcome(networkstate.Inspection{}); got != netActivityUnknown {
		t.Errorf("unobserved run = %q", got)
	}
	observed := func(connections uint64, blocked int) networkstate.Inspection {
		var denials []networkview.Denial
		for i := range blocked {
			denials = append(denials, networkview.Denial{ID: string(rune('a' + i))})
		}
		return networkstate.Inspection{Observed: networkview.Snapshot{Sequence: 1,
			Counters: &networkview.Counters{Connections: networkview.Value(connections)}, Denials: denials}}
	}
	for want, inspection := range map[string]networkstate.Inspection{
		"13 connections · 8 blocked": observed(13, 8), "1 connection": observed(1, 0), "no external connections": observed(0, 0),
	} {
		if got := netRunOutcome(inspection); got != want {
			t.Errorf("outcome = %q, want %q", got, want)
		}
	}
	truncated := observed(3, 2)
	truncated.Observed.Counters = nil
	truncated.Observed.Loss.DetailTruncated = true
	if got := netRunOutcome(truncated); got != "connection count unknown · at least 2 blocked attempts" {
		t.Errorf("truncated outcome = %q, want an unmeasured count and a lower bound", got)
	}
	raw := observed(0, 0)
	raw.Observed.Counters.DeniedPackets = networkview.Value(5)
	if got := netRunOutcome(raw); got != "no external connections · 5 packets blocked" {
		t.Errorf("raw-only outcome = %q", got)
	}
	// Raw traffic an address rule let through is counted per rule, never as a connection.
	raw.Observed.AddressGrants = []networkview.AddressGrantObservation{{RuleID: "r", Packets: 5, Bytes: 340}}
	if got := netRunOutcome(raw); got != "raw traffic only · 5 packets blocked" {
		t.Errorf("an outcome with allowed raw traffic = %q", got)
	}
}

func TestRuleTextReadsLikeADestination(t *testing.T) {
	for want, rule := range map[string]egress.Rule{
		"(no remote address)":             {},
		"docs.example.com:443,8443 · TLS": {To: egress.Destination{Domain: "docs.example.com"}, Protocol: "tls", Ports: []int{443, 8443}},
		"10.42.9.0/24:123 · UDP":          {To: egress.Destination{CIDR: "10.42.9.0/24"}, Protocol: "udp", Ports: []int{123}},
		"10.42.8.12 · ICMP echo-request":  {To: egress.Destination{IP: "10.42.8.12"}, Protocol: "icmp", Types: []string{"echo-request"}},
		"service db:5432 · TCP":           {To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
		// A compiled rule stores one address as a /32 and echo-request as its number; both read
		// the way the rule was written.
		"1.1.1.1 · ICMP echo-request":                  {To: egress.Destination{CIDR: "1.1.1.1/32"}, Protocol: "icmp", Types: []string{"8"}},
		"1.1.1.1:80 · TCP":                             {To: egress.Destination{CIDR: "1.1.1.1/32"}, Protocol: "tcp", Ports: []int{80}},
		"2001:db8::7 · ICMPv6 echo-request,echo-reply": {To: egress.Destination{CIDR: "2001:db8::7/128"}, Protocol: "icmpv6", Types: []string{"128", "129"}},
		"10.0.0.0/8 · ICMP 13":                         {To: egress.Destination{CIDR: "10.0.0.0/8"}, Protocol: "icmp", Types: []string{"13"}},
	} {
		if got := networkreport.RuleText(rule); got != want {
			t.Errorf("RuleText = %q, want %q", got, want)
		}
	}
}

// A refusal of a recorded run's address names what missed — the address, or its port — and not
// the connection type when the run approved that type, in the sentence and in --json alike.
func TestNetCheckRunNamesTheAddressOrPortThatMissed(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	mode := egress.Filtered
	policy, err := store.Admit(project, networkstate.Admission{InvocationMode: &mode, Operator: []egress.Input{{
		Rules:  []egress.Rule{{To: egress.Destination{IP: "1.1.1.1"}, Protocol: "tcp", Ports: []int{80}}},
		Origin: egress.Origin{Kind: "operator", Name: "--allow"}}}})
	if err != nil {
		t.Fatal(err)
	}
	smoke, err := store.BeginQualification(netTestCandidate, []networkstate.QualifiedClient{{Provider: "claude", Client: egress.ClientCLI, Version: "2.1.260"}})
	if err != nil {
		t.Fatal(err)
	}
	host, err := box.ThisHost()
	if err != nil {
		t.Fatal(err)
	}
	record, err := smoke.CreateExecution(context.Background(), networkstate.ExecutionSpec{Host: host, Project: project, PolicyFingerprint: policy.Fingerprint,
		Runtime: "docker", DaemonID: netTestCandidate.Runtime.DaemonID, Endpoint: netTestCandidate.Runtime.Endpoint,
		GatewayImage: netTestCandidate.GatewayImage, ClientImage: netTestCandidate.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: project}}
	short := networkreport.ShortID(record.ID)
	for _, tc := range []struct {
		address, port, verdict, reason string
	}{
		{"1.1.1.2", "80", "✗ 1.1.1.2:80 over TCP would be blocked as an unapproved address in run " + short + ".\n", "address_not_allowed"},
		{"1.1.1.1", "81", "✗ 1.1.1.1:81 over TCP would be blocked as an unapproved port in run " + short + ".\n", "port_not_allowed"},
	} {
		args := []string{tc.address, "--run", short, "--protocol", "tcp", "--port", tc.port}
		var code int
		out := captureStdout(t, func() {
			var err error
			if code, err = a.netDiagnostic("check", args); err != nil {
				t.Fatalf("coop net check %v: %v", args, err)
			}
		})
		if code != netCheckExit(false) || out != tc.verdict {
			t.Errorf("coop net check %v = %d:\n%s\nwant:\n%s", args, code, out, tc.verdict)
		}
		var answer networkstate.PolicyExplanation
		if err := json.Unmarshal([]byte(captureStdout(t, func() {
			if code, err := a.netDiagnostic("check", append(args, "--json")); err != nil || code != netCheckExit(false) {
				t.Fatalf("coop net check %v --json = (%d, %v)", args, code, err)
			}
		})), &answer); err != nil {
			t.Fatal(err)
		}
		if answer.Reason != tc.reason || answer.Message != networkstate.DiagnosticReason(tc.reason) {
			t.Errorf("coop net check %v --json reason = %q (%q), want %s", args, answer.Reason, answer.Message, tc.reason)
		}
	}
}

func TestNetWhenReadsLikeAClock(t *testing.T) {
	now := time.Date(2026, 9, 10, 18, 5, 0, 0, time.UTC)
	for want, at := range map[string]time.Time{
		"today 16:03":      time.Date(2026, 9, 10, 16, 3, 0, 0, time.UTC),
		"yesterday 23:59":  time.Date(2026, 9, 9, 23, 59, 0, 0, time.UTC),
		"2026-09-08 14:49": time.Date(2026, 9, 8, 14, 49, 0, 0, time.UTC),
	} {
		if got := networkreport.When(now, at); got != want {
			t.Errorf("netWhen = %q, want %q", got, want)
		}
	}
}

// An approval binds only a Git repository or the folder an override names, while the views read the
// folder `coop run` uses (TestNetViewsFindTheProjectCoopRunUsesOutsideGit).
func TestNetApprovalProjectRefusesToGuessOutsideAProject(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if _, err := netApprovalProject(""); err == nil || !strings.Contains(err.Error(), "coop net runs --all-projects") {
		t.Fatalf("netApprovalProject outside a project = %v, want a pointer at the explicit scope", err)
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := netApprovalProject(dir); err != nil || got != want {
		t.Errorf("netApprovalProject(%q) = (%q, %v), want %s", dir, got, err, want)
	}
	if got, err := netProject(""); err != nil || got != want {
		t.Errorf("netProject outside Git = (%q, %v), want the folder %s", got, err, want)
	}
}

// An approval binds the project a launch uses, so an override that is a link names the folder it
// points to, as it does for every other command.
func TestNetProjectFollowsALinkedOverride(t *testing.T) {
	dir := t.TempDir()
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if got, err := netProject(link); err != nil || got != want {
		t.Fatalf("netProject(%q) = (%q, %v), want %s", link, got, err, want)
	}
}

// A box can point core.worktree in the repository's config anywhere; the project a network verb
// approves, forgets or lists is still the folder that holds .git.
func TestNetProjectIgnoresAPlantedWorktree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	git("config", "core.worktree", t.TempDir())
	t.Chdir(repo)
	want, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := netProject(""); err != nil || got != want {
		t.Fatalf("netProject in a repository with a planted worktree = (%q, %v), want %s", got, err, want)
	}
}

func TestNetRunErrPointsAtTheListing(t *testing.T) {
	err := netRunErr("abc", networkstate.ErrEvidenceUnavailable)
	if !strings.Contains(err.Error(), "coop net runs --all-projects") || !strings.Contains(err.Error(), `"abc"`) {
		t.Errorf("netRunErr = %v", err)
	}
	if err := netRunErr("abc", errors.New("boom")); !strings.Contains(err.Error(), "boom") {
		t.Errorf("netRunErr dropped the cause: %v", err)
	}
}

func TestNetEventBoundRefusesAnOversizedView(t *testing.T) {
	if err := netEventBound(netEventMaxBytes+1, false); err == nil {
		t.Error("an oversized view was accepted")
	}
	if err := netEventBound(10, false); err != nil {
		t.Errorf("netEventBound(10, false) = %v", err)
	}
	// A JSON reader (--json, coop net export) is never told to use --json.
	err := netWriteJSON(io.Discard, strings.Repeat("x", netEventMaxBytes))
	if err == nil || strings.Contains(err.Error(), "--json") {
		t.Errorf("oversized JSON view = %v, want the size without --json advice", err)
	}
}

// Without an ID, recover reports the runs it cleaned or could not clean. A run whose own coop still
// owns it — any project's, on this computer or another — is that process's job, not news: listing it
// as "left alone" read like a failure nobody could act on. Named, the same run still says why.
func TestNetRecoverReportsOnlyWhatItCleanedOrCouldNot(t *testing.T) {
	store := netHostFixture(t)
	settled := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, netFixtureProject(t)))
	live := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, netFixtureProject(t)))
	elsewhere := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, netFixtureProject(t)))
	liveResult := box.NetworkRecovery{RunID: live.ID, Live: true, Skipped: "its supervisor (pid 42) is still running or its identity is uncertain"}
	elsewhereResult := box.NetworkRecovery{RunID: elsewhere.ID, Live: true, Elsewhere: true,
		Skipped: "it was started on another computer or container, and only the co:op there can tell whether it is still running"}
	a := &app{cfg: &config.Config{RuntimeName: "definitely-not-a-runtime"}}
	recover := func(args ...string) (int, string, string) {
		t.Helper()
		var code int
		var err error
		var stdout string
		stderr := captureStderr(t, func() { stdout = captureStdout(t, func() { code, err = a.cmdNetRecover(args) }) })
		if err != nil {
			t.Fatalf("coop net recover %v = (%d, %v)", args, code, err)
		}
		return code, stdout, stderr
	}

	stubRecoverNetworkRuns(t, []box.NetworkRecovery{liveResult, {RunID: settled.ID, Sealed: true}, elsewhereResult}, nil)
	code, stdout, _ := recover()
	if want := "Network run " + networkreport.ShortID(settled.ID) + " is already cleaned up.\n  Wrote its final record.\n"; code != 0 || stdout != want {
		t.Errorf("recover = %d:\n%s\nwant only the run it settled:\n%s", code, stdout, want)
	}

	stubRecoverNetworkRuns(t, []box.NetworkRecovery{liveResult, elsewhereResult}, nil)
	if code, stdout, stderr := recover(); code != 0 || stdout != "" || stderr != "No interrupted network runs need cleanup.\n" {
		t.Errorf("a pass that only met live runs = %d, %q, %q", code, stdout, stderr)
	}

	stubRecoverNetworkRuns(t, []box.NetworkRecovery{liveResult}, nil)
	if code, stdout, _ := recover(networkreport.ShortID(live.ID)); code != 0 || !strings.Contains(stdout, "was left alone") {
		t.Errorf("a named live run did not say why it was left alone = %d:\n%s", code, stdout)
	}
}

// A recovery pass that met run records it could not read reports the runs it settled, then says
// how many it could not check, and exits 1: it cannot claim nothing is left.
func TestNetRecoverReportsRunRecordsItCouldNotRead(t *testing.T) {
	store := netHostFixture(t)
	record := netCleanUpWithoutSeal(t, store, netRecordRun(t, store, netFixtureProject(t)))
	broken := []string{filepath.Join(store.Path(), "execution-"+strings.Repeat("f", 32)+".json"), filepath.Join(store.Path(), "execution-copy.json")}
	stubRecoverNetworkRuns(t, []box.NetworkRecovery{{RunID: record.ID, Sealed: true}}, &box.UnreadableNetworkRuns{Records: broken})
	a := &app{cfg: &config.Config{RuntimeName: "definitely-not-a-runtime"}}
	var code int
	var err error
	var stdout string
	stderr := captureStderr(t, func() { stdout = captureStdout(t, func() { code, err = a.cmdNetRecover(nil) }) })
	if code != 1 || err != nil {
		t.Fatalf("recover = (%d, %v); want 1 when records could not be read", code, err)
	}
	if !strings.Contains(stdout, networkreport.ShortID(record.ID)) {
		t.Fatalf("the settled run is missing from the report:\n%s", stdout)
	}
	if !strings.Contains(stderr, "co:op could not read 2 network run records") || !strings.Contains(stderr, "execution-copy.json") ||
		!strings.Contains(stderr, "execution-"+strings.Repeat("f", 32)+".json") {
		t.Fatalf("the unreadable records were not named:\n%s", stderr)
	}
}

// An option after bare `coop net` is refused as an option, not as a command named "--bogus".
func TestNetRefusesAnUnknownOptionAsAnOption(t *testing.T) {
	code, err := (&app{cfg: freshConfig(t)}).cmdNet([]string{"--bogus"})
	if got := usageBlock(t, err); code != 2 || !strings.Contains(got, `Unknown option "--bogus" for "coop net"`) {
		t.Fatalf("coop net --bogus = %d:\n%s", code, got)
	}
	code, err = (&app{cfg: freshConfig(t)}).cmdNet([]string{"bogus"})
	if got := usageBlock(t, err); code != 2 || !strings.Contains(got, `Unknown command "coop net bogus"`) {
		t.Fatalf("coop net bogus = %d:\n%s", code, got)
	}
}

// coop net and an unchanged coop approve list everything the approval allows beyond the provider:
// network rules, API secret requests and SSH hosts, each under its own heading.
func TestApprovedAccessListsRulesSecretsAndSSH(t *testing.T) {
	access := box.NetworkAccess{
		Mode: egress.Filtered,
		Approval: &networkstate.Approval{
			Envelope: []egress.Rule{{To: egress.Destination{Domain: "registry.terraform.io"}, Protocol: "tls", Ports: []int{443}}},
			SSH: []networkstate.SSHGrant{
				{Host: "deploy.example.com", Port: 2222, User: "deploy", UseKey: "SHA256:key", HostKeys: []string{"a", "b"}},
				{Host: "github.com", Port: 22, UseKey: "SHA256:key", HostKeys: []string{"a"}},
			},
		},
		// OLD_KEY is approved and no longer in the project file: a box does not get it.
		Secrets:         map[string][]string{"GH_TOKEN": {"GET https://api.github.com/repos/acme/app/**"}},
		ApprovedSecrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/repos/acme/app/**"}, "OLD_KEY": {"GET https://old.example.com/**"}},
	}
	var b strings.Builder
	writeApprovedAccess(&b, ui.Palette{}, access)
	want := `
APPROVED NETWORK RULES
  registry.terraform.io:443 · TLS

APPROVED SECRETS
  GH_TOKEN
    GET https://api.github.com/repos/acme/app/**

APPROVED SSH
  deploy.example.com:2222 as deploy
    key SHA256:key · 2 host keys pinned
  github.com:22 as any user
    key SHA256:key · 1 host key pinned
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	writeApprovedAccess(&b, ui.Palette{}, box.NetworkAccess{Mode: egress.Filtered})
	if b.String() != "" {
		t.Fatalf("no approval printed %q", b.String())
	}
}
