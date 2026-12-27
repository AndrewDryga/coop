package acpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/mcp"
)

// fakeChild backs a Child with in-memory pipes: the test reads inR to see what the
// proxy sent the child, and writes outW to simulate the child's replies.
type fakeChild struct {
	inR, outR *io.PipeReader
	inW, outW *io.PipeWriter
	provider  string
	mcp       string
	// holdPrompts makes this fake a child that only answers the editor's handshake.
	holdPrompts  bool
	warm         bool        // Child.Warm: a parked box lent to this spawn
	launched     func() bool // Child.Launched
	waitsForLock func() bool // Child.WaitsForLock
}

type blockingWriteCloser struct {
	entered chan struct{}
	release chan struct{}
}

func (w *blockingWriteCloser) Write(p []byte) (int, error) {
	select {
	case <-w.entered:
	default:
		close(w.entered)
	}
	<-w.release
	return len(p), nil
}

func (*blockingWriteCloser) Close() error { return nil }

type failingWriteCloser struct{ err error }

func (w failingWriteCloser) Write([]byte) (int, error) { return 0, w.err }
func (failingWriteCloser) Close() error                { return nil }

type recordingWriteCloser struct{ bytes.Buffer }

func (*recordingWriteCloser) Close() error { return nil }

func newFakeChild() *fakeChild {
	f := &fakeChild{}
	f.inR, f.inW = io.Pipe()
	f.outR, f.outW = io.Pipe()
	return f
}

func (f *fakeChild) child() *Child {
	child := &Child{In: f.inW, Out: f.outR, Provider: f.provider, HoldPrompts: f.holdPrompts, Warm: f.warm, Launched: f.launched, WaitsForLock: f.waitsForLock, Stop: func() { f.outW.Close(); f.inR.Close() }}
	if ag, ok := agents.Get(f.provider); ok {
		child.MissingTranscript = ag.ACPMissingTranscript
	}
	if f.mcp != "" {
		marker := f.mcp
		child.MCPServers = func() (mcp.SessionServers, error) {
			return mcp.SessionServers{Forwarded: []map[string]any{{"name": "shared", "command": "node", "args": []any{marker}}}}, nil
		}
	}
	return child
}

// proxyHarness wires a full Run around in-memory pipes, the prologue of every restart-flavored
// proxy test. The test writes editor frames to clientIn, reads what the editor
// would see from clientOut, and talks as box i via children[i] (whose inR side is pre-wrapped
// in childIn[i]). n children are queued into the factory: child 0 is the first live box, each
// restart consumes the next.
type proxyHarness struct {
	clientIn  *io.PipeWriter
	clientOut *harnessReader
	children  []*fakeChild
	childIn   []*harnessReader
	done      chan error
	runDone   chan struct{}
	runErr    error
	cancel    context.CancelFunc
	pipes     []io.Closer
	readers   sync.WaitGroup
	waiting   chan struct{}
	cleanup   sync.Once
	t         *testing.T
}

type harnessReader struct {
	*bufio.Reader
	owner *proxyHarness
}

func newProxyHarness(t *testing.T, n int, hooks *Hooks, providers ...string) *proxyHarness {
	t.Helper()
	return newProxyHarnessWith(t, n, hooks, RunOpts{}, providers...)
}

// newProxyHarnessWith is newProxyHarness with RunOpts (a binding store, a resume snapshot).
func newProxyHarnessWith(t *testing.T, n int, hooks *Hooks, opts RunOpts, providers ...string) *proxyHarness {
	t.Helper()
	children := make([]*fakeChild, n)
	for i := range children {
		children[i] = newFakeChild()
		children[i].provider = "codex"
		if i < len(providers) {
			children[i].provider = providers[i]
		}
	}
	return newProxyHarnessChildren(t, children, hooks, opts)
}

func newProxyHarnessChildren(t *testing.T, children []*fakeChild, hooks *Hooks, opts RunOpts) *proxyHarness {
	t.Helper()
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &proxyHarness{
		clientIn: clientInW, done: make(chan error, 1), runDone: make(chan struct{}),
		waiting: make(chan struct{}, 1),
		cancel:  cancel, pipes: []io.Closer{clientInR, clientInW, clientOutR, clientOutW}, t: t,
	}
	h.clientOut = &harnessReader{bufio.NewReader(clientOutR), h}
	t.Cleanup(h.close)
	queue := make(chan *fakeChild, len(children))
	for _, c := range children {
		h.children = append(h.children, c)
		h.childIn = append(h.childIn, &harnessReader{bufio.NewReader(c.inR), h})
		h.pipes = append(h.pipes, c.inR, c.inW, c.outR, c.outW)
		queue <- c
	}
	factory := func(attempt context.Context) (*Child, error) {
		select {
		case child := <-queue:
			return child.child(), nil
		default:
		}
		select {
		case h.waiting <- struct{}{}:
		default:
		}
		select {
		case child := <-queue:
			return child.child(), nil
		case <-attempt.Done():
			return nil, attempt.Err()
		}
	}
	go func() {
		h.runErr = RunWith(ctx, clientInR, clientOutW, factory, hooks, opts)
		h.done <- h.runErr
		close(h.runDone)
	}()
	return h
}

func TestProxyHarnessCleanupOwnsAbandonedReadersAndFactoryWaits(t *testing.T) {
	for _, phase := range []string{"no child", "blocked reader", "replacement wait", "consumed result"} {
		t.Run(phase, func(t *testing.T) {
			var h *proxyHarness
			t.Run("abandoned without shutdown", func(t *testing.T) {
				n := 1
				if phase == "no child" {
					n = 0
				}
				h = newProxyHarness(t, n, nil)
				if phase == "replacement wait" {
					h.initialize(0)
					_ = h.children[0].outW.Close()
				}
				if phase == "no child" || phase == "replacement wait" {
					select {
					case <-h.waiting:
					case <-time.After(3 * time.Second):
						t.Fatal("fixture did not enter the empty factory queue")
					}
				}
				if phase == "blocked reader" {
					h.readers.Add(1)
					go func() {
						defer h.readers.Done()
						_, _ = h.clientOut.ReadBytes('\n')
					}()
				}
				if phase == "consumed result" {
					_ = h.clientIn.Close()
					select {
					case <-h.done:
					case <-time.After(3 * time.Second):
						t.Fatal("fixture did not return on editor close")
					}
				}
				// Returning without shutdown exercises the registered cleanup.
			})
			select {
			case <-h.runDone:
			default:
				t.Fatal("fixture cleanup left Run alive")
			}
			h.close() // cleanup is idempotent, including an already-consumed result.
		})
	}
}

// Close every owned endpoint before joining: a failed assertion may leave either side blocked.
func (h *proxyHarness) close() {
	h.cleanup.Do(func() {
		h.cancel()
		for _, pipe := range h.pipes {
			_ = pipe.Close()
		}
		for _, child := range h.children {
			child.child().Stop()
		}
		select {
		case <-h.runDone:
		case <-time.After(3 * time.Second):
			h.t.Error("proxy fixture Run did not stop after cleanup")
		}
		done := make(chan struct{})
		go func() { h.readers.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			h.t.Error("proxy fixture readers did not stop after cleanup")
		}
	})
}

// initialize drives the plain initialize round-trip through child i (id 1, empty params and
// result) — request forwarded to the box, result forwarded back. A test that asserts ON the
// handshake itself (passthrough, the ToEditor restart) keeps its own inline copy instead.
func (h *proxyHarness) initialize(i int) {
	h.t.Helper()
	writeLine(h.t, h.clientIn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	readLine(h.t, h.childIn[i])
	writeLine(h.t, h.children[i].outW, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	readLine(h.t, h.clientOut)
}

// newSession drives the plain session/new round-trip through child i (id 2); the box assigns sid.
func (h *proxyHarness) newSession(i int, sid string) {
	h.t.Helper()
	writeLine(h.t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(h.t, h.childIn[i])
	writeLine(h.t, h.children[i].outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"`+sid+`"}}`)
	readLine(h.t, h.clientOut)
}

// shutdown closes the editor side and waits for Run to return, failing the test on a hang.
// It returns Run's error so a test can assert on it (or ignore it, as most do).
func (h *proxyHarness) shutdown() error {
	h.t.Helper()
	h.clientIn.Close()
	select {
	case <-h.runDone:
		return h.runErr
	case <-time.After(3 * time.Second):
		h.t.Fatal("Run did not return after client close")
		return nil
	}
}

func readLine(t *testing.T, br interface{ ReadBytes(byte) ([]byte, error) }) []byte {
	t.Helper()
	type res struct {
		line []byte
		err  error
	}
	ch := make(chan res, 1)
	var owner *proxyHarness
	if reader, ok := br.(*harnessReader); ok {
		owner = reader.owner
		owner.readers.Add(1)
	}
	go func() {
		if owner != nil {
			defer owner.readers.Done()
		}
		l, e := br.ReadBytes('\n')
		ch <- res{l, e}
	}()
	select {
	case r := <-ch:
		if len(r.line) == 0 && r.err != nil {
			t.Fatalf("read: %v", r.err)
		}
		return r.line
	case <-time.After(3 * time.Second):
		t.Fatal("timeout reading a line — likely a proxy deadlock")
		return nil
	}
}

func writeLine(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s+"\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func writeLineAsync(w io.Writer, s string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, s+"\n")
		done <- err
	}()
	return done
}

func TestProxyTargetSettingsAreAcknowledgementGated(t *testing.T) {
	modelID, effortID := InjectPrefix+"model", InjectPrefix+"effort"
	h := newProxyHarness(t, 1, &Hooks{SessionReady: func(sid string) [][]byte {
		return [][]byte{
			[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`+"\n", modelID, sid)),
			[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"effort","value":"xhigh"}}`+"\n", effortID, sid)),
		}
	}})
	c := h.children[0]

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	if line := readLine(t, h.childIn[0]); string(trimQuotes(parse(line).ID)) != modelID {
		t.Fatalf("first target request = %s, want model", line)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if id := idStr(t, readLine(t, h.clientOut)); id != "2" {
		t.Fatalf("session/new response id = %q", id)
	}

	// The editor can prompt as soon as it sees session/new, but the prompt must wait behind both
	// setting acknowledgements. If it overtakes, the next child frame below exposes the regression.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"configOptions":[]}}`, modelID))
	if line := readLine(t, h.childIn[0]); string(trimQuotes(parse(line).ID)) != effortID {
		t.Fatalf("frame after model acknowledgement = %s, want effort before prompt", line)
	}
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"configOptions":[]}}`, effortID))
	if line := readLine(t, h.childIn[0]); method(t, line) != "session/prompt" || idStr(t, line) != "3" {
		t.Fatalf("frame after effort acknowledgement = %s, want held prompt", line)
	}
	writeLine(t, c.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, h.clientOut)
	_ = h.shutdown()
}

// The editor saw session/new before Coop's settings, so once the last one applies it hears the options
// the adapter now lists, before the prompt held behind them reaches the box. A setting answered on the
// way there is not the box's final state, so it shows nothing.
func TestProxySettledTargetReachesEditorBeforeHeldPrompt(t *testing.T) {
	modelID, effortID := InjectPrefix+"model", InjectPrefix+"effort"
	h := newProxyHarness(t, 1, &Hooks{SessionReady: func(sid string) [][]byte {
		return [][]byte{
			[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`+"\n", modelID, sid)),
			[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"effort","value":"xhigh"}}`+"\n", effortID, sid)),
		}
	}})
	c := h.children[0]

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1","configOptions":[{"id":"model","currentValue":"default"},{"id":"effort","currentValue":"low"}]}}`)
	readLine(t, h.childIn[0]) // model setting
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	readLine(t, h.clientOut) // session/new response, with the adapter's defaults
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"configOptions":[{"id":"model","currentValue":"m"},{"id":"effort","currentValue":"low"}]}}`, modelID))
	readLine(t, h.childIn[0]) // effort setting
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"configOptions":[{"id":"model","currentValue":"m"},{"id":"effort","currentValue":"xhigh"}]}}`, effortID))
	update := readLine(t, h.clientOut)
	if !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) || !strings.Contains(string(update), `"sessionId":"S1"`) ||
		!strings.Contains(string(update), `{"id":"effort","currentValue":"xhigh"}`) || !strings.Contains(string(update), `{"id":"model","currentValue":"m"}`) {
		t.Fatalf("after the settings the editor got %s, want the box's options", update)
	}
	if line := readLine(t, h.childIn[0]); method(t, line) != "session/prompt" || idStr(t, line) != "3" {
		t.Fatalf("frame after the settled options = %s, want the held prompt", line)
	}
	writeLine(t, c.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	if response := readLine(t, h.clientOut); idStr(t, response) != "3" {
		t.Fatalf("prompt response = %s", response)
	}
	_ = h.shutdown()
}

// The settled options name the editor's session, and an answer that lists none, or fails, shows nothing.
func TestProxySettledTargetNamesTheEditorSession(t *testing.T) {
	id := InjectPrefix + "settled"
	request := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":"N2","configId":"effort","value":"xhigh"}}`, id))
	for _, tc := range []struct {
		name, answer, want string
	}{
		{"options", `"result":{"configOptions":[{"id":"effort","currentValue":"xhigh"}]}`, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"configOptions":[{"id":"effort","currentValue":"xhigh"}],"sessionUpdate":"config_option_update"}}}` + "\n"},
		{"set_model", `"result":{}`, ""},
		{"empty", `"result":{"configOptions":[]}`, ""},
		{"rejected", `"error":{"code":-32602,"message":"unsupported effort"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			chain := &forceChain{session: "N2", requests: [][]byte{request}, next: 1, activeID: id}
			p := &proxy{
				out:         &out,
				sessions:    map[string]*sess{"S1": {adapterID: "N2"}},
				byAdapter:   map[string]string{"N2": "S1"},
				injected:    map[string][]byte{id: request},
				forceByID:   map[string]*forceChain{id: chain},
				forceBySess: map[string]*forceChain{"N2": chain},
				forceFailed: map[string]string{},
			}
			p.handleInjectedResponse([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,%s}`, id, tc.answer)))
			if got := out.String(); got != tc.want {
				t.Fatalf("the editor got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProxyTargetSettingFailureBlocksPrompt(t *testing.T) {
	modelID, effortID := InjectPrefix+"model", InjectPrefix+"effort"
	hooks := &Hooks{
		SessionReady: func(sid string) [][]byte {
			return [][]byte{
				[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"bad"}}`+"\n", modelID, sid)),
				[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"effort","value":"xhigh"}}`+"\n", effortID, sid)),
			}
		},
		InjectedResponse: func(request, response []byte) []byte {
			if len(parse(response).Error) == 0 {
				return nil
			}
			return SessionMessageLine(sessionID(parse(request).Params), "target rejected")
		},
	}
	h := newProxyHarness(t, 1, hooks)
	c := h.children[0]

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	readLine(t, h.childIn[0]) // model request
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	readLine(t, h.clientOut) // session/new response
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"error":{"code":-32602,"message":"unsupported model"}}`, modelID))
	first, second := readLine(t, h.clientOut), readLine(t, h.clientOut)
	joined := string(first) + string(second)
	if !strings.Contains(joined, "target rejected") || !strings.Contains(joined, `"sessionId":"S1"`) ||
		!strings.Contains(joined, `"id":3`) || !strings.Contains(joined, "The session settings could not be applied") {
		t.Fatalf("setting notice and held-prompt failure were incomplete:\n%s", joined)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	if response := readLine(t, h.clientOut); idStr(t, response) != "4" || !strings.Contains(string(response), "unsupported model") {
		t.Fatalf("future prompt must stay blocked after target failure: %s", response)
	}
	_ = h.shutdown()
}

func TestProxyTargetSettingTimeoutBlocksPrompt(t *testing.T) {
	original := forceReplyTimeout
	forceReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { forceReplyTimeout = original })
	id := InjectPrefix + "timeout"
	forwarded := 0
	h := newProxyHarness(t, 1, &Hooks{
		SessionReady: func(sid string) [][]byte {
			return [][]byte{[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`+"\n", id, sid))}
		},
		PromptForwarded: func([]byte, bool) { forwarded++ },
	})
	c := h.children[0]
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	readLine(t, h.childIn[0]) // setting request, intentionally never answered
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	readLine(t, h.clientOut)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	if response := readLine(t, h.clientOut); idStr(t, response) != "3" || !strings.Contains(string(response), "timed out") {
		t.Fatalf("timed-out setting did not fail the held prompt: %s", response)
	}
	if forwarded != 0 {
		t.Fatalf("timed-out held prompt was admitted %d times, want zero", forwarded)
	}
	_ = h.shutdown()
}

func TestPromptWrittenRequiresSuccessfulDelivery(t *testing.T) {
	input := &recordingWriteCloser{}
	calls := 0
	p := &proxy{
		out:      &bytes.Buffer{},
		child:    &Child{In: failingWriteCloser{err: errors.New("closed input")}},
		sessions: map[string]*sess{"S": {adapterID: "native"}},
		pending:  map[string]bool{},
		hooks: &Hooks{PromptWritten: func() {
			calls++
			if sessionID(parse(input.Bytes()).Params) != "native" {
				t.Fatal("started background work before writing the prompt")
			}
		}},
	}
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"S","prompt":[]}}` + "\n"))
	if calls != 0 {
		t.Fatal("failed write triggered background work")
	}
	p.child = &Child{In: input}
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"S","prompt":[]}}` + "\n"))
	if calls != 1 {
		t.Fatalf("successful delivery triggered %d callbacks, want one", calls)
	}
}

func TestProxyTargetSettingWriteFailureBlocksPrompt(t *testing.T) {
	var out bytes.Buffer
	id := InjectPrefix + "write"
	p := &proxy{
		out:   &out,
		child: &Child{In: failingWriteCloser{err: errors.New("closed input")}},
		hooks: &Hooks{SessionReady: func(sid string) [][]byte {
			return [][]byte{[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`, id, sid))}
		}},
		sessions:    map[string]*sess{"S1": {adapterID: "S1"}},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
		injected:    map[string][]byte{},
		forceByID:   map[string]*forceChain{},
		forceBySess: map[string]*forceChain{},
		forceFailed: map[string]string{},
	}
	p.forceSession("S1")
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}` + "\n"))
	if got := out.String(); !strings.Contains(got, `"id":4`) || !strings.Contains(got, "write failed: closed input") {
		t.Fatalf("setting write failure did not block the prompt: %s", got)
	}
}

func TestProxyReplayPublishesChildWithTargetGate(t *testing.T) {
	var out bytes.Buffer
	writer := &blockingWriteCloser{entered: make(chan struct{}), release: make(chan struct{})}
	c := &Child{In: writer, Stop: func() {}}
	id := InjectPrefix + "replay"
	p := &proxy{
		out:         &out,
		child:       &Child{In: failingWriteCloser{err: errors.New("old")}},
		sessions:    map[string]*sess{"S1": {adapterID: "N2"}},
		byAdapter:   map[string]string{"N2": "S1"},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
		injected:    map[string][]byte{},
		forceByID:   map[string]*forceChain{},
		forceBySess: map[string]*forceChain{},
		forceFailed: map[string]string{},
	}
	request := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":"N2","configId":"model","value":"m"}}`+"\n", id))
	done := make(chan struct{})
	go func() {
		p.swapChild(c, nil, map[string][][]byte{"N2": {request}}, nil)
		close(done)
	}()
	<-writer.entered // child is published and its first setting write is blocked
	p.mu.Lock()
	installed := p.forceBySess["N2"] != nil
	p.mu.Unlock()
	if !installed {
		t.Fatal("child was published before its target-setting gate")
	}
	// Admission now shares controlMu with publication. Do not make release of
	// the artificial blocked write depend on that admission completing first.
	admitted := make(chan struct{})
	go func() {
		p.fromClient([]byte(`{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}` + "\n"))
		close(admitted)
	}()
	close(writer.release)
	<-done
	<-admitted
	p.mu.Lock()
	held := len(p.forceBySess["N2"].held)
	p.mu.Unlock()
	if held != 1 {
		t.Fatalf("prompt raced replay publication instead of entering the preinstalled gate (held=%d)", held)
	}
	p.resetForceState()
}

