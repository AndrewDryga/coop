package loop

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestRenderedProviderTextIsSanitizedAndCopiesStayPlain(t *testing.T) {
	var terminal, copied, tail bytes.Buffer
	d := newStreamDecoder(&terminal, &tail, "/workspace")
	d.setRender(ui.Colored(), &copied)
	_, _ = d.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"safe \u001b[31mred\u001b[0m\nINJECT"}]}}` + "\n"))

	plainTerminal := strings.Join(diagnosticLines(terminal.String()), "\n") + "\n"
	if copied.String() != plainTerminal || strings.Contains(copied.String(), "\x1b") {
		t.Fatalf("plain rendered copy = %q, colored terminal = %q", copied.String(), terminal.String())
	}
	if strings.Contains(plainTerminal, "\nINJECT") || !strings.Contains(plainTerminal, "✦ safe red") || !strings.Contains(plainTerminal, "✦ INJECT") {
		t.Fatalf("provider controls reached rendered output unsafely: %q", plainTerminal)
	}
	if !strings.Contains(terminal.String(), "\x1b[35m✦") {
		t.Fatalf("terminal rendering lost destination-aware agent color: %q", terminal.String())
	}
	if !strings.Contains(tail.String(), "\x1b[31mred") {
		t.Fatalf("classification/review tail was unexpectedly rewritten: %q", tail.String())
	}
}

// announceInto stands in for the loop's identity announcer: it writes each model the decoder
// reports into w, in stream order, so a test sees when and with what the announcer ran.
func announceInto(w io.Writer) func(string) {
	return func(model string) { _, _ = io.WriteString(w, "identity["+model+"]\n") }
}

func TestStreamDecoder(t *testing.T) {
	// Representative events from a real `claude -p --output-format stream-json --verbose` run.
	lines := []string{
		`{"type":"system","subtype":"init","model":"claude-opus-4-8"}`,
		`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1781877000,"rateLimitType":"five_hour"}}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"secret reasoning"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"echo hi","description":"x"}}]}}`,
		`{"type":"user","message":{"content":[{"tool_use_id":"t1","type":"tool_result","content":"429 too many requests","is_error":false}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"working on task 9"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Edit","input":{"file_path":".agent/tasks/10_in_progress/2026-06-26-egress/task.md"}}]}}`,
		`{"type":"user","message":{"content":[{"tool_use_id":"t2","type":"tool_result","content":"could not find string to replace","is_error":true}]}}`,
		`not valid json`,
		`{"type":"result","subtype":"success","is_error":false,"num_turns":2,"duration_ms":8269,"total_cost_usd":0.1117,"result":"done"}`,
	}
	var out, tail, diagnostic bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.diagnostic = &diagnostic
	d.identity = announceInto(&out)
	// Feed in two chunks split mid-line to exercise the partial-line buffer.
	blob := strings.Join(lines, "\n") + "\n"
	cut := len(blob) / 2
	_, _ = d.Write([]byte(blob[:cut]))
	_, _ = d.Write([]byte(blob[cut:]))
	d.flush()

	o := out.String()
	for _, want := range []string{"identity[claude-opus-4-8]", "⚙ Bash", "echo hi", "✦ working on task 9", "✎ task egress", "✗", "could not find string", "· 2 turns", "$0.11", "not valid json"} {
		if !strings.Contains(o, want) {
			t.Errorf("rendered output missing %q\n--- got ---\n%s", want, o)
		}
	}
	// Events are decoded, not dumped as raw JSON; thinking is hidden.
	if strings.Contains(o, `"type":"assistant"`) {
		t.Errorf("raw JSON leaked into output:\n%s", o)
	}
	if strings.Contains(o, "secret reasoning") {
		t.Errorf("thinking should be hidden:\n%s", o)
	}

	tl := tail.String()
	// Assistant text and the final result reach the limit-detection tail...
	for _, want := range []string{"working on task 9", "done"} {
		if !strings.Contains(tl, want) {
			t.Errorf("tail missing %q\n--- tail ---\n%s", want, tl)
		}
	}
	// ...but tool output does NOT — otherwise a tool printing "429" would false-trip the
	// rate-limit detector.
	if strings.Contains(tl, "429") {
		t.Errorf("tool output leaked into limit-detection tail:\n%s", tl)
	}
}

// Claude's result event repeats the last assistant text. Both reached the tail, so every review
// receipt looked like an earlier one and was refused, whatever the reviewer wrote: a Haiku review
// with a blank line before the receipt was refused with a perfect-looking tail (QA, 2026-11-06).
func TestStreamDecoderKeepsOneCopyOfTheFinalMessage(t *testing.T) {
	const receipt = "REVIEW COMPLETE — PASS — reopened: none"
	stream := func(blocks []string, result string) string {
		var lines []string
		for _, block := range blocks {
			text, _ := json.Marshal(block)
			lines = append(lines, `{"type":"assistant","message":{"content":[{"type":"text","text":`+string(text)+`}]}}`)
		}
		text, _ := json.Marshal(result)
		return strings.Join(append(lines, `{"type":"result","subtype":"success","is_error":false,"num_turns":3,"duration_ms":9,"result":`+string(text)+`}`), "\n") + "\n"
	}
	decode := func(events string) string {
		var out, tail bytes.Buffer
		d := newStreamDecoder(&out, &tail, "")
		_, _ = d.Write([]byte(events))
		d.flush()
		return tail.String()
	}

	t.Run("a blank line before the receipt", func(t *testing.T) {
		final := "AUDIT EVIDENCE — task-a — gate: not applicable (QA scratch work) — findings: none\n\n" + receipt
		got := decode(stream([]string{"I'll review the task.", final}, final))
		if count := strings.Count(got, receipt); count != 1 {
			t.Fatalf("the tail holds the receipt %d times, want once:\n%s", count, got)
		}
		if _, err := candidateReviewVerdict([]string{"task-a"}, got); err != nil {
			t.Fatalf("the reviewer's own envelope was refused: %v\n%s", err, got)
		}
	})

	t.Run("a result that says something new still reaches the tail", func(t *testing.T) {
		got := decode(stream([]string{"working"}, "You've hit your limit · resets 3pm"))
		if !strings.Contains(got, "working") || !strings.Contains(got, "You've hit your limit") {
			t.Fatalf("tail = %q, want the assistant text and the different result", got)
		}
	})

	t.Run("a reviewer's own early receipt is still refused", func(t *testing.T) {
		final := "AUDIT EVIDENCE — task-a — gate: make check — findings: none\n" + receipt
		got := decode(stream([]string{receipt, final}, final))
		if _, err := candidateReviewVerdict([]string{"task-a"}, got); err == nil || !strings.Contains(err.Error(), "an earlier line also contains") {
			t.Fatalf("an earlier receipt written by the reviewer = %v, want the earlier-line refusal\n%s", err, got)
		}
	})
}

func TestNDJSONDecoderBoundsAndReportsStreamProblems(t *testing.T) {
	for _, tc := range []struct {
		name      string
		write     []byte
		malformed bool
	}{
		{name: "truncated json", write: []byte(`{"type":"result"`), malformed: true},
		{name: "malformed json", write: []byte("{not-json}\n"), malformed: true},
		{name: "oversized event", write: bytes.Repeat([]byte("x"), maxProviderEventBytes+1)},
		{name: "oversized plain line", write: append(bytes.Repeat([]byte("x"), maxStreamEventBytes+1), '\n')},
		{name: "oversized malformed json", write: append(append([]byte("{"), bytes.Repeat([]byte("x"), maxStreamEventBytes)...), '\n'), malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, tail bytes.Buffer
			events := 0
			d := newNDJSONDecoder(&out, &tail, func(json.RawMessage) { events++ })
			if _, err := d.Write(tc.write); err != nil {
				t.Fatal(err)
			}
			d.flush()
			if d.malformed != tc.malformed || events != 0 || !strings.Contains(tail.String(), "provider stream event") {
				t.Fatalf("decoder malformed/events/tail = %v/%d/%q, want malformed %v", d.malformed, events, tail.String(), tc.malformed)
			}
			if len(d.buf) != 0 {
				t.Fatalf("decoder retained %d buffered bytes", len(d.buf))
			}
			if out.Len() > 256 || tail.Len() > 256 {
				t.Fatalf("a dropped line printed %d bytes and kept %d", out.Len(), tail.Len())
			}
		})
	}
	// A JSON value that is no event reaches the same raw output through each provider's decoder.
	for name, open := range map[string]func(out, tail io.Writer) iterationStreamDecoder{
		"claude": func(out, tail io.Writer) iterationStreamDecoder { return newStreamDecoder(out, tail, "") },
		"codex":  func(out, tail io.Writer) iterationStreamDecoder { return newCodexStreamDecoder(out, tail, "", "m") },
		"grok":   func(out, tail io.Writer) iterationStreamDecoder { return newGrokStreamDecoder(out, tail, "", "m") },
		"antigravity": func(out, tail io.Writer) iterationStreamDecoder {
			return newAntigravityStreamDecoder(out, tail, "", "m")
		},
	} {
		for kind, quote := range map[string]string{"plain line": "", "JSON string": `"`} {
			var out, tail bytes.Buffer
			d := open(&out, &tail)
			_, _ = io.WriteString(d, quote+strings.Repeat("x", maxStreamEventBytes+1)+quote+"\n")
			d.flush()
			if !strings.Contains(out.String(), oversizedEvent) || out.Len() > 256 || tail.Len() > 256 {
				t.Errorf("%s: oversized %s printed %d bytes and kept %d, want only the size notice", name, kind, out.Len(), tail.Len())
			}
		}
	}

	var successOut, successTail bytes.Buffer
	success := newStreamDecoder(&successOut, &successTail, "")
	_, _ = success.Write(bytes.Repeat([]byte("x"), maxProviderEventBytes+1))
	_, _ = success.Write([]byte("\n" + `{"type":"result","subtype":"success","num_turns":1,"duration_ms":1,"total_cost_usd":0.01}` + "\n"))
	success.flush()
	if got := success.streamOutcome(); got != streamSucceeded {
		t.Fatalf("valid terminal result after oversized event = %d, want succeeded", got)
	}

	var out, tail bytes.Buffer
	d := newNDJSONDecoder(&out, &tail, func(json.RawMessage) {})
	if _, err := d.Write([]byte("ordinary provider diagnostic\n")); err != nil {
		t.Fatal(err)
	}
	if d.malformed || !strings.Contains(tail.String(), "ordinary provider diagnostic") {
		t.Fatalf("plain diagnostic malformed/tail = %v/%q", d.malformed, tail.String())
	}
}

