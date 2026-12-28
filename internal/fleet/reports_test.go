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
	"slices"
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

// A report this controller can never accept stays unacknowledged and keeps nothing, and the answer says
// why, because the worker prints it. The good reports in the same poll are kept and the next command
// still goes out. A failure of the store may pass, and stays 503.
func TestAConflictingReportSaysWhatConflicts(t *testing.T) {
	w := newReportingWorker(t)
	w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage) VALUES('job','linux','{}','hello','host','failed')")
	w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES('sent','job','host','{}')")
	w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage) VALUES('good','linux','{}','hello','host','failed')")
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
	kept := func(query string) (n int) {
		t.Helper()
		if err := w.c.db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	bad := func(session string, generation int, after int64, id string) []workerproto.EventBatch {
		return []workerproto.EventBatch{batch(session, generation, after, id)}
	}
	changed := batch("job", 1, 0, "evt-other")
	changed.Events = append(changed.Events, event(2, "evt-2"))
	w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES('next','good','host',?)", []byte(`{"path":"/v1/sessions/s","method":"GET"}`))
	for i, test := range []struct {
		name    string
		results []workerproto.CommandResult
		batches []workerproto.EventBatch
		want    string
	}{
		{"unknown command", []workerproto.CommandResult{succeeded("never", `{"status":200}`)}, nil, "the result of command never is for a command this controller did not send to this worker"},
		{"changed result", []workerproto.CommandResult{succeeded("sent", `{"status":200}`)}, nil, "the result of command sent differs from the one already recorded"},
		{"another's session", nil, bad("other", 1, 0, "evt-1"), "session other does not belong to this worker"},
		{"placement", nil, bad("job", 2, 1, "evt-2"), "events of session job name placement 2, but this controller made only the first"},
		{"gap", nil, bad("job", 1, 7, "evt-8"), "events of session job start after 7, but this controller has them up to 1"},
		{"changed event", nil, []workerproto.EventBatch{changed}, "event 1 of session job differs from the one already recorded"},
	} {
		id := fmt.Sprintf("good-%d", i)
		w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES(?,'good','host','{}')", id)
		answer := w.poll(t, append(test.results, succeeded(id, `{"status":500}`)), append(test.batches, batch("good", 1, int64(i), "evt-"+id))...)
		if answer.Code != http.StatusOK || answer.Header().Get(workerproto.ReportConflictHeader) != test.want {
			t.Fatalf("%s = %d %q %s, want 200 with %q", test.name, answer.Code, answer.Header().Get(workerproto.ReportConflictHeader), answer.Body, test.want)
		}
		// The strict decoder every worker uses takes the answer: the reason is not a field of it.
		response, err := workerproto.DecodeResponse(answer.Body.Bytes())
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if !slices.Equal(response.AcknowledgedResultCommandIDs, []string{id}) ||
			!slices.Equal(response.EventAcknowledgements, []workerproto.EventAcknowledgement{{SessionRef: "good", PlacementGeneration: 1, Sequence: int64(i) + 1}}) ||
			len(response.Commands) != 1 || response.Commands[0].CommandID != "next" {
			t.Errorf("%s: answer = %+v, want only the good reports acknowledged and the next command", test.name, response)
		}
		if kept("SELECT count(*) FROM events WHERE job='job'") != 1 || kept("SELECT count(*) FROM events WHERE job='good'") != i+1 ||
			kept("SELECT count(*) FROM commands WHERE id='sent' AND CAST(result AS TEXT) LIKE '%500%'") != 1 {
			t.Errorf("%s: the store kept part of the conflict or lost a good report", test.name)
		}
	}
	w.exec(t, "DROP TABLE events")
	if response := w.poll(t, nil, batch("job", 1, 1, "evt-2")); response.Code != http.StatusServiceUnavailable {
		t.Errorf("store failure = %d, want 503", response.Code)
	}
}

// The operator hears of a conflict too, since the poll it came in succeeds: one line for each worker and
// reason, however often the worker sends that report again.
func TestTheControllerNamesEachConflictOnce(t *testing.T) {
	w := newReportingWorker(t)
	var lines []string
	w.c.ReportRefused = func(worker, reason string) { lines = append(lines, worker+": "+reason) }
	one, two := succeeded("one", `{"status":200}`), succeeded("two", `{"status":200}`)
	for _, results := range [][]workerproto.CommandResult{nil, {one}, {one}, {one, two}, {two, one}, nil, {one}} {
		if response := w.poll(t, results); response.Code != http.StatusOK {
			t.Fatalf("poll = %d %s", response.Code, response.Body)
		}
	}
	const reason = " is for a command this controller did not send to this worker"
	if want := []string{"host: the result of command one" + reason, "host: the result of command two" + reason}; !slices.Equal(lines, want) {
		t.Errorf("controller lines = %q, want %q", lines, want)
	}
}

