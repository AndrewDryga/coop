// Package session contains the durable, transport-neutral remote-session core.
package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	SchemaVersion = 27
	// OldestSchemaVersion is the oldest store schema Open still converts. A store below it is
	// refused with the schema that converts it (.agent/kb/rules/one-upgrade-for-old-state.md).
	// Raise it only once every known store has passed that waypoint, together with the card.
	OldestSchemaVersion = 26

	MaxIDBytes             = 256
	MaxMethodBytes         = 128
	MaxIdempotencyKeyBytes = 256
	MaxTargetBytes         = 512
	MaxExternalRefBytes    = 512
	// A transport backstop, not the working ceiling of a turn: every ladder model accepts far larger
	// inputs and callers bound their sources themselves. At 64 KiB Responder trimmed context on
	// every turn.
	MaxPromptBytes = 256 << 10
	// Output contracts are control data, not prompt text. Keep one exact schema
	// beside the turn so the completion boundary can enforce it after a restart.
	MaxOutputSchemaBytes      = 256 << 10
	MaxOutputContractAttempts = 3
	// Four customer files plus one caller-supplied machine-readable contract.
	MaxTurnArtifacts        = 5
	MaxArtifactBytes        = 8 << 20
	MaxTurnArtifactBytes    = 8 << 20
	MaxArtifactNameBytes    = 255
	MaxEventPayloadBytes    = 256 << 10
	MaxOperationResultBytes = 2 << 20
	MaxErrorDetailBytes     = 4 << 10

	MaxTurnsLimit         = 10000
	MaxQueuedTurnsLimit   = 1000
	MaxQueuedBytesLimit   = 64 << 20
	DefaultMaxTurns       = 100
	DefaultMaxQueuedTurns = 20
	DefaultMaxQueuedBytes = 1 << 20
	DefaultTurnTimeout    = time.Hour
	MaxTurnTimeout        = 24 * time.Hour
	DefaultMaxPatchBytes  = 1 << 20
	MaxPatchBytesLimit    = 1 << 20
)

type OperationState string

const (
	OperationReserved  OperationState = "reserved"
	OperationRunning   OperationState = "running"
	OperationSucceeded OperationState = "succeeded"
	OperationFailed    OperationState = "failed"
	OperationUncertain OperationState = "uncertain"
)

type SessionState string

const (
	SessionOpen      SessionState = "open"
	SessionExhausted SessionState = "exhausted"
	SessionClosed    SessionState = "closed"
	SessionDiscarded SessionState = "discarded"
)

type ActivityState string

const (
	ActivityParked   ActivityState = "parked"
	ActivityStarting ActivityState = "starting"
	ActivityRunning  ActivityState = "running"
)

type TurnState string

const (
	TurnQueued             TurnState = "queued"
	TurnStarting           TurnState = "starting"
	TurnRunning            TurnState = "running"
	TurnAwaitingValidation TurnState = "awaiting_validation"
	TurnCompleted          TurnState = "completed"
	TurnFailed             TurnState = "failed"
	TurnCancelled          TurnState = "cancelled"
	TurnInterrupted        TurnState = "interrupted"
	TurnBudgetExhausted    TurnState = "budget_exhausted"
)

type SendState string

const (
	SendStateNone   SendState = "none"
	SendStateIntent SendState = "intent"
	SendStateSent   SendState = "sent"
)

type StopReason string

const (
	StopEndTurn     StopReason = "end_turn"
	StopCancelled   StopReason = "cancelled"
	StopError       StopReason = "error"
	StopInterrupted StopReason = "interrupted"
	StopBudget      StopReason = "budget"
	// The agent stopped early but still answered: the turn completes with the partial reply,
	// and the reason tells a controller the reply may be cut off or a refusal.
	StopMaxTokens       StopReason = "max_tokens"
	StopMaxTurnRequests StopReason = "max_turn_requests"
	StopRefusal         StopReason = "refusal"
)

// CompletedStopReason reports whether reason may end a completed turn. Empty means end_turn.
func CompletedStopReason(reason StopReason) bool {
	switch reason {
	case "", StopEndTurn, StopMaxTokens, StopMaxTurnRequests, StopRefusal:
		return true
	default:
		return false
	}
}

type EventType string

