package networkgateway

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
)

// MaxUsesRoutes bounds each uses: list in a launch: one route per dependency, or per consumer.
const MaxUsesRoutes = 16

// UsesRoute is one uses: link between two projects' boxes over a private Docker network Coop made
// for that pair, a subnet of at least 8 addresses whose lower half is all Docker hands out. In
// UsesProducers, Network is the producer box's ONE fixed address (a /32), the last usable address of
// that subnet, and Ports are the container ports the consumer's approval maps; in UsesConsumers,
// Network is the lower half of the subnet, where every consumer box is, and Ports are the serve
// ports that consumer's approval maps.
type UsesRoute struct {
	Network netip.Prefix `json:"network"`
	Ports   []int        `json:"ports"`
}

// validUsesRoutes is the check both lists pass before a controller renders them. Each route lies in
// one of the runtime's own subnets, which the run protects, at the place a pair network has it: a
// producer at the subnet's last usable address and never at a host address or bridge gateway (each
// protected as a /32), a consumer as the subnet's lower half. So neither list can grant a public
// address, the host, a gateway, a metadata service or a whole Docker network. A producer port is
// never 53, which the capture chain sends to the guard whatever the address; a consumer port is one
// this run serves.
func validUsesRoutes(protected []netip.Prefix, serve []int, producers, consumers []UsesRoute) bool {
	pairSubnet := func(network netip.Prefix, producer bool) bool {
		return slices.ContainsFunc(protected, func(subnet netip.Prefix) bool {
			if !subnet.Addr().Is4() || subnet.Bits() < 8 || subnet.Bits() > 29 || subnet != subnet.Masked() {
				return false
			}
			if producer {
				return network.Addr() == lastUsable(subnet)
			}
			return network == netip.PrefixFrom(subnet.Addr(), subnet.Bits()+1)
		}) && (!producer || !slices.Contains(protected, network))
	}
	valid := func(routes []UsesRoute, producer bool) bool {
		if len(routes) > MaxUsesRoutes {
			return false
		}
		for i, route := range routes {
			network := route.Network
			if !network.IsValid() || !network.Addr().Is4() || network != network.Masked() ||
				producer && network.Bits() != 32 || !producer && (network.Bits() < 9 || network.Bits() > 30) ||
				slices.ContainsFunc(routes[:i], func(other UsesRoute) bool { return other.Network == network }) ||
				!pairSubnet(network, producer) {
				return false
			}
			if len(route.Ports) == 0 || len(route.Ports) > egress.MaxConstraints {
				return false
			}
			for j, port := range route.Ports {
				if port < 1 || port > 65535 || slices.Index(route.Ports, port) != j || producer && port == 53 || !producer && !slices.Contains(serve, port) {
					return false
				}
			}
		}
		return true
	}
	return valid(producers, true) && valid(consumers, false)
}

// lastUsable is an IPv4 subnet's address before its broadcast address.
func lastUsable(subnet netip.Prefix) netip.Addr {
	raw := subnet.Addr().As4()
	last := binary.BigEndian.Uint32(raw[:]) | (uint32(1)<<(32-subnet.Bits()) - 1)
	binary.BigEndian.PutUint32(raw[:], last-1)
	return netip.AddrFrom4(raw)
}

// usesRules renders both lists into the chains' rules that sit BEFORE the protected drop, beside the
// service grants and the serve-port ingress: every address here lives in a protected runtime subnet,
// and these exact pairs are what a person approved. Replies are scoped to conntrack, never a bare
// port, so neither side can open a connection the other did not.
func usesRules(agentUID uint32, producers, consumers []UsesRoute, egressRules, ingressRules *strings.Builder) {
	for _, route := range producers {
		address := route.Network.Addr()
		fmt.Fprintf(egressRules, "  meta skuid %d ip daddr %s tcp dport %s accept\n", agentUID, address, portSet(route.Ports))
		fmt.Fprintf(ingressRules, "  ip saddr %s tcp sport %s ct state established accept\n", address, portSet(route.Ports))
	}
	for _, route := range consumers {
		fmt.Fprintf(ingressRules, "  ip saddr %s tcp dport %s ct state new,established accept\n", route.Network, portSet(route.Ports))
		fmt.Fprintf(egressRules, "  ip daddr %s tcp sport %s ct state established accept\n", route.Network, portSet(route.Ports))
	}
}

// usesCaptured reports an agent socket a uses: route accounts for: one the agent dialed to a
// producer's address and mapped port, or one a consumer's network opened to a mapped serve port.
func usesCaptured(producers, consumers []UsesRoute, local, peer netip.AddrPort) bool {
	return slices.ContainsFunc(producers, func(route UsesRoute) bool {
		return route.Network.Addr() == peer.Addr() && slices.Contains(route.Ports, int(peer.Port()))
	}) || slices.ContainsFunc(consumers, func(route UsesRoute) bool {
		return route.Network.Contains(peer.Addr()) && slices.Contains(route.Ports, int(local.Port()))
	})
}
