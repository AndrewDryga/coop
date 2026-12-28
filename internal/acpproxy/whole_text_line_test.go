package acpproxy

import (
	"io"
	"testing"
)

// An editor reads lines of UTF-8 text. A byte that is not text, or a last line a box left unfinished,
// must cost at most that message, not the session or the message after it.
func TestBoxLinesReachTheEditorAsWholeText(t *testing.T) {
	const update = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`
	h := newProxyHarnessWith(t, 2, nil, RunOpts{NoEditorHostAccess: true})
	writeLine(t, h.children[0].outW, update+"caf\xe9\"}}}}")
	if got, want := string(readLine(t, h.clientOut)), update+"caf\uFFFD\"}}}}\n"; got != want {
		t.Errorf("the editor got %q, want %q", got, want)
	}
	go func() {
		_, _ = io.WriteString(h.children[0].outW, update+`bye"}}}}`)
		_ = h.children[0].outW.Close()
	}()
	if got, want := string(readLine(t, h.clientOut)), update+"bye\"}}}}\n"; got != want {
		t.Errorf("the editor got %q, want %q", got, want)
	}
	_ = h.shutdown()
}
