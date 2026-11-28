package acpproxy

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func proxyNewThreadSwitchHooks(recreated *atomic.Bool) *Hooks {
	return &Hooks{
		FromEditor: func(line []byte) (bool, []byte, []byte, bool) {
			frame := parse(line)
			if frame.Method != "session/set_config_option" {
				return false, nil, nil, false
			}
			switch {
			case strings.Contains(string(frame.Params), "__switch__"):
				return true, successResponse(string(frame.ID)), nil, true
			case strings.Contains(string(frame.Params), "__sentinel__"):
				return true, successResponse(string(frame.ID)), nil, false
			default:
				return false, nil, nil, false
			}
		},
		SessionRecreated: func(string) {
			if recreated != nil {
				recreated.Store(true)
			}
		},
	}
}

func waitForSwitchReplay(t *testing.T, r *Restarter) {
	t.Helper()
	wait.For(t, "replacement replay to start", func() bool {
		p := r.bound()
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.restarting && p.candidate != nil
	})
}

func waitForRestartHeldPrompt(t *testing.T, r *Restarter, sid string) {
	t.Helper()
	wait.For(t, "the existing prompt to wait for replay", func() bool {
		p := r.bound()
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		_, ok := p.restartHeld[restartHeldKey{id: sid}]
		return ok
	})
}

