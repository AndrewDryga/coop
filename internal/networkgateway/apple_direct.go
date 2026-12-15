package networkgateway

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"time"
)

// The VM forwards a DNS frame or the original port and TLS byte stream.
// Neither the IP nor a name offered by the client supplies dial authority.
func (m *AppleMeter) ServeAppleDirect(ctx context.Context, c net.Conn, service string) {
	_ = c.SetDeadline(time.Now().Add(GuardAdmissionTimeout))
	var b [2]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(b[:]))
	resolver := m.collector.resolver
	if port == 0 {
		g := Guard{resolver: resolver, events: m.events}
		g.dnsTCP(ctx, c)
		return
	}
	hello, err := Inspect(ctx, c, resolver.policy, port)
	if err != nil {
		m.events.emit(GuardEvent{Kind: "tls_denied", Name: hello.Name, Service: service, Port: port, Reason: err.Error()})
		return
	}
	answer, err := resolver.Resolve(ctx, hello.Name)
	if err != nil {
		m.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: safeReason(err)})
		return
	}
	deadline := time.Now().Add(min(GuardAdmissionTimeout, answer.Expires.Sub(resolver.now())))
	admission, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	upstream, err := m.measured(admission, service, "tcp4", net.JoinHostPort(hello.Name, strconv.Itoa(port)), "sni")
	if err != nil {
		m.events.emit(GuardEvent{Kind: "admission_failed", Name: hello.Name, Service: service, Reason: safeReason(err)})
		return
	}
	defer upstream.Close()
	stop := context.AfterFunc(ctx, func() { _ = upstream.Close() })
	defer stop()
	if !resolver.now().Before(answer.Expires) || upstream.SetWriteDeadline(deadline) != nil || writeAll(upstream, hello.Bytes) != nil || upstream.SetWriteDeadline(time.Time{}) != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	pipeBoth(c, upstream)
}
