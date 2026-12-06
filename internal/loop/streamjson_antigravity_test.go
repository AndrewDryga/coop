package loop

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// agy 1.5.24's own stream-json for a scripted tool turn, captured byte for byte in the 2026-12-04
// qualification task (artifacts/stream-json-scripted-tool-turn.txt): a reply split around a shell
// command and a file read, then the result with the turn's token totals.
var capturedAntigravityToolTurn = []string{
	`{"event":"init","conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","init":{"model":"gemini-3.8-flash","cwd":"/tmp/w","tools":["ask_custom_permission","ask_permission","ask_question","browser_click_element","browser_drag_pixel_to_pixel","browser_get_dom","browser_get_network_request","browser_input","browser_list_network_requests","browser_mouse_down","browser_mouse_up","browser_move_mouse","browser_press_key","browser_refresh_page","browser_resize_window","browser_scroll","browser_scroll_dom","browser_select_option","browser_subagent","call_mcp_tool","capture_browser_console_logs","capture_browser_screenshot","click_browser_pixel","command_status","define_subagent","delete_knowledge","execute_browser_javascript","find_by_name","finish","generate_image","grep_search","invoke_subagent","list_browser_pages","list_dir","list_permissions","list_plugin_accounts","list_resources","manage_inbox","manage_subagents","manage_task","multi_replace_file_content","notebook_edit","notebook_execution","open_browser_url","read_browser_page","read_resource","read_url_content","replace_file_content","run_command","run_workflow","schedule","search_marketplace","search_web","sed_file","send_command_input","send_message","view_file","wait","wait_5_seconds","write_to_file"],"permission_mode":"always-proceed"}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":0,"state":"DONE","step_type":"user_input"}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"Checking the folder.\n","duration_seconds":0.006910519,"usage":{"input_tokens":600,"output_tokens":30,"thinking_tokens":10,"cache_read_tokens":400,"total_tokens":630}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo hello-from-tool \u0026\u0026 sleep 3"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":3.01761775,"tool_info":{"name":"run_command","parameters":{"CommandLine":"echo hello-from-tool \u0026\u0026 sleep 3"},"output":"Command exited with code 0.\n\nCommand output:\nhello-from-tool\r\n"}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Now reading the file.\n","duration_seconds":0.001930369,"usage":{"input_tokens":600,"output_tokens":30,"thinking_tokens":10,"cache_read_tokens":400,"total_tokens":630}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":4,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/tmp/w/AGENTS.md"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":4,"state":"DONE","step_type":"tool","tool_name":"read_file","duration_seconds":0.003555864,"tool_info":{"name":"read_file","parameters":{"Path":"/tmp/w/AGENTS.md"},"output":"1 lines, 19 bytes"}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","step_index":5,"state":"DONE","step_type":"agent_response","text_delta":"All done: hello-from-tool.\n","duration_seconds":0.00678027,"usage":{"input_tokens":600,"output_tokens":30,"thinking_tokens":10,"cache_read_tokens":400,"total_tokens":630}}}`,
	`{"event":"result","result":{"conversation_id":"88342547-85d7-4461-8f6d-89890cf60034","status":"SUCCESS","response":"Checking the folder.\nNow reading the file.\nAll done: hello-from-tool.\n","duration_seconds":3.059647449,"num_turns":1,"usage":{"input_tokens":1800,"output_tokens":90,"thinking_tokens":30,"cache_read_tokens":1200,"total_tokens":1890}}}`,
}

