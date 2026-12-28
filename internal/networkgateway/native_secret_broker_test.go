package networkgateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	testSecretValue = "ghp_real_secret_value_0123456789"
	testSecretDecoy = "coop_decoy_GH_TOKEN_0123456789abcdef0123456789abcdef"
	// A second secret of the same run, for tests that tell two apart.
	testOtherValue = "npm_real_secret_value_9876543210"
	testOtherDecoy = "coop_decoy_NPM_TOKEN_fedcba9876543210fedcba9876543210"
)

func mustLines(t *testing.T, texts ...string) []egress.RequestLine {
	t.Helper()
	var lines []egress.RequestLine
	for _, text := range texts {
		line, err := egress.ParseRequestLine(text)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	return lines
}

type secretFixture struct {
	broker   *secretBroker
	client   *http.Client
	mu       sync.Mutex
	received []*http.Request
	fallback int
	proxy    string // the broker's address, as a box's HTTPS_PROXY names it
	runPEM   []byte // the run CA the box trusts
}

func (f *secretFixture) last(t *testing.T) *http.Request {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.received) == 0 {
		t.Fatal("the upstream received nothing")
	}
	return f.received[len(f.received)-1]
}

func (f *secretFixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.received)
}

// newSecretFixture runs a client through the broker, as a box's HTTPS_PROXY does, to a real TLS
// upstream for api.github.test that the broker reaches with its own verified client.
func newSecretFixture(t *testing.T, ordinary func(string, int) egress.Decision, upstream http.HandlerFunc) *secretFixture {
	t.Helper()
	return newSecretFixtureOn(t, "api.github.test", mustLines(t, "GET https://api.github.test/repos/o/r/**", "POST https://api.github.test/graphql"), ordinary, upstream)
}

// newSecretFixtureOn is newSecretFixture with GH_TOKEN's lines on host. With otherLines the run
// holds NPM_TOKEN too, approved for those.
func newSecretFixtureOn(t *testing.T, host string, lines []egress.RequestLine, ordinary func(string, int) egress.Decision, upstream http.HandlerFunc, otherLines ...egress.RequestLine) *secretFixture {
	t.Helper()
	f := &secretFixture{}
	runCA, runKey, runPEM := newMarketplaceTestCA(t)
	_, leafPEM, leafKey := newMarketplaceLeafCert(t, runCA, runKey, host)
	_, wildPEM, wildKey := newMarketplaceLeafCert(t, runCA, runKey, "*.uploads.test")
	upstreamCA, upstreamKey, _ := newMarketplaceTestCA(t)
	upstreamCert, _, _ := newMarketplaceLeafCert(t, upstreamCA, upstreamKey, host)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.received = append(f.received, r.Clone(context.Background()))
		f.mu.Unlock()
		upstream(w, r)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{upstreamCert}, NextProtos: []string{"h2", "http/1.1"}}
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	config := NativeRunConfig{RunID: strings.Repeat("a", 32),
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: lines}},
		SecretOrigins: []NativeSecretOrigin{{Host: host, Certificate: leafPEM, Key: leafKey}, {Host: "*.uploads.test", Certificate: wildPEM, Key: wildKey}}}
	if len(otherLines) != 0 {
		config.Secrets = append(config.Secrets, NativeSecretConfig{Name: "NPM_TOKEN", Decoy: testOtherDecoy, Lines: otherLines})
	}
	dial := func(pattern, host string) func(context.Context, string, string) (net.Conn, error) {
		return func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
	}
	fallback := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.fallback++
		f.mu.Unlock()
		http.Error(w, "fallback", http.StatusTeapot)
	})
	broker, err := newSecretBroker(t.Context(), config, map[string]string{"GH_TOKEN": testSecretValue, "NPM_TOKEN": testOtherValue}, dial, fallback)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Close() })
	broker.ordinary, broker.events = ordinary, NewGuardEvents(nil)
	broker.roots = x509.NewCertPool()
	broker.roots.AddCert(upstreamCA)
	front := httptest.NewServer(broker)
	t.Cleanup(front.Close)
	proxy, _ := url.Parse(front.URL)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(runPEM)
	f.broker, f.proxy, f.runPEM = broker, front.URL, runPEM
	f.client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}}
	t.Cleanup(f.client.CloseIdleConnections)
	return f
}

func (f *secretFixture) do(t *testing.T, method, target string, header http.Header) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

func echoAuthorization(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Seen", r.Header.Get("Authorization"))
	_, _ = io.WriteString(w, "you sent "+r.Header.Get("Authorization"))
}

func TestSecretBrokerSwapsTheDecoyOnApprovedRequests(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + testSecretDecoy))
	pair := base64.RawURLEncoding.EncodeToString([]byte("client-id:" + testSecretDecoy))
	for name, c := range map[string]struct{ sent, upstream string }{
		"bearer":        {"Bearer " + testSecretDecoy, "Bearer " + testSecretValue},
		"token":         {"token " + testSecretDecoy, "token " + testSecretValue},
		"basic":         {"Basic " + basic, "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testSecretValue))},
		"encoded pair":  {"Bearer " + pair, "Bearer " + base64.RawURLEncoding.EncodeToString([]byte("client-id:"+testSecretValue))},
		"only the text": {"Bearer prefix-" + testSecretDecoy + "-suffix", "Bearer prefix-" + testSecretValue + "-suffix"},
	} {
		t.Run(name, func(t *testing.T) {
			response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r/issues", http.Header{"Authorization": {c.sent}})
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", response.StatusCode, body)
			}
			if got := f.last(t).Header.Get("Authorization"); got != c.upstream {
				t.Fatalf("upstream got %q, want %q", got, c.upstream)
			}
			if strings.Contains(body, testSecretValue) || strings.Contains(response.Header.Get("X-Seen"), testSecretValue) {
				t.Fatalf("the real value came back to the box: %q %q", body, response.Header.Get("X-Seen"))
			}
			if name == "bearer" && body != "you sent Bearer "+testSecretDecoy {
				t.Fatalf("the echo was not scrubbed to the decoy: %q", body)
			}
		})
	}
	if response, _ := f.do(t, http.MethodPost, "https://api.github.test/graphql", http.Header{"X-Api-Key": {testSecretDecoy}}); response.StatusCode != http.StatusOK ||
		f.last(t).Header.Get("X-Api-Key") != testSecretValue {
		t.Fatalf("a custom header on an approved line was not swapped: %d %q", response.StatusCode, f.last(t).Header.Get("X-Api-Key"))
	}
}