func TestBoundedNarration(t *testing.T) {
	var narration boundedNarration
	narration.WriteString(strings.Repeat("x", maxStreamNarrationBytes+1024))
	got := narration.Take()
	if len(got) > maxStreamNarrationBytes+len(" [truncated]") || !strings.HasSuffix(got, " [truncated]") {
		t.Fatalf("bounded narration length/suffix = %d/%q", len(got), got[len(got)-32:])
	}
	if got := narration.Take(); got != "" {
		t.Fatalf("bounded narration did not reset: %q", got)
	}
}

// A result event with a usage block labels input/output tokens on the closing line and captures the
// cost/turns/token tally on the decoder for the loop's telemetry; a result WITHOUT usage still
// renders cost/turns and captures those with zero tokens (no crash, no usage pair on the line).
func TestStreamDecoderResultUsage(t *testing.T) {
	var out, tail, diagnostic bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.diagnostic = &diagnostic
	// input 4243 + cache_creation 3630 + cache_read 15197 = 23070 in; 698 out.
	_, _ = d.Write([]byte(`{"type":"result","subtype":"success","num_turns":5,"duration_ms":1000,"total_cost_usd":1.23,"usage":{"input_tokens":4243,"cache_creation_input_tokens":3630,"cache_read_input_tokens":15197,"output_tokens":698}}` + "\n"))
	d.flush()
	o := out.String()
	for _, want := range []string{"· 5 turns", "$1.23", "23.1k input / 698 output"} {
		if !strings.Contains(o, want) {
			t.Errorf("result line missing %q: %q", want, o)
		}
	}
	if d.last == nil {
		t.Fatal("decoder did not capture the result tally")
	}
	if d.last.CostUSD != 1.23 || d.last.Turns != 5 || d.last.InTok != 23070 || d.last.OutTok != 698 {
		t.Errorf("captured tally = %+v, want cost 1.23 turns 5 in 23070 out 698", d.last)
	}

	// No usage block: cost/turns still captured, tokens zero, and the line omits the usage pair.
	var out2, tail2 bytes.Buffer
	d2 := newStreamDecoder(&out2, &tail2, "")
	_, _ = d2.Write([]byte(`{"type":"result","subtype":"success","num_turns":2,"duration_ms":500,"total_cost_usd":0.05}` + "\n"))
	d2.flush()
	if strings.Contains(out2.String(), " input / ") || strings.Contains(out2.String(), " output") {
		t.Errorf("a no-usage result should omit tokens: %q", out2.String())
	}
	if d2.last == nil || d2.last.CostUSD != 0.05 || d2.last.InTok != 0 {
		t.Errorf("no-usage tally = %+v, want cost 0.05 in 0", d2.last)
	}
}

