package acpproxy

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// openTwoThreads leaves threads S1 and S2 open on child 0.
func openTwoThreads(h *proxyHarness) {
	h.t.Helper()
	h.initialize(0)
	for i, sid := range []string{"S1", "S2"} {
		writeLine(h.t, h.clientIn, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/new","params":{"cwd":"/r"}}`, 10+i))
		readLine(h.t, h.childIn[0])
		writeLine(h.t, h.children[0].outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":%q}}`, 10+i, sid))
		readLine(h.t, h.clientOut)
	}
}

// The harness pipes hold nothing, so an adapter that writes before it reads is what a synchronous one is
// to a real pipe once a frame is larger than it.
func TestPromptReachesAnAdapterBusyWritingOutput(t *testing.T) {
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	const updates = 50
	go func() {
		for i := range updates {
			if _, err := fmt.Fprintf(h.children[0].outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t","n":%d}}}`+"\n", i); err != nil {
				return
			}
			if i == 0 {
				time.Sleep(50 * time.Millisecond) // the prompt below is on its way by now
			}
		}
	}()
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":20,"method":"session/prompt","params":{"sessionId":"S2","prompt":[]}}`)
	for i := range updates {
		if line := string(readLine(t, h.clientOut)); !strings.Contains(line, fmt.Sprintf(`"n":%d}`, i)) {
			t.Fatalf("update %d reached the editor as %s", i, line)
		}
	}
	if got := parse(readLine(t, h.childIn[0])); got.Method != "session/prompt" {
		t.Fatalf("the adapter read %+v, want the prompt", got)
	}
	_ = h.shutdown()
}

func TestEditorLeavingEndsAnAdapterThatStoppedReading(t *testing.T) {
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":20,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	_ = h.clientIn.Close()
	select {
	case <-h.runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the box outlived the editor, because the adapter had not read its prompt")
	}
}

func TestInputQueueKeepsOrderAndReportsAFailedWrite(t *testing.T) {
	r, w := io.Pipe()
	q := newInputQueue(w)
	line := []byte("one\n")
	for _, frame := range [][]byte{line, []byte("two\n")} {
		if n, err := q.Write(frame); n != len(frame) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	copy(line, "xxx") // the caller may reuse its bytes
	got := make([]byte, 8)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "one\ntwo\n" {
		t.Fatalf("the child read %q, %v", got, err)
	}
	_ = r.CloseWithError(io.ErrUnexpectedEOF)
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := q.Write([]byte("three\n")); err == io.ErrUnexpectedEOF {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a failed write was never reported")
		}
	}
}

func TestInputQueueHoldsTheEditorBackWhenTheChildIsFarBehind(t *testing.T) {
	was := maxQueuedInput
	maxQueuedInput = 4
	defer func() { maxQueuedInput = was }()
	r, w := io.Pipe()
	q := newInputQueue(w)
	_, _ = q.Write([]byte("12345\n"))
	room := make(chan struct{})
	go func() { q.waitForRoom(context.Background(), nil); close(room) }()
	select {
	case <-room:
		t.Fatal("the editor was read on while the child was behind")
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := io.ReadFull(r, make([]byte, 6)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-room:
	case <-time.After(3 * time.Second):
		t.Fatal("the editor stayed held after the child caught up")
	}
	_, _ = q.Write([]byte("12345\n"))
	_ = q.Close()
	q.waitForRoom(context.Background(), nil) // a closed queue holds nobody
}

// shrinkQueuedInput sets the limit before a harness starts and restores it after the harness ended.
func shrinkQueuedInput(t *testing.T, limit int) {
	was := maxQueuedInput
	maxQueuedInput = limit
	t.Cleanup(func() { maxQueuedInput = was })
}

func TestEditorLeavingEndsAnAdapterItIsHeldBackFrom(t *testing.T) {
	shrinkQueuedInput(t, 200)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	big := strings.Repeat("x", 200)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":20,"method":"session/prompt","params":{"sessionId":"S1","prompt":["`+big+`"]}}`)
	// The adapter reads nothing, so the editor is held back. What it says next is still read, or its end
	// would never show.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"S1"}}`)
	_ = h.clientIn.Close()
	select {
	case <-h.runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the box outlived the editor that was held back from it")
	}
}

func shrinkChildReadWindow(t *testing.T, window time.Duration) {
	was := childReadWindow
	childReadWindow = window
	t.Cleanup(func() { childReadWindow = was })
}

// sendBigPrompts sends prompts of over 200 bytes in S1, the last of them after what the proxy reads ahead.
func sendBigPrompts(h *proxyHarness, n int) {
	h.t.Helper()
	for i := range n {
		writeLine(h.t, h.clientIn, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":"S1","prompt":[%q]}}`, 20+i, strings.Repeat("x", 200)))
	}
}

// The editor's end is behind more than the proxy reads ahead, so only ending the box can show it.
func TestEditorLeavingEndsABoxThatReadNoneOfALotOfInput(t *testing.T) {
	shrinkQueuedInput(t, 200)
	shrinkChildReadWindow(t, 100*time.Millisecond)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	go func() { _, _ = io.Copy(io.Discard, h.clientOut) }() // the box's end answers what it was asked
	go func() {
		sendBigPrompts(h, 4)
		_ = h.clientIn.Close()
	}()
	select {
	case <-h.runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the box outlived the editor, whose end it hid by reading nothing")
	}
}

func TestThreadsHearWhyABoxThatReadsNothingIsReplaced(t *testing.T) {
	shrinkQueuedInput(t, 200)
	shrinkChildReadWindow(t, 50*time.Millisecond)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	sent := make(chan struct{})
	go func() { sendBigPrompts(h, 4); close(sent) }()
	wantThreadsTold(h, unreadInputText)
	go func() { _, _ = io.Copy(io.Discard, h.clientOut) }()
	<-sent
	_ = h.shutdown()
}

func TestUnreadPromptDoesNotStrandSmallCancellation(t *testing.T) {
	shrinkQueuedInput(t, 200)
	shrinkChildReadWindow(t, 50*time.Millisecond)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	go func() {
		sendBigPrompts(h, 1)
		writeLine(t, h.clientIn, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"S1"}}`)
	}()
	wantThreadsTold(h, unreadInputText)
	go func() { _, _ = io.Copy(io.Discard, h.clientOut) }()
	_ = h.shutdown()
}

func TestUnreadEndOfLargePrompt(t *testing.T) {
	shrinkQueuedInput(t, 4096)
	shrinkChildReadWindow(t, 500*time.Millisecond)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	go func() {
		writeLine(t, h.clientIn, fmt.Sprintf(`{"jsonrpc":"2.0","id":20,"method":"session/prompt","params":{"sessionId":"S1","prompt":[%q]}}`, strings.Repeat("x", inputChunk+200)))
	}()
	if _, err := io.CopyN(io.Discard, h.childIn[0], inputChunk); err != nil {
		t.Fatal(err)
	}
	wantThreadsTold(h, unreadInputText)
	go func() { _, _ = io.Copy(io.Discard, h.clientOut) }()
	_ = h.shutdown()
}

// One prompt can hold more than the limit, so a box that is still reading it must not look stuck.
func TestBoxThatReadsOneBigMessageSlowlyKeepsRunning(t *testing.T) {
	shrinkQueuedInput(t, 200)
	const window = 300 * time.Millisecond
	r, w := io.Pipe()
	q := newInputQueue(w)
	t.Cleanup(func() { _ = q.Close() })
	stopped := make(chan struct{})
	child := &Child{Stop: func() { close(stopped) }}
	child.answered.Store(true)
	waiting, done := context.WithCancel(context.Background())
	defer done()
	_, _ = q.Write([]byte(strings.Repeat("x", 12*inputChunk)))
	go q.stopUnread(waiting, child, maxQueuedInput, window)
	for range 10 { // over three windows, and nowhere near the end of the message
		time.Sleep(window / 3)
		if _, err := io.CopyN(io.Discard, r, inputChunk); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stopped:
			t.Fatal("a box that was still reading was stopped")
		default:
		}
	}
	select { // now it reads nothing
	case <-stopped:
	case <-time.After(20 * window):
		t.Fatal("a box that stopped in the middle of a message kept running")
	}
}

func TestBoxThatReadsSlowlyKeepsRunning(t *testing.T) {
	shrinkQueuedInput(t, 200)
	shrinkChildReadWindow(t, time.Second)
	h := newProxyHarness(t, 1, nil)
	openTwoThreads(h)
	const prompts = 6
	go sendBigPrompts(h, prompts)
	for i := range prompts {
		time.Sleep(300 * time.Millisecond)
		if got := parse(readLine(t, h.childIn[0])); string(got.ID) != fmt.Sprint(20+i) {
			t.Fatalf("the box read %+v, want prompt %d", got, 20+i)
		}
	}
	_ = h.shutdown()
}

// A box that asks for what it may not have and never reads the answers must not fill the host's memory.
func TestBoxThatReadsNoAnswersIsHeldBack(t *testing.T) {
	for name, tc := range map[string]struct {
		hooks *Hooks
		opts  RunOpts
	}{
		"refused":        {nil, RunOpts{NoEditorHostAccess: true}},
		"answered by us": {&Hooks{AutoReply: func([]byte) ([]byte, bool) { return []byte(strings.Repeat("y", 99) + "\n"), false }}, RunOpts{}},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkQueuedInput(t, 1000)
			h := newProxyHarnessWith(t, 1, tc.hooks, tc.opts)
			h.initialize(0)
			const requests = 200
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				for i := range requests {
					if _, err := fmt.Fprintf(h.children[0].outW, `{"jsonrpc":"2.0","id":%d,"method":"fs/read_text_file","params":{}}`+"\n", i); err != nil {
						return
					}
				}
			}()
			select {
			case <-sent:
				t.Fatal("every answer was held in memory for a box that reads none")
			case <-time.After(300 * time.Millisecond):
			}
			for range requests {
				readLine(t, h.childIn[0])
			}
			select {
			case <-sent:
			case <-time.After(3 * time.Second):
				t.Fatal("the box stayed held back after it read its answers")
			}
			_ = h.shutdown()
		})
	}
}