const (
	EventSessionCreated         EventType = "session.created"
	EventSessionStateChanged    EventType = "session.state_changed"
	EventTurnQueued             EventType = "turn.queued"
	EventTurnStarted            EventType = "turn.started"
	EventAssistantMessage       EventType = "assistant.message"
	EventTurnCompleted          EventType = "turn.completed"
	EventTurnFailed             EventType = "turn.failed"
	EventTurnCancelled          EventType = "turn.cancelled"
	EventTurnInterrupted        EventType = "turn.interrupted"
	EventBudgetExhausted        EventType = "budget.exhausted"
	EventSessionTargetRotated   EventType = "session.target_rotated"
	EventSessionParked          EventType = "session.parked"
	EventSessionClosed          EventType = "session.closed"
	EventWorkspaceDiscarded     EventType = "workspace.discarded"
	EventWorkspaceTaskBound     EventType = "workspace.task_bound"
	EventOutputContractRejected EventType = "output_contract.rejected"
	EventTurnAwaitingValidation EventType = "turn.awaiting_validation"
	// EventPromptSent records what one session/prompt carried, at the send:
	// the caller's prompt and output schema by digest, and the text Coop wrote
	// around them as sent (sessionsvc/prompt_record.go). A caller showing its
	// prompt showed only its own half: the output contract, a correction and
	// the output-folder note reached the model unrecorded (2026-10-15).
	EventPromptSent EventType = "prompt.sent"
	EventPresetPeer EventType = "preset.peer"

	// Activity events narrate what the model did inside a turn. Everything
	// above is a lifecycle fact Coop decided; these are observations of the
	// agent, forwarded so a caller can show the work instead of a stopwatch.
	//
	// They are appended from the ACP frame loop and always land before the
	// turn's own terminal event, because a caller that stops polling at
	// turn.completed would never see anything sequenced after it.
	EventToolStarted    EventType = "tool.started"
	EventToolCompleted  EventType = "tool.completed"
	EventModelPlan      EventType = "model.plan"
	EventModelThought   EventType = "model.thought"
	EventModelProgress  EventType = "model.progress"
	EventPermission     EventType = "permission.decided"
	EventActivityElided EventType = "activity.elided"
	// EventProviderBackoff narrates a rate-limit decision mid-turn: a rung
	// marked cooling, the rotation taken or refused, and the reset the
	// provider promised. It lets a client watching the event stream tell a
	// model waiting out a 429 from a dead transport.
	EventProviderBackoff EventType = "provider.backoff"
	// EventProviderAlive is the transport's own pulse: frames are still
	// arriving from the provider child, and nothing higher-level has been
	// narrated for a while. provider.backoff covers the limit Coop's own ladder
	// decided on; it says nothing about a provider CLI retrying 429s INSIDE
	// itself, which is what most of the 2026-08-15 storm actually was — that
	// turn streams, makes no tool calls, and produces no events at all. Emitted
	// at most once per window and never alongside activity that already said
	// the same thing, so a crawling turn stays distinguishable from a dead one
	// without narrating twice.
	EventProviderAlive EventType = "provider.alive"
	// EventNetwork carries one sealed filtered run's networking outcome: the
	// destinations the box could not reach, grouped, plus any alert the
	// detectors raised. It is appended only for a run that hit the boundary —
	// a quiet run costs no event — so a Responder watching this stream learns
	// about a refusal without polling, and never sees a per-turn heartbeat.
	EventNetwork EventType = "network"
)

type ErrorCode string

const (
	CodeInvalidRequest          ErrorCode = "invalid_request"
	CodeIdempotencyConflict     ErrorCode = "idempotency_conflict"
	CodeOperationNotFound       ErrorCode = "operation_not_found"
	CodeOperationFenced         ErrorCode = "operation_fenced"
	CodeOperationUncertain      ErrorCode = "operation_uncertain"
	CodeOperationIntentConflict ErrorCode = "operation_intent_conflict"
	CodeSessionNotFound         ErrorCode = "session_not_found"
	CodeTurnNotFound            ErrorCode = "turn_not_found"
	CodeRevisionConflict        ErrorCode = "revision_conflict"
	CodeInvalidSessionState     ErrorCode = "invalid_session_state"
	CodeQueueFull               ErrorCode = "queue_full"
	CodeBudgetExhausted         ErrorCode = "budget_exhausted"
	CodeTurnNotRunnable         ErrorCode = "turn_not_runnable"
	CodeNativeSessionConflict   ErrorCode = "native_session_conflict"
	CodeTurnInterrupted         ErrorCode = "turn_interrupted"
	CodeEventPayloadTooLarge    ErrorCode = "event_payload_too_large"
	CodeDiscardPlanStale        ErrorCode = "discard_plan_stale"
	CodeRepositoryUnavailable   ErrorCode = "repository_unavailable"
	// CodeNetworkUnavailable means the host's own network authority could not answer: no
	// approval for this project yet, no completed `coop net setup`, or a policy that disagrees
	// with the remembered posture. The caller cannot fix any of those — an operator must.
	CodeNetworkUnavailable ErrorCode = "network_unavailable"
	// CodeNetworkFingerprintMismatch means the create pinned a network reach this host no longer
	// resolves to: an approval was edited between the placement and the create. Nothing was
	// journaled — the caller re-reads the daemon's published fingerprint and places again.
	CodeNetworkFingerprintMismatch ErrorCode = "network_fingerprint_mismatch"
	CodeOutputContractFailed       ErrorCode = "output_contract_failed"
	CodeSessionCleanupError        ErrorCode = "session_cleanup_error"
	// CodeStorageUnavailable refuses a NEW workspace because the worker's volume is under the
	// configured pressure limits. It is retryable and names its cause: control, cleanup and
	// recovery of work that already exists keep running while it holds.
	CodeStorageUnavailable ErrorCode = "storage_unavailable"
	CodeInternal           ErrorCode = "internal_error"
)