func TestSecretBrokerRefusesTheDecoyOnRequestsNoLineApproves(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	for _, c := range []struct{ method, target, want string }{
		{http.MethodPost, "https://api.github.test/gists", "  - POST https://api.github.test/gists\n"},
		{http.MethodDelete, "https://api.github.test/repos/o/r", "  - DELETE https://api.github.test/repos/o/r\n"},
		{http.MethodGet, "https://api.github.test/repos/o/other", "  - GET https://api.github.test/repos/o/other\n"},
		{http.MethodGet, "https://api.github.test/repos/o/r/../../user", "plain path"},
		{http.MethodGet, "https://api.github.test/repos/o/r%2F..%2F..%2Fuser", "plain path"},
	} {
		response, body := f.do(t, c.method, c.target, http.Header{"Authorization": {"Bearer " + testSecretDecoy}})
		if response.StatusCode != http.StatusForbidden || !strings.Contains(body, c.want) || !strings.HasPrefix(body, "coop: GH_TOKEN ") {
			t.Errorf("%s %s = %d %q; want a refusal naming %q", c.method, c.target, response.StatusCode, body, c.want)
		}
	}
	if f.count() != 0 {
		t.Fatalf("a refused request reached the upstream %d times", f.count())
	}
	denials, _ := f.broker.events.Drain(64)
	if len(denials) != 5 || denials[0].Reason != "secret_request_refused" || denials[0].Name != "api.github.test" || denials[0].Request != "POST /gists" {
		t.Fatalf("refusal events = %+v", denials)
	}
	// A path no line could ever match is its own reason: a line to add would not help.
	if denials[2].Reason != "secret_request_refused" || denials[3].Reason != "secret_path_refused" || denials[4].Reason != "secret_path_refused" {
		t.Fatalf("refusal reasons = %+v", denials)
	}
}

// A line matches any query string, so the query of an approved request reaches the upstream as the
// box wrote it, with the value swapped in beside it.
func TestSecretBrokerSendsTheQueryOfAnApprovedRequestUnchanged(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	const query = "state=open&per_page=5&q=a%20b%2Fc&state=closed"
	response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r/issues?"+query, http.Header{"Authorization": {"Bearer " + testSecretDecoy}})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	got := f.last(t)
	if got.Header.Get("Authorization") != "Bearer "+testSecretValue {
		t.Fatalf("upstream got %q, want the real value", got.Header.Get("Authorization"))
	}
	if got.URL.Path != "/repos/o/r/issues" || got.URL.RawQuery != query {
		t.Fatalf("upstream got %s?%s, want the path and query %q unchanged", got.URL.Path, got.URL.RawQuery, query)
	}
}

// A connection opened for one secret host carries requests for that host only. A request that names
// another host on it is refused before any upstream is asked, with or without the decoy.
func TestSecretBrokerRefusesAHostThatIsNotTheConnections(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	for name, header := range map[string]http.Header{
		"with the decoy": {"Authorization": {"Bearer " + testSecretDecoy}},
		"token-free":     {},
	} {
		request, err := http.NewRequest(http.MethodGet, "https://api.github.test/repos/o/r", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host, request.Header = "attacker.test", header
		response, err := f.client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusMisdirectedRequest || !strings.Contains(string(body), "this connection is for api.github.test") {
			t.Errorf("%s = %d %q; want 421 naming the connection's host", name, response.StatusCode, body)
		}
	}
	if f.count() != 0 {
		t.Fatalf("a request for another host reached the upstream %d times", f.count())
	}
	denials, _ := f.broker.events.Drain(64)
	if len(denials) != 2 || denials[0].Reason != "secret_broker_origin_refused" || denials[0].Name != "api.github.test" {
		t.Fatalf("refusal events = %+v", denials)
	}
}

// Each secret is held to its own lines: the decoy of one is refused on a request only another
// secret's lines approve, alone or beside that other secret's decoy.
func TestSecretBrokerRefusesASecretOnAnotherSecretsLine(t *testing.T) {
	f := newSecretFixtureOn(t, "api.github.test", mustLines(t, "GET https://api.github.test/repos/o/r/**"), nil, echoAuthorization,
		mustLines(t, "GET https://api.github.test/packages/**")...)
	response, body := f.do(t, http.MethodGet, "https://api.github.test/packages/left-pad", http.Header{"Authorization": {"Bearer " + testOtherDecoy}})
	if response.StatusCode != http.StatusOK || f.last(t).Header.Get("Authorization") != "Bearer "+testOtherValue {
		t.Fatalf("NPM_TOKEN on its own line = %d %q, upstream got %q", response.StatusCode, body, f.last(t).Header.Get("Authorization"))
	}
	for name, header := range map[string]http.Header{
		"alone":                 {"Authorization": {"Bearer " + testOtherDecoy}},
		"beside the line's own": {"Authorization": {"Bearer " + testSecretDecoy}, "X-Api-Key": {testOtherDecoy}},
	} {
		response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", header)
		if response.StatusCode != http.StatusForbidden || !strings.HasPrefix(body, "coop: NPM_TOKEN is not approved for GET https://api.github.test/repos/o/r.") ||
			!strings.Contains(body, "box.secrets.NPM_TOKEN") {
			t.Errorf("%s = %d %q; want a refusal naming NPM_TOKEN", name, response.StatusCode, body)
		}
	}
	if f.count() != 1 {
		t.Fatalf("the upstream was asked %d times, want only the approved request", f.count())
	}
}

// The broker never follows a redirect, so the real value goes only to the request the box made. The
// 3xx goes back to the box, which asks again through the broker if it follows it.
func TestSecretBrokerPassesARedirectBackWithoutFollowingIt(t *testing.T) {
	f := newSecretFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://api.github.test/repos/o/r/moved", http.StatusFound)
	})
	f.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, _ := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", http.Header{"Authorization": {"Bearer " + testSecretDecoy}})
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "https://api.github.test/repos/o/r/moved" {
		t.Fatalf("the box got %d to %q, want the upstream's 302", response.StatusCode, response.Header.Get("Location"))
	}
	if f.count() != 1 || f.last(t).URL.Path != "/repos/o/r" {
		t.Fatalf("the upstream was asked %d times, last for %s; want once, for the request the box made", f.count(), f.last(t).URL.Path)
	}
}