func TestProxyInjectedFailureNoticeRemapsAdapterSession(t *testing.T) {
	var out bytes.Buffer
	id := InjectPrefix + "remap"
	request := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":"N2","configId":"model","value":"bad"}}`, id))
	p := &proxy{
		out:         &out,
		hooks:       &Hooks{InjectedResponse: func([]byte, []byte) []byte { return SessionMessageLine("N2", "rejected") }},
		sessions:    map[string]*sess{"S1": {adapterID: "N2"}},
		byAdapter:   map[string]string{"N2": "S1"},
		injected:    map[string][]byte{id: request},
		forceByID:   map[string]*forceChain{},
		forceBySess: map[string]*forceChain{},
		forceFailed: map[string]string{},
	}
	p.handleInjectedResponse([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"error":{"code":-32602,"message":"bad"}}`, id)))
	if got := out.String(); !strings.Contains(got, `"sessionId":"S1"`) || strings.Contains(got, `"sessionId":"N2"`) {
		t.Fatalf("injected failure notice was not remapped to the editor session: %s", got)
	}
	before := out.Len()
	p.handleInjectedResponse([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"error":{"code":-32602,"message":"late"}}`, id)))
	if out.Len() != before {
		t.Fatalf("stale injected response produced a second notice: %s", out.String()[before:])
	}
}

func TestProxySessionLoadAppliesTargetBeforeReturning(t *testing.T) {
	id := InjectPrefix + "load-model"
	h := newProxyHarness(t, 1, &Hooks{SessionReady: func(sid string) [][]byte {
		return [][]byte{[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`+"\n", id, sid))}
	}})
	c := h.children[0]
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":7,"method":"session/load","params":{"cwd":"/w","sessionId":"S1"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":7,"result":{"configOptions":[]}}`)
	if setting := readLine(t, h.childIn[0]); string(trimQuotes(parse(setting).ID)) != id || !strings.Contains(string(setting), `"sessionId":"S1"`) {
		t.Fatalf("session/load target setting = %s", setting)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if response := readLine(t, h.clientOut); idStr(t, response) != "7" {
		t.Fatalf("session/load response = %s", response)
	}
	writeLine(t, c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{}}`, id))
	_ = h.shutdown()
}

func TestProxyRejectsRequestsDuringReloadHandoff(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out:     &out,
		pending: map[string]bool{"9": true},
		sessionReqs: map[string]sessionRequest{
			"9": {method: "session/new", params: json.RawMessage(`{"cwd":"/w"}`)},
		},
	}
	p.beginReload()
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/new","params":{"cwd":"/w"}}` + "\n"))
	if got := out.String(); !strings.Contains(got, `"id":9`) || !strings.Contains(got, `"id":10`) || strings.Count(got, "The agent restarted — send your message again.") != 2 {
		t.Fatalf("request raced with reload without a retry response: %s", got)
	}
}

func TestProxyPassthroughAndReplayOnRestart(t *testing.T) {
	h := newProxyHarness(t, 2, nil)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1 := h.childIn[0]

	// initialize → forwarded to child1, response forwarded back. Inline (not h.initialize):
	// the forwarding assertions ARE this test's subject.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"x":1}}`)
	if m := method(t, readLine(t, childIn1)); m != "initialize" {
		t.Fatalf("child1 first frame = %q, want initialize", m)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"authMethods":[{"id":"x","name":"X"}]}}`)
	if id := idStr(t, readLine(t, clientOut)); id != "1" {
		t.Fatalf("client got id %q, want 1", id)
	}

	// authenticate → part of the setup handshake that must be replayed on a restart.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":"a","method":"authenticate","params":{"methodId":"x"}}`)
	if m := method(t, readLine(t, childIn1)); m != "authenticate" {
		t.Fatalf("child1 frame = %q, want authenticate", m)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":"a","result":{}}`)
	readLine(t, clientOut) // authenticate response forwarded

	// session/new → learn sessionId S1 from the response.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}`)
	if m := method(t, readLine(t, childIn1)); m != "session/new" {
		t.Fatalf("child1 frame = %q, want session/new", m)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	readLine(t, clientOut) // session/new response forwarded to client

	// A completed prompt makes the session reloadable under response-gated lifecycle state.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	if m := method(t, readLine(t, childIn1)); m != "session/prompt" {
		t.Fatalf("child1 frame = %q, want session/prompt", m)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, clientOut)
	// A later request is still in flight when this child dies.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)

	// child1 dies.
	c1.outW.Close()

	// The proxy respawns child2 and replays initialize + session/load(S1).
	childIn2 := h.childIn[1]
	var sawInit, sawAuth, sawLoad bool
	for i := 0; i < 3; i++ {
		line := readLine(t, childIn2)
		h := parse(line)
		switch h.Method {
		case "initialize":
			sawInit = true
		case "authenticate":
			sawAuth = true
		case "session/load":
			if sid := sessionID(h.Params); sid != "S1" {
				t.Fatalf("session/load sessionId = %q, want S1", sid)
			}
			sawLoad = true
		default:
			t.Fatalf("unexpected replay frame: %s", line)
		}
		// Answer the synthetic request so replay completes.
		result := `{}`
		if h.Method == "initialize" {
			result = `{"protocolVersion":1,"authMethods":[{"id":"x","name":"X"}]}`
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, string(h.ID), result))
	}
	if !sawInit || !sawAuth || !sawLoad {
		t.Fatalf("replay missing init=%v auth=%v load=%v", sawInit, sawAuth, sawLoad)
	}

	// The in-flight request (id 4) is failed back to the client so it isn't hung.
	errLine := readLine(t, clientOut)
	if id := idStr(t, errLine); id != "4" || !strings.Contains(string(errLine), `"error"`) {
		t.Fatalf("expected error response for id 4, got %s", errLine)
	}
	if update := readLine(t, clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) {
		t.Fatalf("post-swap frame = %s, want replay config update", update)
	}

	// Forwarding resumed: a new request reaches child2.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{}}`)
	if m := method(t, readLine(t, childIn2)); m != "session/prompt" {
		t.Fatalf("post-swap frame = %q, want session/prompt", m)
	}

	// Clean shutdown: closing the client makes Run return without respawning.
	if err := h.shutdown(); err != nil {
		t.Fatalf("Run returned %v, want nil on clean client close", err)
	}
}

func TestProxyReplayScopesAuthenticationToFreshProviderCapabilities(t *testing.T) {
	fixture := newFakeChild()
	child := fixture.child()
	child.Provider = "claude"
	child.Account = "default"
	p := &proxy{
		out:        io.Discard,
		initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n"),
		authentication: map[authenticationScope]authenticationState{
			{"grok", "default"}:   {"grok-login", []byte(`{"jsonrpc":"2.0","id":"g","method":"authenticate","params":{"methodId":"grok-login"}}` + "\n")},
			{"claude", "default"}: {"claude-login", []byte(`{"jsonrpc":"2.0","id":"c","method":"authenticate","params":{"methodId":"claude-login"}}` + "\n")},
		},
		sessions:     map[string]*sess{},
		byAdapter:    map[string]string{},
		sessionReqs:  map[string]sessionRequest{},
		setupReqs:    map[string]setupRequest{},
		pending:      map[string]bool{},
		unavailable:  map[string]bool{},
		forceByID:    map[string]*forceChain{},
		forceBySess:  map[string]*forceChain{},
		forceFailed:  map[string]string{},
		injected:     map[string][]byte{},
		retired:      map[string]bool{},
		reactivating: map[string]string{},
	}
	done := make(chan error, 1)
	go func() { done <- p.replay(child, bufio.NewReader(fixture.outR)) }()

	initialize := parse(readLine(t, bufio.NewReader(fixture.inR)))
	if initialize.Method != "initialize" {
		t.Fatalf("first replay method = %q, want initialize", initialize.Method)
	}
	writeLine(t, fixture.outW, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"Claude"},"authMethods":[{"id":"claude-login","name":"Claude"}]}}`, initialize.ID,
	))
	authenticate := parse(readLine(t, bufio.NewReader(fixture.inR)))
	if authenticate.Method != "authenticate" || authenticationMethodID(authenticate.Params) != "claude-login" {
		t.Fatalf("second replay frame = %s, want Claude authenticate", authenticate.Params)
	}
	writeLine(t, fixture.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, authenticate.ID))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replay did not complete after compatible provider authentication")
	}
	if !bytes.Contains(p.initResult, []byte(`"name":"Claude"`)) || !p.authMethods["claude-login"] || p.authMethods["grok-login"] {
		t.Fatalf("fresh child capabilities not retained: result=%s methods=%v", p.initResult, p.authMethods)
	}
}

func TestProxyReplaySkipsAuthenticationNoLongerAdvertised(t *testing.T) {
	fixture := newFakeChild()
	child := fixture.child()
	child.Provider = "claude"
	child.Account = "default"
	p := &proxy{
		out:        io.Discard,
		initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
		authentication: map[authenticationScope]authenticationState{
			{"claude", "default"}: {"old-login", []byte(`{"jsonrpc":"2.0","id":"a","method":"authenticate","params":{"methodId":"old-login"}}` + "\n")},
		},
		sessions: map[string]*sess{}, pending: map[string]bool{}, sessionReqs: map[string]sessionRequest{},
		byAdapter: map[string]string{}, unavailable: map[string]bool{}, retired: map[string]bool{}, reactivating: map[string]string{},
		forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{}, injected: map[string][]byte{},
	}
	done := make(chan error, 1)
	go func() { done <- p.replay(child, bufio.NewReader(fixture.outR)) }()
	initialize := parse(readLine(t, bufio.NewReader(fixture.inR)))
	writeLine(t, fixture.outW, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[{"id":"new-login","name":"New"}]}}`, initialize.ID,
	))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replay waited for an authenticate method the fresh child did not advertise")
	}
}

func TestProxyReplayDoesNotCrossAccounts(t *testing.T) {
	fixture := newFakeChild()
	child := fixture.child()
	child.Provider = "claude"
	child.Account = "work"
	p := &proxy{
		out:        io.Discard,
		initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
		authentication: map[authenticationScope]authenticationState{
			{"claude", "default"}: {"claude-login", []byte(`{"jsonrpc":"2.0","id":"a","method":"authenticate","params":{"methodId":"claude-login"}}` + "\n")},
		},
		sessions: map[string]*sess{}, pending: map[string]bool{}, sessionReqs: map[string]sessionRequest{},
		byAdapter: map[string]string{}, unavailable: map[string]bool{}, retired: map[string]bool{}, reactivating: map[string]string{},
		forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{}, injected: map[string][]byte{},
	}
	done := make(chan error, 1)
	go func() { done <- p.replay(child, bufio.NewReader(fixture.outR)) }()
	initialize := parse(readLine(t, bufio.NewReader(fixture.inR)))
	writeLine(t, fixture.outW, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[{"id":"claude-login","name":"Claude"}]}}`, initialize.ID,
	))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("work account replayed the default account's compatible authentication")
	}
}

func TestProxyReplayStopsWhenInitializeFails(t *testing.T) {
	fixture := newFakeChild()
	child := fixture.child()
	child.Provider = "claude"
	p := &proxy{
		out:            io.Discard,
		initialize:     []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
		authentication: map[authenticationScope]authenticationState{},
		sessions: map[string]*sess{
			"S1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "S1", provider: "claude"},
		},
		pending: map[string]bool{}, sessionReqs: map[string]sessionRequest{}, byAdapter: map[string]string{},
		unavailable: map[string]bool{}, retired: map[string]bool{}, reactivating: map[string]string{},
		forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{}, injected: map[string][]byte{},
	}
	done := make(chan error, 1)
	go func() { done <- p.replay(child, bufio.NewReader(fixture.outR)) }()
	initialize := parse(readLine(t, bufio.NewReader(fixture.inR)))
	writeLine(t, fixture.outW, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"unsupported protocol"}}`, initialize.ID,
	))
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "initialize failed") {
			t.Fatalf("replay error = %v, want initialize failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replay sent session traffic after initialize failed")
	}
}

func TestProxySerializesAuthenticationMutationsPerProviderAccount(t *testing.T) {
	h := newProxyHarness(t, 1, nil)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":1,"result":{"authMethods":[{"id":"login"}]}}`)
	readLine(t, h.clientOut)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"login"}}`)
	if got := method(t, readLine(t, h.childIn[0])); got != "authenticate" {
		t.Fatalf("first auth mutation = %q, want authenticate", got)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"logout","params":{}}`)
	busy := readLine(t, h.clientOut)
	if idStr(t, busy) != "3" || !strings.Contains(string(busy), "already in progress") {
		t.Fatalf("concurrent logout response = %s", busy)
	}

	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":2,"result":{}}`)
	readLine(t, h.clientOut)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"logout","params":{}}`)
	if got := method(t, readLine(t, h.childIn[0])); got != "logout" {
		t.Fatalf("serialized auth mutation = %q, want logout", got)
	}
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":4,"result":{}}`)
	readLine(t, h.clientOut)

	if err := h.shutdown(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func TestProxySerializesResponseRecoveryWithEditorControl(t *testing.T) {
	responseEntered := make(chan struct{})
	releaseResponse := make(chan struct{})
	editorEntered := make(chan struct{})
	hooks := &Hooks{
		ToEditor: func(line []byte) ([]byte, bool) {
			if string(trimQuotes(parse(line).ID)) == "9" {
				close(responseEntered)
				<-releaseResponse
			}
			return line, false
		},
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			h := parse(line)
			if h.Method != "coop/test" {
				return false, nil, nil, false
			}
			close(editorEntered)
			return true, successResponse(string(h.ID)), nil, false
		},
	}
	h := newProxyHarness(t, 1, hooks)
	h.initialize(0)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":9,"method":"custom","params":{}}`)
	readLine(t, h.childIn[0])
	const upstreamMessage = "authentication required"
	upstreamData := json.RawMessage(`{"account":"work","retryable":false}`)
	responseWritten := writeLineAsync(h.children[0].outW, `{"jsonrpc":"2.0","id":9,"error":{"code":-32000,"message":"authentication required","data":{"account":"work","retryable":false}}}`)
	select {
	case <-responseEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("response did not enter ToEditor")
	}
	requestWritten := writeLineAsync(h.clientIn, `{"jsonrpc":"2.0","id":10,"method":"coop/test","params":{}}`)
	select {
	case <-editorEntered:
		t.Fatal("editor control entered while response recovery still owned the controller")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseResponse)
	if err := <-responseWritten; err != nil {
		t.Fatal(err)
	}
	firstResponse := readLine(t, h.clientOut)
	if id := idStr(t, firstResponse); id != "9" {
		t.Fatalf("first editor response id = %q, want 9", id)
	}
	var forwarded struct {
		JSONRPC string `json:"jsonrpc"`
		Error   struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(firstResponse, &forwarded); err != nil {
		t.Fatalf("decode forwarded authentication error: %v", err)
	}
	if forwarded.JSONRPC != "2.0" || forwarded.Error.Code != -32000 || forwarded.Error.Message != upstreamMessage || !bytes.Equal(forwarded.Error.Data, upstreamData) {
		t.Fatalf("forwarded authentication error changed: %s", firstResponse)
	}
	select {
	case <-editorEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("editor control did not resume after response recovery")
	}
	if err := <-requestWritten; err != nil {
		t.Fatal(err)
	}
	if id := idStr(t, readLine(t, h.clientOut)); id != "10" {
		t.Fatalf("second editor response id = %q, want 10", id)
	}
	if err := h.shutdown(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func TestProxyRejectsStaleLiveAuthenticationMethod(t *testing.T) {
	h := newProxyHarness(t, 1, nil)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"authMethods":[{"id":"claude-login","name":"Claude"}]}}`)
	readLine(t, h.clientOut)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"grok-login"}}`)
	errLine := readLine(t, h.clientOut)
	if id := idStr(t, errLine); id != "2" || !strings.Contains(string(errLine), "not advertised") || !strings.Contains(string(errLine), "coop login") {
		t.Fatalf("stale authenticate response = %s", errLine)
	}
	if err := h.shutdown(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func method(t *testing.T, line []byte) string { t.Helper(); return parse(line).Method }

func idStr(t *testing.T, line []byte) string {
	t.Helper()
	var m struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("bad json %s: %v", line, err)
	}
	return string(m.ID)
}

func TestProxySessionSetupDuringSwitchReportsTemporaryWait(t *testing.T) {
	var output bytes.Buffer
	session := &sess{adapterID: "N1", provider: "claude", turned: true}
	p := &proxy{out: &output, restarting: true, sessions: map[string]*sess{"S1": session}, pending: map[string]bool{}}
	line := []byte(`{"jsonrpc":"2.0","id":19,"method":"session/load","params":{"cwd":"/work","mcpServers":[],"sessionId":"S1"}}` + "\n")
	p.forwardClient(line, originEditor)
	response := parse(output.Bytes())
	var rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response.Error, &rpcError); err != nil {
		t.Fatal(err)
	}
	if rpcError.Code != -32603 || !strings.Contains(strings.ToLower(rpcError.Message), "switch") || !strings.Contains(strings.ToLower(rpcError.Message), "retry") || strings.Contains(rpcError.Message, "new thread") {
		t.Fatalf("switching setup lacks transient guidance: %s", output.Bytes())
	}
	if session.adapterID != "N1" || session.provider != "claude" || p.pending["19"] {
		t.Fatal("switching refusal changed the binding or retained a pending request")
	}
	input := &recordingWriteCloser{}
	p.child, p.restarting = &Child{In: input, Provider: "claude"}, false
	p.forwardClient(line, originEditor)
	if sessionID(parse(input.Bytes()).Params) != "N1" || p.sessionReqs["19"].provider != "claude" {
		t.Fatal("ready replacement did not receive the original native binding")
	}
	output.Reset()
	p.child = nil
	p.forwardClient(line, originEditor)
	if err := json.Unmarshal(parse(output.Bytes()).Error, &rpcError); err != nil {
		t.Fatal(err)
	}
	if rpcError.Code != -32002 || !strings.Contains(rpcError.Message, "new thread") || !strings.Contains(rpcError.Message, "provider claude.") {
		t.Fatalf("non-switching unavailable response changed: %s", output.Bytes())
	}
}