// The discard refusals a controller can act on: the plan matches the workspace, but it was made
// without the acknowledgement that workspace's work needs. They are fixed sentences, so
// PublicErrorDetail can let exactly these through and still hide every other discard detail.
const (
	DiscardNeedsAcceptDirty = "discard plan lacks accept_dirty: the workspace has uncommitted work; " +
		"make a new plan with accept_dirty to destroy it"
	DiscardNeedsAcceptUnmerged = "discard plan lacks accept_unmerged: the workspace has commits its parent does not; " +
		"make a new plan with accept_unmerged to destroy them"
	DiscardNeedsAcceptDirtyAndUnmerged = "discard plan lacks accept_dirty and accept_unmerged: the workspace has " +
		"uncommitted work and commits its parent does not; make a new plan with both to destroy them"
)

// PublicErrorDetail removes implementation details that must not cross the
// session API boundary or be retained in compact idempotency receipts.
func PublicErrorDetail(code ErrorCode, detail string) string {
	switch code {
	case "":
		return ""
	case CodeInternal:
		return "internal operation failure"
	case CodeDiscardPlanStale:
		switch detail {
		case DiscardNeedsAcceptDirty, DiscardNeedsAcceptUnmerged, DiscardNeedsAcceptDirtyAndUnmerged:
			return detail
		}
		return "discard plan no longer matches workspace state"
	case CodeSessionCleanupError:
		return "session runtime cleanup is temporarily unavailable"
	default:
		return detail
	}
}

type Error struct {
	Code   ErrorCode
	Detail string
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Detail
}

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && e.Code == t.Code
}

func CodeOf(err error) ErrorCode {
	var storeErr *Error
	if errors.As(err, &storeErr) {
		return storeErr.Code
	}
	return ""
}

var (
	ErrIdempotencyConflict     = &Error{Code: CodeIdempotencyConflict}
	ErrOperationNotFound       = &Error{Code: CodeOperationNotFound}
	ErrOperationUncertain      = &Error{Code: CodeOperationUncertain}
	ErrOperationIntentConflict = &Error{Code: CodeOperationIntentConflict}
	ErrSessionNotFound         = &Error{Code: CodeSessionNotFound}
	ErrTurnNotFound            = &Error{Code: CodeTurnNotFound}
	ErrQueueFull               = &Error{Code: CodeQueueFull}
	ErrBudgetExhausted         = &Error{Code: CodeBudgetExhausted}
)

