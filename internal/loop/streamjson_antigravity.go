package loop

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// antigravityStreamDecoder renders `agy --output-format stream-json`. agy reports its work as
// steps: an agent_response step carries reply text as text_delta, and a tool step is reported
// ACTIVE when it starts and DONE or ERROR when it ends, under its step index — the handle the
// watchdog pairs. The result event closes the run with its token totals.
type antigravityStreamDecoder struct {
	*ndjsonDecoder
	root             string
	model            string
	assistant        boundedNarration
	tool             boundedLabels
	last             *iterResult
	failed           bool
	sessionID        string
	blindWaitSeconds int
}

func newAntigravityStreamDecoder(out, tail io.Writer, root, model string) *antigravityStreamDecoder {
	d := &antigravityStreamDecoder{root: root, model: model}
	d.ndjsonDecoder = newNDJSONDecoder(out, tail, d.event)
	d.ndjsonDecoder.beforeRaw = d.flushAssistant
	return d
}

type antigravityStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           struct {
		Model string `json:"model"`
	} `json:"init"`
	Step struct {
		Index    *int    `json:"step_index"`
		State    string  `json:"state"`
		Type     string  `json:"step_type"`
		Text     string  `json:"text_delta"`
		ToolName string  `json:"tool_name"`
		Duration float64 `json:"duration_seconds"`
		Tool     struct {
			Parameters struct {
				CommandLine string `json:"CommandLine"`
				Path        string `json:"Path"`
				Summary     string `json:"toolSummary"`
				Server      string `json:"ServerName"`
				MCPTool     string `json:"ToolName"`
			} `json:"parameters"`
			Output string `json:"output"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result struct {
		Status   string  `json:"status"`
		Error    string  `json:"error"`
		Duration float64 `json:"duration_seconds"`
		Turns    int     `json:"num_turns"`
		Usage    struct {
			Input     int `json:"input_tokens"`
			Output    int `json:"output_tokens"`
			CacheRead int `json:"cache_read_tokens"`
		} `json:"usage"`
	} `json:"result"`
}

func (d *antigravityStreamDecoder) event(raw json.RawMessage) {
	var ev antigravityStreamEvent
	if json.Unmarshal(raw, &ev) != nil {
		d.passthrough(raw)
		return
	}
	if ev.Event != "step_update" || ev.Step.Type != "agent_response" {
		d.flushAssistant()
	}
	switch ev.Event {
	case "init":
		if agents.ValidSessionID(ev.ConversationID) {
			d.sessionID = ev.ConversationID
		}
		d.noteBootstrap()
		model := d.model
		if model == "" {
			model = ev.Init.Model
		}
		d.announceIdentity(model)
	case "step_update":
		d.step(&ev)
	case "result":
		d.noteTerminal()
		d.result(&ev)
	default:
		d.emitUnknown(ev.Event)
	}
}

func (d *antigravityStreamDecoder) step(ev *antigravityStreamEvent) {
	switch ev.Step.Type {
	case "user_input", "system_message":
		// The host's own prompt echoed back, or agy's note to the model (a background command has
		// finished): input to the model, not its work, so neither is shown or proves progress.
	case "agent_response":
		if ev.Step.Text != "" {
			d.noteProgress()
		}
		d.assistant.WriteString(ev.Step.Text)
		if ev.Step.State == "DONE" {
			d.flushAssistant()
		}
	case "tool":
		// The step index is the handle the tool's end arrives under; without one the pair cannot be
		// closed, so the step is shown but suspends no deadline.
		id := ""
		if ev.Step.Index != nil {
			id = strconv.Itoa(*ev.Step.Index)
		}
		if ev.Step.State == "ACTIVE" {
			if id != "" {
				d.noteToolStart(id)
			}
			d.toolStart(id, ev)
			return
		}
		if id != "" {
			d.noteToolEnd(id)
		}
		label := d.tool.take(id)
		if ev.Step.State != "DONE" {
			d.emit(d.streamFailureLine(label, "", firstLine(ev.Step.Tool.Output), 0))
		}
	case "error_message":
		// The run's failure follows in the result event, which carries the message.
	default:
		d.emitUnknown(ev.Step.Type)
	}
}

func (d *antigravityStreamDecoder) toolStart(id string, ev *antigravityStreamEvent) {
	params := ev.Step.Tool.Parameters
	// name prefixes the label a failure line repeats; a label that names its own tool drops it.
	name, label, line := ev.Step.ToolName, "", ""
	switch ev.Step.ToolName {
	case "read_file":
		label, line = d.fileToolLine("▸", params.Path)
	case "write_file", "edit_file":
		label, line = d.fileToolLine("✎", params.Path)
	case "run_command":
		recordBlindWait(d.ndjsonDecoder, &d.blindWaitSeconds, params.CommandLine)
		// A role call or a task move reads as it does in a Claude stream.
		glyph, display, detail, _ := toolDisplay(d.root, "Bash", toolInput{Command: params.CommandLine})
		if display != "Bash" {
			name, label, line = display, detail, d.streamNamedToolLine(glyph, display, detail, false)
			break
		}
		label = firstLine(stripLeadingCD(params.CommandLine))
		line = d.streamToolLine("⚙", label, false)
	case "call_mcp_tool":
		// agy calls every MCP tool through this one tool; its parameters name the real one.
		name, label = "", "tool call"
		if params.Server != "" && params.MCPTool != "" {
			label = params.Server + "/" + params.MCPTool
		}
		line = d.streamToolLine("⚙", label, false)
	case "update_steps":
		// agy's plan, revised at every step: shown, it would bury the work, as Codex's todo list would.
	default:
		label = params.Summary
		line = d.palette.Dim("· " + cleanDiagnosticLine(strings.TrimSpace(name+" "+label)))
	}
	if line != "" {
		d.emit(line)
	}
	d.tool.set(id, strings.TrimSpace(name+" "+label))
}

func (d *antigravityStreamDecoder) fileToolLine(glyph, path string) (label, line string) {
	label, inside := repoRel(d.root, path)
	return label, d.streamToolLine(glyph, label, !inside)
}

func (d *antigravityStreamDecoder) flush() {
	d.ndjsonDecoder.flush()
	d.flushAssistant()
}

func (d *antigravityStreamDecoder) flushAssistant() {
	text := strings.TrimSpace(d.assistant.Take())
	if text == "" {
		return
	}
	d.emitAssistant(text)
	d.toTail(text)
}

// result keeps agy's totals: input_tokens is fresh input, cache_read_tokens the cached part, and
// output_tokens already includes thinking.
func (d *antigravityStreamDecoder) result(ev *antigravityStreamEvent) {
	usage := ev.Result.Usage
	durationMS := 0
	if ev.Result.Duration > 0 && ev.Result.Duration < math.MaxInt32/1000 {
		durationMS = int(ev.Result.Duration * 1000)
	}
	d.last = &iterResult{
		Turns:              ev.Result.Turns,
		DurationMS:         durationMS,
		InTok:              usage.Input + usage.CacheRead,
		OutTok:             usage.Output,
		SessionID:          d.sessionID,
		FreshInTok:         intPtr(usage.Input),
		CacheReadTok:       intPtr(usage.CacheRead),
		ReportedOutTok:     intPtr(usage.Output),
		ReportedDurationMS: intPtr(durationMS),
		BlindWaitSeconds:   d.blindWaitSeconds,
	}
	dur := (time.Duration(durationMS) * time.Millisecond).Round(time.Second)
	d.emit(d.palette.Dim(fmt.Sprintf("· %s · %s", dur, tokenUsageBreakdown(d.last))))
	if ev.Result.Status == "SUCCESS" {
		return
	}
	d.failed = true
	msg := strings.TrimSpace(ev.Result.Error)
	if msg == "" {
		msg = ev.Result.Status
	}
	if msg == "" {
		msg = "error"
	}
	d.emit(d.streamErrorLine(msg))
	d.toTail(msg)
	d.toDiagnostic(msg)
}

func (d *antigravityStreamDecoder) lastIterResult() *iterResult { return d.last }
func (d *antigravityStreamDecoder) streamOutcome() providerStreamOutcome {
	return d.outcome(d.failed, d.last)
}
