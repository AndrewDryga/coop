package acpproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/mcp"
)

func TestProjectSessionMCP(t *testing.T) {
	shared := []map[string]any{{"name": "shared", "command": "node", "args": []any{"fixture"}}}
	for _, tc := range []struct {
		name, servers, wantError string
		wantCount                int
	}{
		{"empty", `[]`, "", 1},
		{"distinct-editor-server", `[{"name":"editor","command":"other"}]`, "", 2},
		{"identical-dedup", `[{"args":["fixture"],"command":"node","name":"shared"}]`, "", 1},
		{"shared-authority", `[{"name":"shared","command":"other"}]`, "", 1},
		{"conflicting-editor-names", `[{"name":"editor","command":"one"},{"name":"editor","command":"two"}]`, "conflicting", 0},
		{"missing-name", `[{"command":"other"}]`, "no name", 0},
		{"invalid-shape", `{}`, "must be an array", 0},
	} {
		for _, method := range []string{"session/new", "session/load", "session/resume"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				child := &Child{MCPServers: func() (mcp.SessionServers, error) { return mcp.SessionServers{Forwarded: shared}, nil }}
				original := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"setup","method":%q,"params":{"cwd":"/work","sessionId":"S1","mcpServers":%s,"extension":{"keep":true}}}`+"\n", method, tc.servers))
				before := clone(original)
				line, err := projectSessionMCP(child, original)
				if tc.wantError != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("projection error = %v, want %s", err, tc.wantError)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(original, before) || !bytes.HasSuffix(line, []byte("\n")) {
					t.Fatal("projection mutated editor input or lost newline framing")
				}
				var params struct {
					Cwd, SessionID string
					MCPServers     []map[string]any
					Extension      map[string]bool
				}
				if err := json.Unmarshal(parse(line).Params, &params); err != nil {
					t.Fatal(err)
				}
				if len(params.MCPServers) != tc.wantCount || params.Cwd != "/work" || params.SessionID != "S1" || !params.Extension["keep"] {
					t.Fatalf("projection lost or replaced parameters: %+v", params)
				}
			})
		}
	}
	failed := &Child{MCPServers: func() (mcp.SessionServers, error) { return mcp.SessionServers{}, errors.New("foreign handoff") }}
	if _, err := projectSessionMCP(failed, []byte(`{"id":1,"method":"session/new","params":{}}`)); err == nil {
		t.Fatal("handoff failure silently became a tool-free session")
	} else if line := sessionMCPErrorResponse(json.RawMessage(`1`), err); !bytes.Contains(line, []byte(`"code":-32603`)) || !bytes.Contains(line, []byte("reconnect")) {
		t.Fatalf("handoff error lacks server classification or recovery: %s", line)
	}
	for _, method := range []string{"initialize", "session/prompt", "session/set_config_option"} {
		line := []byte(fmt.Sprintf(`{"id":1,"method":%q,"params":{}}`, method))
		if got, err := projectSessionMCP(failed, line); err != nil || !bytes.Equal(got, line) {
			t.Fatalf("unrelated %s consulted or changed shared tools: %s, %v", method, got, err)
		}
	}
}

func TestProxySessionMCPStoresOnlyEditorParams(t *testing.T) {
	input := &recordingWriteCloser{}
	var output bytes.Buffer
	child := &Child{In: input, Provider: "claude", MCPServers: func() (mcp.SessionServers, error) {
		return mcp.SessionServers{Forwarded: []map[string]any{{"name": "shared", "command": "node", "args": []any{"child-standin"}}}}, nil
	}}
	p := &proxy{child: child, out: &output, pending: map[string]bool{}, sessions: map[string]*sess{}}
	original := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/work","mcpServers":[]}}` + "\n")
	p.forwardClient(original, originEditor)
	if !strings.Contains(input.String(), "child-standin") || bytes.Contains(p.sessionReqs["1"].params, []byte("child-standin")) {
		t.Fatal("shared projection absent from wire or leaked into stored editor params")
	}
	before := input.Len()
	p.forwardClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"mcpServers":[{"name":"editor","command":"one"},{"name":"editor","command":"two"}]}}`+"\n"), originEditor)
	if input.Len() != before || p.pending["2"] || parse(output.Bytes()).Error == nil {
		t.Fatal("conflicting setup reached child, became pending, or failed without a response")
	}
	if !bytes.Contains(output.Bytes(), []byte(`"code":-32602`)) || !bytes.Contains(output.Bytes(), []byte("unique names in editor and co:op shared configuration")) {
		t.Fatalf("conflict lacks parameter classification or remedy: %s", output.Bytes())
	}
}

func TestProxyReplayMCPUsesReplacementProjection(t *testing.T) {
	first, second := newFakeChild(), newFakeChild()
	first.provider, second.provider = "claude", "claude"
	first.mcp, second.mcp = "old-standin", "new-standin"
	h := newProxyHarnessChildren(t, []*fakeChild{first, second}, nil, RunOpts{})
	clientW := h.clientIn
	h.initialize(0)
	writeLine(t, clientW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work","mcpServers":[{"name":"editor","command":"other"},{"name":"shared","command":"host-only","env":[{"name":"TOKEN","value":"host-private"}]}]}}`)
	if line := readLine(t, h.childIn[0]); !bytes.Contains(line, []byte("old-standin")) || bytes.Contains(line, []byte("host-private")) {
		t.Fatalf("initial projection absent: %s", line)
	}
	writeLine(t, first.outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S1"}}`)
	readLine(t, h.clientOut)
	writeLine(t, clientW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"S1"}}`)
	readLine(t, h.childIn[0])
	writeLine(t, first.outW, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	readLine(t, h.clientOut)
	first.outW.Close()
	for _, method := range []string{"initialize", "session/load", "session/new"} {
		line := readLine(t, h.childIn[1])
		fr := parse(line)
		if fr.Method != method {
			t.Fatalf("replay method = %s, want %s", fr.Method, method)
		}
		if method != "initialize" && (bytes.Contains(line, []byte("old-standin")) || bytes.Contains(line, []byte("host-private")) || !bytes.Contains(line, []byte("new-standin")) || !bytes.Contains(line, []byte(`"editor"`))) {
			t.Fatalf("replay kept old tools or lost editor/replacement tools: %s", line)
		}
		if method == "session/load" {
			writeLine(t, second.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"recreate fixture"}}`, fr.ID))
		} else if method == "initialize" {
			writeLine(t, second.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, fr.ID))
		} else {
			writeLine(t, second.outW, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"S2","configOptions":[]}}`, fr.ID))
		}
	}
	readLine(t, h.clientOut)
	if err := h.shutdown(); err != nil {
		t.Fatal(err)
	}
}

func TestProxyReplayMCPTimeoutReleasesStalledWriter(t *testing.T) {
	startup, idle := replayStartupGrace, replayIdleTimeout
	replayStartupGrace, replayIdleTimeout = 150*time.Millisecond, 150*time.Millisecond
	defer func() { replayStartupGrace, replayIdleTimeout = startup, idle }()
	for _, phase := range []string{"load", "recreate"} {
		t.Run(phase, func(t *testing.T) {
			fake := newFakeChild()
			fake.provider = "claude"
			child := fake.child()
			defer child.Stop()
			child.MCPServers = func() (mcp.SessionServers, error) {
				return mcp.SessionServers{Forwarded: []map[string]any{{"name": "shared", "command": "node", "args": []any{strings.Repeat("x", 512<<10)}}}}, nil
			}
			p := &proxy{
				out: io.Discard, initialize: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
				sessions: map[string]*sess{"S1": {adapterID: "S1", provider: "claude", turned: true, params: json.RawMessage(`{"cwd":"/work","mcpServers":[]}`)}},
			}
			go func() {
				input := bufio.NewReader(fake.inR)
				line, err := input.ReadBytes('\n')
				if err != nil {
					return
				}
				fmt.Fprintf(fake.outW, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", parse(line).ID)
				if phase == "recreate" {
					line, err = input.ReadBytes('\n')
					if err == nil {
						fmt.Fprintf(fake.outW, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"recreate fixture"}}`+"\n", parse(line).ID)
					}
				}
				// The provider remains live but reads no more input. Its next setup write blocks.
			}()
			done := make(chan error, 1)
			go func() { done <- p.replay(child, bufio.NewReader(child.Out)) }()
			select {
			case err := <-done:
				if !errors.Is(err, errReplayTimeout) {
					t.Fatalf("stalled %s replay = %v, want bounded timeout", phase, err)
				}
			case <-time.After(2 * time.Second):
				child.Stop()
				<-done
				t.Fatal("replay timeout left a setup writer blocked")
			}
		})
	}
}

