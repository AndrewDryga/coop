package consult

import (
	"strings"
	"testing"
)

// agyStream is agy 1.5.24's stream-json shape: steps under their index, a tool step whose output is
// not reply text, and the result event carrying the whole reply and the token totals (input_tokens
// is fresh input; cache_read_tokens is cached input).
const agyStream = `{"event":"init","conversation_id":"` + agyConversation + `","init":{"model":"gemini-3.8-flash"}}
{"event":"step_update","step_update":{"conversation_id":"` + agyConversation + `","step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"conversation_id":"` + agyConversation + `","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"FIRST_","usage":{"input_tokens":7,"output_tokens":2,"cache_read_tokens":3}}}
{"event":"step_update","step_update":{"conversation_id":"` + agyConversation + `","step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"not the reply"}}}
{"event":"step_update","step_update":{"conversation_id":"` + agyConversation + `","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"SECOND","usage":{"input_tokens":7,"output_tokens":3,"cache_read_tokens":4}}}
{"event":"result","result":{"conversation_id":"` + agyConversation + `","status":"SUCCESS","response":"FIRST_SECOND","duration_seconds":1.5,"num_turns":1,"usage":{"input_tokens":14,"output_tokens":5,"thinking_tokens":3,"cache_read_tokens":7,"total_tokens":19}}}`

const grokStream = `{"type":"thought","data":"not the reply"}
{"type":"text","data":"FIRST_"}
{"type":"text","data":"SECOND"}
{"type":"end","total_cost_usd":0.25,"usage":{"input_tokens":14,"cache_read_input_tokens":7,"output_tokens":5,"reasoning_tokens":3,"total_tokens":26}}`

func TestConsultWrapperStreamingReplyAndTelemetry(t *testing.T) {
	for _, tc := range []struct {
		peer, stream string
		failed       string // the stream of a run the client itself reported as failed
		in, out      string
	}{
		// agy reports a failed run as its one result event with a status other than SUCCESS.
		{"antigravity", agyStream, strings.Replace(agyStream, `"status":"SUCCESS"`, `"status":"ERROR","error":"failed"`, 1), "21", "5"},
		{"grok", grokStream, `{"type":"error","message":"failed"}` + "\n" + grokStream, "21", "5"},
	} {
		t.Run(tc.peer, func(t *testing.T) {
			for _, sample := range []struct {
				name, stream, suffix string
				code                 int
				reply, row           bool
			}{
				{"accepted", tc.stream, "", 0, true, true},
				{"invalid usage", strings.ReplaceAll(tc.stream, `"output_tokens":5`, `"output_tokens":-1`), "", 0, true, false},
				{"provider failure", tc.stream, "exit 7", 7, false, false},
				{"error event", tc.failed, "", 1, false, false},
				{"malformed", "not-json", "", 1, false, false},
			} {
				t.Run(sample.name, func(t *testing.T) {
					t.Parallel()
					body := "printf '%s\\n' '" + sample.stream + "'\n" + sample.suffix
					out, code, row, resumable := runConsultWrapperStub(t, "stream-peer", tc.peer, body, "shift 3\nexec \"$@\"", "stream-run")
					if code != sample.code || resumable != sample.reply || (row != "") != sample.row {
						t.Fatalf("exit %d, resumable %v, row %q:\n%s", code, resumable, row, out)
					}
					if sample.reply && (!strings.Contains(out, "FIRST_SECOND") || strings.Contains(out, "not the reply") ||
						strings.Contains(out, `"type":`) || strings.Contains(out, `"event":`)) {
						t.Fatalf("reply leaked native envelope or non-answer text: %s", out)
					}
					if sample.row {
						for _, want := range []string{`"provider":"` + tc.peer + `"`, `"role":"stream-peer"`, `"in":` + tc.in, `"out":` + tc.out} {
							if !strings.Contains(row, want) {
								t.Fatalf("missing %s in row %s", want, row)
							}
						}
						if tc.peer == "grok" && !strings.Contains(row, `"cost":0.25`) {
							t.Fatalf("Grok reported cost lost: %s", row)
						}
						if tc.peer == "antigravity" && (!strings.Contains(row, `"provider_ms":1500`) || strings.Contains(row, `"cost"`)) {
							t.Fatalf("Antigravity duration lost or cost invented: %s", row)
						}
						for _, want := range []string{`"fresh_in":14`, `"cache_read":7`, `"reported_out":5`} {
							if !strings.Contains(row, want) {
								t.Fatalf("%s split usage missing %s: %s", tc.peer, want, row)
							}
						}
					}
				})
			}
			t.Run("diagnostic overflow rejects telemetry", func(t *testing.T) {
				t.Setenv("COOP_CONSULT_STREAM_LIMIT_FOR_TEST", "1024")
				body := "printf '%s\\n' '" + tc.stream + "'\n" + `dd if=/dev/zero bs=1025 count=1 2>/dev/null | tr '\000' X >&2`
				out, code, row, resumable := runConsultWrapperStub(t, "stream-rejected", tc.peer, body, "shift 3\nexec \"$@\"", "rejected")
				if code == 0 || row != "" || resumable || !strings.Contains(out, "diagnostics exceeded") {
					t.Fatalf("unaccepted attempt published usage/state: exit %d, row %q, resumable %v:\n%s", code, row, resumable, out)
				}
			})
		})
	}
}