// Once a session's batch is refused, a later one in the same poll must not move its acknowledgement past
// the event that differs: the worker would drop that event and the conflict with it.
func TestARefusedBatchHoldsTheRestOfItsSession(t *testing.T) {
	w := newReportingWorker(t)
	w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage) VALUES('job','linux','{}','hello','host','failed'),('good','linux','{}','hello','host','failed')")
	batch := func(session string, after int64, id string) workerproto.EventBatch {
		payload := must(json.Marshal(workerproto.SessionEvent{ID: id, SessionID: "remote", Sequence: after + 1, Type: "session.created", Version: 1, OccurredAt: time.Unix(1, 0).UTC()}))
		return workerproto.EventBatch{SessionRef: session, PlacementGeneration: 1, AfterSequence: after,
			Events: []workerproto.Event{{Sequence: after + 1, Kind: workerproto.SessionEventKind, Payload: payload}}}
	}
	if response := w.poll(t, nil, batch("job", 0, "evt-1")); response.Code != http.StatusOK {
		t.Fatalf("first report = %d %s", response.Code, response.Body)
	}
	answer := w.poll(t, nil, batch("job", 0, "evt-other"), batch("job", 1, "evt-2"), batch("good", 0, "evt-1"))
	response, err := workerproto.DecodeResponse(answer.Body.Bytes())
	if err != nil || !slices.Equal(response.EventAcknowledgements, []workerproto.EventAcknowledgement{{SessionRef: "good", PlacementGeneration: 1, Sequence: 1}}) {
		t.Errorf("acknowledged %+v, %v; want only the other session", response.EventAcknowledgements, err)
	}
	var kept int
	if err := w.c.db.QueryRow("SELECT count(*) FROM events WHERE job='job'").Scan(&kept); err != nil || kept != 1 {
		t.Errorf("%d events kept, %v; want none after the refused one", kept, err)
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
	if response := w.poll(t, []workerproto.CommandResult{succeeded("status-read:theirs", `{"status":200}`)}); response.Header().Get(workerproto.ReportConflictHeader) != "the result of command status-read:theirs is for another worker's command" || strings.Contains(response.Body.String(), "status-read:theirs") {
		t.Fatalf("another worker's read = %d %s, want it refused", response.Code, response.Body)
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

// Reads stored before they were deleted as they are superseded have no mark in their id. Compact drops
// their answers and shrinks the file; a copy the worker sends late is still acknowledged.
func TestCompactShrinksADatabaseOfOldStatusReads(t *testing.T) {
	w := newReportingWorker(t)
	big := strings.Repeat("x", 128<<10)
	stored := map[string][]byte{}
	add := func(id, job, method, path, resource string) {
		t.Helper()
		result := must(json.Marshal(succeeded(id, resource)))
		stored[id] = result
		w.exec(t, "INSERT INTO commands(id,job,worker,payload,result) VALUES(?,?,'host',?,?)", id, job, must(json.Marshal(workerproto.APIRequest{Method: method, Path: path})), result)
		w.exec(t, "INSERT INTO bodies VALUES(?,?,?)", id, fingerprint([]byte(id)), []byte(big))
	}
	for _, job := range []string{"finished", "running"} {
		w.exec(t, "INSERT INTO jobs(id,pool,spec,prompt,worker,stage) VALUES(?,'linux','{}','hello','host',?)", job, map[string]string{"finished": "completed", "running": "running"}[job])
		add(job+"-create", job, "POST", "/v1/sessions", `{"status":202}`)
		add(job+"-operation", job, "GET", "/v1/operations/op", `{"status":200,"body":"`+big+`"}`)
		add(job+"-session", job, "GET", "/v1/sessions/s", `{"status":200}`)
		for i := range 30 {
			add(fmt.Sprintf("%s-read-%02d", job, i), job, "GET", "/v1/sessions/s/turns/t", `{"status":200,"body":"`+big+`"}`)
		}
		w.exec(t, "INSERT INTO commands(id,job,worker,payload) VALUES(?,?,'host','{}')", job+"-waiting", job)
	}
	size := func() (n int) {
		t.Helper()
		if err := w.c.db.QueryRow("SELECT page_count*page_size FROM pragma_page_count, pragma_page_size").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := size()
	for range 2 {
		if err := w.c.Compact(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d bytes before, %d after", before, size())
	if after := size(); after > before/8 {
		t.Errorf("the database went from %d to %d bytes", before, after)
	}
	for id, result := range stored {
		superseded := strings.Contains(id, "-operation") || strings.Contains(id, "-read-") && !strings.HasSuffix(id, "-29")
		var got []byte
		var body bool
		if err := w.c.db.QueryRow("SELECT result,EXISTS(SELECT 1 FROM bodies WHERE command=commands.id) FROM commands WHERE id=?", id).Scan(&got, &body); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if superseded != bytes.Equal(got, supersededResult) || !superseded && !bytes.Equal(got, result) || body == superseded {
			t.Errorf("%s = %.80s, body %t; superseded %t", id, got, body, superseded)
		}
	}
	status, err := w.c.Status("finished")
	if err != nil || !strings.Contains(string(status.Result), "finished-read-29") {
		t.Errorf("status = %.120s, %v; want the last answer", status.Result, err)
	}
	var late workerproto.CommandResult
	if err := json.Unmarshal(stored["running-read-28"], &late); err != nil {
		t.Fatal(err)
	}
	response := w.poll(t, []workerproto.CommandResult{late})
	if response.Code != http.StatusOK || response.Header().Get(workerproto.ReportConflictHeader) != "" || !strings.Contains(response.Body.String(), `"acknowledged_result_command_ids":["running-read-28"]`) {
		t.Errorf("late copy = %d %q %s, want it acknowledged", response.Code, response.Header().Get(workerproto.ReportConflictHeader), response.Body)
	}
}

func must(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}
