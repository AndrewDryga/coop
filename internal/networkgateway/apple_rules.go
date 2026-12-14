package networkgateway

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
)

// AppleRules is installed in the dedicated VM before vmexec. The Mac proxy
// owns domain traffic, so the guest has no resolver or proxy bypass. Private
// service bindings precede the runtime subnet exclusions.
func AppleRules(policy egress.Snapshot, bindings []ServiceBinding, protected []netip.Prefix) (string, error) {
	if err := policy.RequireSupported(); err != nil {
		return "", err
	}
	grants, err := addressGrants(policy, bindings)
	if err != nil {
		return "", err
	}
	var counters, peer, raw, deny strings.Builder
	for _, g := range grants {
		fmt.Fprintf(&counters, " counter %s { }\n", g.counter)
		target := &raw
		if g.service {
			target = &peer
		}
		switch g.protocol {
		case "tcp", "udp":
			fmt.Fprintf(target, "  ip daddr %s %s dport %s counter name %s accept\n", g.target, g.protocol, portSet(g.ports), g.counter)
		case "icmp":
			fmt.Fprintf(target, "  ip daddr %s icmp type echo-request icmp code 0 counter name %s accept\n", g.target, g.counter)
		default:
			return "", fmt.Errorf("unknown Apple IP protocol %q", g.protocol)
		}
	}
	for _, prefix := range egress.ProtectedRanges(protected) {
		if prefix.Addr().Is4() {
			fmt.Fprintf(&deny, "  ip daddr %s counter name protected_agent reject\n", prefix.Masked())
		}
	}
	var direct string
	if ports := policy.TLSPorts(); len(ports) > 0 {
		direct = AppleRedirect(ports, protected)
	}
	return direct + `table inet coop_net {
 counter denied_agent { }
 counter protected_agent { }
 counter denied_ingress { }
 counter denied_service { }
` + counters.String() + ` chain forward { type filter hook forward priority 0; policy drop; }
 chain input { type filter hook input priority 0; policy drop;
  iifname "lo" accept
  ct state established,related accept
  counter name denied_ingress drop
 }
 chain output { type filter hook output priority 0; policy drop;
  oifname "lo" accept
  ip daddr 127.0.0.53 tcp dport { 53, 41441 } ct status dnat accept; ip daddr 127.0.0.53 udp dport 53 ct status dnat accept
` + peer.String() + deny.String() + raw.String() + `  counter name denied_agent reject
 }
}
`, nil
}

// Redirect only the public TLS ports. Private service connections keep
// their original address and still have to match an explicit grant.
func AppleRedirect(ports []int, protected []netip.Prefix) string {
	if len(ports) == 0 {
		return ""
	}
	var exceptions strings.Builder
	for _, prefix := range egress.ProtectedRanges(protected) {
		if prefix.Addr().Is4() {
			fmt.Fprintf(&exceptions, "  ip daddr %s return\n", prefix.Masked())
		}
	}
	return `table ip coop_tls {
 chain capture { type nat hook output priority -100; policy accept;
  ip daddr 127.0.0.0/8 return
  udp dport 53 dnat to 127.0.0.53:53
  tcp dport 53 dnat to 127.0.0.53:53
` + exceptions.String() + `  tcp dport ` + portSet(ports) + ` dnat to 127.0.0.53:41441
 }
}
`
}
