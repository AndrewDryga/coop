package networkgateway

import (
	"net/netip"
	"strings"
	"testing"
)

var (
	usesSubnet   = netip.MustParsePrefix("172.30.0.0/24")
	usesProducer = UsesRoute{Network: netip.MustParsePrefix("172.30.0.254/32"), Ports: []int{8000}}
	usesConsumer = UsesRoute{Network: netip.MustParsePrefix("172.30.0.0/25"), Ports: []int{5173}}
)

// A uses: route names one exact pair inside the runtime's own protected subnets, where a pair
// network has it: a producer's one address, the last usable one of a subnet, on the ports an
// approval maps, or the lower half of a consumer's subnet on the ports this run serves. Anything
// wider, elsewhere in a subnet, at a host address or gateway, outside those subnets, or onto the
// guard's port 53 is refused before a rule is rendered.
func TestUsesRoutesStayInsideTheProtectedSubnets(t *testing.T) {
	protected := []netip.Prefix{usesSubnet, netip.MustParsePrefix("172.30.0.1/32"), netip.MustParsePrefix("172.17.0.0/16"),
		netip.MustParsePrefix("172.17.0.1/32"), netip.MustParsePrefix("10.0.0.1/32"), netip.MustParsePrefix("172.31.0.0/16"),
		netip.MustParsePrefix("172.31.255.254/32"), netip.MustParsePrefix("172.29.0.0/30")}
	serve := []int{5173}
	if !validUsesRoutes(protected, serve, []UsesRoute{usesProducer}, []UsesRoute{usesConsumer}) {
		t.Fatal("the routes one approval gives were refused")
	}
	if !validUsesRoutes(nil, nil, nil, nil) {
		t.Fatal("no routes refused")
	}
	for name, routes := range map[string][2][]UsesRoute{
		"a producer subnet, not one address":     {{{Network: usesSubnet, Ports: []int{8000}}}, nil},
		"a public producer":                      {{{Network: netip.MustParsePrefix("1.1.1.1/32"), Ports: []int{443}}}, nil},
		"a host address beside a subnet":         {{{Network: netip.MustParsePrefix("10.0.0.1/32"), Ports: []int{80}}}, nil},
		"a bridge gateway":                       {{{Network: netip.MustParsePrefix("172.17.0.1/32"), Ports: []int{80}}}, nil},
		"a pair network's gateway":               {{{Network: netip.MustParsePrefix("172.30.0.1/32"), Ports: []int{80}}}, nil},
		"a host address at a subnet's last":      {{{Network: netip.MustParsePrefix("172.31.255.254/32"), Ports: []int{80}}}, nil},
		"a consumer box's address":               {{{Network: netip.MustParsePrefix("172.30.0.7/32"), Ports: []int{80}}}, nil},
		"a subnet's broadcast address":           {{{Network: netip.MustParsePrefix("172.30.0.255/32"), Ports: []int{80}}}, nil},
		"the last address of a subnet below 8":   {{{Network: netip.MustParsePrefix("172.29.0.2/32"), Ports: []int{80}}}, nil},
		"the guard's port 53":                    {{{Network: usesProducer.Network, Ports: []int{53}}}, nil},
		"no port":                                {{{Network: usesProducer.Network}}, nil},
		"port 0":                                 {{{Network: usesProducer.Network, Ports: []int{0}}}, nil},
		"a repeated port":                        {{{Network: usesProducer.Network, Ports: []int{80, 80}}}, nil},
		"a repeated producer":                    {{usesProducer, usesProducer}, nil},
		"an IPv6 producer":                       {{{Network: netip.MustParsePrefix("fd00::1/128"), Ports: []int{80}}}, nil},
		"a consumer port this run never serves":  {nil, {{Network: usesConsumer.Network, Ports: []int{22}}}},
		"a consumer as its whole subnet":         {nil, {{Network: usesSubnet, Ports: []int{5173}}}},
		"a consumer as the subnet's upper half":  {nil, {{Network: netip.MustParsePrefix("172.30.0.128/25"), Ports: []int{5173}}}},
		"a consumer wider than its subnet":       {nil, {{Network: netip.MustParsePrefix("172.30.0.0/16"), Ports: []int{5173}}}},
		"a consumer as part of a Docker network": {nil, {{Network: netip.MustParsePrefix("172.17.0.0/24"), Ports: []int{5173}}}},
		"a consumer outside every subnet":        {nil, {{Network: netip.MustParsePrefix("192.168.9.0/25"), Ports: []int{5173}}}},
		"a consumer as one address":              {nil, {{Network: netip.MustParsePrefix("172.30.0.7/32"), Ports: []int{5173}}}},
		"an unmasked consumer":                   {nil, {{Network: netip.MustParsePrefix("172.30.0.1/25"), Ports: []int{5173}}}},
		"a consumer as half of a /30 subnet":     {nil, {{Network: netip.MustParsePrefix("172.29.0.0/31"), Ports: []int{5173}}}},
	} {
		if validUsesRoutes(protected, serve, routes[0], routes[1]) {
			t.Errorf("%s accepted", name)
		}
	}
	// At most MaxUsesRoutes producers, each valid on its own.
	var many []UsesRoute
	protected = nil
	for i := range MaxUsesRoutes + 1 {
		protected = append(protected, netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 30, byte(i), 0}), 24))
		many = append(many, UsesRoute{Network: netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 30, byte(i), 254}), 32), Ports: []int{80}})
	}
	if !validUsesRoutes(protected, serve, many[:MaxUsesRoutes], nil) || validUsesRoutes(protected, serve, many, nil) {
		t.Errorf("the bound of %d producers is not where it should be", MaxUsesRoutes)
	}
	config := testLaunch(t)
	config.Protected = []netip.Prefix{usesSubnet, netip.MustParsePrefix("172.17.0.0/16"), netip.MustParsePrefix("172.17.0.1/32")}
	config.UsesProducers = []UsesRoute{{Network: netip.MustParsePrefix("172.17.0.1/32"), Ports: []int{443}}}
	if config.Validate() == nil {
		t.Error("a launch with a bridge gateway as its uses: producer validated")
	}
}

