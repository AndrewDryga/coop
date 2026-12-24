package acpproxy

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type traceMCPFrame struct {
	tag             string
	input           []byte
	sensitiveValues []string
	want            string
}

func traceMCPFrames(t *testing.T, frames []traceMCPFrame) []byte {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("COOP_ACP_TRACE", "1")
	resetTrace(t)

	for _, frame := range frames {
		before := bytes.Clone(frame.input)
		traceLine(frame.tag, frame.input)
		if !bytes.Equal(frame.input, before) {
			t.Errorf("traceLine changed its input: got %q, want %q", frame.input, before)
		}
	}

	path := filepath.Join(dir, "coop", fmt.Sprintf("acp-trace-%d.log", os.Getpid()))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("trace file not written: %v", err)
	}

	lines := bytes.Split(bytes.TrimSuffix(got, []byte("\n")), []byte("\n"))
	if len(lines) != len(frames) {
		t.Fatalf("trace has %d lines, want %d:\n%s", len(lines), len(frames), got)
	}
	for i, frame := range frames {
		marker := []byte(" | " + frame.tag + " ")
		at := bytes.Index(lines[i], marker)
		if at < 0 {
			t.Errorf("trace line %d missing tag %q:\n%s", i, frame.tag, lines[i])
			continue
		}

		want := bytes.TrimSuffix(bytes.Clone(frame.input), []byte("\n"))
		for _, value := range frame.sensitiveValues {
			want = bytes.ReplaceAll(want, []byte(`"`+value+`"`), []byte(`"[REDACTED]"`))
		}
		if frame.want != "" {
			want = []byte(frame.want)
		}
		body := lines[i][at+len(marker):]
		if !bytes.Equal(body, want) {
			t.Errorf("trace JSON bytes differ after replacing sensitive value tokens:\n got: %s\nwant: %s", body, want)
		}
	}
	return got
}

func TestTraceMCPRedactsSessionSetupValues(t *testing.T) {
	t.Run("session-new stdio HTTP and SSE", func(t *testing.T) {
		longSecret := "synthetic-long-mcp-secret-prefix-" + strings.Repeat("q", traceMaxLineLen+100)
		input := []byte(`{"jsonrpc":"2.0","id":900719925474099312345678901234567890,"method":"session/new","params":{"cwd":"/work","mcpServers":[{"name":"stdio-tools","type":"stdio","command":"node","args":["server.js"],"env":[{"name":"API_TOKEN","value":"synthetic-new-env-token"},{"name":"MODE","value":"synthetic-new-env-mode"},{"name":"LONG_TOKEN","value":"` + longSecret + `"}]},{"name":"http-tools","type":"http","url":"https://http.example.test/mcp","headers":[{"name":"Authorization","value":"Bearer synthetic-new-http-token"},{"name":"X-Tenant","value":"synthetic-new-http-tenant"}]},{"name":"sse-tools","type":"sse","url":"https://sse.example.test/events","headers":[{"name":"Authorization","value":"Bearer synthetic-new-sse-token"},{"name":"X-Session","value":"synthetic-new-sse-session"}]}]}}` + "\n")
		trace := traceMCPFrames(t, []traceMCPFrame{{
			tag:   "editor→box",
			input: input,
			sensitiveValues: []string{
				"synthetic-new-env-token", "synthetic-new-env-mode", longSecret,
				"Bearer synthetic-new-http-token", "synthetic-new-http-tenant",
				"Bearer synthetic-new-sse-token", "synthetic-new-sse-session",
			},
		}})
		if bytes.Contains(trace, []byte("synthetic-long-mcp-secret-prefix-")) {
			t.Error("trace contains the long MCP secret prefix; truncation must not hide a leak")
		}
	})

	t.Run("session-load escaped keys and duplicate values", func(t *testing.T) {
		input := []byte(`{"jsonrpc":"2.0","id":900719925474099312345678901234567890,"method":"session/load","params":{"cwd":"/work","sessionId":"S1","mcp\u0053ervers":[{"name":"escaped-stdio","type":"stdio","command":"python","args":["server.py"],"e\u006ev":[{"name":"TOKEN","val\u0075e":"synthetic-load-env-token"},{"name":"DUP_ENV","value":"synthetic-load-env-duplicate-first","val\u0075e":"synthetic-load-env-duplicate-second"}]},{"name":"escaped-http","type":"http","url":"https://escaped.example.test/mcp","head\u0065rs":[{"name":"Authorization","val\u0075e":"Bearer synthetic-load-http-token"},{"name":"DUP_HEADER","value":"synthetic-load-header-duplicate-first","val\u0075e":"synthetic-load-header-duplicate-second"}]},{"name":"escaped-sse","type":"sse","url":"https://escaped.example.test/events","headers":[{"name":"X-Session","value":"synthetic-load-sse-session"},{"name":"X-Trace","value":"synthetic-load-sse-trace"}]}]}}` + "\n")
		traceMCPFrames(t, []traceMCPFrame{{
			tag:   "editor→box",
			input: input,
			sensitiveValues: []string{
				"synthetic-load-env-token",
				"synthetic-load-env-duplicate-first", "synthetic-load-env-duplicate-second",
				"Bearer synthetic-load-http-token",
				"synthetic-load-header-duplicate-first", "synthetic-load-header-duplicate-second",
				"synthetic-load-sse-session", "synthetic-load-sse-trace",
			},
		}})
	})
}

