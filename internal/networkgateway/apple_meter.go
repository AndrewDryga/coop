package networkgateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
)

// AppleMeter observes actual upstream streams in the host proxy. It never
// infers guest packet totals from a CONNECT request or a rejected SNI.
type AppleMeter struct {
	mu                            sync.Mutex
	collector                     Collector
	events                        *GuardEvents
	live                          map[string]*networkview.Connection
	total, failed, sent, received networkview.Count
	lost                          bool
	started                       time.Time
}

func NewAppleMeter(s networkview.Snapshot, p egress.Snapshot, protected ...netip.Prefix) (*AppleMeter, error) {
	m := &AppleMeter{live: map[string]*networkview.Connection{}, events: NewGuardEvents(nil), started: time.Now()}
	c := &m.collector
	c.identity = Identity{RunID: s.RunID, Epoch: s.Epoch, PolicyFingerprint: s.PolicyFingerprint}
	var peers []netip.AddrPort
	for _, ip := range maintenanceResolvers() {
		peers = append(peers, netip.AddrPortFrom(ip, 443))
	}
	doh, err := NewDoH(peers, MaintenanceResolverName, nil, nil)
	if err != nil {
		return nil, err
	}
	c.doh = doh
	// No leases cross processes here. The host measures each uncached
	// lookup with its own monotonic clock and dials a validated address.
	c.resolver = &Resolver{policy: p, services: map[string]netip.Addr{}, protected: slices.Clone(protected), exchange: doh.Exchange, cache: map[string]cacheEntry{}, active: map[string]chan struct{}{}, slots: make(chan struct{}, MaxDNSInFlight), now: func() BootInstant { return BootInstant(time.Since(m.started) + 1) }}
	_, _ = rand.Read(c.key[:])
	return m, nil
}

// Services start before the agent. Their proxy can already be serving
// requests while admission pins each service address for guest DNS.
func (m *AppleMeter) BindAppleService(name string, ip netip.Addr) {
	r := m.collector.resolver
	r.mu.Lock()
	defer r.mu.Unlock()
	r.services[strings.ToLower(name)] = ip
}
func (m *AppleMeter) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.collector.doh.Shutdown(ctx)
}

func (m *AppleMeter) dial(ctx context.Context, network, address string) (net.Conn, error) {
	return m.dialService(ctx, "", network, address)
}

// Bind each dialer to the selected upstream. A broker connection is
// evidence of the host route, never evidence of a grant to the agent.
func (m *AppleMeter) brokerDial(host string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != net.JoinHostPort(host, "443") {
			return nil, Failure("credential_broker_request_refused")
		}
		return m.measured(ctx, "", network, address, "broker")
	}
}

func (m *AppleMeter) dialService(ctx context.Context, service, network, address string) (net.Conn, error) {
	return m.measured(ctx, service, network, address, "connect")
}
func (m *AppleMeter) measured(ctx context.Context, service, network, address, source string) (net.Conn, error) {
	if m == nil {
		return dialApplePublic(ctx, network, address)
	}
	host, text, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(text)
	start := time.Now().UTC()
	conn, err := dialAppleResolved(ctx, network, address, m.collector.resolver)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(&m.total, 1)
	c := &m.collector
	row := &networkview.Connection{Service: service, ID: c.opaque("flow", strconv.FormatUint(uint64(m.total), 10)), DestinationID: c.opaque("destination", host), Name: host, NameSource: source, Transport: "tcp", StartedAt: &start, ObservedAt: time.Now().UTC(), SentBytes: networkview.Value(0), ReceivedBytes: networkview.Value(0)}
	if source == "broker" {
		row.Transport = "tls"
	} else if decision := c.resolver.policy.Domain(host, port); decision.Allowed {
		row.RuleID = decision.RuleID
		row.Transport = "tls"
	}
	if err != nil {
		m.add(&m.failed, 1)
		row.State = "failed"
		row.Reason = "upstream_connection_failed"
		m.keep(row)
		return nil, err
	}
	row.State = "open"
	row.Peer = conn.RemoteAddr().String()
	row.ConnectMillis = networkview.Value(uint64(time.Since(start).Milliseconds()))
	if len(m.live) < MaxGuardFlows {
		m.live[row.ID] = row
	} else {
		c.loseDetail()
	}
	return &appleStream{Conn: conn, m: m, row: row}, nil
}

func (m *AppleMeter) add(n *networkview.Count, v int) {
	if !networkview.Add(n, uint64(v)) {
		m.lost = true
	}
}