func TestTokenUsageLabelsBothSides(t *testing.T) {
	if got := tokenUsage(1_234_567, 45_001); got != "1.2M input / 45.0k output" {
		t.Errorf("tokenUsage = %q", got)
	}
}

// The init event hands the reported model id to the identity announcer verbatim, suffix and all:
// the `[1m]` 1M-context tier reads like an ANSI bold code but is literal text.
func TestStreamDecoderAnnouncesTheReportedModelVerbatim(t *testing.T) {
	var out, tail bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.identity = announceInto(&out)
	_, _ = d.Write([]byte(`{"type":"system","subtype":"init","model":"claude-opus-4-8[1m]"}` + "\n"))
	if got := out.String(); got != "identity[claude-opus-4-8[1m]]\n" {
		t.Errorf("init announced %q, want the reported model once and no line of its own", got)
	}
}

func TestLoopProviderIdentityUsesReportedModelAndDeduplicates(t *testing.T) {
	var out, tail, forkLog, renderedTrace bytes.Buffer
	announce := providerIdentityAnnouncer("claude", "opus", "", "personal", io.MultiWriter(&forkLog, &renderedTrace), nil)
	d := newIterationStreamDecoder("claude", &out, &tail, nil, "", "opus", announce)
	got := captureStderr(t, func() {
		_, _ = d.Write([]byte(`{"type":"system","subtype":"init","model":"claude-\u001b[31mopus-5"}` + "\n"))
		_, _ = d.Write([]byte(`{"type":"system","subtype":"init","model":"claude-\u001b[31mopus-5"}` + "\n"))
	})
	if got != "\nStarting claude:claude-opus-5@personal\n" {
		t.Fatalf("loop identity = %q", got)
	}
	if strings.Contains(out.String(), "· using") {
		t.Fatalf("loop decoder retained duplicate model narration: %q", out.String())
	}
	for label, captured := range map[string]string{"fork log": forkLog.String(), "rendered trace": renderedTrace.String()} {
		if captured != "\nStarting claude:claude-opus-5@personal\n" || strings.Contains(captured, "\x1b") {
			t.Fatalf("%s identity = %q, want one plain captured heading", label, captured)
		}
	}
}