func assertSetupUsesSharedTools(t *testing.T, frame header, want, stale string) {
	t.Helper()
	var params struct {
		Cwd        string `json:"cwd"`
		MCPServers []struct {
			Name string   `json:"name"`
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("decode %s params %s: %v", frame.Method, frame.Params, err)
	}
	if params.Cwd != "/w" || sessionID(frame.Params) != "" {
		t.Fatalf("%s params = %s, want cwd /w and no sessionId", frame.Method, frame.Params)
	}
	for _, server := range params.MCPServers {
		if server.Name != "shared" {
			continue
		}
		if len(server.Args) == 1 && server.Args[0] == want {
			if strings.Contains(string(frame.Params), stale) {
				t.Fatalf("%s retained stale MCP tools in %s", frame.Method, frame.Params)
			}
			return
		}
	}
	t.Fatalf("%s params = %s, want shared MCP marker %q", frame.Method, frame.Params, want)
}

func assertSuccessfulResponse(t *testing.T, line []byte, wantID string) header {
	t.Helper()
	response := parse(line)
	if got := idStr(t, line); got != wantID {
		t.Fatalf("response id = %s, want %s: %s", got, wantID, line)
	}
	if len(response.Error) != 0 || len(response.Result) == 0 {
		t.Fatalf("response = %s, want success", line)
	}
	return response
}

func drainEditorOutput(h *proxyHarness) (<-chan []byte, <-chan struct{}) {
	lines := make(chan []byte, 16)
	done := make(chan struct{})
	h.readers.Add(1)
	go func() {
		defer h.readers.Done()
		defer close(done)
		defer close(lines)
		for {
			line, err := h.clientOut.ReadBytes('\n')
			if err != nil {
				return
			}
			lines <- line
		}
	}()
	return lines, done
}

func readDrainedEditorOutput(t *testing.T, lines <-chan []byte, done <-chan struct{}) []byte {
	t.Helper()
	wait.For(t, "editor output to be drained", func() bool {
		if len(lines) > 0 {
			return true
		}
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if len(lines) > 0 {
		return <-lines
	}
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("editor output closed before the expected response")
		}
		return line
	case <-done:
		t.Fatal("editor output closed before the expected response")
		return nil
	}
}

func sendSwitchSentinel(t *testing.T, h *proxyHarness, rawID string, lines <-chan []byte, done <-chan struct{}) {
	t.Helper()
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":`+rawID+`,"method":"session/set_config_option","params":{"configId":"__sentinel__"}}`)
	assertSuccessfulResponse(t, readDrainedEditorOutput(t, lines, done), rawID)
}

func TestProxyNewThreadDuringSwitchReplay(t *testing.T) {
	var recreated atomic.Bool
	r := &Restarter{}
	first, replacement := newFakeChild(), newFakeChild()
	first.provider, first.mcp = "claude", "first-tools"
	replacement.provider, replacement.mcp = "codex", "replacement-tools"
	h := newProxyHarnessChildren(t, []*fakeChild{first, replacement}, proxyNewThreadSwitchHooks(&recreated), RunOpts{Restarter: r})
	h.initialize(0)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[{"name":"shared","command":"node","args":["stale-editor-tools"]}]}}`)
	if frame := parse(readLine(t, h.childIn[0])); frame.Method != "session/new" {
		t.Fatalf("first child got %q, want session/new", frame.Method)
	} else {
		assertSetupUsesSharedTools(t, frame, "first-tools", "stale-editor-tools")
	}
	writeLine(t, first.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	assertSuccessfulResponse(t, readLine(t, h.clientOut), "2")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	if frame := parse(readLine(t, h.childIn[0])); frame.Method != "session/prompt" || sessionID(frame.Params) != "S1" {
		t.Fatalf("first child got method=%q session=%q, want session/prompt on S1", frame.Method, sessionID(frame.Params))
	}
	writeLine(t, first.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	assertSuccessfulResponse(t, readLine(t, h.clientOut), "3")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"__switch__"}}`)
	assertSuccessfulResponse(t, readLine(t, h.clientOut), "4")
	waitForSwitchReplay(t, r)
	initialize := parse(readLine(t, h.childIn[1]))
	if initialize.Method != "initialize" {
		t.Fatalf("replacement's first replay frame = %q, want initialize", initialize.Method)
	}

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{"sessionId":"S1","prompt":[]}}`)
	waitForRestartHeldPrompt(t, r, "S1")
	editorLines, editorDone := drainEditorOutput(h)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":6,"method":"session/new","params":{"cwd":"/w","mcpServers":[{"name":"shared","command":"node","args":["stale-editor-tools"]}]}}`)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":"thread-two","method":"session/new","params":{"cwd":"/w","mcpServers":[{"name":"shared","command":"node","args":["stale-editor-tools"]}]}}`)
	// The handled sentinel proves both preceding setup requests reached admission. They must still
	// be unanswered while replay is waiting for initialize.
	sendSwitchSentinel(t, h, `"admission"`, editorLines, editorDone)

	writeLine(t, replacement.outW, `{"jsonrpc":"2.0","id":`+string(initialize.ID)+`,"result":{"protocolVersion":1}}`)
	recreatedSession := parse(readLine(t, h.childIn[1]))
	if recreatedSession.Method != "session/new" || string(trimQuotes(recreatedSession.ID)) != replayPrefix+"new-S1" {
		t.Fatalf("replacement's existing-session replay = method %q id %s, want session/new for S1", recreatedSession.Method, recreatedSession.ID)
	}
	assertSetupUsesSharedTools(t, recreatedSession, "replacement-tools", "stale-editor-tools")
	writeLine(t, replacement.outW, `{"jsonrpc":"2.0","id":`+string(recreatedSession.ID)+`,"result":{"sessionId":"S2"}}`)

	update := parse(readDrainedEditorOutput(t, editorLines, editorDone))
	if update.Method != "session/update" || sessionID(update.Params) != "S1" || !strings.Contains(string(update.Params), "config_option_update") {
		t.Fatalf("replay publication = %s, want config update for editor session S1", update)
	}
	if !recreated.Load() {
		t.Fatal("the existing session was not published through SessionRecreated before the config update")
	}
	seenRequests := map[string]bool{}
	seenSessions := map[string]bool{}
	newSessionID := 0
	seenHeldPrompt := false
	// Replay forwards the whole held batch before it starts reading the replacement's answers.
	frames := make([]header, 3)
	for i := range frames {
		frames[i] = parse(readLine(t, h.childIn[1]))
	}
	for _, frame := range frames {
		switch frame.Method {
		case "session/new":
			id := string(frame.ID)
			if id != "6" && id != `"thread-two"` {
				t.Fatalf("replacement got unexpected session/new id %s", id)
			}
			if seenRequests[id] {
				t.Fatalf("replacement got duplicate session/new id %s", id)
			}
			seenRequests[id] = true
			assertSetupUsesSharedTools(t, frame, "replacement-tools", "stale-editor-tools")
			sid := []string{"S3", "S4"}[newSessionID]
			newSessionID++
			writeLine(t, replacement.outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"sessionId":"`+sid+`"}}`)
			answer := assertSuccessfulResponse(t, readDrainedEditorOutput(t, editorLines, editorDone), id)
			if got := sessionID(answer.Result); got != sid || seenSessions[got] {
				t.Fatalf("session/new %s returned session %q, want unique %s", id, got, sid)
			}
			seenSessions[sid] = true
		case "session/prompt":
			if string(frame.ID) != "5" || sessionID(frame.Params) != "S2" {
				t.Fatalf("held prompt reached replacement as id=%s session=%s, want id 5 on S2", frame.ID, sessionID(frame.Params))
			}
			seenHeldPrompt = true
			writeLine(t, replacement.outW, `{"jsonrpc":"2.0","id":`+string(frame.ID)+`,"result":{"stopReason":"end_turn"}}`)
			assertSuccessfulResponse(t, readDrainedEditorOutput(t, editorLines, editorDone), "5")
		default:
			t.Fatalf("replacement got %q while publishing held requests", frame.Method)
		}
	}
	if len(seenRequests) != 2 || !seenRequests["6"] || !seenRequests[`"thread-two"`] ||
		len(seenSessions) != 2 || !seenSessions["S3"] || !seenSessions["S4"] || !seenHeldPrompt {
		t.Fatalf("queued requests published incompletely: ids=%v sessions=%v heldPrompt=%v", seenRequests, seenSessions, seenHeldPrompt)
	}

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":"prompt-on-S3","method":"session/prompt","params":{"sessionId":"S3","prompt":[]}}`)
	prompt := parse(readLine(t, h.childIn[1]))
	if prompt.Method != "session/prompt" || string(prompt.ID) != `"prompt-on-S3"` || sessionID(prompt.Params) != "S3" {
		t.Fatalf("prompt after new session = %s, want prompt-on-S3 on S3", prompt)
	}
	writeLine(t, replacement.outW, `{"jsonrpc":"2.0","id":`+string(prompt.ID)+`,"result":{"stopReason":"end_turn"}}`)
	assertSuccessfulResponse(t, readDrainedEditorOutput(t, editorLines, editorDone), `"prompt-on-S3"`)
	sendSwitchSentinel(t, h, `"complete"`, editorLines, editorDone)
	if err := h.shutdown(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func TestProxyNewThreadDuringSwitchReplayFailure(t *testing.T) {
	r := &Restarter{}
	children := make([]*fakeChild, 1+maxRapidFails)
	children[0] = newFakeChild()
	children[0].provider = "claude"
	for i := 1; i < len(children); i++ {
		children[i] = newFakeChild()
		children[i].provider = "codex"
	}
	h := newProxyHarnessChildren(t, children, proxyNewThreadSwitchHooks(nil), RunOpts{Restarter: r})
	h.initialize(0)

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"configId":"__switch__"}}`)
	assertSuccessfulResponse(t, readLine(t, h.clientOut), "2")
	waitForSwitchReplay(t, r)
	initialize := parse(readLine(t, h.childIn[1]))
	if initialize.Method != "initialize" {
		t.Fatalf("replacement's first replay frame = %q, want initialize", initialize.Method)
	}

	editorLines, editorDone := drainEditorOutput(h)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":"pending-thread","method":"session/new","params":{"cwd":"/w"}}`)
	sendSwitchSentinel(t, h, `3`, editorLines, editorDone)
	h.children[1].outW.Close()
	for i := 2; i < len(children); i++ {
		frame := parse(readLine(t, h.childIn[i]))
		if frame.Method != "initialize" {
			t.Fatalf("replacement %d's first replay frame = %q, want initialize", i, frame.Method)
		}
		h.children[i].outW.Close()
	}
	wait.For(t, "Run to give up after failed replacement replay", func() bool {
		select {
		case <-h.runDone:
			return true
		default:
			return false
		}
	})
	if err := <-h.done; err == nil || !strings.Contains(err.Error(), "giving up") {
		t.Fatalf("Run returned %v, want an error after repeated failed replacement replay", err)
	}
	answer := parse(readDrainedEditorOutput(t, editorLines, editorDone))
	if got := string(answer.ID); got != `"pending-thread"` || len(answer.Error) == 0 {
		t.Fatalf("queued session/new response = %s, want an error under original id %q", answer, "pending-thread")
	}
}

