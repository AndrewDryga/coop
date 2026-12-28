package workerconnector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/secretscan"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const (
	eventStreamVersion = 1
	maximumEventPage   = 100
	maximumPollEvents  = 100
	maximumPollBytes   = 512 << 10
	maximumPlanSteps   = 32
	maximumEventDelay  = time.Second
)

type sessionEventAPI interface {
	ListEvents(context.Context, string, int64, int) ([]workerproto.SessionEvent, error)
}

type eventStream struct {
	Version               int    `json:"version"`
	SessionRef            string `json:"session_ref"`
	PlacementGeneration   int    `json:"placement_generation"`
	CoopSessionID         string `json:"coop_session_id"`
	AcknowledgedSequence  int64  `json:"acknowledged_sequence"`
	LastPublishedSequence int64  `json:"last_published_sequence"`
	TerminalSequence      int64  `json:"terminal_sequence"`
}

func (j *journal) bindEventStream(command workerproto.Command, coopSessionID string) error {
	path := j.eventStreamPath(command.SessionRef)
	current, err := j.readEventStream(path)
	if err == nil {
		switch {
		case current.PlacementGeneration > command.PlacementGeneration:
			return nil
		case current.PlacementGeneration == command.PlacementGeneration && current.CoopSessionID == coopSessionID:
			return nil
		case current.PlacementGeneration == command.PlacementGeneration:
			return errors.New("worker event stream session identity conflicts")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return j.writeEventStream(path, eventStream{
		Version: eventStreamVersion, SessionRef: command.SessionRef,
		PlacementGeneration: command.PlacementGeneration, CoopSessionID: coopSessionID,
	})
}

func (j *journal) eventStreams() ([]eventStream, error) {
	entries, err := os.ReadDir(j.streams)
	if err != nil {
		return nil, fmt.Errorf("read worker event stream directory: %w", err)
	}
	streams := make([]eventStream, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		stream, err := j.readEventStream(filepath.Join(j.streams, entry.Name()))
		if err != nil {
			return nil, err
		}
		streams = append(streams, stream)
	}
	sort.Slice(streams, func(left, right int) bool {
		return streams[left].SessionRef < streams[right].SessionRef
	})
	if cursor, err := os.ReadFile(j.eventScanPath()); err == nil {
		after := string(cursor)
		index := sort.Search(len(streams), func(index int) bool { return streams[index].SessionRef > after })
		streams = append(streams[index:], streams[:index]...)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read worker event scan cursor: %w", err)
	}
	return streams, nil
}

func (j *journal) advanceEventScan(sessionRef string) error {
	if !reference(sessionRef, 256) {
		return errors.New("worker event scan cursor is malformed")
	}
	if err := config.WriteFileAtomic(j.eventScanPath(), []byte(sessionRef)); err != nil {
		return fmt.Errorf("write worker event scan cursor: %w", err)
	}
	return nil
}

func (j *journal) publishEventStream(stream eventStream, sequence, terminalSequence int64) error {
	return j.withActivityLock(func() error { return j.publishEventStreamLocked(stream, sequence, terminalSequence) })
}

func (j *journal) publishEventStreamLocked(stream eventStream, sequence, terminalSequence int64) error {
	if !j.eventStreamAuthorized(stream) {
		return errors.New("worker event stream origin is not bound")
	}
	current, err := j.readEventStream(j.eventStreamPath(stream.SessionRef))
	if err != nil {
		return err
	}
	if current.PlacementGeneration != stream.PlacementGeneration || current.CoopSessionID != stream.CoopSessionID {
		return errors.New("worker event stream changed before publication")
	}
	if sequence < current.AcknowledgedSequence {
		return errors.New("worker event publication precedes its acknowledgement")
	}
	if sequence > current.LastPublishedSequence {
		current.LastPublishedSequence = sequence
	}
	if terminalSequence > 0 {
		current.TerminalSequence = terminalSequence
	}
	return j.writeEventStream(j.eventStreamPath(stream.SessionRef), current)
}

func (j *journal) acknowledgeEvents(acknowledgements []workerproto.EventAcknowledgement) error {
	if len(acknowledgements) == 0 {
		return nil
	}
	return j.withActivityLock(func() error { return j.acknowledgeEventsLocked(acknowledgements) })
}

// acknowledgeEventsLocked settles each session on its own: one refused acknowledgement, such as one
// for a stream a newer placement replaced while the poll was away, must not replay every other
// session's events.
func (j *journal) acknowledgeEventsLocked(acknowledgements []workerproto.EventAcknowledgement) error {
	var failures error
	for _, acknowledgement := range acknowledgements {
		if err := j.acknowledgeEventLocked(acknowledgement); err != nil {
			failures = errors.Join(failures, fmt.Errorf("session %s: %w", acknowledgement.SessionRef, err))
		}
	}
	return failures
}

func (j *journal) acknowledgeEventLocked(acknowledgement workerproto.EventAcknowledgement) error {
	path := j.eventStreamPath(acknowledgement.SessionRef)
	stream, err := j.readEventStream(path)
	if err != nil {
		return err
	}
	if stream.PlacementGeneration != acknowledgement.PlacementGeneration ||
		!j.eventStreamAuthorized(stream) ||
		acknowledgement.Sequence < stream.AcknowledgedSequence ||
		acknowledgement.Sequence > stream.LastPublishedSequence {
		return errors.New("worker event acknowledgement conflicts with published custody")
	}
	stream.AcknowledgedSequence = acknowledgement.Sequence
	if stream.TerminalSequence > 0 && acknowledgement.Sequence >= stream.TerminalSequence {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove terminal worker event stream: %w", err)
		}
		return nil
	}
	return j.writeEventStream(path, stream)
}

func (j *journal) readEventStream(path string) (eventStream, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return eventStream{}, err
	}
	var stream eventStream
	if err := json.Unmarshal(data, &stream); err != nil {
		return eventStream{}, fmt.Errorf("decode worker event stream: %w", err)
	}
	if stream.Version != eventStreamVersion || !reference(stream.SessionRef, 256) ||
		stream.PlacementGeneration <= 0 || !reference(stream.CoopSessionID, 1024) ||
		stream.AcknowledgedSequence < 0 || stream.LastPublishedSequence < stream.AcknowledgedSequence ||
		stream.TerminalSequence < 0 || stream.TerminalSequence > stream.LastPublishedSequence {
		return eventStream{}, errors.New("worker event stream is malformed")
	}
	return stream, nil
}