func (m *AppleMeter) keep(row *networkview.Connection) {
	c := &m.collector
	if len(c.closed) >= MaxClosedDetails {
		c.closed = c.closed[1:]
		c.loseDetail()
	}
	c.closed = append(c.closed, *row)
}

type appleStream struct {
	net.Conn
	m    *AppleMeter
	row  *networkview.Connection
	once sync.Once
}

func (s *appleStream) Read(p []byte) (int, error) {
	n, e := s.Conn.Read(p)
	s.m.mu.Lock()
	s.m.add(&s.m.received, n)
	s.m.add(s.row.ReceivedBytes, n)
	s.m.mu.Unlock()
	return n, e
}

func (s *appleStream) Write(p []byte) (int, error) {
	n, e := s.Conn.Write(p)
	s.m.mu.Lock()
	s.m.add(&s.m.sent, n)
	s.m.add(s.row.SentBytes, n)
	s.m.mu.Unlock()
	return n, e
}

func (s *appleStream) CloseWrite() error {
	if tcp, ok := s.Conn.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
	return s.Close()
}

func (s *appleStream) Close() error {
	err := s.Conn.Close()
	s.once.Do(func() {
		s.m.mu.Lock()
		defer s.m.mu.Unlock()
		s.row.State = "closed"
		s.row.ObservedAt = time.Now().UTC()
		delete(s.m.live, s.row.ID)
		s.m.keep(s.row)
	})
	return err
}

// Sample returns detached counts, so a running upload cannot race the
// caller's serialization. A CONNECT name is insufficient to propose a rule.
func (m *AppleMeter) Sample(s networkview.Snapshot, terminal bool) networkview.Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &m.collector
	c.identity = Identity{RunID: s.RunID, Epoch: s.Epoch, PolicyFingerprint: s.PolicyFingerprint}
	events, t := m.events.Drain(MaxGuardEvents)
	c.ingest(events, t, nil, EnvoyTotals{})
	s.Sequence++
	s.Terminal = terminal
	s.AsOf = time.Now().UTC()
	s.ElapsedMillis = networkview.Count(time.Since(m.started).Milliseconds())
	s.Scope = "host-proxy-streams"
	s.Availability = "available"
	ready := networkview.Health{Status: "ready"}
	s.Health = networkview.HealthLayers{Enforcer: ready, Gateway: ready, Collector: ready, Resolver: ready}
	exact := networkview.MetricCoverage{Status: "exact"}
	absent := networkview.MetricCoverage{Status: "unavailable", Reason: "outside_host_proxy"}
	proxy := exact
	if m.lost || t.Saturated {
		proxy = networkview.MetricCoverage{Status: "lower-bound", Reason: "counter_saturated"}
	}
	s.Coverage = networkview.Coverage{ProxyBytes: proxy, Connections: proxy, UpstreamFailures: proxy, GuardDenials: proxy, KernelPackets: absent, SocketInventory: absent, MaintenanceQueries: absent, MaintenanceBytes: absent, BoundaryAttribution: absent}
	s.Counters = &networkview.Counters{SentBytes: networkview.Value(uint64(m.sent)), ReceivedBytes: networkview.Value(uint64(m.received)), Connections: networkview.Value(uint64(m.total)), UpstreamFailures: networkview.Value(uint64(m.failed)), DeniedTLS: networkview.Value(t.DeniedTLS), DeniedDNSQueries: networkview.Value(t.DeniedDNS)}
	q, f := c.resolver.MaintenanceCounts()
	s.Counters.MaintenanceQueries = networkview.Value(q)
	s.Counters.MaintenanceFailures = networkview.Value(f)
	sockets := &c.doh.sockets
	s.Counters.MaintenanceSentBytes = networkview.Value(sockets.sent.Load())
	s.Counters.MaintenanceReceivedBytes = networkview.Value(sockets.received.Load())
	s.Coverage.MaintenanceQueries = exact
	s.Coverage.MaintenanceBytes = exact
	if c.resolver.counterSaturated.Load() {
		s.Coverage.MaintenanceQueries = partialCoverage("counter_saturated")
	}
	if sockets.partial.Load() {
		s.Coverage.MaintenanceBytes = partialCoverage("maintenance_observation_gap")
	}
	s.Loss = networkview.Loss{Records: networkview.Count(t.Lost), Unknown: m.lost || t.Saturated || c.detailUnknown, DetailTruncated: c.detailLost > 0, OmittedDetails: networkview.Value(uint64(c.detailLost))}
	s.LiveConnections = networkview.Value(uint64(len(m.live)))
	s.Connections = slices.Clone(c.closed)
	for _, row := range m.live {
		s.Connections = append(s.Connections, *row)
	}
	s.Denials = slices.Clone(c.denials)
	for i := range s.Denials {
		s.Denials[i].Candidate = nil
	}
	s = s.Project(true)
	s.Projection = "owner-local"
	return s
}