func TestCoopErrorResponsesUseInternalErrorCodeAndPreserveRequestIDs(t *testing.T) {
	tests := []struct {
		name    string
		respond func(string) []byte
		message string
	}{
		{
			name:    "restart",
			respond: errorResponse,
			message: "The agent restarted — send your message again.",
		},
		{
			name:    "switch pending",
			respond: switchPendingResponse,
			message: "The agent is switching. Wait for the switch to finish, then retry this request.",
		},
		{
			name:    "no box",
			respond: noBoxResponse,
			message: "co:op could not start this project's box, so this request has nowhere to go. The reason is in the agent log.",
		},
	}
	ids := []struct {
		name string
		arg  string
		want string
	}{
		{name: "numeric", arg: "19", want: "19"},
		{name: "string", arg: `"request-19"`, want: `"request-19"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, id := range ids {
				t.Run(id.name, func(t *testing.T) {
					got := tt.respond(id.arg)
					if !bytes.HasSuffix(got, []byte("\n")) {
						t.Fatalf("response lacks trailing newline: %q", got)
					}
					var response struct {
						JSONRPC string          `json:"jsonrpc"`
						ID      json.RawMessage `json:"id"`
						Error   struct {
							Code    int    `json:"code"`
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(got, &response); err != nil {
						t.Fatalf("decode response %q: %v", got, err)
					}
					if response.JSONRPC != "2.0" || !bytes.Equal(response.ID, []byte(id.want)) || response.Error.Code != -32603 || response.Error.Message != tt.message {
						t.Fatalf("response = %s; want JSON-RPC 2.0 id %s, code -32603, message %q", got, id.want, tt.message)
					}
				})
			}
		})
	}
}

// TestProxyResumePromptReinjectsAfterRestart: after a restart replays a session, a non-nil
// ResumePrompt is fed through the client path — reaching the new box remapped + tracked — and its
// response reaches the editor, completing the turn transparently (coop's rate-limit auto-resend).
func TestProxyResumePromptReinjectsAfterRestart(t *testing.T) {
	t.Run("editor", func(t *testing.T) { resumeAfterRestart(t, false) })
	t.Run("desktop", func(t *testing.T) { resumeAfterRestart(t, true) })
}

func resumeAfterRestart(t *testing.T, desktop bool) {
	var editorPrompts atomic.Int32
	var forwardedPrompts atomic.Int32
	var readyCalls atomic.Int32
	var resumeCalls atomic.Int32
	resumeAdmitted := make(chan struct{})
	hooks := &Hooks{
		DesktopOptions: desktop,
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			if parse(line).Method == "session/prompt" {
				editorPrompts.Add(1)
			}
			return false, nil, nil, false
		},
		PromptForwarded: func(line []byte, _ bool) {
			if parse(line).Method == "session/prompt" {
				if forwardedPrompts.Add(1) == 2 {
					close(resumeAdmitted)
				}
			}
		},
		SessionReady: func(sid string) [][]byte {
			if readyCalls.Add(1) == 2 {
				return [][]byte{[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"coop-inject-resume-setting","method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"target"}}`+"\n", sid))}
			}
			return nil
		},
		ResumePrompt: func(sid string) []byte {
			if sid == "S1" {
				resumeCalls.Add(1)
				return []byte(`{"jsonrpc":"2.0","id":"resume-9","method":"session/prompt","params":{"sessionId":"S1","prompt":[{"type":"text","text":"again"}]}}` + "\n")
			}
			return nil
		},
	}
	h := newProxyHarness(t, 2, hooks)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	h.initialize(0)
	h.newSession(0, "S1")

	// The first prompt is still in flight when the child dies, so it has not yet established a
	// reloadable transcript. Replay creates a fresh native session before resending the prompt.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)

	// child1 dies → replay initialize + session/new on child2.
	c1.outW.Close()
	for {
		h := parse(readLine(t, childIn2))
		result := `{}`
		if h.Method == "session/new" {
			result = `{"sessionId":"S1b"}`
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, string(h.ID), result))
		if h.Method == "session/new" {
			break
		}
	}

	// swapChild fails the in-flight id 3 → drain it first (it's written before the resume is queued).
	if id := idStr(t, readLine(t, clientOut)); id != "3" {
		t.Fatalf("expected in-flight id 3 failed on swap, got %q", id)
	}

	// The replay installs target settings before publishing the child. The synthetic resume is held
	// behind that chain and has neither re-entered FromEditor nor been admitted as pending yet.
	settingLine := readLine(t, childIn2)
	setting := parse(settingLine)
	if setting.Method != "session/set_config_option" || string(trimQuotes(setting.ID)) != "coop-inject-resume-setting" {
		t.Fatalf("frame before resume = %s, want target setting", settingLine)
	}
	if editorPrompts.Load() != 1 || forwardedPrompts.Load() != 1 {
		t.Fatalf("before setting ack: FromEditor=%d admitted=%d, want 1/1", editorPrompts.Load(), forwardedPrompts.Load())
	}
	if desktop {
		writeLine(t, c2.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1b","update":{"sessionUpdate":"config_option_update","configOptions":[]}}}`)
		writeLine(t, c2.outW, `{"jsonrpc":"2.0","id":"coop-inject-resume-setting","result":{"configOptions":[{"id":"fast-mode","currentValue":"ultrafast"}]}}`)
		if update := readLine(t, clientOut); !strings.Contains(string(update), `"currentValue":"ultrafast"`) || sessionID(parse(update).Params) != "S1" {
			t.Fatalf("first desktop toolbar must report the settled speed on the editor session: %s", update)
		}
	} else {
		// Ordinary editors see the toolbar before the replacement starts pumping setting responses.
		if update := readLine(t, clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) {
			t.Fatalf("frame before setting response = %s, want replay config update", update)
		}
		writeLine(t, c2.outW, `{"jsonrpc":"2.0","id":"coop-inject-resume-setting","result":{}}`)
	}

	// After the swap, ResumePrompt fires: the prompt is re-injected to the new box.
	fr := parse(readLine(t, childIn2))
	if fr.Method != "session/prompt" {
		t.Fatalf("resume frame = %q, want session/prompt", fr.Method)
	}
	if sid := sessionID(fr.Params); sid != "S1b" {
		t.Fatalf("resumed prompt sessionId = %q, want fresh native S1b", sid)
	}
	if string(trimQuotes(fr.ID)) != "resume-9" {
		t.Fatalf("resumed prompt id = %s, want resume-9", fr.ID)
	}
	if editorPrompts.Load() != 1 {
		t.Fatalf("FromEditor saw %d prompts, want only the real editor prompt", editorPrompts.Load())
	}
	select {
	case <-resumeAdmitted:
	case <-time.After(time.Second):
		t.Fatal("synthetic prompt was written but never admitted")
	}
	if forwardedPrompts.Load() != 2 {
		t.Fatalf("admitted prompts = %d, want real + synthetic after setting success", forwardedPrompts.Load())
	}
	if resumeCalls.Load() != 2 {
		t.Fatalf("ResumePrompt calls = %d, want reservation + final construction", resumeCalls.Load())
	}

	// Its response reaches the editor — the turn completes.
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","id":"resume-9","result":{"stopReason":"end_turn"}}`)
	line := readLine(t, clientOut)
	if !strings.Contains(string(line), "resume-9") || !strings.Contains(string(line), "result") {
		t.Fatalf("resumed prompt response never reached the editor, got %s", line)
	}

	h.shutdown()
}

func TestProxyBuildsCrossProviderResumeAfterSessionRecreated(t *testing.T) {
	var recreated atomic.Bool
	var resumeCalls atomic.Int32
	hooks := &Hooks{
		ResumePrompt: func(sid string) []byte {
			if sid != "S1" {
				return nil
			}
			resumeCalls.Add(1)
			text := "before-carry"
			if recreated.Load() {
				text = "with-carry"
			}
			return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[{"type":"text","text":%q}]}}`+"\n", text))
		},
		SessionRecreated: func(sid string) {
			if sid == "S1" {
				recreated.Store(true)
			}
		},
	}
	h := newProxyHarness(t, 2, hooks, "claude", "codex")
	h.initialize(0)
	h.newSession(0, "S1")

	// Establish a transcript, then leave the next turn in flight when the provider changes.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, h.clientOut)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	readLine(t, h.childIn[0])
	h.children[0].outW.Close()

	for i := 0; i < 2; i++ {
		frame := parse(readLine(t, h.childIn[1]))
		switch frame.Method {
		case "initialize":
			writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{}}`)
		case "session/new":
			writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"sessionId":"C2"}}`)
		default:
			t.Fatalf("cross-provider replay frame = %q", frame.Method)
		}
	}
	if update := readLine(t, h.clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) {
		t.Fatalf("post-replay frame = %s, want config update", update)
	}
	resumed := readLine(t, h.childIn[1])
	if !strings.Contains(string(resumed), "with-carry") || strings.Contains(string(resumed), "before-carry") || sessionID(parse(resumed).Params) != "C2" {
		t.Fatalf("cross-provider resend was built before carry or not remapped: %s", resumed)
	}
	if resumeCalls.Load() != 2 || !recreated.Load() {
		t.Fatalf("resume ordering = calls %d recreated %v, want reservation then post-recreate build", resumeCalls.Load(), recreated.Load())
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}`)
	if id := idStr(t, readLine(t, h.clientOut)); id != "4" {
		t.Fatalf("resumed response id = %q, want 4", id)
	}
	h.shutdown()
}

// TestProxyResumeSparesInFlightPrompt: a prompt still awaiting its response when a manual
// credential/preset switch restarts the box is NOT failed with "agent restarted" — the resume
// re-sends the ORIGINAL line, so the keep-set spares its id at the swap and the new box's answer
// completes the editor's original request. A pending request with no resend still fails fast.
func TestProxyResumeSparesInFlightPrompt(t *testing.T) {
	prompt := `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`
	var resumeCalls atomic.Int32
	hooks := &Hooks{ResumePrompt: func(sid string) []byte {
		if sid == "S1" {
			resumeCalls.Add(1)
			return []byte(prompt + "\n")
		}
		return nil
	}}
	h := newProxyHarness(t, 2, hooks)
	c2 := h.children[1]
	h.initialize(0)
	h.newSession(0, "S1")

	// The turn in flight at the switch, plus an unrelated request that nothing re-sends.
	writeLine(t, h.clientIn, prompt)
	readLine(t, h.childIn[0])
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"S1"}}`)
	readLine(t, h.childIn[0])

	// child1 dies before the first prompt succeeds → replay initialize + session/new on child2.
	h.children[0].outW.Close()
	for {
		fr := parse(readLine(t, h.childIn[1]))
		result := `{}`
		if fr.Method == "session/new" {
			result = `{"sessionId":"S1b"}`
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, string(fr.ID), result))
		if fr.Method == "session/new" {
			break
		}
	}

	// Only the non-resumed id 4 is failed at the swap; the in-flight prompt id 3 is spared.
	if id := idStr(t, readLine(t, h.clientOut)); id != "4" {
		t.Fatalf("expected only the non-resumed id 4 failed on swap, got %q", id)
	}
	if update := readLine(t, h.clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) {
		t.Fatalf("post-swap frame = %s, want replay config update", update)
	}

	// The resend reaches the new box under the editor's original id.
	fr := parse(readLine(t, h.childIn[1]))
	if fr.Method != "session/prompt" || string(fr.ID) != "3" {
		t.Fatalf("resume frame = %s %q, want session/prompt id 3", fr.ID, fr.Method)
	}
	if sid := sessionID(fr.Params); sid != "S1b" {
		t.Fatalf("resumed prompt sessionId = %q, want fresh native S1b", sid)
	}
	if resumeCalls.Load() != 2 {
		t.Fatalf("ResumePrompt calls = %d, want reservation + final construction", resumeCalls.Load())
	}

	// Its response completes the editor's original request — no -32000 ever sent for id 3.
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	line := readLine(t, h.clientOut)
	if idStr(t, line) != "3" || !strings.Contains(string(line), "end_turn") {
		t.Fatalf("in-flight prompt must complete with the resend's result, got %s", line)
	}

	h.shutdown()
}

// TestProxyReplayDropsHistoryRestream: an adapter answering a replayed session/load may first
// re-stream the stored conversation as session/update notifications. Those must NEVER reach the
// editor — it already shows the conversation, so forwarding would duplicate its view (and any
// dangling user turn the dead box persisted before a rate-limit resend would render twice; coop's
// v3 waiver of that stored duplicate leans on this drop). Post-replay updates still flow.
func TestProxyReplayDropsHistoryRestream(t *testing.T) {
	h := newProxyHarness(t, 2, nil)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	h.initialize(0)
	h.newSession(0, "S1")

	// A successful prompt makes the session reloadable; a later prompt stays in flight.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, clientOut)
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)
	c1.outW.Close() // child1 dies

	// child2 replay: on session/load, re-stream "history" BEFORE answering — like an adapter
	// replaying the stored transcript — then answer the load.
	for {
		fr := parse(readLine(t, childIn2))
		if fr.Method == "session/load" {
			writeLine(t, c2.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"marker":"replayed-history"}}}`)
			writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(fr.ID)))
			break
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(fr.ID)))
	}

	// The first thing the editor sees post-swap is the failed in-flight id 4 — NOT the re-stream.
	errLine := readLine(t, clientOut)
	if id := idStr(t, errLine); id != "4" || strings.Contains(string(errLine), "replayed-history") {
		t.Fatalf("first post-swap frame must be the failed id 4, got: %s", errLine)
	}
	if update := readLine(t, clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) || strings.Contains(string(update), "replayed-history") {
		t.Fatalf("second post-swap frame must be the replay config update, got: %s", update)
	}

	// A LIVE update after the swap still flows — proving the stream is open and only the
	// replay-time re-stream was dropped.
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"marker":"live"}}}`)
	live := readLine(t, clientOut)
	if !strings.Contains(string(live), `"live"`) || strings.Contains(string(live), "replayed-history") {
		t.Fatalf("expected the live update next, got: %s", live)
	}

	h.shutdown()
}

// TestProxyReplayForwardsConfigUpdate: the editor never sees the replayed session/load result, so the
// proxy forwards its configOptions as a config_option_update — through ToEditor, so coop's toolbar
// rewrite applies — bringing the toolbar up to the restarted box's truth (e.g. a preset's model).
func TestProxyReplayForwardsConfigUpdate(t *testing.T) {
	var sawUpdate, sawModels atomic.Bool
	hooks := &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
		if bytes.Contains(line, []byte("config_option_update")) {
			sawUpdate.Store(true) // coop's rewrite gets its look at the synthesized update
			if bytes.Contains(line, []byte(`"currentModelId":"gemini-2.5-pro"`)) && bytes.Contains(line, []byte(`"coopReplay":true`)) {
				sawModels.Store(true)
			}
		}
		return line, false
	}}
	h := newProxyHarness(t, 2, hooks)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	h.initialize(0)
	h.newSession(0, "S1")

	// A successful prompt makes the session reloadable; a later prompt remains in flight.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, clientOut)
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)

	// child1 dies → replay on child2; the load result carries the box's REAL config.
	c1.outW.Close()
	for {
		h := parse(readLine(t, childIn2))
		if h.Method == "session/load" {
			writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"model","currentValue":"claude-fable-5"}],"models":{"currentModelId":"gemini-2.5-pro","availableModels":[{"modelId":"gemini-2.5-pro","name":"Gemini 2.5 Pro"}]}}}`, string(h.ID)))
			break
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(h.ID)))
	}

	// The in-flight id 4 fails on swap, then the config update reaches the editor.
	if id := idStr(t, readLine(t, clientOut)); id != "4" {
		t.Fatalf("expected the in-flight id 4 failed first, got %q", id)
	}
	upd := readLine(t, clientOut)
	if !strings.Contains(string(upd), "config_option_update") || !strings.Contains(string(upd), "claude-fable-5") {
		t.Fatalf("expected a config_option_update with the box's model, got %s", upd)
	}
	if strings.Contains(string(upd), "coopReplay") || strings.Contains(string(upd), "currentModelId") {
		t.Fatalf("proxy-private replay metadata leaked to the editor: %s", upd)
	}
	if sid := sessionID(parse(upd).Params); sid != "S1" {
		t.Fatalf("config update sessionId = %q, want S1", sid)
	}
	if !sawUpdate.Load() || !sawModels.Load() {
		t.Error("the synthesized update must pass through ToEditor (coop's toolbar rewrite)")
	}

	h.shutdown()
}

func TestProxyReplayForwardsConfigUpdateWhenAdapterOmitsOptions(t *testing.T) {
	var sawUpdate atomic.Bool
	hooks := &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
		if bytes.Contains(line, []byte("config_option_update")) {
			sawUpdate.Store(true)
		}
		return line, false
	}}
	h := newProxyHarness(t, 2, hooks)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	h.initialize(0)
	h.newSession(0, "S1")
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, clientOut)

	// Grok-shaped replay: session/load succeeds but omits configOptions. Coop still needs a
	// post-replay toolbar refresh and a deterministic replay-complete notification.
	c1.outW.Close()
	for {
		request := parse(readLine(t, childIn2))
		if request.Method == "session/load" {
			writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(request.ID)))
			break
		}
		writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(request.ID)))
	}

	update := readLine(t, clientOut)
	if !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) ||
		!strings.Contains(string(update), `"configOptions":[]`) {
		t.Fatalf("replay without native options did not publish an empty config update: %s", update)
	}
	if sid := sessionID(parse(update).Params); sid != "S1" {
		t.Fatalf("config update sessionId = %q, want S1", sid)
	}
	if !sawUpdate.Load() {
		t.Error("the empty synthesized update must pass through ToEditor")
	}

	h.shutdown()
}

// TestProxyAutoReplyAnswersChildRequest: an agent→editor request the hook claims (a permission ask)
// is answered straight to the child and NOT forwarded to the editor; other traffic still flows.
func TestProxyAutoReplyAnswersChildRequest(t *testing.T) {
	hooks := &Hooks{AutoReply: func(line []byte) ([]byte, bool) {
		h := parse(line)
		if h.Method != "session/request_permission" {
			return nil, true
		}
		return []byte(`{"jsonrpc":"2.0","id":` + string(h.ID) + `,"result":{"outcome":{"outcome":"selected","optionId":"ok"}}}` + "\n"), false
	}}
	h := newProxyHarness(t, 1, hooks)
	c1 := h.children[0]
	childIn, clientOut := h.childIn[0], h.clientOut

	// Child asks for permission → coop answers the child directly (id 7), editor never sees the ask.
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{"options":[{"optionId":"ok","kind":"allow_once"}]}}`)
	reply := readLine(t, childIn)
	if h := parse(reply); !h.isResponse() || string(trimQuotes(h.ID)) != "7" || !strings.Contains(string(reply), "selected") {
		t.Fatalf("child did not get an id-7 allow response, got %s", reply)
	}

	// A normal notification IS forwarded — proving the stream is live and only the permission was pulled.
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1"}}`)
	if m := method(t, readLine(t, clientOut)); m != "session/update" {
		t.Fatalf("editor should see the update after the swallowed permission, got %q", m)
	}

	h.shutdown()
}

// TestProxyToEditorRestart: a ToEditor hook that returns restart=true (coop auto-rotating on a
// rate limit) forwards the line to the editor AND respawns the box, replaying the handshake.
func TestProxyToEditorRestart(t *testing.T) {
	hooks := &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
		return line, bytes.Contains(line, []byte("ratelimited")) // forward always; restart on the limit line
	}}
	h := newProxyHarness(t, 2, hooks)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	// Bring child1 up with initialize, so a restart has a handshake to replay (our sync point).
	// Inline (not h.initialize): the method assertion and non-empty result are part of the point.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if m := method(t, readLine(t, childIn1)); m != "initialize" {
		t.Fatalf("child1 frame = %q, want initialize", m)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	readLine(t, clientOut)

	// child1 emits a rate-limit error: ToEditor forwards it to the editor and flags a restart.
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":2,"error":{"message":"ratelimited"}}`)
	if id := idStr(t, readLine(t, clientOut)); id != "2" {
		t.Fatalf("the flagged line must still forward to the editor, got id %q", id)
	}

	// The proxy respawned child2 and replayed initialize — read it, answer its synthetic id so replay
	// completes and child2 goes live (proves the ToEditor restart swapped the box).
	replayed := readLine(t, childIn2)
	fr := parse(replayed)
	if fr.Method != "initialize" {
		t.Fatalf("expected initialize replayed on child2, got %q", fr.Method)
	}
	writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(fr.ID)))

	h.shutdown()
}

