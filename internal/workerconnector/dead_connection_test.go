package workerconnector

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/workerproto"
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

// The controller renews a command's lease on every poll, so a body transfer needs its own bound: one
// that stopped moving held the only mutation lane for as long as the connection stayed open.
func TestABodyTransferThatStopsMovingIsGivenUp(t *testing.T) {
	const limit = 300 * time.Millisecond
	content := bytes.Repeat([]byte("x"), 32<<20)
	ref := workerproto.BodyReference{SHA256: sha256sum(content), ByteSize: int64(len(content))}
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		transfer := func(t *testing.T, handler http.HandlerFunc) *HTTPTransport {
			t.Helper()
			finished := make(chan struct{})
			controller := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Proto != protocol {
					t.Errorf("transfer speaks %s, want %s", r.Proto, protocol)
				}
				handler(w, r)
				select {
				case <-r.Context().Done():
				case <-finished:
				}
			}))
			controller.EnableHTTP2 = protocol == "HTTP/2.0"
			controller.StartTLS()
			t.Cleanup(controller.Close)
			t.Cleanup(func() { close(finished) })
			client, _ := controllerClient(t, controller, controller.Listener.Addr().String(), limit)
			transport, err := newHTTPTransport(controller.URL, client)
			if err != nil {
				t.Fatal(err)
			}
			return transport
		}
		ctx := func(t *testing.T) context.Context {
			ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
			t.Cleanup(cancel)
			return ctx
		}
		t.Run(protocol+" download", func(t *testing.T) {
			transport := transfer(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(content[:1024])
				w.(http.Flusher).Flush()
			})
			if err := transport.FetchRequestBody(ctx(t), "command-1", ref, io.Discard); !errors.Is(err, errBodyStalled) {
				t.Fatalf("stalled download = %v", err)
			}
		})
		t.Run(protocol+" upload", func(t *testing.T) {
			transport := transfer(t, func(http.ResponseWriter, *http.Request) {})
			if err := transport.UploadResponseBody(ctx(t), "command-1", ref, bytes.NewReader(content)); !errors.Is(err, errBodyStalled) {
				t.Fatalf("stalled upload = %v", err)
			}
		})
		t.Run(protocol+" upload receipt", func(t *testing.T) {
			transport := transfer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = w.Write([]byte("{"))
				w.(http.Flusher).Flush()
			})
			if err := transport.UploadResponseBody(ctx(t), "command-1", ref, bytes.NewReader(content)); !errors.Is(err, errBodyStalled) {
				t.Fatalf("stalled receipt = %v", err)
			}
		})
	}
	t.Run("a slow body that keeps moving", func(t *testing.T) {
		small := workerproto.BodyReference{SHA256: sha256sum([]byte("12345678")), ByteSize: 8}
		controller := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for _, digit := range []byte("12345678") {
				_, _ = w.Write([]byte{digit})
				w.(http.Flusher).Flush()
				time.Sleep(limit / 4)
			}
		}))
		defer controller.Close()
		client, _ := controllerClient(t, controller, controller.Listener.Addr().String(), limit)
		transport, err := newHTTPTransport(controller.URL, client)
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		if err := transport.FetchRequestBody(t.Context(), "command-1", small, &body); err != nil || body.String() != "12345678" {
			t.Fatalf("slow download = %q, %v", body.String(), err)
		}
	})
}
