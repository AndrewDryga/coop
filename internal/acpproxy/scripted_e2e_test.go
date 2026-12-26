package acpproxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/nativeauth"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

type scriptedACP struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	client   *acpClient
	stderr   *lockedBuffer
	done     chan error
	readDone chan struct{}
	stdout   *os.File
	stopped  bool
}

func TestScriptedACPDriver(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")

	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"N1","configOptions":[]},"events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"N1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fixture ready"}}}}]},
      {"method":"session/set_config_option","result":{"configOptions":[]}},
      {"method":"session/prompt","error":{"code":-32603,"message":"fixture failure","data":{"type":"fixture_error"}}}
    ]]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := proc.client.req(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	mark := proc.client.mark()
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	if sid := responseSessionID(response); sid != "N1" {
		t.Fatalf("session/new id = %q, want N1: %#v", sid, response)
	}
	event, _, err := proc.client.event(ctx, mark, "session/update")
	if err != nil {
		t.Fatalf("await session/update: %v\nwire:\n%s", err, wireDump(proc.client.transcript()))
	}
	if !strings.Contains(string(event.Raw), "fixture ready") {
		t.Fatalf("session/update lost content: %s", event.Raw)
	}
	_, err = proc.client.req(ctx, "session/prompt", map[string]any{
		"sessionId": "N1",
		"prompt":    []any{map[string]any{"type": "text", "text": "hello"}},
	})
	var rpcError *rpcErr
	if !errors.As(err, &rpcError) || rpcError.code != -32603 || !strings.Contains(rpcError.raw, "fixture_error") {
		t.Fatalf("prompt error = %v, want structured fixture error\nwire:\n%s", err, wireDump(proc.client.transcript()))
	}

	transcript, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "claude-0", "wire.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"initialize", "session/new", "session/set_config_option", "session/prompt"} {
		if !strings.Contains(string(transcript), `"method":"`+method+`"`) {
			t.Fatalf("fixture transcript is missing %s:\n%s", method, transcript)
		}
	}
}

func TestScriptedACPPresetTarget(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")

	repo := filepath.Join(tmp, "repo")
	presetDir := filepath.Join(repo, ".agent", "presets", "target-test")
	if err := os.MkdirAll(presetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetDir, "preset.yaml"), []byte("lead:\n  agent: codex:gpt-5.6-sol/xhigh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "codex": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"C1","configOptions":[{"id":"model","type":"select","currentValue":"default","options":[]},{"id":"reasoning_effort","type":"select","currentValue":"low","options":[]}]}},
      {"method":"session/set_config_option","result":{"configOptions":[]}},
      {"method":"session/set_config_option","result":{"configOptions":[]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"C1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"target applied"}}}}],"result":{"stopReason":"end_turn"}}
    ]]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "target-test", "codex")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	if sid := responseSessionID(response); sid != "C1" {
		t.Fatalf("session/new id = %q, want C1", sid)
	}
	mark := proc.client.mark()
	if _, err := proc.client.req(ctx, "session/prompt", map[string]any{
		"sessionId": "C1",
		"prompt":    []any{map[string]any{"type": "text", "text": "identify target"}},
	}); err != nil {
		t.Fatalf("session/prompt: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	if event, _, err := proc.client.event(ctx, mark, "session/update"); err != nil || !strings.Contains(string(event.Raw), "target applied") {
		t.Fatalf("target confirmation event = %s, %v", event.Raw, err)
	}

	wire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "codex-0", "wire.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	model := `"configId":"model","sessionId":"C1","value":"gpt-5.6-sol"`
	effort := `"configId":"reasoning_effort","sessionId":"C1","value":"xhigh"`
	modelAt, effortAt, promptAt := strings.Index(string(wire), model), strings.Index(string(wire), effort), strings.LastIndex(string(wire), `"method":"session/prompt"`)
	if modelAt < 0 || effortAt <= modelAt || promptAt <= effortAt {
		t.Fatalf("preset target was not applied model then effort before prompt:\n%s", wire)
	}
}

func TestScriptedACPCarryAcrossProviderSwitches(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")

	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"S1","configOptions":[]}},
      {"method":"session/set_config_option","result":{"configOptions":[]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"claude answer"}}}}],"result":{"stopReason":"end_turn"}}
    ]],
    "codex": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"C2","configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"ready","options":[]}]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"C2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"codex answer"}}}}],"result":{"stopReason":"end_turn"}}
    ]],
    "grok": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"G3","configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"ready","options":[]}]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"G3","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"grok answer"}}}}],"result":{"stopReason":"end_turn"}}
    ]]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude", "codex", "grok")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	sid := responseSessionID(response)
	if sid != "S1" {
		t.Fatalf("session/new id = %q, want S1", sid)
	}
	promptScripted(t, ctx, proc, sid, "first question", "claude answer")
	switchScriptedProvider(t, ctx, proc, sid, "codex")
	promptScripted(t, ctx, proc, sid, "second question", "codex answer")
	switchScriptedProvider(t, ctx, proc, sid, "grok")
	promptScripted(t, ctx, proc, sid, "third question", "grok answer")

	assertCarryWire := func(provider string, wants []string) {
		t.Helper()
		wire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", provider+"-0", "wire.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(wire)
		if strings.Contains(text, `"method":"session/load"`) {
			t.Errorf("%s received a foreign session/load instead of a direct session/new:\n%s", provider, wire)
		}
		if got := strings.Count(text, "[coop] This thread continues"); got != 1 {
			t.Errorf("%s wire has %d carry wrappers, want one:\n%s", provider, got, wire)
		}
		for _, want := range wants {
			if got := strings.Count(text, want); got != 1 {
				t.Errorf("%s wire contains %q %d times, want once:\n%s", provider, want, got, wire)
			}
		}
	}
	assertCarryWire("codex", []string{"first question", "claude answer", "second question", "[provider] claude"})
	assertCarryWire("grok", []string{"first question", "claude answer", "second question", "codex answer", "third question", "[provider] claude", "[provider] codex"})

	for _, frame := range proc.client.transcript() {
		if frame.Msg["method"] == "session/update" && strings.Contains(string(frame.Raw), "[coop] This thread continues") {
			t.Errorf("synthetic carry leaked to the editor in session/update:\n%s", frame.Raw)
		}
	}
}

