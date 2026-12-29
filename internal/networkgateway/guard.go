package networkgateway

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

const (
	MaxGuardFlows         = 512
	MaxDNSConnections     = 32
	GuardAdmissionTimeout = 10 * time.Second
	GuardTLSAddress       = "127.0.0.1:15443"
	GuardDNSAddress       = "127.0.0.1:15353"
	ServiceProxyPort      = 15444
	ServiceProxyAddress   = "0.0.0.0:15444"
	MaxServiceProxyHeader = 16 << 10
	EnvoyDataSocket       = "/private/data.sock"
)

// destinationReader is the kernel's record of where a redirected connection
// was going. A guard holds its own reader so a test can drive the port
// decisions without a redirecting kernel, swapping it while the guard serves
// without a data race; production guards only ever read the kernel.
type destinationReader func(net.Conn) (netip.AddrPort, error)

// Guard owns only capless data-plane work. Policy and clocks are frozen before
// construction. Envoy process supervision and host resource ownership are above
// this server; no agent-facing handler can create privileges or change routing.
type Guard struct {
	agentUID            uint32
	policy              egress.Snapshot
	clock               *BootClock
	resolver            *Resolver
	controller          ControllerClient
	events              *GuardEvents
	peerCursor          atomic.Uint64
	original            atomic.Pointer[destinationReader]
	serviceProxyClients []ServiceProxyClient
	// services are the launch's address bindings for approved service rules, the same ones the
	// controller renders as grants.
	services []ServiceBinding
	// sshDestinations are the run's approved SSH hosts, each name with its own resolver; the SSH
	// route listens only when there is one. sshSocket is Envoy's guarded_ssh listener.
	sshDestinations []SSHDestination
	sshResolvers    map[string]*Resolver
	sshSocket       string
	// servePorts and ingress are the published serve ports and the address host traffic to them comes
	// from, so the socket inventory accounts for a browser's connection (boundary.captured).
	servePorts []int
	ingress    netip.Addr
	// usesProducers and usesConsumers are the run's uses: routes, which the controller admits.
	usesProducers, usesConsumers []UsesRoute
}

func (g *Guard) setDestinationReader(read destinationReader) { g.original.Store(&read) }

func NewGuard(agentUID uint32, policy egress.Snapshot, clock *BootClock, resolver *Resolver, controller ControllerClient, events *GuardEvents) (*Guard, error) {
	if !validAgentUID(agentUID) {
		return nil, Failure("gateway_configuration_invalid")
	}
	if err := policy.RequireSupported(); err != nil {
		return nil, err
	}
	if resolver == nil || events == nil || events.clock.Domain() != clock.Domain() || !clock.instant().Valid() || clock.Domain() != controller.Identity.Clock ||
		controller.Clock.Domain() != clock.Domain() || resolver.domain != clock.Domain() || controller.Identity.PolicyFingerprint != policy.Fingerprint || resolver.policy.Fingerprint != policy.Fingerprint {
		return nil, Failure("gateway_configuration_invalid")
	}
	g := &Guard{agentUID: agentUID, policy: policy.Clone(), clock: clock, resolver: resolver, controller: controller, events: events}
	g.setDestinationReader(readOriginalDestination)
	return g, nil
}

// boundary is the socket-attribution view of this guard's frozen authority:
// which addresses are permanently denied, and which raw destinations a grant
// lets the agent dial without a proxied leg to correlate.
func (g *Guard) boundary() boundary {
	return boundary{agentUID: g.agentUID, protected: g.resolver.protected, policy: g.policy, tlsPorts: g.policy.TLSPorts(), serviceProxyClients: g.serviceProxyClients,
		services: g.services, serve: g.servePorts, ingress: g.ingress, usesProducers: g.usesProducers, usesConsumers: g.usesConsumers}
}