// Run the filtered guard and both sides of its TLS proxy locally. Only the
// repository and a single asset have GET grants, with no host-wide network rule.
func filteredBrokerClient(t *testing.T, upstream http.HandlerFunc) *http.Client {
	t.Helper()
	runCA, runKey, runPEM := newMarketplaceTestCA(t)
	var origins []NativeSecretOrigin
	var certificates []tls.Certificate
	upstreamCA, upstreamKey, _ := newMarketplaceTestCA(t)
	for _, host := range []string{"api.github.test", "assets.github.test"} {
		_, secretPEM, secretKey := newMarketplaceLeafCert(t, runCA, runKey, host)
		origins = append(origins, NativeSecretOrigin{Host: host, Certificate: secretPEM, Key: secretKey})
		cert, _, _ := newMarketplaceLeafCert(t, upstreamCA, upstreamKey, host)
		certificates = append(certificates, cert)
	}
	server := httptest.NewUnstartedServer(upstream)
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: certificates}
	server.StartTLS()
	t.Cleanup(server.Close)

	runID := strings.Repeat("e", 32)
	config := NativeRunConfig{Version: 1, RunID: runID,
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://api.github.test/repos/o/r/**", "GET https://assets.github.test/archive")}},
		SecretOrigins: origins}
	events := NewGuardEvents(nil)
	// testPolicy is a filtered policy with no general rule for either host.
	gateway := &GuardRuntime{guard: &Guard{policy: testPolicy(t), events: events}, native: &nativeRunRuntime{config: config, events: events,
		dial: map[string]func(context.Context, string, string) (net.Conn, error){},
		secretDial: func(_, _ string) func(context.Context, string, string) (net.Conn, error) {
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
		},
		read: func(_ context.Context, name string, value any) error {
			if name != NativeSecretsFile {
				return errors.New("no document " + name)
			}
			data, _ := json.Marshal(NativeSecretValues{Version: 1, RunID: runID, Values: map[string]string{"GH_TOKEN": testSecretValue}})
			return json.Unmarshal(data, value)
		}}}
	gateway.native.secretRoots = x509.NewCertPool()
	gateway.native.secretRoots.AddCert(upstreamCA)
	ordinary := gateway.attachNative(t.Context())
	t.Cleanup(ordinary.close) // registered first, so it runs after the runtime that serves it has stopped
	address := startNativeRunRuntime(t, gateway.native)
	proxy, _ := url.Parse("http://" + address)
	clientRoots := x509.NewCertPool()
	clientRoots.AppendCertsFromPEM(runPEM)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: clientRoots}}}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// A filtered gateway hands its policy to the secret broker. Without it the broker would treat the
// run as open and send a token-free request for any path of a secret host.
func TestGuardRuntimeGivesTheSecretBrokerItsRunPolicy(t *testing.T) {
	var asked atomic.Int32
	client := filteredBrokerClient(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = io.WriteString(w, "ok")
	})
	get := func(target string) (int, string) {
		t.Helper()
		response, err := client.Get(target)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	if status, body := get("https://api.github.test/user"); status != http.StatusForbidden || !strings.Contains(body, "GET https://api.github.test/user is not approved") || asked.Load() != 0 {
		t.Fatalf("a token-free request no line matches = %d %q, upstream asked %d times; want a refusal", status, body, asked.Load())
	}
	if status, body := get("https://api.github.test/repos/o/r"); status != http.StatusOK || asked.Load() != 1 {
		t.Fatalf("a token-free request a line matches = %d %q, upstream asked %d times; want it sent", status, body, asked.Load())
	}
}

func TestSecretBrokerForwardsTokenFreeRequestsByTheRunPolicy(t *testing.T) {
	for name, c := range map[string]struct {
		ordinary func(string, int) egress.Decision
		target   string
		reached  bool
	}{
		"open run, any path":         {nil, "https://api.github.test/user", true},
		"filtered, host not allowed": {func(string, int) egress.Decision { return egress.Decision{} }, "https://api.github.test/user", false},
		"filtered, host allowed":     {func(string, int) egress.Decision { return egress.Decision{Allowed: true} }, "https://api.github.test/user", true},
		"filtered, a line opens it":  {func(string, int) egress.Decision { return egress.Decision{} }, "https://api.github.test/repos/o/r", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSecretFixture(t, c.ordinary, echoAuthorization)
			response, body := f.do(t, http.MethodGet, c.target, nil)
			if reached := f.count() == 1; reached != c.reached {
				t.Fatalf("reached upstream = %v, want %v (status %d %q)", reached, c.reached, response.StatusCode, body)
			}
			if !c.reached && (response.StatusCode != http.StatusForbidden || !strings.Contains(body, "is not approved") || !strings.Contains(body, "network rule for api.github.test")) {
				t.Fatalf("refusal = %d %q", response.StatusCode, body)
			}
			if c.reached && f.last(t).Header.Get("Authorization") != "" {
				t.Fatal("a token-free request must stay token-free")
			}
		})
	}
}

func TestSecretBrokerScrubsEncodedAndStreamedResponses(t *testing.T) {
	f := newSecretFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://example.test/?token="+testSecretValue)
		if strings.HasSuffix(r.URL.Path, "/split") {
			half := len(testSecretValue) / 2
			_, _ = io.WriteString(w, "split "+testSecretValue[:half])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, testSecretValue[half:]+" end")
			return
		}
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			t.Errorf("the broker did not ask for gzip: %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, "zipped "+testSecretValue)
		_ = zw.Close()
	})
	auth := http.Header{"Authorization": {"Bearer " + testSecretDecoy}, "Accept-Encoding": {"br"}}
	response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", auth)
	if body != "zipped "+testSecretDecoy || response.Header.Get("Content-Encoding") != "" || strings.Contains(response.Header.Get("Location"), testSecretValue) {
		t.Fatalf("gzip body %q, encoding %q, location %q", body, response.Header.Get("Content-Encoding"), response.Header.Get("Location"))
	}
	if _, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r/split", auth); body != "split "+testSecretDecoy+" end" {
		t.Fatalf("streamed body %q", body)
	}
}

func TestSecretBrokerHandsOtherHostsToTheFallback(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	front := httptest.NewServer(f.broker)
	defer front.Close()
	for _, target := range []string{"api.other.test:443", "api.github.test:8443"} {
		conn, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		status, _ := bufio.NewReader(conn).ReadString('\n')
		_ = conn.Close()
		if !strings.Contains(status, "418") {
			t.Errorf("CONNECT %s answered %q; want the fallback's", target, status)
		}
	}
}