// TestProxyReplayWarnsOnFailedLoad: if a restored session's session/load comes back an error on the
// restarted box (e.g. its transcript wasn't on the shared store for the new credential), the loss is
// surfaced on warnOut instead of vanishing silently.
// A turned session whose session/load FAILS after a restart (a provider switch, or a lost
// transcript) is re-created fresh in a second replay round: the editor's id is remapped to the
// new box id, SessionRecreated fires (coop's cue to carry the conversation best-effort), and
// the loss is named on stderr — not a silent dead session.
func TestProxyReplayRecreatesFailedLoad(t *testing.T) {
	var buf bytes.Buffer
	old := warnOut
	warnOut = &buf
	defer func() { warnOut = old }()

	var recreated []string
	p := &proxy{
		out:         io.Discard,
		sessions:    map[string]*sess{"S1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "S1", provider: "codex", turned: true}},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
		hooks:       &Hooks{SessionRecreated: func(sid string) { recreated = append(recreated, sid) }},
	}
	fc := newFakeChild()
	fc.provider = "codex"
	br := bufio.NewReader(fc.outR)
	// Round 1: fail the synthetic session/load. Round 2: answer the re-create session/new with a
	// fresh box id, and confirm it reused the ORIGINAL params (cwd survives the provider switch).
	go func() {
		r := bufio.NewReader(fc.inR)
		line, _ := r.ReadBytes('\n')
		h := parse(line)
		writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"error":{"code":-1,"message":"no such session"}}`)
		line, _ = r.ReadBytes('\n')
		h = parse(line)
		if m := parse(line).Method; m != "session/new" {
			t.Errorf("round 2 sent %q, want session/new", m)
		}
		if !strings.Contains(string(line), `"cwd":"/w"`) {
			t.Errorf("re-create must reuse the original params, sent: %s", line)
		}
		writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"S1b"}}`)
	}()
	if err := p.replay(fc.child(), br); err != nil {
		t.Fatalf("replay returned %v", err)
	}
	if s := p.sessions["S1"]; s == nil || s.adapterID != "S1b" {
		t.Fatalf("editor session S1 must remap to the re-created box id S1b, got %+v", p.sessions["S1"])
	}
	if len(recreated) != 1 || recreated[0] != "S1" {
		t.Errorf("SessionRecreated fired %v, want exactly [S1]", recreated)
	}
	// The warning is the shared unreadable-session block: the cause the agent gave, and the fact
	// that a new session starts. It never claims the saved conversation survived.
	if !strings.Contains(buf.String(), "⚠ Could not restore the editor session") ||
		!strings.Contains(buf.String(), "Starting a new session.") ||
		!strings.Contains(buf.String(), "no such session") {
		t.Errorf("expected the unreadable-session warning, got: %q", buf.String())
	}

	// A SECOND restart before any prompt ran on S1b: the re-created session has no transcript on
	// the new box, so replay must go straight to session/new — no doomed session/load of an id
	// that was never persisted, and no repeat "did NOT reload" warning.
	buf.Reset()
	fc2 := newFakeChild()
	fc2.provider = "codex"
	br2 := bufio.NewReader(fc2.outR)
	go func() {
		r := bufio.NewReader(fc2.inR)
		line, _ := r.ReadBytes('\n')
		h := parse(line)
		if m := h.Method; m != "session/new" {
			t.Errorf("second restart sent %q, want session/new in round one", m)
		}
		writeLine(t, fc2.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"S1c"}}`)
	}()
	if err := p.replay(fc2.child(), br2); err != nil {
		t.Fatalf("second replay returned %v", err)
	}
	if s := p.sessions["S1"]; s == nil || s.adapterID != "S1c" {
		t.Fatalf("second restart must remap S1 to S1c, got %+v", p.sessions["S1"])
	}
	if strings.Contains(buf.String(), "did not reload") {
		t.Errorf("second restart must not attempt (and fail) a load, got: %q", buf.String())
	}
}

func TestProxyReplayForceRecreatesSameProviderSession(t *testing.T) {
	for _, turned := range []bool{false, true} {
		t.Run(fmt.Sprintf("turned=%v", turned), func(t *testing.T) {
			var recreated []string
			p := &proxy{
				out: io.Discard,
				sessions: map[string]*sess{"S1": {
					params: json.RawMessage(`{"cwd":"/w","mcpServers":[]}`), adapterID: "OLD", provider: "grok", turned: turned,
				}},
				byAdapter:   map[string]string{"OLD": "S1"},
				sessionReqs: map[string]sessionRequest{},
				pending:     map[string]bool{},
				hooks: &Hooks{
					ShouldRecreateSession: func(sid string) bool { return sid == "S1" },
					SessionRecreated:      func(sid string) { recreated = append(recreated, sid) },
				},
			}
			fc := newFakeChild()
			child := fc.child()
			child.Provider = "grok"
			br := bufio.NewReader(fc.outR)
			go func() {
				r := bufio.NewReader(fc.inR)
				line, _ := r.ReadBytes('\n')
				h := parse(line)
				if h.Method != "session/new" || strings.Contains(string(line), "OLD") {
					t.Errorf("forced replay sent %s, want session/new without the old native id", line)
				}
				writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"NEW"}}`)
			}()
			if err := p.replay(child, br); err != nil {
				t.Fatalf("replay returned %v", err)
			}
			if s := p.sessions["S1"]; s == nil || s.adapterID != "NEW" || s.provider != "grok" {
				t.Fatalf("stable editor session was not rebound to fresh native id: %+v", s)
			}
			if !slices.Equal(recreated, []string{"S1"}) {
				t.Fatalf("SessionRecreated = %v, want [S1]", recreated)
			}
		})
	}
}

func TestProxyReplayCommitsBindingsOnlyAfterCandidateCompletes(t *testing.T) {
	var recreated atomic.Int32
	p := &proxy{
		out: io.Discard,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/one"}`), adapterID: "A1", provider: "claude", turned: true},
			"E2": {params: json.RawMessage(`{"cwd":"/two"}`), adapterID: "A2", provider: "claude", turned: true},
		},
		byAdapter: map[string]string{}, retired: map[string]bool{}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		hooks: &Hooks{SessionRecreated: func(string) { recreated.Add(1) }},
	}
	failed := newFakeChild()
	failedChild := failed.child()
	failedChild.Provider = "codex"
	go func() {
		r := bufio.NewReader(failed.inR)
		line, _ := r.ReadBytes('\n')
		h := parse(line)
		eid, _ := strings.CutPrefix(string(trimQuotes(h.ID)), replayPrefix+"new-")
		writeLine(t, failed.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"abandoned-`+eid+`"}}`)
		_, _ = r.ReadBytes('\n')
		failed.outW.Close() // the second session never establishes: abandon the whole candidate
	}()
	if err := p.replay(failedChild, bufio.NewReader(failed.outR)); err != nil {
		t.Fatalf("failed candidate replay returned %v", err)
	}
	if p.sessions["E1"].provider != "claude" || p.sessions["E2"].provider != "claude" ||
		strings.HasPrefix(p.sessions["E1"].adapterID, "abandoned-") || strings.HasPrefix(p.sessions["E2"].adapterID, "abandoned-") {
		t.Fatalf("partial candidate bindings escaped: E1=%+v E2=%+v", p.sessions["E1"], p.sessions["E2"])
	}
	if recreated.Load() != 0 {
		t.Fatalf("partial candidate fired SessionRecreated %d times", recreated.Load())
	}

	good := newFakeChild()
	goodChild := good.child()
	goodChild.Provider = "codex"
	go func() {
		r := bufio.NewReader(good.inR)
		for i := 0; i < 2; i++ {
			line, _ := r.ReadBytes('\n')
			h := parse(line)
			eid, _ := strings.CutPrefix(string(trimQuotes(h.ID)), replayPrefix+"new-")
			writeLine(t, good.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"C-`+eid+`"}}`)
		}
	}()
	if err := p.replay(goodChild, bufio.NewReader(good.outR)); err != nil {
		t.Fatalf("complete candidate replay returned %v", err)
	}
	if p.sessions["E1"].adapterID != "C-E1" || p.sessions["E2"].adapterID != "C-E2" ||
		p.sessions["E1"].provider != "codex" || p.sessions["E2"].provider != "codex" {
		t.Fatalf("complete candidate did not commit atomically: E1=%+v E2=%+v", p.sessions["E1"], p.sessions["E2"])
	}
	if recreated.Load() != 2 {
		t.Fatalf("complete candidate fired SessionRecreated %d times, want 2", recreated.Load())
	}
}

// If even the second-round session/new fails, the session is genuinely gone — loud warn, no
// remap, no SessionRecreated (there is nothing to carry the conversation INTO).
func TestProxyReplayRecreateFails(t *testing.T) {
	var buf bytes.Buffer
	old := warnOut
	warnOut = &buf
	defer func() { warnOut = old }()

	var recreated []string
	var editor bytes.Buffer
	p := &proxy{
		out:         &editor,
		sessions:    map[string]*sess{"S1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "S1", provider: "codex", turned: true}},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
		hooks:       &Hooks{SessionRecreated: func(sid string) { recreated = append(recreated, sid) }},
	}
	fc := newFakeChild()
	fc.provider = "codex"
	br := bufio.NewReader(fc.outR)
	go func() {
		r := bufio.NewReader(fc.inR)
		for i := 0; i < 2; i++ { // fail the load, then fail the re-create too
			line, _ := r.ReadBytes('\n')
			h := parse(line)
			writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"error":{"code":-1,"message":"broken box"}}`)
		}
	}()
	if err := p.replay(fc.child(), br); err != nil {
		t.Fatalf("replay returned %v", err)
	}
	if s := p.sessions["S1"]; s == nil || s.adapterID != "S1" {
		t.Fatalf("a failed re-create must not remap, got %+v", p.sessions["S1"])
	}
	if !p.unavailable["S1"] {
		t.Fatal("a session that failed load and re-create remained routable on the new child")
	}
	if len(recreated) != 0 {
		t.Errorf("SessionRecreated fired %v for a failed re-create, want none", recreated)
	}
	if !strings.Contains(buf.String(), "✗ Could not restore the editor session") ||
		!strings.Contains(buf.String(), "The agent could not reopen the session after its box restarted.") {
		t.Errorf("expected the re-create failure block, got: %q", buf.String())
	}

	// A failed replay cannot make the editor thread immortal. Close is handled locally and retains
	// the unbound marker; delete drops it locally and asks the same-provider child to clean up its
	// native identity best-effort.
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/close","params":{"sessionId":"S1"}}` + "\n"))
	if s := p.sessions["S1"]; s == nil || !s.closed || !p.unavailable["S1"] {
		t.Fatalf("local close after failed replay left session active/unavailable: %+v unavailable=%v", s, p.unavailable)
	}
	if !strings.Contains(editor.String(), `"id":9,"result":{}`) {
		t.Fatalf("local close did not answer the editor: %q", editor.String())
	}
	cleanup := &recordingWriteCloser{}
	p.child.In = cleanup
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/delete","params":{"sessionId":"S1"}}` + "\n"))
	if p.sessions["S1"] != nil || p.unavailable["S1"] {
		t.Fatalf("delete after local close retained failed identity: sessions=%v unavailable=%v", p.sessions, p.unavailable)
	}
	if !strings.Contains(editor.String(), `"id":10,"result":{}`) {
		t.Fatalf("delete after local close did not answer the editor: %q", editor.String())
	}
	if !strings.Contains(cleanup.String(), `"method":"session/delete"`) || !strings.Contains(cleanup.String(), `"sessionId":"S1"`) {
		t.Fatalf("delete after failed replay did not request native cleanup: %q", cleanup.String())
	}
}

func TestProxyDeletesUnavailableForeignSessionLocally(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out:         &out,
		child:       &Child{Provider: "codex"},
		sessions:    map[string]*sess{"S1": {adapterID: "CLAUDE-NATIVE", provider: "claude", turned: true}},
		byAdapter:   map[string]string{"CLAUDE-NATIVE": "S1"},
		unavailable: map[string]bool{"S1": true},
		retired:     map[string]bool{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
	}
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/delete","params":{"sessionId":"S1"}}` + "\n"))
	if p.sessions["S1"] != nil || p.byAdapter["CLAUDE-NATIVE"] != "" || p.unavailable["S1"] {
		t.Fatalf("local delete retained foreign unavailable identity: sessions=%v byAdapter=%v unavailable=%v", p.sessions, p.byAdapter, p.unavailable)
	}
	if p.retired["CLAUDE-NATIVE"] {
		t.Fatal("foreign native id was retired against the current provider generation")
	}
	if !strings.Contains(out.String(), `"id":10,"result":{}`) {
		t.Fatalf("local delete did not answer the editor: %q", out.String())
	}
}

func TestProxyBestEffortDeletesUnavailableSameProviderSession(t *testing.T) {
	fc := newFakeChild()
	child := fc.child()
	child.Provider = "codex"
	var out bytes.Buffer
	p := &proxy{
		out:         &out,
		child:       child,
		generation:  3,
		sessions:    map[string]*sess{"S1": {adapterID: "CODEX-NATIVE", provider: "codex", turned: true}},
		byAdapter:   map[string]string{"CODEX-NATIVE": "S1"},
		unavailable: map[string]bool{"S1": true},
		retired:     map[string]bool{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
	}
	done := make(chan struct{})
	go func() {
		p.fromClient([]byte(`{"jsonrpc":"2.0","id":11,"method":"session/delete","params":{"sessionId":"S1"}}` + "\n"))
		close(done)
	}()
	cleanup := parse(readLine(t, bufio.NewReader(fc.inR)))
	<-done
	if cleanup.Method != "session/delete" || sessionID(cleanup.Params) != "CODEX-NATIVE" ||
		!strings.HasPrefix(string(trimQuotes(cleanup.ID)), InjectPrefix+"delete-") {
		t.Fatalf("best-effort provider cleanup = method %q id %s params %s", cleanup.Method, cleanup.ID, cleanup.Params)
	}
	if p.sessions["S1"] != nil || !strings.Contains(out.String(), `"id":11,"result":{}`) {
		t.Fatalf("same-provider unavailable delete did not complete locally: sessions=%v out=%q", p.sessions, out.String())
	}
}

// TestProxyReplayTimeoutFailsPending: a restarted child that never answers the replay handshake
// (a hang, not a crash) must not freeze the editor — replay times out, the in-flight request is
// failed back, and Run gives up with an error instead of blocking forever.
func TestProxyReplayTimeoutFailsPending(t *testing.T) {
	orig1, orig2 := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 150*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { replayStartupGrace, replayIdleTimeout = orig1, orig2 })

	h := newProxyHarness(t, 2, nil)
	c1 := h.children[0]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1 := h.childIn[0]

	// Bring child1 up with one in-flight request, then kill it.
	h.initialize(0)
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{}}`)
	readLine(t, childIn1)
	c1.outW.Close() // child1 dies

	// child2 receives the replayed initialize but NEVER answers (a hang). Drain its input so the
	// replay writer isn't blocked, then let the timeout fire.
	childIn2 := h.childIn[1]
	h.readers.Add(1)
	go func() {
		defer h.readers.Done()
		for {
			if _, err := childIn2.ReadBytes('\n'); err != nil {
				return
			}
		}
	}()

	// The in-flight request is failed back to the editor (not left hanging)...
	if id := idStr(t, readLine(t, clientOut)); id != "2" {
		t.Fatalf("expected error response for the in-flight id 2, got id %q", id)
	}
	// ...and Run gives up rather than blocking forever on the hung child.
	select {
	case err := <-h.done:
		if err == nil {
			t.Fatal("expected a non-nil error when replay times out")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not give up on a hung replay")
	}
}

// TestFailAllPendingClearsSessionReqs: a session mutation in flight when the child dies must not
// leak into the next generation, where its JSON-RPC id may be reused.
func TestFailAllPendingClearsSessionReqs(t *testing.T) {
	p := &proxy{
		out:         io.Discard,
		sessions:    map[string]*sess{},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{`"7"`: {method: "session/new", params: json.RawMessage(`{"cwd":"/w"}`)}},
		pending:     map[string]bool{`"7"`: true},
	}
	p.failAllPending()
	if len(p.sessionReqs) != 0 {
		t.Errorf("failAllPending should clear staged session requests, got %v", p.sessionReqs)
	}
	if len(p.pending) != 0 {
		t.Errorf("failAllPending should clear pending, got %v", p.pending)
	}
}

// A setting the editor picks while a switch has no box goes to SwitchSetting, whose answer the editor
// gets instead of the retry error; once a box runs, the same request takes the normal path again.
func TestProxySettingDuringSwitchGoesToSwitchSetting(t *testing.T) {
	var output bytes.Buffer
	var kept [][]byte
	p := &proxy{
		out: &output, restarting: true, pending: map[string]bool{},
		sessions: map[string]*sess{"S1": {adapterID: "S1", provider: "claude"}},
		hooks: &Hooks{SwitchSetting: func(line []byte) []byte {
			kept = append(kept, line)
			return []byte(`{"jsonrpc":"2.0","id":5,"result":{}}` + "\n")
		}},
	}
	set := []byte(`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"model","value":"sonnet"}}` + "\n")
	p.forwardClient(set, originEditor)
	if response := parse(output.Bytes()); len(kept) != 1 || string(response.ID) != "5" || len(response.Error) != 0 {
		t.Fatalf("a setting during the switch was not answered by SwitchSetting: kept=%d out=%s", len(kept), output.Bytes())
	}
	if len(p.pending) != 0 {
		t.Fatalf("a kept setting must not wait for a box answer: %v", p.pending)
	}

	// A refused setting keeps the retry answer.
	output.Reset()
	p.hooks.SwitchSetting = func([]byte) []byte { return nil }
	p.forwardClient(set, originEditor)
	if response := parse(output.Bytes()); string(response.ID) != "5" || !strings.Contains(string(response.Error), "switching") {
		t.Fatalf("a refused setting must get the switching error, got %s", output.Bytes())
	}

	input := &recordingWriteCloser{}
	p.child, p.restarting, kept = &Child{In: input, Provider: "claude"}, false, nil
	p.hooks.SwitchSetting = func(line []byte) []byte { kept = append(kept, line); return line }
	p.forwardClient(set, originEditor)
	if len(kept) != 0 || !bytes.Contains(input.Bytes(), []byte(`"value":"sonnet"`)) {
		t.Fatalf("with a box running the setting must reach it: kept=%d box=%s", len(kept), input.Bytes())
	}
}

func TestFailAllPendingFailsRestartHeldPrompts(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out:        &out,
		restarting: true,
		restartHeld: map[restartHeldKey]clientLine{{id: "S1"}: {
			line: []byte(`{"jsonrpc":"2.0","id":8,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}` + "\n"),
		}},
		restartHeldLen: 1,
		pending:        map[string]bool{},
		sessionReqs:    map[string]sessionRequest{},
		setupReqs:      map[string]setupRequest{},
	}
	p.failAllPending()
	response := parse(out.Bytes())
	if string(response.ID) != "8" || len(response.Error) == 0 {
		t.Fatalf("held prompt failure = %s, want JSON-RPC error for id 8", out.String())
	}
	if p.restarting || len(p.restartHeld) != 0 {
		t.Fatalf("failed replacement retained restart admission state: restarting=%v held=%d", p.restarting, len(p.restartHeld))
	}
}

func TestProxyRestartPromptQueueRejectsDuplicateAndOversize(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out:         &out,
		restarting:  true,
		restartHeld: map[restartHeldKey]clientLine{},
		sessions: map[string]*sess{
			"S1": {adapterID: "S1"},
			"S2": {adapterID: "S2"},
		},
		unavailable: map[string]bool{},
	}
	first := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}` + "\n")
	p.forwardClient(first, originEditor)
	if len(p.restartHeld) != 1 || out.Len() != 0 {
		t.Fatalf("first restart prompt was not held: held=%d out=%s", len(p.restartHeld), out.String())
	}
	p.forwardClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`+"\n"), originEditor)
	if response := parse(out.Bytes()); string(response.ID) != "2" || len(response.Error) == 0 {
		t.Fatalf("duplicate restart prompt response = %s, want error for id 2", out.String())
	}

	out.Reset()
	largeText := strings.Repeat("x", maxRestartHeldBytes)
	large := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S2","prompt":[{"type":"text","text":"%s"}]}}`+"\n", largeText))
	p.forwardClient(large, originEditor)
	if response := parse(out.Bytes()); string(response.ID) != "3" || len(response.Error) == 0 {
		t.Fatalf("oversize restart prompt response id/error = %s", out.String())
	}
	if len(p.restartHeld) != 1 {
		t.Fatalf("rejected restart prompts changed queue size to %d, want 1", len(p.restartHeld))
	}
}

