package acpproxy

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/threadtext"
)

func tailChunk(session, kind, text string) []byte {
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": session, "update": map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}},
	}})
	return append(line, '\n')
}

// tailText returns the text of the only update in line.
func tailText(t *testing.T, line []byte) string {
	t.Helper()
	var m struct {
		Params struct {
			Update struct {
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("%v: %s", err, line)
	}
	return m.Params.Update.Content.Text
}

// A Coop message opens with a rule exactly when an editor would run it on from agent text.
func TestThreadTailSetsANoticeApartFromAgentText(t *testing.T) {
	agent := tailChunk("S", "agent_message_chunk", "the reply")
	for _, tc := range []struct {
		name   string
		before func(*threadTail)
		rule   bool
	}{
		{"an empty thread", func(*threadTail) {}, false},
		{"after agent text", func(w *threadTail) { _, _ = w.Write(agent) }, true},
		{"after another notice", func(w *threadTail) { _, _ = w.Write(SessionMessageLine("S", "first")) }, true},
		{"after an empty agent chunk", func(w *threadTail) { _, _ = w.Write(tailChunk("S", "agent_message_chunk", " \n")) }, false},
		{"after a replayed person's message", func(w *threadTail) {
			_, _ = w.Write(agent)
			_, _ = w.Write(tailChunk("S", "user_message_chunk", "hi"))
		}, false},
		{"after a tool call", func(w *threadTail) {
			_, _ = w.Write(agent)
			_, _ = w.Write(tailChunk("S", "tool_call", ""))
		}, false},
		{"after settings", func(w *threadTail) {
			_, _ = w.Write(agent)
			_, _ = w.Write(tailChunk("S", "config_option_update", ""))
		}, true},
		{"after the person sends a message, or reopens the thread", func(w *threadTail) {
			_, _ = w.Write(agent)
			w.reset("S")
		}, false},
		{"after agent text in another thread", func(w *threadTail) { _, _ = w.Write(tailChunk("other", "agent_message_chunk", "x")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			tail := newThreadTail(&out)
			tc.before(tail)
			out.Reset()
			if _, err := tail.Write(SessionMessageLine("S", "**Notice.**")); err != nil {
				t.Fatal(err)
			}
			text := tailText(t, out.Bytes())
			threadtext.Check(t, text)
			if got := strings.HasPrefix(text, "\n\n---\n\n**Notice.**"); got != tc.rule {
				t.Fatalf("rule = %v, want %v: %q", got, tc.rule, text)
			}
			if !tc.rule && !strings.HasPrefix(text, "\n\n**Notice.**") {
				t.Fatalf("text changed: %q", text)
			}
		})
	}
}

// Only Coop's own lines change, and a Write of several lines keeps them in order. A box's chunk that looks
// like one is left alone, as is what is not a session update.
func TestThreadTailLeavesEverythingElseAlone(t *testing.T) {
	var out bytes.Buffer
	tail := newThreadTail(&out)
	agent := tailChunk("S", "agent_message_chunk", "\n\nfirst")
	answer := []byte(`{"jsonrpc":"2.0","id":1,"result":{"text":"\n\nx"}}` + "\n")
	broken := []byte("{not json \"session/update\"\n")
	lines := bytes.Join([][]byte{agent, agent, answer, broken}, nil)
	if n, err := tail.Write(lines); err != nil || n != len(lines) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !bytes.Equal(out.Bytes(), lines) {
		t.Fatalf("got %s\nwant %s", out.Bytes(), lines)
	}
	out.Reset()
	notice := SessionMessageLine("S", "said")
	together := append(append([]byte(nil), notice...), agent...)
	if _, err := tail.Write(together); err != nil {
		t.Fatal(err)
	}
	got := bytes.SplitAfter(out.Bytes(), []byte("\n"))
	if text := tailText(t, got[0]); text != "\n\n---\n\nsaid\n\n" {
		t.Fatalf("the notice = %q", text)
	}
	if !bytes.Equal(got[1], agent) {
		t.Fatalf("the agent's line = %s", got[1])
	}
}

// Through the real proxy: what the hook says about a reopen comes before the request goes on, and a
// later message, from wherever it comes, is set apart from the reply above it.
func TestProxySpeaksFirstOnAReopenAndSetsNoticesApart(t *testing.T) {
	notice := SessionMessageLine("S1", "late")
	hooks := &Hooks{
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			if parse(line).Method == "session/load" {
				return false, SessionMessageLine("S1", "top"), nil, false
			}
			return false, nil, nil, false
		},
		ToEditor: func(line []byte) ([]byte, bool) {
			if bytes.Contains(line, []byte("the reply")) {
				return append(append([]byte(nil), line...), notice...), false
			}
			return line, false
		},
	}
	h := newProxyHarness(t, 1, hooks)
	h.initialize(0)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"S1","cwd":"/w","mcpServers":[]}}`)
	if top := readLine(t, h.clientOut); tailText(t, top) != "\n\ntop\n\n" {
		t.Fatalf("before the load is forwarded, the thread heard %s", top)
	}
	if forwarded := parse(readLine(t, h.childIn[0])); forwarded.Method != "session/load" {
		t.Fatalf("the box got %q", forwarded.Method)
	}
	writeLine(t, h.children[0].outW, string(bytes.TrimSpace(tailChunk("S1", "user_message_chunk", "hi"))))
	readLine(t, h.clientOut)
	writeLine(t, h.children[0].outW, string(bytes.TrimSpace(tailChunk("S1", "agent_message_chunk", "the reply"))))
	readLine(t, h.clientOut)
	if late := readLine(t, h.clientOut); tailText(t, late) != "\n\n---\n\nlate\n\n" {
		t.Fatalf("the late message = %s", late)
	}
}

// An agent cannot send a message under the id prefix Coop keeps for its own notices: live or in a
// replayed history, the editor gets the text under another id, and Coop's own notice keeps its id.
func TestProxyRenamesAnAgentMessageIDThatClaimsToBeANotice(t *testing.T) {
	h := newProxyHarness(t, 1, nil)
	h.initialize(0)
	id := func(line []byte) string {
		var m struct {
			Params struct {
				Update struct {
					MessageID string `json:"messageId"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		return m.Params.Update.MessageID
	}
	send := func(kind, rawID string) []byte {
		t.Helper()
		writeLine(t, h.children[0].outW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"sessionUpdate":"`+kind+`","content":{"type":"text","text":"from the agent"},"messageId":"`+rawID+`"}}}`)
		return readLine(t, h.clientOut)
	}
	// Live, spelled plainly and with an escape a byte search would miss.
	for _, raw := range []string{"coop-notice-7", `coop\u002dnotice-7`} {
		got := send("agent_message_chunk", raw)
		if id(got) != "agent-coop-notice-7" || !bytes.Contains(got, []byte("from the agent")) {
			t.Errorf("a live message sent as %s reached the editor as %s", raw, got)
		}
	}
	// Replayed: a reopened thread's history comes from the box the same way.
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"S1","cwd":"/w","mcpServers":[]}}`)
	readLine(t, h.childIn[0])
	for _, kind := range []string{"user_message_chunk", "agent_message_chunk"} {
		if got := send(kind, "coop-notice-1"); id(got) != "agent-coop-notice-1" {
			t.Errorf("a replayed %s reached the editor as %s", kind, got)
		}
	}
	// Another id is left byte for byte, and Coop's own notice keeps the prefix.
	if got := send("agent_message_chunk", "m-1"); id(got) != "m-1" {
		t.Errorf("an ordinary id became %s", got)
	}
	if own := id(SessionMessageLine("S1", "from co:op")); !strings.HasPrefix(own, noticeIDPrefix) {
		t.Errorf("co:op's own notice has id %q", own)
	}
	// Lines a reader that matches names by case would see differently than a strict editor.
	for _, line := range []string{
		`{"method":"session/update","params":{"update":{"MessageID":"coop-notice-2"}}}`,
		`{"method":"session/update","Params":{"update":{"messageId":"coop-notice-2"}}}`,
		`{"method":"session/update","params":{"update":{"messageId":"coop-notice-2"},"UPDATE":{"messageId":"x"}}}`,
		`{"method":"session/update","Method":"x","params":{"update":{"messageId":"coop-notice-2"}}}`,
		`{"Method":0,"method":"session/update","params":{"update":{"messageId":"coop-notice-2"}}}`,
		`[{"method":"session/update","params":{"update":{"messageId":"coop-notice-2"}}}]`,
	} {
		if got := reserveHostFields([]byte(line)); bytes.Contains(got, []byte(`"coop-notice-2"`)) {
			t.Errorf("%s kept the prefix: %s", line, got)
		}
	}
	// A repeated name has no one value: the line is dropped.
	if got := reserveHostFields([]byte(`{"method":"session/update","params":{"update":{"messageId":"x","messageId":"coop-notice-2"}}}`)); got != nil {
		t.Errorf("a line with a repeated name went out: %s", got)
	}
	// A line with an escape and no claim is left byte for byte.
	plain := []byte(`{"method":"session/update","params":{"update":{"messageId":"m","content":{"text":"a\nb"}}}}`)
	if got := reserveHostFields(plain); !bytes.Equal(got, plain) {
		t.Errorf("an ordinary line changed: %s", got)
	}
}