func (j *journal) writeEventStream(path string, stream eventStream) error {
	return j.writeActivityRecord(path, stream)
}

func (j *journal) writeActivityRecord(path string, record any) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode worker activity record: %w", err)
	}
	if err := config.WriteFileAtomic(path, encoded); err != nil {
		return fmt.Errorf("publish worker activity record: %w", err)
	}
	return nil
}

func (j *journal) eventStreamPath(sessionRef string) string {
	digest := sha256.Sum256([]byte(sessionRef))
	return filepath.Join(j.streams, hex.EncodeToString(digest[:])+".json")
}

func (j *journal) eventScanPath() string { return filepath.Join(j.streams, ".scan-cursor") }

func (e *Executor) collectActivity(ctx context.Context, maximumBytes int) ([]workerproto.EventBatch, error) {
	api, ok := e.api.(sessionEventAPI)
	if !ok || maximumBytes <= 0 {
		return []workerproto.EventBatch{}, nil
	}
	collectionCtx, cancel := context.WithTimeout(ctx, maximumEventDelay)
	defer cancel()
	targets, issues := e.activityTargets()
	if targets == nil && issues != nil {
		return []workerproto.EventBatch{}, issues
	}
	e.pruneCreateOriginRetries(targets)
	batches := make([]workerproto.EventBatch, 0, len(targets))
	remainingEvents, remainingBytes := maximumPollEvents, min(maximumPollBytes, maximumBytes)
	lastScanned, stoppedEarly := "", false
	for index, target := range targets {
		if collectionCtx.Err() != nil || index == maximumEventPage || remainingEvents == 0 || remainingBytes == 0 {
			stoppedEarly = true
			break
		}
		lastScanned = target.sessionRef
		if target.origin != nil {
			if err := e.resolveCreateOriginWhenDue(collectionCtx, *target.origin); err != nil {
				issues = errors.Join(issues, fmt.Errorf("resolve worker create %s: %w", target.sessionRef, err))
			}
			continue
		}
		stream := *target.stream
		limit := min(maximumEventPage, remainingEvents)
		events, err := api.ListEvents(collectionCtx, stream.CoopSessionID, stream.AcknowledgedSequence, limit)
		if err != nil || len(events) == 0 || len(events) > limit {
			issues = errors.Join(issues, err)
			continue
		}
		batchEvents := make([]workerproto.Event, 0, len(events))
		batchBytes := 0
		terminalSequence := stream.TerminalSequence
		for _, event := range events {
			next := stream.AcknowledgedSequence + int64(len(batchEvents)) + 1
			payload := event.Payload
			event.Payload = nil
			if event.SessionID != stream.CoopSessionID || event.Sequence != next || event.Validate() != nil {
				// A stream has no gaps, so an event that is not the next one of this session holds
				// it here. What came before still goes out, and a person is told. An invalid event's
				// type is any text at all, so it is not printed.
				kind := "invalid"
				if event.Validate() == nil {
					kind = event.Type
				}
				issues = errors.Join(issues, fmt.Errorf("activity of session %s is held at event %d (%s): the worker cannot send it",
					stream.SessionRef, next, kind))
				break
			}
			if operatorActivityEvent(event.Type) {
				if public, ok := publicActivityPayload(event.Type, payload); ok {
					event.Payload = public
				} else {
					// A payload the worker may not narrate stays here and the event crosses without
					// it, as in publicEventPage, so what comes after still flows. It starts a batch
					// of its own: a controller that requires the payload refuses the batch whole.
					if len(batchEvents) > 0 {
						break
					}
				}
			}
			encoded, err := encodeWireJSON(event)
			if err != nil || batchBytes+len(encoded) > remainingBytes {
				break
			}
			batchEvents = append(batchEvents, workerproto.Event{
				Sequence: event.Sequence, Kind: workerproto.SessionEventKind, Payload: encoded,
			})
			if terminalSessionEvent(event.Type) {
				terminalSequence = event.Sequence
			}
			batchBytes += len(encoded)
		}
		if len(batchEvents) == 0 {
			continue
		}
		lastSequence := batchEvents[len(batchEvents)-1].Sequence
		if err := e.journal.publishEventStream(stream, lastSequence, terminalSequence); err != nil {
			issues = errors.Join(issues, err)
			continue
		}
		batches = append(batches, workerproto.EventBatch{
			SessionRef: stream.SessionRef, PlacementGeneration: stream.PlacementGeneration,
			AfterSequence: stream.AcknowledgedSequence, Events: batchEvents,
		})
		remainingEvents -= len(batchEvents)
		remainingBytes -= batchBytes
	}
	// The cursor only matters when a scan stops before the end: the next one then starts after
	// the last target served. A complete scan leaves it alone instead of fsyncing it every poll.
	if stoppedEarly && lastScanned != "" {
		issues = errors.Join(issues, e.journal.advanceEventScan(lastScanned))
	}
	return batches, issues
}