type Operation struct {
	ID             string
	Method         string
	IdempotencyKey string
	RequestHash    string
	State          OperationState
	ResourceType   string
	ResourceID     string
	Result         []byte
	ErrorCode      ErrorCode
	ErrorDetail    string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type Session struct {
	ID          string `json:"id"`
	ExternalRef string `json:"external_ref"`
	Target      string `json:"target"`
	// JobDocument is the controller's immutable execution authority for a v2 worker session.
	// A row from before jobs leaves both job fields empty. The document stays private:
	// public session responses expose only its digest, never source-transfer descriptors.
	JobDocument json.RawMessage `json:"-"`
	JobRef      string          `json:"job_ref,omitempty"`
	JobDigest   string          `json:"job_digest,omitempty"`
	ProjectEnv  bool            `json:"project_env"`
	ProjectMCP  bool            `json:"project_mcp"`
	// ControllerTools is controller-owned authority the canonical session row keeps privately.
	// It never rides in JSON: operation receipts and replays carry ControllerToolsDigest instead,
	// so the bearer is stored exactly once.
	ControllerTools       *ControllerTools      `json:"-"`
	ControllerToolsDigest string                `json:"controller_tools_digest,omitempty"`
	WorkspaceTask         *WorkspaceTaskBinding `json:"workspace_task,omitempty"`
	// Mode is the execution mode the session was created under, fixed for its life. Only "normal"
	// runs; the service quarantines a stored row with any other value, blank included.
	Mode                string                       `json:"mode"`
	RepositoryReadOnly  bool                         `json:"repository_read_only"`
	Repository          string                       `json:"repository"`
	Workspace           string                       `json:"workspace"`
	ForkName            string                       `json:"fork_name"`
	ForkGeneration      string                       `json:"fork_generation,omitempty"`
	BaseCommit          string                       `json:"base_commit"`
	RepositoryFreshness []RepositoryFreshnessReceipt `json:"repository_freshness,omitempty"`
	Source              *SourceBinding               `json:"source,omitempty"`
	Companions          []CompanionRepository        `json:"companions,omitempty"`
	NativeSessionID     string                       `json:"native_session_id"`
	// Network is this session's frozen egress posture. NetworkFingerprint and
	// NetworkQualification are the owner-keyed snapshot and host setup record a
	// filtered session's every run must match; both stay empty for open/none.
	NetworkMode          string        `json:"network_mode"`
	NetworkFingerprint   string        `json:"network_fingerprint,omitempty"`
	NetworkQualification string        `json:"network_qualification,omitempty"`
	TurnTimeout          time.Duration `json:"turn_timeout"`
	MaxPatchBytes        int           `json:"max_patch_bytes"`
	Revision             int64         `json:"revision"`
	State                SessionState  `json:"state"`
	Activity             ActivityState `json:"activity"`
	MaxTurns             int           `json:"max_turns"`
	MaxQueuedTurns       int           `json:"max_queued_turns"`
	MaxQueuedBytes       int           `json:"max_queued_bytes"`
	TurnsUsed            int           `json:"turns_used"`
	QueuedTurnCount      int           `json:"queued_turn_count"`
	QueuedPromptBytes    int           `json:"queued_prompt_bytes"`
	ActiveTurnID         string        `json:"active_turn_id"`
	LastEventSequence    int64         `json:"last_event_sequence"`
	CreatedAt            time.Time     `json:"created_at"`
	UpdatedAt            time.Time     `json:"updated_at"`
}

// RepositoryFreshnessReceipt is the non-secret proof of which revision a session's
// repository was resolved to. RemoteIdentity is the configured remote alias, never
// its potentially credential-bearing URL.
type RepositoryFreshnessReceipt struct {
	Version               int       `json:"version"`
	Name                  string    `json:"name"`
	RequestedRevision     string    `json:"requested_revision"`
	ResolvedRevision      string    `json:"resolved_revision"`
	WorkspaceBaseRevision string    `json:"workspace_base_revision,omitempty"`
	FetchedAt             time.Time `json:"fetched_at"`
	RemoteIdentity        string    `json:"remote_identity"`
	StaleBaseStatus       string    `json:"stale_base_status"`
	StaleBaseRevision     string    `json:"stale_base_revision,omitempty"`
}

// WorkspaceTaskBinding is the immutable durable identity of the host-approved task projected
// into this session workspace. State and checkbox completion remain filesystem facts and travel
// in checkpoints; the session row binds those facts to one exact approved draft.
type WorkspaceTaskBinding struct {
	QueueID     string `json:"queue_id"`
	TaskID      string `json:"task_id"`
	ID          string `json:"id"`
	OfferRef    string `json:"offer_ref"`
	DraftSHA256 string `json:"draft_sha256"`
}

// ControllerTools is one controller-owned MCP endpoint bound at session
// creation. It is not arbitrary MCP configuration: the caller cannot name a
// command, environment variable, or local path, and the endpoint shape is
// validated before persistence.
type ControllerTools struct {
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
}

// ControllerToolsDigest is safe to expose in the public session projection:
// it proves the exact endpoint and bearer digest without revealing the bearer.
func ControllerToolsDigest(value *ControllerTools) string {
	if value == nil {
		return ""
	}
	token := sha256.Sum256([]byte(value.Token))
	combined := sha256.Sum256([]byte(value.Endpoint + "\x00" + hex.EncodeToString(token[:])))
	return hex.EncodeToString(combined[:])
}

// SourceKind is the closed set of sources a caller may select INSIDE the repository its
// job authorizes. It names no repository, path, remote, URL or raw ref: every ref derives from
// the job's remote plus one bounded selector value.
type SourceKind string

const (
	// SourceDefault is the job's remote and default branch.
	SourceDefault SourceKind = "default"
	// SourceBranch derives refs/heads/<name> and nothing else.
	SourceBranch SourceKind = "branch"
	// SourcePullRequest derives refs/pull/<number>/head and nothing else.
	SourcePullRequest SourceKind = "pull_request"
	// SourceCommit names one complete object id, proven by a remote fetch every time.
	SourceCommit SourceKind = "commit"
)

// MaxSourceBranchBytes bounds a selected branch name.
const MaxSourceBranchBytes = 240

// MaxSourcePullRequestNumber bounds a selected pull-request number. It is far above any real
// repository's numbering and keeps the derived ref short and obviously finite.
const MaxSourcePullRequestNumber = 10_000_000

// SourceSelector is the complete request union for choosing a session's source. Exactly one
// kind-specific field may be set, and ExpectedHeadCommit is HOST-owned evidence rather than a
// model field: trusted ingress may pin the pull-request head it observed so a push racing
// session creation fails closed instead of silently changing the approved source.
type SourceSelector struct {
	Kind               SourceKind `json:"kind"`
	Name               string     `json:"name,omitempty"`
	Number             int        `json:"number,omitempty"`
	SHA                string     `json:"sha,omitempty"`
	ExpectedHeadCommit string     `json:"expected_head_commit,omitempty"`
}

// ValidateSourceSelectorShape is the transport-neutral half of selector validation: the union
// discriminator, per-kind field exclusivity, and bounds. It deliberately runs no subprocess, so
// the durable store can repeat it as its final boundary.
func ValidateSourceSelectorShape(selector SourceSelector) error {
	invalid := func(detail string) error {
		return &Error{Code: CodeInvalidRequest, Detail: detail}
	}
	switch selector.Kind {
	case SourceDefault:
		if selector.Name != "" || selector.Number != 0 || selector.SHA != "" || selector.ExpectedHeadCommit != "" {
			return invalid("the default source takes no selector value")
		}
	case SourceBranch:
		if selector.Number != 0 || selector.SHA != "" || selector.ExpectedHeadCommit != "" {
			return invalid("a branch source takes only a branch name")
		}
		if !validSourceBranchName(selector.Name) {
			return invalid("branch source requires a bounded Git branch name")
		}
	case SourcePullRequest:
		if selector.Name != "" || selector.SHA != "" {
			return invalid("a pull request source takes only a number and optional expected head")
		}
		if selector.Number < 1 || selector.Number > MaxSourcePullRequestNumber {
			return invalid(fmt.Sprintf("pull request source requires a number between 1 and %d", MaxSourcePullRequestNumber))
		}
		if selector.ExpectedHeadCommit != "" && !validGitObjectID(selector.ExpectedHeadCommit) {
			return invalid("pull request expected head must be a complete lowercase object id")
		}
	case SourceCommit:
		if selector.Name != "" || selector.Number != 0 || selector.ExpectedHeadCommit != "" {
			return invalid("a commit source takes only a complete object id")
		}
		if !validGitObjectID(selector.SHA) {
			return invalid("commit source requires a complete lowercase 40- or 64-character object id")
		}
	default:
		return invalid("source kind must be default, branch, pull_request or commit")
	}
	return nil
}

func validSourceBranchName(name string) bool {
	if name == "" || len(name) > MaxSourceBranchBytes || name[0] == '-' {
		return false
	}
	if !validBoundedText(name, MaxSourceBranchBytes) || strings.ContainsAny(name, "\r\n") {
		return false
	}
	return true
}

// SourceBindingVersion is the version every binding Coop resolves carries. It is independent of
// the freshness receipt version beside it: a receipt proves the remote was contacted, a binding
// states which exact objects the session was admitted on.
const SourceBindingVersion = 1

// SourceBinding is the immutable version-1 source identity of one session, resolved by the
// controller BEFORE the workspace exists. Repository authority remains in the session's job; this
// records only the refs that job derives, the exact objects, and when they were proven. It never
// carries a remote URL or credential.
//
// SelectedRef is null for an exact commit, which has no advertised ref to name. For the default
// source the selected and default identities are equal. BaseCommit is the merge base of the
// pinned default head and the selected head, so a review baseline always represents divergence
// from the configured default branch rather than an invented ancestor.
type SourceBinding struct {
	Version        int            `json:"version"`
	Kind           SourceKind     `json:"kind"`
	Requested      SourceSelector `json:"requested"`
	RemoteIdentity string         `json:"remote_identity"`
	DefaultRef     string         `json:"default_ref"`
	DefaultCommit  string         `json:"default_commit"`
	SelectedRef    *string        `json:"selected_ref"`
	SelectedCommit string         `json:"selected_commit"`
	BaseCommit     string         `json:"base_commit"`
	// AdmittedTree is the tree the workspace was admitted with. It is omitted only on a binding
	// migrated from a pre-selector pull-request session, whose durable columns prove every other
	// field but never recorded a tree.
	AdmittedTree string    `json:"admitted_tree,omitempty"`
	ResolvedAt   time.Time `json:"resolved_at"`
	// PullRequestNumber and PullRequestExpectedHead preserve the kind-specific evidence of a
	// pull-request selection inside the one generic binding.
	PullRequestNumber       int    `json:"pull_request_number,omitempty"`
	PullRequestExpectedHead string `json:"pull_request_expected_head,omitempty"`
}

// SelectedRefValue reads the derived ref, or "" for an exact commit that has none.
func (b *SourceBinding) SelectedRefValue() string {
	if b == nil || b.SelectedRef == nil {
		return ""
	}
	return *b.SelectedRef
}

// ValidateSourceBinding is the durable boundary for a resolved binding. It proves the binding is
// self-consistent — the derived ref really is the one its kind and request imply, the object ids
// are complete, and the kind-specific evidence agrees with the request — so a controller that
// later re-validates the same fields can never be answered with a binding this daemon invented.
func ValidateSourceBinding(binding SourceBinding) error {
	invalid := func(detail string) error {
		return &Error{Code: CodeInvalidRequest, Detail: "source binding is invalid: " + detail}
	}
	if binding.Version != SourceBindingVersion {
		return invalid("unsupported version")
	}
	if err := ValidateSourceSelectorShape(binding.Requested); err != nil {
		return invalid("requested selector is malformed")
	}
	if binding.Kind != binding.Requested.Kind {
		return invalid("kind disagrees with the requested selector")
	}
	if !validSourceRemoteIdentity(binding.RemoteIdentity) {
		return invalid("remote identity must be a configured remote name")
	}
	if !validBoundedText(binding.DefaultRef, MaxBindingBytes) || !strings.HasPrefix(binding.DefaultRef, "refs/heads/") {
		return invalid("default ref must be a configured branch ref")
	}
	for _, object := range []string{binding.DefaultCommit, binding.SelectedCommit, binding.BaseCommit} {
		if !validGitObjectID(object) {
			return invalid("commit identities must be complete lowercase object ids")
		}
	}
	if binding.AdmittedTree != "" && !validGitObjectID(binding.AdmittedTree) {
		return invalid("admitted tree must be a complete lowercase object id")
	}
	if binding.ResolvedAt.IsZero() {
		return invalid("resolution time is required")
	}
	selected := binding.SelectedRefValue()
	if selected != "" && !validBoundedText(selected, MaxBindingBytes) {
		return invalid("selected ref is outside bounds")
	}
	switch binding.Kind {
	case SourceDefault:
		if binding.SelectedRef == nil || selected != binding.DefaultRef ||
			binding.SelectedCommit != binding.DefaultCommit || binding.BaseCommit != binding.DefaultCommit {
			return invalid("the default source must equal the configured default identity")
		}
	case SourceBranch:
		if binding.SelectedRef == nil || selected != "refs/heads/"+binding.Requested.Name {
			return invalid("branch ref must be derived from the requested branch name")
		}
	case SourcePullRequest:
		if binding.SelectedRef == nil || selected != fmt.Sprintf("refs/pull/%d/head", binding.Requested.Number) {
			return invalid("pull request ref must be derived from the requested number")
		}
		if binding.PullRequestNumber != binding.Requested.Number {
			return invalid("pull request number disagrees with the requested selector")
		}
		if binding.PullRequestExpectedHead != binding.Requested.ExpectedHeadCommit {
			return invalid("pull request expected head disagrees with the requested selector")
		}
		if binding.PullRequestExpectedHead != "" && binding.PullRequestExpectedHead != binding.SelectedCommit {
			return invalid("pull request expected head disagrees with the selected commit")
		}
	case SourceCommit:
		if binding.SelectedRef != nil {
			return invalid("an exact commit names no ref")
		}
		if binding.SelectedCommit != binding.Requested.SHA {
			return invalid("selected commit disagrees with the requested object id")
		}
	}
	if binding.Kind != SourcePullRequest && (binding.PullRequestNumber != 0 || binding.PullRequestExpectedHead != "") {
		return invalid("pull request evidence belongs only to a pull request source")
	}
	return nil
}

func validSourceRemoteIdentity(remote string) bool {
	if remote == "" || len(remote) > 128 || remote[0] == '-' {
		return false
	}
	for _, r := range remote {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// CompanionRepository is a job-selected repository snapshot available read-only
// during a session. Repository and Workspace are durable host bindings and are omitted from the
// public HTTP DTO; BaseCommit is the immutable identity presented to clients.
type CompanionRepository struct {
	Name       string `json:"name"`
	Repository string `json:"repository"`
	Workspace  string `json:"workspace"`
	BaseCommit string `json:"base_commit"`
}

type Turn struct {
	ID               string           `json:"id"`
	SessionID        string           `json:"session_id"`
	Ordinal          int64            `json:"ordinal"`
	IdempotencyKey   string           `json:"idempotency_key"`
	RequestHash      string           `json:"request_hash"`
	State            TurnState        `json:"state"`
	SendState        SendState        `json:"send_state"`
	Prompt           string           `json:"prompt"`
	Artifacts        []InputArtifact  `json:"-"`
	OutputArtifacts  []OutputArtifact `json:"output_artifacts,omitempty"`
	QueuedAt         time.Time        `json:"queued_at"`
	StartedAt        time.Time        `json:"started_at"`
	FinishedAt       time.Time        `json:"finished_at"`
	StopReason       StopReason       `json:"stop_reason"`
	AssistantMessage string           `json:"assistant_message"`
	ErrorCode        ErrorCode        `json:"error_code"`
	ErrorDetail      string           `json:"error_detail"`
	Usage            Usage            `json:"usage,omitzero"`
	// MinTargetIndex is the escalation floor the turn was admitted with, carried
	// durably because the runner reads it on a lease that may happen after a
	// controller restart — the floor has to survive the crash the same way the
	// prompt does.
	MinTargetIndex int `json:"min_target_index,omitempty"`
	// RewindTarget explicitly starts this turn on the ladder's first rung. An
	// omitted floor cannot express that: ordinary turns inherit the session's
	// durable current target, which may already be a higher rung.
	RewindTarget bool `json:"rewind_target,omitempty"`
	// OutputContract is durable execution control data. It is deliberately not
	// serialized in public turn results; callers already hold the schema, while
	// exposing it would turn every poll into a large response.
	OutputContract *OutputContract `json:"-"`
	Candidate      *TurnCandidate  `json:"candidate,omitempty"`
	// RejectedCandidate is private repair input when failover loses the native transcript.
	RejectedCandidate string `json:"-"`
	CandidateSHA256   string `json:"-"`
	ValidationAttempt int    `json:"validation_attempt,omitempty"`
	ValidationError   string `json:"validation_error,omitempty"`
	ValidationReceipt string `json:"validation_receipt,omitempty"`
	// RuntimeRunID is the exact host runtime that last executed this turn. It is
	// internal cleanup authority, not part of the remote API. The runner clears
	// it only after that runtime and its private state have been reaped, so a
	// terminal turn cannot erase the janitor's retry target.
	RuntimeRunID string `json:"-"`
	// ControllerTools is controller-owned authority for exactly this logical
	// turn. It stays private, survives admission/restart, and may differ between
	// turns that reuse one native provider session.
	ControllerTools *ControllerTools `json:"-"`
	// ControllerToolsDigest is populated only when an operation replay comes
	// from a compact receipt. The receipt keeps the public digest without
	// duplicating the private bearer needed by the canonical turn row.
	ControllerToolsDigest string `json:"-"`
}

// SemanticAcceptanceApplied reports that the candidate with this digest was accepted, so a
// retried acceptance can return the settled turn.
func (t Turn) SemanticAcceptanceApplied(digest string) bool {
	return digest != "" && t.State == TurnCompleted && t.ValidationReceipt != "" && t.CandidateSHA256 == digest
}

// SemanticRejectionApplied reports that the candidate with this digest was rejected. Only a
// rejection writes ValidationError, and staging a newer candidate clears it and replaces the
// digest, so the pair holds whether the turn was requeued, is running again, or failed.
func (t Turn) SemanticRejectionApplied(digest string) bool {
	return digest != "" && t.CandidateSHA256 == digest && t.ValidationError != ""
}

// TurnCandidate is a schema-valid result that still needs caller-owned
// semantic validation. It is never copied into AssistantMessage until the
// caller accepts this exact digest.
type TurnCandidate struct {
	Message string `json:"message"`
	SHA256  string `json:"sha256"`
	Attempt int    `json:"attempt"`
}

// Usage is what one turn cost the provider, as its stream reports it.
//
// Cached input is reported separately rather than folded into the input total:
// it is priced differently by every provider, and a caller computing cost from
// a merged figure would overcharge itself.
type Usage struct {
	InputTokens       int     `json:"input_tokens,omitempty"`
	CachedInputTokens int     `json:"cached_input_tokens,omitempty"`
	OutputTokens      int     `json:"output_tokens,omitempty"`
	ReasoningTokens   int     `json:"reasoning_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
	CostRecorded      bool    `json:"cost_recorded,omitempty"`
}

// Recorded reports whether the provider gave us anything. Zero is a real
// answer for a trivial turn, so absence has to be distinguishable from free.
func (u Usage) Recorded() bool {
	return u.InputTokens > 0 || u.CachedInputTokens > 0 ||
		u.OutputTokens > 0 || u.ReasoningTokens > 0 || u.CostRecorded
}

// OutputArtifact is a bounded generated file produced by one completed turn. Public turn
// responses expose metadata only; Data is available through the authenticated artifact endpoint.
type OutputArtifact struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
	Data      []byte `json:"-"`
}

// InputArtifact is opaque user-supplied context attached to one turn. Data is accepted only on
// turn admission and never appears in the public session API or durable operation result.
type InputArtifact struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SHA256    string `json:"sha256"`
	Data      []byte `json:"data"`
}

type Event struct {
	ID         string
	SessionID  string
	Sequence   int64
	TurnID     string
	Type       EventType
	Version    int
	OccurredAt time.Time
	Payload    []byte
}

type CreateSessionRequest struct {
	ID              string           `json:"id"`
	ExternalRef     string           `json:"external_ref"`
	Target          string           `json:"target"`
	JobDocument     json.RawMessage  `json:"job_document,omitempty"`
	JobDigest       string           `json:"job_digest,omitempty"`
	OmitEnv         bool             `json:"omit_env,omitempty"`
	OmitMCP         bool             `json:"omit_mcp,omitempty"`
	ControllerTools *ControllerTools `json:"controller_tools,omitempty"`
	// Mode is the execution mode; empty is normal, the only mode the service still creates.
	Mode                 string                       `json:"mode,omitempty"`
	RepositoryReadOnly   bool                         `json:"repository_read_only,omitempty"`
	Repository           string                       `json:"repository"`
	Workspace            string                       `json:"workspace"`
	ForkName             string                       `json:"fork_name"`
	ForkGeneration       string                       `json:"fork_generation,omitempty"`
	BaseCommit           string                       `json:"base_commit"`
	RepositoryFreshness  []RepositoryFreshnessReceipt `json:"repository_freshness,omitempty"`
	Source               *SourceBinding               `json:"source,omitempty"`
	Companions           []CompanionRepository        `json:"companions,omitempty"`
	NetworkMode          string                       `json:"network_mode,omitempty"`
	NetworkFingerprint   string                       `json:"network_fingerprint,omitempty"`
	NetworkQualification string                       `json:"network_qualification,omitempty"`
	TurnTimeout          time.Duration                `json:"turn_timeout"`
	MaxPatchBytes        int                          `json:"max_patch_bytes"`
	MaxTurns             int                          `json:"max_turns"`
	MaxQueuedTurns       int                          `json:"max_queued_turns"`
	MaxQueuedBytes       int                          `json:"max_queued_bytes"`
}

// SubmitTurnRequest admits one turn. MinTargetIndex is the escalation floor: the
// turn is delivered no lower than that rung of the job's target ladder, for this
// turn only. Zero is absent, which is also rung zero, and the omitempty tag keeps
// it out of CanonicalRequestHash.
type SubmitTurnRequest struct {
	SessionID        string
	ExpectedRevision int64
	Prompt           string
	Artifacts        []InputArtifact
	MinTargetIndex   int              `json:",omitempty"`
	RewindTarget     bool             `json:",omitempty"`
	OutputContract   *OutputContract  `json:",omitempty"`
	ControllerTools  *ControllerTools `json:"controller_tools,omitempty"`
}

// OutputContract declares the exact JSON Schema a turn's final assistant
// message must satisfy. SHA256 binds the caller's bytes through admission,
// persistence, model prompting, and completion validation.
type OutputContract struct {
	JSONSchema                json.RawMessage `json:"json_schema"`
	SHA256                    string          `json:"sha256"`
	RequireSemanticValidation bool            `json:"require_semantic_validation,omitempty"`
}

type StageTurnCandidateRequest struct {
	SessionID         string
	TurnID            string
	Message           string
	SHA256            string
	Attempt           int
	Artifacts         []OutputArtifact
	Usage             Usage
	CumulativeCostUSD float64
	CostRecorded      bool
	// StopReason is the agent's reason for ending the round; empty means end_turn.
	StopReason StopReason
}

// RecordTurnUsageRequest checkpoints token totals for this logical turn and an
// optional cumulative cost observation from its current native provider session.
type RecordTurnUsageRequest struct {
	SessionID         string
	TurnID            string
	Usage             Usage
	CumulativeCostUSD float64
	CostRecorded      bool
}

type RejectTurnCandidateRequest struct {
	SessionID       string
	TurnID          string
	CandidateSHA256 string
	Violations      []string
}

type CancelTurnRequest struct {
	SessionID        string
	TurnID           string
	ExpectedRevision int64
	// Usage merges observed token totals. CostRecorded supplies an optional current native
	// session counter; the store adds only its unaccounted delta. The runner checkpoints
	// observations separately, so the reserved API cancellation request stays unchanged.
	Usage             Usage
	CumulativeCostUSD float64
	CostRecorded      bool
}

type CompleteTurnRequest struct {
	SessionID         string
	TurnID            string
	Message           string
	Artifacts         []OutputArtifact
	Usage             Usage
	CumulativeCostUSD float64
	CostRecorded      bool
	CandidateSHA256   string
	// StopReason is the agent's reason for ending the turn; empty means end_turn. A semantic
	// acceptance leaves it empty and keeps the reason staged with the candidate.
	StopReason StopReason
}

type FailTurnRequest struct {
	SessionID   string
	TurnID      string
	ErrorCode   ErrorCode
	ErrorDetail string
	// Usage merges observed token totals, including updates received before a failed prompt.
	// CostRecorded supplies a current native session counter if its earlier checkpoint failed;
	// already-accounted turn cost is preserved without interpreting it as another raw counter.
	Usage             Usage
	CumulativeCostUSD float64
	CostRecorded      bool
}

type CloseSessionRequest struct {
	SessionID        string
	ExpectedRevision int64
}

type ExtendBudgetRequest struct {
	SessionID        string
	ExpectedRevision int64
	AdditionalTurns  int
}

type AppendEventRequest struct {
	SessionID string
	TurnID    string
	Type      EventType
	Version   int
	Payload   []byte
}

type options struct {
	clock func() time.Time
	id    func(string) string
}

func CanonicalRequestHash(request any) (string, error) {
	b, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("canonical request: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