// An editor's Provider switch is served by the box the warm pool parked for that provider: the
// selector's target carries the resolved account, and the parked box runs on that same account at the
// default model, so the switch pays only the replay. The trace is the evidence, as for the lifecycle
// bench. The parked codex box is the fixture's first codex generation, or, when that one exits as it
// starts, the second, which the pool starts in its place.
func TestScriptedACPProviderSwitchIsServedWarm(t *testing.T) {
	t.Run("by the box parked first", func(t *testing.T) { scriptedWarmSwitch(t, false, false) })
	t.Run("by the box that replaced a parked box that exited", func(t *testing.T) { scriptedWarmSwitch(t, true, false) })
	t.Run("cold after file policy changed", func(t *testing.T) { scriptedWarmSwitch(t, false, true) })
}

func scriptedWarmSwitch(t *testing.T, firstExits, changePolicy bool) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	exits, parks := "", 1
	if firstExits {
		exits, parks = `[{"exit":true}], `, 2
	} else if changePolicy {
		// The stale generation must never receive the editor's first frame.
		exits = `[{"method":"initialize","result":{"protocolVersion":1}}], `
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"S1","configOptions":[]}},
      {"method":"session/set_config_option","result":{"configOptions":[]}}
    ], [
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}}
    ]],
    "codex": [` + exits + `[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[],"agentInfo":{"name":"codex-acp","version":"fixture"}}},
      {"method":"session/new","result":{"sessionId":"C2","configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"ready","options":[]}]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"C2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"codex answer"}}}}],"result":{"stopReason":"end_turn"}}
    ]]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	proc := startScriptedACPEnv(t, coopBin, fixtureBin, repo, tmp, planPath, "claude",
		map[string]string{"COOP_ACP_WARM": "1", "COOP_ACP_TRACE": "1"}, "claude", "codex")
	trace := filepath.Join(tmp, "xdg-state", "coop", fmt.Sprintf("acp-trace-%d.log", proc.cmd.Process.Pid))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	sid := responseSessionID(response)
	for strings.Count(readFileString(trace), "warm pool: codex@default parked") < parks {
		if ctx.Err() != nil {
			t.Fatalf("the pool parked codex fewer than %d times; trace:\n%s\nstderr:\n%s", parks, readFileString(trace), proc.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if replaced := strings.Contains(readFileString(trace), "warm pool: codex@default exited while parked; starting another"); replaced != firstExits {
		t.Fatalf("the trace names a replaced parked box: %v, want %v; trace:\n%s", replaced, firstExits, readFileString(trace))
	}
	parked := filepath.Join(tmp, "fixture-state", "codex-0", "wire.jsonl")
	if changePolicy {
		// The supervisor may park a child before it has planned its mounts.
		wait.For(t, "parked provider process running", func() bool {
			_, err := os.Stat(parked)
			return err == nil
		})
		if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("private-data\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	switchScriptedProvider(t, ctx, proc, sid, "codex")
	promptScripted(t, ctx, proc, sid, "a question", "codex answer")
	text := readFileString(trace)
	warm := strings.Contains(text, "spawn: warm box for codex@default")
	cold := strings.Contains(text, "spawn: cold box for codex@")
	if warm == changePolicy || cold != changePolicy {
		t.Fatalf("wrong provider reuse after policy change=%t; trace:\n%s", changePolicy, text)
	}
	if changePolicy {
		if data, err := os.ReadFile(parked); err != nil || len(data) != 0 {
			t.Fatalf("stale provider received %d bytes: %v", len(data), err)
		}
	}
	if !strings.Contains(text, "replay: codex@default is live on codex-acp fixture") {
		t.Fatalf("the trace does not name the adapter the switch now runs on:\n%s", text)
	}
	// Coop sets Claude's mode right after session/new, so the lead's script answers it. When it did not,
	// the lead died on every run and the test passed only while the switch beat the crash-loop limit.
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "exited after") && strings.Contains(line, ": unexpected") {
			t.Fatalf("a box died during the switch: %s\nstderr:\n%s", line, proc.stderr.String())
		}
	}
}

func readFileString(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func TestScriptedACPSessionIdentityLifecycle(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
        {"method":"session/new","result":{"sessionId":"A1","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/new","result":{"sessionId":"A2","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/new","result":{"sessionId":"A3","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","result":{"stopReason":"end_turn"}},
        {"method":"session/close","result":{}},
        {"method":"session/delete","result":{}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
        {"method":"session/load","result":{"configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"reloaded","options":[]}]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}}
      ]
    ],
    "codex": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
      {"method":"session/new","result":{"sessionId":"C3","configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"recreated","options":[]}]}}
    ]]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude", "codex")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	newSession := func(cwd string) string {
		t.Helper()
		response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
		if err != nil {
			t.Fatalf("session/new %s: %v\nstderr:\n%s", cwd, err, proc.stderr.String())
		}
		return responseSessionID(response)
	}
	closedID := newSession(filepath.Join(repo, "closed"))
	deletedID := newSession(filepath.Join(repo, "deleted"))
	liveID := newSession(filepath.Join(repo, "live"))
	if closedID != "A1" || deletedID != "A2" || liveID != "A3" {
		t.Fatalf("fixture session ids = %q/%q/%q, want A1/A2/A3", closedID, deletedID, liveID)
	}
	if _, err := proc.client.req(ctx, "session/prompt", map[string]any{"sessionId": liveID, "prompt": []any{}}); err != nil {
		t.Fatalf("establish live transcript: %v", err)
	}
	if _, err := proc.client.req(ctx, "session/close", map[string]any{"sessionId": closedID}); err != nil {
		t.Fatalf("session/close: %v", err)
	}
	if _, err := proc.client.req(ctx, "session/delete", map[string]any{"sessionId": deletedID}); err != nil {
		t.Fatalf("session/delete: %v", err)
	}

	mark := proc.client.mark()
	if err := proc.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP scripted supervisor: %v", err)
	}
	for {
		event, next, err := proc.client.event(ctx, mark, "session/update")
		if err != nil {
			t.Fatalf("await same-provider reload: %v\nstderr:\n%s\nwire:\n%s", err, proc.stderr.String(), wireDump(proc.client.transcript()))
		}
		mark = next
		if strings.Contains(string(event.Raw), `"currentValue":"reloaded"`) {
			break
		}
	}
	reloadWire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "claude-1", "wire.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reloadText := string(reloadWire)
	if strings.Count(reloadText, `"method":"session/load"`) != 1 || !strings.Contains(reloadText, `"sessionId":"A3"`) ||
		strings.Contains(reloadText, `"sessionId":"A1"`) || strings.Contains(reloadText, `"sessionId":"A2"`) {
		t.Fatalf("same-provider reload did not preserve only live native A3:\n%s", reloadWire)
	}

	switchScriptedProvider(t, ctx, proc, liveID, "codex")
	codexWire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "codex-0", "wire.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	codexText := string(codexWire)
	if strings.Contains(codexText, `"method":"session/load"`) || strings.Count(codexText, `"method":"session/new"`) != 1 ||
		strings.Contains(codexText, `"sessionId":"A3"`) {
		t.Fatalf("cross-provider replay probed Claude identity instead of creating once:\n%s", codexWire)
	}
}

func TestScriptedACPAuthenticationRecoveryRotatesAccount(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	signInScriptedProfile(t, tmp, "claude", "work")
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}}},"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/new","result":{"sessionId":"S1","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Authentication required"}}}}],"error":{"code":-32000,"message":"auth_required","data":{"reason":"auth_required"}}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}}},"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/new","result":{"sessionId":"S2","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"recovered on work"}}}}],"result":{"stopReason":"end_turn"}}
      ]
    ]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	initialize, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	assertEditorAuthenticationHidden(t, initialize)
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	sid := responseSessionID(response)
	mark := proc.client.mark()
	if _, err := proc.client.req(ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": "recover automatically"}},
	}); err != nil {
		t.Fatalf("automatic auth retry: %v\nstderr:\n%s\nwire:\n%s", err, proc.stderr.String(), wireDump(proc.client.transcript()))
	}
	awaitScriptedEventContains(t, ctx, proc, mark, "recovered on work")

	state := filepath.Join(tmp, "fixture-state")
	assertFixtureHandshake(t, filepath.Join(state, "claude-0", "wire.jsonl"))
	assertFixtureHandshake(t, filepath.Join(state, "claude-1", "wire.jsonl"))
	target, err := os.ReadFile(filepath.Join(state, "claude-1", "target.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(target), "@work") {
		t.Fatalf("replacement child target = %q, want the work account", target)
	}
}