func TestTraceMCPRedactsBatchValues(t *testing.T) {
	t.Run("batch preserves unrelated members and whitespace", func(t *testing.T) {
		input := []byte(strings.NewReplacer("\n", "", "\t", " ").Replace(` [
	 { "jsonrpc" : "2.0", "id" : 1, "method" : "session/new", "params" : {"cwd":"/work","mcpServers" : [{"name":"batch-new-stdio","type":"stdio","command":"node","args":["server.js"],"env":[{"name":"API_TOKEN","value":"synthetic-batch-new-env"}]},{"name":"batch-new-http","type":"http","url":"https://batch.example.test/mcp","headers":[{"name":"Authorization","value":"Bearer synthetic-batch-new-header"}]}]} },
	 { "jsonrpc" : "2.0", "id" : 2, "method" : "logging/setLevel", "params" : {"level":"debug","mcpServers":"ordinary-request-mcpServers","value":"ordinary-request-value"} },
	 { "jsonrpc" : "2.0", "id" : 3, "method" : "session/load", "params" : {"sessionId":"S3","mcp\u0053ervers":[{"name":"batch-load-stdio","env":[{"name":"TOKEN","value":"synthetic-batch-load-env"}]},{"name":"batch-load-http","type":"http","url":"https://load.example.test/mcp","head\u0065rs":[{"name":"Authorization","val\u0075e":"Bearer synthetic-batch-load-header"}]}]} },
	 { "jsonrpc" : "2.0", "id" : 4, "result" : {"mcpServers":"ordinary-response-mcpServers","value":"ordinary-response-value"} },
	 { "jsonrpc" : "2.0", "id" : 5, "method" : "session/new", "params" : {"mcpServers":[{"name":"duplicate-new-env","env":[{"name":"TOKEN","value":"synthetic-batch-duplicate-new-env"}]}]}, "params" : {"mcpServers":[{"name":"duplicate-new-header","type":"http","headers":[{"name":"Authorization","value":"Bearer synthetic-batch-duplicate-new-header"}]}]} },
	 { "jsonrpc" : "2.0", "id" : 6, "method" : "session/load", "params" : {"mcpServers":[{"name":"duplicate-load-env","env":[{"name":"TOKEN","value":"synthetic-batch-duplicate-load-env"}]}]}, "params" : {"mcp\u0053ervers":[{"name":"duplicate-load-header","type":"http","head\u0065rs":[{"name":"Authorization","val\u0075e":"Bearer synthetic-batch-duplicate-load-header"}]}]} }
	]
`) + "\n")
		traceMCPFrames(t, []traceMCPFrame{{
			tag:   "editor→box",
			input: input,
			sensitiveValues: []string{
				"synthetic-batch-new-env", "Bearer synthetic-batch-new-header",
				"synthetic-batch-load-env", "Bearer synthetic-batch-load-header",
				"synthetic-batch-duplicate-new-env", "Bearer synthetic-batch-duplicate-new-header",
				"synthetic-batch-duplicate-load-env", "Bearer synthetic-batch-duplicate-load-header",
			},
		}})
	})

	t.Run("long batch secret is redacted before truncation", func(t *testing.T) {
		longSecret := "synthetic-batch-long-secret-prefix-" + strings.Repeat("z", traceMaxLineLen)
		input := []byte(`[{"jsonrpc":"2.0","id":7,"method":"session/new","params":{"mcpServers":[{"env":[{"name":"LONG_TOKEN","value":"` + longSecret + `"}]}]}}]` + "\n")
		redactedBatch := bytes.ReplaceAll(input, []byte(`"`+longSecret+`"`), []byte(`"[REDACTED]"`))
		if len(input) <= traceMaxLineLen || len(bytes.TrimSuffix(redactedBatch, []byte("\n"))) >= traceMaxLineLen {
			t.Fatalf("test setup does not cross the cap before redaction and fit after it: input=%d redacted=%d cap=%d", len(input), len(redactedBatch), traceMaxLineLen)
		}
		trace := traceMCPFrames(t, []traceMCPFrame{{
			tag:             "editor→box",
			input:           input,
			sensitiveValues: []string{longSecret},
		}})
		if bytes.Contains(trace, []byte("synthetic-batch-long-secret-prefix-")) {
			t.Error("trace contains the long MCP secret prefix; truncation must not hide a leak")
		}
	})

	t.Run("no-secrets and empty batches stay byte-exact", func(t *testing.T) {
		traceMCPFrames(t, []traceMCPFrame{
			{tag: "editor→box", input: []byte(`[ { "jsonrpc" : "2.0", "id" : 8, "method" : "logging/setLevel", "params" : {"level":"debug","mcpServers":"ordinary-mcpServers","value":"ordinary-value"} }, {"jsonrpc":"2.0","id":8,"result":{"value":"mcpServers"}} ]` + "\n")},
			{tag: "editor→box", input: []byte("[]\n")},
		})
	})

	t.Run("malformed batch with secrets is omitted", func(t *testing.T) {
		input := []byte(`[{"jsonrpc":"2.0","id":9,"method":"session/new","params":{"mcpServers":[{"env":[{"name":"TOKEN","value":"synthetic-batch-malformed-secret"}]}]}}, {"jsonrpc":`)
		traceMCPFrames(t, []traceMCPFrame{{tag: "editor→box", input: input, want: "[REDACTED: malformed MCP frame]"}})
	})
}