func TestSwapChildRebindsStagedMutationForKeptResumeID(t *testing.T) {
	p := &proxy{
		out:         io.Discard,
		generation:  1,
		sessions:    map[string]*sess{},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{`"7"`: {method: "session/prompt", editorID: "S1", generation: 1}},
		pending:     map[string]bool{`"7"`: true},
	}
	fc := newFakeChild()
	p.swapChild(fc.child(), map[string]bool{`"7"`: true}, nil, nil)
	request, retained := p.sessionReqs[`"7"`]
	if !retained || !p.pending[`"7"`] || request.method != "session/prompt" || request.editorID != "S1" || request.generation != 2 {
		t.Fatalf("kept resume was not rebound to the new generation: request=%+v pending=%v", request, p.pending)
	}
}

func TestProxyRejectsStagedSessionMutationFromAnotherGeneration(t *testing.T) {
	fc := newFakeChild()
	child := fc.child()
	var out bytes.Buffer
	p := &proxy{
		out:         &out,
		child:       child,
		generation:  2,
		sessions:    map[string]*sess{},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{`7`: {method: "session/new", provider: "codex", generation: 1}},
		pending:     map[string]bool{`7`: true},
		retired:     map[string]bool{},
	}
	done := make(chan struct{})
	go func() {
		p.pumpChild(child, bufio.NewReader(fc.outR))
		close(done)
	}()
	writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":7,"result":{"sessionId":"STALE"}}`)
	fc.outW.Close()
	<-done
	if p.sessions["STALE"] != nil || len(p.sessionReqs) != 0 || len(p.pending) != 0 {
		t.Fatalf("stale staged mutation committed across generations: sessions=%v requests=%v pending=%v", p.sessions, p.sessionReqs, p.pending)
	}
}

// TestSwapChildPublishesAndFailsAtomically guards the swap-window double-reply: a swap must
// publish the new child AND fail the in-flight requests as one step. With the two split, a request
// arriving in the gap was routed to the now-live child AND failed — a duplicate response and a
// re-run prompt. Here an in-flight id is failed exactly once, the new child goes live, and a
// request that lands after the swap reaches the live child and is NOT failed.
func TestSwapChildPublishesAndFailsAtomically(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out:         &out,
		sessions:    map[string]*sess{},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{`"1"`: {method: "session/new", params: json.RawMessage(`{"cwd":"/w"}`)}},
		pending:     map[string]bool{`"1"`: true},
	}
	fc := newFakeChild()
	c := fc.child()
	p.swapChild(c, nil, nil, nil)

	if p.child != c {
		t.Error("swapChild did not publish the new child as live")
	}
	if len(p.pending) != 0 || len(p.sessionReqs) != 0 {
		t.Errorf("swapChild should clear pending+sessionReqs, got pending=%v sessionReqs=%v", p.pending, p.sessionReqs)
	}
	if got := out.String(); strings.Count(got, `"id":"1"`) != 1 {
		t.Errorf("in-flight id 1 should be failed exactly once, got: %q", got)
	}

	// A request arriving after the swap routes to the live child and is not failed.
	go p.fromClient([]byte(`{"jsonrpc":"2.0","id":"2","method":"session/prompt","params":{}}` + "\n"))
	if got := readLine(t, bufio.NewReader(fc.inR)); !strings.Contains(string(got), `"id":"2"`) {
		t.Errorf("post-swap request should reach the live child, got: %q", got)
	}
	if strings.Contains(out.String(), `"id":"2"`) {
		t.Error("post-swap request must NOT be failed — the live child answers it")
	}
}

func TestProxyGivesUpOnRapidFailures(t *testing.T) {
	clientInR, _ := io.Pipe() // editor never sends or closes; the children just die
	spawns := 0
	factory := func(context.Context) (*Child, error) {
		spawns++
		pr, pw := io.Pipe()
		pw.Close() // Out is immediately EOF: the child "dies" instantly
		_, inW := io.Pipe()
		return &Child{In: inW, Out: pr, Stop: func() { inW.Close() }}, nil
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), clientInR, io.Discard, factory, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a give-up error after rapid failures")
		}
		if spawns < maxRapidFails {
			t.Fatalf("gave up after %d spawns, want >= %d", spawns, maxRapidFails)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not give up on rapidly-failing children")
	}
}

// TestWithSessionID: the sessionId rewrite replaces params.sessionId, preserves the rest, and leaves
// a line with no params untouched.
func TestWithSessionID(t *testing.T) {
	out := withSessionID([]byte(`{"jsonrpc":"2.0","method":"session/prompt","params":{"sessionId":"A","foo":1}}`+"\n"), "B")
	if sid := sessionID(parse(out).Params); sid != "B" {
		t.Errorf("sessionId = %q, want B", sid)
	}
	if !bytes.Contains(out, []byte(`"foo":1`)) {
		t.Errorf("other params dropped: %s", out)
	}
	noParams := []byte(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n")
	if got := withSessionID(noParams, "B"); !bytes.Equal(got, noParams) {
		t.Errorf("a line with no params was changed: %s", got)
	}
}

// TestProxyRecreatesTurnlessSession: a coop-driven switch (or box death) BEFORE the first prompt
// re-creates the turn-less session on the new box under a fresh id and remaps it, so the editor's
// original id keeps working — no "Session not found". (A session that HAS turned is reloaded instead;
// that path is covered by TestProxyPassthroughAndReplayOnRestart, whose in-flight prompt marks it.)
func TestProxyRecreatesTurnlessSession(t *testing.T) {
	orig1, orig2 := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 2*time.Second, 2*time.Second
	t.Cleanup(func() { replayStartupGrace, replayIdleTimeout = orig1, orig2 })

	// A coop-driven switch: an editor line carrying "__switch__" is handled here and restarts the box.
	hooks := &Hooks{FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
		if bytes.Contains(line, []byte("__switch__")) {
			return true, nil, nil, true
		}
		return false, nil, nil, false
	}}
	h := newProxyHarness(t, 2, hooks)
	c1, c2 := h.children[0], h.children[1]
	clientInW, clientOut := h.clientIn, h.clientOut
	childIn1, childIn2 := h.childIn[0], h.childIn[1]

	h.initialize(0)

	// session/new → box assigns S1. NO prompt follows, so the session is turn-less. Inline
	// (not h.newSession): the response-id assertion is this test's own sync point.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	if id := idStr(t, readLine(t, clientOut)); id != "2" {
		t.Fatalf("session/new response id = %q, want 2", id)
	}

	// An in-flight (non-prompt) request so the swap has something to fail — our sync point for "the
	// new box is live" — without marking the session turned.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"model","value":"x"}}`)
	readLine(t, childIn1) // reaches child1, which never answers it

	// The switch, before any prompt → restart.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"configId":"__switch__"}}`)

	// child2 replay: initialize (setup) + session/new (re-create the turn-less S1, NOT session/load).
	reNew := false
	for i := 0; i < 2; i++ {
		fr := parse(readLine(t, childIn2))
		switch fr.Method {
		case "initialize":
			writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(fr.ID)))
		case "session/new":
			reNew = true
			writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"S2","configOptions":[{"id":"model","currentValue":"m1"}]}}`, string(fr.ID)))
		case "session/load":
			t.Fatal("a turn-less session must be re-created (session/new), not session/load-ed")
		default:
			t.Fatalf("unexpected replay frame: %s", fr.Method)
		}
	}
	if !reNew {
		t.Fatal("turn-less session was not re-created on the new box")
	}

	// swapChild fails the in-flight id 3 → our signal that child2 is now live.
	if id := idStr(t, readLine(t, clientOut)); id != "3" {
		t.Fatalf("expected in-flight id 3 to be failed on swap, got %q", id)
	}

	// The re-created session's config is forwarded under the EDITOR's id (S1, not the box's S2).
	upd := parse(readLine(t, clientOut))
	if sid := sessionID(upd.Params); sid != "S1" {
		t.Fatalf("config update sessionId = %q, want the editor's S1", sid)
	}

	// The editor's FIRST prompt still uses the ORIGINAL id S1; it must reach the box remapped to S2.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	fwd := parse(readLine(t, childIn2))
	if fwd.Method != "session/prompt" {
		t.Fatalf("post-restart frame = %q, want session/prompt", fwd.Method)
	}
	if sid := sessionID(fwd.Params); sid != "S2" {
		t.Fatalf("editor→box prompt sessionId = %q, want S2 (remapped from S1)", sid)
	}

	// A box notification tagged with S2 must come back to the editor tagged with the original S1.
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S2","update":{}}}`)
	upd = parse(readLine(t, clientOut))
	if sid := sessionID(upd.Params); sid != "S1" {
		t.Fatalf("box→editor update sessionId = %q, want S1 (the editor's id)", sid)
	}

	h.shutdown()
}

// A box that dies during its threads' FIRST turns. A thread whose turn streamed output to the editor
// has a transcript, so the replacement reloads it and its binding stays on it (2026-11-30: a
// nine-minute first turn was re-created empty, and the editor reopened a blank thread). Its
// neighbour, whose prompt showed nothing, is re-created, and so is a thread whose only update was
// metadata, output Coop held back from the editor, or output for another thread.
func TestProxyReplayKeepsAFirstTurnThatStarted(t *testing.T) {
	chunk := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}`
	commands := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S2","update":{"sessionUpdate":"available_commands_update","availableCommands":[]}}}`
	holdChunks := &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
		if bytes.Contains(line, []byte("agent_message_chunk")) {
			return nil, false
		}
		return line, false
	}}
	for _, tc := range []struct {
		name   string
		hooks  *Hooks
		idle   bool   // S2 sends no prompt, so only S1 has a turn in flight
		update string // what the box streams for S2 before it dies
		shown  bool   // whether that update reaches the editor
		want   string // the native id S2's binding names after the replay
	}{
		{"output streamed", nil, false, chunk, true, "S2"},
		{"no output yet", nil, false, "", false, "N2"},
		{"metadata only", nil, false, commands, true, "N2"},
		{"output held back", holdChunks, false, chunk, false, "N2"},
		{"output for another thread", nil, true, chunk, true, "N2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemBindings(nil)
			h := newProxyHarnessWith(t, 2, tc.hooks, RunOpts{Bindings: store})
			c1, c2 := h.children[0], h.children[1]
			h.initialize(0)
			for i, sid := range []string{"S1", "S2"} {
				writeLine(t, h.clientIn, fmt.Sprintf(`{"jsonrpc":"2.0","id":"new%d","method":"session/new","params":{"cwd":"/w"}}`, i))
				readLine(t, h.childIn[0])
				writeLine(t, c1.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":"new%d","result":{"sessionId":%q}}`, i, sid))
				readLine(t, h.clientOut)
				if sid == "S2" && tc.idle {
					continue
				}
				writeLine(t, h.clientIn, fmt.Sprintf(`{"jsonrpc":"2.0","id":"prompt%d","method":"session/prompt","params":{"sessionId":%q}}`, i, sid))
				readLine(t, h.childIn[0])
			}
			if tc.update != "" {
				writeLine(t, c1.outW, tc.update)
				if tc.shown {
					readLine(t, h.clientOut)
				}
			}
			c1.outW.Close() // the box dies mid-turn

			for restored := 0; restored < 2; {
				fr := parse(readLine(t, h.childIn[1]))
				result := `{}`
				switch fr.Method {
				case "initialize":
				case "session/load":
					restored++
				case "session/new":
					restored++
					result = fmt.Sprintf(`{"sessionId":"N%s"}`, strings.TrimPrefix(string(trimQuotes(fr.ID)), replayPrefix+"new-S"))
				default:
					t.Fatalf("unexpected replay frame: %s", fr.Method)
				}
				writeLine(t, c2.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, string(fr.ID), result))
			}
			// The interrupted prompts fail, then each thread's config update: the swap and its binding
			// saves are done.
			for updates := 0; updates < 2; {
				if strings.Contains(string(readLine(t, h.clientOut)), `"config_option_update"`) {
					updates++
				}
			}
			for sid, want := range map[string]string{"S1": "N1", "S2": tc.want} {
				if b, ok := store.Lookup(sid); !ok || b.AdapterID != want {
					t.Fatalf("%s binding after replay = %+v (found %v), want native id %s", sid, b, ok, want)
				}
			}
		})
	}
}

// TestProxyHoldsPromptWhileIntentionalRestartReplays: the controller acknowledges a provider
// switch before the replacement child has completed its handshake. A prompt sent immediately after
// that acknowledgement must wait for replay and reach the replacement, not observe the deliberate
// child-less interval as a session failure.
func TestProxyHoldsPromptWhileIntentionalRestartReplays(t *testing.T) {
	orig1, orig2 := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 2*time.Second, 2*time.Second
	t.Cleanup(func() { replayStartupGrace, replayIdleTimeout = orig1, orig2 })

	var recreated atomic.Bool
	var promptSawRecreated atomic.Bool
	hooks := &Hooks{
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			frame := parse(line)
			if bytes.Contains(line, []byte("__switch__")) {
				return true, successResponse(string(frame.ID)), nil, true
			}
			if frame.Method == "session/prompt" && string(frame.ID) == "5" {
				promptSawRecreated.Store(recreated.Load())
			}
			return false, nil, nil, false
		},
		SessionRecreated: func(string) { recreated.Store(true) },
	}
	h := newProxyHarness(t, 2, hooks, "claude", "codex")
	h.initialize(0)
	h.newSession(0, "S1")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, h.clientOut)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"__switch__"}}`)
	if id := idStr(t, readLine(t, h.clientOut)); id != "4" {
		t.Fatalf("switch response id = %q, want 4", id)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)

	for i := 0; i < 2; i++ {
		frame := parse(readLine(t, h.childIn[1]))
		switch frame.Method {
		case "initialize":
			writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{}}`)
		case "session/new":
			writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"sessionId":"S2"}}`)
		default:
			t.Fatalf("replay frame = %q, want initialize/session/new", frame.Method)
		}
	}

	if update := readLine(t, h.clientOut); !strings.Contains(string(update), `"sessionUpdate":"config_option_update"`) {
		t.Fatalf("post-replay frame = %s, want config update before held prompt", update)
	}
	prompt := parse(readLine(t, h.childIn[1]))
	if prompt.Method != "session/prompt" || sessionID(prompt.Params) != "S2" {
		t.Fatalf("held prompt reached replacement as method=%q session=%q, want session/prompt on S2", prompt.Method, sessionID(prompt.Params))
	}
	if !promptSawRecreated.Load() {
		t.Fatal("held prompt was re-admitted before SessionRecreated armed cross-provider carry")
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}`)
	if id := idStr(t, readLine(t, h.clientOut)); id != "5" {
		t.Fatalf("held prompt response id = %q, want 5", id)
	}
	h.shutdown()
}

func TestProxyDeleteDuringReplayCancelsRestartHeldPrompt(t *testing.T) {
	var replayReady, recreated, replayConfig atomic.Int32
	hooks := &Hooks{
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			if bytes.Contains(line, []byte("__switch__")) {
				return true, successResponse(string(parse(line).ID)), nil, true
			}
			return false, nil, nil, false
		},
		SessionReady: func(string) [][]byte {
			replayReady.Add(1)
			return nil
		},
		SessionRecreated: func(string) { recreated.Add(1) },
		ToEditor: func(line []byte) ([]byte, bool) {
			if bytes.Contains(line, []byte("config_option_update")) {
				replayConfig.Add(1)
			}
			return line, false
		},
	}
	h := newProxyHarness(t, 2, hooks)
	h.initialize(0)
	h.newSession(0, "S1")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"__switch__"}}`)
	readLine(t, h.clientOut)
	init := parse(readLine(t, h.childIn[1]))
	if init.Method != "initialize" {
		t.Fatalf("first replay frame = %q, want initialize", init.Method)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":5,"method":"session/delete","params":{"sessionId":"S1"}}`)
	cancelled := readLine(t, h.clientOut)
	if id := idStr(t, cancelled); id != "4" || !strings.Contains(string(cancelled), "thread was deleted") || !strings.Contains(string(cancelled), "start a new thread") {
		t.Fatalf("cancelled held prompt response id = %q, want 4", id)
	}
	if id := idStr(t, readLine(t, h.clientOut)); id != "5" {
		t.Fatalf("local delete response id = %q, want 5", id)
	}

	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(init.ID)+`,"result":{}}`)
	frame := parse(readLine(t, h.childIn[1]))
	if frame.Method != "session/new" {
		t.Fatalf("replay frame after delete = %q, want session/new", frame.Method)
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"sessionId":"S2"}}`)
	cleanupLine := readLine(t, h.childIn[1])
	cleanup := parse(cleanupLine)
	if cleanup.Method != "session/delete" || sessionID(cleanup.Params) != "S2" || !strings.HasPrefix(string(trimQuotes(cleanup.ID)), InjectPrefix+"replay-cleanup-") {
		t.Fatalf("stale replay cleanup = %s, want injected session/delete for S2", cleanupLine)
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(cleanup.ID)+`,"result":{}}`)
	if replayReady.Load() != 1 || recreated.Load() != 0 || replayConfig.Load() != 0 {
		t.Fatalf("deleted replay published stale hooks: ready=%d recreated=%d config=%d", replayReady.Load(), recreated.Load(), replayConfig.Load())
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":6,"method":"session/new","params":{"cwd":"/w"}}`)
	if frame := parse(readLine(t, h.childIn[1])); frame.Method != "session/new" || string(frame.ID) != "6" {
		t.Fatalf("post-delete frame = method %q id %s, want fresh session/new id 6", frame.Method, frame.ID)
	}
	h.shutdown()
}