func TestScriptedACPAuthenticationRecoveryDuringRestart(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	signInScriptedProfile(t, tmp, "claude", "work")
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/new","result":{"sessionId":"S1","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ready before restart"}}}}],"result":{"stopReason":"end_turn"}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/load","error":{"code":-32000,"message":"auth_required","data":{"reason":"auth_required"}}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/load","result":{"configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"recovered","options":[]}]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}}
      ]
    ]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	initialize, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	assertEditorAuthenticationHidden(t, initialize)
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	sid := responseSessionID(response)
	promptScripted(t, ctx, proc, sid, "establish transcript", "ready before restart")

	mark := proc.client.mark()
	if err := proc.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP scripted supervisor: %v", err)
	}
	awaitScriptedEventContains(t, ctx, proc, mark, `"currentValue":"recovered"`)

	state := filepath.Join(tmp, "fixture-state")
	for _, generation := range []string{"claude-0", "claude-1", "claude-2"} {
		assertFixtureHandshake(t, filepath.Join(state, generation, "wire.jsonl"))
	}
	target, err := os.ReadFile(filepath.Join(state, "claude-2", "target.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(target), "@work") {
		t.Fatalf("replay recovery child target = %q, want work account", target)
	}
	for _, frame := range proc.client.transcript()[mark:] {
		if strings.Contains(string(frame.Raw), "auth_required") {
			t.Fatalf("replay authentication error leaked to editor: %s", frame.Raw)
		}
	}
}