func TestTraceMCPPreservesOrdinaryFrameBytes(t *testing.T) {
	input := []byte("{\"jsonrpc\" : \"2.0\", \"id\" : 900719925474099312345678901234567890, \"method\" : \"logging/setLevel\", \"params\" : {\"level\" : \"debug\"}}\n")
	traceMCPFrames(t, []traceMCPFrame{
		{tag: "editor→box", input: input},
		{tag: "box→editor", input: []byte(`{"result":{"value":"mcpServers","text":"\u0061"}}`)},
		{tag: "editor→box", input: []byte(`{"params":{"mcpServers":null}}`)},
		{tag: "editor→box", input: []byte(`{"params":{"mcpServers":[]}}`)},
	})
}

func TestTraceMCPPreservesPrimitiveBatchMembers(t *testing.T) {
	traceMCPFrames(t, []traceMCPFrame{{
		tag:             "editor→box",
		input:           []byte(`[1e400,-1e400,true,null,"mcpServers",{"params":{"mcpServers":[{"env":[{"name":"TOKEN","value":"synthetic-numeric-batch-secret"}]}]}}]`),
		sensitiveValues: []string{"synthetic-numeric-batch-secret"},
	}})
}

func TestTraceMCPPreservesUnrelatedValuesAndWhitespace(t *testing.T) {
	input := ` { "method" : "session/resume", "params" : {"mcpServers" : [{"env" : [{"name":"TOKEN", "value" : "same", "extra":{"value":"keep"}}], "headers":[], "value":"same", "number":1e+09}], "value":"same"}} `
	want := ` { "method" : "session/resume", "params" : {"mcpServers" : [{"env" : [{"name":"TOKEN", "value" : "[REDACTED]", "extra":{"value":"keep"}}], "headers":[], "value":"same", "number":1e+09}], "value":"same"}} `
	traceMCPFrames(t, []traceMCPFrame{{tag: "coop→box(resume)", input: []byte(input + "\n"), want: want}})
}

func TestTraceMCPMalformedFramesDoNotLeak(t *testing.T) {
	for _, input := range []string{
		`{"params":{"mcpServers":[{"env":[{"name":"TOKEN","value":"synthetic-malformed-secret"}]`,
		`{"params":{"mcp\u0053ervers":[{"headers":[{"name":"Authorization","value":"synthetic-malformed-secret"}]}]}} trailing`,
	} {
		t.Run(input, func(t *testing.T) {
			traceMCPFrames(t, []traceMCPFrame{{tag: "editor→box", input: []byte(input), want: "[REDACTED: malformed MCP frame]"}})
		})
	}
}