func TestProxyCloseDuringReplayDoesNotReopenSession(t *testing.T) {
	var ready, recreated, replayConfig atomic.Int32
	hooks := &Hooks{
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			if bytes.Contains(line, []byte("__switch__")) {
				return true, successResponse(string(parse(line).ID)), nil, true
			}
			return false, nil, nil, false
		},
		SessionReady: func(string) [][]byte {
			ready.Add(1)
			return nil
		},
		SessionRecreated: func(string) { recreated.Add(1) },
		ToEditor: func(line []byte) ([]byte, bool) {
			if bytes.Contains(line, []byte("config_option_update")) {
				replayConfig.Add(1)
			}
			return line, false
		},
	}
	h := newProxyHarness(t, 2, hooks)
	h.initialize(0)
	h.newSession(0, "S1")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"__switch__"}}`)
	readLine(t, h.clientOut)
	init := parse(readLine(t, h.childIn[1]))
	if init.Method != "initialize" {
		t.Fatalf("first replay frame = %q, want initialize", init.Method)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":5,"method":"session/close","params":{"sessionId":"S1"}}`)
	cancelled := readLine(t, h.clientOut)
	if id := idStr(t, cancelled); id != "4" || !strings.Contains(string(cancelled), "thread was closed") || !strings.Contains(string(cancelled), "resume the thread") {
		t.Fatalf("closed prompt response = %s", cancelled)
	}
	if id := idStr(t, readLine(t, h.clientOut)); id != "5" {
		t.Fatalf("local close response id = %q, want 5", id)
	}

	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(init.ID)+`,"result":{}}`)
	frame := parse(readLine(t, h.childIn[1]))
	if frame.Method != "session/new" {
		t.Fatalf("replay frame after close = %q, want session/new", frame.Method)
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"sessionId":"S2"}}`)
	cleanupLine := readLine(t, h.childIn[1])
	cleanup := parse(cleanupLine)
	if cleanup.Method != "session/close" || sessionID(cleanup.Params) != "S2" || !strings.HasPrefix(string(trimQuotes(cleanup.ID)), InjectPrefix+"replay-cleanup-") {
		t.Fatalf("stale replay cleanup = %s, want injected session/close for S2", cleanupLine)
	}
	writeLine(t, h.children[1].outW, `{"jsonrpc":"2.0","id":`+string(cleanup.ID)+`,"result":{}}`)
	if ready.Load() != 1 || recreated.Load() != 0 || replayConfig.Load() != 0 {
		t.Fatalf("closed replay published stale hooks: ready=%d recreated=%d config=%d", ready.Load(), recreated.Load(), replayConfig.Load())
	}

	// Closed identity remains durable but inactive: a fresh thread works and no stale S1 binding was
	// resurrected by the candidate's successful session/new response.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":6,"method":"session/new","params":{"cwd":"/w"}}`)
	if frame := parse(readLine(t, h.childIn[1])); frame.Method != "session/new" || string(frame.ID) != "6" {
		t.Fatalf("post-close frame = method %q id %s, want fresh session/new id 6", frame.Method, frame.ID)
	}
	h.shutdown()
}

func TestProxyLifecycleDuringPublishedReplayCleansCurrentNativeSession(t *testing.T) {
	for _, method := range []string{"session/close", "session/delete"} {
		t.Run(method, func(t *testing.T) {
			recreated := make(chan struct{})
			release := make(chan struct{})
			var resumePending atomic.Bool
			resumePending.Store(true)
			var editorOut bytes.Buffer
			p := &proxy{
				out: &editorOut,
				hooks: &Hooks{
					ShouldRecreateSession: func(string) bool { return true },
					ResumePrompt: func(sid string) []byte {
						if sid == "E1" && resumePending.Load() {
							return []byte(`{"jsonrpc":"2.0","id":6,"method":"session/prompt","params":{"sessionId":"E1","prompt":[]}}` + "\n")
						}
						return nil
					},
					SessionClosed: func(string) { resumePending.Store(false) },
					SessionEnded:  func(string) { resumePending.Store(false) },
					SessionRecreated: func(string) {
						close(recreated)
						<-release
					},
				},
				sessions:  map[string]*sess{"E1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "OLD", provider: "grok", turned: true}},
				byAdapter: map[string]string{}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
				retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
				injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
				restarting: true, restartHeld: map[restartHeldKey]clientLine{},
			}
			fake := newFakeChild()
			child := fake.child()
			child.Provider = "grok"
			cleanup := make(chan header, 1)
			go func() {
				r := bufio.NewReader(fake.inR)
				request := parse(readLine(t, r))
				writeLine(t, fake.outW, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"sessionId":"NEW"}}`)
				cleanup <- parse(readLine(t, r))
			}()
			done := make(chan error, 1)
			go func() { done <- p.replayAt(child, bufio.NewReader(fake.outR), 0) }()
			<-recreated // candidate is authoritative, but prompt admission is still closed
			p.forwardClientControlled([]byte(`{"jsonrpc":"2.0","id":7,"method":"`+method+`","params":{"sessionId":"E1"}}`+"\n"), originEditor, true)
			output := editorOut.String()
			if !strings.Contains(output, `"id":6`) || !strings.Contains(output, "thread was ") {
				t.Fatalf("consumed-error resend was not answered during %s: %s", method, output)
			}
			if !strings.Contains(output, `"id":7`) {
				t.Fatalf("local %s response missing: %s", method, output)
			}
			got := <-cleanup
			if got.Method != method || sessionID(got.Params) != "NEW" {
				t.Fatalf("cleanup = method %q session %q, want %s NEW", got.Method, sessionID(got.Params), method)
			}
			if remapped := p.remapToEditor([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"NEW"}}` + "\n")); len(remapped) != 0 {
				t.Fatalf("late native update survived %s: %s", method, remapped)
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("replay after %s: %v", method, err)
			}
			if method == "session/close" {
				if s := p.sessions["E1"]; s == nil || !s.closed {
					t.Fatalf("close did not retain inactive durable identity: %+v", s)
				}
			} else if p.sessions["E1"] != nil {
				t.Fatalf("delete retained session: %+v", p.sessions["E1"])
			}
			child.Stop()
		})
	}
}

func TestProxyPublishedReplayLifecycleCleanupIDsAreUnique(t *testing.T) {
	fake := newFakeChild()
	child := fake.child()
	child.Provider = "grok"
	p := &proxy{
		out: io.Discard, child: child, generation: 3, restartEpoch: 9, restarting: true,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "NATIVE", provider: "grok", turned: true},
		},
		byAdapter: map[string]string{"NATIVE": "E1"}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
		restartHeld: map[restartHeldKey]clientLine{},
	}
	reader := bufio.NewReader(fake.inR)
	cleanups := make(chan header, 3)
	go func() {
		for range 3 {
			cleanups <- parse(readLine(t, reader))
		}
	}()
	var ids []string
	for i, method := range []string{"session/close", "session/close", "session/delete"} {
		requestID := 10 + i
		p.forwardClientControlled([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":%d,"method":%q,"params":{"sessionId":"E1"}}`+"\n",
			requestID, method,
		)), originEditor, true)
		cleanup := <-cleanups
		if cleanup.Method != method || sessionID(cleanup.Params) != "NATIVE" {
			t.Fatalf("cleanup %d = method %q session %q", i, cleanup.Method, sessionID(cleanup.Params))
		}
		ids = append(ids, string(cleanup.ID))
	}
	if ids[0] == ids[1] || ids[0] == ids[2] || ids[1] == ids[2] {
		t.Fatalf("published replay lifecycle cleanup ids collided: %v", ids)
	}
	child.Stop()
}

func TestProxyRejectsDuplicateNativeSessionID(t *testing.T) {
	h := newProxyHarness(t, 1, nil, "claude")
	h.initialize(0)
	h.newSession(0, "S1")
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/other"}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":3,"result":{"sessionId":"S1"}}`)
	if response := readLine(t, h.clientOut); !strings.Contains(string(response), "duplicate session id S1") {
		t.Fatalf("duplicate native id response = %s", response)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	if forwarded := parse(readLine(t, h.childIn[0])); forwarded.Method != "session/prompt" || sessionID(forwarded.Params) != "S1" {
		t.Fatalf("established session was displaced by duplicate id: %+v", forwarded)
	}
	h.shutdown()
}

func TestProxyReplayRejectsDuplicateNativeBindingsAtomically(t *testing.T) {
	p := &proxy{
		out: io.Discard,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/a"}`), adapterID: "OLD1", provider: "claude"},
			"E2": {params: json.RawMessage(`{"cwd":"/b"}`), adapterID: "OLD2", provider: "claude"},
		},
		byAdapter: map[string]string{}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
	}
	fake := newFakeChild()
	child := fake.child()
	child.Provider = "grok"
	go func() {
		r := bufio.NewReader(fake.inR)
		for range 2 {
			request := parse(readLine(t, r))
			writeLine(t, fake.outW, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"sessionId":"DUP"}}`)
		}
	}()
	err := p.replayAt(child, bufio.NewReader(fake.outR), 0)
	if err == nil || !strings.Contains(err.Error(), `duplicate native session id "DUP"`) {
		t.Fatalf("duplicate replay bindings error = %v", err)
	}
	if p.sessions["E1"].adapterID != "OLD1" || p.sessions["E2"].adapterID != "OLD2" || len(p.byAdapter) != 0 {
		t.Fatalf("duplicate replay partially published: sessions=%+v byAdapter=%v", p.sessions, p.byAdapter)
	}
	child.Stop()
}

func TestProxyLoadAndResumeRejectNativeIDOwnedByAnotherEditor(t *testing.T) {
	for _, method := range []string{"session/load", "session/resume"} {
		t.Run(method, func(t *testing.T) {
			childInput := &recordingWriteCloser{}
			child := &Child{In: childInput, Out: strings.NewReader(""), Stop: func() {}, Provider: "claude"}
			var out bytes.Buffer
			p := &proxy{
				out: &out, child: child,
				sessions: map[string]*sess{
					"E1": {params: json.RawMessage(`{"cwd":"/one"}`), adapterID: "NATIVE", provider: "claude", turned: true},
				},
				byAdapter: map[string]string{"NATIVE": "E1"}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
				retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
				injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
			}
			p.forwardClientControlled([]byte(fmt.Sprintf(
				`{"jsonrpc":"2.0","id":7,"method":%q,"params":{"sessionId":"NATIVE","cwd":"/two"}}`+"\n",
				method,
			)), originEditor, true)
			if !strings.Contains(out.String(), "duplicate session id NATIVE") {
				t.Fatalf("%s collision response = %s", method, out.String())
			}
			if childInput.Len() != 0 {
				t.Fatalf("%s alias reached adapter before rejection: %s", method, childInput.String())
			}
			if p.sessions["E1"].adapterID != "NATIVE" || p.byAdapter["NATIVE"] != "E1" || p.sessions["NATIVE"] != nil {
				t.Fatalf("%s collision displaced owner: sessions=%+v byAdapter=%v", method, p.sessions, p.byAdapter)
			}
			child.Stop()
		})
	}
}

func TestProxyReplayRejectsNativeIDReassignedBetweenActiveSessions(t *testing.T) {
	p := &proxy{
		out: io.Discard,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/one"}`), adapterID: "N1", provider: "claude", turned: true},
			"E2": {params: json.RawMessage(`{"cwd":"/two"}`), adapterID: "N2", provider: "claude", turned: true},
		},
		byAdapter: map[string]string{"N1": "E1", "N2": "E2"}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
	}
	fake := newFakeChild()
	child := fake.child()
	child.Provider = "grok"
	go func() {
		reader := bufio.NewReader(fake.inR)
		for _, nativeID := range []string{"N2", "N3"} {
			request := parse(readLine(t, reader))
			writeLine(t, fake.outW, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"sessionId":"`+nativeID+`"}}`)
		}
	}()
	err := p.replayAt(child, bufio.NewReader(fake.outR), 0)
	if err == nil || !strings.Contains(err.Error(), `native session id "N2"`) || !strings.Contains(err.Error(), `retained editor session "E2"`) {
		t.Fatalf("active native-id reassignment error = %v", err)
	}
	if p.sessions["E1"].adapterID != "N1" || p.sessions["E2"].adapterID != "N2" || p.byAdapter["N1"] != "E1" || p.byAdapter["N2"] != "E2" {
		t.Fatalf("active reassignment partially published: sessions=%+v byAdapter=%v", p.sessions, p.byAdapter)
	}
	child.Stop()
}

func TestProxyReplayRejectsNativeIDRetainedByClosedSession(t *testing.T) {
	p := &proxy{
		out: io.Discard,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/active"}`), adapterID: "OLD", provider: "claude", turned: true},
			"E2": {params: json.RawMessage(`{"cwd":"/closed"}`), adapterID: "RETAINED", provider: "grok", turned: true, closed: true},
		},
		byAdapter: map[string]string{"RETAINED": "E2"}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
	}
	fake := newFakeChild()
	child := fake.child()
	child.Provider = "grok"
	go func() {
		request := parse(readLine(t, bufio.NewReader(fake.inR)))
		writeLine(t, fake.outW, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"sessionId":"RETAINED"}}`)
	}()
	err := p.replayAt(child, bufio.NewReader(fake.outR), 0)
	if err == nil || !strings.Contains(err.Error(), `collides with retained editor session "E2"`) {
		t.Fatalf("retained replay collision error = %v", err)
	}
	if p.sessions["E1"].adapterID != "OLD" || p.sessions["E2"].adapterID != "RETAINED" || p.byAdapter["RETAINED"] != "E2" {
		t.Fatalf("retained collision partially published: sessions=%+v byAdapter=%v", p.sessions, p.byAdapter)
	}
	child.Stop()
}

func TestProxyLocalSessionRejectionRunsControllerResponseHook(t *testing.T) {
	called := 0
	fake := newFakeChild()
	child := fake.child()
	child.Provider = "codex"
	var out bytes.Buffer
	p := &proxy{
		out: &out, child: child,
		hooks:     &Hooks{ToEditor: func(line []byte) ([]byte, bool) { called++; return line, false }},
		sessions:  map[string]*sess{"S1": {adapterID: "CLAUDE-NATIVE", provider: "claude"}},
		byAdapter: map[string]string{"CLAUDE-NATIVE": "S1"}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
		retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
		restartHeld: map[restartHeldKey]clientLine{},
	}
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"model","value":"x"}}` + "\n"))
	if called != 1 || !strings.Contains(out.String(), "not available on provider codex") {
		t.Fatalf("local rejection bypassed controller hook: called=%d out=%s", called, out.String())
	}
	child.Stop()
}

// TestProxyDisconnectDuringReplayReturnsCleanly: if the editor disconnects WHILE a restart's replay
// is in flight (the new box not yet published), Run must still tear down and return — not orphan the
// new box on an Out that never closes and block forever. (Prod is reaped by signal ctx-cancel; the
// bug shows as a hang only with a non-cancelable ctx, but the leak is real either way.)
func TestProxyDisconnectDuringReplayReturnsCleanly(t *testing.T) {
	orig1, orig2 := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 3*time.Second, 3*time.Second
	t.Cleanup(func() { replayStartupGrace, replayIdleTimeout = orig1, orig2 })

	hooks := &Hooks{FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
		if bytes.Contains(line, []byte("__switch__")) {
			return true, nil, nil, true
		}
		return false, nil, nil, false
	}}
	h := newProxyHarness(t, 2, hooks)
	clientInW := h.clientIn
	childIn2 := h.childIn[1]

	h.initialize(0)

	// An intentional restart: replay(child2) begins and blocks waiting for the initialize response.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"configId":"__switch__"}}`)
	fr := parse(readLine(t, childIn2))
	if fr.Method != "initialize" {
		t.Fatalf("replay frame = %q, want initialize", fr.Method)
	}

	// Editor disconnects mid-replay. The unpublished candidate is stopped immediately; no synthetic
	// response is needed to let replay finish.
	clientInW.Close()

	select {
	case <-h.done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after a mid-replay disconnect (the new box was orphaned)")
	}
}

func TestProxyNewerSwitchSupersedesCandidateReplay(t *testing.T) {
	orig1, orig2 := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 2*time.Second, 2*time.Second
	t.Cleanup(func() { replayStartupGrace, replayIdleTimeout = orig1, orig2 })

	hooks := &Hooks{FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
		if bytes.Contains(line, []byte("__switch__")) {
			return true, successResponse(string(parse(line).ID)), nil, true
		}
		return false, nil, nil, false
	}}
	h := newProxyHarness(t, 3, hooks)
	h.initialize(0)

	// Leave one request pending on child 1 so its eventual failure is the publication barrier.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"configId":"pending"}}`)
	readLine(t, h.childIn[0])
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"configId":"__switch__"}}`)
	readLine(t, h.clientOut)

	firstReplay := parse(readLine(t, h.childIn[1]))
	if firstReplay.Method != "initialize" {
		t.Fatalf("candidate replay frame = %q, want initialize", firstReplay.Method)
	}
	// Switch again while child 2 is waiting on replay. Child 2 must never become authoritative.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"configId":"__switch__"}}`)
	readLine(t, h.clientOut)
	latestReplay := parse(readLine(t, h.childIn[2]))
	if latestReplay.Method != "initialize" {
		t.Fatalf("latest replay frame = %q, want initialize", latestReplay.Method)
	}
	writeLine(t, h.children[2].outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, latestReplay.ID))
	if id := idStr(t, readLine(t, h.clientOut)); id != "2" {
		t.Fatalf("final swap failed id %q, want pending id 2", id)
	}

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":5,"method":"session/new","params":{"cwd":"/w"}}`)
	if got := idStr(t, readLine(t, h.childIn[2])); got != "5" {
		t.Fatalf("post-switch request reached id %q on latest child, want 5", got)
	}
	h.shutdown()
}

func TestProxySupersededPublishedReplayKeepsResumePending(t *testing.T) {
	var resumePending atomic.Bool
	resumePending.Store(true)
	recreated := make(chan struct{})
	release := make(chan struct{})
	var blocked atomic.Bool
	hooks := &Hooks{
		ResumePrompt: func(sid string) []byte {
			if sid == "E1" && resumePending.Load() {
				return []byte(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"E1","prompt":[]}}` + "\n")
			}
			return nil
		},
		PromptForwarded: func(_ []byte, synthetic bool) {
			if synthetic {
				resumePending.Store(false)
			}
		},
		SessionRecreated: func(string) {
			if blocked.CompareAndSwap(false, true) {
				close(recreated)
				<-release
			}
		},
	}
	p := &proxy{
		out: io.Discard, hooks: hooks,
		sessions: map[string]*sess{
			"E1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "CLAUDE-NATIVE", provider: "claude", turned: true},
		},
		byAdapter:   map[string]string{"CLAUDE-NATIVE": "E1"},
		sessionReqs: map[string]sessionRequest{`7`: {method: "session/prompt", editorID: "E1"}},
		pending:     map[string]bool{`7`: true},
		retired:     map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
	}

	first := newFakeChild()
	firstChild := first.child()
	firstChild.Provider = "codex"
	go func() {
		line, _ := bufio.NewReader(first.inR).ReadBytes('\n')
		h := parse(line)
		writeLine(t, first.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"CODEX-NATIVE"}}`)
	}()
	firstDone := make(chan error, 1)
	go func() { firstDone <- p.replayAt(firstChild, bufio.NewReader(first.outR), 0) }()
	<-recreated // first candidate is published, but its replay tail has not sent the resume
	p.triggerRestart()
	close(release)
	if err := <-firstDone; !errors.Is(err, errReplaySuperseded) {
		t.Fatalf("published replay after a newer switch returned %v, want superseded", err)
	}
	if !resumePending.Load() {
		t.Fatal("superseded replay consumed its one-shot resume")
	}

	latest := newFakeChild()
	latestChild := latest.child()
	latestChild.Provider = "grok"
	seenPrompt := make(chan header, 1)
	go func() {
		r := bufio.NewReader(latest.inR)
		line, _ := r.ReadBytes('\n')
		h := parse(line)
		writeLine(t, latest.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"GROK-NATIVE"}}`)
		line, _ = r.ReadBytes('\n')
		seenPrompt <- parse(line)
	}()
	if err := p.replayAt(latestChild, bufio.NewReader(latest.outR), p.currentRestartEpoch()); err != nil {
		t.Fatalf("latest replay: %v", err)
	}
	prompt := <-seenPrompt
	if prompt.Method != "session/prompt" || sessionID(prompt.Params) != "GROK-NATIVE" {
		t.Fatalf("latest candidate did not receive retained resume: method=%q params=%s", prompt.Method, prompt.Params)
	}
	if resumePending.Load() {
		t.Fatal("resume remained pending after reaching the latest child")
	}
}

// A FromEditor REWRITE (handled=false, toAdapter set) forwards the rewritten line through the
// normal path: the child sees the new body under the editor's request id, and the response
// routes back to the editor — pending tracking intact (unlike handled-mode injections, whose
// responses are swallowed).
func TestProxyFromEditorRewriteKeepsRequestPath(t *testing.T) {
	hooks := &Hooks{FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
		if parse(line).Method != "session/prompt" {
			return false, nil, nil, false
		}
		rew := []byte(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"S1","prompt":[{"type":"text","text":"PREAMBLE + original"}]}}` + "\n")
		return false, nil, rew, false
	}}
	h := newProxyHarness(t, 1, hooks)
	c1, childIn1 := h.children[0], h.childIn[0]
	h.initialize(0)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"S1","prompt":[{"type":"text","text":"original"}]}}`)
	got := readLine(t, childIn1)
	if !strings.Contains(string(got), "PREAMBLE + original") {
		t.Fatalf("child received %s, want the rewritten prompt", got)
	}
	if id := idStr(t, got); id != "7" {
		t.Fatalf("rewrite must keep the editor's request id, got %q", id)
	}
	// The child's answer to that id reaches the editor — the request stayed a normal pending one.
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`)
	if id := idStr(t, readLine(t, h.clientOut)); id != "7" {
		t.Fatalf("editor got response id %q, want 7", id)
	}
}