func TestLoopProviderIdentityUsesSelectedTargetUntilAReportedModelArrives(t *testing.T) {
	var out, tail bytes.Buffer
	d := newIterationStreamDecoder("claude", &out, &tail, nil, "", "opus",
		providerIdentityAnnouncer("claude", "opus", "high", "personal", nil, nil))
	got := captureStderr(t, func() {
		_, _ = d.Write([]byte(`{"type":"system","subtype":"init"}` + "\n"))
		_, _ = d.Write([]byte(`{"type":"system","subtype":"init","model":"claude-opus-5"}` + "\n"))
	})
	if got != "\nStarting claude:opus/high@personal\n\nStarting claude:claude-opus-5/high@personal\n" {
		t.Fatalf("missing-model identity = %q", got)
	}
	if strings.Contains(out.String(), "· using") {
		t.Fatalf("a missing reported model retained duplicate narration: %q", out.String())
	}
}

func TestLoopProviderIdentityWrapsBeforeWritingLiveHistory(t *testing.T) {
	const width = 28
	model := "claude-" + strings.Repeat("very-long-model", 3) + "[1m]"
	var captured bytes.Buffer
	announce := providerIdentityAnnouncer("claude", "", "high", "personal", &captured, func() int { return width })
	got := captureStderr(t, func() { announce(model + "\x1b[31m") })
	for _, output := range []string{got, captured.String()} {
		for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
			if strings.Contains(line, "\x1b") || len([]rune(line)) > width-1 {
				t.Fatalf("wrapped identity retained controls or exceeded the live width: %q", output)
			}
		}
		joined := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(output), "\n", ""), "  ", "")
		if !strings.Contains(joined, model) {
			t.Fatalf("wrapped identity corrupted the canonical model: %q", output)
		}
	}
}

