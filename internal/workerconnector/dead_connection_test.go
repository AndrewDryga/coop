package workerconnector

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// mutePath forwards to a controller until silence: the connections it holds then carry nothing and
// never close, as they do when a laptop sleeps or a NAT forgets them. New ones work.
type mutePath struct {
	net.Listener
	muted atomic.Pointer[atomic.Bool]
}

func startMutePath(t *testing.T, upstream string) *mutePath {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	path := &mutePath{Listener: listener}
	path.muted.Store(new(atomic.Bool))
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
			muted := path.muted.Load()
			forward := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						return
					}
					if !muted.Load() {
						if _, err := to.Write(buffer[:n]); err != nil {
							return
						}
					}
				}
			}
			go forward(server, client)
			go forward(client, server)
		}
	}()
	return path
}

func (p *mutePath) silence() { p.muted.Swap(new(atomic.Bool)).Store(true) }

// controllerClient is the production client for a controller reached at address.
func controllerClient(t *testing.T, controller *httptest.Server, address string, timeout time.Duration) (*http.Client, *http.Transport) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(controller.Certificate())
	manager := &identityManager{config: identityConfig{baseURL: &url.URL{Scheme: "https", Host: address}, timeout: timeout}, roots: roots}
	client := manager.httpClient(nil)
	transport := client.Transport.(workerRoundTripper).Transport
	t.Cleanup(transport.CloseIdleConnections)
	return client, transport
}

func TestWorkerLeavesAControllerConnectionWhosePathDied(t *testing.T) {
	controller := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("controller connection speaks %s", r.Proto)
		}
	}))
	controller.EnableHTTP2 = true
	controller.StartTLS()
	defer controller.Close()
	path := startMutePath(t, controller.Listener.Addr().String())
	client, transport := controllerClient(t, controller, path.Addr().String(), time.Minute)
	if health := transport.HTTP2; health == nil || health.SendPingTimeout <= 0 || health.PingTimeout <= 0 {
		t.Fatal("a quiet controller connection is never checked")
	}
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 100 * time.Millisecond, PingTimeout: 100 * time.Millisecond}

	poll := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+path.Addr().String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		return err
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	path.silence()
	_ = poll() // fails, or already dialed again when the check ran first
	if err := poll(); err != nil {
		t.Fatalf("still polls on the dead connection: %v", err)
	}
}