// TestProxyReplayFailureIsVisibleInThread: when even the re-create session/new fails (a box that
// can't start — e.g. codex refusing its account's sqlite state held by another box), the failure
// must reach the THREAD as an agent_message_chunk naming the error — not just stderr — so the
// user isn't left with a stripped toolbar and silently dead prompts.
func TestProxyReplayFailureIsVisibleInThread(t *testing.T) {
	var stderrBuf, editor bytes.Buffer
	old := warnOut
	warnOut = &stderrBuf
	defer func() { warnOut = old }()

	p := &proxy{
		out:         &editor,
		sessions:    map[string]*sess{"S1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "S1", provider: "codex", turned: true}},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
	}
	fc := newFakeChild()
	fc.provider = "codex"
	br := bufio.NewReader(fc.outR)
	// Round 1: the session/load fails. Round 2: the re-create session/new fails too — the box
	// is genuinely unable to host the session.
	go func() {
		r := bufio.NewReader(fc.inR)
		line, _ := r.ReadBytes('\n')
		h := parse(line)
		writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"error":{"code":-1,"message":"no such session"}}`)
		line, _ = r.ReadBytes('\n')
		h = parse(line)
		writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"error":{"code":1001,"message":"Codex process has exited with code 1"}}`)
	}()
	if err := p.replay(fc.child(), br); err != nil {
		t.Fatalf("replay returned %v", err)
	}
	out := editor.String()
	if !strings.Contains(out, "agent_message_chunk") || !strings.Contains(out, "could not be re-established") {
		t.Errorf("the editor must get an in-thread notice for the dead session, got: %q", out)
	}
	if !strings.Contains(out, "Codex process has exited with code 1") {
		t.Errorf("the notice must carry the box's actual error, got: %q", out)
	}
	if !strings.Contains(out, `"sessionId":"S1"`) {
		t.Errorf("the notice must target the editor's session id, got: %q", out)
	}
}

// TestProxySnapshotRestore: the full editor/native/provider identity survives a supervisor re-exec,
// so the next child can decide whether the native id belongs to it before choosing load vs new.
func TestProxySnapshotRestore(t *testing.T) {
	src := &proxy{
		out:        io.Discard,
		initialize: []byte(`{"method":"initialize"}`),
		authentication: map[authenticationScope]authenticationState{
			{"codex", "default"}: {"oauth", []byte(`{"method":"authenticate","params":{"methodId":"oauth"}}`)},
		},
		sessions:    map[string]*sess{"S1": {params: json.RawMessage(`{"cwd":"/a"}`), adapterID: "adapterX", provider: "codex", turned: true}, "S2": {params: json.RawMessage(`{"cwd":"/b"}`), adapterID: "S2", provider: "claude", closed: true, turned: false}},
		byAdapter:   map[string]string{},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
	}
	snap := src.snapshot()
	if string(snap.Initialize) != `{"method":"initialize"}` {
		t.Errorf("initialize not snapshotted: %s", snap.Initialize)
	}
	if len(snap.Authentication) != 1 || snap.Authentication[0].Provider != "codex" || snap.Authentication[0].Account != "default" || snap.Authentication[0].MethodID != "oauth" {
		t.Errorf("provider authentication not snapshotted: %+v", snap.Authentication)
	}
	dst := &proxy{out: io.Discard, sessions: map[string]*sess{}, byAdapter: map[string]string{}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{}}
	if err := dst.restore(snap); err != nil {
		t.Fatal(err)
	}
	if string(dst.initialize) != `{"method":"initialize"}` {
		t.Errorf("initialize not restored: %s", dst.initialize)
	}
	if got := string(dst.authentication[authenticationScope{"codex", "default"}].line); !strings.Contains(got, `"methodId":"oauth"`) {
		t.Errorf("provider authentication not restored: %q", got)
	}
	s1 := dst.sessions["S1"]
	if s1 == nil || !s1.turned || string(s1.params) != `{"cwd":"/a"}` || s1.adapterID != "adapterX" || s1.provider != "codex" {
		t.Errorf("S1 native identity not restored: %+v", s1)
	}
	if s2 := dst.sessions["S2"]; s2 == nil || s2.turned || !s2.closed {
		t.Errorf("S2's closed/turned state must survive: %+v", s2)
	}
}

func TestProxyCommitsSessionLifecycleOnlyAfterSuccess(t *testing.T) {
	fc := newFakeChild()
	child := fc.child()
	child.Provider = "codex"
	outR, outW := io.Pipe()
	var closed, ended []string
	p := &proxy{
		out: outW, child: child,
		hooks: &Hooks{
			SessionClosed: func(sid string) { closed = append(closed, sid) },
			SessionEnded:  func(sid string) { ended = append(ended, sid) },
		},
		sessions: map[string]*sess{
			"S1": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "N1", provider: "codex"},
			"S2": {params: json.RawMessage(`{"cwd":"/w"}`), adapterID: "N2", provider: "codex", turned: true},
		},
		byAdapter:   map[string]string{"N1": "S1", "N2": "S2"},
		sessionReqs: map[string]sessionRequest{},
		pending:     map[string]bool{},
		retired:     map[string]bool{},
		injected:    map[string][]byte{},
		forceByID:   map[string]*forceChain{},
		forceBySess: map[string]*forceChain{},
		forceFailed: map[string]string{},
	}
	done := make(chan struct{})
	go func() {
		p.pumpChild(child, bufio.NewReader(fc.outR))
		close(done)
	}()
	childIn := bufio.NewReader(fc.inR)
	editorOut := bufio.NewReader(outR)
	roundTrip := func(request, response string) []byte {
		t.Helper()
		go p.fromClient([]byte(request + "\n"))
		forwarded := readLine(t, childIn)
		writeLine(t, fc.outW, response)
		readLine(t, editorOut)
		return forwarded
	}

	roundTrip(`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"missing","cwd":"/w"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"missing"}}`)
	if p.sessions["missing"] != nil {
		t.Fatal("failed session/load created a replayable session")
	}
	roundTrip(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`,
		`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"failed"}}`)
	if p.sessions["S1"].turned {
		t.Fatal("failed prompt marked the session as having a transcript")
	}
	roundTrip(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	if !p.sessions["S1"].turned {
		t.Fatal("successful prompt did not mark the session reloadable")
	}
	if got := sessionID(parse(roundTrip(`{"jsonrpc":"2.0","id":4,"method":"session/close","params":{"sessionId":"S1"}}`,
		`{"jsonrpc":"2.0","id":4,"error":{"code":-32603,"message":"busy"}}`)).Params); got != "N1" {
		t.Fatalf("close forwarded native id %q, want N1", got)
	}
	if p.sessions["S1"] == nil {
		t.Fatal("failed close removed the session")
	}
	roundTrip(`{"jsonrpc":"2.0","id":5,"method":"session/close","params":{"sessionId":"S1"}}`,
		`{"jsonrpc":"2.0","id":5,"result":{}}`)
	if s := p.sessions["S1"]; s == nil || !s.closed || s.adapterID != "N1" || p.byAdapter["N1"] != "S1" || !p.retired["N1"] {
		t.Fatalf("successful close did not deactivate and retain native identity: session=%+v byAdapter=%v retired=%v", s, p.byAdapter, p.retired)
	}
	if late := p.remapToEditor(SessionMessageLine("N1", "late")); late != nil {
		t.Fatalf("late notification for closed native N1 was not dropped: %s", late)
	}
	go p.fromClient([]byte(`{"jsonrpc":"2.0","id":6,"method":"session/resume","params":{"sessionId":"S1","cwd":"/w"}}` + "\n"))
	resumed := readLine(t, childIn)
	if got := sessionID(parse(resumed).Params); got != "N1" {
		t.Fatalf("resume after close forwarded native id %q, want N1", got)
	}
	writeLine(t, fc.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"N1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"restored history"}}}}`)
	if history := readLine(t, editorOut); sessionID(parse(history).Params) != "S1" || !strings.Contains(string(history), "restored history") {
		t.Fatalf("resume history was dropped before the success response: %s", history)
	}
	writeLine(t, fc.outW, `{"jsonrpc":"2.0","id":6,"result":{"configOptions":[]}}`)
	readLine(t, editorOut)
	if s := p.sessions["S1"]; s == nil || s.closed || s.adapterID != "N1" || p.retired["N1"] {
		t.Fatalf("successful resume did not reactivate the retained identity: %+v retired=%v", s, p.retired)
	}
	roundTrip(`{"jsonrpc":"2.0","id":7,"method":"session/close","params":{"sessionId":"S1"}}`,
		`{"jsonrpc":"2.0","id":7,"result":{}}`)
	roundTrip(`{"jsonrpc":"2.0","id":8,"method":"session/delete","params":{"sessionId":"S2"}}`,
		`{"jsonrpc":"2.0","id":8,"result":{}}`)
	if p.sessions["S2"] != nil || p.byAdapter["N2"] != "" {
		t.Fatalf("successful delete retained session S2: sessions=%v byAdapter=%v", p.sessions, p.byAdapter)
	}
	if !slices.Equal(closed, []string{"S1", "S1"}) || !slices.Equal(ended, []string{"S2"}) {
		t.Fatalf("session lifecycle hooks closed=%v ended=%v, want [S1 S1] and [S2]", closed, ended)
	}
	roundTrip(`{"jsonrpc":"2.0","id":9,"method":"session/resume","params":{"sessionId":"R3","cwd":"/w"}}`,
		`{"jsonrpc":"2.0","id":9,"result":{"configOptions":[]}}`)
	if s := p.sessions["R3"]; s == nil || s.adapterID != "R3" || s.provider != "codex" || !s.turned {
		t.Fatalf("successful resume did not commit native identity: %+v", s)
	}

	fc.outW.Close()
	<-done
}

func TestProxyDropsRetiredChildOutputAndReusedResponseID(t *testing.T) {
	oldFC, nextFC := newFakeChild(), newFakeChild()
	oldChild, nextChild := oldFC.child(), nextFC.child()
	oldChild.Provider, nextChild.Provider = "claude", "codex"
	var out bytes.Buffer
	p := &proxy{
		out: &out, sessions: map[string]*sess{}, byAdapter: map[string]string{}, retired: map[string]bool{},
		sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{}, injected: map[string][]byte{},
		forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
	}
	p.setChild(oldChild)
	oldDone := make(chan struct{})
	go func() {
		p.pumpChild(oldChild, bufio.NewReader(oldFC.outR))
		close(oldDone)
	}()
	p.swapChild(nextChild, nil, nil, nil)
	nextDone := make(chan struct{})
	go func() {
		p.pumpChild(nextChild, bufio.NewReader(nextFC.outR))
		close(nextDone)
	}()

	go p.fromClient([]byte(`{"jsonrpc":"2.0","id":7,"method":"session/new","params":{"cwd":"/w"}}` + "\n"))
	readLine(t, bufio.NewReader(nextFC.inR))
	writeLine(t, oldFC.outW, `{"jsonrpc":"2.0","id":7,"result":{"sessionId":"STALE"}}`)
	writeLine(t, oldFC.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"STALE","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"late"}}}}`)
	oldFC.outW.Close()
	<-oldDone
	if p.sessionReqs["7"].method != "session/new" || !p.pending["7"] || p.sessions["STALE"] != nil || strings.Contains(out.String(), "STALE") {
		t.Fatalf("retired child mutated the live generation: pending=%v requests=%v sessions=%v out=%q", p.pending, p.sessionReqs, p.sessions, out.String())
	}
	writeLine(t, nextFC.outW, `{"jsonrpc":"2.0","id":7,"result":{"sessionId":"LIVE"}}`)
	nextFC.outW.Close()
	<-nextDone
	if s := p.sessions["LIVE"]; s == nil || s.provider != "codex" {
		t.Fatalf("live generation response did not commit: %+v", s)
	}
}

func TestProxyDropsNotificationRetiredWhileToEditorRuns(t *testing.T) {
	fc := newFakeChild()
	child := fc.child()
	entered := make(chan struct{})
	release := make(chan struct{})
	var out bytes.Buffer
	p := &proxy{
		out: &out, child: child,
		hooks: &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
			close(entered)
			<-release
			return line, false
		}},
		sessions: map[string]*sess{}, byAdapter: map[string]string{}, retired: map[string]bool{},
		unavailable: map[string]bool{}, reactivating: map[string]string{}, sessionReqs: map[string]sessionRequest{}, pending: map[string]bool{},
	}
	done := make(chan struct{})
	go func() {
		p.pumpChild(child, bufio.NewReader(fc.outR))
		close(done)
	}()
	go func() {
		_, _ = fc.outW.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{}}}` + "\n"))
	}()
	<-entered
	p.triggerRestart()
	close(release)
	<-done
	if out.Len() != 0 {
		t.Fatalf("notification retired during ToEditor reached the editor: %s", out.String())
	}
}

// drainReader consumes a reader until EOF so a proxy write to the client side can't deadlock a test
// that isn't asserting on client output.
func drainReader(r interface{ ReadBytes(byte) ([]byte, error) }) {
	for {
		if _, err := r.ReadBytes('\n'); err != nil {
			return
		}
	}
}

// TestProxyResumeReplaysOnFirstChild: a resumed RunWith (Resume set) replays initialize +
// session/load for a restored turned session onto its FIRST child — today's first child skips replay.
func TestProxyResumeReplaysOnFirstChild(t *testing.T) {
	c1 := newFakeChild()
	factory := func(context.Context) (*Child, error) {
		child := c1.child()
		child.Provider = "codex"
		return child, nil
	}
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	childIn1 := bufio.NewReader(c1.inR)
	go drainReader(bufio.NewReader(clientOutR)) // replay pushes config_option_update to the client

	snap := &Snapshot{
		Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		Sessions:   []SessionSnap{{EditorID: "S1", AdapterID: "N1", Provider: "codex", Params: json.RawMessage(`{"cwd":"/w"}`), Turned: true}},
	}
	done := make(chan error, 1)
	go func() {
		done <- RunWith(context.Background(), clientInR, clientOutW, factory, nil, RunOpts{Resume: snap})
	}()

	var sawInit, sawLoad bool
	for i := 0; i < 2; i++ {
		line := readLine(t, childIn1)
		h := parse(line)
		switch h.Method {
		case "initialize":
			sawInit = true
		case "session/load":
			if sid := sessionID(h.Params); sid != "N1" {
				t.Fatalf("session/load sessionId = %q, want native N1", sid)
			}
			sawLoad = true
		default:
			t.Fatalf("unexpected resume-replay frame: %s", line)
		}
		writeLine(t, c1.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, string(h.ID)))
	}
	if !sawInit || !sawLoad {
		t.Fatalf("resume replay on first child missing init=%v load=%v", sawInit, sawLoad)
	}
	clientInW.Close()
	<-done
}

func TestProxyResumeNormalizesNullSessionParams(t *testing.T) {
	for _, turned := range []bool{false, true} {
		t.Run(fmt.Sprintf("turned=%v", turned), func(t *testing.T) {
			snap := &Snapshot{
				Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
				Sessions:   []SessionSnap{{EditorID: "S1", AdapterID: "N1", Provider: "codex", Params: json.RawMessage(`null`), Turned: turned}},
			}
			h := newProxyHarnessWith(t, 1, nil, RunOpts{Resume: snap})
			for i := 0; i < 2; i++ {
				line := readLine(t, h.childIn[0])
				frame := parse(line)
				if i == 0 && frame.Method != "initialize" {
					t.Fatalf("first replay frame = %s", line)
				}
				if i == 1 {
					want := "session/new"
					if turned {
						want = "session/load"
					}
					var params map[string]any
					if frame.Method != want || json.Unmarshal(frame.Params, &params) != nil || params == nil {
						t.Fatalf("session replay frame = %s", line)
					}
					if turned && params["sessionId"] != "N1" || !turned && params["sessionId"] != nil {
						t.Fatalf("replay native identity = %v", params)
					}
				}
				writeLine(t, h.children[0].outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"N1"}}`, frame.ID))
			}
		})
	}
}

func TestProxyInvalidResumeStartsFresh(t *testing.T) {
	c1 := newFakeChild()
	c1.provider = "codex"
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	done := make(chan error, 1)
	invalid := &Snapshot{
		Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		Sessions:   []SessionSnap{{EditorID: "S1", AdapterID: "N1"}},
	}
	go func() {
		done <- RunWith(context.Background(), clientInR, clientOutW, func(context.Context) (*Child, error) {
			return c1.child(), nil
		}, nil, RunOpts{Resume: invalid})
	}()

	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{}}`)
	request := readLine(t, bufio.NewReader(c1.inR))
	if h := parse(request); h.Method != "initialize" || string(h.ID) != "7" {
		t.Fatalf("invalid resume replayed state instead of starting fresh: %s", request)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":7,"result":{}}`)
	if response := readLine(t, bufio.NewReader(clientOutR)); string(parse(response).ID) != "7" {
		t.Fatalf("fresh initialize response = %s, want editor id 7", response)
	}
	clientInW.Close()
	if err := <-done; err != nil {
		t.Fatalf("fresh run after invalid resume: %v", err)
	}
}