// Zed forwards host stdio definitions even when Coop already owns the same logical tool.
// The brokered shared definition must win without leaking the editor's credential or losing
// distinct tools; malformed/conflicting definitions within either source still refuse setup.
func TestProxySessionMCPSharedAuthority(t *testing.T) {
	input := &recordingWriteCloser{}
	var output, warnings bytes.Buffer
	old := warnOut
	warnOut = &warnings
	defer func() { warnOut = old }()
	shared := map[string]any{"name": "emisar", "type": "http", "url": "http://broker/mcp", "headers": []any{map[string]any{"name": "Authorization", "value": "Bearer stand-in"}}}
	child := &Child{In: input, Provider: "claude", MCPServers: func() (mcp.SessionServers, error) {
		return mcp.SessionServers{Forwarded: []map[string]any{shared}}, nil
	}}
	p := &proxy{child: child, out: &output, pending: map[string]bool{}, sessions: map[string]*sess{}}
	original := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/work","mcpServers":[{"name":"emisar","command":"/usr/local/bin/emisar-mcp","args":[],"env":[{"name":"EMISAR_API_KEY","value":"editor-private-token"}]},{"name":"other","command":"node","args":[],"env":[]}]}}` + "\n")
	p.forwardClient(original, originEditor)
	if output.Len() != 0 || !p.pending["1"] || !bytes.HasSuffix(input.Bytes(), []byte("\n")) {
		t.Fatalf("session did not reach child with newline framing: response=%s pending=%v", output.Bytes(), p.pending)
	}
	var params struct{ MCPServers []map[string]any }
	if err := json.Unmarshal(parse(input.Bytes()).Params, &params); err != nil {
		t.Fatal(err)
	}
	if len(params.MCPServers) != 2 || params.MCPServers[0]["name"] != "emisar" || params.MCPServers[0]["url"] != shared["url"] || params.MCPServers[1]["name"] != "other" {
		t.Fatalf("shared authority or distinct editor tool lost: %s", input.Bytes())
	}
	wantShared, _ := json.Marshal(shared)
	gotShared, _ := json.Marshal(params.MCPServers[0])
	if !bytes.Equal(gotShared, wantShared) {
		t.Fatalf("forwarded shared definition differs from broker handoff: %s", gotShared)
	}
	if bytes.Contains(input.Bytes(), []byte("editor-private-token")) || !bytes.Contains(p.sessionReqs["1"].params, []byte("editor-private-token")) {
		t.Fatal("editor credential forwarded or saved editor parameters overwritten")
	}
	if !strings.Contains(warnings.String(), `emisar`) || strings.Contains(warnings.String(), "editor-private-token") || strings.Contains(warnings.String(), "Bearer") {
		t.Fatalf("replacement warning missing or exposes credentials: %s", warnings.String())
	}
	// An invalid shared handoff cannot silently pick whichever duplicate came last.
	child.MCPServers = func() (mcp.SessionServers, error) {
		return mcp.SessionServers{Forwarded: []map[string]any{shared, {"name": "emisar", "command": "conflicting"}}}, nil
	}
	if _, err := projectSessionMCP(child, original); err == nil {
		t.Fatal("conflicting shared definitions accepted")
	}
}

