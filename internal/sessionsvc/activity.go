package sessionsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/secretscan"
	"github.com/AndrewDryga/coop/internal/session"
)

// Activity narration turns the ACP frames a turn produces into durable session
// events, so a caller polling /v1/sessions/{id}/events can show what the model
// did instead of a stopwatch. Until this existed the whole interior of a turn —
// every tool call, every plan revision — was parsed one frame at a time and
// dropped, and the only visible trace of forty seconds of work was its total.
//
// Three properties are load-bearing:
//
// The frame loop never does I/O. The session store runs on a single SQLite
// connection, so an append issued inline would queue behind any other store
// operation, stall frame reading, back up the child's stdout pipe, and time out
// the very turn it was describing. observe() only parses and buffers; a drain
// goroutine owns every write.
//
// Every activity event is sequenced before the turn's terminal event. close()
// drains synchronously and runACP calls it before returning, which is before
// completeTurn appends turn.completed. A caller that stops polling at the
// terminal event would otherwise never see work sequenced after it.
//
// Narration failure is never turn failure. A dropped append costs a line in a
// timeline; a returned error would cost the answer. Drops are counted and
// reported as activity.elided rather than silently swallowed.
const (
	// sessionActivityMaxEvents bounds one turn's narration. A turn that trips
	// it keeps working and stops narrating, which is the right trade: the
	// answer matters more than the story of the answer.
	sessionActivityMaxEvents = 400
	// sessionActivityMaxTools bounds the in-flight call table. Finished calls
	// stay in it as tombstones — an agent may repeat a terminal update, and
	// forgetting a call would narrate it a second time from scratch — so the
	// table needs its own ceiling rather than shrinking as calls complete.
	sessionActivityMaxTools   = 512
	sessionActivityTitleBytes = 200
	// Bound each evidence field independently; oversized evidence remains an
	// explicitly partial JSON preview, never an execution failure.
	sessionActivityInputBytes   = 16 << 10
	sessionActivityThoughtBytes = 4 << 10
	// A public message must remain whole for downstream secret redaction.
	sessionActivityProgressBytes = 64 << 10
	sessionActivityPlanEntries   = 32
	sessionActivityPlanBytes     = 300
	// sessionActivityAliveInterval is how long a turn may stream without saying
	// anything before the transport itself becomes the news. A minute is far
	// longer than the gap between a healthy turn's own narration, so an ordinary
	// turn never trips it, and far shorter than any deadline a client sets on
	// silence — the point is to be countable, not prompt.
	sessionActivityAliveInterval = time.Minute
	// sessionActivityQuietAfterTools bounds how long a model may send nothing once its tools have
	// answered. Three Ryker eval turns (2026-10-12) finished their tools, twice with a passing
	// final check, then sent nothing for 12-18 minutes while the provider CLI pulsed one 385-byte
	// frame a minute, until their harness gave up on them. A caller could only wait such a turn
	// out: Ryker's deadline for a silent turn is 45 minutes, and the pulse is not silence. No
	// answer seen took shape after fifteen quiet minutes, so the turn stops with a reason its
	// caller can retry on (acp_quiet). A tool still running is the model waiting on it, and a
	// turn that has not used a tool yet is never stopped this way: a routing turn that evening
	// sent only one 385-byte session/update:session_info_update frame a minute before any tool,
	// but a provider CLI retrying 429s inside itself sends frames without output too, and
	// stopping that turn only replays it into the same throttle (2026-08-15). Its caller's own
	// turn deadline bounds it instead.
	sessionActivityQuietAfterTools = 15 * time.Minute
	// sessionActivityQuietCheck looks at a turn whose provider sends no frames at all.
	sessionActivityQuietCheck = time.Minute
)

