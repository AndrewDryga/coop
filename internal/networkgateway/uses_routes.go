package networkgateway

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
)

// MaxUsesRoutes bounds each uses: list in a launch: one route per dependency, or per consumer.
const MaxUsesRoutes = 16

// UsesRoute is one uses: link between two projects' boxes over a private Docker network Coop made
// for that pair. In UsesProducers, Network is the producer box's ONE fixed address (a /32) and Ports
// are the container ports the consumer's approval maps; in UsesConsumers, Network is the pair
// network's subnet and Ports are the serve ports that consumer's approval maps.
type UsesRoute struct {
	Network netip.Prefix `json:"network"`
	Ports   []int        `json:"ports"`
}

// validUsesRoutes is the check both lists pass before a controller renders them. Each destination
// or source lies inside one of the runtime's own subnets, which the run protects, so neither list
// can grant a public address, the host or a metadata service. A producer port is never 53, which
// the capture chain sends to the guard whatever the address; a consumer port is one this run serves.
func validUsesRoutes(protected []netip.Prefix, serve []int, producers, consumers []UsesRoute) bool {
	valid := func(routes []UsesRoute, producer bool) bool {
		if len(routes) > MaxUsesRoutes {
			return false
		}
		for i, route := range routes {
			network := route.Network
			if !network.IsValid() || !network.Addr().Is4() || network != network.Masked() ||
				producer && network.Bits() != 32 || !producer && (network.Bits() < 8 || network.Bits() > 30) ||
				slices.ContainsFunc(routes[:i], func(other UsesRoute) bool { return other.Network == network }) ||
				!slices.ContainsFunc(protected, func(subnet netip.Prefix) bool {
					return subnet.Addr().Is4() && subnet.Bits() <= 30 && subnet.Bits() <= network.Bits() && subnet.Contains(network.Addr())
				}) {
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
