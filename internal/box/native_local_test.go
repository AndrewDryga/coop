package box

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

type localInferenceFixture struct {
	listener *appleListener
	hits     atomic.Int64
	mu       sync.Mutex
	seen     []string
	other    atomic.Int64 // requests that reached a server the relay must never reach
}

func newLocalInferenceFixture(t *testing.T, key string, upstream http.HandlerFunc) *localInferenceFixture {
	t.Helper()
	f := &localInferenceFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.RequestURI+" host="+r.Host+" auth="+r.Header.Get("Authorization")+" cookie="+r.Header.Get("Cookie")+
			" type="+r.Header.Get("Content-Type")+" body="+string(body))
		f.mu.Unlock()
		upstream(w, r)
	}))
	t.Cleanup(server.Close)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { f.other.Add(1) }))
	t.Cleanup(other.Close)
	old := localInferenceDial
	localInferenceDial = func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(server.URL, "http://"))
	}
	t.Cleanup(func() { localInferenceDial = old })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	f.listener = serveLocalInference(ctx, localInferenceHandler(ctx, key))
	return f
}

// raw writes one request exactly as given and returns the status line and the whole answer.
func (f *localInferenceFixture) raw(t *testing.T, request string) (string, string) {
	t.Helper()
	conn, err := f.listener.dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(wait.Deadline))
	go func() { _, _ = io.WriteString(conn, request) }()
	reader := bufio.NewReader(conn)
	status, _ := reader.ReadString('\n')
	rest, _ := io.ReadAll(reader)
	return strings.TrimSpace(status), string(rest)
}

func localRequest(method, target, host, extra, body string) string {
	return method + " " + target + " HTTP/1.1\r\nHost: " + host + "\r\nContent-Type: application/json\r\nConnection: close\r\n" + extra +
		"Content-Length: " + itoa(len(body)) + "\r\n\r\n" + body
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for ; n > 0; n /= 10 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
	}
	return string(digits)
}

// The host end of the relay is no general way to this computer: it serves the Responses call and
// nothing else, the request cannot name where it goes, and the key is the account's own, set here.
func TestLocalInferenceRelayServesOnlyResponses(t *testing.T) {
	f := newLocalInferenceFixture(t, "own-key", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "session=1")
		w.Header().Set("Location", "http://169.254.169.254/")
		_, _ = io.WriteString(w, "data: served\n\n")
	})
	status, answer := f.raw(t, localRequest("POST", "/v1/responses", "localhost", "Authorization: Bearer from-the-box\r\nCookie: a=b\r\nX-Forwarded-Host: 127.0.0.1:22\r\n", `{"model":"qwen3:8b"}`))
	if !strings.Contains(status, "200") || !strings.Contains(answer, "data: served") || strings.Contains(answer, "Set-Cookie") || strings.Contains(answer, "Location") {
		t.Fatalf("served request = %q\n%s", status, answer)
	}
	f.mu.Lock()
	seen := strings.Join(f.seen, "\n")
	f.mu.Unlock()
	if want := `POST /v1/responses host=127.0.0.1:11434 auth=Bearer own-key cookie= type=application/json body={"model":"qwen3:8b"}`; seen != want {
		t.Errorf("the server received %q, want %q", seen, want)
	}
	for name, request := range map[string]string{
		"model list":           localRequest("GET", "/v1/models", "localhost", "", ""),
		"GET responses":        localRequest("GET", "/v1/responses", "localhost", "", ""),
		"pull a model":         localRequest("POST", "/api/pull", "localhost", "", `{"model":"x"}`),
		"delete a model":       localRequest("DELETE", "/api/delete", "localhost", "", `{"model":"x"}`),
		"chat completions":     localRequest("POST", "/v1/chat/completions", "localhost", "", `{}`),
		"path traversal":       localRequest("POST", "/v1/../api/tags", "localhost", "", `{}`),
		"traversal back":       localRequest("POST", "/api/../v1/responses", "localhost", "", `{}`),
		"double slash":         localRequest("POST", "//v1/responses", "localhost", "", `{}`),
		"escaped path":         localRequest("POST", "/v1/%72esponses", "localhost", "", `{}`),
		"escaped traversal":    localRequest("POST", "/v1/responses/%2e%2e/%2e%2e/api/tags", "localhost", "", `{}`),
		"trailing slash":       localRequest("POST", "/v1/responses/", "localhost", "", `{}`),
		"query":                localRequest("POST", "/v1/responses?x=1", "localhost", "", `{}`),
		"absolute URI":         localRequest("POST", "http://127.0.0.1:22/v1/responses", "localhost", "", `{}`),
		"absolute URI to self": localRequest("POST", "http://localhost/v1/responses", "localhost", "", `{}`),
		"another host":         localRequest("POST", "/v1/responses", "127.0.0.1:22", "", `{}`),
		"metadata host":        localRequest("POST", "/v1/responses", "169.254.169.254", "", `{}`),
		"upgrade":              localRequest("POST", "/v1/responses", "localhost", "Upgrade: websocket\r\n", `{}`),
		"connect":              "CONNECT 127.0.0.1:22 HTTP/1.1\r\nHost: 127.0.0.1:22\r\n\r\n",
	} {
		before := f.hits.Load()
		if status, answer := f.raw(t, request); strings.Contains(status, " 200") || f.hits.Load() != before {
			t.Errorf("%s: answered %q and reached the server %d times\n%s", name, status, f.hits.Load()-before, answer)
		}
	}
	if f.other.Load() != 0 {
		t.Errorf("another server was reached %d times", f.other.Load())
	}
}