func TestSwapDecoysLeavesOtherTextAlone(t *testing.T) {
	secrets := []*runSecret{{name: "GH_TOKEN", decoy: testSecretDecoy, value: testSecretValue}}
	var pairs []scrubPair
	for _, value := range []string{"", "Bearer ghp_unrelated", "Basic " + base64.StdEncoding.EncodeToString([]byte("user:password")), "a b  c"} {
		if got := swapDecoys(value, secrets, true, &pairs); got != value {
			t.Errorf("swapDecoys(%q) = %q", value, got)
		}
	}
	if len(pairs) != 0 {
		t.Fatalf("nothing swapped, yet pairs = %q", pairs)
	}
	// Outside Authorization a base64 token is left encoded with the decoy: the broker must not hand
	// the box an encoded value no scrub would recognize.
	hidden := base64.StdEncoding.EncodeToString([]byte("x" + testSecretDecoy))
	if got := swapDecoys(hidden, secrets, false, &pairs); got != hidden {
		t.Fatalf("a base64 token outside Authorization was swapped: %q", got)
	}
	if holdsDecoy("Basic "+base64.StdEncoding.EncodeToString([]byte("user:password")), testSecretDecoy) {
		t.Fatal("a token without the decoy holds it")
	}
}

func TestScrubReaderReplacesAcrossEveryReadBoundary(t *testing.T) {
	secrets := []scrubPair{{with: []byte("DECOY-ONE"), needle: []byte("secret-one-value")}, {with: []byte("DECOY-TWO"), needle: []byte("secret-two-value")}}
	input := "a secret-one-value b secret-two-valu secret-two-value secret-one-valuesecret-one-value secret-one-val"
	want := "a DECOY-ONE b secret-two-valu DECOY-TWO DECOY-ONEDECOY-ONE secret-one-val"
	for name, source := range map[string]io.Reader{
		"whole":    strings.NewReader(input),
		"one byte": iotest.OneByteReader(strings.NewReader(input)),
		"half":     iotest.HalfReader(strings.NewReader(input)),
	} {
		got, err := io.ReadAll(newScrubReader(io.NopCloser(source), secrets))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestScrubReaderDoesNotHoldBackUnrelatedBytes(t *testing.T) {
	reader, writer := io.Pipe()
	scrub := newScrubReader(reader, []scrubPair{{with: []byte("D"), needle: []byte("secret-value")}})
	go func() { _, _ = writer.Write([]byte("event: one\n\nsec")) }()
	buffer := make([]byte, 64)
	n, err := scrub.Read(buffer)
	if err != nil || string(buffer[:n]) != "event: one\n\n" {
		t.Fatalf("first read %q, %v; want everything but the possible value", buffer[:n], err)
	}
	go func() { _, _ = writer.Write([]byte("ond\n")); _ = writer.Close() }()
	rest, _ := io.ReadAll(scrub)
	if string(rest) != "second\n" {
		t.Fatalf("rest %q", rest)
	}
}

func TestValidateNativeSecretsRefusesUnsafeConfig(t *testing.T) {
	good := func() NativeRunConfig {
		return NativeRunConfig{Secrets: []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://api.github.test/user")}},
			SecretOrigins: []NativeSecretOrigin{{Host: "api.github.test", Certificate: []byte("c"), Key: []byte("k")}}}
	}
	if err := validateNativeSecrets(good(), []string{"api.anthropic.com"}); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	for name, mutate := range map[string]func(*NativeRunConfig){
		"provider host":       func(c *NativeRunConfig) { c.SecretOrigins[0].Host = "api.anthropic.com" },
		"line without origin": func(c *NativeRunConfig) { c.Secrets[0].Lines = mustLines(t, "GET https://other.test/") },
		"bad decoy":           func(c *NativeRunConfig) { c.Secrets[0].Decoy = "plain" },
		"nested decoys": func(c *NativeRunConfig) {
			c.Secrets = append(c.Secrets, NativeSecretConfig{Name: "B", Decoy: testSecretDecoy + "x", Lines: c.Secrets[0].Lines})
		},
		"duplicate origin": func(c *NativeRunConfig) { c.SecretOrigins = append(c.SecretOrigins, c.SecretOrigins[0]) },
		"origins only":     func(c *NativeRunConfig) { c.Secrets = nil },
		"reserved name":    func(c *NativeRunConfig) { c.Secrets[0].Name = "COOP_TOKEN" },
	} {
		config := good()
		mutate(&config)
		if err := validateNativeSecrets(config, []string{"api.anthropic.com"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The run's proxy reads the secrets beside its config and puts their broker in its chain, beside a
// provider's: a box's CONNECT to a secret host reaches it, and the swapped value reaches upstream.
func TestNativeRuntimeServesSecretsBesideAProvider(t *testing.T) {
	runCA, runKey, runPEM := newMarketplaceTestCA(t)
	_, providerPEM, providerKey := newMarketplaceLeafCert(t, runCA, runKey, "example.com")
	_, secretPEM, secretKey := newMarketplaceLeafCert(t, runCA, runKey, "api.github.test")
	upstreamCA, upstreamKey, _ := newMarketplaceTestCA(t)
	upstreamCert, _, _ := newMarketplaceLeafCert(t, upstreamCA, upstreamKey, "api.github.test")
	seen := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{upstreamCert}}
	server.StartTLS()
	defer server.Close()

	runID := strings.Repeat("c", 32)
	binding := NativeBrokerBinding{RunID: runID, Provider: "codex", Account: "selected", Epoch: 7}
	config := NativeRunConfig{Version: 1, RunID: runID,
		Accounts: []NativeAccountConfig{{Binding: binding, Origins: []NativeOriginConfig{{Host: "example.com", Certificate: providerPEM, Key: providerKey,
			Requests: []NativeBrokerRequestLine{{Method: http.MethodGet, Path: "/http", Header: "Authorization", HeaderPrefix: "Bearer "}}}}}},
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://api.github.test/repos/o/r/**")}},
		SecretOrigins: []NativeSecretOrigin{{Host: "api.github.test", Certificate: secretPEM, Key: secretKey}}}
	if err := validateNativeRunConfig(config, runID, []string{"example.com"}); err != nil {
		t.Fatalf("a provider plus secrets is a valid run: %v", err)
	}
	documents := map[string]any{
		"codex.json":      NativeAccessSnapshot{Binding: binding, Revision: 1, Expires: time.Now().Add(time.Hour), Credential: "provider-access"},
		NativeSecretsFile: NativeSecretValues{Version: 1, RunID: runID, Values: map[string]string{"GH_TOKEN": testSecretValue}},
	}
	runtime := &nativeRunRuntime{config: config, fallback: http.NotFoundHandler(),
		dial: map[string]func(context.Context, string, string) (net.Conn, error){"example.com": func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("no provider upstream in this test")
		}},
		secretDial: func(_, _ string) func(context.Context, string, string) (net.Conn, error) {
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
		},
		read: func(_ context.Context, name string, value any) error {
			document, ok := documents[name]
			if !ok {
				return errors.New("no document " + name)
			}
			data, _ := json.Marshal(document)
			return json.Unmarshal(data, value)
		}}
	runtime.secretRoots = x509.NewCertPool()
	runtime.secretRoots.AddCert(upstreamCA)
	address := startNativeRunRuntime(t, runtime)
	proxy, _ := url.Parse("http://" + address)
	clientRoots := x509.NewCertPool()
	clientRoots.AppendCertsFromPEM(runPEM)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: clientRoots}}}
	defer client.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, "https://api.github.test/repos/o/r", nil)
	request.Header.Set("Authorization", "Bearer "+testSecretDecoy)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if got := <-seen; response.StatusCode != http.StatusOK || got != "Bearer "+testSecretValue {
		t.Fatalf("status %d, upstream saw %q", response.StatusCode, got)
	}
}

