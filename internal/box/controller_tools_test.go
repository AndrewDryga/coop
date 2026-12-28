package box

import (
	"github.com/AndrewDryga/coop/internal/session"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// Eight read-only observations failed before the model started. The controller
// uses a private TLS listener, which is not a public MCP destination.
func TestFilteredControllerToolsHaveNoInternetRoute(t *testing.T) {
	token := strings.Repeat("T", 44)
	cfg, spec := brokerFixture(t, mcp.ControllerToolsTokenEnv+"="+token+"\n")
	snapshot, err := mcp.BindControllerTools(nil, "https://controller.invalid:4322/v1/state-tools/mcp")
	if err != nil {
		t.Fatal(err)
	}
	spec.ControllerJob = true
	spec.CapturedEgress = &CapturedEgress{controllerModels: true, SessionID: "session", AttemptID: "attempt", JobDigest: "job"}
	spec.native = &nativeRun{source: &ControllerModels{Session: "session", JobDigest: "job"}}
	plan, err := planMCPRoutes(cfg, spec, snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	routes := plan.gatewayRoutes()
	if len(routes) != 1 || networkgateway.CheckBrokerRoutes(routes) != nil {
		t.Fatalf("bad controller routes: %+v", routes)
	}
	route := routes[0]
	target := &url.URL{Path: "/v1/state-tools/mcp"}
	if route.Upstream != "" || route.Port != 0 || !route.Admits("POST", target) || route.Admits("GET", target) || route.Admits("POST", &url.URL{Path: "/other"}) || route.Admits("POST", &url.URL{Path: target.Path, RawQuery: "other"}) || plan.mcp[0].token == token {
		t.Fatalf("unexpected controller access %+v", route)
	}
	route.Upstream = "controller.invalid"
	route.Port = 443
	if networkgateway.CheckBrokerRoutes([]networkgateway.CredentialBrokerRoute{route}) == nil {
		t.Fatal("controller route accepted a network destination")
	}
	spec.CapturedEgress = nil
	if _, err := planMCPRoutes(cfg, spec, snapshot, nil); err == nil {
		t.Fatal("ordinary MCP accepted alternate port")
	}
}

func TestControllerToolsRelayForwardsOnlyItsOwnRun(t *testing.T) {
	digest := session.ControllerToolsDigest(&session.ControllerTools{Endpoint: "https://controller.invalid:4322/v1/state-tools/mcp", Token: strings.Repeat("a", 44)})
	// Keep the Unix path within Darwin's limit even with a long test name.
	dir, err := os.MkdirTemp("", "relay-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "c")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/model-access/s/controller-tools" || r.Method != "POST" || r.Header.Get("X-Coop-Controller-Tools-Run") != "active" || r.Header.Get("X-Coop-Controller-Tools-Digest") != digest || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("incorrect worker binding")
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = worker.Serve(listener) }()
	defer worker.Close()
	run := &nativeRun{toolsRun: "active", toolsDigest: digest, source: &ControllerModels{Socket: socket, Session: "s"}}
	guard, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = run.serveModelRelay(t.Context(), guard); err != nil {
		t.Fatal(err)
	}
	defer run.relay.Close()
	for _, tc := range []struct {
		method, digest string
		want           int
	}{{"POST", digest, 204}, {"GET", digest, 403}, {"POST", "", 403}, {"POST", "other", 403}} {
		req := httptest.NewRequest(tc.method, networkgateway.ControllerToolsPath, strings.NewReader("{}"))
		req.Header.Set("X-Coop-Controller-Tools-Digest", tc.digest)
		req.Header.Set("X-Coop-Controller-Tools-Run", "other")
		req.Header.Set("Cookie", "remove")
		req.Header.Set("Authorization", "remove")
		rec := httptest.NewRecorder()
		run.relay.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("relay status %d, want %d", rec.Code, tc.want)
		}
	}
}