// sessionActivityTool is a tool call in flight: what it was called, and whether
// its start has already been narrated. Titles arrive on the opening frame and a
// terminal update need not repeat them, so they are remembered per id.
type sessionActivityTool struct {
	title, kind                             string
	started                                 bool
	finished                                bool
	input, output, content, locations       json.RawMessage
	inputPaths, locationPaths, contentPaths activityPaths
	terminalOutput                          string
	terminalSeen, terminalTruncated         bool
	terminalExit                            *sessionActivityTerminalExit
}

type sessionActivityTerminal struct {
	Delta *struct {
		ID   string `json:"terminal_id"`
		Data string `json:"data"`
	} `json:"terminal_output_delta"`
	Exit *sessionActivityTerminalExit `json:"terminal_exit"`
}

type sessionActivityTerminalExit struct {
	ID     string  `json:"terminal_id"`
	Code   *int    `json:"exit_code"`
	Signal *string `json:"signal"`
}

type sessionActivity struct {
	store     *session.Store
	sessionID string
	turnID    string
	workdir   string
	// Host checkout identity stays private even when the child uses an in-box alias.
	checkoutRoot string
	now          func() time.Time

	mu               sync.Mutex
	pending          []session.AppendEventRequest
	tools            map[string]*sessionActivityTool
	thought          []byte
	thoughtOverflow  bool
	progress         []byte
	progressOverflow bool
	budget           int
	dropped          int
	closed           bool
	frames           int
	frameBytes       int
	// lastKind names the latest frame by kind, never by content. Three Ryker eval
	// turns pulsed for 12-18 minutes on one 385-byte frame a minute and never
	// answered, and nothing said what those frames were (2026-10-12).
	lastKind string
	// narratedAt is when this turn last said anything — the window the alive
	// heartbeat measures against, so activity that already told the story
	// suppresses it instead of doubling it.
	narratedAt time.Time
	// outputAt is when the model last sent something of its own: text, a thought, a plan, or a
	// tool call. toolResults counts the tool calls that finished.
	outputAt    time.Time
	toolResults int
	// toolsOverflowed records that a call was not kept because the table was full.
	toolsOverflowed bool

	wake chan struct{}
	done chan struct{}
}

// newSessionActivity builds a turn's recorder using the ACP child's working
// directory, not the host checkout path. clock is a test seam: the alive
// heartbeat's window is measured in minutes against frames arriving from a real
// child, which a wall clock makes either slow or timing-dependent to test.
func newSessionActivity(
	store *session.Store, bound session.Session, turnID, workdir string, clock ...func() time.Time,
) *sessionActivity {
	if store == nil || bound.ID == "" {
		return nil
	}
	now := time.Now
	if len(clock) > 0 && clock[0] != nil {
		now = clock[0]
	}
	a := &sessionActivity{
		store: store, sessionID: bound.ID, turnID: turnID, workdir: workdir, checkoutRoot: bound.Workspace, now: now,
		tools:  map[string]*sessionActivityTool{},
		budget: sessionActivityMaxEvents,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	// A turn is born having just said something — turn.started — so the first
	// window is measured from its start and a short turn never reports a pulse.
	a.narratedAt = now()
	a.outputAt = a.narratedAt
	go a.drain()
	return a
}

// frame records one ACP frame read for this turn's prompt, and reports the
// transport's own pulse when nothing else has for a while.
//
// It counts every frame, not the narratable ones: a provider CLI retrying 429s
// inside itself streams frames that say nothing, and that turn — the majority of
// the 2026-08-15 storm — produced no events whatsoever. A client watching for
// silence could only read it as dead, so Responder's silent-turn deadline had to
// be widened from 15m to 45m to stop it cancelling work that was making
// progress. The counters are cumulative on purpose: a client re-reading its
// cursor tells a redelivered event from new progress by the numbers, not by the
// timestamp.
//
// Called after the frame is handled, so a frame that produced real narration has
// already moved the window and is not announced twice.
func (a *sessionActivity) frame(size int, kind string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.frames++
	a.frameBytes += size
	if kind != "" {
		a.lastKind = kind
	}
	if a.now().Sub(a.narratedAt) < sessionActivityAliveInterval {
		return
	}
	payload := map[string]any{"frames": a.frames, "bytes": a.frameBytes}
	if a.lastKind != "" {
		payload["last_kind"] = a.lastKind
	}
	a.enqueueLocked(session.EventProviderAlive, payload)
}

// sessionACPFrameKind names an ACP frame without its content: its JSON-RPC
// method, a session update's type after a colon, or "response". Anything
// outside a short identifier alphabet reads as "other", so no provider text
// can reach an event through it.
func sessionACPFrameKind(line []byte) string {
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &envelope) != nil {
		return "other"
	}
	kind := envelope.Method
	switch {
	case kind == "":
		kind = "response"
	case envelope.Params.Update.SessionUpdate != "":
		kind += ":" + envelope.Params.Update.SessionUpdate
	}
	if len(kind) > sessionACPFrameKindBytes || strings.IndexFunc(kind, frameKindRuneInvalid) >= 0 {
		return "other"
	}
	return kind
}

