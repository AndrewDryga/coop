// Package workerproto defines the product-neutral outbound Coop worker contract.
// Commands forward private Coop API requests; large bodies use authenticated transfers.
package workerproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	Version          = 2
	MaxDocumentBytes = 1 << 20
	SessionEventKind = "session_event"
	MaxBatchItems    = 100
	maxPayloadBytes  = 768 << 10
)

var (
	referencePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
	digestPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commandKinds     = []string{"api_request"}
	workerStates     = []string{"eligible", "busy", "draining", "needs_auth"}
	capacityStates   = []string{"eligible", "busy", "cooldown", "needs_auth"}
	resultStates     = []string{"succeeded", "failed", "uncertain"}
	eventKinds       = []string{"operation", "session", "turn", "candidate", "validation", "workspace", "checkpoint", "capacity", SessionEventKind}
)

type Poll struct {
	Version                int             `json:"version"`
	PollRef                string          `json:"poll_ref"`
	Worker                 WorkerHello     `json:"worker"`
	AcknowledgedCommandIDs []string        `json:"acknowledged_command_ids"`
	CommandResults         []CommandResult `json:"command_results"`
	EventBatches           []EventBatch    `json:"event_batches"`
}

type WorkerHello struct {
	ID              string       `json:"id"`
	WorkspaceRef    string       `json:"workspace_ref"`
	ProtocolVersion string       `json:"protocol_version"`
	BuildVersion    string       `json:"build_version"`
	ClockAt         time.Time    `json:"clock_at"`
	SandboxDigest   string       `json:"sandbox_digest"`
	Capabilities    []Capability `json:"capabilities"`
	Capacity        Capacity     `json:"capacity"`
	State           string       `json:"state"`
	// Storage is OPTIONAL. A worker that cannot measure its own disk keeps polling without it, and
	// a control plane that does not understand it ignores it; neither may treat its absence as an
	// empty disk.
	Storage *Storage `json:"storage,omitempty"`
	// AccountUsage is OPTIONAL in the same way: a worker that has not read its providers yet, or
	// whose daemon predates the report, polls without it. A control plane must accept the field
	// before a worker that sends it connects, because the hello is decoded strictly.
	AccountUsage *AccountUsage `json:"account_usage,omitempty"`
}

type Capability struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type Capacity struct {
	Machine             *MachineCapacity `json:"machine,omitempty"`
	SessionSlotsFree    int              `json:"session_slots_free"`
	SessionSlotsTotal   int              `json:"session_slots_total"`
	TurnSlotsFree       int              `json:"turn_slots_free"`
	TurnSlotsTotal      int              `json:"turn_slots_total"`
	WorkspaceSlotsFree  int              `json:"workspace_slots_free"`
	WorkspaceSlotsTotal int              `json:"workspace_slots_total"`
	State               string           `json:"state"`
	CooldownUntil       *time.Time       `json:"cooldown_until"`
}

// MachineCapacity names the Docker daemon that owns these resources. The
// allocatable budget excludes host headroom. Free subtracts active/warm jobs.
type MachineCapacity struct {
	Daemon          string `json:"daemon"`
	CPUMillis       int64  `json:"cpu_millis"`
	MemoryBytes     int64  `json:"memory_bytes"`
	FreeCPUMillis   int64  `json:"free_cpu_millis"`
	FreeMemoryBytes int64  `json:"free_memory_bytes"`
}

type CommandResult struct {
	CommandID    string          `json:"command_id"`
	State        string          `json:"state"`
	OperationKey string          `json:"operation_key"`
	Resource     json.RawMessage `json:"resource"`
	Error        json.RawMessage `json:"error"`
}

type EventBatch struct {
	SessionRef          string  `json:"session_ref"`
	PlacementGeneration int     `json:"placement_generation"`
	AfterSequence       int64   `json:"after_sequence"`
	Events              []Event `json:"events"`
}

