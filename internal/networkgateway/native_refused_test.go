package networkgateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// A refused host, such as agy's telemetry intake, is answered with a refusal before any connection:
// a tunnel or a plain request to it never reaches the fallback proxy or an upstream, however the
// host is spelled. Every other host keeps its path.
func TestNativeBrokerRefusesADeclaredHostOutright(t *testing.T) {
	var fallback atomic.Int64
	f := newNativeTransportFixture(t, http.NotFoundHandler())
	binding := NativeBrokerBinding{RunID: "run-one", Provider: "antigravity", Account: "selected", Epoch: 7}
	load := func(context.Context) (NativeAccessSnapshot, error) {
		return NativeAccessSnapshot{Binding: binding, Revision: 1, Expires: time.Now().Add(time.Hour), Credential: "private-access"}, nil
	}
	origin := NativeBrokerOrigin{Host: "example.com", Certificate: f.upstream.TLS.Certificates[0],
		Requests: []NativeBrokerRequestLine{{Method: http.MethodGet, Path: "/http", Header: "Authorization", HeaderPrefix: "Bearer ",
			ClientHeader: "Authorization", ClientPrefix: "Bearer ", ClientMarker: "public-selector"}},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, io.EOF }}
	broker, err := NewNativeBroker(context.Background(), binding, []NativeBrokerOrigin{origin, {Host: "play.googleapis.com", Refused: true}}, load,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fallback.Add(1); _, _ = io.WriteString(w, "ordinary") }))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(broker)
	t.Cleanup(proxy.Close)
	send := func(raw string) int { return proxyStatusOf(t, strings.TrimPrefix(proxy.URL, "http://"), raw) }
	for _, raw := range []string{
		"CONNECT play.googleapis.com:443 HTTP/1.1\r\nHost: play.googleapis.com:443\r\n\r\n",
		"CONNECT PLAY.googleapis.com.:443 HTTP/1.1\r\nHost: PLAY.googleapis.com.:443\r\n\r\n",
		"CONNECT play.googleapis.com:80 HTTP/1.1\r\nHost: play.googleapis.com:80\r\n\r\n",
		"POST http://play.googleapis.com/log HTTP/1.1\r\nHost: play.googleapis.com\r\nContent-Length: 0\r\n\r\n",
	} {
		if status := send(raw); status != http.StatusForbidden {
			t.Errorf("%q answered %d, want a refusal", strings.SplitN(raw, "\r\n", 2)[0], status)
		}
	}
	if got := fallback.Load(); got != 0 {
		t.Fatalf("a refused host reached the fallback proxy %d times", got)
	}
	if status := send("GET http://other.example/ HTTP/1.1\r\nHost: other.example\r\n\r\n"); status != http.StatusOK || fallback.Load() != 1 {
		t.Errorf("another host answered %d with %d fallback calls, want the fallback proxy", status, fallback.Load())
	}
	if err := broker.Close(); err != nil {
		t.Fatal(err)
	}

	// A refused host carries nothing to reach it with and is declared once.
	for name, origins := range map[string][]NativeBrokerOrigin{
		"with requests":   {origin, {Host: "play.googleapis.com", Refused: true, Requests: origin.Requests}},
		"with a dialer":   {origin, {Host: "play.googleapis.com", Refused: true, DialContext: origin.DialContext}},
		"with a key pair": {origin, {Host: "play.googleapis.com", Refused: true, Certificate: origin.Certificate}},
		"also declared":   {origin, {Host: "example.com", Refused: true}},
		"not normalized":  {origin, {Host: "Play.googleapis.com", Refused: true}},
	} {
		if broker, err := NewNativeBroker(context.Background(), binding, origins, load, http.NotFoundHandler()); err == nil {
			_ = broker.Close()
			t.Errorf("a refused origin %s was accepted", name)
		}
	}
}

// proxyStatusOf sends one raw proxy request to address and returns the status it answers with.
func proxyStatusOf(t *testing.T, address, raw string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, wait.Deadline)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(wait.Deadline))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode
}

// An open run's plan carries a refused host as a bare origin. The runtime builds it without a
// certificate or a dialer, and with two accounts chained, the refusal holds whichever broker the
// request meets first, before the ordinary proxy.
func TestNativeRuntimeRefusesAPlannedHostAcrossChainedBrokers(t *testing.T) {
	runCA, runKey, _ := newMarketplaceTestCA(t)
	_, firstPEM, firstKey := newMarketplaceLeafCert(t, runCA, runKey, "first.example")
	_, secondPEM, secondKey := newMarketplaceLeafCert(t, runCA, runKey, "second.example")
	runID := strings.Repeat("e", 32)
	line := []NativeBrokerRequestLine{{Method: http.MethodGet, Path: "/http", Header: "Authorization", HeaderPrefix: "Bearer "}}
	bindings := map[string]NativeBrokerBinding{}
	var accounts []NativeAccountConfig
	for _, provider := range []string{"antigravity", "codex"} {
		bindings[provider] = NativeBrokerBinding{RunID: runID, Provider: provider, Account: "selected", Epoch: 3}
	}
	accounts = append(accounts,
		NativeAccountConfig{Binding: bindings["antigravity"], Origins: []NativeOriginConfig{
			{Host: "first.example", Certificate: firstPEM, Key: firstKey, Requests: line}, {Host: "play.googleapis.com", Refused: true}}},
		NativeAccountConfig{Binding: bindings["codex"], Origins: []NativeOriginConfig{{Host: "second.example", Certificate: secondPEM, Key: secondKey, Requests: line}}})
	config := NativeRunConfig{Version: 1, RunID: runID, Accounts: accounts}
	if err := validateNativeRunConfig(config, "", nil); err != nil {
		t.Fatal(err)
	}
	var fallback atomic.Int64
	noUpstream := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no upstream in this test")
	}
	runtime := &nativeRunRuntime{config: config,
		fallback: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fallback.Add(1); _, _ = io.WriteString(w, "ordinary") }),
		dial:     map[string]func(context.Context, string, string) (net.Conn, error){"first.example": noUpstream, "second.example": noUpstream},
		read: func(_ context.Context, name string, value any) error {
			binding, ok := bindings[strings.TrimSuffix(name, ".json")]
			if !ok {
				return errors.New("no document " + name)
			}
			data, _ := json.Marshal(NativeAccessSnapshot{Binding: binding, Revision: 1, Expires: time.Now().Add(time.Hour), Credential: "access"})
			return json.Unmarshal(data, value)
		}}
	address := startNativeRunRuntime(t, runtime)
	for _, raw := range []string{
		"CONNECT play.googleapis.com:443 HTTP/1.1\r\nHost: play.googleapis.com:443\r\n\r\n",
		"POST http://play.googleapis.com/log HTTP/1.1\r\nHost: play.googleapis.com\r\nContent-Length: 0\r\n\r\n",
	} {
		if status := proxyStatusOf(t, address, raw); status != http.StatusForbidden {
			t.Errorf("%q answered %d, want a refusal", strings.SplitN(raw, "\r\n", 2)[0], status)
		}
	}
	if got := fallback.Load(); got != 0 {
		t.Fatalf("the refused host reached the ordinary proxy %d times", got)
	}
	if status := proxyStatusOf(t, address, "GET http://other.example/ HTTP/1.1\r\nHost: other.example\r\n\r\n"); status != http.StatusOK || fallback.Load() != 1 {
		t.Errorf("another host answered %d, want the ordinary proxy", status)
	}
}