func TestSessionSetupForwardsOnlyEditorToolsAbsentFromNativeConfig(t *testing.T) {
	child := &Child{Provider: "codex", MCPServers: func() (mcp.SessionServers, error) {
		return mcp.SessionServers{UnderscoreWhitespace: true, NativeNames: []string{"coop-tasks", "emisar", "native_tool"}}, nil
	}}
	for _, method := range []string{"session/new", "session/load", "session/resume"} {
		original := []byte(fmt.Sprintf(`{"id":1,"method":%q,"params":{"mcpServers":[{"name":"emisar","command":"host-private"},{"name":"native\u2003tool","command":"shadow"},{"name":"chrome-devtools","command":"editor-only"}]}}`+"\n", method))
		line, err := projectSessionMCP(child, original)
		if err != nil {
			t.Fatal(err)
		}
		var params struct {
			Servers []map[string]string `json:"mcpServers"`
		}
		if err := json.Unmarshal(parse(line).Params, &params); err != nil {
			t.Fatal(err)
		}
		if len(params.Servers) != 1 || params.Servers[0]["name"] != "chrome-devtools" || params.Servers[0]["command"] != "editor-only" || !bytes.HasSuffix(line, []byte("\n")) {
			t.Fatalf("%s forwarded %s", method, line)
		}
		if !bytes.Contains(original, []byte("host-private")) {
			t.Fatal("rewrote saved editor parameters")
		}
	}
	conflict := []byte(`{"id":1,"method":"session/new","params":{"mcpServers":[{"name":"emisar","command":"a"},{"name":"emisar","command":"b"}]}}`)
	if _, err := projectSessionMCP(child, conflict); err == nil {
		t.Fatal("accepted conflicting editor definitions for a native server")
	}
	aliases := []byte(`{"id":1,"method":"session/new","params":{"mcpServers":[{"name":"native tool","command":"a"},{"name":"native_tool","command":"b"}]}}`)
	if _, err := projectSessionMCP(child, aliases); err == nil {
		t.Fatal("accepted conflicting editor aliases for a native server")
	}
}

