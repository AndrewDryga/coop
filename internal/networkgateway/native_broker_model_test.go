package networkgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// An account bound to its own models serves only them: the trusted hop reads the body's model,
// sends the server the exact ID for an alias, and refuses every other body without one upstream
// request. The background title request an editor adapter sends names a model of its own choice,
// so it is refused the same way.
func TestNativeBrokerServesOnlyTheAccountsModels(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	f := newNativeTransportFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization")+" "+string(body))
		mu.Unlock()
		_, _ = io.WriteString(w, "served")
	}), func(origin *NativeBrokerOrigin) {
		origin.AccountHeaders = nil
		origin.Requests = []NativeBrokerRequestLine{{Method: http.MethodPost, Path: "/v1/responses",
			Header: "Authorization", HeaderPrefix: "Bearer ", ClientHeader: "Authorization", ClientPrefix: "Bearer ", ClientMarker: "public-selector",
			Models: map[string]string{"coder": "org/coder:8b", "mini": "mini"}}}
	})
	post := func(body string) (int, string) {
		request, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer public-selector")
		response, text := nativeResponse(t, f.client, request)
		return response.StatusCode, text
	}
	for _, c := range []struct{ body, model string }{
		{`{"model":"coder","input":[{"role":"user","content":"a < b"}],"stream":true}`, "org/coder:8b"},
		{`{"input":[],"model":"org/coder:8b"}`, "org/coder:8b"},
		{`{"model":"mini"}`, "mini"},
	} {
		before := f.forwarded.Load()
		if status, text := post(c.body); status != http.StatusOK || text != "served" || f.forwarded.Load() != before+1 {
			t.Fatalf("%s = %d %q", c.body, status, text)
		}
		mu.Lock()
		last := seen[len(seen)-1]
		mu.Unlock()
		sent, credentialed := strings.CutPrefix(last, "Bearer private-access-one ")
		var got, want map[string]json.RawMessage
		if json.Unmarshal([]byte(sent), &got) != nil || json.Unmarshal([]byte(c.body), &want) != nil {
			t.Fatalf("forwarded body is not JSON: %s", sent)
		}
		var model string
		_ = json.Unmarshal(got["model"], &model)
		if !credentialed || model != c.model || len(got) != len(want) {
			t.Errorf("%s forwarded as %q", c.body, last)
		}
		for key, value := range want {
			if key != "model" && !bytes.Equal(bytes.TrimSpace(got[key]), bytes.TrimSpace(value)) {
				// Marshalling a key may escape it; the value bytes pass through untouched.
				t.Errorf("%s: %s forwarded as %s", c.body, key, got[key])
			}
		}
	}
	for _, body := range []string{
		`{"model":"gpt-5.6-luna","input":[]}`,        // a model the client picked by itself
		`{"input":[]}`,                               // no model
		`{"model":"coder","model":"gpt-5.6"}`,        // two models: servers disagree on which one counts
		`{"model":"gpt-5.6","model":"coder"}`,        //
		`{"Model":"coder"}`,                          // a spelling a lenient server would also read
		`{"model":"coder","MODEL":"gpt-5.6"}`,        //
		`{"model":["coder"]}`,                        // not a string
		`{"model":""}`,                               //
		`{"model":"coder"} {"model":"gpt-5.6"}`,      // a second document
		`[{"model":"coder"}]`,                        // not an object
		`{"model":"coder"`,                           // cut short
		`{"metadata":{"model":"coder"},"model":"x"}`, // a nested model does not count
		`model=coder`,                                // not JSON
		``,
	} {
		before := f.forwarded.Load()
		if status, text := post(body); status != http.StatusForbidden || f.forwarded.Load() != before {
			t.Errorf("%q = %d %q, forwarded %d; want a refusal with no upstream request", body, status, text, f.forwarded.Load()-before)
		}
	}
	// Without the run's marker the route is refused before the body is read.
	request, _ := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", strings.NewReader(`{"model":"coder"}`))
	before := f.forwarded.Load()
	if response, _ := nativeResponse(t, f.client, request); response.StatusCode != http.StatusForbidden || f.forwarded.Load() != before {
		t.Errorf("a request without the marker = %d", response.StatusCode)
	}
	// Every other request line on the origin is refused: the model list, an admin path, a GET.
	for _, target := range []struct{ method, path string }{{http.MethodGet, "/v1/models"}, {http.MethodGet, "/v1/responses"},
		{http.MethodPost, "/v1/chat/completions"}, {http.MethodPost, "/api/pull"}, {http.MethodDelete, "/api/delete"}, {http.MethodPost, "/v1/responses/compact"}} {
		request, _ := http.NewRequest(target.method, "https://example.com"+target.path, strings.NewReader(`{"model":"coder"}`))
		request.Header.Set("Authorization", "Bearer public-selector")
		before := f.forwarded.Load()
		if response, _ := nativeResponse(t, f.client, request); response.StatusCode != http.StatusForbidden || f.forwarded.Load() != before {
			t.Errorf("%s %s = %d, forwarded %d", target.method, target.path, response.StatusCode, f.forwarded.Load()-before)
		}
	}
}