func TestStreamDecoderRateLimit(t *testing.T) {
	now := time.Now()
	// A blocking rate_limit_event is translated into the text ladder.DetectLimit understands, with the
	// reset epoch, so the loop waits until then instead of failing the run.
	var out, tail, diagnostic bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.diagnostic = &diagnostic
	_, _ = d.Write([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1781877000,"rateLimitType":"five_hour"}}` + "\n"))
	if !strings.Contains(tail.String(), "usage limit reached|1781877000") {
		t.Fatalf("blocking limit not written to tail: %q", tail.String())
	}
	if hint := ladder.DetectLimit(tail.String(), now); !hint.Limited || !hint.ResetAt.Equal(time.Unix(1781877000, 0)) {
		t.Errorf("ladder.DetectLimit on translated notice = %+v, want limited at 1781877000", hint)
	}
	if !strings.Contains(out.String(), "rate limited") {
		t.Errorf("blocking limit should render to the user: %q", out.String())
	}
	if !strings.Contains(diagnostic.String(), "usage limit reached|1781877000") {
		t.Fatalf("blocking limit not written to terminal diagnostics: %q", diagnostic.String())
	}

	// Once the structured event owns the visible notice, Claude's assistant and result echoes
	// stay in the detector tail without printing the same limit two more times.
	_, _ = d.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"YOU'VE HIT YOUR WEEKLY LIMIT · resets Jul 16, 2pm"}]}}` + "\n"))
	_, _ = d.Write([]byte(`{"type":"result","subtype":"error","is_error":true,"result":"Claude AI usage LIMIT reached"}` + "\n"))
	if got := strings.Count(strings.ToLower(out.String()), "limit"); got != 1 {
		t.Errorf("structured limit plus text echoes rendered %d limit lines, want 1:\n%s", got, out.String())
	}
	for _, want := range []string{"YOU'VE HIT YOUR WEEKLY LIMIT", "Claude AI usage LIMIT reached"} {
		if !strings.Contains(tail.String(), want) {
			t.Errorf("suppressed display text missing from detector tail: want %q in %q", want, tail.String())
		}
	}
	if strings.Contains(diagnostic.String(), "YOU'VE HIT YOUR WEEKLY LIMIT") || !strings.Contains(diagnostic.String(), "Claude AI usage LIMIT reached") {
		t.Errorf("terminal diagnostics mixed narration or lost the result error: %q", diagnostic.String())
	}

	// Without a structured event, text that merely discusses a limit remains visible in the
	// response tail but is not promoted into terminal diagnostics used for rotation.
	var textOut, textTail bytes.Buffer
	textDecoder := newStreamDecoder(&textOut, &textTail, "")
	var textDiagnostic bytes.Buffer
	textDecoder.diagnostic = &textDiagnostic
	_, _ = textDecoder.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"You've hit your weekly limit"}]}}` + "\n"))
	if !strings.Contains(textOut.String(), "You've hit your weekly limit") {
		t.Errorf("text-only limit should remain visible: %q", textOut.String())
	}
	if !strings.Contains(textTail.String(), "You've hit your weekly limit") {
		t.Errorf("text-only limit missing from response tail: %q", textTail.String())
	}
	if textDiagnostic.Len() != 0 {
		t.Errorf("assistant narration leaked into terminal diagnostics: %q", textDiagnostic.String())
	}

	// The structured flag is narrow: ordinary assistant text and result errors still render.
	var otherOut, otherTail bytes.Buffer
	otherDecoder := newStreamDecoder(&otherOut, &otherTail, "")
	_, _ = otherDecoder.Write([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour"}}` + "\n"))
	_, _ = otherDecoder.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"Saving diagnostic state"}]}}` + "\n"))
	_, _ = otherDecoder.Write([]byte(`{"type":"result","subtype":"error","is_error":true,"result":"network unavailable"}` + "\n"))
	for _, want := range []string{"Saving diagnostic state", "network unavailable"} {
		if !strings.Contains(otherOut.String(), want) {
			t.Errorf("unrelated output %q was suppressed:\n%s", want, otherOut.String())
		}
	}

	// A failed attempt still spent tokens: its result keeps the reported cost and usage for
	// telemetry, and the outcome stays failed.
	var failedOut, failedTail bytes.Buffer
	failed := newStreamDecoder(&failedOut, &failedTail, "")
	_, _ = failed.Write([]byte(`{"type":"result","subtype":"error","is_error":true,"result":"API Error: 500","num_turns":4,"total_cost_usd":0.42,"usage":{"input_tokens":100,"output_tokens":50}}` + "\n"))
	if last := failed.lastIterResult(); failed.streamOutcome() != streamFailed || last == nil || last.CostUSD != 0.42 || last.OutTok != 50 {
		t.Errorf("failed result = %v / %+v, want streamFailed with its cost and tokens", failed.streamOutcome(), last)
	}

	// Informational statuses every run emits must not trip the detector.
	for _, st := range []string{"allowed", "warning", "queued"} {
		var o, tl bytes.Buffer
		nd := newStreamDecoder(&o, &tl, "")
		_, _ = nd.Write([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"` + st + `","resetsAt":1781877000,"rateLimitType":"five_hour"}}` + "\n"))
		if ladder.DetectLimit(tl.String(), now).Limited {
			t.Errorf("status %q should not trip the limit detector (tail=%q)", st, tl.String())
		}
	}
}

func TestClaudeTerminalCreditLimitPromotion(t *testing.T) {
	const notice = "You've reached your Fable 5 limit. Run /usage-credits to continue or switch models with /model."
	const uncontractedNotice = "You have reached your Fable 5 limit. Run /usage-credits to continue or switch models with /model."
	for _, direct := range []string{notice, uncontractedNotice} {
		if !agents.ClaudeCreditLimitNotice(direct) {
			t.Fatalf("direct Claude credit-limit notice not recognized: %q", direct)
		}
	}
	assistantEvent := func(text string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return append(raw, '\n')
	}

	var out, tail, diagnostic bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.diagnostic = &diagnostic
	_, _ = d.Write(assistantEvent(notice))
	d.flush()
	outcome := d.streamOutcome()
	if outcome != streamIncomplete {
		t.Fatalf("assistant-only stream outcome = %d, want incomplete", outcome)
	}
	d.promoteTerminalLimitDiagnostic(23, outcome)
	classification := classifyIteration("claude", 23, nil, diagnostic.String(), outcome, time.Now())
	if classification.outcome != "rate_limit" || !classification.limit.Limited {
		t.Fatalf("terminal credit-limit classification = %+v, diagnostic %q", classification, diagnostic.String())
	}
	visible := strings.Join(strings.Fields(out.String()), " ")
	if !strings.Contains(tail.String(), notice) || !strings.Contains(visible, notice) {
		t.Fatalf("terminal credit-limit notice was not preserved for display/response: out=%q tail=%q", out.String(), tail.String())
	}

	for _, tc := range []struct {
		name    string
		text    string
		code    int
		outcome providerStreamOutcome
		shown   bool
	}{
		{
			name:    "successful exact prose",
			text:    notice,
			code:    0,
			outcome: streamIncomplete,
		},
		{
			name:    "discussion mentioning commands",
			text:    "Document how Fable limits and /usage-credits interact with /model.",
			code:    23,
			outcome: streamIncomplete,
		},
		{
			name:    "quoted notice",
			text:    "The reply \"" + notice + "\" must rotate to the next target.",
			code:    23,
			outcome: streamIncomplete,
		},
		{
			name:    "explicit terminal error owns diagnostics",
			text:    notice,
			code:    23,
			outcome: streamFailed,
		},
		{
			name:    "structured limit owns diagnostics",
			text:    notice,
			code:    23,
			outcome: streamIncomplete,
			shown:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, tail, diagnostic bytes.Buffer
			d := newStreamDecoder(&out, &tail, "")
			d.diagnostic = &diagnostic
			d.limitShown = tc.shown
			_, _ = d.Write(assistantEvent(tc.text))
			d.flush()
			d.promoteTerminalLimitDiagnostic(tc.code, tc.outcome)
			if diagnostic.Len() != 0 {
				t.Fatalf("non-authoritative assistant prose became diagnostic: %q", diagnostic.String())
			}
		})
	}
}

