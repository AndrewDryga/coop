package acpproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// noticeIDPrefix marks a message Coop wrote itself. A distinct id per message keeps an editor from
// treating two of them as one.
const noticeIDPrefix = "coop-notice-"

var noticeIDs atomic.Uint64

// agentNoticeIDPrefix goes in front of a message id an agent sent that starts with noticeIDPrefix.
const agentNoticeIDPrefix = "agent-"

// reserveHostFields leaves notice IDs and the decision to resend saved history to the supervisor.
// An editor may draw a message with that prefix as Coop's own words, so only Coop may send one; an
// agent's message keeps its text and gets another id. The line is read as plain values, not into
// fields: a reader that matches names by case, or merges objects whose names differ only by case,
// would see another line than a strict editor does. So any "messageId", in any spelling and at any
// depth, is renamed, and a line with a repeated name is dropped, since parsers disagree on which
// value it has. Ordinary lines come back byte for byte.
func reserveHostFields(line []byte) []byte {
	// Only a \u escape can spell either word another way.
	named := bytes.Contains(line, []byte(noticeIDPrefix)) || bytes.Contains(line, []byte(`"recreated"`)) || bytes.Contains(line, []byte(`\u`))
	if !named && !bytes.Contains(line, []byte(`\`)) {
		return line
	}
	if !json.Valid(line) {
		return line // no editor reads a field from it either
	}
	if !named { // nearly every tool result: nothing to rename, so the values need not be built
		if repeatsName(line) {
			return nil
		}
		return line
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	value, plain := readPlainValue(decoder)
	if !plain {
		return nil
	}
	// Only this exact result field tells the desktop to resend history.
	// Preserve provider metadata and tools' own fields of the same name.
	message, _ := value.(map[string]any)
	result, _ := message["result"].(map[string]any)
	meta, _ := result["_meta"].(map[string]any)
	coop, _ := meta["coop"].(map[string]any)
	_, marked := coop["recreated"]
	delete(coop, "recreated")
	if !renameNoticeIDs(value) && !marked {
		return line
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return nil
	}
	return out.Bytes()
}

// repeatsName reports whether an object in line, which is valid JSON, has two members of one name.
func repeatsName(line []byte) bool {
	type member struct {
		object int
		name   string
	}
	var (
		seen    = map[member]bool{}
		open    []int // the objects around this byte, by number
		objects int
	)
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '{':
			objects++
			open = append(open, objects)
		case '}':
			open = open[:len(open)-1]
		case '"':
			start := i
			for i++; line[i] != '"'; i++ {
				if line[i] == '\\' {
					i++
				}
			}
			if rest := bytes.TrimLeft(line[i+1:], " \t\r\n"); len(rest) == 0 || rest[0] != ':' {
				continue // a value: only a name has a colon after it
			}
			var name string
			if json.Unmarshal(line[start:i+1], &name) != nil {
				return true
			}
			key := member{open[len(open)-1], name}
			if seen[key] {
				return true
			}
			seen[key] = true
		}
	}
	return false
}

// renameNoticeIDs renames the claimed message ids under value and reports whether it renamed any.
func renameNoticeIDs(value any) bool {
	renamed := false
	switch v := value.(type) {
	case map[string]any:
		for key, member := range v {
			if id, ok := member.(string); ok && strings.EqualFold(key, "messageId") && strings.HasPrefix(id, noticeIDPrefix) {
				v[key], renamed = agentNoticeIDPrefix+id, true
				continue
			}
			renamed = renameNoticeIDs(member) || renamed
		}
	case []any:
		for _, member := range v {
			renamed = renameNoticeIDs(member) || renamed
		}
	}
	return renamed
}

// threadTail is what the editor is written through, so a Coop message that continues a running agent
// message opens with a rule, whoever built it and however late. An editor appends one to the other, so
// without the rule it reads as more of the agent's reply. Only here is the order the editor sees known.
type threadTail struct {
	mu        sync.Mutex
	out       io.Writer
	agentText map[string]bool // editor sessionId -> the thread's last message is agent text
}

func newThreadTail(out io.Writer) *threadTail {
	return &threadTail{out: out, agentText: map[string]bool{}}
}

func (t *threadTail) Write(lines []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := lines
	if bytes.Contains(lines, []byte(`"session/update"`)) {
		out = rewriteLines(lines, t.rewrite)
	}
	if _, err := t.out.Write(out); err != nil {
		return 0, err
	}
	return len(lines), nil
}

// reset says the editor is about to start something new in a thread: the person's message, or a
// thread reopened empty, where a rule would have nothing to set apart.
func (t *threadTail) reset(session string) {
	t.mu.Lock()
	delete(t.agentText, session)
	t.mu.Unlock()
}

func (t *threadTail) rewrite(line []byte) []byte {
	var m struct {
		Method string `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind      string `json:"sessionUpdate"`
				MessageID string `json:"messageId"`
				Content   struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "session/update" {
		return line
	}
	session := m.Params.SessionID
	switch update := m.Params.Update; update.Kind {
	case "agent_message_chunk":
		if strings.HasPrefix(update.MessageID, noticeIDPrefix) {
			if t.agentText[session] {
				// SessionMessageLine wrote this line, and the first member named "text" is its text.
				line = bytes.Replace(line, []byte(`"text":"\n\n`), []byte(`"text":"\n\n---\n\n`), 1)
			}
			t.agentText[session] = true
		} else if strings.TrimSpace(update.Content.Text) != "" {
			t.agentText[session] = true
		}
	case "user_message_chunk", "agent_thought_chunk", "tool_call":
		delete(t.agentText, session) // an editor shows these as something else, which sets the next text apart
	}
	return line
}
