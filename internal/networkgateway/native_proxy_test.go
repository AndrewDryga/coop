package networkgateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestNativeOrdinaryProxyForwardsHTTPAndOwnsCONNECTCleanup(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/resource" || r.URL.RawQuery != "v=1" || r.Header.Get("X-Request") != "kept" {
				t.Error("HTTP forwarding changed request")
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "upstream response")
		}))
		defer upstream.Close()
		proxy := newNativeOrdinaryProxy(t.Context(), nil)
		defer proxy.close()
		server := httptest.NewServer(proxy)
		defer server.Close()
		address, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		transport := &http.Transport{Proxy: http.ProxyURL(address)}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: wait.Deadline}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, upstream.URL+"/resource?v=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Request", "kept")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusAccepted || string(body) != "upstream response" {
			t.Fatalf("response=%d %q %v", response.StatusCode, body, err)
		}
	})
	t.Run("connect cleanup", func(t *testing.T) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		peer := make(chan net.Conn, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				peer <- conn
			}
		}()
		proxy := newNativeOrdinaryProxy(context.Background(), nil)
		defer proxy.close()
		server := httptest.NewServer(proxy)
		defer server.Close()
		client := guardClient(t, strings.TrimPrefix(server.URL, "http://"))
		_, err = fmt.Fprintf(client, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", listener.Addr(), listener.Addr())
		if err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(client)
		response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil || response.StatusCode != 200 {
			t.Fatalf("CONNECT=%+v %v", response, err)
		}
		var upstream net.Conn
		select {
		case upstream = <-peer:
		case <-time.After(wait.Deadline):
			t.Fatal("upstream not connected")
		}
		defer upstream.Close()
		_ = upstream.SetDeadline(time.Now().Add(wait.Deadline))
		exchangeBothWays(t, client, upstream)
		proxy.close()
		proxy.close()
		for name, conn := range map[string]net.Conn{"client": client, "upstream": upstream} {
			var b [1]byte
			_, err := conn.Read(b[:])
			if err == nil {
				t.Fatalf("%s survived close", name)
			}
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatalf("%s was not actively closed", name)
			}
		}
		refused := httptest.NewRecorder()
		proxy.ServeHTTP(refused, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
		if refused.Code != 503 {
			t.Fatalf("closed proxy status=%d", refused.Code)
		}
	})
}

func TestNativeOrdinaryFilteredProxyRefusesBeforeResolving(t *testing.T) {
	fixture := startGuardFixture(t)
	var exchanges atomic.Int32
	original := fixture.guard.resolver.exchange
	fixture.guard.resolver.exchange = func(ctx context.Context, wire []byte) ([]byte, error) { exchanges.Add(1); return original(ctx, wire) }
	proxy := newNativeOrdinaryProxy(t.Context(), fixture.guard)
	defer proxy.close()
	for _, test := range []struct {
		method, target string
		authorize      bool
	}{
		{http.MethodGet, "http://api.example.com/", false},
		{http.MethodConnect, "forbidden.example.com:443", false},
		{http.MethodConnect, "api.example.com", false},
		{http.MethodConnect, "api.example.com:443", true},
	} {
		request := httptest.NewRequest(test.method, test.target, nil)
		if test.authorize {
			request.Header.Set("Proxy-Authorization", "Bearer refused")
		}
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, request)
		if response.Code != 403 {
			t.Fatalf("%s %s=%d", test.method, test.target, response.Code)
		}
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	client := guardClient(t, strings.TrimPrefix(server.URL, "http://"))
	if _, err := io.WriteString(client, "CONNECT api.example.com:443 HTTP/1.1\r\nHost: api.example.com:443\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodConnect})
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("CONNECT=%+v %v", response, err)
	}
	if err := writeAll(client, clientHello(t, "one.services.example.com")); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	_, err = client.Read(b[:])
	if err == nil {
		t.Fatal("mismatched SNI stayed open")
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("mismatched SNI did not actively close")
	}
	if exchanges.Load() != 0 {
		t.Fatalf("denied proxy resolved upstream %d times", exchanges.Load())
	}
	// The client never resolves a name itself, so these refusals are the only evidence a person
	// has of what to approve.
	type refusal struct {
		name   string
		port   int
		reason string
	}
	want := []refusal{
		{"", 0, "tls_proxy_request_invalid"},
		{"forbidden.example.com", 443, "unapproved_name"},
		{"", 0, "tls_proxy_request_invalid"}, // no port: the target does not parse
		{"api.example.com", 443, "tls_proxy_request_invalid"},
		{"one.services.example.com", 443, "tls_name_mismatch"},
	}
	events, _ := fixture.guard.events.Drain(MaxGuardEvents)
	var got []refusal
	for _, event := range events {
		if event.Kind != "tls_denied" {
			t.Fatalf("unexpected proxy event %+v", event)
		}
		got = append(got, refusal{event.Name, event.Port, event.Reason})
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("proxy refusals recorded %v, want %v", got, want)
	}
}