const sessionACPFrameKindBytes = 64

func frameKindRuneInvalid(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	case r == '/', r == ':', r == '_', r == '.', r == '-', r == '$':
		return false
	default:
		return true
	}
}

// observe records one ACP frame. It parses and buffers; it never writes and
// never blocks, so a frame loop can call it on every frame it reads.
func (a *sessionActivity) observe(raw json.RawMessage) {
	if a == nil || len(raw) == 0 {
		return
	}
	var envelope struct {
		Update struct {
			SessionUpdate string                  `json:"sessionUpdate"`
			ToolCallID    string                  `json:"toolCallId"`
			Title         string                  `json:"title"`
			Kind          string                  `json:"kind"`
			Status        string                  `json:"status"`
			RawInput      json.RawMessage         `json:"rawInput"`
			RawOutput     json.RawMessage         `json:"rawOutput"`
			Locations     json.RawMessage         `json:"locations"`
			Content       json.RawMessage         `json:"content"`
			Entries       json.RawMessage         `json:"entries"`
			Meta          sessionActivityTerminal `json:"_meta"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return
	}
	update := envelope.Update
	switch update.SessionUpdate {
	case "tool_call", "tool_call_update":
		a.output()
		a.observeTool(update.ToolCallID, update.Title, update.Kind, update.Status, update.RawInput, update.RawOutput, update.Content, update.Locations, update.Meta)
	case "agent_thought_chunk", "assistant_thought_chunk":
		if activityContentText(update.Content) != "" {
			a.output()
		}
		a.observeThought(update.Content)
	case "agent_message_chunk", "assistant_message_chunk":
		if activityContentText(update.Content) != "" {
			a.output()
		}
	case "plan":
		a.output()
		a.observePlan(update.Entries)
	}
}

func (a *sessionActivity) output() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.outputAt = a.now()
}

// quiet is the failure of a turn whose model has sent nothing for
// sessionActivityQuietAfterTools since its tools answered, or nil while it may still answer.
func (a *sessionActivity) quiet() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.toolResults == 0 || a.toolsOverflowed {
		return nil
	}
	for _, tool := range a.tools {
		if tool.started && !tool.finished {
			return nil
		}
	}
	silent := a.now().Sub(a.outputAt)
	if silent < sessionActivityQuietAfterTools {
		return nil
	}
	detail := fmt.Sprintf("the model sent nothing for %s after its tools answered", silent.Round(time.Minute))
	if a.lastKind != "" {
		detail += "; its provider's last frame was " + a.lastKind
	}
	return acpFailure(sessionACPQuietError, detail)
}

func (a *sessionActivity) observeTool(id, title, kind, status string, rawInput, rawOutput, content, locations json.RawMessage, terminal sessionActivityTerminal) {
	if id == "" {
		return
	}
	// Remove structured runbook inputs before path extraction or truncation.
	// A preview may no longer be valid JSON and cannot be scrubbed later.
	title = secretscan.RedactToolText(title)
	rawInput = secretscan.RedactToolInputs(rawInput)
	rawOutput = secretscan.RedactToolInputs(rawOutput)
	content = secretscan.RedactToolInputs(content)
	locations = secretscan.RedactToolInputs(locations)
	a.mu.Lock()
	defer a.mu.Unlock()
	tool := a.tools[id]
	if tool == nil {
		if len(a.tools) >= sessionActivityMaxTools {
			// quiet() cannot see a call it does not hold, so it must never call the turn quiet.
			a.toolsOverflowed = true
			a.dropped++
			return
		}
		tool = &sessionActivityTool{}
		a.tools[id] = tool
	}
	if title != "" {
		tool.title = boundedActivityText(title, sessionActivityTitleBytes)
	}
	if kind != "" {
		tool.kind = boundedActivityText(kind, sessionActivityTitleBytes)
	}
	// Retain small typed path facts independently of large evidence previews.
	// A later status-only frame must not lose the original diff's file paths.
	if len(rawInput) > 0 {
		tool.inputPaths = activityPathContext(a.workdir, tool.kind, rawInput, nil, nil)
	} else if kind != "" && len(tool.input) > 0 {
		tool.inputPaths = activityPathContext(a.workdir, tool.kind, tool.input, nil, nil)
	}
	if len(locations) > 0 {
		tool.locationPaths = activityPathContext(a.workdir, tool.kind, nil, locations, nil)
	}
	if len(content) > 0 {
		tool.contentPaths = activityPathContext(a.workdir, tool.kind, nil, nil, content)
	}
	for _, field := range []struct {
		source json.RawMessage
		target *json.RawMessage
	}{
		{rawInput, &tool.input}, {rawOutput, &tool.output}, {content, &tool.content}, {locations, &tool.locations},
	} {
		if len(field.source) > 0 {
			*field.target = boundedActivityInput(field.source)
		}
	}
	if terminal.Delta != nil && terminal.Delta.ID == id && !tool.finished {
		tool.terminalSeen = true
		text := tool.terminalOutput + terminal.Delta.Data
		tool.terminalTruncated = tool.terminalTruncated || len(text) > sessionActivityInputBytes
		tool.terminalOutput = boundedActivityText(text, sessionActivityInputBytes)
	}
	if terminal.Exit != nil && terminal.Exit.ID == id {
		tool.terminalSeen = true
		if terminal.Exit.Signal != nil {
			signal := boundedActivityText(*terminal.Exit.Signal, sessionActivityTitleBytes)
			terminal.Exit.Signal = &signal
		}
		tool.terminalExit = terminal.Exit
	}
	if !tool.started {
		tool.started = true
		// A thought that preceded an action belongs before it, so the story
		// reads "considered X, then did Y" instead of collapsing into one
		// undifferentiated block at the end of the turn.
		a.flushThoughtLocked()
		a.enqueueLocked(session.EventToolStarted, a.withToolPaths(tool, map[string]any{
			"tool_call_id": id,
			"title":        tool.title,
			"kind":         tool.kind,
			"input":        tool.input,
		}))
	}
	switch status {
	case "completed", "failed", "cancelled":
	default:
		return
	}
	if tool.finished {
		return
	}
	// Kept, not deleted. An agent that repeats a terminal update would
	// otherwise be handed a fresh entry and narrate the whole call again.
	tool.finished = true
	a.toolResults++
	a.flushProgressLocked()
	if tool.terminalSeen {
		output := map[string]any{"formatted_output": tool.terminalOutput}
		if tool.terminalTruncated {
			output["truncated"] = true
		}
		if tool.terminalExit != nil {
			output["exit_code"], output["signal"] = tool.terminalExit.Code, tool.terminalExit.Signal
		}
		raw, _ := json.Marshal(output)
		// Terminal deltas can split a private field name or its value.
		// Redact the assembled diagnostic before building a preview.
		tool.output = boundedActivityInput(secretscan.RedactToolInputs(raw))
	}
	payload := map[string]any{
		"tool_call_id": id,
		"title":        tool.title,
		"kind":         tool.kind,
		"status":       status,
		"input":        tool.input,
		"output":       tool.output,
		"content":      tool.content,
		"locations":    tool.locations,
	}
	if tool.terminalExit != nil {
		// Keep exit evidence typed even when a large output becomes a partial preview.
		payload["terminal_exit"] = tool.terminalExit
	}
	a.enqueueLocked(session.EventToolCompleted, a.withToolPaths(tool, payload))
}

func (a *sessionActivity) withToolPaths(tool *sessionActivityTool, payload map[string]any) map[string]any {
	paths := mergeActivityPaths(tool.inputPaths, tool.locationPaths, tool.contentPaths)
	if len(paths.Paths) > 0 || paths.Partial {
		payload["path_context"] = paths
	}
	return payload
}

func (a *sessionActivity) observeThought(content json.RawMessage) {
	text := activityContentText(content)
	if text == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushProgressLocked()
	// A JSON key or value can straddle the usual summary boundary.
	// Keep possible objects together until the action they precede.
	if a.thoughtOverflow {
		return
	}
	if len(a.thought)+len(text) > sessionActivityProgressBytes {
		if !bytes.ContainsAny(a.thought, "{[") && !strings.ContainsAny(text, "{[") {
			// Keep the original preview for a large, plain provider frame.
			a.thought = append(a.thought, boundedActivityText(text, sessionActivityThoughtBytes)...)
			a.enqueueLocked(session.EventModelThought, map[string]any{
				"text": boundedActivityText(strings.TrimSpace(string(a.thought)), sessionActivityThoughtBytes),
			})
			a.thought = nil
			return
		}
		a.thoughtOverflow = true
		a.thought = nil
		return
	}
	a.thought = append(a.thought, text...)
	if len(a.thought) >= sessionActivityThoughtBytes && !bytes.ContainsAny(a.thought, "{[") {
		a.flushThoughtLocked()
	}
}

func (a *sessionActivity) observePlan(entries json.RawMessage) {
	if len(entries) == 0 {
		return
	}
	var parsed []struct {
		Content  string `json:"content"`
		Status   string `json:"status"`
		Priority string `json:"priority"`
	}
	if json.Unmarshal(entries, &parsed) != nil || len(parsed) == 0 {
		return
	}
	if len(parsed) > sessionActivityPlanEntries {
		parsed = parsed[:sessionActivityPlanEntries]
	}
	steps := make([]map[string]string, 0, len(parsed))
	for _, entry := range parsed {
		content := boundedActivityText(secretscan.RedactToolText(entry.Content), sessionActivityPlanBytes)
		if content == "" {
			continue
		}
		steps = append(steps, map[string]string{
			"content":  content,
			"status":   boundedActivityText(secretscan.RedactToolText(entry.Status), 32),
			"priority": boundedActivityText(secretscan.RedactToolText(entry.Priority), 32),
		})
	}
	if len(steps) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushThoughtLocked()
	a.enqueueLocked(session.EventModelPlan, map[string]any{"entries": steps})
}

// permission records which way Coop answered a session/request_permission. The
// agent asked to do something and nobody human was there to answer; what the
// policy chose on their behalf is exactly the kind of fact a trace owes.
func (a *sessionActivity) permission(toolCallID, outcome, optionID, optionKind string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	title := ""
	if tool := a.tools[toolCallID]; tool != nil {
		title = tool.title
	}
	a.flushProgressLocked()
	a.enqueueLocked(session.EventPermission, map[string]any{
		"tool_call_id": boundedActivityText(toolCallID, session.MaxIDBytes),
		"title":        title,
		"outcome":      boundedActivityText(outcome, 32),
		"option_id":    boundedActivityText(optionID, session.MaxIDBytes),
		"option_kind":  boundedActivityText(optionKind, 32),
	})
}

// close stops the drain and writes whatever is still buffered, synchronously.
// Callers must invoke it before the turn reaches its terminal event.
func (a *sessionActivity) close(ctx context.Context) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	// Flushed before the gate shuts, not after: enqueueLocked refuses a closed
	// recorder, so setting the flag first silently discarded the reasoning a
	// turn ended on and counted it as elided.
	a.flushThoughtLocked()
	a.closed = true
	dropped := a.dropped
	a.mu.Unlock()

	close(a.wake)
	<-a.done

	if dropped > 0 {
		a.mu.Lock()
		// The marker is the last thing written and is exempt from the budget:
		// a narration that ran out of room has to say so, or the timeline
		// reads as a complete account of a turn it only partly saw.
		a.pending = append(a.pending, a.request(session.EventActivityElided, map[string]any{
			"dropped": dropped,
			"reason":  "the turn produced more activity than one turn may narrate",
		}))
		a.mu.Unlock()
	}
	a.write(ctx)
}

func (a *sessionActivity) drain() {
	defer close(a.done)
	for range a.wake {
		a.write(context.Background())
	}
}

// write moves everything currently buffered into the store. Appends happen
// outside the lock so observe() stays non-blocking while the store is busy.
func (a *sessionActivity) write(ctx context.Context) {
	for {
		a.mu.Lock()
		batch := a.pending
		a.pending = nil
		a.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, request := range batch {
			// Best effort by construction: a session that closed underneath us
			// or a store that refused the row must not disturb the turn.
			_, _ = a.store.AppendEvent(ctx, request)
		}
	}
}

// enqueueLocked buffers one event. The per-turn budget is the only thing that
// drops: it already bounds how much may ever be queued, so a separate
// queue-depth limit would add nothing but a second, indistinguishable reason
// for a gap in the story — and would fire on a fast burst the drain would have
// caught up with anyway.
//
// The heartbeat is outside the budget: it is already limited to one a minute within the
// turn's deadline, and a long turn that used up its narration is exactly the one whose
// client most needs to see it is still alive.
func (a *sessionActivity) enqueueLocked(eventType session.EventType, payload map[string]any) {
	heartbeat := eventType == session.EventProviderAlive
	if a.closed || (a.budget <= 0 && !heartbeat) {
		a.dropped++
		return
	}
	// Every event moves the alive window, including an alive event itself: the
	// heartbeat exists for turns that have gone quiet, and a turn narrating its
	// work is not quiet.
	a.narratedAt = a.now()
	if !heartbeat {
		a.budget--
	}
	// Only this daemon knows the checkout root, and the worker takes it out of everything it
	// narrates to its controller (workerconnector/activity_narration.go), so every narrated event
	// carries it. The local API keeps the absolute paths.
	if a.checkoutRoot != "" && narratedActivity(eventType) {
		payload["checkout_root"] = a.checkoutRoot
	}
	a.pending = append(a.pending, a.request(eventType, payload))
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// narratedActivity is an event whose text a worker narrates to its controller.
func narratedActivity(eventType session.EventType) bool {
	switch eventType {
	case session.EventToolStarted, session.EventToolCompleted, session.EventModelThought,
		session.EventModelProgress, session.EventModelPlan, session.EventPermission:
		return true
	}
	return false
}

func (a *sessionActivity) request(eventType session.EventType, payload map[string]any) session.AppendEventRequest {
	encoded, err := encodeActivityPayload(payload)
	if err != nil || len(encoded) > session.MaxEventPayloadBytes {
		// Never emit an empty typed tool event: consumers need its identity to
		// advance their cursor. An explicit gap is valid and diagnosable.
		eventType = session.EventActivityElided
		encoded = []byte(`{"dropped":1,"reason":"activity exceeded the encoded event limit"}`)
	}
	return session.AppendEventRequest{
		SessionID: a.sessionID, TurnID: a.turnID, Type: eventType, Version: 1, Payload: encoded,
	}
}

func encodeActivityPayload(payload any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	// This is stored JSON, not HTML. HTML escaping can expand several valid
	// bounded evidence fields beyond the enclosing event's byte limit.
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(payload)
	return buffer.Bytes(), err
}

func (a *sessionActivity) flushThoughtLocked() {
	a.flushProgressLocked()
	if a.thoughtOverflow {
		a.thoughtOverflow = false
		a.enqueueLocked(session.EventActivityElided, map[string]any{
			"dropped": 1, "reason": "thought exceeded the complete-message limit",
		})
		return
	}
	text := secretscan.RedactToolText(strings.TrimSpace(string(a.thought)))
	a.thought = nil
	// Split only after masking. A Markdown link can also keep the buffer
	// open, and clipping the combined message would lose ordinary prose.
	text = strings.ReplaceAll(text, "\x00", "�")
	// The worker removes host paths and withholds credential matches per
	// event. Never put half of one in a different event from the rest.
	if len(text) > sessionActivityThoughtBytes {
		root := strings.TrimRight(a.checkoutRoot, "/")
		if (root != "" && strings.Contains(text, root)) || len(secretscan.ScanSecrets(text)) > 0 {
			a.enqueueLocked(session.EventModelThought, map[string]any{"text": text})
			return
		}
	}
	for len(text) > 0 {
		end := min(len(text), sessionActivityThoughtBytes)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		a.enqueueLocked(session.EventModelThought, map[string]any{"text": text[:end]})
		text = text[end:]
	}
}

// Explicit provider commentary is public progress. Final/unknown/private phases
// never enter this buffer, even though some adapters use the same chunk type.
func (a *sessionActivity) observePublicMessage(raw json.RawMessage, public func(json.RawMessage) bool) {
	if a == nil || public == nil {
		return
	}
	var envelope struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			Meta          json.RawMessage `json:"_meta"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return
	}
	update := envelope.Update
	if update.SessionUpdate != "agent_message_chunk" && update.SessionUpdate != "assistant_message_chunk" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !public(update.Meta) {
		a.flushProgressLocked()
		return
	}
	text := activityContentText(update.Content)
	if a.progressOverflow || len(a.progress)+len(text) > sessionActivityProgressBytes {
		a.progressOverflow = true
		a.progress = nil
		return
	}
	a.progress = append(a.progress, text...)
}

func (a *sessionActivity) flushProgressLocked() {
	text := secretscan.RedactToolText(strings.ToValidUTF8(string(a.progress), "�"))
	a.progress = nil
	if a.progressOverflow || len(text) > sessionActivityProgressBytes {
		a.progressOverflow = false
		a.enqueueLocked(session.EventActivityElided, map[string]any{
			"dropped": 1, "reason": "public progress exceeded the complete-message limit",
		})
		return
	}
	if text != "" {
		a.enqueueLocked(session.EventModelProgress, map[string]any{"text": text})
	}
}

func activityContentText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var parsed struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parsed) != nil || parsed.Type != "text" {
		return ""
	}
	return parsed.Text
}

// boundedActivityInput preserves valid structured evidence or labels its partial preview.
func boundedActivityInput(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	if len(raw) > sessionActivityInputBytes {
		encoded, _ := encodeActivityPayload(map[string]any{"truncated": true, "bytes": len(raw), "preview": boundedActivityText(string(raw), sessionActivityInputBytes)})
		return encoded
	}
	return raw
}

func boundedActivityText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "�")
	value = strings.ReplaceAll(value, "\x00", "�")
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}