// unacceptedWithheldEvents names the events of an answered poll that crossed without the content the
// worker withheld and that the controller did not take: their session waits there. A withheld event
// is always the first of its batch (collectActivity).
func unacceptedWithheldEvents(batches []workerproto.EventBatch, accepted []workerproto.EventAcknowledgement) error {
	var issues error
	for _, batch := range batches {
		var event workerproto.SessionEvent
		if len(batch.Events) == 0 || slices.ContainsFunc(accepted, func(ack workerproto.EventAcknowledgement) bool {
			return ack.SessionRef == batch.SessionRef && ack.PlacementGeneration == batch.PlacementGeneration && ack.Sequence >= batch.Events[0].Sequence
		}) || json.Unmarshal(batch.Events[0].Payload, &event) != nil {
			continue
		}
		// Every event of these kinds that the worker may narrate carries a payload.
		if operatorActivityEvent(event.Type) && event.Payload == nil {
			issues = errors.Join(issues, fmt.Errorf("the controller has not accepted event %d (%s) of session %s, sent without its content",
				event.Sequence, event.Type, batch.SessionRef))
		}
	}
	return issues
}

func operatorActivityEvent(kind string) bool {
	switch kind {
	case "tool.started", "tool.completed", "model.plan", "model.thought", "model.progress", "permission.decided", "activity.elided", "provider.backoff", "provider.alive", "preset.peer", "network", "prompt.sent":
		return true
	default:
		return false
	}
}