func TestAntigravityStreamDecoderCapturedToolTurn(t *testing.T) {
	var out, tail, diagnostic bytes.Buffer
	d := newAntigravityStreamDecoder(&out, &tail, "/tmp/w", "")
	d.diagnostic = &diagnostic
	d.identity = announceInto(&out)
	rec := &activityRecorder{}
	d.setActivity(rec)
	writeSplit(t, d, strings.Join(capturedAntigravityToolTurn, "\n")+"\n")
	d.flush()

	// The watchdog sees each tool open and close under its step index, between the reply's steps.
	if want := []string{"bootstrap", "progress", "tool_start:2", "tool_end:2", "progress", "tool_start:4", "tool_end:4", "progress", "terminal"}; !slices.Equal(rec.events, want) {
		t.Errorf("activity = %v, want %v", rec.events, want)
	}
	o := stripANSISequences(out.String())
	for _, want := range []string{
		"identity[gemini-3.8-flash]", // no model was selected: the stream names the one agy ran
		"✦ Checking the folder.",
		"⚙ echo hello-from-tool && sleep 3",
		"✦ Now reading the file.",
		"▸ AGENTS.md",
		"✦ All done: hello-from-tool.",
		"· 3s · ",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("rendered output missing %q\n--- got ---\n%s", want, o)
		}
	}
	for _, unwanted := range []string{"user_input", "· tool", "· agent_response", "Command exited", "1 lines, 19 bytes", "✗"} {
		if strings.Contains(o, unwanted) {
			t.Errorf("rendered output shows %q\n--- got ---\n%s", unwanted, o)
		}
	}
	if strings.Count(o, "✦") != 3 {
		t.Errorf("each finished reply step is one narration line:\n%s", o)
	}

	last := d.lastIterResult()
	if last == nil {
		t.Fatal("no result captured")
	}
	if last.SessionID != "88342547-85d7-4461-8f6d-89890cf60034" || last.Turns != 1 || last.DurationMS != 3059 ||
		last.InTok != 3000 || last.OutTok != 90 {
		t.Errorf("result = %+v, want session from init, 1 turn, 3059 ms, 1800 fresh + 1200 cached input and 90 output", last)
	}
	for name, got := range map[string]*int{"fresh": last.FreshInTok, "cache read": last.CacheReadTok, "output": last.ReportedOutTok, "duration": last.ReportedDurationMS} {
		want := map[string]int{"fresh": 1800, "cache read": 1200, "output": 90, "duration": 3059}[name]
		if got == nil || *got != want {
			t.Errorf("reported %s = %v, want %d", name, got, want)
		}
	}
	if last.CacheWriteTok != nil {
		t.Errorf("agy reports no cache writes, got %d", *last.CacheWriteTok)
	}
	if last.BlindWaitSeconds != fixedSleepSeconds("echo hello-from-tool && sleep 3") {
		t.Errorf("blind wait = %d, want the command's fixed sleep", last.BlindWaitSeconds)
	}
	if got := d.streamOutcome(); got != streamSucceeded {
		t.Fatalf("stream outcome = %d, want succeeded", got)
	}
	tl := tail.String()
	for _, want := range []string{"Checking the folder.", "Now reading the file.", "All done: hello-from-tool."} {
		if !strings.Contains(tl, want) {
			t.Errorf("tail missing %q: %q", want, tl)
		}
	}
	if strings.Contains(tl, "Command exited") || strings.Contains(tl, "AGENTS.md") || diagnostic.Len() != 0 {
		t.Errorf("tool activity leaked into tail %q or diagnostic %q", tl, diagnostic.String())
	}
}