func TestProxyResumeCreatesDirectlyForAnotherProvider(t *testing.T) {
	c1 := newFakeChild()
	factory := func(context.Context) (*Child, error) {
		child := c1.child()
		child.Provider = "grok"
		return child, nil
	}
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	childIn := bufio.NewReader(c1.inR)
	go drainReader(bufio.NewReader(clientOutR))
	var recreated atomic.Int32
	recreatedCh := make(chan struct{})
	snap := &Snapshot{
		Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		Sessions: []SessionSnap{{
			EditorID: "E1", AdapterID: "C9", Provider: "codex", Params: json.RawMessage(`{"cwd":"/w"}`), Turned: true,
		}},
	}
	done := make(chan error, 1)
	go func() {
		done <- RunWith(context.Background(), clientInR, clientOutW, factory, &Hooks{
			SessionRecreated: func(sid string) {
				if sid == "E1" {
					recreated.Add(1)
					close(recreatedCh)
				}
			},
		}, RunOpts{Resume: snap})
	}()

	for i := 0; i < 2; i++ {
		line := readLine(t, childIn)
		h := parse(line)
		switch h.Method {
		case "initialize":
			writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{}}`)
		case "session/new":
			if strings.Contains(string(line), "C9") || sessionID(h.Params) != "" {
				t.Fatalf("cross-provider replay leaked foreign native id: %s", line)
			}
			writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":`+string(h.ID)+`,"result":{"sessionId":"G2"}}`)
		case "session/load":
			t.Fatalf("cross-provider replay probed foreign native id: %s", line)
		default:
			t.Fatalf("unexpected replay method %q", h.Method)
		}
	}
	<-recreatedCh
	wrote := writeLineAsync(clientInW, `{"jsonrpc":"2.0","id":8,"method":"session/prompt","params":{"sessionId":"E1","prompt":[]}}`)
	if forwarded := readLine(t, childIn); sessionID(parse(forwarded).Params) != "G2" {
		t.Fatalf("stable editor id did not map to Grok native G2: %s", forwarded)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":8,"result":{"stopReason":"end_turn"}}`)
	if recreated.Load() != 1 {
		t.Fatalf("SessionRecreated fired %d times, want once", recreated.Load())
	}
	clientInW.Close()
	<-done
}

// TestProxyReloadReturnsSnapshot: firing Reload returns a reloadError carrying a snapshot of the
// live state and stops the child — the editor's transport is meant to survive the re-exec.
func TestProxyReloadReturnsSnapshot(t *testing.T) {
	c1 := newFakeChild()
	c1.provider = "codex"
	factory := func(context.Context) (*Child, error) { return c1.child(), nil }
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	clientOut := bufio.NewReader(clientOutR)
	childIn1 := bufio.NewReader(c1.inR)
	reload := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunWith(context.Background(), clientInR, clientOutW, factory, nil, RunOpts{Reload: reload})
	}()

	// Establish initialize + a session so the snapshot has state to carry.
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	readLine(t, clientOut)
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	readLine(t, childIn1)
	writeLine(t, c1.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	readLine(t, clientOut)

	close(reload) // request the reload
	err := <-done
	snap, ok := ReloadSnapshot(err)
	if !ok || snap == nil {
		t.Fatalf("a reload should return a reloadError carrying a snapshot, got %v", err)
	}
	if len(snap.Initialize) == 0 {
		t.Errorf("snapshot should carry the initialize request: %+v", snap)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].EditorID != "S1" {
		t.Errorf("snapshot should carry session S1: %+v", snap.Sessions)
	}
}

// TestProxyResumeReplayTimeoutRespawnsClean: if the FIRST box after a re-exec HANGS during resume
// replay (errReplayTimeout), the proxy must NOT pump the hung child (that freezes the editor and
// races the reader). It stops the hung child, drops the restored sessions, and spawns a clean first
// child so NEW threads still work. Regression for the resume-degrade blocker.
func TestProxyResumeReplayTimeoutRespawnsClean(t *testing.T) {
	defer func(g time.Duration) { replayStartupGrace = g }(replayStartupGrace)
	replayStartupGrace = 80 * time.Millisecond // the hung first child times out fast

	c1 := newFakeChild() // never answers replay → errReplayTimeout
	c2 := newFakeChild() // the clean respawn
	c1.provider, c2.provider = "codex", "codex"
	var calls atomic.Int32
	factory := func(context.Context) (*Child, error) {
		if calls.Add(1) == 1 {
			return c1.child(), nil // the hung first box
		}
		return c2.child(), nil // clean respawn (and any teardown re-spawn — never blocks)
	}
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	clientOut := bufio.NewReader(clientOutR)
	go drainReader(bufio.NewReader(c1.inR)) // let replay's writes to the hung child complete

	snap := &Snapshot{
		Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		Sessions:   []SessionSnap{{EditorID: "S1", AdapterID: "N1", Provider: "codex", Params: json.RawMessage(`{"cwd":"/w"}`), Turned: true}},
	}
	done := make(chan error, 1)
	go func() {
		done <- RunWith(context.Background(), clientInR, clientOutW, factory, nil, RunOpts{Resume: snap})
	}()

	// The hung child times out; a brand-new session must then land on the CLEAN respawn (c2), proving
	// the proxy didn't freeze on c1 and recovered to a working first child.
	childIn2 := bufio.NewReader(c2.inR)
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":9,"method":"session/new","params":{"cwd":"/w2"}}`)
	if m := parse(readLine(t, childIn2)).Method; m != "session/new" {
		t.Fatalf("clean respawn (c2) should receive the new session/new, got %q", m)
	}
	// Native IDs belong to a child generation; a fresh child may reuse the abandoned N1.
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","id":9,"result":{"sessionId":"N1"}}`)
	if h := parse(readLine(t, clientOut)); string(h.ID) != "9" || sessionID(h.Result) != "N1" {
		t.Errorf("new session inherited abandoned resume identity: id=%s result=%s", h.ID, h.Result)
	}
	writeLine(t, c2.outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"N1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fresh"}}}}`)
	if h := parse(readLine(t, clientOut)); sessionID(h.Params) != "N1" {
		t.Errorf("fresh session update inherited abandoned resume identity: %s", h.Params)
	}
	if calls.Load() < 2 {
		t.Fatalf("hung first box should have forced a respawn (>=2 factory calls), got %d", calls.Load())
	}

	clientInW.Close() // client gone → the proxy stops the live child and returns; no c2.outW race
	<-done
}

// A caller learns that the proxy is stopping before its child is stopped — once, however many shutdown
// paths fire — so it can tear down its own independent resources (the editor's parked boxes) at the same
// time instead of after the active box.
func TestRunWithAnnouncesStoppingBeforeStoppingTheChild(t *testing.T) {
	var events []string
	var mu sync.Mutex
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}
	fake := newFakeChild()
	factory := func(context.Context) (*Child, error) {
		child := fake.child()
		stop := child.Stop
		child.Stop = func() { record("stop"); stop() }
		return child, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- RunWith(ctx, clientInR, clientOutW, factory, nil, RunOpts{Stopping: func() { record("stopping") }})
	}()
	writeLine(t, clientInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	readLine(t, bufio.NewReader(fake.inR))
	writeLine(t, fake.outW, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	readLine(t, bufio.NewReader(clientOutR))
	go func() { _, _ = io.Copy(io.Discard, clientOutR) }()
	clientInW.Close() // the editor goes away...
	cancel()          // ...and the process is signalled too: two shutdown paths, one announcement
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunWith did not return after the editor left")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 || events[0] != "stopping" || slices.Index(events, "stop") < 1 || slices.Index(events[1:], "stopping") >= 0 {
		t.Fatalf("shutdown events = %v, want one stopping announcement before the child's stop", events)
	}
}

// Run proxies the editor to a factory-spawned child, restarting it transparently — a thin wrapper
// over RunWith with no resume/reload (the shape existing callers use).
func Run(ctx context.Context, clientIn io.Reader, clientOut io.Writer, factory Factory, hooks *Hooks) error {
	return RunWith(ctx, clientIn, clientOut, factory, hooks, RunOpts{})
}

// forceSession starts an acknowledgement-gated settings chain for one established session. The
// chain is serialized because model changes can reset effort, and prompts wait until it completes.
func (p *proxy) forceSession(sid string) {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	p.mu.Lock()
	child, generation := p.child, p.generation
	p.mu.Unlock()
	p.forceSessionFor(child, generation, sid)
}

// replay brings a freshly-started child up to the editor's current view: re-send
// initialize and a session/load for each live session, consuming their responses
// (and any chatter emitted while loading) so the editor doesn't see them; then fail
// any requests that were in flight when the old child died.
func (p *proxy) replay(c *Child, br *bufio.Reader) error {
	return p.replayAt(c, br, p.currentRestartEpoch())
}

// swapChild publishes c as the live child AND fails the requests that were in flight, in one
// critical section. The two MUST be atomic: a request that arrives during the swap is then
// either (a) seen before the lock — added to pending, failed here, and (since p.child was still
// the dead child) written there and dropped, so the editor's retry is the only delivery; or
// (b) seen after the lock — routed to the live child and NOT in the failed snapshot. Splitting
// setChild and failAllPending left a window where a request could be BOTH routed to the live
// child AND failed — a duplicate response and a re-executed prompt. (Run publishes the initial
// child via setChild; only swaps come through here.)
//
// keep spares request ids replay is about to re-send transparently (a turn in flight at a manual
// switch): they get the resend's real response instead of an error, so the editor's turn completes
// on the new box. The resend re-registers them as pending via fromClient right after the swap —
// before the new child's pump starts, so no response can race the gap.
func (p *proxy) swapChild(c *Child, keep map[string]bool, forces map[string][][]byte, bindings map[string]replayBinding) {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	_, _, _ = p.swapChildAt(c, keep, nil, forces, bindings, nil, nil, p.currentRestartEpoch(), false)
}

// An answer the proxy makes itself still ends the request for the controller, which is holding
// what a reopen's opening message took. Each of these once wrote straight to the editor.
func TestProxyOwnAnswersReachTheController(t *testing.T) {
	held := []clientLine{{line: []byte(`{"jsonrpc":"2.0","id":7,"method":"session/load","params":{"sessionId":"S"}}` + "\n")}}
	for name, fail := range map[string]func(p *proxy){
		"give up":        func(p *proxy) { p.failAllPending() },
		"reload":         func(p *proxy) { p.beginReload() },
		"held":           func(p *proxy) { p.failHeldPrompts(held) },
		"closed":         func(p *proxy) { p.failHeldPromptsForLifecycle(held, "closed") },
		"refused reload": func(p *proxy) { p.pending = map[string]bool{}; p.beginReload(); p.fromClient(held[0].line) },
		// The controller has already taken the opening message when the reload begins.
		"reload after the controller": func(p *proxy) {
			p.pending = map[string]bool{}
			p.hooks.FromEditor = func([]byte) (bool, []byte, []byte, bool) {
				p.reloading.Store(true)
				return false, nil, nil, false
			}
			p.fromClient(held[0].line)
		},
		"reload after the controller translated": func(p *proxy) {
			p.pending = map[string]bool{}
			p.hooks.FromEditor = func(line []byte) (bool, []byte, []byte, bool) {
				p.reloading.Store(true)
				return true, nil, line, false
			}
			p.fromClient(held[0].line)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			p := &proxy{
				out: &out, pending: map[string]bool{"7": true}, sessions: map[string]*sess{}, byAdapter: map[string]string{},
				sessionReqs: map[string]sessionRequest{}, setupReqs: map[string]setupRequest{},
				hooks: &Hooks{ToEditor: func(line []byte) ([]byte, bool) {
					if h := parse(line); string(h.ID) != "7" || len(h.Error) == 0 {
						t.Errorf("the controller saw %s", line)
					}
					return []byte("from the controller\n"), false
				}},
			}
			fail(p)
			if out.String() != "from the controller\n" {
				t.Fatalf("the editor got %q", out.String())
			}
		})
	}
}

// A request can hold controlMu while it writes to a child that stopped reading, and only stopping that
// child frees it. Reload answers under controlMu, so it has to stop the child first, and the snapshot
// that leads to the re-exec has to wait for those answers.
func TestReloadAnswersEvenWhenARequestIsStuckOnTheChild(t *testing.T) {
	writer := &blockingWriteCloser{entered: make(chan struct{}), release: make(chan struct{})}
	var out bytes.Buffer
	p := &proxy{
		out: &out, pending: map[string]bool{"7": true}, sessions: map[string]*sess{}, byAdapter: map[string]string{},
		sessionReqs: map[string]sessionRequest{}, setupReqs: map[string]setupRequest{},
		child: &Child{In: writer, Stop: func() { close(writer.release) }},
	}
	go p.fromClient([]byte(`{"jsonrpc":"2.0","id":8,"method":"ping"}` + "\n"))
	<-writer.entered
	snapshotted := make(chan string, 1)
	go p.beginReload()
	go func() {
		for !p.reloading.Load() {
			time.Sleep(time.Millisecond)
		}
		p.snapshot()
		p.controlMu.Lock()
		defer p.controlMu.Unlock()
		snapshotted <- out.String()
	}()
	select {
	case got := <-snapshotted:
		if !strings.Contains(got, `"id":7`) {
			t.Fatalf("the snapshot overtook the answer: %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reload waited for a request that only stopping the child could free")
	}
}

// The re-exec follows the snapshot, so an answer still being written would be lost with this process.
func TestReloadSnapshotWaitsForTheAnswers(t *testing.T) {
	writer := &blockingWriteCloser{entered: make(chan struct{}), release: make(chan struct{})}
	p := &proxy{out: writer, pending: map[string]bool{"7": true}, sessionReqs: map[string]sessionRequest{}, setupReqs: map[string]setupRequest{}}
	go p.beginReload()
	<-writer.entered
	snapshotted := make(chan struct{})
	go func() {
		p.snapshot()
		close(snapshotted)
	}()
	select {
	case <-snapshotted:
		t.Fatal("the snapshot overtook an answer still being written")
	case <-time.After(100 * time.Millisecond):
	}
	close(writer.release)
	select {
	case <-snapshotted:
	case <-time.After(10 * time.Second):
		t.Fatal("the snapshot never followed the answers")
	}
}

// With no box running (every start failed), a new thread has no session or provider to name: the
// editor hears where the reason is, never a sentence with blanks in it.
func TestProxyNewThreadWithNoBoxSaysWhereTheReasonIs(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{
		out: &out, sessions: map[string]*sess{}, byAdapter: map[string]string{}, sessionReqs: map[string]sessionRequest{},
		pending: map[string]bool{}, retired: map[string]bool{}, unavailable: map[string]bool{}, reactivating: map[string]string{},
		injected: map[string][]byte{}, forceByID: map[string]*forceChain{}, forceBySess: map[string]*forceChain{}, forceFailed: map[string]string{},
		restartHeld: map[restartHeldKey]clientLine{},
	}
	p.fromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/repo","mcpServers":[]}}` + "\n"))
	got := out.String()
	if !strings.Contains(got, `"id":2`) || !strings.Contains(got, "could not start this project's box") || strings.Contains(got, "Session  ") {
		t.Fatalf("new thread with no box got %s", got)
	}
}

// A target can carry a setting the adapter offers only for some models (Claude's fast mode). Its
// refusal must not fail the session: prompts run, and the editor sees the last options that applied.
func TestProxyRefusedOptionalSettingKeepsSessionUsable(t *testing.T) {
	model, fast := InjectPrefix+"opt-model", InjectPrefix+"opt-fast"
	h := newProxyHarness(t, 1, &Hooks{
		SessionReady: func(sid string) [][]byte {
			return [][]byte{
				[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"m"}}`+"\n", model, sid)),
				[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"fast","value":"on"}}`+"\n", fast, sid)),
			}
		},
		OptionalSetting: func(request []byte) bool { return strings.Contains(string(request), `"configId":"fast"`) },
	})
	c := h.children[0]
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":7,"method":"session/load","params":{"cwd":"/w","sessionId":"S1"}}`)
	readLine(t, h.childIn[0])
	wrote := writeLineAsync(c.outW, `{"jsonrpc":"2.0","id":7,"result":{"configOptions":[]}}`)
	if setting := readLine(t, h.childIn[0]); string(trimQuotes(parse(setting).ID)) != model {
		t.Fatalf("first target setting = %s", setting)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if response := readLine(t, h.clientOut); idStr(t, response) != "7" {
		t.Fatalf("session/load response = %s", response)
	}
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":8,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	wrote = writeLineAsync(c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"configOptions":[{"id":"model","currentValue":"m"}]}}`, model))
	if setting := readLine(t, h.childIn[0]); string(trimQuotes(parse(setting).ID)) != fast {
		t.Fatalf("second target setting = %s", setting)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	wrote = writeLineAsync(c.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"error":{"code":-32602,"message":"Unknown config option: fast"}}`, fast))
	update := readLine(t, h.clientOut)
	if !strings.Contains(string(update), "config_option_update") || !strings.Contains(string(update), `"currentValue":"m"`) {
		t.Fatalf("editor did not get the options that applied: %s", update)
	}
	if prompt := readLine(t, h.childIn[0]); method(t, prompt) != "session/prompt" {
		t.Fatalf("held prompt was not released after a refused optional setting: %s", prompt)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	writeLine(t, c.outW, `{"jsonrpc":"2.0","id":8,"result":{"stopReason":"end_turn"}}`)
	if response := readLine(t, h.clientOut); idStr(t, response) != "8" || strings.Contains(string(response), "error") {
		t.Fatalf("prompt response = %s", response)
	}
	_ = h.shutdown()
}

func TestFreshSessionRetiresOnlyAnIdleApprovedCheckout(t *testing.T) {
	var adapter recordingWriteCloser
	var closed string
	allowed := false
	p := proxy{child: &Child{In: &adapter}, initResult: json.RawMessage(`{}`), hooks: &Hooks{
		FreshCheckout: func() bool { return allowed },
		SessionClosed: func(id string) { closed = id },
	}, sessions: map[string]*sess{"old": {adapterID: "native", params: json.RawMessage(`{"cwd":"/project","sessionId":"native","history":"previous"}`)}}}
	req := parse([]byte(`{"jsonrpc":"2.0","id":2,"method":"_coop/session/fresh","params":{"sessionId":"old","cwd":"/different"}}`))
	refused := func() {
		t.Helper()
		if p.freshSession(req) != nil || closed != "" || p.sessions["old"].closed || adapter.Len() != 0 {
			t.Fatal("reset an ineligible session")
		}
	}
	refused()
	allowed = true
	p.child.HoldPrompts = true
	refused()
	p.child.HoldPrompts = false
	p.pending = map[string]bool{"1": true}
	refused()
	p.pending = nil
	msg := parse(p.freshSession(req))
	if msg.Method != "session/new" || string(msg.ID) != "2" || string(msg.Params) != `{"cwd":"/project","mcpServers":[]}` || closed != "old" || !p.retired["native"] {
		t.Fatalf("unexpected new session: %+v", msg)
	}
	if close := parse(adapter.Bytes()); close.Method != "session/close" || sessionID(close.Params) != "native" {
		t.Fatal(adapter.String())
	}
	if p.freshSession(req) != nil {
		t.Fatal("reused a closed session")
	}
}

func TestFreshSessionRoundTripKeepsOneAdapter(t *testing.T) {
	h := newProxyHarness(t, 1, &Hooks{FreshCheckout: func() bool { return true }})
	h.initialize(0)
	h.newSession(0, "first")
	for _, ids := range [][2]string{{"first", "second"}, {"second", "third"}} {
		writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"_coop/session/fresh","params":{"sessionId":"`+ids[0]+`"}}`)
		end := parse(readLine(t, h.childIn[0]))
		if end.Method != "session/close" || sessionID(end.Params) != ids[0] {
			t.Fatalf("expected to close %s, got %+v", ids[0], end)
		}
		if next := parse(readLine(t, h.childIn[0])); next.Method != "session/new" || sessionID(next.Params) != "" {
			t.Fatalf("expected fresh session, got %+v", next)
		}
		writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":`+string(end.ID)+`,"result":{}}`)
		writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"`+ids[1]+`"}}`)
		if response := parse(readLine(t, h.clientOut)); sessionID(response.Result) != ids[1] {
			t.Fatalf("missing %s, got %+v", ids[1], response)
		}
	}
	_ = h.shutdown()
}