func TestNativeRunConfigAcceptsSecretsWithoutAnAccount(t *testing.T) {
	runID := strings.Repeat("d", 32)
	config := NativeRunConfig{Version: 1, RunID: runID,
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://api.github.test/user")}},
		SecretOrigins: []NativeSecretOrigin{{Host: "api.github.test", Certificate: []byte("c"), Key: []byte("k")}}}
	if err := validateNativeRunConfig(config, runID, []string{}); err != nil {
		t.Fatalf("a secrets-only run was refused: %v", err)
	}
	if err := validateNativeRunConfig(config, runID, []string{"example.com"}); err == nil {
		t.Fatal("a run whose launch names provider origins its config lacks was accepted")
	}
	config.Secrets, config.SecretOrigins = nil, nil
	if err := validateNativeRunConfig(config, runID, []string{}); err == nil {
		t.Fatal("a run with neither an account nor a secret was accepted")
	}
}

func TestSecretBrokerScrubsAnEchoOfTheTokenItEncoded(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	sent := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testSecretDecoy))
	response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", http.Header{"Authorization": {sent}})
	if response.StatusCode != http.StatusOK || body != "you sent "+sent || response.Header.Get("X-Seen") != sent {
		t.Fatalf("the echo of a re-encoded token came back as %q (header %q); want what the box sent", body, response.Header.Get("X-Seen"))
	}
	hidden := base64.StdEncoding.EncodeToString([]byte("x" + testSecretDecoy))
	if _, _ = f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", http.Header{"X-Junk": {hidden}}); f.last(t).Header.Get("X-Junk") != hidden {
		t.Fatalf("a base64 token in another header was re-encoded with the value: %q", f.last(t).Header.Get("X-Junk"))
	}
}

func TestSecretBrokerClosesTheResponseChannelsTheScrubCannotRead(t *testing.T) {
	f := newSecretFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/brotli"):
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, "compressed")
		case strings.HasSuffix(r.URL.Path, "/trailer"):
			w.Header().Set("Trailer", "X-Echo")
			_, _ = io.WriteString(w, "body")
			w.Header().Set("X-Echo", r.Header.Get("Authorization"))
		default:
			w.Header().Set("X-Range", r.Header.Get("Range")+"|"+r.Header.Get("If-Range"))
			w.Header().Set("X-Override", r.Header.Get("X-Http-Method-Override")+"|"+r.Header.Get("X-Original-Url"))
			_, _ = io.WriteString(w, "ok")
		}
	})
	auth := func(extra ...string) http.Header {
		header := http.Header{"Authorization": {"Bearer " + testSecretDecoy}}
		for i := 0; i < len(extra); i += 2 {
			header.Set(extra[i], extra[i+1])
		}
		return header
	}
	response, _ := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", auth("Range", "bytes=0-3", "If-Range", "x",
		"X-HTTP-Method-Override", "DELETE", "X-Original-URL", "/admin"))
	if got := response.Header.Get("X-Range"); got != "|" {
		t.Errorf("a range reached the upstream: %q", got)
	}
	if got := response.Header.Get("X-Override"); got != "|" {
		t.Errorf("a method or path override reached the upstream: %q", got)
	}
	if response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r/brotli", auth()); response.StatusCode != http.StatusBadGateway || !strings.Contains(body, "compressed response") {
		t.Errorf("an unasked-for encoding = %d %q; want a refusal", response.StatusCode, body)
	}
	response, _ = f.do(t, http.MethodGet, "https://api.github.test/repos/o/r/trailer", auth())
	if got := response.Trailer.Get("X-Echo"); got != "Bearer "+testSecretDecoy {
		t.Errorf("trailer = %q; want the decoy", got)
	}
	before := f.count()
	for name, header := range map[string]http.Header{
		"upgrade": auth("Upgrade", "websocket", "Connection", "Upgrade"),
	} {
		response, body := f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", header)
		if response.StatusCode != http.StatusForbidden || !strings.Contains(body, "upgraded connection") {
			t.Errorf("%s = %d %q; want a refusal", name, response.StatusCode, body)
		}
	}
	if response, body := f.do(t, http.MethodPost, "https://api.github.test/graphql?_method=DELETE", auth()); response.StatusCode != http.StatusForbidden || !strings.Contains(body, "_method") {
		t.Errorf("_method = %d %q; want a refusal", response.StatusCode, body)
	}
	if f.count() != before {
		t.Fatal("a refused request reached the upstream")
	}
	// Each refusal keeps its own reason: "box.secrets does not list it" would send the reader to add a
	// line that changes nothing.
	denials, _ := f.broker.events.Drain(64)
	var reasons []string
	for _, denial := range denials {
		reasons = append(reasons, denial.Reason)
	}
	if n := len(reasons); n < 2 || reasons[n-2] != "secret_upgrade_refused" || reasons[n-1] != "secret_method_override_refused" {
		t.Errorf("refusal reasons = %q", reasons)
	}
}