// A selected model is the identity; a delta still streaming is held until the step finishes.
func TestAntigravityStreamDecoderSelectedModelAndStreamingReply(t *testing.T) {
	var out, tail bytes.Buffer
	d := newAntigravityStreamDecoder(&out, &tail, "/repo", "gemini-3.1-pro")
	d.identity = announceInto(&out)
	rec := &activityRecorder{}
	d.setActivity(rec)
	lines := []string{
		`{"event":"init","conversation_id":"not-a-uuid","init":{"model":"gemini-3.8-flash"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"hi"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":" there"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response"}}`,
		`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"grep_search","tool_info":{"parameters":{"toolSummary":"find callers"}}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"future_step"}}`,
		`{"event":"future_event"}`,
		`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":12,"output_tokens":3}}}`,
		`not valid json`,
	}
	_, _ = d.Write([]byte(strings.Join(lines, "\n") + "\n"))
	d.flush()
	o := stripANSISequences(out.String())
	for _, want := range []string{"identity[gemini-3.1-pro]", "✦ hi there", "· grep_search find callers", "· future_step", "· future_event", "not valid json"} {
		if !strings.Contains(o, want) {
			t.Errorf("rendered output missing %q\n--- got ---\n%s", want, o)
		}
	}
	if strings.Count(o, "✦") != 1 {
		t.Errorf("deltas of one step should coalesce to one line:\n%s", o)
	}
	// A tool step with no index is shown, but its end could never arrive under it: it opens nothing.
	if want := []string{"bootstrap", "progress", "progress", "terminal"}; !slices.Equal(rec.events, want) {
		t.Errorf("activity = %v, want %v", rec.events, want)
	}
	if last := d.lastIterResult(); last == nil || last.SessionID != "" || last.InTok != 12 || last.DurationMS != 0 || *last.CacheReadTok != 0 {
		t.Errorf("result = %+v, want no session from an invalid id and 12 input", last)
	}
}

// A tool step that ends in ERROR is a failure line, and the turn can still succeed.
func TestAntigravityStreamDecoderToolErrorCanRecover(t *testing.T) {
	var out, tail bytes.Buffer
	d := newAntigravityStreamDecoder(&out, &tail, "/repo", "m")
	rec := &activityRecorder{}
	d.setActivity(rec)
	lines := []string{
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"parameters":{"Path":"/repo/README.md"}}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"ERROR","step_type":"tool","tool_name":"read_file","tool_info":{"parameters":{"Path":"/repo/README.md"},"output":"permission denied\nmore"}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"write_file","tool_info":{"parameters":{"Path":"/repo/a.go"}}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"write_file"}}`,
		`{"event":"result","result":{"status":"SUCCESS","duration_seconds":1.5,"usage":{"input_tokens":12,"output_tokens":3}}}`,
	}
	_, _ = d.Write([]byte(strings.Join(lines, "\n") + "\n"))
	d.flush()
	o := stripANSISequences(out.String())
	for _, want := range []string{"▸ README.md", "  ✗ read_file README.md: permission denied", "✎ a.go", "· 2s · 12 input / 3 output"} {
		if !strings.Contains(o, want) {
			t.Errorf("rendered output missing %q:\n%s", want, o)
		}
	}
	if strings.Contains(o, "more") || strings.Count(o, "✗") != 1 {
		t.Errorf("only the failed step's first output line is shown, once:\n%s", o)
	}
	if strings.Contains(tail.String(), "permission denied") {
		t.Errorf("tool failure leaked into tail: %q", tail.String())
	}
	if want := []string{"tool_start:2", "tool_end:2", "tool_start:3", "tool_end:3", "terminal"}; !slices.Equal(rec.events, want) {
		t.Errorf("activity = %v, want %v", rec.events, want)
	}
	if got := d.streamOutcome(); got != streamSucceeded {
		t.Fatalf("recovered tool failure stream outcome = %d, want succeeded", got)
	}
}

// A result whose status is not SUCCESS fails the stream, with agy's error — or its status — as the
// terminal diagnostic, even when agy exits 0.
func TestAntigravityStreamDecoderErrorResultFails(t *testing.T) {
	for _, tc := range []struct{ name, line, want string }{
		{"with error", `{"event":"result","result":{"status":"ERROR","error":"quota exhausted","duration_seconds":1.5,"usage":{"input_tokens":12,"output_tokens":3}}}`, "quota exhausted"},
		{"status only", `{"event":"result","result":{"status":"CANCELLED","usage":{}}}`, "CANCELLED"},
		{"blank error", `{"event":"result","result":{"status":"ERROR","error":"  "}}`, "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, tail, diagnostic bytes.Buffer
			d := newAntigravityStreamDecoder(&out, &tail, "/repo", "m")
			d.diagnostic = &diagnostic
			_, _ = d.Write([]byte(tc.line + "\n"))
			d.flush()
			if got := d.streamOutcome(); got != streamFailed {
				t.Fatalf("stream outcome = %d, want failed", got)
			}
			if o := stripANSISequences(out.String()); !strings.Contains(o, "✗ "+tc.want) {
				t.Errorf("rendered output missing the failure %q: %q", tc.want, o)
			}
			if !strings.Contains(tail.String(), tc.want) || !strings.Contains(diagnostic.String(), tc.want) {
				t.Errorf("failure missing from tail %q or diagnostic %q", tail.String(), diagnostic.String())
			}
			if err := validateProviderStream(0, nil, d.streamOutcome()); err == nil {
				t.Fatal("an exit-0 failed result was accepted as a successful provider stream")
			}
		})
	}
	// The run's error step is not its own failure: the result that follows carries it.
	var out, tail bytes.Buffer
	d := newAntigravityStreamDecoder(&out, &tail, "/repo", "m")
	_, _ = d.Write([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"error_message"}}` + "\n"))
	d.flush()
	if got := d.streamOutcome(); got != streamIncomplete || out.Len() != 0 {
		t.Fatalf("an error step alone = outcome %d, output %q; want incomplete and silent", got, out.String())
	}
}

