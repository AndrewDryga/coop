package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
)

const inspectionSession = "remote_0123456789abcdef0123456789abcdef"

func inspectLine(t *testing.T, state, request string, want int) string {
	t.Helper()
	var out bytes.Buffer
	status, err := runInspect(inspectOptions{state: state, stdio: true}, strings.NewReader(request+"\n"), &out)
	if status != want || err != nil || !json.Valid(out.Bytes()) || out.Len() >= 8192 || strings.Count(out.String(), "\n") != 1 || strings.Contains(out.String(), state) {
		t.Fatalf("inspect got (%d,%v) %q", status, err, out.String())
	}
	return strings.TrimSpace(out.String())
}

func TestSessionInspectRejectsUntrustedRequestsBeforeConnecting(t *testing.T) {
	root := t.TempDir()
	for _, request := range []string{
		`{}`, `{"section":"health","state":"/tmp/foreign"}`, `{"Section":"health"}`,
		`{"section":"health","section":"capacity"}`, `{"section":"health","se\u0063tion":"storage"}`,
		`{"section":"health","session":null}`, `{"section":"health","after":""}`,
		`{"section":"session"}`, `{"section":"services","session":"../elsewhere"}`,
		`{"section":"network","session":"` + inspectionSession + `?capture=1"}`,
		`{"section":"compatibility","after":"` + inspectionSession + `"}`,
		`{"section":"sessions","session":"` + inspectionSession + `"}`,
		`{"section":"connect"}`, `{"section":"loop"}`, `{"section":"health"}{}`,
		`{"section":"health"}` + strings.Repeat(" ", inspectMaxRequest),
	} {
		if got := inspectLine(t, root, request, 2); got != `{"error":"invalid_request"}` {
			t.Fatalf("got %q", got)
		}
	}
	for _, argv := range [][]string{{}, {"--section", "session"}, {"--section", "sessions", "--after", "../"},
		{"--stdio", "--section", "health"}, {"--stdio", "--stdio"}, {"--stdio", "--socket", "/elsewhere"},
		{"--state", "/x", "--state", "/y", "--stdio"}} {
		if _, err := parseInspectFlags(argv); err == nil {
			t.Fatalf("accepted %q", argv)
		}
	}
	for _, argv := range [][]string{{"--section", "network", "--session", inspectionSession}, {"--section", "sessions", "--after", inspectionSession}, {"--stdio", "--state", root}} {
		if _, err := parseInspectFlags(argv); err != nil {
			t.Fatalf("%q: %v", argv, err)
		}
	}
}

func TestSessionInspectSeesLiveQueueAndChecksOnlyStoppedStores(t *testing.T) {
	root := t.TempDir()
	store, err := session.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReserveOperation(context.Background(), "CreateRemoteSession", "private", map[string]string{"external_ref": "private"}); err != nil {
		t.Fatal(err)
	}
	if got := inspectLine(t, root, `{"section":"quiescence"}`, 0); !strings.Contains(got, `"active_operations":1`) || !strings.Contains(got, `"idle":false`) || strings.Contains(got, "private") {
		t.Fatal(got)
	}
	if got := inspectLine(t, root, `{"section":"compatibility"}`, 1); got != `{"error":"busy"}` {
		t.Fatal(got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if got := inspectLine(t, root, `{"section":"compatibility"}`, 0); !strings.Contains(got, `"compatible":true`) {
		t.Fatal(got)
	}
	setSessionSchema(t, root, session.SchemaVersion-1)
	before := stateRootSnapshot(t, root)
	if got := inspectLine(t, root, `{"section":"compatibility"}`, 0); !strings.Contains(got, `"compatible":false`) {
		t.Fatal(got)
	}
	if !maps.Equal(before, stateRootSnapshot(t, root)) {
		t.Fatal("inspecting changed the store")
	}
}

func TestSessionInspectPinsSocketRouteAndNeverRelaysRawResults(t *testing.T) {
	root := shortSessionSocketRoot(t)
	listener, cleanup, err := sessionsvc.ListenSocket(root, filepath.Join(root, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/inspect" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL)
		}
		switch r.URL.Query().Get("section") {
		case "health":
			_, _ = w.Write([]byte(`{"section":"health","health":{"ready":true,"private":"hidden"},"extra":true}`))
		case "session":
			_, _ = w.Write([]byte(`{"section":"session","session":{"id":"remote_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`))
		case "capacity":
			http.Redirect(w, r, "/another-path", http.StatusFound)
		case "storage":
			_, _ = w.Write([]byte(`{"section":"storage","storage":{},"data":"` + strings.Repeat("x", 8192) + `"}`))
		case "sessions":
			_, _ = w.Write([]byte(`{"section":"sessions"}`))
		default:
			http.Error(w, "private error", http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	got := inspectLine(t, root, `{"section":"health"}`, 0)
	if !strings.Contains(got, `"ready":true`) || strings.Contains(got, "private") || strings.Contains(got, "extra") {
		t.Fatal(got)
	}
	for _, request := range []string{`{"section":"session","session":"` + inspectionSession + `"}`, `{"section":"storage"}`, `{"section":"sessions"}`} {
		if got := inspectLine(t, root, request, 1); got != `{"error":"invalid_response"}` {
			t.Fatal(got)
		}
	}
	if got := inspectLine(t, root, `{"section":"network","session":"`+inspectionSession+`"}`, 1); got != `{"error":"not_found"}` {
		t.Fatal(got)
	}
	if got := inspectLine(t, root, `{"section":"capacity"}`, 1); got != `{"error":"unavailable"}` {
		t.Fatal(got)
	}
}