func TestControllerLeasesOnlyNamesASecretOriginCovers(t *testing.T) {
	clock := testBootClock()
	policy := testPolicy(t)
	c, err := NewController(Identity{Clock: clock.Domain(), RunID: strings.Repeat("a", 32), Epoch: strings.Repeat("b", 32), PolicyFingerprint: policy.Fingerprint},
		1000, policy, nil, nil, nil, nil, netip.Addr{}, nil, clock, func(context.Context, string) error { return nil })
	if err != nil || c.Initialize(context.Background(), netip.MustParseAddr("1.1.1.1")) != nil {
		t.Fatal("controller setup", err)
	}
	c.secretOrigins = []string{"api.github.com", "*.uploads.test"}
	now := testBootNow()
	c.now = func() BootInstant { return now }
	for name, c2 := range map[string]struct {
		host string
		port int
		ok   bool
	}{
		"exact":         {"api.github.com", 443, true},
		"one label":     {"a.uploads.test", 443, true},
		"two labels":    {"a.b.uploads.test", 443, false},
		"bare wildcard": {"uploads.test", 443, false},
		"other port":    {"api.github.com", 8443, false},
		"other host":    {"github.com", 443, false},
	} {
		lease := Lease{Name: c2.host, Peer: netip.MustParseAddr("93.184.216.34"), Port: c2.port, Expires: now.Add(time.Minute)}
		if _, err := c.AdmitBroker(context.Background(), lease); (err == nil) != c2.ok {
			t.Errorf("%s: AdmitBroker = %v, want admitted %v", name, err, c2.ok)
		}
	}
}

func TestLaunchConfigValidatesSecretOrigins(t *testing.T) {
	base := testLaunch(t)
	for name, c := range map[string]struct {
		mutate func(*LaunchConfig)
		ok     bool
	}{
		"patterns":               {func(c *LaunchConfig) { c.SecretOrigins = []string{"api.github.com", "*.github.com"} }, true},
		"duplicate":              {func(c *LaunchConfig) { c.SecretOrigins = []string{"api.github.com", "api.github.com"} }, false},
		"not normalized":         {func(c *LaunchConfig) { c.SecretOrigins = []string{"API.github.com"} }, false},
		"public suffix wildcard": {func(c *LaunchConfig) { c.SecretOrigins = []string{"*.com"} }, false},
		// The launch list mixes sign-in and download hosts; the guard's run config decides overlap.
		"shares a native origin": {func(c *LaunchConfig) {
			c.NativeOrigins, c.SecretOrigins = []string{"github.com"}, []string{"github.com"}
		}, true},
		"serves the broker port": {func(c *LaunchConfig) { c.SecretOrigins, c.Serve = []string{"api.github.com"}, []int{15445} }, false},
	} {
		config := base
		c.mutate(&config)
		if err := config.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: Validate = %v, want valid %v", name, err, c.ok)
		}
	}
}

// The broker writes each secret's uses and refusals for the host, and a final count at close.
func TestSecretBrokerWritesItsUsageForTheHost(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	dir := t.TempDir()
	f.broker.trackUsage(strings.Repeat("a", 32), dir)
	auth := http.Header{"Authorization": {"Bearer " + testSecretDecoy}}
	for range 3 {
		f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", auth)
	}
	f.do(t, http.MethodPost, "https://api.github.test/gists", auth)
	f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", nil) // no decoy: not a use
	_ = f.broker.Close()
	data, err := os.ReadFile(filepath.Join(dir, NativeUsageFile))
	if err != nil {
		t.Fatal(err)
	}
	var usage NativeSecretUsage
	if err := json.Unmarshal(data, &usage); err != nil {
		t.Fatal(err)
	}
	got := usage.Secrets["GH_TOKEN"]
	if usage.RunID != strings.Repeat("a", 32) || got.Uses != 3 || got.Refused != 1 || got.LastUse.IsZero() || got.LastRefused.IsZero() {
		t.Fatalf("usage = %+v", usage)
	}
	if strings.Contains(string(data), testSecretValue) || strings.Contains(string(data), testSecretDecoy) {
		t.Fatal("the usage file must hold counts only")
	}
}

// The host reads the counts as its own user, so the broker leaves the file readable; it holds counts
// only.
func TestSecretBrokerUsageFileIsReadableByTheHost(t *testing.T) {
	f := newSecretFixture(t, nil, echoAuthorization)
	dir := t.TempDir()
	f.broker.trackUsage(strings.Repeat("a", 32), dir)
	f.do(t, http.MethodGet, "https://api.github.test/repos/o/r", http.Header{"Authorization": {"Bearer " + testSecretDecoy}})
	_ = f.broker.Close()
	info, err := os.Stat(filepath.Join(dir, NativeUsageFile))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("usage file = %v, %v; want mode 0644", info, err)
	}
}

// fakeNameServer answers every A query with answer, on a loopback UDP port.
func fakeNameServer(t *testing.T, answers ...string) uint16 {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, peer, err := conn.ReadFrom(buffer)
			if err != nil {
				return
			}
			var query dnsmessage.Message
			if query.Unpack(buffer[:n]) != nil || len(query.Questions) != 1 {
				continue
			}
			response := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true}, Questions: query.Questions}
			for _, answer := range answers {
				response.Answers = append(response.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: query.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: netip.MustParseAddr(answer).As4()}})
			}
			data, _ := response.Pack()
			_, _ = conn.WriteTo(data, peer)
		}
	}()
	return uint16(conn.LocalAddr().(*net.UDPAddr).Port)
}