func terminalSessionEvent(kind string) bool {
	return kind == "workspace.discarded"
}

// publicActivityPayload is the boundary between a local Coop session transcript
// and its controller's durable operator trace. What the model did crosses it —
// a tool's title, input and result, the model's thoughts, progress and plan —
// each field bounded, without the checkout root, and withheld whole when it
// scans as carrying a likely secret (activity_narration.go). Structured path
// context is independently validated and never carries the checkout root.
func publicActivityPayload(kind string, raw json.RawMessage) (json.RawMessage, bool) {
	// Replayed events can predate redaction in the session store.
	switch kind {
	case "tool.started", "tool.completed", "permission.decided", "model.plan", "model.progress", "model.thought":
		raw = secretscan.RedactToolInputs(raw)
	}
	var value map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	if value == nil {
		value = map[string]any{}
	}
	public := map[string]any{}
	narrated := newNarration(public, value)
	if kind == "tool.started" || kind == "tool.completed" {
		copyEnum(public, "kind", value["kind"], "read", "edit", "search", "delete", "move", "execute", "fetch", "think", "other")
		copyToolPathContext(public, value["path_context"])
		narrated.text("title", value["title"], maximumNarrationTitleBytes)
		copyToolInput(public, narrated, value["input"])
	}
	switch kind {
	case "tool.started":
		copyPublicText(public, "tool_call_id", value["tool_call_id"], 1024)
	case "tool.completed":
		copyPublicText(public, "tool_call_id", value["tool_call_id"], 1024)
		copyEnum(public, "status", value["status"], "completed", "failed", "cancelled")
		narrated.evidence("output", value["output"])
		narrated.evidence("content", value["content"])
		narrated.evidence("locations", value["locations"])
		if exit, ok := value["terminal_exit"].(map[string]any); ok {
			terminal := map[string]any{}
			if code, ok := exit["exit_code"].(float64); ok && code >= -1<<31 && code < 1<<31 && code == float64(int64(code)) {
				terminal["exit_code"] = int64(code)
			}
			if signal, ok := exit["signal"].(string); ok && len(signal) <= 200 && !strings.ContainsRune(signal, 0) {
				terminal["signal"] = signal
			}
			if len(terminal) > 0 {
				narrated.evidence("terminal_exit", terminal)
			}
		}
	case "model.plan":
		if entries, ok := value["entries"].([]any); ok {
			public["step_count"] = min(len(entries), maximumPlanSteps)
			public["entries"] = planEntries(entries, narrated)
		}
	case "model.thought", "model.progress":
		narrated.text("text", value["text"], maximumNarrationTextBytes)
	case "permission.decided":
		copyPublicText(public, "tool_call_id", value["tool_call_id"], 1024)
		copyEnum(public, "outcome", value["outcome"], "selected", "allowed", "denied", "cancelled")
		copyPublicText(public, "option_kind", value["option_kind"], 32)
		narrated.text("title", value["title"], maximumNarrationTitleBytes)
	case "activity.elided":
		copyPublicInteger(public, "dropped", value["dropped"])
	case "preset.peer":
		role, ok := value["role"].(string)
		if !ok || !workerproto.ValidJobRoleName(role) || secretReason(role) != "" {
			return nil, false
		}
		public["role"] = role
		copyEnum(public, "mode", value["mode"], "consult", "delegate", "native")
		copyEnum(public, "status", value["status"], "answered", "failed", "not_called", "unknown")
		copyPublicInteger(public, "failed_attempts", value["failed_attempts"])
		if len(public) != 4 {
			return nil, false
		}
	case "provider.backoff":
		copyPublicInteger(public, "attempt", value["attempt"])
		copyPublicInteger(public, "retry_after_seconds", value["retry_after_seconds"])
		copyPublicText(public, "target", value["target"], 256)
		copyPublicText(public, "next_target", value["next_target"], 256)
		copyPublicTime(public, "reset_at", value["reset_at"])
		copyPublicTime(public, "all_limited_until", value["all_limited_until"])
	case "provider.alive":
		copyPublicInteger(public, "frames", value["frames"])
		copyPublicInteger(public, "bytes", value["bytes"])
	case "prompt.sent":
		if !copyPromptRecord(public, value, narrated.root) {
			return nil, false
		}
	case "network":
		// One sealed filtered run's refusals, exactly as the daemon grouped them. The daemon
		// already applied the policy's destination projection before it appended the event —
		// a withheld destination arrives here as the literal "name withheld" — so this copy
		// bounds and types the fields and adds no disclosure of its own.
		if version, ok := value["version"].(float64); !ok || version != 1 {
			return nil, false
		}
		public["version"] = int64(1)
		copyPublicText(public, "run_id", value["run_id"], 256)
		copyPublicText(public, "allowed_traffic", value["allowed_traffic"], 512)
		copyPublicText(public, "evidence_id", value["evidence_id"], 256)
		copyPublicInteger(public, "omitted_destinations", value["omitted_destinations"])
		if truncated, ok := value["detail_truncated"].(bool); ok && truncated {
			public["detail_truncated"] = true
		}
		public["denials"] = copyNetworkDenials(value["denials"])
		public["alerts"] = copyPublicTexts(value["alerts"], maximumNetworkAlerts, 512)
	default:
		return nil, false
	}
	encoded, err := narrated.finish()
	return encoded, err == nil
}