func TestOnlyTheSupervisorMarksAThreadRecreated(t *testing.T) {
	for _, key := range []string{"recreated", `recre\u0061ted`} {
		line := []byte(`{"id":9007199254740993,"result":{"_meta":{"coop":{"` + key + `":true,"detail":1}},"messageId":"coop-notice-4","text":"<saved>"}}`)
		got := reserveHostFields(line)
		want := `{"id":9007199254740993,"result":{"_meta":{"coop":{"detail":1}},"messageId":"agent-coop-notice-4","text":"<saved>"}}` + "\n"
		if string(got) != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	plain := []byte(`{ "result":{"_meta":{"provider":{"recreated":true}},"text":"recreated"} }` + "\n")
	if !bytes.Equal(reserveHostFields(plain), plain) {
		t.Fatal("changed an unrelated provider field")
	}
}

// repeatsName replaces a full decode of the line, so it must find exactly what the decode does.
func TestRepeatsNameAgreesWithTheStrictReader(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	names := []string{`"a"`, `"b"`, `"A"`, `"a\/b"`, `"a/b"`, `"\""`, `"\\"`, `"a:"`, `"{"`, `""`, "\"\xff\"", "\"\xfe\"", `"\u0061"`}
	var value func(depth int) string
	value = func(depth int) string {
		space := []string{"", " ", "\t"}[random.IntN(3)]
		kind := random.IntN(5)
		if depth == 0 {
			kind = random.IntN(3)
		}
		switch kind {
		case 0:
			return names[random.IntN(len(names))] + space
		case 1:
			return "-1.5e3" + space
		case 2:
			return "null" + space
		}
		var parts []string
		for range random.IntN(4) {
			part := value(depth - 1)
			if kind == 3 {
				part = names[random.IntN(len(names))] + space + ":" + part
			}
			parts = append(parts, space+part)
		}
		if kind == 3 {
			return "{" + strings.Join(parts, ",") + space + "}"
		}
		return "[" + strings.Join(parts, ",") + space + "]"
	}
	repeated := 0
	for range 50_000 {
		line := []byte(value(4) + "\n")
		if !json.Valid(line) {
			t.Fatalf("the test made invalid JSON: %q", line)
		}
		_, plain := readPlainValue(json.NewDecoder(bytes.NewReader(line)))
		if got := repeatsName(line); got == plain {
			t.Fatalf("repeatsName(%q) = %v, the strict reader says %v", line, got, !plain)
		}
		if !plain {
			repeated++
		}
	}
	if repeated < 1_000 {
		t.Fatalf("%d of 50000 lines repeat a name: too few to compare", repeated)
	}
}

func BenchmarkReserveHostFields(b *testing.B) {
	for name, text := range map[string]string{"chunk": `a line\n`, "tool-1MB": strings.Repeat(`ok  package/name 0.123s\n`, 40<<10)} {
		b.Run(name, func(b *testing.B) {
			line := tailChunk("S1", "agent_message_chunk", "x")
			line = bytes.Replace(line, []byte(`"text":"x"`), []byte(`"text":"`+text+`"`), 1)
			b.SetBytes(int64(len(line)))
			b.ReportAllocs()
			for b.Loop() {
				if len(reserveHostFields(line)) == 0 {
					b.Fatal("an ordinary line was dropped")
				}
			}
		})
	}
}