func (g *Guard) Serve(ctx context.Context, ready func()) error {
	tlsListener, err := net.Listen("tcp4", GuardTLSAddress)
	if err != nil {
		return Failure("gateway_listener_unavailable")
	}
	defer tlsListener.Close()
	dnsListener, err := net.Listen("tcp4", GuardDNSAddress)
	if err != nil {
		return Failure("gateway_listener_unavailable")
	}
	defer dnsListener.Close()
	dnsPacket, err := net.ListenPacket("udp4", GuardDNSAddress)
	if err != nil {
		return Failure("gateway_listener_unavailable")
	}
	defer dnsPacket.Close()
	var serviceProxy net.Listener
	if len(g.serviceProxyClients) != 0 {
		serviceProxy, err = net.Listen("tcp4", ServiceProxyAddress)
		if err != nil {
			return Failure("gateway_listener_unavailable")
		}
		defer serviceProxy.Close()
	}
	var sshListener net.Listener
	if len(g.sshDestinations) != 0 {
		sshListener, err = net.Listen("tcp4", GuardSSHAddress)
		if err != nil {
			return Failure("gateway_listener_unavailable")
		}
		defer sshListener.Close()
	}
	return g.serve(ctx, tlsListener, dnsListener, dnsPacket, serviceProxy, sshListener, EnvoyDataSocket, ready)
}

func (g *Guard) serve(ctx context.Context, tlsListener, dnsListener net.Listener, dnsPacket net.PacketConn, serviceProxy, sshListener net.Listener, dataSocket string, ready func()) error {
	if err := g.controller.Ready(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	closeServiceProxy := func() {
		if serviceProxy != nil {
			_ = serviceProxy.Close()
		}
		if sshListener != nil {
			_ = sshListener.Close()
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = tlsListener.Close(); _ = dnsListener.Close(); _ = dnsPacket.Close(); closeServiceProxy() })
	var workers sync.WaitGroup
	defer func() {
		cancel()
		_ = tlsListener.Close()
		_ = dnsListener.Close()
		_ = dnsPacket.Close()
		closeServiceProxy()
		workers.Wait()
		stop()
	}()
	failed := make(chan error, 6)
	workers.Go(func() { failed <- g.controller.Heartbeat(ctx) })
	workers.Go(func() {
		failed <- g.accept(ctx, tlsListener, MaxGuardFlows, func(ctx context.Context, conn net.Conn) { g.forward(ctx, conn, dataSocket) })
	})
	workers.Go(func() { failed <- g.accept(ctx, dnsListener, MaxDNSConnections, g.dnsTCP) })
	workers.Go(func() { failed <- g.dnsUDP(ctx, dnsPacket) })
	if serviceProxy != nil {
		workers.Go(func() {
			failed <- g.accept(ctx, serviceProxy, MaxGuardFlows, func(ctx context.Context, conn net.Conn) { g.serviceProxy(ctx, conn, dataSocket) })
		})
	}
	if sshListener != nil {
		workers.Go(func() { failed <- g.accept(ctx, sshListener, MaxSSHFlows, g.sshProxy) })
	}
	if ready != nil {
		ready()
	}
	select {
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	case err := <-failed:
		cancel()
		return err
	}
}

func (g *Guard) accept(ctx context.Context, listener net.Listener, limit int, serve func(context.Context, net.Conn)) error {
	ctx, cancel := context.WithCancel(ctx)
	slots := make(chan struct{}, limit)
	var workers sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() { cancel(); _ = listener.Close(); workers.Wait(); stop() }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return Failure("gateway_listener_stopped")
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			g.events.emit(GuardEvent{Kind: "admission_failed", Reason: "gateway_connection_capacity"})
			continue
		}
		workers.Go(func() {
			defer func() { <-slots; _ = conn.Close() }()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			serve(ctx, conn)
		})
	}
}

