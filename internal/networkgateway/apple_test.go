package networkgateway

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
)

func TestAppleHostDialRefusesLocalDestinations(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:80", "[::ffff:127.0.0.1]:443", "169.254.169.254:80", "10.1.2.3:22", "192.168.64.1:5000"} {
		if c, err := dialApplePublic(t.Context(), "tcp", addr); err == nil {
			c.Close()
			t.Errorf("unexpected connection to %s", addr)
		} else if err.Error() != Failure("no_public_destination").Error() {
			t.Errorf("did not refuse %s before dialing: %v", addr, err)
		}
	}
}

func TestAppleProxyRefusesUnapprovedTraffic(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		done <- ServeAppleProxy(ctx, l, "", "", &egress.Snapshot{Mode: egress.Filtered}, AppleChannels{}, func() { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("proxy startup timed out")
	}
	proxy := &url.URL{Scheme: "http", Host: l.Addr().String()}
	transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 3 * time.Second, Transport: transport}
	resp, err := client.Get("http://example.org")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unexpected response %d", resp.StatusCode)
	}
	for _, addr := range []string{"https://example.org", "https://127.0.0.1"} {
		if resp, err := client.Get(addr); err == nil {
			resp.Body.Close()
			t.Errorf("proxy permitted %s", addr)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy teardown timed out")
	}
}