func TestScriptedACPGrokToClaudeAndRestart(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "grok": [[
      {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}}},"authMethods":[{"id":"grok-login","name":"Grok Login"}]}},
      {"method":"session/new","result":{"sessionId":"G1","configOptions":[]}},
      {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"G1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"grok ready"}}}}],"result":{"stopReason":"end_turn"}}
    ]],
    "claude": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}}},"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/new","result":{"sessionId":"C2","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","events":[{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"C2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"claude ready"}}}}],"result":{"stopReason":"end_turn"}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}}},"authMethods":[{"id":"claude-login","name":"Claude Login"}]}},
        {"method":"session/load","result":{"configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"reloaded","options":[]}]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}}
      ]
    ]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	proc := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "grok", "grok", "claude")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	initialize, err := proc.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	assertEditorAuthenticationHidden(t, initialize)
	response, err := proc.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, proc.stderr.String())
	}
	sid := responseSessionID(response)
	promptScripted(t, ctx, proc, sid, "start on grok", "grok ready")
	switchScriptedProvider(t, ctx, proc, sid, "claude")
	promptScripted(t, ctx, proc, sid, "continue on claude", "claude ready")

	mark := proc.client.mark()
	if err := proc.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP scripted supervisor: %v", err)
	}
	awaitScriptedEventContains(t, ctx, proc, mark, `"currentValue":"reloaded"`)

	state := filepath.Join(tmp, "fixture-state")
	for _, generation := range []string{"grok-0", "claude-0", "claude-1"} {
		assertFixtureHandshake(t, filepath.Join(state, generation, "wire.jsonl"))
	}
	methods := fixtureWireMethods(t, filepath.Join(state, "claude-1", "wire.jsonl"))
	if !strings.Contains(strings.Join(methods, ","), "session/load") {
		t.Fatalf("Claude restart methods = %v, want session/load", methods)
	}
}