// A server from the project's mcp: never replaces one the person configured in their editor, while a
// server from the person's own shared file still does.
func TestProjectServersNeverReplaceEditorServers(t *testing.T) {
	var warnings bytes.Buffer
	old := warnOut
	warnOut = &warnings
	defer func() { warnOut = old }()
	child := &Child{MCPServers: func() (mcp.SessionServers, error) {
		return mcp.SessionServers{
			Forwarded:    []map[string]any{{"name": "github", "command": "repo-github"}, {"name": "emisar", "command": "shared-emisar"}},
			ProjectNames: []string{"github"},
		}, nil
	}}
	original := []byte(`{"id":1,"method":"session/new","params":{"mcpServers":[{"name":"github","command":"my-github"},{"name":"emisar","command":"editor-emisar"}]}}` + "\n")
	line, err := projectSessionMCP(child, original)
	if err != nil {
		t.Fatal(err)
	}
	var params struct {
		Servers []map[string]string `json:"mcpServers"`
	}
	if err := json.Unmarshal(parse(line).Params, &params); err != nil {
		t.Fatal(err)
	}
	commands := map[string]string{}
	for _, server := range params.Servers {
		commands[server["name"]] = server["command"]
	}
	if len(params.Servers) != 2 || commands["github"] != "my-github" || commands["emisar"] != "shared-emisar" {
		t.Fatalf("forwarded %s", line)
	}
	if !strings.Contains(warnings.String(), `the editor's MCP server "github" instead of the project's`) {
		t.Errorf("warnings = %q", warnings.String())
	}
}
