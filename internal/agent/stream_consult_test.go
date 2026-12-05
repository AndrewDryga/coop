package agent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Reduced native captures: Grok's from 2026-09-13, retained in the peer-usage task's
// artifacts/grok-native-shape-1.json, and agy 1.5.24's scripted stream-json turn from the
// 2026-12-04 qualification task (artifacts/stream-json-scripted-tool-turn.txt) with its tool steps
// and init tool list dropped and its reply replaced with the marker. IDs/metadata are omitted and
// Grok's redacted text deltas replaced with a marker; usage and cost values are unchanged. Neither
// fixture is a pricing estimate.
const capturedAntigravityConsult = `{"event":"init","conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","init":{"model":"gemini-3.8-flash","cwd":"/tmp/w","permission_mode":"plan"}}
{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"COOP_USAGE_PROBE","duration_seconds":0.006910519,"usage":{"input_tokens":600,"output_tokens":30,"thinking_tokens":10,"cache_read_tokens":400,"total_tokens":630}}}
{"event":"result","result":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","status":"SUCCESS","response":"COOP_USAGE_PROBE","duration_seconds":3.059647449,"num_turns":1,"usage":{"input_tokens":1800,"output_tokens":90,"thinking_tokens":30,"cache_read_tokens":1200,"total_tokens":1890}}}`

const capturedGrokConsult = `{"type":"available_commands","commands":[],"tools":[]}
{"type":"thought","data":"not reply text"}
{"type":"text","data":"COOP_"}
{"type":"text","data":"USAGE_PROBE"}
{"type":"end","num_turns":1,"total_cost_usd":0.00119612,"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":6272,"input_tokens":95,"output_tokens":32,"reasoning_tokens":26,"total_tokens":6399}}`

// Preserve the older recorded shape used by the loop's TestGrokStreamDecoder.
const legacyGrokConsult = `{"type":"text","data":"COOP_USAGE_PROBE"}
{"type":"end","num_turns":1,"usage":{"input_tokens":16016,"cache_read_input_tokens":11264,"output_tokens":125,"reasoning_tokens":62,"total_tokens":27467}}`

func TestStreamConsultCapturedReplyAndUsage(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not on PATH")
	}
	grokError := `{"type":"error","message":"failed"}` + "\n"
	for _, tc := range []struct {
		provider, stream, terminal, failed string
		in, out                            int
		cost                               float64
	}{
		// agy reports a failed run as its one result event with a status other than SUCCESS.
		{"antigravity", capturedAntigravityConsult, `{"event":"result","result":{"status":"SUCCESS"}}`,
			strings.Replace(capturedAntigravityConsult, `"status":"SUCCESS"`, `"status":"ERROR","error":"failed"`, 1), 3000, 90, 0},
		{"grok", capturedGrokConsult, `{"type":"end"}`, grokError + capturedGrokConsult, 6367, 32, 0.00119612},
		{"grok", legacyGrokConsult, `{"type":"end"}`, grokError + legacyGrokConsult, 27280, 187, 0},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			ag, _ := Get(tc.provider)
			for _, sample := range []struct {
				name, stream string
				accepted     bool
			}{
				{"captured", tc.stream, true},
				{"no reply", tc.terminal, false},
				{"missing terminal", `{"type":"text","data":"partial"}`, false},
				{"multiple terminals", tc.stream + "\n" + tc.terminal, false},
				{"after terminal", tc.stream + "\n{}", false},
				{"error event", tc.failed, false},
				{"malformed", tc.stream + "\nnot-json", false},
				{"scalar event", "true\n" + tc.stream, false},
			} {
				t.Run(sample.name, func(t *testing.T) {
					cmd := exec.Command("sh", "-c", ag.ShellPrelude()+"\n"+tc.provider+"_text")
					cmd.Stdin = strings.NewReader(sample.stream)
					out, err := cmd.CombinedOutput()
					if (err == nil) != sample.accepted || (sample.accepted && string(out) != "COOP_USAGE_PROBE\n") {
						t.Fatalf("reply = %q, error %v, want accepted %v", out, err, sample.accepted)
					}
				})
			}
			for _, sample := range []struct {
				name, stream, runID string
				row                 bool
			}{
				{"captured", tc.stream, "run", true},
				{"no run", tc.stream, "", false},
				{"invalid run", tc.stream, "../outside", false},
				{"no usage", tc.terminal, "run", false},
				{"malformed", "not-json", "run", false},
				{"negative tokens", strings.ReplaceAll(tc.stream, `"output_tokens":`, `"output_tokens":-`), "run", false},
				{"duplicate terminal", tc.stream + "\n" + tc.terminal, "run", false},
			} {
				t.Run("usage/"+sample.name, func(t *testing.T) {
					dir := t.TempDir()
					runs := filepath.Join(dir, ".agent", "runs")
					if err := os.MkdirAll(runs, 0o755); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(runs, "run.peers.jsonl")
					if err := os.WriteFile(path, nil, 0o600); err != nil {
						t.Fatal(err)
					}
					cmd := exec.Command("sh", "-c", ag.ShellPrelude()+"\n"+tc.provider+"_peer_row critic captured-model")
					cmd.Dir = dir
					cmd.Env = append(os.Environ(), "COOP_RUN_ID="+sample.runID)
					cmd.Stdin = strings.NewReader(sample.stream)
					if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
						t.Fatalf("telemetry changed output/status: %q, %v", out, err)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if !sample.row {
						if len(data) != 0 {
							t.Fatalf("unexpected telemetry: %s", data)
						}
						return
					}
					var row map[string]any
					if err := json.Unmarshal(data, &row); err != nil {
						t.Fatal(err)
					}
					if row["provider"] != tc.provider || row["role"] != "critic" || row["model"] != "captured-model" || row["in"] != float64(tc.in) || row["out"] != float64(tc.out) {
						t.Fatalf("incorrect peer row: %s", data)
					}
					if cost, exists := row["cost"]; (tc.cost > 0 && cost != tc.cost) || (tc.cost == 0 && exists) {
						t.Fatalf("wrong or invented cost: %s", data)
					}
					if cost, exists := row["reported_cost"]; (tc.cost > 0 && cost != tc.cost) || (tc.cost == 0 && exists) {
						t.Fatalf("wrong reported-cost presence: %s", data)
					}
				})
			}
		})
	}
}
