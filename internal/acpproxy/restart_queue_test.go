package acpproxy

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func restartQueueFrame(id, method, sid string) []byte {
	return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":%q,"params":{"cwd":"/w","sessionId":%q}}`+"\n", id, method, sid))
}

func TestRestartQueueSeparatesSetupFromSessions(t *testing.T) {
	var out bytes.Buffer
	p := &proxy{out: &out, restarting: true, restartHeld: map[restartHeldKey]clientLine{},
		sessions: map[string]*sess{"6": {adapterID: "native"}}}
	frames := [][]byte{
		restartQueueFrame("1", "session/prompt", "6"),
		restartQueueFrame("6", "session/new", ""),
		restartQueueFrame(`"6"`, "session/new", ""),
		restartQueueFrame("7", "initialize", ""),
		restartQueueFrame("8", "initialize", ""),
	}
	size := 0
	for _, frame := range frames {
		p.fromClient(frame)
		size += len(frame)
	}
	if out.Len() != 0 || len(p.restartHeld) != len(frames) || p.restartHeldLen != size {
		t.Fatalf("held=%d bytes=%d output=%s, want all five distinct requests", len(p.restartHeld), p.restartHeldLen, out.Bytes())
	}
	var told []string
	p.hooks = &Hooks{PromptHeld: func(sid string) []byte { told = append(told, sid); return nil }}
	r := &Restarter{}
	r.bind(p)
	r.TellHeld()
	if len(told) != 1 || told[0] != "6" {
		t.Fatalf("thread notices went to %q, want only session 6", told)
	}
	p.fromClient(restartQueueFrame("6", "session/new", "changed"))
	if response := parse(out.Bytes()); string(response.ID) != "6" || len(response.Error) == 0 {
		t.Fatalf("duplicate setup was not refused: %s", out.Bytes())
	}
	if len(p.restartHeld) != len(frames) || p.restartHeldLen != size {
		t.Fatal("duplicate setup replaced an accepted request")
	}
	// Cancelling the thread cannot remove a new-thread request with the same raw ID.
	out.Reset()
	p.fromClient([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"6"}}` + "\n"))
	if response := parse(out.Bytes()); string(response.ID) != "1" || !bytes.Contains(response.Result, []byte(`"cancelled"`)) {
		t.Fatalf("thread cancellation = %s", out.Bytes())
	}
	held := p.takeRestartHeldLocked()
	if len(held) != 4 || p.restartHeldLen != 0 || len(p.restartHeld) != 0 {
		t.Fatalf("drained %d requests; held=%d bytes=%d", len(held), len(p.restartHeld), p.restartHeldLen)
	}
	for i, original := range []int{3, 4, 2, 1} {
		if !bytes.Equal(held[i].line, frames[original]) {
			t.Fatalf("drain %d = %s, want %s with initialize first", i, held[i].line, frames[original])
		}
	}
}

func TestRestartQueueSharesCountAndByteCaps(t *testing.T) {
	for _, limit := range []string{"count", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			var out bytes.Buffer
			p := &proxy{out: &out, restarting: true, restartHeld: map[restartHeldKey]clientLine{}, sessions: map[string]*sess{}}
			if limit == "count" {
				for i := range maxRestartHeldPrompts {
					method := []string{"initialize", "session/new", "session/prompt"}[i%3]
					id := fmt.Sprint(i)
					p.sessions[id] = &sess{adapterID: id}
					p.fromClient(restartQueueFrame(id, method, id))
				}
			} else {
				init := restartQueueFrame("1", "initialize", "")
				p.fromClient(init)
				newThread := restartQueueFrame("2", "session/new", "")
				// Whitespace is part of the retained frame, so this reaches the exact aggregate limit.
				newThread = append(bytes.Repeat([]byte(" "), maxRestartHeldBytes-len(init)-len(newThread)), newThread...)
				p.fromClient(newThread)
			}
			count, size := len(p.restartHeld), p.restartHeldLen
			if out.Len() != 0 || limit == "count" && count != maxRestartHeldPrompts || limit == "bytes" && size != maxRestartHeldBytes {
				t.Fatalf("queue rejected its boundary: count=%d bytes=%d output=%s", count, size, out.Bytes())
			}
			p.sessions["overflow"] = &sess{adapterID: "overflow"}
			for _, method := range []string{"session/new", "initialize", "session/prompt"} {
				out.Reset()
				p.fromClient(restartQueueFrame("100", method, "overflow"))
				if response := parse(out.Bytes()); string(response.ID) != "100" || len(response.Error) == 0 {
					t.Fatalf("%s exceeded %s cap without an error: %s", method, limit, out.Bytes())
				}
				if len(p.restartHeld) != count || p.restartHeldLen != size {
					t.Fatalf("%s changed retained state past %s cap", method, limit)
				}
			}
		})
	}
}

func TestNewThreadWaitsForReplayTail(t *testing.T) {
	var out bytes.Buffer
	in := &recordingWriteCloser{}
	child := &Child{In: in, Provider: "codex"}
	called := 0
	p := &proxy{out: &out, child: child, restarting: true, restartHeld: map[restartHeldKey]clientLine{},
		pending: map[string]bool{}, sessions: map[string]*sess{},
		hooks: &Hooks{FromEditor: func([]byte) (bool, []byte, []byte, bool) { called++; return false, nil, nil, false }}}
	p.fromClient(restartQueueFrame("9", "session/new", ""))
	if called != 0 || in.Len() != 0 || out.Len() != 0 {
		t.Fatal("new thread was admitted before the published child's replay tail finished")
	}
	if err := p.releaseRestartHeld(child, p.restartEpoch); err != nil {
		t.Fatal(err)
	}
	if called != 1 || !strings.Contains(in.String(), `"method":"session/new"`) || !p.pending["9"] {
		t.Fatalf("new thread did not enter normal admission after replay: called=%d input=%s pending=%v", called, in.Bytes(), p.pending)
	}
}
