package networkgateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
)

// DoH is gateway maintenance, not an agent-accessible proxy. Its peer is pinned
// by trusted bootstrap configuration and the namespace controller; neither an
// HTTP redirect, an environment proxy nor another DNS lookup can change it.
type DoH struct {
	client    *http.Client
	transport *http.Transport
	url       string
	sockets   maintenanceSockets
	stop      context.CancelFunc
}

// NewDoH dials only peers, all at once, and keeps the first that proves serverName. A network can
// intercept one address of a resolver without the resolver being down: on 2026-10-12 one office
// network answered 1.1.1.1:443 with a certificate that does not verify while 1.0.0.1:443 worked,
// so `coop net setup` failed and the worker refused every filtered job. Every peer must prove the
// same name; one that does not is closed and never used. clock times the release of each
// resolver connection for the collector.
func NewDoH(peers []netip.AddrPort, serverName string, roots *x509.CertPool, clock *BootClock) (*DoH, error) {
	name, err := egress.NormalizeDomain(serverName, false)
	if err != nil || len(peers) == 0 {
		return nil, Failure("dns_upstream_invalid")
	}
	for _, peer := range peers {
		if !peer.IsValid() || !peer.Addr().Is4() || peer.Port() == 0 {
			return nil, Failure("dns_upstream_invalid")
		}
	}
	peers = slices.Clone(peers)
	doh := &DoH{}
	doh.sockets.clock = clock
	lifetime, stop := context.WithCancel(context.Background())
	doh.stop = stop
	transport := &http.Transport{
		Proxy: nil,
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if !doh.sockets.beginDial() {
				return nil, net.ErrClosed
			}
			defer doh.sockets.endDial()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			end := context.AfterFunc(lifetime, cancel)
			defer end()
			return doh.dialFirst(ctx, peers)
		},
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, ServerName: name, RootCAs: roots},
		ForceAttemptHTTP2: true, DisableCompression: true,
		MaxConnsPerHost: MaxDNSInFlight, MaxIdleConns: 2, MaxIdleConnsPerHost: 2,
		IdleConnTimeout: time.Minute, TLSHandshakeTimeout: DNSQueryTimeout,
		ResponseHeaderTimeout: DNSQueryTimeout, MaxResponseHeaderBytes: MaxDNSMessage,
		// Sleep or a network change kills the path without closing the connection. Every query would
		// keep joining it and time out until the kernel gives up, minutes later.
		HTTP2: &http.HTTP2Config{SendPingTimeout: DNSQueryTimeout, PingTimeout: DNSQueryTimeout},
	}
	doh.transport, doh.url = transport, "https://"+name+"/dns-query"
	doh.client = &http.Client{
		Transport: transport, Timeout: DNSQueryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return doh, nil
}

// dialFirst dials every peer at once and keeps the first that proves the pinned name. An
// intercepted address can also swallow the connection: on 2026-10-12, a few hours after it had
// answered with the wrong certificate, 1.1.1.1:443 accepted nothing for 15 s, so trying peers in
// turn spent the whole query budget on it and never reached 1.0.0.1. The others are cancelled
// once one wins, and every dial has returned, its connection closed, before this does.
func (d *DoH) dialFirst(ctx context.Context, peers []netip.AddrPort) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type dialed struct {
		conn net.Conn
		err  error
	}
	results := make(chan dialed, len(peers))
	for _, peer := range peers {
		go func() {
			conn, err := d.dialPeer(ctx, peer)
			results <- dialed{conn: conn, err: err}
		}()
	}
	var winner net.Conn
	var failure error
	for range peers {
		result := <-results
		switch {
		case result.err != nil:
			failure = result.err
		case winner == nil:
			winner = result.conn
			cancel()
		default:
			_ = result.conn.Close()
		}
	}
	if winner != nil {
		return winner, nil
	}
	return nil, failure
}

// dialPeer connects to one peer and proves the pinned name over it, or closes it.
func (d *DoH) dialPeer(ctx context.Context, peer netip.AddrPort) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, DNSQueryTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", peer.String())
	if err != nil {
		return nil, err
	}
	config := d.transport.TLSClientConfig.Clone()
	config.NextProtos = []string{"h2", "http/1.1"}
	secured := tls.Client(d.sockets.track(conn), config)
	if err := secured.HandshakeContext(ctx); err != nil {
		_ = secured.Close()
		return nil, err
	}
	return secured, nil
}

func (d *DoH) Close() { d.transport.CloseIdleConnections() }

// Shutdown is terminal and joins detached transport dials and raw socket I/O.
// CloseIdleConnections alone is neither an active-I/O nor a byte-meter barrier.
func (d *DoH) Shutdown(ctx context.Context) error {
	d.stop()
	d.transport.CloseIdleConnections()
	return d.sockets.shutdown(ctx)
}

func (d *DoH) Exchange(ctx context.Context, wire []byte) ([]byte, error) {
	if len(wire) < 12 || len(wire) > MaxDNSMessage {
		return nil, Failure("dns_query_invalid")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(wire))
	if err != nil {
		return nil, Failure("dns_unavailable")
	}
	request.Header.Set("Content-Type", "application/dns-message")
	request.Header.Set("Accept", "application/dns-message")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := d.client.Do(request)
	if err != nil {
		return nil, Failure("dns_unavailable")
	}
	defer response.Body.Close()
	mediaType, _, typeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || typeErr != nil || mediaType != "application/dns-message" || response.Header.Get("Content-Encoding") != "" || response.ContentLength > MaxDNSMessage {
		return nil, Failure("dns_answer_invalid")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxDNSMessage+1))
	if err != nil || len(data) < 12 || len(data) > MaxDNSMessage {
		return nil, Failure("dns_answer_invalid")
	}
	return data, nil
}
