package fleet

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

// reportingWorker is an enrolled worker whose polls go straight to the handler.
type reportingWorker struct {
	c    *Controller
	cert *x509.Certificate
}

func newReportingWorker(t *testing.T) *reportingWorker {
	t.Helper()
	c, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Invite("host", "linux", true); err != nil {
		t.Fatal(err)
	}
	w := &reportingWorker{c, &x509.Certificate{Raw: []byte("certificate"), Subject: pkix.Name{CommonName: "host"}}}
	w.exec(t, "UPDATE workers SET fingerprint=? WHERE id='host'", fingerprint(w.cert.Raw))
	return w
}

func (w *reportingWorker) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := w.c.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (w *reportingWorker) poll(t *testing.T, results []workerproto.CommandResult, batches ...workerproto.EventBatch) *httptest.ResponseRecorder {
	t.Helper()
	document, err := json.Marshal(workerproto.Poll{Version: workerproto.Version, PollRef: "poll:1", CommandResults: results, EventBatches: batches,
		Worker: workerproto.WorkerHello{ID: "host", WorkspaceRef: "linux", ProtocolVersion: "2", BuildVersion: "test", ClockAt: time.Now(),
			State: "busy", SandboxDigest: strings.Repeat("a", 64), Capacity: workerproto.Capacity{State: "busy"}}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/coop-workers/poll", bytes.NewReader(document))
	request.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{w.cert}}}
	response := httptest.NewRecorder()
	w.c.Server("").Handler.ServeHTTP(response, request)
	return response
}

func succeeded(id, resource string) workerproto.CommandResult {
	return workerproto.CommandResult{CommandID: id, OperationKey: id, State: "succeeded", Resource: json.RawMessage(resource)}
}

// The worker prints what a refused poll answers, so a report this controller can never accept says why.
// A failure of the store may pass, and stays 503.
func TestAConflictingReportSaysWhatConflicts(t *testing.T) {
	w := newReportingWorker(t)
	w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage) VALUES('job','linux','{}','hello','host','failed')")
	w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES('sent','job','host','{}')")
	event := func(sequence int64, id string) workerproto.Event {
		payload, _ := json.Marshal(workerproto.SessionEvent{ID: id, SessionID: "remote", Sequence: sequence, Type: "session.created", Version: 1, OccurredAt: time.Unix(1, 0).UTC()})
		return workerproto.Event{Sequence: sequence, Kind: workerproto.SessionEventKind, Payload: payload}
	}
	batch := func(session string, generation int, after int64, id string) workerproto.EventBatch {
		return workerproto.EventBatch{SessionRef: session, PlacementGeneration: generation, AfterSequence: after, Events: []workerproto.Event{event(after+1, id)}}
	}
	if response := w.poll(t, []workerproto.CommandResult{succeeded("sent", `{"status":500}`)}, batch("job", 1, 0, "evt-1")); response.Code != 200 {
		t.Fatalf("first report = %d %s", response.Code, response.Body)
	}
	for name, test := range map[string]struct {
		response *httptest.ResponseRecorder
		want     string
	}{
		"unknown command":   {w.poll(t, []workerproto.CommandResult{succeeded("never", `{"status":200}`)}), "the result of command never is for a command this controller did not send to this worker"},
		"changed result":    {w.poll(t, []workerproto.CommandResult{succeeded("sent", `{"status":200}`)}), "the result of command sent differs from the one already recorded"},
		"another's session": {w.poll(t, nil, batch("other", 1, 0, "evt-1")), "session other does not belong to this worker"},
		"placement":         {w.poll(t, nil, batch("job", 2, 1, "evt-2")), "events of session job name placement 2, but this controller made only the first"},
		"gap":               {w.poll(t, nil, batch("job", 1, 7, "evt-8")), "events of session job start after 7, but this controller has them up to 1"},
		"changed event":     {w.poll(t, nil, batch("job", 1, 0, "evt-other")), "event 1 of session job differs from the one already recorded"},
	} {
		want := `{"error":{"code":"report_conflict","detail":` + string(must(json.Marshal(test.want))) + `}}`
		if test.response.Code != http.StatusConflict || strings.TrimSpace(test.response.Body.String()) != want {
			t.Errorf("%s = %d %s, want 409 %s", name, test.response.Code, test.response.Body, want)
		}
	}
	w.exec(t, "DROP TABLE events")
	if response := w.poll(t, nil, batch("job", 1, 1, "evt-2")); response.Code != http.StatusServiceUnavailable {
		t.Errorf("store failure = %d, want 503", response.Code)
	}
}

func must(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}
