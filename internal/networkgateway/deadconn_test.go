package networkgateway

import (
	"bytes"
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// deadPathRelay forwards to one address until its path dies: the connections it holds then carry
// nothing and never close, as they do when a laptop sleeps or changes networks. New ones work.
type deadPathRelay struct {
	net.Listener
	path atomic.Pointer[atomic.Bool]
}

func startDeadPathRelay(t *testing.T, upstream string) *deadPathRelay {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &deadPathRelay{Listener: listener}
	relay.path.Store(new(atomic.Bool))
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp4", upstream)
			if err != nil {
				_ = client.Close()
				continue
			}
			t.Cleanup(func() { _, _ = client.Close(), server.Close() })
			dead := relay.path.Load()
			forward := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						return
					}
					if !dead.Load() && writeAll(to, buffer[:n]) != nil {
						return
					}
				}
			}
			go forward(server, client)
			go forward(client, server)
		}
	}()
	return relay
}

// breakPath kills the path under every connection made so far.
func (r *deadPathRelay) breakPath() { r.path.Swap(new(atomic.Bool)).Store(true) }

// shortenHealthCheck keeps a test from waiting out the production times, which it requires to exist.
func shortenHealthCheck(t *testing.T, transport *http.Transport) {
	t.Helper()
	if health := transport.HTTP2; health == nil || health.SendPingTimeout <= 0 || health.PingTimeout <= 0 {
		t.Fatal("the connection is never checked")
	}
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 100 * time.Millisecond, PingTimeout: 100 * time.Millisecond}
}

func TestDoHLeavesAConnectionWhosePathDied(t *testing.T) {
	wire := bytes.Repeat([]byte{1}, 12)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("resolver connection speaks %s", r.Proto)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(wire)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	relay := startDeadPathRelay(t, server.Listener.Addr().String())
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	doh, err := NewDoH([]netip.AddrPort{netip.MustParseAddrPort(relay.Addr().String())}, "example.com", roots, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer doh.Close()
	shortenHealthCheck(t, doh.transport)
	if _, err := doh.Exchange(context.Background(), wire); err != nil {
		t.Fatal(err)
	}
	relay.breakPath()
	if _, err := doh.Exchange(context.Background(), wire); err == nil {
		return // the ping was given up before the query, which then dialed again
	}
	if _, err := doh.Exchange(context.Background(), wire); err != nil {
		t.Fatalf("still uses the dead connection: %v", err)
	}
}

func TestProviderBrokersLeaveAConnectionWhosePathDied(t *testing.T) {
	recovers := func(t *testing.T, relay *deadPathRelay, request func() int) {
		t.Helper()
		if status := request(); status != http.StatusOK {
			t.Fatalf("first request = %d", status)
		}
		relay.breakPath()
		if status := request(); status != http.StatusOK && status != http.StatusBadGateway {
			t.Fatalf("request on the dead connection = %d", status)
		}
		if status := request(); status != http.StatusOK {
			t.Fatalf("request after the dead connection = %d", status)
		}
	}
	http2Only := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("provider connection speaks %s", r.Proto)
		}
	})

	t.Run("account", func(t *testing.T) {
		var relay *deadPathRelay
		f := newNativeTransportFixture(t, http2Only, func(origin *NativeBrokerOrigin) {
			origin.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, relay.Addr().String())
			}
		})
		relay = startDeadPathRelay(t, f.upstream.Listener.Addr().String())
		shortenHealthCheck(t, f.broker.origins["example.com"].transport)
		recovers(t, relay, func() int {
			response, _ := nativeResponse(t, f.client, f.request(t, "/http"))
			return response.StatusCode
		})
	})

	t.Run("API key", func(t *testing.T) {
		upstream := httptest.NewUnstartedServer(http2Only)
		upstream.EnableHTTP2 = true
		upstream.StartTLS()
		defer upstream.Close()
		relay := startDeadPathRelay(t, upstream.Listener.Addr().String())
		b, _ := testCredentialBroker(t, nil)
		b.route.Upstream = "example.com"
		b.setTransport(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, relay.Addr().String())
		})
		defer b.transport.CloseIdleConnections()
		b.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
		b.transport.TLSClientConfig.RootCAs.AddCert(upstream.Certificate())
		shortenHealthCheck(t, b.transport)
		recovers(t, relay, func() int {
			ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
			defer cancel()
			response := httptest.NewRecorder()
			b.proxy.ServeHTTP(response, brokerRequest("{}").WithContext(ctx))
			return response.Code
		})
	})
}