// ApplyAppleGuest consumes the same bounded nftables and socket formats
// as the dedicated gateway. A last live sample is never an exit barrier.
func (m *AppleMeter) ApplyAppleGuest(s *networkview.Snapshot, data []byte, services ...ServiceBinding) error {
	var g struct {
		Counters  json.RawMessage
		TCP, TCP6 []byte
		End       bool
	}
	if len(data) > 4<<20 || json.Unmarshal(data, &g) != nil {
		return Failure("kernel_counters_invalid")
	}
	k, err := parseKernelCounters(g.Counters)
	if err != nil {
		return err
	}
	for _, grant := range m.collector.resolver.policy.Grants {
		if name := grant.CounterName(); name != "" {
			if _, ok := k.Grants[name]; !ok {
				return Failure("kernel_counters_invalid")
			}
		}
	}
	s.AddressGrants = m.collector.addressGrants(k.Grants)
	if len(s.AddressGrants) != len(k.Grants) {
		return Failure("kernel_counters_invalid")
	}
	denied := k.DeniedAgent
	full := networkview.Add(&denied, uint64(k.ProtectedAgent))
	s.Counters.DeniedPackets = &denied
	s.Counters.ProtectedPackets = networkview.Value(uint64(k.ProtectedAgent))
	s.Counters.IngressDenials = networkview.Value(uint64(k.DeniedIngress))
	coverage := exactCoverage()
	if !full {
		coverage = networkview.MetricCoverage{Status: "lower-bound", Reason: "counter_saturated"}
	}
	if s.Terminal && !g.End {
		coverage = networkview.MetricCoverage{Status: "lower-bound", Reason: "terminal_observation_unavailable"}
	}
	s.Coverage.KernelPackets = coverage
	rows, err := parseSocketTables([]socketTable{{reader: bytes.NewReader(g.TCP)}, {reader: bytes.NewReader(g.TCP6), ipv6: true}}, boundary{})
	if err == nil {
		s.Coverage.SocketInventory = coverage
		// NAT keeps the original public address in /proc. Account for
		// both ends of exactly the redirect the VM installed. Other
		// sockets remain unattributed unless an explicit IP or service
		// grant covered them.
		policy := m.collector.resolver.policy
		ports := policy.TLSPorts()
		b := boundary{services: services, policy: policy}
		rows = slices.DeleteFunc(rows, func(row SocketRow) bool {
			local, peer := row.Tuple.Local, row.Tuple.Peer
			if len(ports) > 0 && local == netip.MustParseAddrPort("127.0.0.53:41441") && row.UID == 0 {
				return true
			}
			if !peer.Addr().Is4() {
				return false
			}
			return slices.Contains(ports, int(peer.Port())) && egress.PublicAnswer(peer.Addr(), m.collector.resolver.protected) ||
				b.serviceGranted(peer) || policy.Address(peer.Addr(), "tcp", int(peer.Port()), 0, 0, m.collector.resolver.protected).Allowed
		})
		s.UnknownConnections = networkview.Value(uint64(len(rows)))
		if len(rows) == 0 && (!s.Terminal || s.LiveConnections != nil && *s.LiveConnections == 0) {
			s.Coverage.BoundaryAttribution = coverage
		}
	}
	return nil
}

// ServiceProxy gives one service a dedicated endpoint. Its name comes
// from the approved plan, never from a proxy request. This listener has
// no provider accounts, credentials, MCP routes or SSH destinations.
func (m *AppleMeter) ServiceProxy(ctx context.Context, l net.Listener, name string, policy egress.Snapshot) func() {
	p := newNativeOrdinaryProxy(ctx, nil)
	p.policy = &policy
	p.service = name
	p.meter = m
	p.events = m.events
	srv := &http.Server{Handler: p, ReadHeaderTimeout: GuardAdmissionTimeout, MaxHeaderBytes: 32 << 10, IdleTimeout: time.Minute}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(l) }()
	return func() { _ = srv.Close(); _ = l.Close(); p.close(); <-done }
}