func TestClaudeStructuredAssistantRateLimit(t *testing.T) {
	const notice = "You have reached your Fable 5 limit. Run /usage-credits to continue or switch models with /model."
	events := []map[string]any{
		{
			"type":  "assistant",
			"error": "rate_limit",
			"message": map[string]any{
				"content": []map[string]any{{"type": "text", "text": notice}},
			},
		},
		{
			"type":     "result",
			"subtype":  "success",
			"is_error": true,
			"result":   notice,
		},
	}

	var out, tail, diagnostic bytes.Buffer
	d := newStreamDecoder(&out, &tail, "")
	d.diagnostic = &diagnostic
	for _, event := range events {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = d.Write(append(raw, '\n'))
	}
	d.flush()
	outcome := d.streamOutcome()
	if outcome != streamFailed {
		t.Fatalf("structured rate-limit stream outcome = %d, want failed", outcome)
	}
	d.promoteTerminalLimitDiagnostic(1, outcome)
	classification := classifyIteration("claude", 1, nil, diagnostic.String(), outcome, time.Now())
	if classification.outcome != "rate_limit" || !classification.limit.Limited {
		t.Fatalf("structured rate-limit classification = %+v, diagnostic %q", classification, diagnostic.String())
	}
}

func TestStreamDecoderModel(t *testing.T) {
	// The init event names the running model — rendered once, so a loop iteration shows
	// what's actually working. It never reaches the rate-limit tail (it's not human text).
	cases := []struct {
		name, line, want string
	}{
		{"init with model", `{"type":"system","subtype":"init","model":"claude-opus-4-8"}`, "identity[claude-opus-4-8]"},
		{"init without model", `{"type":"system","subtype":"init"}`, "identity[]"}, // the announcer falls back to the selected model
		{"non-init system", `{"type":"system","subtype":"compact_boundary","model":"x"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, tail bytes.Buffer
			d := newStreamDecoder(&out, &tail, "")
			d.identity = announceInto(&out)
			_, _ = d.Write([]byte(c.line + "\n"))
			d.flush()
			if c.want == "" {
				if strings.TrimSpace(out.String()) != "" {
					t.Errorf("expected no output, got %q", out.String())
				}
			} else if !strings.Contains(out.String(), c.want) {
				t.Errorf("output %q missing %q", out.String(), c.want)
			}
			if tail.Len() != 0 {
				t.Errorf("system event leaked into rate-limit tail: %q", tail.String())
			}
		})
	}
}

func TestRepoRel(t *testing.T) {
	const root = "/home/u/proj"
	cases := []struct {
		name, root, path, wantRel string
		wantInside                bool
	}{
		{"inside, absolute", root, "/home/u/proj/internal/cli/streamjson.go", "internal/cli/streamjson.go", true},
		{"the repo root itself", root, "/home/u/proj", ".", true},
		{"outside, a sibling", root, "/home/u/other/secret.txt", "/home/u/other/secret.txt", false},
		{"outside, the parent", root, "/home/u", "/home/u", false},
		// A shared string prefix is NOT containment: /home/u/proj-x is outside /home/u/proj.
		{"outside, prefix-not-child", root, "/home/u/proj-x/f", "/home/u/proj-x/f", false},
		{"relative path left as-is", root, "internal/x.go", "internal/x.go", true},
		{"empty root disables", "", "/home/u/proj/x.go", "/home/u/proj/x.go", true},
		{"empty path", root, "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rel, inside := repoRel(c.root, c.path)
			if rel != c.wantRel || inside != c.wantInside {
				t.Errorf("repoRel(%q, %q) = (%q, %v), want (%q, %v)", c.root, c.path, rel, inside, c.wantRel, c.wantInside)
			}
		})
	}
}

func TestRelativizeRoot(t *testing.T) {
	const root = "/home/u/proj"
	for _, tc := range []struct {
		name, root, command, want string
	}{
		{"one repo path", root, "ls /home/u/proj/.agent/tasks/", "ls .agent/tasks/"},
		{"multiple repo paths", root, "cat /home/u/proj/a /home/u/proj/internal/b", "cat a internal/b"},
		{"outside path", root, "cat /home/u/other/secret", "cat /home/u/other/secret"},
		{"sibling sharing prefix", root, "cat /home/u/proj-other/file", "cat /home/u/proj-other/file"},
		{"empty root disables", "", "ls /home/u/proj/.agent/tasks/", "ls /home/u/proj/.agent/tasks/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := relativizeRoot(tc.root, tc.command); got != tc.want {
				t.Errorf("relativizeRoot(%q, %q) = %q, want %q", tc.root, tc.command, got, tc.want)
			}
		})
	}

	input := []byte(`{"command":"cd /home/u/proj && cat /home/u/proj/a /home/u/proj/b\nignored"}`)
	var in toolInput
	_ = json.Unmarshal(input, &in)
	_, displayName, label, outside := toolDisplay(root, "Bash", in)
	if displayName != "Bash" || label != "cat a b" || outside {
		t.Errorf("toolDisplay(Bash) = (%q, %q, outside=%v), want (Bash, cat a b, false)", displayName, label, outside)
	}
}

func TestStreamDecoderDelegationTools(t *testing.T) {
	lines := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c","name":"Bash","input":{"command":"cd /workspace/repo && coop-consult critic --fresh \"review this\""}}]}}`,
		`{"type":"user","message":{"content":[{"tool_use_id":"c","type":"tool_result","content":"peer unavailable","is_error":true}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"d","name":"Bash","input":{"command":"coop-delegate fast <<'EOF'\nimplement it\nEOF"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Task","input":{"subagent_type":"deep-reasoner","description":"survey the acpproxy seam"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"b","name":"Bash","input":{"command":"ls /workspace/repo/.agent/tasks"}}]}}`,
	}
	var out, tail bytes.Buffer
	d := newStreamDecoder(&out, &tail, "/workspace/repo")
	_, _ = d.Write([]byte(strings.Join(lines, "\n") + "\n"))
	d.flush()
	o := out.String()
	for _, want := range []string{
		"☎ consult → critic",
		"✗ consult → critic: peer unavailable",
		"⇢ delegate → fast",
		"⌥ subagent → deep-reasoner: survey the acpproxy seam",
		"⚙ Bash ls .agent/tasks",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("delegation output missing %q:\n%s", want, o)
		}
	}
	for _, raw := range []string{"☎ Bash", "⇢ Bash", "⌥ Task"} {
		if strings.Contains(o, raw) {
			t.Errorf("semantic tool leaked raw name %q:\n%s", raw, o)
		}
	}

	if glyph, name, label, ok := consultDelegateDisplay("coop-consult --fresh thinker prompt"); !ok || glyph != "☎" || name != "consult" || label != "→ thinker" {
		t.Errorf("flags-before-role consult = (%q, %q, %q, %v)", glyph, name, label, ok)
	}
}