// copyToolInput keeps what names a tool — its MCP server, tool and operation —
// whatever else happens to the input, then the input itself as narrated
// evidence: the command a shell step ran, the arguments a tool was given.
func copyToolInput(public map[string]any, narrated *narration, raw any) {
	input, ok := raw.(map[string]any)
	if !ok {
		return
	}
	names := map[string]any{}
	copyPublicText(names, "server", input["server"], 128)
	copyPublicText(names, "tool", input["tool"], 128)
	if arguments, ok := input["arguments"].(map[string]any); ok {
		copyPublicText(names, "operation", arguments["action_id"], 128)
	}
	if _, ok := names["operation"]; !ok {
		copyPublicText(names, "operation", input["action_id"], 128)
	}
	if _, ok := names["operation"]; !ok {
		copyPublicText(names, "operation", input["operation"], 128)
	}
	narrated.evidence("input", input)
	if evidence, ok := public["input"].(map[string]any); ok {
		for key, value := range names {
			evidence[key] = value
		}
	} else if len(names) > 0 {
		// A withheld input still says which tool it was.
		public["input"] = names
	}
}

// planEntries keeps each plan step's words, state and priority; a step whose
// words scan as carrying a likely secret keeps its state and says it was
// withheld.
func planEntries(entries []any, narrated *narration) []map[string]any {
	steps := make([]map[string]any, 0, min(len(entries), maximumPlanSteps))
	for _, raw := range entries[:min(len(entries), maximumPlanSteps)] {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		step := map[string]any{}
		copyPublicText(step, "status", entry["status"], 32)
		copyPublicText(step, "priority", entry["priority"], 32)
		content, _ := entry["content"].(string)
		content = narrated.withoutRoot(strings.ToValidUTF8(content, "�"))
		switch {
		case strings.TrimSpace(content) == "" || strings.ContainsRune(content, 0):
		case secretReason(content) != "":
			step["withheld"] = secretReason(content)
		default:
			step["content"] = utf8Prefix(content, maximumNarrationTitleBytes)
		}
		steps = append(steps, step)
	}
	return steps
}

