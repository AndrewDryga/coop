package acpproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

const holdingHandoffGuard = wait.Deadline

type holdingHandoffInput struct {
	pipe  *io.PipeWriter
	child *holdingHandoffChild
}

func (w *holdingHandoffInput) Write(p []byte) (int, error) {
	n, err := w.pipe.Write(p)
	if n > 0 {
		w.child.mu.Lock()
		w.child.writes = append(w.child.writes, append([]byte(nil), p[:n]...))
		w.child.mu.Unlock()
	}
	return n, err
}

func (w *holdingHandoffInput) Close() error { return w.pipe.Close() }

type holdingHandoffChild struct {
	inR, outR *io.PipeReader
	inW, outW *io.PipeWriter
	in        *bufio.Reader
	child     *Child

	mu     sync.Mutex
	writes [][]byte

	stopStarted chan struct{}
	stopRelease chan struct{}
	stopDone    chan struct{}
	stopOnce    sync.Once
	detachOnce  sync.Once
	blockedStop bool
}

func newHoldingHandoffChild(holding, blockedStop bool) *holdingHandoffChild {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &holdingHandoffChild{
		inR: inR, inW: inW, outR: outR, outW: outW, in: bufio.NewReader(inR),
		stopStarted: make(chan struct{}), stopRelease: make(chan struct{}), stopDone: make(chan struct{}),
		blockedStop: blockedStop,
	}
	c.child = &Child{
		In: &holdingHandoffInput{pipe: inW, child: c}, Out: outR, Provider: "codex", HoldPrompts: holding,
		DetachOutput: func() { c.detachOnce.Do(func() { _ = outR.Close() }) },
		Stop: func() {
			c.stopOnce.Do(func() {
				close(c.stopStarted)
				if c.blockedStop {
					<-c.stopRelease
				}
				_ = outR.Close()
				_ = outW.Close()
				_ = inR.Close()
				_ = inW.Close()
				close(c.stopDone)
			})
		},
	}
	return c
}

func (c *holdingHandoffChild) releaseStop() {
	select {
	case <-c.stopRelease:
	default:
		close(c.stopRelease)
	}
}

func (c *holdingHandoffChild) countMethod(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, line := range c.writes {
		if parse(line).Method == method {
			count++
		}
	}
	return count
}

type holdingHandoffRun struct {
	t *testing.T

	clientInR  *io.PipeReader
	clientInW  *io.PipeWriter
	clientOutR *io.PipeReader
	clientOutW *io.PipeWriter
	editor     chan []byte

	children  []*holdingHandoffChild
	restarter *Restarter
	cancel    context.CancelFunc
	runDone   chan struct{}
	runErr    error

	readers sync.WaitGroup
	moves   sync.WaitGroup
}

func newHoldingHandoffRun(t *testing.T, old *holdingHandoffChild, opts RunOpts, next Factory, children ...*holdingHandoffChild) *holdingHandoffRun {
	t.Helper()
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &holdingHandoffRun{
		t: t, clientInR: clientInR, clientInW: clientInW, clientOutR: clientOutR, clientOutW: clientOutW,
		editor: make(chan []byte, 32), children: append([]*holdingHandoffChild{old}, children...),
		restarter: opts.Restarter, cancel: cancel, runDone: make(chan struct{}),
	}
	factoryCalls := atomic.Int32{}
	factory := func(attempt context.Context) (*Child, error) {
		if factoryCalls.Add(1) == 1 {
			return old.child, nil
		}
		return next(attempt)
	}
	t.Cleanup(h.close)
	h.readers.Add(1)
	go func() {
		defer h.readers.Done()
		defer close(h.editor)
		_ = readLines(bufio.NewReader(clientOutR), maxBoxLine, func(line []byte) error {
			h.editor <- clone(line)
			return nil
		})
	}()
	go func() {
		h.runErr = RunWith(ctx, clientInR, clientOutW, factory, &Hooks{PromptHeld: func(string) []byte { return []byte(heldStatus) }}, opts)
		close(h.runDone)
	}()
	return h
}