func TestTraceMCPRedactsStructuredInputsBeforeLineLimit(t *testing.T) {
	traceMCPFrames(t, []traceMCPFrame{{
		tag:   "box→editor",
		input: []byte(`{"params":{"update":{"rawInput":{"tool":"execute_runbook","arguments":{"input_values":{"code":"orchard` + strings.Repeat("x", traceMaxLineLen) + `"},"runbook_id":"release"}}}}}`),
		want:  `{"params":{"update":{"rawInput":{"tool":"execute_runbook","arguments":{"input_values":"[REDACTED]","runbook_id":"release"}}}}}`,
	}})
}

func TestTraceMCPRedactsQuotedToolResult(t *testing.T) {
	traceMCPFrames(t, []traceMCPFrame{{
		tag:             "box→editor",
		input:           []byte(`{"params":{"update":{"content":[{"type":"text","text":"{\"input_values\":{\"code\":\"orchard` + strings.Repeat("x", traceMaxLineLen) + `\"},\"id\":\"deploy\"}"}]}}}`),
		sensitiveValues: []string{"orchard"},
		want:            `{"params":{"update":{"content":[{"type":"text","text":"{\"input_values\":\"[REDACTED]\",\"id\":\"deploy\"}"}]}}}`,
	}})
}

func TestTraceMCPRedactsInlineToolResult(t *testing.T) {
	traceMCPFrames(t, []traceMCPFrame{{
		tag:             "box→editor",
		input:           []byte(`{"params":{"update":{"title":"Plan {\"input_values\":{\"code\":\"orchard\"},\"id\":\"deploy\"} finished"}}}`),
		sensitiveValues: []string{"orchard"},
		want:            `{"params":{"update":{"title":"Plan {\"input_values\":\"[REDACTED]\",\"id\":\"deploy\"} finished"}}}`,
	}})
}

func TestTraceNeverLogsRunbookValuesSplitAcrossUpdates(t *testing.T) {
	// Tracing can start in the middle of any of these streams. Even a
	// fragment that contains no opening brace or field name is private.
	var frames []traceMCPFrame
	for _, kind := range []string{"agent_message_chunk", "assistant_thought_chunk", "agent_thought_chunk", "assistant_message_chunk", "user_message_chunk", "tool_call_update"} {
		template := `{"params":{"sessionId":"one","update":{"sessionUpdate":"` + kind + `","content":{"type":"text","text":%s}}}}`
		if kind == "tool_call_update" {
			template = `{"params":{"sessionId":"one","update":{"sessionUpdate":"tool_call_update","toolCallId":"two","_meta":{"terminal_output_delta":{"terminal_id":"three","data":%s}}}}}`
		}
		for _, part := range []string{`{"inpu`, `t_values":{"db":"`, `orchard`, `"}}`} {
			raw := fmt.Sprintf("%q", part)
			frames = append(frames, traceMCPFrame{tag: "box→editor", input: []byte(fmt.Sprintf(template, raw)), want: fmt.Sprintf(template, fmt.Sprintf(`"[stream fragment, %d bytes]"`, len(part)))})
		}
	}
	frames = append(frames, traceMCPFrame{
		tag:   "box→editor",
		input: []byte(`[{"params":{"update":{"sessionUpdate":"agent_message_ch\u0075nk","content":{"text":"orchard","t\u0065xt":"x"}}}},{"id":1,"result":true}]`),
		want:  `[{"params":{"update":{"sessionUpdate":"agent_message_ch\u0075nk","content":{"text":"[stream fragment, 7 bytes]","t\u0065xt":"[stream fragment, 1 bytes]"}}}},{"id":1,"result":true}]`,
	})
	frames = append(frames,
		traceMCPFrame{tag: "box→editor", input: []byte(`{"params":{"update":{"_meta":{"TERMINAL_output_delta":{"data":"orchard"}}}}}`), want: `{"params":{"update":{"_meta":{"TERMINAL_output_delta":{"data":"[stream fragment, 7 bytes]"}}}}}`},
		traceMCPFrame{tag: "editor→box", input: []byte(`{"params":{"McpSERVERS":[{"Headers":[{"Value":"orchard"}]}]}}`), sensitiveValues: []string{"orchard"}},
	)
	if got := traceMCPFrames(t, frames); bytes.Contains(got, []byte("orchard")) {
		t.Error("trace includes a streamed input value")
	}
}