// The open broker resolves its upstream by DNS alone: the namespace's /etc/hosts pins the name to the
// broker itself, and a loopback answer is never one to dial.
func TestLookupSkippingHostsAsksTheNameServer(t *testing.T) {
	old := dnsPort
	t.Cleanup(func() { dnsPort = old })
	dnsPort = fakeNameServer(t, "127.0.0.1", "93.184.216.34")
	conf := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(conf, []byte("search example\nnameserver 127.0.0.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := lookupSkippingHosts(t.Context(), conf, "api.github.test")
	if err != nil || len(got) != 1 || got[0] != netip.MustParseAddr("93.184.216.34") {
		t.Fatalf("lookup = %v, %v", got, err)
	}
	if _, err := lookupSkippingHosts(t.Context(), filepath.Join(t.TempDir(), "missing"), "api.github.test"); err == nil {
		t.Fatal("no name server must fail")
	}
}

// A client that ignores HTTPS_PROXY reaches a pinned host over plain TLS to the broker's local
// address and gets the same swap.
func TestNativeRuntimeAnswersPinnedHostsWithoutTheProxy(t *testing.T) {
	runCA, runKey, runPEM := newMarketplaceTestCA(t)
	_, secretPEM, secretKey := newMarketplaceLeafCert(t, runCA, runKey, "api.github.test")
	upstreamCA, upstreamKey, _ := newMarketplaceTestCA(t)
	upstreamCert, _, _ := newMarketplaceLeafCert(t, upstreamCA, upstreamKey, "api.github.test")
	seen := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{upstreamCert}}
	server.StartTLS()
	defer server.Close()
	runID := strings.Repeat("e", 32)
	config := NativeRunConfig{Version: 1, RunID: runID, SecretPins: []string{"api.github.test"},
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://api.github.test/user")}},
		SecretOrigins: []NativeSecretOrigin{{Host: "api.github.test", Certificate: secretPEM, Key: secretKey}}}
	if err := validateNativeRunConfig(config, runID, []string{}); err != nil {
		t.Fatal(err)
	}
	var direct string
	runtime := &nativeRunRuntime{config: config, fallback: http.NotFoundHandler(), dial: map[string]func(context.Context, string, string) (net.Conn, error){},
		secretDial: func(_, _ string) func(context.Context, string, string) (net.Conn, error) {
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
		},
		secretListen: func() (net.Listener, error) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err == nil {
				direct = listener.Addr().String()
			}
			return listener, err
		},
		read: func(_ context.Context, name string, value any) error {
			data, _ := json.Marshal(NativeSecretValues{Version: 1, RunID: runID, Values: map[string]string{"GH_TOKEN": testSecretValue}})
			return json.Unmarshal(data, value)
		}}
	runtime.secretRoots = x509.NewCertPool()
	runtime.secretRoots.AddCert(upstreamCA)
	startNativeRunRuntime(t, runtime)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(runPEM)
	client := &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "api.github.test"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, direct)
		}}}
	defer client.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, "https://api.github.test/user", nil)
	request.Header.Set("Authorization", "Bearer "+testSecretDecoy)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if got := <-seen; got != "Bearer "+testSecretValue {
		t.Fatalf("upstream saw %q", got)
	}
	if err := validateNativeRunConfig(NativeRunConfig{Version: 1, RunID: runID, SecretPins: []string{"*.github.test"}, Secrets: config.Secrets, SecretOrigins: config.SecretOrigins}, runID, []string{}); err == nil {
		t.Fatal("a wildcard pin was accepted")
	}
}

func TestOwnAddressNeverDialsThisNamespace(t *testing.T) {
	for address, want := range map[string]bool{"127.0.0.1": true, "0.0.0.0": true, "93.184.216.34": false} {
		if got := ownAddress(netip.MustParseAddr(address)); got != want {
			t.Errorf("ownAddress(%s) = %v, want %v", address, got, want)
		}
	}
	local, _ := net.InterfaceAddrs()
	for _, item := range local {
		if prefix, err := netip.ParsePrefix(item.String()); err == nil && prefix.Addr().Is4() && !ownAddress(prefix.Addr()) {
			t.Errorf("an interface address %s was dialable", prefix.Addr())
		}
	}
}

// A secret may share a host that is only a download upstream, reached through a rewritten local URL,
// but never one a sign-in broker answers CONNECT for.
func TestNativeRunConfigSeparatesDownloadHostsFromSignInHosts(t *testing.T) {
	runID := strings.Repeat("f", 32)
	binding := NativeBrokerBinding{RunID: runID, Provider: "codex", Account: "selected", Epoch: 7}
	config := NativeRunConfig{Version: 1, RunID: runID,
		Accounts: []NativeAccountConfig{{Binding: binding, Origins: []NativeOriginConfig{{Host: "chatgpt.com", Certificate: []byte("c"), Key: []byte("k"),
			Requests: []NativeBrokerRequestLine{{Method: http.MethodGet, Path: "/http", Header: "Authorization", HeaderPrefix: "Bearer "}}}}}},
		Downloads: []CredentialBrokerRoute{{Name: "plugins", Kind: CredentialBrokerDownload, Upstream: "github.com", Port: 443,
			Allow: []BrokerRequestLine{{Method: http.MethodGet, Path: "/openai/plugins.git/info/refs"}}}},
		Secrets:       []NativeSecretConfig{{Name: "GH_TOKEN", Decoy: testSecretDecoy, Lines: mustLines(t, "GET https://github.com/acme/app.git/info/refs")}},
		SecretOrigins: []NativeSecretOrigin{{Host: "github.com", Certificate: []byte("c"), Key: []byte("k")}}}
	if err := validateNativeRunConfig(config, runID, []string{"chatgpt.com", "github.com"}); err != nil {
		t.Fatalf("a secret beside a download upstream was refused: %v", err)
	}
	config.Secrets[0].Lines = mustLines(t, "GET https://chatgpt.com/backend-api/x")
	config.SecretOrigins[0].Host = "chatgpt.com"
	if err := validateNativeRunConfig(config, runID, []string{"chatgpt.com", "github.com"}); err == nil {
		t.Fatal("a secret on a sign-in host was accepted")
	}
}

func TestFilteredBrokerChecksEachHTTP2Authority(t *testing.T) {
	var upstream atomic.Int32
	client := filteredBrokerClient(t, func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		if r.ProtoMajor != 2 || r.Host != "api.github.test" || r.Header.Get("Authorization") != "Bearer "+testSecretValue {
			t.Error("unexpected upstream protocol, host or authorization")
		}
		w.WriteHeader(http.StatusOK)
	})
	client.Transport.(*http.Transport).ForceAttemptHTTP2 = true
	client.Timeout = 10 * time.Second
	// Both hosts have a grant. A grant on the other host does not
	// change the authority of an existing connection.
	for _, tc := range []struct {
		host   string
		status int
		calls  int32
	}{
		{"api.github.test", http.StatusOK, 1},
		{"assets.github.test", http.StatusMisdirectedRequest, 1},
		{"api.github.test", http.StatusOK, 2},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.github.test/repos/o/r", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		req.Header.Set("Authorization", "Bearer "+testSecretDecoy)
		r, _ := nativeResponse(t, client, req)
		if r.ProtoMajor != 2 || r.StatusCode != tc.status || upstream.Load() != tc.calls {
			t.Fatalf("%s got %s status %d after %d upstream calls", tc.host, r.Proto, r.StatusCode, upstream.Load())
		}
	}
}