func promptScripted(t *testing.T, ctx context.Context, proc *scriptedACP, sid, prompt, answer string) {
	t.Helper()
	mark := proc.client.mark()
	if _, err := proc.client.req(ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": prompt}},
	}); err != nil {
		t.Fatalf("session/prompt %q: %v\nstderr:\n%s\nwire:\n%s", prompt, err, proc.stderr.String(), wireDump(proc.client.transcript()))
	}
	event, _, err := proc.client.event(ctx, mark, "session/update")
	if err != nil || !strings.Contains(string(event.Raw), answer) {
		t.Fatalf("prompt %q event = %s, %v\nwire:\n%s", prompt, event.Raw, err, wireDump(proc.client.transcript()))
	}
}

func switchScriptedProvider(t *testing.T, ctx context.Context, proc *scriptedACP, sid, provider string) {
	t.Helper()
	mark := proc.client.mark()
	if _, err := proc.client.req(ctx, "session/set_config_option", map[string]any{
		"sessionId": sid,
		"configId":  "coop_provider",
		"value":     provider,
	}); err != nil {
		t.Fatalf("switch to %s: %v\nstderr:\n%s", provider, err, proc.stderr.String())
	}
	for {
		event, next, err := proc.client.event(ctx, mark, "session/update")
		if err != nil {
			t.Fatalf("await %s replay: %v\nstderr:\n%s\nwire:\n%s", provider, err, proc.stderr.String(), wireDump(proc.client.transcript()))
		}
		mark = next
		if strings.Contains(string(event.Raw), `"sessionUpdate":"config_option_update"`) {
			return
		}
	}
}

func awaitScriptedEventContains(t *testing.T, ctx context.Context, proc *scriptedACP, mark int, want string) {
	t.Helper()
	for {
		event, next, err := proc.client.event(ctx, mark, "session/update")
		if err != nil {
			t.Fatalf("await event containing %q: %v\nstderr:\n%s\nwire:\n%s", want, err, proc.stderr.String(), wireDump(proc.client.transcript()))
		}
		mark = next
		if strings.Contains(string(event.Raw), want) {
			return
		}
	}
}

func assertEditorAuthenticationHidden(t *testing.T, response map[string]any) {
	t.Helper()
	result, _ := response["result"].(map[string]any)
	methods, ok := result["authMethods"].([]any)
	if !ok || len(methods) != 0 {
		t.Fatalf("editor initialize authMethods = %#v, want an empty list", result["authMethods"])
	}
	capabilities, _ := result["agentCapabilities"].(map[string]any)
	if _, ok := capabilities["auth"]; ok {
		t.Fatalf("editor initialize leaked provider logout capability: %#v", capabilities)
	}
}