const (
	maximumNetworkDenials = 32
	maximumNetworkAlerts  = 16
)

// copyNetworkDenials keeps the grouped refusals a `network` event carries: destination as the
// daemon disclosed it, the basis word, and the grouped count. Anything that is not exactly that
// shape is dropped rather than guessed at.
func copyNetworkDenials(raw any) []map[string]any {
	denials := []map[string]any{}
	entries, ok := raw.([]any)
	if !ok {
		return denials
	}
	for _, entry := range entries {
		if len(denials) == maximumNetworkDenials {
			break
		}
		value, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		denial := map[string]any{}
		copyPublicText(denial, "destination", value["destination"], 512)
		copyEnum(denial, "basis", value["basis"], "dns", "tls", "socket", "admission", "unknown")
		copyPublicInteger(denial, "count", value["count"])
		if len(denial) != 3 {
			continue
		}
		denials = append(denials, denial)
	}
	return denials
}

func copyPublicTexts(raw any, maximumItems, maximumBytes int) []string {
	texts := []string{}
	entries, ok := raw.([]any)
	if !ok {
		return texts
	}
	for _, entry := range entries {
		if len(texts) == maximumItems {
			break
		}
		holder := map[string]any{}
		copyPublicText(holder, "text", entry, maximumBytes)
		if text, ok := holder["text"].(string); ok {
			texts = append(texts, text)
		}
	}
	return texts
}

func copyPublicText(target map[string]any, key string, raw any, maximum int) {
	value, ok := raw.(string)
	if !ok || value == "" || len(value) > maximum || strings.ContainsRune(value, '\x00') {
		return
	}
	target[key] = strings.ToValidUTF8(value, "�")
}

func copyEnum(target map[string]any, key string, raw any, allowed ...string) {
	value, ok := raw.(string)
	if !ok {
		return
	}
	for _, candidate := range allowed {
		if value == candidate {
			target[key] = value
			return
		}
	}
}

func copyPublicInteger(target map[string]any, key string, raw any) {
	value, ok := raw.(float64)
	if ok && value >= 0 && value <= 1<<53 && value == float64(int64(value)) {
		target[key] = int64(value)
	}
}

func copyPublicTime(target map[string]any, key string, raw any) {
	value, ok := raw.(string)
	if !ok {
		return
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err == nil {
		target[key] = parsed.UTC().Format(time.RFC3339)
	}
}

func eventBatchBudget(base workerproto.Poll) int {
	base.EventBatches = []workerproto.EventBatch{}
	encoded, err := encodeWireJSON(base)
	if err != nil || len(encoded) >= workerproto.MaxDocumentBytes {
		return 0
	}
	// The payload count excludes event/batch JSON framing. Reserve enough for
	// the maximum 100 small envelopes and the document terminator.
	return max(workerproto.MaxDocumentBytes-len(encoded)-(64<<10), 0)
}

func pollFits(poll workerproto.Poll) bool {
	encoded, err := encodeWireJSON(poll)
	return err == nil && len(encoded) <= workerproto.MaxDocumentBytes
}