func (h *holdingHandoffRun) close() {
	for _, child := range h.children {
		child.releaseStop()
	}
	h.cancel()
	_ = h.clientInW.Close()
	_ = h.clientInR.Close()
	for _, child := range h.children {
		child.child.Stop()
	}
	_ = h.clientOutW.Close()
	_ = h.clientOutR.Close()
	select {
	case <-h.runDone:
	case <-time.After(holdingHandoffGuard):
		h.t.Error("holding handoff fixture left Run alive after cleanup")
	}
	wait := make(chan struct{})
	go func() {
		h.moves.Wait()
		h.readers.Wait()
		close(wait)
	}()
	select {
	case <-wait:
	case <-time.After(holdingHandoffGuard):
		h.t.Error("holding handoff fixture left helper goroutines alive after cleanup")
	}
}

func (h *holdingHandoffRun) readLine(reader *bufio.Reader) []byte {
	h.t.Helper()
	type result struct {
		line []byte
		err  error
	}
	read := make(chan result, 1)
	h.readers.Add(1)
	go func() {
		defer h.readers.Done()
		line, err := reader.ReadBytes('\n')
		read <- result{line: line, err: err}
	}()
	select {
	case got := <-read:
		if got.err != nil && len(got.line) == 0 {
			h.t.Fatalf("read ACP frame: %v", got.err)
		}
		return got.line
	case <-time.After(holdingHandoffGuard):
		h.t.Fatal("timed out reading an ACP frame")
		return nil
	}
}

func (h *holdingHandoffRun) readEditor() []byte {
	h.t.Helper()
	select {
	case line, ok := <-h.editor:
		if !ok {
			h.t.Fatal("editor output closed before its answer")
		}
		return line
	case <-time.After(holdingHandoffGuard):
		h.t.Fatal("timed out reading an editor frame")
		return nil
	}
}

func (h *holdingHandoffRun) promptAnswer() header {
	h.t.Helper()
	for {
		frame := parse(h.readEditor())
		if string(frame.ID) == "3" {
			return frame
		}
	}
}

