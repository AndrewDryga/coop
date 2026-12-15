package networkgateway

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
)

func TestAppleMeterRequiresFreshCompleteObservation(t *testing.T) {
	s := networkview.Snapshot{RunID: "run", Epoch: "epoch", Mode: egress.Filtered}
	m, err := NewAppleMeter(s, egress.Snapshot{Mode: egress.Filtered})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.events.emit(GuardEvent{Kind: "tls_denied", Name: "private.example", Port: 443, Reason: "unapproved_name"})
	one := m.Sample(s, false)
	two := m.Sample(one, true)
	if one.Sequence != 1 || two.Sequence != 2 || !two.Terminal || *two.Counters.DeniedTLS != 1 || len(two.Denials) != 1 || two.Denials[0].Candidate != nil {
		t.Fatal("incorrect denial, heartbeat or proposal")
	}
	redacted, _ := json.Marshal(two.Project(false))
	if strings.Contains(string(redacted), "private.example") {
		t.Fatal("destination escaped owner-local view")
	}
	if err = m.ApplyAppleGuest(&two, []byte("{}")); err == nil {
		t.Fatal("missing nftables counters accepted")
	}
	var counters []any
	for _, name := range []string{"denied_agent", "protected_agent", "denied_ingress", "denied_service"} {
		counters = append(counters, map[string]any{"counter": map[string]any{"family": "inet", "table": "coop_net", "name": name, "bytes": 20, "packets": 1}})
	}
	sample := func(end bool) []byte {
		header := []byte("local_address inode\n")
		data, err := json.Marshal(map[string]any{"End": end, "Counters": map[string]any{"nftables": counters}, "TCP": header, "TCP6": header})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err = m.ApplyAppleGuest(&two, sample(false)); err != nil || two.Coverage.KernelPackets.Status != "lower-bound" {
		t.Fatalf("missed exit: %v", err)
	}
	if err = m.ApplyAppleGuest(&two, sample(true)); err != nil || *two.Counters.DeniedPackets != 2 || two.Coverage.KernelPackets.Status != "exact" {
		t.Fatalf("final sample: %v", err)
	}
	counters = append(counters, counters[0])
	if err = m.ApplyAppleGuest(&two, sample(true)); err == nil {
		t.Fatal("duplicate counters accepted")
	}
}

func TestAppleDirectBoundaries(t *testing.T) {
	host := netip.MustParsePrefix("93.184.216.34/32")
	script := AppleRedirect([]int{443, 853}, []netip.Prefix{host})
	redirect := strings.Index(script, "tcp dport { 443, 853 } dnat")
	for _, prefix := range []string{host.String(), "100.100.100.200/32", "168.63.129.16/32"} {
		if i := strings.Index(script, "ip daddr "+prefix+" return"); i < 0 || i >= redirect {
			t.Fatalf("missing early exception for %s", prefix)
		}
	}
	if AppleRedirect(nil, nil) != "" {
		t.Fatal("capturing traffic without a TLS grant")
	}
	m, err := NewAppleMeter(networkview.Snapshot{}, egress.Snapshot{Mode: egress.Filtered}, host)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ip := netip.MustParseAddr("192.168.72.9")
	m.BindAppleService("database", ip)
	resolver := m.collector.resolver
	if got, ok := resolver.serviceAnswer("DATABASE."); !ok || got != ip || egress.PublicAnswer(host.Addr(), resolver.protected) {
		t.Fatal("the agent resolver lost its service or host protections")
	}
}

func TestAppleBrokerDialStaysOnSelectedOrigin(t *testing.T) {
	var meter *AppleMeter
	dial := meter.brokerDial("provider.invalid")
	for _, addr := range []string{"other.invalid:443", "provider.invalid:9443", "[::1]:443", "provider.invalid.:443"} {
		if _, err := dial(context.Background(), "tcp", addr); err != Failure("credential_broker_request_refused") {
			t.Errorf("dial %s: %v", addr, err)
		}
	}
}