type Event struct {
	Sequence int64           `json:"sequence"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
}

// SessionEvent is Coop's existing bounded public event projection carried
// inside one acknowledged worker event. The outer sequence and this sequence
// must match so neither side can advance a cursor over different data.
type SessionEvent struct {
	ID         string          `json:"id"`
	SessionID  string          `json:"session_id"`
	Sequence   int64           `json:"sequence"`
	TurnID     string          `json:"turn_id,omitempty"`
	Type       string          `json:"type"`
	Version    int             `json:"version"`
	OccurredAt time.Time       `json:"occurred_at"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

type Response struct {
	Version                      int                    `json:"version"`
	PollRef                      string                 `json:"poll_ref"`
	ServerTime                   time.Time              `json:"server_time"`
	AcknowledgedResultCommandIDs []string               `json:"acknowledged_result_command_ids"`
	Commands                     []Command              `json:"commands"`
	EventAcknowledgements        []EventAcknowledgement `json:"event_acknowledgements"`
	// ReportConflict crosses in ReportConflictHeader: a worker refuses a response field it does not know.
	ReportConflict string `json:"-"`
}

// ReportConflictHeader says why the controller did not acknowledge one report of a poll it otherwise
// took. A controller need not send it, and a worker may ignore it.
const ReportConflictHeader = "X-Coop-Report-Conflict"

type Command struct {
	CommandID           string          `json:"command_id"`
	WorkerID            string          `json:"worker_id"`
	SessionRef          string          `json:"session_ref"`
	PlacementGeneration int             `json:"placement_generation"`
	LeaseRef            string          `json:"lease_ref"`
	LeaseExpiresAt      time.Time       `json:"lease_expires_at"`
	Kind                string          `json:"kind"`
	CommandVersion      int             `json:"command_version"`
	Payload             json.RawMessage `json:"payload"`
	IdempotencyKey      string          `json:"idempotency_key"`
}

type EventAcknowledgement struct {
	SessionRef          string `json:"session_ref"`
	PlacementGeneration int    `json:"placement_generation"`
	Sequence            int64  `json:"sequence"`
}

// Validate rechecks one command before a connector persists or executes it.
func (c Command) Validate() error { return c.validate() }

// Validate rechecks one command result before a connector publishes it.
func (r CommandResult) Validate() error { return r.validate() }

func DecodePoll(document []byte) (Poll, error) {
	var poll Poll
	if err := decodeStrict(document, &poll); err != nil {
		if version := declaredVersion(document); version != Version {
			return Poll{}, versionMismatch(version, Version)
		}
		return Poll{}, fmt.Errorf("invalid worker poll: %w%s", err, updateForUnknownField(err, updateController))
	}
	if err := poll.Validate(); err != nil {
		return Poll{}, err
	}
	return poll, nil
}

func DecodeResponse(document []byte) (Response, error) {
	var response Response
	if err := decodeStrict(document, &response); err != nil {
		if version := declaredVersion(document); version != Version {
			return Response{}, versionMismatch(Version, version)
		}
		return Response{}, fmt.Errorf("invalid worker response: %w%s", err, updateForUnknownField(err, updateWorker))
	}
	if err := response.Validate(); err != nil {
		return Response{}, err
	}
	return response, nil
}

// What a person updates when the two sides differ: a worker and its controller are upgraded apart.
const (
	updateWorker     = "update co:op on the worker"
	updateController = "update the controller"
)

func versionMismatch(worker, controller int) error {
	older := updateWorker
	if controller < worker {
		older = updateController
	}
	return fmt.Errorf("the worker speaks worker protocol %d and the controller speaks %d: %s", worker, controller, older)
}

// declaredVersion reads the version of a document this build cannot decode, since another version's
// fields fail the strict decoder before its version is seen. A document that names none counts as ours.
func declaredVersion(document []byte) int {
	header := struct {
		Version int `json:"version"`
	}{Version}
	if len(document) > MaxDocumentBytes || json.Unmarshal(document, &header) != nil {
		return Version
	}
	return header.Version
}

// updateForUnknownField names the side to update when the other one sent a field this one predates.
// encoding/json gives that refusal no type.
func updateForUnknownField(err error, update string) string {
	if strings.Contains(err.Error(), "unknown field") {
		return ": " + update
	}
	return ""
}

func (p Poll) Validate() error {
	if p.Version != Version {
		return versionMismatch(p.Version, Version)
	}
	if err := reference(p.PollRef, 256, "poll_ref"); err != nil {
		return err
	}
	if err := p.Worker.validate(); err != nil {
		return err
	}
	if len(p.AcknowledgedCommandIDs) > MaxBatchItems || len(p.CommandResults) > MaxBatchItems || len(p.EventBatches) > MaxBatchItems {
		return errors.New("worker poll batch exceeds 100 items")
	}
	if err := uniqueReferences(p.AcknowledgedCommandIDs, "acknowledged command id"); err != nil {
		return err
	}
	for _, result := range p.CommandResults {
		if err := result.validate(); err != nil {
			return err
		}
	}
	for _, batch := range p.EventBatches {
		if err := batch.validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks everything in a response but its commands. Each command is validated on its own
// before it runs (Command.Validate), so one the worker does not know, such as a newer controller's,
// can be answered as failed without holding the acknowledgements and the other commands.
func (r Response) Validate() error {
	if r.Version != Version {
		return versionMismatch(Version, r.Version)
	}
	if err := reference(r.PollRef, 256, "poll_ref"); err != nil {
		return err
	}
	if r.ServerTime.IsZero() {
		return errors.New("server_time is required")
	}
	if len(r.AcknowledgedResultCommandIDs) > MaxBatchItems || len(r.Commands) > MaxBatchItems || len(r.EventAcknowledgements) > MaxBatchItems {
		return errors.New("worker response batch exceeds 100 items")
	}
	if err := uniqueReferences(r.AcknowledgedResultCommandIDs, "acknowledged result command id"); err != nil {
		return err
	}
	for _, ack := range r.EventAcknowledgements {
		if err := ack.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (w WorkerHello) validate() error {
	if w.ProtocolVersion != "2" {
		return errors.New("unsupported worker protocol version")
	}
	for field, value := range map[string]string{"worker id": w.ID, "workspace_ref": w.WorkspaceRef, "build_version": w.BuildVersion} {
		if err := reference(value, 256, field); err != nil {
			return err
		}
	}
	if w.ClockAt.IsZero() || !digestPattern.MatchString(w.SandboxDigest) {
		return errors.New("worker clock and sandbox digest are required")
	}
	if !slices.Contains(workerStates, w.State) {
		return errors.New("invalid worker state")
	}
	if len(w.Capabilities) > MaxBatchItems {
		return errors.New("worker capabilities exceed 100 items")
	}
	for _, capability := range w.Capabilities {
		if reference(capability.Name, 256, "capability name") != nil || reference(capability.Version, 128, "capability version") != nil {
			return errors.New("invalid capability advertisement")
		}
	}
	if !uniqueCapabilityNames(w.Capabilities) {
		return errors.New("duplicate worker capability")
	}
	if w.Storage != nil {
		if err := w.Storage.validate(); err != nil {
			return err
		}
	}
	if w.AccountUsage != nil {
		if err := w.AccountUsage.validate(); err != nil {
			return err
		}
	}
	return w.Capacity.Validate()
}

func (c Capacity) Validate() error {
	if m := c.Machine; m != nil && (!digestPattern.MatchString(m.Daemon) || m.CPUMillis <= 0 || m.MemoryBytes <= 0 || m.FreeCPUMillis < 0 || m.FreeMemoryBytes < 0 || m.FreeCPUMillis > m.CPUMillis || m.FreeMemoryBytes > m.MemoryBytes) {
		return errors.New("invalid worker machine capacity")
	}
	if !slots(c.SessionSlotsFree, c.SessionSlotsTotal) || !slots(c.TurnSlotsFree, c.TurnSlotsTotal) || !slots(c.WorkspaceSlotsFree, c.WorkspaceSlotsTotal) {
		return errors.New("invalid worker capacity slots")
	}
	if !slices.Contains(capacityStates, c.State) {
		return errors.New("invalid worker capacity state")
	}
	if (c.State == "cooldown") != (c.CooldownUntil != nil) {
		return errors.New("cooldown timestamp does not match capacity state")
	}
	return nil
}

func (r CommandResult) validate() error {
	if err := reference(r.CommandID, 256, "command id"); err != nil {
		return err
	}
	if err := reference(r.OperationKey, 512, "operation key"); err != nil {
		return err
	}
	if !slices.Contains(resultStates, r.State) {
		return errors.New("invalid command result state")
	}
	resource := nonNullObject(r.Resource)
	failure := nonNullObject(r.Error)
	if r.State == "succeeded" && resource && nullOrOmitted(r.Error) {
		return nil
	}
	if r.State != "succeeded" && nullOrOmitted(r.Resource) && failure {
		return nil
	}
	return errors.New("command result resource/error shape does not match state")
}

func (b EventBatch) validate() error {
	if err := reference(b.SessionRef, 256, "session ref"); err != nil {
		return err
	}
	if b.PlacementGeneration <= 0 || b.AfterSequence < 0 || len(b.Events) > MaxBatchItems {
		return errors.New("invalid event batch identity")
	}
	for index, event := range b.Events {
		if event.Sequence != b.AfterSequence+int64(index)+1 {
			return errors.New("event batch sequence is not contiguous")
		}
		if !slices.Contains(eventKinds, event.Kind) || !event.validPayload() {
			return errors.New("invalid event")
		}
	}
	return nil
}

func (e Event) validPayload() bool {
	if e.Kind != SessionEventKind {
		return boundedObject(e.Payload)
	}
	var sessionEvent SessionEvent
	return decodeStrict(e.Payload, &sessionEvent) == nil && sessionEvent.validate(e.Sequence) == nil
}

// Validate confirms one public session event before the worker publishes it.
func (e SessionEvent) Validate() error { return e.validate(e.Sequence) }

func (e SessionEvent) validate(outerSequence int64) error {
	if reference(e.ID, 1024, "session event id") != nil ||
		reference(e.SessionID, 1024, "session event session id") != nil ||
		(e.TurnID != "" && reference(e.TurnID, 1024, "session event turn id") != nil) ||
		reference(e.Type, 128, "session event type") != nil {
		return errors.New("invalid session event identity")
	}
	if e.Sequence <= 0 || e.Sequence != outerSequence || e.Version <= 0 || e.Version > 65535 || e.OccurredAt.IsZero() {
		return errors.New("invalid session event sequence, version, or time")
	}
	if len(e.Payload) > 0 && !boundedObject(e.Payload) {
		return errors.New("invalid session event payload")
	}
	return nil
}

func (c Command) validate() error {
	// In a fixed order: a command that stays wrong is reported once only while its error reads the same.
	for _, field := range []struct {
		name, value string
		maximum     int
	}{{"command id", c.CommandID, 256}, {"worker id", c.WorkerID, 256}, {"session ref", c.SessionRef, 256},
		{"lease ref", c.LeaseRef, 256}, {"idempotency key", c.IdempotencyKey, 512}} {
		if err := reference(field.value, field.maximum, field.name); err != nil {
			return err
		}
	}
	if c.CommandVersion != Version {
		return versionMismatch(Version, c.CommandVersion)
	}
	if c.PlacementGeneration <= 0 || c.LeaseExpiresAt.IsZero() {
		return errors.New("invalid command generation or lease")
	}
	if !slices.Contains(commandKinds, c.Kind) {
		return errors.New("unknown command kind: " + updateWorker)
	}
	if !boundedObject(c.Payload) {
		return errors.New("invalid command payload")
	}
	return nil
}

func (a EventAcknowledgement) validate() error {
	if err := reference(a.SessionRef, 256, "session ref"); err != nil {
		return err
	}
	if a.PlacementGeneration <= 0 || a.Sequence < 0 {
		return errors.New("invalid event acknowledgement")
	}
	return nil
}

func decodeStrict(document []byte, target any) error {
	if len(document) == 0 || len(document) > MaxDocumentBytes {
		return errors.New("document is empty or oversized")
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("document has trailing data")
	}
	return nil
}

func reference(value string, maximum int, field string) error {
	if len(value) == 0 || len(value) > maximum || !referencePattern.MatchString(value) {
		return fmt.Errorf("invalid %s", field)
	}
	return nil
}

func uniqueReferences(values []string, field string) error {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if err := reference(value, 256, field); err != nil {
			return err
		}
		if _, exists := seen[value]; exists {
			return fmt.Errorf("duplicate %s", field)
		}
		seen[value] = struct{}{}
	}
	return nil
}

func uniqueCapabilityNames(values []Capability) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value.Name]; exists {
			return false
		}
		seen[value.Name] = struct{}{}
	}
	return true
}

func slots(free, total int) bool { return total >= 0 && total <= 10_000 && free >= 0 && free <= total }

func boundedObject(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > maxPayloadBytes {
		return false
	}
	var value map[string]any
	return json.Unmarshal(raw, &value) == nil && value != nil
}

func nonNullObject(raw json.RawMessage) bool {
	return !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && boundedObject(raw)
}

func nullOrOmitted(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
