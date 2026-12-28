package acpproxy

import (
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
	go func() { q.waitForRoom(); close(room) }()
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
	q.waitForRoom() // a closed queue holds nobody
}