// A redirect from the server is an error, never followed and never passed on; a server that is not
// there is an error too. Neither is a reason to try another server.
func TestLocalInferenceRelayFailsClosed(t *testing.T) {
	var elsewhere atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer target.Close()
	f := newLocalInferenceFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/responses", http.StatusTemporaryRedirect)
	})
	status, answer := f.raw(t, localRequest("POST", "/v1/responses", "localhost", "", `{"model":"m"}`))
	if !strings.Contains(status, "502") || strings.Contains(answer, "Location") || strings.Contains(answer, target.URL) || elsewhere.Load() != 0 {
		t.Errorf("redirect = %q, elsewhere %d\n%s", status, elsewhere.Load(), answer)
	}
	f.mu.Lock()
	if len(f.seen) != 1 || !strings.Contains(f.seen[0], "auth= ") {
		t.Errorf("a keyless account sent %q", f.seen)
	}
	f.mu.Unlock()

	localInferenceDial = func(context.Context) (net.Conn, error) { return nil, net.ErrClosed }
	status, answer = f.raw(t, localRequest("POST", "/v1/responses", "localhost", "", `{"model":"m"}`))
	if !strings.Contains(status, "502") || !strings.Contains(answer, "did not answer") {
		t.Errorf("an absent server = %q\n%s", status, answer)
	}
}

// The relay ends with its run: a stream in flight is cut and no new request is served.
func TestLocalInferenceRelayEndsWithTheRun(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	old := localInferenceDial
	localInferenceDial = func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(server.URL, "http://"))
	}
	defer func() { localInferenceDial = old }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listener := serveLocalInference(ctx, localInferenceHandler(ctx, ""))
	conn, err := listener.dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(wait.Deadline))
	go func() {
		_, _ = io.WriteString(conn, localRequest("POST", "/v1/responses", "localhost", "", `{"model":"m"}`))
	}()
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before its first event: %v", err)
		}
		if strings.Contains(line, "data: first") {
			break
		}
	}
	<-started
	cancel()
	_, _ = io.ReadAll(reader) // returns once the stream is cut; a clean end is the cut too
	if _, err := listener.dial(t.Context()); err == nil {
		t.Error("the relay took a connection after its run ended")
	}
}
