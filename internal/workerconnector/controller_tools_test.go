package workerconnector

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestControllerToolsStayOnWorkerOriginAndNeverFollowRedirects(t *testing.T) {
	const path = "/v1/state-tools/mcp"
	const body = `{"method":"tools/list"}`
	token := strings.Repeat("b", 64)
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.RequestURI() != path || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Content-Type") != "application/json" || string(data) != body {
			t.Error("unexpected controller request")
		}
		if n > 1 {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(202)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	raw := http.DefaultTransport.(*http.Transport).Clone()
	raw.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport, err := newHTTPTransport(server.URL, &http.Client{Transport: workerRoundTripper{raw}})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := server.URL + path
	for _, wrong := range []string{"https://other.invalid" + path, endpoint + "?x", endpoint + "/", server.URL + "/other"} {
		if _, err := transport.ForwardControllerTools(t.Context(), wrong, token, []byte(body)); err == nil {
			t.Fatal("admitted another endpoint")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("forwarded despite endpoint mismatch")
	}
	resp, err := transport.ForwardControllerTools(t.Context(), endpoint, token, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if _, err := transport.ForwardControllerTools(t.Context(), endpoint, token, []byte(body)); err == nil || calls.Load() != 2 {
		t.Fatal("accepted or followed a redirect")
	}
}

func TestControllerToolsRelayRequiresExactDaemonProof(t *testing.T) {
	for _, tc := range []struct {
		versions string
		want     int
	}{{"[1]", 0}, {"[2]", 1}, {"[1,2]", 0}, {"[]", 0}} {
		result := LiveCapabilities(t.Context(), &capabilityAPI{response: []byte(`{"controller_tools_relay_versions":` + tc.versions + `}`)})
		if len(result) != tc.want || tc.want == 1 && (result[0].Name != "controller-tools-relay" || result[0].Version != "2") {
			t.Fatalf("%s: %+v", tc.versions, result)
		}
	}
}