func TestNativeBrokerModelLineShape(t *testing.T) {
	base := NativeBrokerRequestLine{Method: http.MethodPost, Path: "/v1/responses", Header: "Authorization", HeaderPrefix: "Bearer ",
		ClientHeader: "Authorization", ClientPrefix: "Bearer ", ClientMarker: "m", Models: map[string]string{"a": "b"}}
	if !base.valid() {
		t.Fatal("the model line is refused")
	}
	for name, change := range map[string]func(*NativeBrokerRequestLine){
		"GET":             func(l *NativeBrokerRequestLine) { l.Method = http.MethodGet },
		"credential free": func(l *NativeBrokerRequestLine) { l.CredentialFree = true },
		"no marker":       func(l *NativeBrokerRequestLine) { l.ClientMarker = "" },
		"empty model":     func(l *NativeBrokerRequestLine) { l.Models = map[string]string{"a": ""} },
		"empty alias":     func(l *NativeBrokerRequestLine) { l.Models = map[string]string{"": "b"} },
		"newline":         func(l *NativeBrokerRequestLine) { l.Models = map[string]string{"a": "b\nc"} },
	} {
		line := base
		change(&line)
		if line.valid() {
			t.Errorf("%s: line accepted", name)
		}
	}
}

// A request for the host's own inference server leaves the trusted hop over the relay, not the
// network: the method and path the line matched, two content headers and the body. The credential
// the hop would add for a provider, and every header the box sent, stay behind.
func TestNativeBrokerSendsLocalInferenceOverTheRelay(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var names []string
		for name := range r.Header {
			names = append(names, name)
		}
		slices.Sort(names)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.RequestURI+" host="+r.Host+" headers="+strings.Join(names, ",")+" body="+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: local\n\n")
	}))
	defer relay.Close()
	f := newNativeTransportFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a local request reached the network upstream")
	}), func(origin *NativeBrokerOrigin) {
		origin.AccountHeaders = nil
		origin.Relay = &nativeLocalTransport{dial: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(relay.URL, "http://"))
		}}
		origin.Requests = []NativeBrokerRequestLine{{Method: http.MethodPost, Path: "/v1/responses",
			Header: "Authorization", HeaderPrefix: "Bearer ", ClientHeader: "Authorization", ClientPrefix: "Bearer ", ClientMarker: "public-selector",
			Models: map[string]string{"qwen": "qwen3:8b"}}}
	})
	request, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", strings.NewReader(`{"model":"qwen","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer public-selector")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Cookie", "a=b")
	request.Header.Set("X-Forwarded-Host", "127.0.0.1:22")
	response, text := nativeResponse(t, f.client, request)
	if response.StatusCode != http.StatusOK || text != "data: local\n\n" || f.forwarded.Load() != 0 {
		t.Fatalf("local request = %d %q, network requests %d", response.StatusCode, text, f.forwarded.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	want := `POST /v1/responses host=localhost headers=Connection,Content-Length,Content-Type,User-Agent body={"model":"qwen3:8b","stream":true}`
	if len(seen) != 1 || seen[0] != want {
		t.Errorf("the relay received %q, want %q", seen, want)
	}
}