func (h *holdingHandoffRun) prepareHeldPrompt(old *holdingHandoffChild) {
	h.t.Helper()
	writeLine(h.t, h.clientInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if frame := parse(h.readLine(old.in)); frame.Method != "initialize" {
		h.t.Fatalf("holding child got %q for initialize", frame.Method)
	}
	writeLine(h.t, old.outW, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	h.readEditor()

	writeLine(h.t, h.clientInW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w"}}`)
	if frame := parse(h.readLine(old.in)); frame.Method != "session/new" {
		h.t.Fatalf("holding child got %q for session/new", frame.Method)
	}
	writeLine(h.t, old.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	h.readEditor()

	writeLine(h.t, h.clientInW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	if line := string(h.readEditor()); !strings.Contains(line, "waiting for the box") {
		h.t.Fatalf("editor did not hear the held-prompt notice: %s", line)
	}
}

func (h *holdingHandoffRun) startMove(force bool) <-chan bool {
	h.t.Helper()
	done := make(chan bool, 1)
	h.moves.Add(1)
	go func() {
		defer h.moves.Done()
		if force {
			done <- h.restarter.ForceOffHolding()
			return
		}
		done <- h.restarter.MoveOffHolding()
	}()
	return done
}

func (h *holdingHandoffRun) awaitMove(done <-chan bool) bool {
	h.t.Helper()
	select {
	case moved := <-done:
		return moved
	case <-time.After(holdingHandoffGuard):
		h.t.Fatal("holding move did not return while the old Stop was blocked")
		return false
	}
}

func awaitHandoffSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(holdingHandoffGuard):
		t.Fatal(message)
	}
}

func assertRunWaitsForOldStop(t *testing.T, h *holdingHandoffRun) {
	t.Helper()
	select {
	case <-h.runDone:
		t.Fatal("Run returned before joining the old holding child's Stop")
	case <-time.After(50 * time.Millisecond):
	}
}

func answerHoldingHandoffReplay(t *testing.T, h *holdingHandoffRun, child *holdingHandoffChild) {
	t.Helper()
	initialize := parse(h.readLine(child.in))
	if initialize.Method != "initialize" {
		t.Fatalf("replacement replay began with %q, want initialize", initialize.Method)
	}
	writeLine(t, child.outW, `{"jsonrpc":"2.0","id":`+string(initialize.ID)+`,"result":{}}`)

	newSession := parse(h.readLine(child.in))
	if newSession.Method != "session/new" {
		t.Fatalf("replacement replay continued with %q, want session/new", newSession.Method)
	}
	writeLine(t, child.outW, `{"jsonrpc":"2.0","id":`+string(newSession.ID)+`,"result":{"sessionId":"S1"}}`)
}

func receiveHeldPrompt(t *testing.T, h *holdingHandoffRun, child *holdingHandoffChild) {
	t.Helper()
	frame := parse(h.readLine(child.in))
	if frame.Method != "session/prompt" || string(frame.ID) != "3" {
		t.Fatalf("replacement got %q (id %s), want held prompt 3", frame.Method, frame.ID)
	}
	writeLine(t, child.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	if frame := h.promptAnswer(); frame.Error != nil || !strings.Contains(string(frame.Result), "end_turn") {
		t.Fatalf("editor got %+v for the held prompt", frame)
	}
	if got := child.countMethod("session/prompt"); got != 1 {
		t.Fatalf("replacement received the held prompt %d times, want exactly once", got)
	}
}

func TestHoldingHandoffStartsReplacementBeforeStoppingOldChild(t *testing.T) {
	for _, tt := range []struct {
		name   string
		force  bool
		reload bool
	}{
		{name: "move disconnect"},
		{name: "force reload", force: true, reload: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := newHoldingHandoffChild(true, true)
			replacement := newHoldingHandoffChild(false, false)
			factoryEntered := make(chan struct{}, 1)
			factorySawStop := make(chan bool, 1)
			reload := make(chan struct{})
			next := func(context.Context) (*Child, error) {
				select {
				case <-old.stopStarted:
					factorySawStop <- true
				default:
					factorySawStop <- false
				}
				factoryEntered <- struct{}{}
				return replacement.child, nil
			}
			opts := RunOpts{Restarter: &Restarter{}}
			if tt.reload {
				opts.Reload = reload
			}
			h := newHoldingHandoffRun(t, old, opts, next, replacement)
			h.prepareHeldPrompt(old)

			moveDone := h.startMove(tt.force)
			awaitHandoffSignal(t, factoryEntered, "replacement factory did not enter while the old holding child was still running")
			select {
			case stopped := <-factorySawStop:
				if stopped {
					t.Fatal("old holding child's Stop began before the replacement factory entered")
				}
			default:
				t.Fatal("replacement factory did not report the old Stop state")
			}
			if !h.awaitMove(moveDone) {
				t.Fatal("holding move was refused")
			}
			awaitHandoffSignal(t, old.stopStarted, "old holding child was not stopped after the replacement factory entered")
			select {
			case <-old.stopDone:
				t.Fatal("old holding child's Stop completed before its barrier was released")
			default:
			}

			answerHoldingHandoffReplay(t, h, replacement)
			receiveHeldPrompt(t, h, replacement)
			select {
			case <-old.stopDone:
				t.Fatal("old holding child's Stop completed before its barrier was released")
			default:
			}
			if got := old.countMethod("session/prompt"); got != 0 {
				t.Fatalf("old holding child received %d prompts", got)
			}

			if tt.reload {
				close(reload)
			} else {
				_ = h.clientInW.Close()
			}
			awaitHandoffSignal(t, replacement.stopDone, "Run did not stop the replacement during cleanup")
			assertRunWaitsForOldStop(t, h)
			old.releaseStop()
			awaitHandoffSignal(t, old.stopDone, "old holding child Stop did not finish after release")
			awaitHandoffSignal(t, h.runDone, "Run did not finish after joining old Stop")
			if tt.reload {
				if _, ok := ReloadSnapshot(h.runErr); !ok {
					t.Fatalf("reload returned %v, want a snapshot", h.runErr)
				}
			} else if h.runErr != nil {
				t.Fatalf("editor disconnect returned %v, want nil", h.runErr)
			}
		})
	}
}

func TestRestartFailureKeepsPrivateDetailsOutOfTheThread(t *testing.T) {
	for cause, text := range map[error]string{
		ErrEditorCheckpoint: "save the private checkout",
		ErrEditorCheckout:   "reopen the private checkout",
		ErrEditorSharing:    "file sharing",
		ErrEditorTarget:     "network access",
	} {
		got := restartFailureText(errors.Join(cause, errors.New("private path")))
		if !strings.Contains(got, text) || strings.Contains(got, "private path") {
			t.Errorf("%v: %s", cause, got)
		}
	}
}

// A known cause is one plain sentence in the thread and the first line of the error, for an app that
// shows one line. The error itself stays out of the thread.
func TestRestartFailureNamesAKnownCause(t *testing.T) {
	err := RestartFailure(ErrEditorCheckout, CauseForkBusy, errors.New("/private/path is held"))
	got := restartFailureText(err)
	if !strings.Contains(got, "\n\nCould not reopen the private checkout: another co:op command is using this fork.\n\n") ||
		strings.Contains(got, "/private") || strings.Contains(got, "agent log") {
		t.Errorf("thread text = %s", got)
	}
	first, rest, _ := strings.Cut(err.Error(), "\n")
	if first != "could not reopen the private checkout: another co:op command is using this fork" || rest != "/private/path is held" {
		t.Errorf("error = %q", err)
	}
	if !errors.Is(err, ErrEditorCheckout) {
		t.Error("the stage is lost")
	}
	if got := restartFailureText(RestartFailure(ErrEditorCheckout, nil, errors.New("/private/path is held"))); !strings.Contains(got, "agent log") || strings.Contains(got, "/private") {
		t.Errorf("unknown cause = %s", got)
	}
}

func TestRestartFailureTellsTheOpenThreadOnlyTheKnownReason(t *testing.T) {
	old := newHoldingHandoffChild(true, false)
	opts := RunOpts{Restarter: &Restarter{}, ChildFailed: func(ChildFailure) {}}
	h := newHoldingHandoffRun(t, old, opts, func(context.Context) (*Child, error) {
		return nil, errors.Join(ErrStatusRefresh, errors.New("private path"))
	})
	h.prepareHeldPrompt(old)
	if !h.awaitMove(h.startMove(false)) {
		t.Fatal("holding move was refused")
	}
	line := string(h.readEditor())
	if !strings.Contains(line, "The box could not restart") || !strings.Contains(line, "Project status kept changing") || strings.Contains(line, "private path") {
		t.Fatal(line)
	}
	if answer := h.promptAnswer(); len(answer.Error) == 0 {
		t.Fatal("failed replacement acknowledged the held prompt")
	}
}

func TestHoldingHandoffStopsOldChildWhenReplacementFactoryFails(t *testing.T) {
	old := newHoldingHandoffChild(true, true)
	factoryEntered := make(chan struct{}, 1)
	factorySawStop := make(chan bool, 1)
	factoryErr := errors.New("replacement factory failed")
	next := func(context.Context) (*Child, error) {
		select {
		case <-old.stopStarted:
			factorySawStop <- true
		default:
			factorySawStop <- false
		}
		factoryEntered <- struct{}{}
		return nil, factoryErr
	}
	h := newHoldingHandoffRun(t, old, RunOpts{Restarter: &Restarter{}}, next)
	h.prepareHeldPrompt(old)
	moveDone := h.startMove(false)
	awaitHandoffSignal(t, factoryEntered, "replacement factory did not enter while the old holding child was still running")
	if <-factorySawStop {
		t.Fatal("old holding child's Stop began before the replacement factory entered")
	}
	if !h.awaitMove(moveDone) {
		t.Fatal("holding move was refused")
	}
	awaitHandoffSignal(t, old.stopStarted, "old holding child was not stopped after replacement factory failure")
	if frame := h.promptAnswer(); frame.Error == nil {
		t.Fatalf("terminal factory failure did not fail held prompt: %+v", frame)
	}
	if got := old.countMethod("session/prompt"); got != 0 {
		t.Fatalf("old holding child received %d prompts after replacement factory failure", got)
	}
	assertRunWaitsForOldStop(t, h)
	old.releaseStop()
	awaitHandoffSignal(t, old.stopDone, "old holding child Stop did not finish after release")
	awaitHandoffSignal(t, h.runDone, "Run did not finish after replacement factory failure")
	if !errors.Is(h.runErr, factoryErr) {
		t.Fatalf("Run error = %v, want %v", h.runErr, factoryErr)
	}
}

func TestHoldingHandoffStopsOldChildWhenFactoryWaitIsInterrupted(t *testing.T) {
	for _, action := range []string{"cancel", "reload"} {
		t.Run(action, func(t *testing.T) {
			old := newHoldingHandoffChild(true, true)
			factoryEntered := make(chan struct{}, 1)
			factoryReturned := make(chan struct{})
			factorySawStop := make(chan bool, 1)
			reload := make(chan struct{})
			next := func(ctx context.Context) (*Child, error) {
				select {
				case <-old.stopStarted:
					factorySawStop <- true
				default:
					factorySawStop <- false
				}
				factoryEntered <- struct{}{}
				<-ctx.Done()
				close(factoryReturned)
				return nil, ctx.Err()
			}
			opts := RunOpts{Restarter: &Restarter{}}
			if action == "reload" {
				opts.Reload = reload
			}
			h := newHoldingHandoffRun(t, old, opts, next)
			h.prepareHeldPrompt(old)
			moveDone := h.startMove(false)
			awaitHandoffSignal(t, factoryEntered, "replacement factory did not enter while the old holding child was still running")
			if <-factorySawStop {
				t.Fatal("old holding child's Stop began before the replacement factory entered")
			}
			if !h.awaitMove(moveDone) {
				t.Fatal("holding move was refused")
			}

			if action == "reload" {
				close(reload)
			} else {
				h.cancel()
			}
			awaitHandoffSignal(t, factoryReturned, "factory did not leave its wait after cancellation")
			awaitHandoffSignal(t, old.stopStarted, "old holding child was not stopped after factory wait interruption")
			if action == "reload" {
				if frame := h.promptAnswer(); frame.Error == nil {
					t.Fatalf("reload did not fail held prompt: %+v", frame)
				}
			}
			if got := old.countMethod("session/prompt"); got != 0 {
				t.Fatalf("old holding child received %d prompts after factory wait interruption", got)
			}
			assertRunWaitsForOldStop(t, h)
			old.releaseStop()
			awaitHandoffSignal(t, old.stopDone, "old holding child Stop did not finish after release")
			awaitHandoffSignal(t, h.runDone, "Run did not finish after factory wait interruption")
			if action == "reload" {
				if _, ok := ReloadSnapshot(h.runErr); !ok {
					t.Fatalf("reload returned %v, want a snapshot", h.runErr)
				}
			} else if !errors.Is(h.runErr, context.Canceled) {
				t.Fatalf("cancelled Run returned %v, want context.Canceled", h.runErr)
			}
		})
	}
}

func TestHoldingHandoffDiscardsAStaleChildAfterNewerTarget(t *testing.T) {
	old := newHoldingHandoffChild(true, true)
	stale := newHoldingHandoffChild(false, false)
	latest := newHoldingHandoffChild(false, false)
	factoryEntered := make(chan struct{}, 1)
	factorySawStop := make(chan bool, 2)
	latestEntered := make(chan struct{}, 1)
	var attempts atomic.Int32
	next := func(ctx context.Context) (*Child, error) {
		select {
		case <-old.stopStarted:
			factorySawStop <- true
		default:
			factorySawStop <- false
		}
		switch attempts.Add(1) {
		case 1:
			factoryEntered <- struct{}{}
			<-ctx.Done()
			return stale.child, nil // A factory may finish after its target was superseded.
		case 2:
			latestEntered <- struct{}{}
			return latest.child, nil
		default:
			return nil, errors.New("unexpected replacement attempt")
		}
	}
	h := newHoldingHandoffRun(t, old, RunOpts{Restarter: &Restarter{}}, next, stale, latest)
	h.prepareHeldPrompt(old)
	moveDone := h.startMove(false)
	awaitHandoffSignal(t, factoryEntered, "replacement factory did not enter while the old holding child was still running")
	if <-factorySawStop {
		t.Fatal("old holding child's Stop began before the replacement factory entered")
	}
	if !h.awaitMove(moveDone) {
		t.Fatal("holding move was refused")
	}

	if p := h.restarter.bound(); p == nil {
		t.Fatal("restarter was not bound during the factory wait")
	} else {
		p.triggerRestart() // A newer target advances the same restart epoch and cancels this attempt.
	}
	awaitHandoffSignal(t, stale.stopDone, "stale child returned by the superseded factory was not stopped")
	awaitHandoffSignal(t, latestEntered, "factory was not called again for the newer target")
	awaitHandoffSignal(t, old.stopStarted, "old holding child was not stopped after the latest factory entered")
	if got := stale.countMethod("session/prompt"); got != 0 {
		t.Fatalf("stale child received %d prompts after its target was superseded", got)
	}
	answerHoldingHandoffReplay(t, h, latest)
	receiveHeldPrompt(t, h, latest)
	select {
	case <-old.stopDone:
		t.Fatal("old holding child's Stop completed before its barrier was released")
	default:
	}
	_ = h.clientInW.Close()
	awaitHandoffSignal(t, latest.stopDone, "Run did not stop the latest child during cleanup")
	assertRunWaitsForOldStop(t, h)
	old.releaseStop()
	awaitHandoffSignal(t, old.stopDone, "old holding child Stop did not finish after release")
	awaitHandoffSignal(t, h.runDone, "Run did not finish after joining old Stop")
	if h.runErr != nil {
		t.Fatalf("editor disconnect returned %v, want nil", h.runErr)
	}
}

func TestHoldingHandoffBoundsUnfinishedRetirements(t *testing.T) {
	old := newHoldingHandoffChild(true, true)
	stillHolding := newHoldingHandoffChild(true, false)
	real := newHoldingHandoffChild(false, false)
	queue := make(chan *Child, 2)
	queue <- stillHolding.child
	queue <- real.child
	h := newHoldingHandoffRun(t, old, RunOpts{Restarter: &Restarter{}}, func(ctx context.Context) (*Child, error) {
		select {
		case child := <-queue:
			return child, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, stillHolding, real)
	h.prepareHeldPrompt(old)
	if !h.awaitMove(h.startMove(false)) {
		t.Fatal("first move refused")
	}
	answerHoldingHandoffReplay(t, h, stillHolding)
	wait.For(t, "replacement holding replay finished", func() bool {
		p := h.restarter.bound()
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.movableOffHoldingLocked()
	})
	awaitHandoffSignal(t, old.stopStarted, "first holding retirement did not start")
	if h.awaitMove(h.startMove(false)) || h.awaitMove(h.startMove(true)) {
		t.Fatal("another holding move was accepted before the first retirement finished")
	}
	p := h.restarter.bound()
	p.mu.Lock()
	retired := p.holdingRetired.done
	p.mu.Unlock()
	old.releaseStop()
	awaitHandoffSignal(t, retired, "first retirement did not finish")
	if !h.awaitMove(h.startMove(false)) {
		t.Fatal("holding move stayed refused after retirement finished")
	}
	answerHoldingHandoffReplay(t, h, real)
	receiveHeldPrompt(t, h, real)
	_ = h.clientInW.Close()
	awaitHandoffSignal(t, h.runDone, "Run did not join both retirements")
}

func TestHoldingHandoffWaitsForRestoredReplayTail(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprint("force=", force), func(t *testing.T) {
			r := &Restarter{}
			moved := make(chan bool, 1)
			hooks := &Hooks{ShouldRecreateSession: func(string) bool { return true }, SessionRecreated: func(string) {
				// The hook already holds controlMu. Exercise the same atomic move decision
				// at this published-but-not-yet-released boundary without locking it twice.
				moved <- r.bound().restartChild(true, force)
			}}
			first := holdingChild()
			h := newProxyHarnessChildren(t, []*fakeChild{first}, hooks, RunOpts{Restarter: r, Resume: &Snapshot{
				Initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
				Sessions:   []SessionSnap{{EditorID: "S1", AdapterID: "S1", Provider: "codex", Params: []byte(`{"cwd":"/w"}`)}},
			}})
			holding := &holdingHarness{proxyHarness: h}
			holding.answerReplay(0)
			select {
			case accepted := <-moved:
				if accepted {
					t.Fatal("holding move interrupted the restored replay tail")
				}
			case <-time.After(holdingHandoffGuard):
				t.Fatal("restored replay never published its session")
			}
		})
	}
}