func TestProxyNewThreadDuringSwitchReload(t *testing.T) {
	r := &Restarter{}
	h := newProxyHarnessWith(t, 2, proxyNewThreadSwitchHooks(nil), RunOpts{Restarter: r}, "claude", "codex")
	h.initialize(0)
	h.newSession(0, "S1")

	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"S1","configId":"__switch__"}}`)
	assertSuccessfulResponse(t, readLine(t, h.clientOut), "3")
	waitForSwitchReplay(t, r)
	if frame := parse(readLine(t, h.childIn[1])); frame.Method != "initialize" {
		t.Fatalf("replacement's first replay frame = %q, want initialize", frame.Method)
	}
	editorLines, editorDone := drainEditorOutput(h)
	writeLine(t, h.clientIn, `{"jsonrpc":"2.0","id":4,"method":"session/new","params":{"cwd":"/w"}}`)
	sendSwitchSentinel(t, h, `5`, editorLines, editorDone)

	reloadDone := make(chan struct{})
	go func() {
		r.bound().beginReload()
		close(reloadDone)
	}()
	answer := parse(readDrainedEditorOutput(t, editorLines, editorDone))
	if got := string(answer.ID); got != "4" || len(answer.Error) == 0 {
		t.Fatalf("held session/new response = %s, want explicit error under id 4", answer)
	}
	wait.For(t, "reload boundary to finish answering", func() bool {
		select {
		case <-reloadDone:
			return true
		default:
			return false
		}
	})
	wait.For(t, "Run to return its reload snapshot", func() bool {
		select {
		case <-h.runDone:
			return true
		default:
			return false
		}
	})
	err := <-h.done
	if _, ok := ReloadSnapshot(err); !ok {
		t.Fatalf("Run returned %v, want reload snapshot", err)
	}
}