// destination is where the kernel recorded this connection was going before the
// capture chain redirected it. A connection whose original destination is this
// listener was dialed straight at the guard: nothing redirected it, so no port
// was ever declared, and a client must not get to pick one. Both refusals carry
// the observed port so the refusal reads as an attempt, not as an absence.
func (g *Guard) destination(client net.Conn) (netip.AddrPort, error) {
	local, ok := client.LocalAddr().(*net.TCPAddr)
	original, err := (*g.original.Load())(client)
	if !ok || err != nil || !original.Addr().Is4() {
		return netip.AddrPort{}, Failure("gateway_destination_unknown")
	}
	if original == netip.AddrPortFrom(local.AddrPort().Addr().Unmap(), local.AddrPort().Port()) {
		return original, Failure("tls_direct_dial_refused")
	}
	return original, nil
}

// admissionTimeout is one connection's admission budget: inspection, resolution, the controller
// lease, the private dial and the replay, and nothing after them. A variable only so a test can
// prove a flow outlives it without waiting GuardAdmissionTimeout.
var admissionTimeout = GuardAdmissionTimeout

func (g *Guard) forward(ctx context.Context, client net.Conn, dataSocket string) {
	admission, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()
	destination, err := g.destination(client)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "tls_denied", Port: int(destination.Port()),
			SourcePort: clientPort(client), Reason: safeReason(err)})
		return
	}
	port := int(destination.Port())
	hello, err := Inspect(admission, client, g.policy, port)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "tls_denied", Name: hello.Name, Port: port, Reason: safeReason(err)})
		return
	}
	g.forwardTLS(ctx, admission, client, dataSocket, port, hello, "")
}

type prefixedConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixedConn) Read(data []byte) (int, error) {
	if len(c.prefix) != 0 {
		n := copy(data, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(data)
}

// CloseWrite passes on a finished peer's half-close. Embedding net.Conn hides the inner method, and
// closing the whole client instead cuts its upload and can lose the response it has not read yet.
func (c *prefixedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Conn.Close()
}

func (g *Guard) serviceProxy(ctx context.Context, client net.Conn, dataSocket string) {
	service, ok := g.serviceProxyClient(client.RemoteAddr())
	if !ok {
		g.events.emit(GuardEvent{Kind: "admission_failed", Reason: "service_proxy_client_unrecognized"})
		return
	}
	admission, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()
	deadline, _ := admission.Deadline()
	_ = client.SetReadDeadline(deadline)
	request, reader, ok := readConnect(client)
	if !ok {
		g.events.emit(GuardEvent{Kind: "tls_denied", Service: service, Reason: "tls_proxy_request_invalid"})
		proxyStatus(client, "400 Bad Request")
		return
	}
	host, portText, err := net.SplitHostPort(request.Host)
	port64, portErr := strconv.ParseUint(portText, 10, 16)
	name, nameErr := egress.NormalizeDomain(host, false)
	port := int(port64)
	decision := g.policy.Domain(name, port)
	if err != nil || portErr != nil || nameErr != nil || !decision.Allowed {
		reason, status := "unapproved_name", refusedDestination(name, port)
		if err != nil || portErr != nil || nameErr != nil {
			reason, status = "tls_proxy_request_invalid", "403 Forbidden"
		}
		g.events.emit(GuardEvent{Kind: "tls_denied", Name: name, Service: service, Port: port, Reason: reason})
		proxyStatus(client, status)
		return
	}
	pending, _ := reader.Peek(reader.Buffered())
	pending = append([]byte(nil), pending...)
	_ = client.SetReadDeadline(time.Time{})
	if !proxyStatus(client, "200 Connection Established") {
		return
	}
	stream := &prefixedConn{Conn: client, prefix: pending}
	hello, err := Inspect(admission, stream, g.policy, port)
	if err != nil || hello.Name != name || hello.RuleID != decision.RuleID {
		reason := safeReason(err)
		if err == nil {
			reason = "tls_name_mismatch"
		}
		g.events.emit(GuardEvent{Kind: "tls_denied", Name: hello.Name, Service: service, Port: port, Reason: reason})
		return
	}
	g.forwardTLS(ctx, admission, stream, dataSocket, port, hello, service)
}

func (g *Guard) serviceProxyClient(peer net.Addr) (string, bool) {
	address, ok := peer.(*net.TCPAddr)
	if !ok {
		return "", false
	}
	ip := address.AddrPort().Addr().Unmap()
	for _, client := range g.serviceProxyClients {
		if client.Address == ip {
			return client.Name, true
		}
	}
	return "", false
}

// refusedDestination answers a CONNECT to a destination the policy does not allow. pip, gem, Go and
// Java show a proxy's status line and nothing else of its answer, so the line says who refused what.
func refusedDestination(name string, port int) string {
	return "403 coop: " + net.JoinHostPort(name, strconv.Itoa(port)) + " is not in the approved network rules"
}

func proxyStatus(conn net.Conn, status string) bool {
	if err := conn.SetWriteDeadline(time.Now().Add(GuardAdmissionTimeout)); err != nil {
		return false
	}
	err := writeAll(conn, []byte("HTTP/1.1 "+status+"\r\nContent-Length: 0\r\n\r\n"))
	_ = conn.SetWriteDeadline(time.Time{})
	return err == nil
}

// forwardTLS admits one inspected flow within its admission budget, then pipes it for as long as the
// flow lives. The two contexts stay apart on purpose: the private leg closes when the guard's own
// lifetime ends, never when admission's deadline passes. Wiring that close to the admission deadline
// once cut every guarded TLS flow ten seconds in, mid-response.
func (g *Guard) forwardTLS(flow, admission context.Context, client net.Conn, dataSocket string, port int, hello Hello, service string) {
	resolution, err := g.resolver.Resolve(admission, hello.Name)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: safeReason(err)})
		return
	}
	if len(resolution.Addresses) == 0 {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: "dns_no_address"})
		return
	}
	resolution, peer, until, err := admitLease(admission, g.resolver, &g.peerCursor, resolution, port, g.controller.Admit)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: safeReason(err)})
		return
	}
	flowID := randid.Hex(16)
	header, err := ProxyHeader(netip.AddrPortFrom(peer, uint16(port)), flowID)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Service: service, Reason: safeReason(err)})
		return
	}
	private, err := (&net.Dialer{}).DialContext(admission, "unix", dataSocket)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: "gateway_unavailable"})
		return
	}
	defer private.Close()
	stop := context.AfterFunc(flow, func() { _ = private.Close() })
	defer stop()
	g.events.emit(GuardEvent{Kind: "flow_registered", FlowID: flowID, Name: hello.Name, Service: service, RuleID: hello.RuleID, Peer: peer, Port: port})
	defer g.events.emit(GuardEvent{Kind: "private_flow_closed", FlowID: flowID})
	if err := g.replay(admission, private, header, hello.Bytes, minTime(until, resolution.Expires)); err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", FlowID: flowID, Name: hello.Name, Service: service, Reason: safeReason(err)})
		return
	}
	hello.Bytes = nil
	pipeBoth(client, private)
}