// A server may finish its response and close its half while the client is still sending, as a refused
// upload does. The proxied client reads the whole response, and what it sends still arrives.
func TestNativeOrdinaryProxyKeepsTheClientOpenAfterTheUpstreamHalfCloses(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxy := newNativeOrdinaryProxy(t.Context(), nil)
	defer proxy.close()
	server := httptest.NewServer(proxy)
	defer server.Close()
	client := guardClient(t, strings.TrimPrefix(server.URL, "http://"))
	if _, err := fmt.Fprintf(client, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", listener.Addr(), listener.Addr()); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT=%+v %v", response, err)
	}
	upstream, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_ = upstream.SetDeadline(time.Now().Add(wait.Deadline))
	if err := writeAll(upstream, []byte("early response")); err != nil {
		t.Fatal(err)
	}
	if err := upstream.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(reader); err != nil || string(got) != "early response" {
		t.Fatalf("response before the upstream's half-close = %q, %v", got, err)
	}
	if err := writeAll(client, []byte("rest of the upload")); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(upstream); err != nil || string(got) != "rest of the upload" {
		t.Fatalf("upload after the upstream's half-close = %q, %v", got, err)
	}
}

// pip, gem, Go and Java print a proxy's status line when it refuses a CONNECT, and curl and apt the
// answer to a plain request. Either says what was refused; an invalid request is never echoed.
func TestNativeOrdinaryFilteredProxySaysWhatItRefused(t *testing.T) {
	fixture := startGuardFixture(t)
	proxy := newNativeOrdinaryProxy(t.Context(), fixture.guard)
	defer proxy.close()
	server := httptest.NewServer(proxy)
	defer server.Close()
	for request, want := range map[string]string{
		"CONNECT Forbidden.example.com:443 HTTP/1.1\r\nHost: Forbidden.example.com:443\r\n\r\n": "coop: forbidden.example.com:443 is not in the approved network rules",
		"CONNECT api.example.com:8443 HTTP/1.1\r\nHost: api.example.com:8443\r\n\r\n":           "coop: api.example.com:8443 is not in the approved network rules",
		"CONNECT api.example.com HTTP/1.1\r\nHost: api.example.com\r\n\r\n":                     "coop: proxy request refused",
		"GET http://api.example.com/ HTTP/1.1\r\nHost: api.example.com\r\n\r\n":                 "coop: this proxy carries only HTTPS",
	} {
		client := guardClient(t, strings.TrimPrefix(server.URL, "http://"))
		if _, err := io.WriteString(client, request); err != nil {
			t.Fatal(err)
		}
		method, _, _ := strings.Cut(request, " ")
		response, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: method})
		if err != nil || response.Status != "403 "+want || !response.Close {
			t.Fatalf("%q = %+v, %v; want the reason %q", request, response, err, want)
		}
		if body, err := io.ReadAll(response.Body); err != nil || strings.TrimSpace(string(body)) != want {
			t.Fatalf("%q body = %q, %v", request, body, err)
		}
	}
}