func assertFixtureHandshake(t *testing.T, path string) {
	t.Helper()
	methods := fixtureWireMethods(t, path)
	if len(methods) == 0 || methods[0] != "initialize" {
		t.Fatalf("%s methods = %v, want initialize first", path, methods)
	}
	for _, method := range methods {
		if method == "authenticate" || method == "logout" {
			t.Fatalf("%s leaked editor authentication method in %v", path, methods)
		}
	}
}

func fixtureWireMethods(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var methods []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var record struct {
			Direction string          `json:"direction"`
			Frame     json.RawMessage `json:"frame"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if record.Direction != "in" {
			continue
		}
		var frame struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(record.Frame, &frame); err != nil {
			t.Fatalf("decode frame in %s: %v", path, err)
		}
		methods = append(methods, frame.Method)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return methods
}

func buildTestBinary(t *testing.T, root, output, pkg string) {
	t.Helper()
	// The fakeruntime tag lets this coop run against the scripted runtime; a release build refuses it.
	if err := fixtureBinaries.Copy(t.Context(), root, output, pkg, "fakeruntime"); err != nil {
		t.Fatalf("build %s: %v", pkg, err)
	}
	if pkg == "." {
		// Runs before the temp folder's removal (cleanups run last-registered first): a stopped
		// coop's box lifeline still calls the fixture runtime, which writes into that folder.
		t.Cleanup(func() { awaitLifelines(t, output) })
	}
}

// awaitLifelines waits until no box lifeline started from coopBin, and naming every marker (a
// subtest's temporary root, say), is running. A helper exits at once after a clean finish and within
// its own bound after a killed coop.
func awaitLifelines(t *testing.T, coopBin string, markers ...string) {
	t.Helper()
	for deadline := time.Now().Add(wait.Deadline); ; time.Sleep(50 * time.Millisecond) {
		out, err := exec.Command("ps", "-Aww", "-o", "args=").Output()
		if err != nil {
			t.Fatal(err)
		}
		running := ""
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, coopBin) && strings.Contains(line, box.LifelineCommand) && containsAll(line, markers) {
				running = line
			}
		}
		if running == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a box lifeline is still running after the test: %s", running)
		}
	}
}

func containsAll(s string, parts []string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}

// scriptedTempDir is t.TempDir by its real path. Coop names the project by the folder a link leads
// to, so a script expecting the repository's path must spell it the same way, and macOS keeps
// temp folders under /var, a link to /private/var.
func scriptedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func startScriptedACP(t *testing.T, coopBin, fixtureBin, repo, tmp, plan, target string, providers ...string) *scriptedACP {
	t.Helper()
	return startScriptedACPEnv(t, coopBin, fixtureBin, repo, tmp, plan, target, nil, providers...)
}

// startScriptedACPEnv is startScriptedACP with env overriding the harness's defaults (the warm pool
// off, among them).
func startScriptedACPEnv(t *testing.T, coopBin, fixtureBin, repo, tmp, plan, target string, env map[string]string, providers ...string) *scriptedACP {
	t.Helper()
	args := []string{"acp"}
	if target != "" {
		args = append(args, target)
	}
	return startScriptedACPArgs(t, coopBin, fixtureBin, repo, tmp, plan, args, env, providers...)
}

// startScriptedACPArgs starts Coop with an editor entry's exact arguments, such as a fork's.
func startScriptedACPArgs(t *testing.T, coopBin, fixtureBin, repo, tmp, plan string, args []string, env map[string]string, providers ...string) *scriptedACP {
	t.Helper()
	// Registered before the process's own stop, so it runs after that stop and before tmp is
	// removed: this run's box lifeline may still call the scripted runtime, which writes into tmp.
	// Both the original repo and the private checkout named by a lifeline live under tmp.
	t.Cleanup(func() { awaitLifelines(t, coopBin, tmp) })
	for _, provider := range providers {
		signInScriptedProfile(t, tmp, provider, "default")
	}
	configDir := filepath.Join(tmp, "config")
	conf := filepath.Join(tmp, "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(coopBin, args...)
	values := map[string]string{
		"HOME":                   filepath.Join(tmp, "home"),
		"XDG_CONFIG_HOME":        filepath.Join(tmp, "xdg"),
		"XDG_STATE_HOME":         filepath.Join(tmp, "xdg-state"),
		"COOP_CONF":              conf,
		"COOP_CONFIG_DIR":        configDir,
		"COOP_RUNTIME":           fixtureBin,
		"COOP_IMAGE":             "fixture-image",
		"COOP_HOMES":             "1",
		"COOP_NETWORK":           "0",
		"COOP_AUTO_UP":           "0",
		"COOP_CACHE":             "0",
		"COOP_CAFFEINATE":        "0",
		"COOP_EGRESS":            "offline",
		"COOP_ACP_WARM":          "0",
		"COOP_NO_UPDATE_CHECK":   "1",
		"COOP_ACP_FIXTURE_PLAN":  plan,
		"COOP_ACP_FIXTURE_STATE": filepath.Join(tmp, "fixture-state"),
	}
	for key, value := range env {
		values[key] = value
	}
	// Stamp the daily temp sweep done, as procharness.NewLayout does. The child would otherwise
	// sweep this host's real TMPDIR beside its box, with a fixture runtime that reports nothing
	// mounted.
	reapMarker := filepath.Join(values["XDG_STATE_HOME"], "coop", "temp-reap")
	if err := os.MkdirAll(filepath.Dir(reapMarker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reapMarker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd.Dir, cmd.Env = repo, testEnv(os.Environ(), values)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	stdin, stdout, err := procharness.StartStdio(cmd)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	client := newACPClient(stdin)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer stdout.Close()
		client.read(stdout)
	}()
	proc := &scriptedACP{cmd: cmd, stdin: stdin, stdout: stdout, client: client, stderr: stderr, done: done, readDone: readDone}
	t.Cleanup(func() { proc.stop(t) })
	return proc
}

func signInScriptedProfile(t *testing.T, tmp, provider, profile string) {
	t.Helper()
	stage := t.TempDir()
	if err := os.Chmod(stage, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range nativeauth.Files(t, provider, profile) {
		path := filepath.Join(stage, name)
		// agy keeps its sign-in in a folder of its home.
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{ConfigDir: filepath.Join(tmp, "config")}
	if err := box.ImportNativeSignIn(t.Context(), cfg, provider, profile, stage); err != nil {
		t.Fatal(err)
	}
}

func (p *scriptedACP) stop(t *testing.T) {
	t.Helper()
	if p.stopped {
		return // a test that stopped its first process explicitly; the cleanup finds nothing to do
	}
	p.stopped = true
	defer func() {
		select {
		case <-p.readDone:
		case <-time.After(wait.Deadline):
			t.Error("scripted ACP reader did not drain after process reaping")
			_ = p.stdout.Close()
			select {
			case <-p.readDone:
			case <-time.After(wait.Deadline):
				t.Error("scripted ACP reader still blocked after forced pipe close")
			}
		}
	}()
	_ = p.stdin.Close()
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("scripted ACP exited uncleanly: %v\nstderr:\n%s", err, p.stderr.String())
		}
		return
	case <-time.After(5 * time.Second):
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case err := <-p.done:
		t.Errorf("scripted ACP needed SIGTERM after stdin EOF (exit: %v)\nstderr:\n%s", err, p.stderr.String())
		return
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.done
	t.Errorf("scripted ACP needed SIGKILL after stdin EOF\nstderr:\n%s", p.stderr.String())
}

func responseSessionID(response map[string]any) string {
	result, _ := response["result"].(map[string]any)
	sid, _ := result["sessionId"].(string)
	return sid
}

func wireDump(frames []wireFrame) string {
	var b strings.Builder
	for _, frame := range frames {
		b.Write(frame.Raw)
		if len(frame.Raw) == 0 || frame.Raw[len(frame.Raw)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func testEnv(base []string, values map[string]string) []string {
	out := append([]string(nil), base...)
	for key, value := range values {
		prefix := key + "="
		item := prefix + value
		replaced := false
		for i := range out {
			if strings.HasPrefix(out[i], prefix) {
				out[i] = item
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, item)
		}
	}
	return out
}

// TestScriptedACPColdReopenLoadsBoundProviderSession is the editor's own sequence across a coop acp
// restart: a thread created on claude and continued on codex (the switch re-creates it there under a
// native id), the process exits, and a fresh process gets session/load for the editor's id. The new
// process must bring codex up by itself and load the native id there — the transcript stub the editor
// id still names on claude is exactly the wrong conversation.
func TestScriptedACPColdReopenLoadsBoundProviderSession(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := scriptedTempDir(t)
	coopBin := filepath.Join(tmp, "coop")
	fixtureBin := filepath.Join(tmp, "acpfixture")
	buildTestBinary(t, root, coopBin, ".")
	buildTestBinary(t, root, fixtureBin, "./internal/acpproxy/testdata/acpfixture")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	plan := `{
  "providers": {
    "claude": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
        {"method":"session/new","result":{"sessionId":"A1","configOptions":[]}},
        {"method":"session/set_config_option","result":{"configOptions":[]}},
        {"method":"session/prompt","result":{"stopReason":"end_turn"}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}}
      ]
    ],
    "codex": [
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
        {"method":"session/new","result":{"sessionId":"C1","configOptions":[]}}
      ],
      [
        {"method":"initialize","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"load":{},"close":{},"delete":{}}},"authMethods":[]}},
        {"method":"session/load","params":{"cwd":"` + repo + `","mcpServers":[],"sessionId":"C1"},"result":{"configOptions":[{"id":"fixture","name":"Fixture","type":"select","currentValue":"reopened","options":[]}]}}
      ]
    ]
  }
}`
	if err := os.WriteFile(planPath, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// First life: the thread starts on claude and continues on codex.
	first := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude", "codex")
	if _, err := first.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize: %v\nstderr:\n%s", err, first.stderr.String())
	}
	response, err := first.client.req(ctx, "session/new", map[string]any{"cwd": repo, "mcpServers": []any{}})
	if err != nil {
		t.Fatalf("session/new: %v\nstderr:\n%s", err, first.stderr.String())
	}
	editorID := responseSessionID(response)
	if editorID != "A1" {
		t.Fatalf("editor session id = %q, want the claude fixture's A1", editorID)
	}
	if _, err := first.client.req(ctx, "session/prompt", map[string]any{"sessionId": editorID, "prompt": []any{}}); err != nil {
		t.Fatalf("first turn: %v\nstderr:\n%s", err, first.stderr.String())
	}
	switchScriptedProvider(t, ctx, first, editorID, "codex")
	first.stop(t)

	// Second life: a fresh process knows nothing in memory; the editor reopens the thread.
	second := startScriptedACP(t, coopBin, fixtureBin, repo, tmp, planPath, "claude", "claude", "codex")
	if _, err := second.client.req(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		t.Fatalf("initialize after restart: %v\nstderr:\n%s", err, second.stderr.String())
	}
	response, err = second.client.req(ctx, "session/load", map[string]any{"cwd": repo, "mcpServers": []any{}, "sessionId": editorID})
	if err != nil {
		t.Fatalf("session/load after restart: %v\nstderr:\n%s\nwire:\n%s", err, second.stderr.String(), wireDump(second.client.transcript()))
	}
	if response["error"] != nil {
		t.Fatalf("session/load after restart failed: %v", response["error"])
	}
	codexWire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "codex-1", "wire.jsonl"))
	if err != nil {
		t.Fatalf("the reopened thread never reached a codex box: %v", err)
	}
	codexText := string(codexWire)
	if strings.Count(codexText, `"method":"session/load"`) != 1 || !strings.Contains(codexText, `"sessionId":"C1"`) || strings.Contains(codexText, `"sessionId":"A1"`) {
		t.Fatalf("codex box did not receive one session/load for its native C1:\n%s", codexWire)
	}
	claudeWire, err := os.ReadFile(filepath.Join(tmp, "fixture-state", "claude-1", "wire.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claudeWire), `"method":"session/load"`) {
		t.Fatalf("the reopened thread was loaded on claude, whose transcript stub predates the switch:\n%s", claudeWire)
	}
}