// admitLease installs the kernel lease one flow dials under — a guarded flow's and a credential
// broker's alike. The controller reserves a kernel-commit margin before DNS expiry, so an answer
// inside it is refreshed once rather than becoming a recurring short-TTL outage. And it runs one
// kernel transaction at a time, answering every concurrent one gateway_lease_capacity: that is
// contention, not a verdict, so the flow asks again until its admission budget ends — flows that
// open together, like a client starting its MCP servers beside its model call, must not fail each
// other.
func admitLease(admission context.Context, resolver *Resolver, cursor *atomic.Uint64, resolution Resolution, port int, admit func(context.Context, Lease) (BootInstant, error)) (Resolution, netip.Addr, BootInstant, error) {
	peer := resolution.Addresses[(cursor.Add(1)-1)%uint64(len(resolution.Addresses))]
	refreshed := false
	for {
		until, err := admit(admission, Lease{Name: resolution.Name, Peer: peer, Port: port, Expires: resolution.Expires})
		switch {
		case err == Failure("dns_ttl_expired") && !refreshed:
			refreshed = true
			if resolution, err = resolver.refresh(admission, resolution); err == nil && len(resolution.Addresses) == 0 {
				err = Failure("dns_no_address")
			}
			if err != nil {
				return resolution, peer, 0, err
			}
			peer = resolution.Addresses[(cursor.Add(1)-1)%uint64(len(resolution.Addresses))]
		case err == Failure("gateway_lease_capacity"):
			// Bounded contention retry belongs to this flow, not the heartbeat.
			select {
			case <-admission.Done():
				return resolution, peer, 0, err
			case <-time.After(10 * time.Millisecond):
			}
		default:
			return resolution, peer, until, err
		}
	}
}

func (g *Guard) replay(admission context.Context, private net.Conn, header, hello []byte, until BootInstant) error {
	deadline, _ := admission.Deadline()
	now := g.clock.instant()
	if !now.Before(until) || admission.Err() != nil {
		return Failure("dns_ttl_expired")
	}
	if replayDeadline := time.Now().Add(until.Sub(now)); deadline.IsZero() || replayDeadline.Before(deadline) {
		deadline = replayDeadline
	}
	if err := private.SetWriteDeadline(deadline); err != nil {
		return Failure("gateway_unavailable")
	}
	if err := writeAll(private, header); err != nil {
		return Failure("gateway_unavailable")
	}
	if !g.clock.instant().Before(until) {
		return Failure("dns_ttl_expired")
	}
	if err := writeAll(private, hello); err != nil {
		return Failure("gateway_unavailable")
	}
	if !g.clock.instant().Before(until) || admission.Err() != nil {
		return Failure("dns_ttl_expired")
	}
	if err := private.SetWriteDeadline(time.Time{}); err != nil {
		return Failure("gateway_unavailable")
	}
	return nil
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func pipeBoth(a, b net.Conn) {
	var workers sync.WaitGroup
	copyHalf := func(destination, source net.Conn) {
		_, err := io.Copy(destination, source)
		if err != nil {
			_ = a.Close()
			_ = b.Close()
			return
		}
		if half, ok := destination.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		} else {
			_ = destination.Close()
		}
	}
	workers.Go(func() { copyHalf(a, b) })
	workers.Go(func() { copyHalf(b, a) })
	workers.Wait()
}

// clientPort is the port the client sent FROM, or 0 when the connection cannot
// say. Only the port: the address is this namespace's loopback, and naming it
// again would read like a destination.
func clientPort(conn net.Conn) int {
	if conn == nil {
		return 0
	}
	return sourcePort(conn.RemoteAddr())
}

// sourcePort is clientPort for an address the listener already has — a datagram's
// sender, which no connection holds.
func sourcePort(from net.Addr) int {
	switch remote := from.(type) {
	case *net.TCPAddr:
		return remote.Port
	case *net.UDPAddr:
		return remote.Port
	}
	return 0
}

func (g *Guard) dnsTCP(ctx context.Context, conn net.Conn) {
	for range 32 {
		if err := conn.SetDeadline(time.Now().Add(DNSQueryTimeout)); err != nil {
			return
		}
		var prefix [2]byte
		if _, err := io.ReadFull(conn, prefix[:]); err != nil {
			return
		}
		length := int(binary.BigEndian.Uint16(prefix[:]))
		if length < 12 || length > MaxDNSMessage {
			g.events.emit(GuardEvent{Kind: "dns_denied", Reason: "dns_query_invalid", SourcePort: clientPort(conn)})
			return
		}
		query := make([]byte, length)
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}
		reply := g.dnsAnswer(ctx, query, clientPort(conn))
		if len(reply) == 0 {
			return
		}
		// The lookup may have used up the deadline the query was read under.
		if err := conn.SetWriteDeadline(time.Now().Add(DNSQueryTimeout)); err != nil {
			return
		}
		binary.BigEndian.PutUint16(prefix[:], uint16(len(reply)))
		if writeAll(conn, prefix[:]) != nil || writeAll(conn, reply) != nil {
			return
		}
	}
}