func TestStreamDecoderTaskLifecycleTools(t *testing.T) {
	const id = "2026-07-13-fix-loop-rendering"
	lines := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"claim","name":"Bash","input":{"command":"mv /workspace/repo/.agent/tasks/00_todo/` + id + ` /workspace/repo/.agent/tasks/10_in_progress/` + id + `"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"done","name":"Bash","input":{"command":"mv .agent/tasks/10_in_progress/` + id + ` .agent/tasks/99_done/` + id + `"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"block","name":"Bash","input":{"command":"mv '.agent/tasks/10_in_progress/` + id + `' '.agent/tasks/50_blocked/` + id + `'"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"unblock","name":"Bash","input":{"command":"mv .agent/tasks/50_blocked/` + id + ` .agent/tasks/00_todo/` + id + `"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"requeue","name":"Bash","input":{"command":"mv .agent/tasks/10_in_progress/` + id + ` .agent/tasks/00_todo/` + id + `"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"log","name":"Edit","input":{"file_path":"/workspace/repo/.agent/tasks/10_in_progress/` + id + `/log.md"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"queue","name":"Write","input":{"file_path":"/workspace/repo/.agent/tasks/00_todo/` + id + `/task.md"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"mkdir","name":"Bash","input":{"command":"mkdir -p /workspace/repo/.agent/tasks/00_todo/` + id + `"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"other-mv","name":"Bash","input":{"command":"mv /tmp/a /tmp/b"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"code","name":"Edit","input":{"file_path":"/workspace/repo/internal/cli/streamjson.go"}}]}}`,
	}
	var out, tail bytes.Buffer
	d := newStreamDecoder(&out, &tail, "/workspace/repo")
	_, _ = d.Write([]byte(strings.Join(lines, "\n") + "\n"))
	d.flush()
	o := out.String()
	for _, want := range []string{
		"⇢ claim fix-loop-rendering",
		"✓ done fix-loop-rendering",
		"⏸ block fix-loop-rendering",
		"↺ unblock fix-loop-rendering",
		"✎ log fix-loop-rendering",
		"＋ queue fix-loop-rendering",
		"· prepare fix-loop-rendering",
		"⚙ Bash mv /tmp/a /tmp/b",
		"✎ Edit internal/cli/streamjson.go",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("task lifecycle output missing %q:\n%s", want, o)
		}
	}
	if got := strings.Count(o, "＋ queue fix-loop-rendering"); got != 2 {
		t.Errorf("queue event count = %d, want transition + task.md write:\n%s", got, o)
	}
	for _, raw := range []string{"00_todo/" + id, "10_in_progress/" + id, "99_done/" + id} {
		if strings.Contains(o, raw) {
			t.Errorf("semantic task activity leaked raw path %q:\n%s", raw, o)
		}
	}
}

func TestTaskLifecycleDisplayRejectsNearMisses(t *testing.T) {
	const id = "2026-07-13-fix-loop-rendering"
	for _, command := range []string{
		"mv .agent/tasks/00_todo/" + id + "/artifacts/a .agent/tasks/10_in_progress/" + id + "/artifacts/a",
		"mv .agent/tasks/00_todo/" + id + " .agent/tasks/10_in_progress/2026-07-13-renamed-task",
		"mv /tmp/a /tmp/b",
	} {
		if _, _, _, ok := taskTransitionDisplay(command); ok {
			t.Errorf("taskTransitionDisplay(%q) classified a non-lifecycle move", command)
		}
	}
	for _, command := range []string{
		"mkdir -p .agent/tasks/00_todo/" + id + "/artifacts",
		"mkdir .agent/tasks/00_todo/" + id,
	} {
		if _, _, _, ok := taskMkdirDisplay(command); ok {
			t.Errorf("taskMkdirDisplay(%q) classified a non-setup mkdir", command)
		}
	}
}

func TestTaskFileDisplay(t *testing.T) {
	const base = ".agent/tasks/10_in_progress/2026-07-13-fix-loop-rendering/"
	for _, tc := range []struct {
		file, wantName string
	}{
		{"task.md", "task"},
		{"log.md", "log"},
		{"state.md", "state"},
		{"decision.md", "decision"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			glyph, name, label, ok := taskFileDisplay("Edit", base+tc.file)
			if !ok || glyph != "✎" || name != tc.wantName || label != "fix-loop-rendering" {
				t.Errorf("taskFileDisplay(%s) = (%q, %q, %q, %v)", tc.file, glyph, name, label, ok)
			}
		})
	}
	if _, _, _, ok := taskFileDisplay("Edit", "internal/cli/streamjson.go"); ok {
		t.Error("ordinary code edit classified as a task file")
	}
}

// With a repo root set, a file tool inside the tree shows a repo-relative path (no mount
// prefix, no flag); one that escapes it keeps its full path and is flagged with a ⚠.
func TestStreamDecoderRepoPaths(t *testing.T) {
	const root = "/home/u/proj"
	cases := []struct {
		name, event, want string
		warn              bool
	}{
		{
			"in-repo path is relativized, not flagged",
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"Edit","input":{"file_path":"/home/u/proj/internal/cli/streamjson.go"}}]}}`,
			"internal/cli/streamjson.go", false,
		},
		{
			"out-of-repo path keeps its full path and is flagged",
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"b","name":"Read","input":{"file_path":"/etc/passwd"}}]}}`,
			"/etc/passwd", true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, tail bytes.Buffer
			d := newStreamDecoder(&out, &tail, root)
			_, _ = d.Write([]byte(c.event + "\n"))
			d.flush()
			o := out.String()
			if !strings.Contains(o, c.want) {
				t.Errorf("rendered line missing %q:\n%s", c.want, o)
			}
			if got := strings.Contains(o, "⚠"); got != c.warn {
				t.Errorf("outside-repo ⚠ flag = %v, want %v:\n%s", got, c.warn, o)
			}
			if !c.warn && strings.Contains(o, root) {
				t.Errorf("the repo mount prefix leaked into an in-repo line:\n%s", o)
			}
		})
	}
}

func TestBlockingLimitStatus(t *testing.T) {
	for _, s := range []string{"blocked", "rejected", "exhausted", "throttled"} {
		if !blockingLimitStatus(s) {
			t.Errorf("%q should be blocking", s)
		}
	}
	for _, s := range []string{"allowed", "warning", "queued", ""} {
		if blockingLimitStatus(s) {
			t.Errorf("%q should not be blocking", s)
		}
	}
}