// Follow redirects in the client so each hop passes through the run's
// actual broker. Check both the delivered download and which paths the
// upstream saw. The denied destination must never receive a request.
func TestFilteredBrokerChecksEveryDownloadRedirect(t *testing.T) {
	const repo = "/repos/o/r"
	const origin = "https://api.github.test"
	const unlisted = "https://unlisted.test/archive"
	for _, tc := range []struct {
		name, final      string
		status, requests int
	}{
		{"approved", origin + repo + "/archive", http.StatusOK, 3},
		{"outside approval", origin + "/other/archive", http.StatusForbidden, 2},
		{"asset host", "https://assets.github.test/archive", http.StatusOK, 3},
		{"unapproved asset", "https://assets.github.test/other", http.StatusForbidden, 2},
		{"unlisted host", unlisted, http.StatusForbidden, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			client := filteredBrokerClient(t, func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				wantAuth := "Bearer " + testSecretValue
				if r.Host == "assets.github.test" {
					// The client drops authorization on a cross-origin redirect.
					// A download must still work without adding any credentials.
					wantAuth = ""
				}
				if r.ProtoMajor != 2 || r.Header.Get("Authorization") != wantAuth {
					t.Error("unexpected protocol or authorization for this destination")
				}
				switch "https://" + r.Host + r.URL.Path {
				case origin + repo + "/start":
					http.Redirect(w, r, repo+"/download", http.StatusFound)
				case origin + repo + "/download":
					http.Redirect(w, r, tc.final, http.StatusTemporaryRedirect)
				case origin + repo + "/archive", "https://assets.github.test/archive":
					_, _ = io.WriteString(w, "part ")
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, "two")
				default:
					t.Error("received a request outside the grant")
					w.WriteHeader(http.StatusNotFound)
				}
			})
			transport := client.Transport.(*http.Transport)
			transport.ForceAttemptHTTP2 = true
			var refused atomic.Bool
			transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, request *http.Request, response *http.Response) error {
				if request.Host == "unlisted.test:443" && response.StatusCode == http.StatusForbidden {
					refused.Store(true)
				}
				return nil
			}
			client.Timeout = 10 * time.Second
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+repo+"/start", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+testSecretDecoy)
			r, err := client.Do(req)
			if tc.final == unlisted {
				// An unlisted origin fails at CONNECT, before a third HTTP request.
				if r != nil {
					r.Body.Close()
				}
				if err == nil || !refused.Load() || int(asked.Load()) != tc.requests {
					t.Fatalf("expected a refused CONNECT after two requests, got %d requests and %v", asked.Load(), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			body, err := io.ReadAll(r.Body)
			if err != nil || r.StatusCode != tc.status || r.Request.URL.String() != tc.final || r.ProtoMajor != 2 || int(asked.Load()) != tc.requests {
				t.Fatalf("final %s, %s, status %d, received %d requests, read error %v", r.Request.URL.Path, r.Proto, r.StatusCode, asked.Load(), err)
			}
			if r.StatusCode == http.StatusOK && string(body) != "part two" {
				t.Error("approved download was incomplete")
			}
		})
	}
}

// An ordinary network grant for a registry and permission to use a token
// are independent. Use a local registry stand-in for downloads and publishing.
func TestSecretBrokerRegistryReadAndPublishPermissions(t *testing.T) {
	const registry = "https://packages.test"
	allow := func(host string, port int) egress.Decision {
		return egress.Decision{Allowed: host == "packages.test" && port == 443}
	}
	f := newSecretFixtureOn(t, "packages.test", mustLines(t, "GET "+registry+"/modules/**"), allow, echoAuthorization,
		mustLines(t, "GET "+registry+"/npm/**", "PUT "+registry+"/npm/team/package")...)
	for _, tc := range []struct {
		name, method, path, token string
		status                    int
	}{
		{"module proxy", "GET", "/modules/example.test/team/tool/@v/v1.0.0.zip", testSecretDecoy, 200},
		{"package archive", "GET", "/npm/team/package/-/package-1.0.0.tgz", testOtherDecoy, 200},
		{"public index", "GET", "/index", "", 200},
		// A host grant permits the request. The registry decides whether
		// to accept a write without credentials.
		{"host permission only", "PUT", "/npm/team/other", "", 200},
		{"approved publish", "PUT", "/npm/team/package", testOtherDecoy, 200},
		{"read grant only", "PUT", "/modules/example.test/team/tool", testSecretDecoy, 403},
		{"another package", "PUT", "/npm/team/other", testOtherDecoy, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			if tc.token != "" {
				header.Set("Authorization", "Bearer "+tc.token)
			}
			before := f.count()
			resp, _ := f.do(t, tc.method, registry+tc.path, header)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
			}
			if tc.status == http.StatusForbidden {
				if f.count() != before {
					t.Fatal("refused operation reached the registry")
				}
				return
			}
			want := map[string]string{testSecretDecoy: "Bearer " + testSecretValue, testOtherDecoy: "Bearer " + testOtherValue}
			last := f.last(t)
			if f.count() != before+1 || last.Method != tc.method || last.URL.Path != tc.path || last.Header.Get("Authorization") != want[tc.token] {
				t.Fatal("registry did not receive exactly the approved request")
			}
		})
	}
}

// A download through the broker is scrubbed byte by byte, so this bounds its speed.
func BenchmarkScrubReader(b *testing.B) {
	body := make([]byte, 16<<20)
	random := rand.New(rand.NewPCG(1, 2))
	for i := range body {
		body[i] = byte(random.Uint32())
	}
	pairs := []scrubPair{{needle: []byte("ghp_0123456789abcdefghijklmnopqrstuvwxyz"), with: []byte("coop-decoy")},
		{needle: []byte("Z2hwXzAxMjM0NTY3ODlhYmNkZWZnaGlqa2xtbm9w"), with: []byte("coop-decoy-base64")}}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if n, err := io.Copy(io.Discard, struct{ io.Reader }{newScrubReader(io.NopCloser(bytes.NewReader(body)), pairs)}); err != nil || n != int64(len(body)) {
			b.Fatal(n, err)
		}
	}
}