// dnsWorkers bounds the UDP queries answered at once. One loop takes from it.
type dnsWorkers struct {
	busy  chan struct{}
	short bool
}

// take waits for a free worker, until ctx ends. Meanwhile the kernel's socket buffer holds what comes
// next, and drops what does not fit without telling anyone. So the first query that waits reports the
// shortage, which lasts until a query finds every worker free.
func (w *dnsWorkers) take(ctx context.Context, shortage func()) bool {
	select {
	case w.busy <- struct{}{}:
		w.short = w.short && len(w.busy) > 1
		return true
	default:
	}
	if !w.short {
		w.short = true
		shortage()
	}
	select {
	case w.busy <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (g *Guard) dnsUDP(ctx context.Context, conn net.PacketConn) error {
	ctx, cancel := context.WithCancel(ctx)
	slots := dnsWorkers{busy: make(chan struct{}, MaxDNSInFlight)}
	var workers sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() { cancel(); _ = conn.Close(); workers.Wait(); stop() }()
	for {
		buffer := make([]byte, MaxDNSMessage+1)
		n, peer, err := conn.ReadFrom(buffer)
		if err != nil {
			return Failure("gateway_listener_stopped")
		}
		if n > MaxDNSMessage {
			// A datagram carries its sender, so the same handle holds for UDP.
			g.events.emit(GuardEvent{Kind: "dns_denied", Reason: "dns_query_invalid", SourcePort: sourcePort(peer)})
			continue
		}
		if !slots.take(ctx, func() {
			g.events.emit(GuardEvent{Kind: "admission_failed", Reason: "dns_capacity_exceeded"})
		}) {
			return Failure("gateway_listener_stopped")
		}
		workers.Go(func() {
			defer func() { <-slots.busy }()
			reply := g.dnsAnswer(ctx, buffer[:n], sourcePort(peer))
			if len(reply) > 0 {
				_, _ = conn.WriteTo(reply, peer)
			}
		})
	}
}

func (g *Guard) dnsAnswer(ctx context.Context, query []byte, source int) []byte {
	reply, reason := g.resolver.Answer(ctx, query)
	if reason != "" {
		// Only normalized question metadata is retained, never raw DNS bytes. A
		// single label is not a domain, but it is the whole point of a refused
		// sidecar lookup: record it so the summary names it instead of withholding.
		name := ""
		if message, err := parseQuery(query); err == nil {
			question := message.Questions[0].Name.String()
			// A service lookup is about the host under its underscore labels. An address lookup of
			// such a name is refused for the whole name, which stays out of the record.
			if reason != "dns_name_invalid" {
				question = serviceHost(question)
			}
			if name, _ = egress.NormalizeDomain(question, false); name == "" {
				name, _ = egress.NormalizeLabel(question)
			}
		}
		kind := "admission_failed"
		if reason == "unapproved_name" || reason == "dns_type_unsupported" || reason == "dns_name_invalid" || reason == "dns_query_invalid" {
			kind = "dns_denied"
		}
		event := GuardEvent{Kind: kind, Name: name, Reason: reason}
		if reason == "dns_query_invalid" {
			// This is where MOST unreadable queries land: the framing was fine and the
			// content was not, so there is no name — and the sender's port is the only
			// handle on which client sent it. A refusal that DID name where it was
			// going is found by that name and carries no source.
			event.SourcePort = source
		}
		g.events.emit(event)
	}
	return reply
}

func safeReason(err error) string {
	var reason Failure
	if errors.As(err, &reason) {
		return string(reason)
	}
	return "gateway_unavailable"
}
