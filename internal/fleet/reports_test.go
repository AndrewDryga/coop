package fleet

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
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

// A running job is read every two seconds. Each read and its body, up to 32 MB, stayed in the database
// for good.
func TestSupersededStatusReadsLeaveTheDatabase(t *testing.T) {
	w := newReportingWorker(t)
	for _, job := range []string{"running", "sibling"} {
		w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage,session,turn) VALUES(?,'linux','{}','hello','host','running','session','turn')", job)
		w.exec(t, "INSERT INTO commands(id,job,worker,payload,result) VALUES(?,?,'host','{}','{}')", "create-"+job, job)
		tx, err := w.c.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := enqueue(tx, job, "host", "GET", "/v1/sessions/session/turns/turn", nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := w.c.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pending := func(job string) (id string) {
		t.Helper()
		if err := w.c.db.QueryRow("SELECT id FROM commands WHERE job=? AND result IS NULL", job).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Each answer is large enough to cross as a body, as a long turn's is.
	answerRead := func(job, state string) workerproto.CommandResult {
		t.Helper()
		id := pending(job)
		body := []byte(`{"id":"turn","state":"` + state + `","text":"` + strings.Repeat("x", 256<<10) + `"}`)
		w.exec(t, "INSERT INTO bodies VALUES(?,?,?)", id, fingerprint(body), body)
		result := succeeded(id, fmt.Sprintf(`{"status":200,"body_ref":{"sha256":"%s","byte_size":%d}}`, fingerprint(body), len(body)))
		if response := w.poll(t, []workerproto.CommandResult{result}); response.Code != 200 || !strings.Contains(response.Body.String(), `"acknowledged_result_command_ids":["`+id+`"]`) {
			t.Fatalf("report = %d %s", response.Code, response.Body)
		}
		return result
	}
	size := func() int { return count("SELECT page_count*page_size FROM pragma_page_count, pragma_page_size") }

	answerRead("sibling", "running")
	first := answerRead("running", "running")
	answerRead("running", "running")
	early := size()
	for range 40 {
		answerRead("running", "running")
	}
	t.Logf("database after 3 reads: %d bytes; after 43: %d bytes", early, size())
	if late := size(); late > early+(300<<10) {
		t.Errorf("the database grew from %d to %d bytes over 40 reads", early, late)
	}
	// What is left of each job: its create, its last answer with the body, and the read not answered yet.
	for _, job := range []string{"running", "sibling"} {
		if n := count("SELECT count(*) FROM commands WHERE job=?", job); n != 3 {
			t.Errorf("%s keeps %d commands, want 3", job, n)
		}
		if n := count("SELECT count(*) FROM bodies b JOIN commands c ON c.id=b.command WHERE c.job=?", job); n != 1 {
			t.Errorf("%s keeps %d bodies, want its last", job, n)
		}
	}
	if n := count("SELECT count(*) FROM bodies"); n != 2 {
		t.Errorf("%d bodies, want 2", n)
	}

	// The worker never read the answer to its first report and sends it again.
	stage := "SELECT count(*) FROM jobs WHERE id='running' AND stage='running'"
	response := w.poll(t, []workerproto.CommandResult{first})
	if response.Code != 200 || !strings.Contains(response.Body.String(), first.CommandID) || count(stage) != 1 ||
		count("SELECT count(*) FROM commands WHERE id=?", first.CommandID) != 0 {
		t.Fatalf("late copy = %d %s, want it only acknowledged", response.Code, response.Body)
	}
	w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES('status-read:theirs','sibling','other','{}')")
	if response := w.poll(t, []workerproto.CommandResult{succeeded("status-read:theirs", `{"status":200}`)}); response.Code != http.StatusConflict {
		t.Fatalf("another worker's read = %d, want 409", response.Code)
	}
	last := answerRead("running", "completed")
	for range 2 {
		status, err := w.c.Status("running")
		if err != nil || status.Stage != "completed" || !strings.Contains(string(status.Result), last.CommandID) || !strings.Contains(string(status.Output), `"state":"completed"`) {
			t.Fatalf("status = %.200v, %v; want the last answer", status, err)
		}
		if response := w.poll(t, []workerproto.CommandResult{last}); response.Code != 200 {
			t.Fatalf("last result again = %d %s", response.Code, response.Body)
		}
	}
}

func must(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}