// agy calls MCP tools through call_mcp_tool, a role through run_command, and revises its plan with
// update_steps. The stream names the real MCP tool, shows a role call as Claude's stream does, and
// hides the plan. The MCP event is the shape agy 1.5.24 sent in a loop on 2026-12-05.
func TestAntigravityStreamDecoderNamesMCPAndRoleCalls(t *testing.T) {
	var out, tail bytes.Buffer
	d := newAntigravityStreamDecoder(&out, &tail, "/tmp/w", "")
	rec := &activityRecorder{}
	d.setActivity(rec)
	const conversation = `"conversation_id":"d350b49c-47a7-4fd6-8ad1-8d40d147f7d0"`
	writeSplit(t, d, strings.Join([]string{
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":9,"state":"ACTIVE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{"id":"2026-12-05-add-tin-txt"},"ServerName":"coop-tasks","ToolName":"tasks_get"}}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":9,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","duration_seconds":1.01,"tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{"id":"2026-12-05-add-tin-txt"},"ServerName":"coop-tasks","ToolName":"tasks_get"},"output":"{}"}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":10,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"toolSummary":"step 2 of 4"}}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":10,"state":"DONE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"toolSummary":"step 2 of 4"}}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":11,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"coop-consult critic --fresh \"review the plan\""}}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":11,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"coop-consult critic --fresh \"review the plan\""},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":12,"state":"ACTIVE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{},"ServerName":"coop-tasks","ToolName":"tasks_complete"}}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":12,"state":"ERROR","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{},"ServerName":"coop-tasks","ToolName":"tasks_complete"},"output":"missing required fields: id"}}}`,
		`{"event":"step_update","step_update":{` + conversation + `,"step_index":13,"state":"DONE","step_type":"system_message"}}`,
	}, "\n")+"\n")
	d.flush()

	o := stripANSISequences(out.String())
	for _, want := range []string{"⚙ coop-tasks/tasks_get", "☎ consult → critic", "coop-tasks/tasks_complete", "missing required fields: id"} {
		if !strings.Contains(o, want) {
			t.Errorf("rendered output missing %q\n--- got ---\n%s", want, o)
		}
	}
	for _, unwanted := range []string{"call_mcp_tool", "update_steps", "step 2 of 4", "system_message"} {
		if strings.Contains(o, unwanted) {
			t.Errorf("rendered output shows %q\n--- got ---\n%s", unwanted, o)
		}
	}
	// The hidden plan step still opens and closes for the watchdog.
	if want := []string{"tool_start:9", "tool_end:9", "tool_start:10", "tool_end:10", "tool_start:11", "tool_end:11", "tool_start:12", "tool_end:12"}; !slices.Equal(rec.events, want) {
		t.Errorf("activity = %v, want %v", rec.events, want)
	}
}