// The routes render beside the approved services, BEFORE the protected drop in both chains, since
// every address in them is protected. A reply is scoped to conntrack, never a bare port, so the
// producer cannot open a connection into a consumer's network, nor a consumer one the route does
// not name.
func TestUsesRulesPrecedeTheProtectedDrop(t *testing.T) {
	c := transportController(t, transportPolicy(t), nil, []int{5173})
	c.usesProducers, c.usesConsumers = []UsesRoute{usesProducer}, []UsesRoute{usesConsumer}
	rules := c.initialRules(netip.MustParseAddr("1.1.1.1"))
	egressProtected := strings.Index(rules, "meta skuid 1000 ip daddr @protected4 meta l4proto tcp add @refused4")
	ingressProtected := strings.Index(rules, "ip saddr @protected4 counter name denied_ingress drop")
	for _, line := range []string{
		"  meta skuid 1000 ip daddr 172.30.0.254 tcp dport { 8000 } accept",
		"  ip daddr 172.30.0.0/25 tcp sport { 5173 } ct state established accept",
	} {
		if at := strings.Index(rules, line+"\n"); at < 0 || at > egressProtected {
			t.Errorf("output rule missing or after the protected drop: %s\n%s", line, rules)
		}
	}
	for _, line := range []string{
		"  ip saddr 172.30.0.254 tcp sport { 8000 } ct state established accept",
		"  ip saddr 172.30.0.0/25 tcp dport { 5173 } ct state new,established accept",
	} {
		if at := strings.Index(rules, line+"\n"); at < 0 || at > ingressProtected {
			t.Errorf("input rule missing or after the protected drop: %s\n%s", line, rules)
		}
	}
	// Nothing else names either network: no new connection out to the consumer's, and none in from
	// the producer's address.
	if strings.Count(rules, "172.30.0.") != 4 {
		t.Errorf("a uses: network appears in a rule of its own:\n%s", rules)
	}
}

// The guard's socket inventory accounts for exactly the sockets the routes admit: the agent's
// connection to a producer's mapped port, and a consumer's to a mapped serve port. Another port at
// the producer, or a consumer's connection to a port nobody mapped, is still an unexpected
// connection.
func TestUsesRoutesAccountForTheirSocketsOnly(t *testing.T) {
	row := func(inode int, local, peer string) string {
		return strings.Replace(procRow(1000, "01", inode), "020011AC:C001 01010101:01BB", local+" "+peer, 1)
	}
	// 172.30.0.2 is a consumer box, 172.30.0.254 the producer; ports 8000, 8001, 5173 and 51000.
	toProducer := row(1, "02001EAC:C738", "FE001EAC:1F40")
	toOtherPort := row(2, "02001EAC:C739", "FE001EAC:1F41")
	fromConsumer := row(3, "FE001EAC:1435", "02001EAC:C73A")
	toUnmapped := row(4, "FE001EAC:0016", "02001EAC:C73B")
	b := boundary{agentUID: 1000, tlsPorts: []int{443}, usesProducers: []UsesRoute{usesProducer}, usesConsumers: []UsesRoute{usesConsumer}}
	rows, err := parseSocketInventory(strings.NewReader(procHeader+toProducer+toOtherPort+fromConsumer+toUnmapped), b)
	if err != nil || len(rows) != 2 || rows[0].Inode != 2 || rows[1].Inode != 4 {
		t.Fatalf("uses: sockets misclassified: %#v %v", rows, err)
	}
}
