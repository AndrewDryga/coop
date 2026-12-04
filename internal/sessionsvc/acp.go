package sessionsvc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const (
	sessionACPFrameLimit      = 12 << 20
	sessionACPTranscriptLimit = 4 << 20
	sessionACPMessageLimit    = session.MaxEventPayloadBytes
	sessionACPArtifactLimit   = 1 << 20
	sessionACPTermGrace       = 250 * time.Millisecond
	sessionACPKillGrace       = 750 * time.Millisecond
	// Every child is the `coop fork acp` proxy, which starts its box child in a process group of
	// its own (holding this child's stderr) and, on EOF, stops that group and removes the box.
	// Killing the proxy's group cannot reach the nested one, and cmd.Wait then waits on the stderr
	// it still holds, so the proxy gets this long to stop itself — about a `docker rm` plus slack.
	sessionACPStopGrace = 5 * time.Second
	// A filtered child owns a gateway, its volumes and its own receipt; the exact owner is the
	// only process allowed to seal and remove them. Killing it in a quarter second would leave
	// two running containers and a receipt nothing can ever finalize, so it gets a bounded
	// window to stop itself. Each teardown step is separately bounded inside the child.
	sessionACPFilteredStopGrace = 30 * time.Second
	sessionACPCleanupTimeout    = 2 * time.Second
	// A completed model result is irreversible work, not best-effort cleanup. Under a recovery
	// burst Coop's single SQLite connection can legitimately queue this receipt for a few seconds.
	sessionACPCompletionTimeout = 10 * time.Second
	// sessionRuntimeReapTimeout bounds the docker-facing teardown (box removal, sidecar stop).
	// Separate from the store-call timeout above because `docker rm -f` of a just-killed box on a
	// contended daemon routinely needs more than two seconds — and a slow reap is retried by the
	// per-minute janitor anyway, so the budget only has to be generous enough not to cry wolf.
	sessionRuntimeReapTimeout = 10 * time.Second
	sessionACPWarmLimit       = sessionRuntimeSlots
	// sessionACPWarmCloseConcurrency bounds how many workspaces' warm sessions stop at once on close.
	sessionACPWarmCloseConcurrency = 4
	sessionACPStderrLimit          = 4 << 10
	sessionACPRejectionLimit       = 300
	sessionACPAirVersion           = 1
)

// One initial candidate plus two corrections keeps a broken model from
// burning an unbounded turn while preserving the caller-visible invariant:
// invalid structured output is never a completed turn.
const sessionOutputContractMaxAttempts = session.MaxOutputContractAttempts

const (
	sessionACPProtocolError   session.ErrorCode = "acp_protocol_error"
	sessionACPProcessError    session.ErrorCode = "acp_process_error"
	sessionACPTimeoutError    session.ErrorCode = "acp_timeout"
	sessionACPCancelledError  session.ErrorCode = "acp_cancelled"
	sessionACPAgentError      session.ErrorCode = "acp_agent_error"
	sessionACPQuietError      session.ErrorCode = "acp_quiet"
	sessionACPCredentialError session.ErrorCode = "credential_projection_error"
	sessionACPCleanupError    session.ErrorCode = "session_cleanup_error"
	sessionACPInvalidTarget   session.ErrorCode = "invalid_session_target"
	sessionACPInvalidTurn     session.ErrorCode = "invalid_leased_turn"
	// sessionACPWarmFull refuses a prepare while every warm slot is taken; it frees as one idles out.
	sessionACPWarmFull session.ErrorCode = "warm_limit_reached"
	// sessionACPRateLimited survives to the client only when the whole ladder is cooling: a
	// rung that still has a free sibling is rotated onto it instead, inside the turn.
	sessionACPRateLimited session.ErrorCode = "rate_limited"
)

type sessionACPCommand func(string, ...string) *exec.Cmd

type sessionCancelRequestContextKey struct{}

// sessionCancelRequested reports whether a person asked to cancel the turn ctx runs.
func sessionCancelRequested(ctx context.Context) bool {
	lookup, ok := ctx.Value(sessionCancelRequestContextKey{}).(func() (string, session.CancelTurnRequest, bool))
	if !ok {
		return false
	}
	_, _, requested := lookup()
	return requested
}

type sessionWarmIdleTimeoutContextKey struct{}
type sessionTargetLadderContextKey struct{}

type sessionWarmExecution struct {
	bound      session.Session
	child      *sessionACPProcess
	projection *sessionACPProjection
	expiresAt  time.Time
	timer      *time.Timer
}

type turnCompletionStore interface {
	CompleteTurn(context.Context, session.CompleteTurnRequest) (session.Turn, error)
}

// sessionTurnRunner owns boxed ACP children. A job with warm execution can retain one authenticated
// child across serialized turns; the same Coop fork path still owns box assembly and labels.
type sessionTurnRunner struct {
	service         *Service
	sourceCfg       *config.Config
	stateRoot       string
	store           *session.Store
	completion      turnCompletionStore
	rt              runtime.Runtime
	executable      string
	host            Host
	command         sessionACPCommand
	warmMu          sync.Mutex
	warm            map[string]*sessionWarmExecution
	warming         int
	failedProcesses map[string]*sessionACPProcess
	// Rate-limit cooldowns per session, so a rung limited on one turn is still skipped on the
	// next. Deliberately in memory: the durable Session.Target already says which rung a
	// restarted controller resumes on, and re-probing a cooled rung once costs one turn.
	rotateMu  sync.Mutex
	rotations map[string]*sessionLadder
	// activityClock is the narration recorder's clock; nil is time.Now. Only tests set it, so
	// the alive heartbeat's minute-long window can be asserted without a minute-long test.
	activityClock func() time.Time
	// testNetworkExecutions replaces the owner-private evidence read. Registering a real
	// execution needs a qualified host, a bound Docker daemon and a live gateway; a test that
	// only cares what a turn does with the answer injects one. nil in production.
	testNetworkExecutions func(session.Session) ([]networkstate.Execution, bool, error)
}

// sessionLadder is a session's rotation plus the ladder it was built from, so a different ladder
// rebuilds it instead of rotating against rungs that no longer exist.
type sessionLadder struct {
	rendered string
	rotation *ladder.Rotation
}

func newSessionTurnRunner(sourceCfg *config.Config, stateRoot string, store *session.Store, rt runtime.Runtime, executable string, command ...sessionACPCommand) *sessionTurnRunner {
	var start sessionACPCommand
	if len(command) > 0 && command[0] != nil {
		start = command[0]
	}
	return &sessionTurnRunner{
		sourceCfg: sourceCfg, stateRoot: stateRoot,
		store: store, completion: store, rt: rt, executable: executable, command: start,
		warm:      make(map[string]*sessionWarmExecution),
		rotations: make(map[string]*sessionLadder),
	}
}

// sessionRotation returns the session's ladder rotation, pointed at the rung the session is
// actually on. Session.Target is the durable truth across a restart; the cooldown marks are not,
// so they are carried in memory for as long as the controller lives.
func (r *sessionTurnRunner) sessionRotation(sessionID string, rungs []agents.Target, active string) *ladder.Rotation {
	if len(rungs) < 2 {
		return nil
	}
	rendered := sessionTargetList(rungs)
	r.rotateMu.Lock()
	defer r.rotateMu.Unlock()
	entry := r.rotations[sessionID]
	if entry == nil || entry.rendered != rendered {
		entry = &sessionLadder{rendered: rendered, rotation: ladder.NewRotation(rungs)}
		r.rotations[sessionID] = entry
	}
	entry.rotation.Focus(active)
	return entry.rotation
}

func (r *sessionTurnRunner) forgetRotation(sessionID string) {
	r.rotateMu.Lock()
	delete(r.rotations, sessionID)
	r.rotateMu.Unlock()
}

// sessionLadderIndex is where a rung sits on the ladder, or -1 when the ladder does not hold it.
func sessionLadderIndex(members []string, target string) int {
	for i, member := range members {
		if member == target {
			return i
		}
	}
	return -1
}

// startAtLadderFloor honors a turn's escalation floor before its FIRST delivery: the turn runs no
// lower than rung floor of the job's ladder. Responder re-delivers a corrected turn this way, and
// the rung that produced the answer being corrected is not the rung to correct it on — so a floor
// that cannot be resolved fails the turn instead of quietly answering from below it, which would
// reach the client as an honored escalation. A session already at or above the floor does not
// move: "no lower than rung N" is a floor, not a seat assignment.
func (r *sessionTurnRunner) startAtLadderFloor(
	ctx context.Context, bound *session.Session, leased *session.Turn,
	rungs []agents.Target, rot *ladder.Rotation,
) error {
	floor := leased.MinTargetIndex
	if floor <= 0 {
		return nil
	}
	if rot == nil || floor >= len(rungs) {
		return acpFailure(sessionACPInvalidTarget, fmt.Sprintf(
			"turn requires policy ladder rung %d, and this session's ladder has %d",
			floor, len(rungs),
		))
	}
	if sessionLadderIndex(rot.Members(), bound.Target) >= floor {
		return nil
	}
	current, err := agents.ParseTarget(bound.Target)
	if err != nil {
		return acpFailure(sessionACPInvalidTarget, "session target is unparseable")
	}
	next := rungs[floor]
	rotated, rewound, err := r.store.RotateTurnTarget(
		ctx, bound.ID, leased.ID, bound.Target, next.String(), targetChangeResetsNativeSession(current, next),
	)
	if err != nil {
		return err
	}
	*bound, *leased = rotated, rewound
	rot.Focus(next.String())
	return nil
}

// startAtLadderBeginning applies an explicit one-turn failback before the
// ordinary floor logic. A zero floor cannot do this: it is intentionally
// absent and an ordinary turn inherits the session's durable current rung.
func (r *sessionTurnRunner) startAtLadderBeginning(
	ctx context.Context, bound *session.Session, leased *session.Turn,
	rungs []agents.Target, rot *ladder.Rotation,
) error {
	if !leased.RewindTarget {
		return nil
	}
	if len(rungs) == 0 {
		return acpFailure(sessionACPInvalidTarget,
			"turn requires the first policy ladder rung, and this session has no ladder")
	}
	next := rungs[0]
	if bound.Target == next.String() {
		return nil
	}
	if rot == nil {
		return acpFailure(sessionACPInvalidTarget,
			"turn requires the first policy ladder rung, and this session's target is not on it")
	}
	current, err := agents.ParseTarget(bound.Target)
	if err != nil {
		return acpFailure(sessionACPInvalidTarget, "session target is unparseable")
	}
	rotated, rewound, err := r.store.RotateTurnTarget(
		ctx, bound.ID, leased.ID, bound.Target, next.String(), targetChangeResetsNativeSession(current, next),
	)
	if err != nil {
		return err
	}
	*bound, *leased = rotated, rewound
	rot.Focus(next.String())
	return nil
}

// sessionFloorLimitedUntil is the soonest cooldown to expire among the rungs a floored turn may
// still use. Reaching it means every one of them is cooling — the ladder wraps below the floor
// only when none is free — and the rung just marked is itself at or above the floor with a
// freshly written reset, so the minimum is always a real time.
func sessionFloorLimitedUntil(rot *ladder.Rotation, floor int) time.Time {
	var soonest time.Time
	for _, member := range rot.Members()[floor:] {
		until := rot.LimitedUntil(member)
		if until.IsZero() {
			continue
		}
		if soonest.IsZero() || until.Before(soonest) {
			soonest = until
		}
	}
	return soonest
}

// rotateOnLimit moves the session onto another rung after the active one was rate limited, and
// reports whether the turn should be retried. Only a proven rate limit rotates: an expired or
// revoked credential looks like a failure, not a limit, and must surface so a human fixes it
// instead of having the ladder quietly paper over it.
//
// bound and leased are updated in place to the rung and rewound turn the retry runs on. Each
// rotation marks a rung cooling, so the caller's loop turns over at most once per rung before
// this reports that none is free. backoffs counts the limits this turn has hit, so the narration
// can number them; only a proven limit advances it. floor is the turn's escalation floor, which
// no rotation may cross.
func (r *sessionTurnRunner) rotateOnLimit(
	ctx context.Context, bound *session.Session, leased *session.Turn, rot *ladder.Rotation,
	cause error, backoffs *int, floor int,
) (bool, error) {
	var failure *sessionACPFailure
	if rot == nil || !errors.As(cause, &failure) || failure.code != sessionACPRateLimited {
		return false, nil
	}
	*backoffs++
	now := time.Now()
	marked := rot.Active().String()
	sleep, until := rot.OnLimit(failure.resetAt, 0, now)
	// Read the cooldown back off the rung the ladder just marked rather than reusing the
	// provider's claim: a limit with no reset, or one already in the past, is normalized into the
	// ladder's own bounded backoff, and the client timing its next poll needs the wait that
	// actually applies rather than the zero the provider sent.
	backoff := providerBackoff{
		attempt: *backoffs, target: bound.Target,
		resetAt: failure.resetAt, retryAfter: rot.LimitedUntil(marked).Sub(now),
	}
	if sleep > 0 {
		// Every rung is cooling. Unlike an editor session, a queued turn does not wait it out:
		// the client owns retry and its own backoff, and holding the turn only burns its
		// deadline before failing anyway. Hand back the soonest reset so it can time that retry.
		backoff.allLimitedUntil = until
		r.narrateProviderBackoff(ctx, bound.ID, leased.ID, backoff)
		return false, acpFailure(sessionACPRateLimited,
			"every target in the policy ladder is rate limited until "+until.UTC().Format(time.RFC3339))
	}
	next := rot.Active()
	// The ladder rotates in a circle, so an exhausted top wraps back onto the rung a floored turn
	// was told to start above. Delivering there would answer from the model the escalation existed
	// to replace, and would reach the client looking exactly like an honored escalation. For this
	// turn that wrap is "nothing free": fail on the code the client already retries against, and
	// hand back the soonest reset among the rungs it may still use.
	if floor > 0 && sessionLadderIndex(rot.Members(), next.String()) < floor {
		backoff.allLimitedUntil = sessionFloorLimitedUntil(rot, floor)
		r.narrateProviderBackoff(ctx, bound.ID, leased.ID, backoff)
		return false, acpFailure(sessionACPRateLimited, fmt.Sprintf(
			"every target at or above policy ladder rung %d is rate limited until %s",
			floor, backoff.allLimitedUntil.UTC().Format(time.RFC3339),
		))
	}
	current, err := agents.ParseTarget(bound.Target)
	if err != nil {
		return false, acpFailure(sessionACPInvalidTarget, "session target is unparseable")
	}
	backoff.nextTarget = next.String()
	r.narrateProviderBackoff(ctx, bound.ID, leased.ID, backoff)
	rotated, rewound, err := r.store.RotateTurnTarget(
		ctx, bound.ID, leased.ID, bound.Target, next.String(), targetChangeResetsNativeSession(current, next),
	)
	if err != nil {
		return false, err
	}
	*bound, *leased = rotated, rewound
	return true, nil
}

// ACP native state belongs to the repository and provider, not its current account.
func targetChangeResetsNativeSession(current, next agents.Target) bool {
	return current.Provider != next.Provider
}

// providerBackoff is one rate-limit decision in the shape the event carries:
// which rung the provider limited, how long it is out, what the turn did next,
// and which backoff of this turn it is.
type providerBackoff struct {
	attempt         int
	target          string
	nextTarget      string
	retryAfter      time.Duration
	resetAt         time.Time
	allLimitedUntil time.Time
}

// narrateProviderBackoff makes a rate-limit decision audible on the event
// stream. Before it, a throttled turn was silent between attempts: a client
// watching events could not tell a model waiting out a 429 from a dead
// transport, and Responder cancelled crawling turns on exactly that ambiguity
// (2026-08-15). One event per proven limit, which the ladder bounds to one per
// rung — a heartbeat a client can count, never a poll-rate ticker. Narration
// failure is never turn failure — the append error is discarded, matching the
// activity recorder's rule — and the write survives a turn already at its
// deadline the same way cleanup does.
func (r *sessionTurnRunner) narrateProviderBackoff(
	ctx context.Context, sessionID, turnID string, backoff providerBackoff,
) {
	payload := map[string]any{"attempt": backoff.attempt, "target": backoff.target}
	if backoff.nextTarget != "" {
		payload["next_target"] = backoff.nextTarget
	}
	if backoff.retryAfter > 0 {
		payload["retry_after_seconds"] = int(backoff.retryAfter.Round(time.Second) / time.Second)
	}
	if !backoff.resetAt.IsZero() {
		payload["reset_at"] = backoff.resetAt.UTC().Format(time.RFC3339)
	}
	if !backoff.allLimitedUntil.IsZero() {
		payload["all_limited_until"] = backoff.allLimitedUntil.UTC().Format(time.RFC3339)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	appendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionACPCleanupTimeout)
	defer cancel()
	_, _ = r.store.AppendEvent(appendCtx, session.AppendEventRequest{
		SessionID: sessionID,
		TurnID:    turnID,
		Type:      session.EventProviderBackoff,
		Version:   1,
		Payload:   encoded,
	})
}

// Run executes exactly one turn returned by Store.LeaseNextTurn. It never leases another turn.
func (r *sessionTurnRunner) Run(ctx context.Context, bound session.Session, leased session.Turn) (result session.Turn, runErr error) {
	var execution *sessionWarmExecution
	runtimeRunID := leased.RuntimeRunID
	var assistant string
	var stopReason session.StopReason
	usage := leased.Usage
	var candidateUsage, pendingUsage session.Usage
	usagePending := false
	var outputArtifacts []session.OutputArtifact
	protocolComplete := false
	candidatePublished := false
	parked := false
	warmIdleTimeout, _ := ctx.Value(sessionWarmIdleTimeoutContextKey{}).(time.Duration)

	defer func() {
		var cleanup []error
		cleanupFailed := false
		baseErr := runErr
		// The attempt this turn actually launched, read before parking can hand the child to
		// the warm pool and clear it. It is what the box registered its network run under.
		networkAttempt := runtimeRunID
		if execution != nil && execution.child != nil {
			networkAttempt = execution.child.runID
		}
		if protocolComplete && baseErr == nil && warmIdleTimeout > 0 && execution != nil {
			parked = r.parkWarmExecution(execution, warmIdleTimeout)
			if parked {
				execution = nil
			}
		}
		if execution != nil && execution.child != nil {
			cleanup = append(cleanup, r.stopSessionChild(bound.ID, execution.child))
			cleanup = append(cleanup, r.removeTurnBox(bound.Repository, execution.child.runID))
			cleanup = append(cleanup, r.stopSessionServices(context.Background(), bound))
		}
		if execution != nil && execution.projection != nil {
			cleanup = append(cleanup, execution.projection.remove())
		}

		var cleanupCause error
		for _, err := range cleanup {
			if err != nil {
				cleanupFailed = true
				cleanupCause = errors.Join(cleanupCause, err)
			}
		}
		if cleanupFailed {
			r.recordRuntimeCleanup(bound.ID, cleanupCause)
			if (protocolComplete || candidatePublished) && baseErr == nil {
				// The answer outranks the janitorial proof. Failing here converted
				// finished multi-minute investigations into errors over a slow
				// `docker rm`, and bought nothing: the per-minute idle-runtime
				// sweep retries exactly this teardown, and the projection sits in
				// the owner-private state root either way until it does. The
				// failure still surfaces — loudly, with its cause — where an
				// operator reads, instead of destroying what the model produced.
				state := "completed"
				if candidatePublished {
					state = "published a semantic candidate"
				}
				r.host.warnf("turn %s %s but its runtime cleanup failed; the janitor retries it: %s",
					leased.ID, state, sessionACPBoundedDetail("cause", cleanupCause.Error()))
			} else {
				if baseErr == nil {
					baseErr = acpFailure(
						sessionACPCleanupError,
						sessionACPBoundedDetail("turn cleanup failed", cleanupCause.Error()),
					)
				}
				baseErr = errors.Join(baseErr, cleanupCause)
			}
		}
		// The child has stopped (or been handed to the warm pool) and its network run is
		// registered, so this is where the turn learns whether that run enforced the policy
		// this session was created with — and where a refusal reaches the event stream.
		if networkErr := r.sessionNetworkOutcome(bound, leased.ID, networkAttempt, !parked); networkErr != nil {
			baseErr = errors.Join(baseErr, networkErr)
		}
		if usagePending {
			checkpointCtx, cancel := context.WithTimeout(context.Background(), sessionACPCompletionTimeout)
			stored, err := r.store.RecordTurnUsage(checkpointCtx, session.RecordTurnUsageRequest{
				SessionID: bound.ID, TurnID: leased.ID, Usage: usage,
				CumulativeCostUSD: pendingUsage.CostUSD, CostRecorded: pendingUsage.CostRecorded,
			})
			cancel()
			if err == nil {
				usage, usagePending = stored, false
			} else {
				baseErr = errors.Join(baseErr, err)
			}
		}
		if protocolComplete && baseErr == nil {
			completed, err := r.completeTurn(bound, leased, assistant, outputArtifacts, usage, stopReason)
			if err != nil {
				baseErr = err
				if parked {
					baseErr = errors.Join(baseErr, r.evictWarmExecution(bound.ID))
				}
			} else {
				result = completed
			}
		}
		if !protocolComplete && !cleanupFailed && !usagePending && errors.Is(ctx.Err(), context.Canceled) && baseErr != nil {
			if lookup, ok := ctx.Value(sessionCancelRequestContextKey{}).(func() (string, session.CancelTurnRequest, bool)); ok {
				if key, request, requested := lookup(); requested && key != "" {
					cancelCtx, cancel := context.WithTimeout(context.Background(), sessionACPCleanupTimeout)
					// Usage was checkpointed separately; preserve the reserved request identity.
					cancelled, err := r.store.CompleteTurnCancellation(cancelCtx, key, request)
					cancel()
					if err == nil {
						result, baseErr = cancelled, nil
					} else {
						baseErr = err
					}
				}
			}
		}
		// A stopping service, not a person, ended this turn: leave it active, as a crash would, so
		// the next start records it interrupted (or queues it again if its prompt never left)
		// instead of a cancellation nobody asked for.
		interruptedByStop := !protocolComplete && sessionServiceStopping(ctx) && !sessionCancelRequested(ctx)
		if baseErr != nil && !interruptedByStop {
			pending := session.Usage{}
			if usagePending {
				pending = pendingUsage
			}
			failed, err := r.failTurn(bound, leased, baseErr, result, usage, pending)
			if err == nil {
				result = failed
			} else {
				baseErr = errors.Join(baseErr, err)
				if usagePending {
					baseErr = errors.Join(baseErr, errTurnUsageUnsettled)
				}
			}
		}
		settled := result.ID == leased.ID && result.SessionID == bound.ID &&
			result.State != session.TurnStarting && result.State != session.TurnRunning
		if !cleanupFailed && settled && runtimeRunID != "" {
			clearCtx, cancel := context.WithTimeout(context.Background(), sessionACPCleanupTimeout)
			clearErr := r.store.ClearTurnRuntime(clearCtx, bound.ID, leased.ID, runtimeRunID)
			cancel()
			if clearErr == nil {
				result.RuntimeRunID = ""
			} else {
				// A parked warm process must not remain live under an uncleared
				// terminal turn receipt: the janitor would correctly interpret that
				// receipt as cleanup authority. Evict it now and leave the receipt for
				// an idempotent retry.
				if parked {
					clearErr = errors.Join(clearErr, r.evictWarmExecution(bound.ID))
				}
				r.host.warnf("turn %s settled but its runtime cleanup receipt could not be retired; the janitor retries it: %s",
					leased.ID, sessionACPBoundedDetail("cause", clearErr.Error()))
			}
		}
		runErr = baseErr
	}()

	if r.store == nil || r.sourceCfg == nil {
		runErr = acpFailure(sessionACPInvalidTurn, "runner is not configured")
		return result, runErr
	}
	semanticResume := leased.OutputContract != nil && leased.OutputContract.RequireSemanticValidation &&
		leased.ValidationAttempt > 0 && leased.State == session.TurnRunning && leased.SendState == session.SendStateSent
	if bound.ID == "" || leased.ID == "" || bound.ID != leased.SessionID ||
		(leased.State != session.TurnStarting && leased.State != session.TurnRunning) ||
		(leased.SendState != session.SendStateNone && !semanticResume) {
		runErr = acpFailure(sessionACPInvalidTurn, "turn is not an un-sent leased turn")
		return result, runErr
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		runErr = acpFailure(sessionACPTimeoutError, "turn deadline is required")
		return result, runErr
	}
	if err := ctx.Err(); err != nil {
		runErr = classifyContextFailure(err)
		return result, runErr
	}

	rungs, _ := ctx.Value(sessionTargetLadderContextKey{}).([]agents.Target)
	rot := r.sessionRotation(bound.ID, rungs, bound.Target)
	if err := r.startAtLadderBeginning(ctx, &bound, &leased, rungs, rot); err != nil {
		runErr = err
		return result, runErr
	}
	if err := r.startAtLadderFloor(ctx, &bound, &leased, rungs, rot); err != nil {
		runErr = err
		return result, runErr
	}
	floor := leased.MinTargetIndex
	// Counts the rate limits this turn has hit, so its narration numbers them. Per Run and not
	// per runner: a turn re-leased after a controller restart re-probes the ladder from scratch,
	// and numbering that second pass on from the first would claim a continuity it does not have.
	backoffs := 0
	validator, err := session.CompileOutputContract(leased.OutputContract)
	if err != nil {
		runErr = acpFailure(session.CodeOutputContractFailed, "the durable output contract could not be compiled")
		return result, runErr
	}
	// Schema repair happens inside this runner invocation. Semantic repair is a
	// caller-owned round resumed from durable ValidationAttempt. Sharing one
	// counter meant malformed JSON spent a semantic candidate before the caller
	// had inspected any candidate at all.
	schemaAttempt := 0
	semanticAttempt := leased.ValidationAttempt + 1
	prompt := leased.Prompt
	checkpointSend := true
	if leased.OutputContract != nil {
		prompt = sessionOutputContractInitialPrompt(leased.Prompt, leased.OutputContract)
	}
	if semanticResume {
		prompt = sessionOutputContractSemanticRepairPrompt(
			leased.OutputContract, semanticAttempt, leased.ValidationError,
		)
		checkpointSend = false
		outputArtifacts = leased.OutputArtifacts
	}

	for {
		// Target rotation reloads the durable session, not the current turn's
		// capability overlay. Reapply it before every credential/MCP projection
		// so failover and initial rung selection cannot silently remove tools.
		// A nil turn binding deliberately leaves the session binding intact.
		if leased.ControllerTools != nil {
			bound.ControllerTools = cloneControllerTools(leased.ControllerTools)
		}
		target, err := agents.ParseTarget(bound.Target)
		if err != nil || len(target.Accounts) > 1 {
			runErr = acpFailure(sessionACPInvalidTarget, "session target must be one explicit provider and credential")
			return result, runErr
		}
		agent, ok := agents.Get(target.Provider)
		if !ok {
			runErr = acpFailure(sessionACPInvalidTarget, "session target provider is unavailable")
			return result, runErr
		}

		if warmIdleTimeout > 0 {
			warmRunID := sessionWarmRunID(bound.ID)
			if err := r.bindTurnRuntime(ctx, bound, leased, runtimeRunID, warmRunID); err != nil {
				runErr = err
				return result, runErr
			}
			runtimeRunID = warmRunID
			execution, err = r.takeWarmExecution(bound)
			if err != nil {
				runErr = acpFailure(sessionACPCleanupError, err.Error())
				return result, runErr
			}
		} else {
			if err := r.evictWarmExecution(bound.ID); err != nil {
				runErr = acpFailure(sessionACPCleanupError, err.Error())
				return result, runErr
			}
		}
		if execution == nil {
			credentialDeadline := deadline
			if warmIdleTimeout > 0 {
				credentialDeadline = time.Now().Add(warmIdleTimeout + bound.TurnTimeout)
			}
			projection, err := r.projectCredentials(bound, target, agent, boxCredentialDeadline(bound, credentialDeadline))
			if err != nil && projection != nil {
				if cleanupErr := r.recordRuntimeCleanup(bound.ID, projection.remove()); cleanupErr != nil {
					runErr = acpFailure(sessionACPCleanupError, cleanupErr.Error())
					return result, runErr
				}
				projection = nil
			}
			if err != nil && warmIdleTimeout > 0 {
				warmIdleTimeout = 0
				projection, err = r.projectCredentials(bound, target, agent, boxCredentialDeadline(bound, deadline))
			}
			if err != nil {
				if projection != nil {
					err = errors.Join(err, r.recordRuntimeCleanup(bound.ID, projection.remove()))
				}
				runErr = err
				return result, runErr
			}
			desiredRunID := sessionTurnRunID(bound.ID, leased.ID)
			if warmIdleTimeout > 0 {
				desiredRunID = sessionWarmRunID(bound.ID)
			}
			if runtimeRunID != desiredRunID {
				if err := r.bindTurnRuntime(ctx, bound, leased, runtimeRunID, desiredRunID); err != nil {
					runErr = errors.Join(err, r.recordRuntimeCleanup(bound.ID, projection.remove()))
					return result, runErr
				}
				runtimeRunID = desiredRunID
			}
			child, err := r.startChildWithRunID(ctx, bound, desiredRunID, projection.privateRoot)
			execution = &sessionWarmExecution{bound: bound, child: child, projection: projection}
			if err != nil {
				runErr = err
				return result, runErr
			}
		}

		carriedOutputArtifacts := outputArtifacts
		assistant, outputArtifacts, candidateUsage, stopReason, err = r.runACP(
			ctx, execution.child, bound, leased, prompt, checkpointSend,
		)
		if candidateUsage.Recorded() {
			pendingUsage, usagePending = candidateUsage, true
			usage = addSessionUsage(usage, candidateUsage)
			checkpointCtx, cancel := context.WithTimeout(context.Background(), sessionACPCompletionTimeout)
			stored, checkpointErr := r.store.RecordTurnUsage(checkpointCtx, session.RecordTurnUsageRequest{
				SessionID: bound.ID, TurnID: leased.ID, Usage: usage,
				CumulativeCostUSD: candidateUsage.CostUSD, CostRecorded: candidateUsage.CostRecorded,
			})
			cancel()
			if checkpointErr != nil {
				runErr = errors.Join(err, checkpointErr)
				return result, runErr
			}
			usage, usagePending = stored, false
		}
		if err == nil {
			if len(outputArtifacts) == 0 {
				// Schema and semantic repair may change only the structured candidate.
				// Keep already-generated bytes attached to this logical turn unless the
				// provider explicitly produced replacement artifacts in this round.
				outputArtifacts = carriedOutputArtifacts
			}
			if bound.NativeSessionID == "" {
				bound.NativeSessionID = execution.child.nativeSessionID
			}
			if validator == nil {
				break
			}
			schemaAttempt++
			validationErr := validator.Validate([]byte(assistant))
			if validationErr == nil {
				if leased.OutputContract.RequireSemanticValidation {
					staged, stageErr := r.stageTurnCandidate(
						bound, leased, assistant, outputArtifacts, usage, semanticAttempt, stopReason,
					)
					if stageErr != nil {
						runErr = stageErr
						return result, runErr
					}
					candidatePublished = true
					result = staged
					return result, nil
				}
				break
			}
			r.recordOutputContractRejection(ctx, bound.ID, leased.ID, leased.OutputContract.SHA256, schemaAttempt, validationErr)
			if schemaAttempt >= sessionOutputContractMaxAttempts {
				runErr = acpFailure(
					session.CodeOutputContractFailed,
					fmt.Sprintf("provider returned invalid structured output after %d attempts", schemaAttempt),
				)
				return result, runErr
			}
			prompt = sessionOutputContractRepairPrompt(leased.OutputContract, schemaAttempt+1, validationErr)
			checkpointSend = false
			// A completed ACP prompt may leave the provider adapter unable to accept an
			// immediate second prompt on the same process even though the native session
			// remains loadable. Repair is still the same Coop logical turn: reap only the
			// disposable child/projection, then reload the exact native session in a fresh
			// child before sending the bounded correction.
			if cleanupErr := r.cleanupWarmExecution(execution); cleanupErr != nil {
				runErr = errors.Join(
					acpFailure(sessionACPCleanupError, "output-contract repair cleanup failed"),
					cleanupErr,
				)
				return result, runErr
			}
			execution = nil
			continue
		}
		retry, rotateErr := r.rotateOnLimit(ctx, &bound, &leased, rot, err, &backoffs, floor)
		if rotateErr != nil {
			runErr = rotateErr
			return result, runErr
		}
		if !retry {
			runErr = err
			return result, runErr
		}
		// The next rung needs its own credential projection and box, and the rotated bound no
		// longer matches this execution, so it cannot be reused or parked.
		if cleanupErr := r.cleanupWarmExecution(execution); cleanupErr != nil {
			runErr = errors.Join(err, cleanupErr)
			return result, runErr
		}
		execution = nil
		// Rotation rewinds the durable send checkpoint. A new provider cannot
		// repair against another provider's native transcript, so regenerate from
		// the admitted prompt and exact contract instead of sending only the last
		// correction request.
		prompt = leased.Prompt
		if leased.OutputContract != nil {
			prompt = sessionOutputContractInitialPrompt(leased.Prompt, leased.OutputContract)
		}
		checkpointSend = true
	}
	protocolComplete = true
	return result, nil
}

func (r *sessionTurnRunner) bindTurnRuntime(
	ctx context.Context,
	bound session.Session,
	leased session.Turn,
	expectedRunID, runtimeRunID string,
) error {
	if r.store == nil {
		return acpFailure(sessionACPCleanupError, "turn runtime authority is unavailable")
	}
	// This is startup, not best-effort teardown: database contention consumes the
	// active turn's budget, and cancellation must stop it before a child launches.
	if err := r.store.BindTurnRuntime(ctx, bound.ID, leased.ID, expectedRunID, runtimeRunID); err != nil {
		if ctx.Err() != nil {
			return turnDeadline(ctx.Err(), "recording turn runtime authority")
		}
		return acpFailure(sessionACPCleanupError,
			sessionACPBoundedDetail("record turn runtime authority", err.Error()))
	}
	return nil
}

func addSessionUsage(total, candidate session.Usage) session.Usage {
	total.InputTokens += candidate.InputTokens
	total.CachedInputTokens += candidate.CachedInputTokens
	total.OutputTokens += candidate.OutputTokens
	total.ReasoningTokens += candidate.ReasoningTokens
	return total
}

func sessionOutputContractInitialPrompt(prompt string, contract *session.OutputContract) string {
	if contract == nil {
		return prompt
	}
	return fmt.Sprintf(`%s

<coop-output-contract sha256="%s">
Your final assistant response must be exactly one JSON value that matches this schema.
Do not wrap the candidate in Markdown.
Coop validates the final bytes and returns any validation errors for correction.
Do not write files or call tools merely to check JSON Schema conformance. Caller-required semantic validation tools remain mandatory; complete those checks before returning the exact approved candidate. Use other tools when the task itself requires them.

<json-schema>%s</json-schema>
</coop-output-contract>`, prompt, contract.SHA256, contract.JSONSchema)
}

func sessionOutputContractRepairPrompt(contract *session.OutputContract, attempt int, validationErr error) string {
	detail := sessionACPBoundedDetail("validation failed", validationErr.Error())
	return sessionOutputContractCorrectionPrompt(contract, attempt, detail)
}

func sessionOutputContractSemanticRepairPrompt(contract *session.OutputContract, attempt int, feedback string) string {
	// The session store bounds and validates the complete caller feedback. Keep
	// each correction, including those beyond the schema-error preview limit.
	feedback = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, feedback)
	detail := "The previous answer matched the JSON schema. The caller found these problems with the answer.\n" + feedback
	return sessionOutputContractCorrectionPrompt(contract, attempt, detail)
}

func sessionOutputContractCorrectionPrompt(contract *session.OutputContract, attempt int, detail string) string {
	return fmt.Sprintf(`Your previous final response was rejected by output contract %s.
%s
Apply the corrections above. Preserve the parts of the answer that still satisfy the task.
Return exactly one JSON value. Do not include explanation or Markdown.
Coop validates the final bytes and returns any validation errors for correction.
Do not write files or call tools merely to check JSON Schema conformance. Caller-required semantic validation tools remain mandatory; complete those checks before returning the exact approved candidate. Use other tools when the task itself requires them.
This is correction attempt %d of %d.

<json-schema>%s</json-schema>`, contract.SHA256, detail, attempt, sessionOutputContractMaxAttempts, contract.JSONSchema)
}

func (r *sessionTurnRunner) recordOutputContractRejection(
	ctx context.Context,
	sessionID, turnID, digest string,
	attempt int,
	validationErr error,
) {
	if r.store == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"attempt": attempt,
		"sha256":  digest,
		"error":   sessionACPBoundedDetail("validation failed", validationErr.Error()),
	})
	if err != nil {
		return
	}
	appendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionACPCleanupTimeout)
	defer cancel()
	_, _ = r.store.AppendEvent(appendCtx, session.AppendEventRequest{
		SessionID: sessionID,
		TurnID:    turnID,
		Type:      session.EventOutputContractRejected,
		Version:   1,
		Payload:   payload,
	})
}

type sessionACPFailure struct {
	code   session.ErrorCode
	detail string
	// resetAt is set only on sessionACPRateLimited, when the provider said when it frees up.
	// Zero means "limited, but it did not say" — the ladder falls back to bounded backoff.
	resetAt time.Time
	// rejected marks the adapter's own error reply, as opposed to a broken or closed child.
	rejected bool
}

func (e *sessionACPFailure) Error() string { return string(e.code) + ": " + e.detail }

// acpUsage is what an adapter reports a turn cost.
//
// Both spellings, because the adapters and the raw provider streams disagree.
// claude-agent-acp and codex-acp answer in camelCase — inputTokens,
// cachedReadTokens, thoughtTokens — while Codex's own stream-json uses
// input_tokens and reasoning_output_tokens. The first version of this parsed
// only the stream-json names against an ACP result, so it matched nothing and
// recorded four zeros for every turn.
//
// Cache reads and cache writes sum into one cached figure: this feeds
// session.Usage, which separates cached input from fresh input because
// providers price those differently, and does not split further than that.
type acpUsage struct {
	InputTokens       int `json:"inputTokens"`
	InputTokensSnake  int `json:"input_tokens"`
	OutputTokens      int `json:"outputTokens"`
	OutputTokensSnake int `json:"output_tokens"`
	CachedRead        int `json:"cachedReadTokens"`
	CachedWrite       int `json:"cachedWriteTokens"`
	CachedSnake       int `json:"cached_input_tokens"`
	Thought           int `json:"thoughtTokens"`
	ReasoningSnake    int `json:"reasoning_output_tokens"`
}

func (u *acpUsage) session() session.Usage {
	if u == nil {
		return session.Usage{}
	}
	return session.Usage{
		InputTokens:       max(u.InputTokens, u.InputTokensSnake),
		OutputTokens:      max(u.OutputTokens, u.OutputTokensSnake),
		CachedInputTokens: max(u.CachedRead+u.CachedWrite, u.CachedSnake),
		ReasoningTokens:   max(u.Thought, u.ReasoningSnake),
	}
}

// sessionACPReportedCost reads ACP's cumulative session cost update. Cost is
// optional and separate from PromptResponse.usage in the protocol; Claude's
// adapter reports it here while Codex currently reports token counts only.
func sessionACPReportedCost(raw json.RawMessage) (float64, bool) {
	var params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Cost          *struct {
				Amount   *float64 `json:"amount"`
				Currency string   `json:"currency"`
			} `json:"cost"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &params) != nil || params.Update.SessionUpdate != "usage_update" ||
		params.Update.Cost == nil || params.Update.Cost.Currency != "USD" || params.Update.Cost.Amount == nil ||
		*params.Update.Cost.Amount < 0 || math.IsNaN(*params.Update.Cost.Amount) ||
		math.IsInf(*params.Update.Cost.Amount, 0) {
		return 0, false
	}
	return *params.Update.Cost.Amount, true
}

func acpFailure(code session.ErrorCode, detail string) error {
	if code == "" {
		code = session.CodeInternal
	}
	if detail == "" {
		detail = "session turn failed"
	}
	return &sessionACPFailure{code: code, detail: detail}
}

func classifyContextFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return acpFailure(sessionACPTimeoutError, "turn deadline exceeded")
	}
	return acpFailure(sessionACPCancelledError, "turn cancelled")
}

// turnDeadline is classifyContextFailure for a wait that knows what it was doing, so a turn that
// ran out of time says which step never finished: an agent that never answered reads differently
// from one that never read its input.
func turnDeadline(err error, doing string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return acpFailure(sessionACPTimeoutError, "turn deadline exceeded while "+doing)
	}
	return classifyContextFailure(err)
}

func (r *sessionTurnRunner) completeTurn(bound session.Session, leased session.Turn, assistant string, artifacts []session.OutputArtifact, usage session.Usage, stop session.StopReason) (session.Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionACPCompletionTimeout)
	defer cancel()
	return r.completion.CompleteTurn(ctx, session.CompleteTurnRequest{
		SessionID: bound.ID, TurnID: leased.ID, Message: assistant,
		Artifacts: artifacts, Usage: usage, StopReason: stop,
	})
}

func (r *sessionTurnRunner) stageTurnCandidate(
	bound session.Session,
	leased session.Turn,
	assistant string,
	artifacts []session.OutputArtifact,
	usage session.Usage,
	attempt int,
	stop session.StopReason,
) (session.Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionACPCompletionTimeout)
	defer cancel()
	digest := sha256.Sum256([]byte(assistant))
	return r.store.StageTurnCandidate(ctx, session.StageTurnCandidateRequest{
		SessionID: bound.ID, TurnID: leased.ID, Message: assistant,
		SHA256: fmt.Sprintf("%x", digest[:]), Attempt: attempt,
		Artifacts: artifacts, Usage: usage, StopReason: stop,
	})
}

// errTurnUsageUnsettled prevents a generic terminal fallback from discarding a
// provider observation after both checkpoint and settlement writes failed.
var errTurnUsageUnsettled = errors.New("reported turn usage could not be persisted")

func (r *sessionTurnRunner) failTurn(bound session.Session, leased session.Turn, cause error, current session.Turn, usage, pending session.Usage) (session.Turn, error) {
	if r.store == nil || bound.ID == "" || leased.ID == "" || leased.SessionID != bound.ID {
		return current, nil
	}
	code := sessionACPProcessError
	detail := "ACP child failed"
	var failure *sessionACPFailure
	if errors.As(cause, &failure) {
		code, detail = failure.code, failure.detail
	} else if errors.Is(cause, context.DeadlineExceeded) {
		code, detail = sessionACPTimeoutError, "turn deadline exceeded"
	} else if errors.Is(cause, context.Canceled) {
		code, detail = sessionACPCancelledError, "turn cancelled"
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionACPCleanupTimeout)
	defer cancel()
	failed, err := r.store.FailTurn(ctx, session.FailTurnRequest{SessionID: bound.ID, TurnID: leased.ID, ErrorCode: code, ErrorDetail: detail,
		Usage: usage, CumulativeCostUSD: pending.CostUSD, CostRecorded: pending.CostRecorded})
	if err != nil {
		return current, err
	}
	return failed, nil
}

func (r *sessionTurnRunner) removeTurnBox(repo, runID string) error {
	if runID == "" || r.rt.Name == "" {
		if runID != "" {
			return acpFailure(sessionACPCleanupError, "runtime cleanup is unavailable")
		}
		return nil
	}
	if !validSessionRunID(runID) {
		return acpFailure(sessionACPCleanupError, "runtime cleanup is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionRuntimeReapTimeout)
	defer cancel()
	_, err := r.rt.RemoveByLabel(ctx, box.LabelRun, runID)
	if err != nil {
		return acpFailure(
			sessionACPCleanupError,
			sessionACPBoundedDetail("runtime cleanup failed", err.Error()),
		)
	}
	// A workspace-less (bare) session has no project registry to retire records from; its box
	// registered none. The run label above is its whole receipt.
	if repo == "" {
		return nil
	}
	if err := forkspace.RemoveDeadExecutionsBySource(repo, runID); err != nil {
		return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("activity cleanup failed", err.Error()))
	}
	observations, problems := forkspace.Executions(repo)
	if len(problems) != 0 {
		return errors.Join(problems...)
	}
	for _, observation := range observations {
		if observation.Record.SourceID == runID {
			return acpFailure(sessionACPCleanupError, "runtime still has live or unverifiable sandbox activity")
		}
	}
	return nil
}

// removeInterruptedTurnBoxes resolves a persisted session receipt back to the exact host activity
// records that launched its sandbox. A stale receipt may never become a caller-controlled runtime
// label: every matching record must belong to this session's immutable fork generation and
// workspace before any removal starts. With no execution record, because the crash came before the
// box registered one, the deterministic run label is the receipt.
func (r *sessionTurnRunner) removeInterruptedTurnBoxes(bound session.Session, runID string) error {
	if r.rt.Name == "" {
		return acpFailure(sessionACPCleanupError, "runtime cleanup is unavailable")
	}
	if bound.Workspace == "" && bound.Repository == "" && bound.ForkName == "" && bound.ForkGeneration == "" {
		// A session with no workspace (one created in the removed bare mode) left a box that carried
		// only the run label the daemon minted for this exact turn (validated by the caller against
		// the session and turn ids), and no registry record could name it: the label is the whole
		// receipt, and it is proven only once the runtime reports the removal.
		ctx, cancel := context.WithTimeout(context.Background(), sessionRuntimeReapTimeout)
		defer cancel()
		if _, err := r.rt.RemoveByLabel(ctx, box.LabelRun, runID); err != nil {
			return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("runtime cleanup failed", err.Error()))
		}
		return nil
	}
	identity := forkspace.Identity{Name: bound.ForkName, Generation: forkspace.Generation(bound.ForkGeneration)}
	if bound.ID == "" || !forkspace.ValidExistingName(identity.Name) || !forkspace.ValidGeneration(identity.Generation) ||
		bound.Workspace != forkspace.Workspace(bound.Repository, bound.ForkName) {
		return acpFailure(sessionACPCleanupError, "session runtime binding is invalid")
	}
	current, present, err := forkspace.ReadGeneration(bound.Repository, bound.ForkName)
	if err != nil || !present || current != identity {
		return errors.Join(acpFailure(sessionACPCleanupError, "session runtime generation changed"), err)
	}
	reservation, reserved, err := forkspace.ReadWorkspaceReservation(bound.Repository, identity)
	if err != nil || !reserved || r.store == nil || !reservation.MatchesSessionOwner(r.store.ID(), bound.ID) {
		return errors.Join(acpFailure(sessionACPCleanupError, "session runtime reservation changed"), err)
	}
	observations, problems := forkspace.Executions(bound.Repository)
	if len(problems) > 0 {
		return errors.Join(append([]error{acpFailure(sessionACPCleanupError, "sandbox activity registry is unreadable")}, problems...)...)
	}
	var records []forkspace.ExecutionRecord
	for _, observation := range observations {
		if observation.Record.SourceID != runID {
			continue
		}
		if observation.Record.Kind != forkspace.ExecutionRemoteSession || observation.Record.Fork == nil ||
			*observation.Record.Fork != identity || observation.Record.Workspace != bound.Workspace {
			return acpFailure(sessionACPCleanupError, "runtime receipt resolves to foreign sandbox activity")
		}
		if !observation.Stale {
			return acpFailure(sessionACPCleanupError, "runtime receipt still has live or unverifiable sandbox activity")
		}
		records = append(records, observation.Record)
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionRuntimeReapTimeout)
	defer cancel()
	if len(records) == 0 {
		if _, err := r.rt.RemoveByLabel(ctx, box.LabelRun, runID); err != nil {
			return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("runtime cleanup failed", err.Error()))
		}
		return nil
	}
	for _, record := range records {
		if _, err := r.rt.RemoveByLabel(ctx, box.LabelExecution, record.ID); err != nil {
			return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("runtime cleanup failed", err.Error()))
		}
	}
	if err := forkspace.RemoveDeadExecutionsBySource(bound.Repository, runID); err != nil {
		return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("activity cleanup failed", err.Error()))
	}
	return nil
}

func (r *sessionTurnRunner) ReapInterruptedTurn(ctx context.Context, bound session.Session, turn session.Turn) error {
	if turn.SessionID == "" || turn.SessionID != bound.ID || turn.ID == "" {
		return acpFailure(sessionACPCleanupError, "interrupted turn identity is unavailable")
	}
	runID := turn.RuntimeRunID
	if runID == "" {
		// A crash between leasing this turn and bindTurnRuntime leaves no recorded run, yet its
		// credentials may already be projected. Clean up under the deterministic per-turn identity.
		runID = sessionTurnRunID(bound.ID, turn.ID)
	} else if runID != sessionTurnRunID(bound.ID, turn.ID) && runID != sessionWarmRunID(bound.ID) {
		return acpFailure(sessionACPCleanupError, "interrupted turn runtime identity is invalid")
	}
	if err := r.failedSessionProcessGone(bound.ID); err != nil {
		return err
	}
	if err := r.removeInterruptedTurnBoxes(bound, runID); err != nil {
		return err
	}
	if err := errors.Join(r.stopSessionServices(ctx, bound), r.cleanupSessionCredentials(bound)); err != nil {
		return err
	}
	if turn.RuntimeRunID == "" {
		return nil
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionACPCleanupTimeout)
	defer cancel()
	if err := r.store.ClearTurnRuntime(clearCtx, turn.SessionID, turn.ID, turn.RuntimeRunID); err != nil {
		return acpFailure(sessionACPCleanupError,
			sessionACPBoundedDetail("retire runtime cleanup receipt", err.Error()))
	}
	return nil
}

func sessionWarmExecutionMatches(execution *sessionWarmExecution, bound session.Session) bool {
	if execution == nil || execution.child == nil || execution.projection == nil ||
		execution.child.exited.Load() {
		return false
	}
	return execution.bound.ID == bound.ID &&
		execution.bound.Target == bound.Target &&
		execution.bound.JobDigest == bound.JobDigest &&
		execution.bound.Repository == bound.Repository &&
		execution.bound.Workspace == bound.Workspace &&
		execution.bound.ForkName == bound.ForkName &&
		execution.bound.ForkGeneration == bound.ForkGeneration &&
		session.ControllerToolsDigest(execution.bound.ControllerTools) ==
			session.ControllerToolsDigest(bound.ControllerTools)
}

func (r *sessionTurnRunner) takeWarmExecution(bound session.Session) (*sessionWarmExecution, error) {
	r.warmMu.Lock()
	execution := r.warm[bound.ID]
	if execution != nil {
		delete(r.warm, bound.ID)
		if execution.timer != nil {
			execution.timer.Stop()
			execution.timer = nil
		}
	}
	r.warmMu.Unlock()
	if execution == nil {
		return nil, nil
	}
	if time.Now().Before(execution.expiresAt) && sessionWarmExecutionMatches(execution, bound) {
		_ = forkspace.UpdateExecutionRoleBySource(bound.Repository, execution.child.runID, forkspace.ExecutionRoleActiveTurn)
		return execution, nil
	}
	return nil, r.cleanupWarmExecution(execution)
}

func (r *sessionTurnRunner) parkWarmExecution(execution *sessionWarmExecution, idleTimeout time.Duration) bool {
	if execution == nil || idleTimeout <= 0 || !sessionWarmExecutionMatches(execution, execution.bound) {
		return false
	}
	// Canonical broker leases renew while parked and expire closed independently.
	// Startup and completed turn time must not consume the next idle interval.
	r.warmMu.Lock()
	if r.warm[execution.bound.ID] != nil || len(r.warm) >= sessionACPWarmLimit {
		r.warmMu.Unlock()
		return false
	}
	execution.expiresAt = time.Now().Add(idleTimeout)
	execution.timer = time.AfterFunc(time.Until(execution.expiresAt), func() {
		r.expireWarmExecution(execution.bound.ID, execution)
	})
	r.warm[execution.bound.ID] = execution
	r.warmMu.Unlock()
	_ = forkspace.UpdateExecutionRoleBySource(execution.bound.Repository, execution.child.runID, forkspace.ExecutionRoleWarm)
	return true
}

func (r *sessionTurnRunner) expireWarmExecution(sessionID string, expected *sessionWarmExecution) {
	if err := r.closeWarmExecution(sessionID, expected); err != nil {
		r.host.warnf("warm session %s cleanup failed; the janitor retries it: %v", sessionID, err)
	}
}

func (r *sessionTurnRunner) closeWarmExecution(sessionID string, expected *sessionWarmExecution) error {
	if r.service != nil {
		unlock := r.service.lockSessionRuntime(sessionID)
		defer unlock()
	}
	r.warmMu.Lock()
	if r.warm[sessionID] != expected {
		r.warmMu.Unlock()
		return nil
	}
	delete(r.warm, sessionID)
	if expected.timer != nil {
		expected.timer.Stop()
	}
	expected.timer = nil
	r.warmMu.Unlock()
	err := r.cleanupWarmExecution(expected)
	if err == nil && r.service != nil {
		r.service.runtimeCleaned(sessionID)
	}
	return err
}

func (r *sessionTurnRunner) evictWarmExecution(sessionID string) error {
	r.warmMu.Lock()
	execution := r.warm[sessionID]
	delete(r.warm, sessionID)
	if execution != nil && execution.timer != nil {
		execution.timer.Stop()
		execution.timer = nil
	}
	r.warmMu.Unlock()
	return r.cleanupWarmExecution(execution)
}

// EvictWarmSession proves that a parked session has no writable warm sandbox before review
// captures the immutable Git source identity.
func (r *sessionTurnRunner) EvictWarmSession(sessionID string) error {
	bound, err := r.store.GetSession(context.Background(), sessionID)
	if err != nil {
		return err
	}
	err = r.cleanupKnownSessionRuntime(context.Background(), bound)
	if err == nil && r.service != nil {
		r.service.markHistoricalRuntimeClean(sessionID)
	}
	return err
}

func (r *sessionTurnRunner) recordRuntimeCleanup(id string, err error) error {
	if err != nil && r.service != nil {
		r.service.runtimeCleanupFailed(id)
	}
	return err
}

func (r *sessionTurnRunner) cleanupWarmExecution(execution *sessionWarmExecution) error {
	if execution == nil {
		return nil
	}
	var errs []error
	if execution.child != nil {
		errs = append(errs, r.stopSessionChild(execution.bound.ID, execution.child))
		errs = append(errs, r.removeTurnBox(execution.bound.Repository, execution.child.runID))
		errs = append(errs, r.stopSessionServices(context.Background(), execution.bound))
		// A warm child reaped between turns still hit the boundary while it idled. Its run is
		// sealed now, so publish what it could not reach; a mismatch is reported here rather
		// than failing a turn that is not running.
		if err := r.sessionNetworkOutcome(execution.bound, "", execution.child.runID, true); err != nil {
			r.warnNetwork(execution.bound, err)
		}
	}
	if execution.projection != nil {
		errs = append(errs, execution.projection.remove())
	}
	return r.recordRuntimeCleanup(execution.bound.ID, errors.Join(errs...))
}

func (r *sessionTurnRunner) PrepareSession(ctx context.Context, bound session.Session, idleTimeout time.Duration) error {
	if idleTimeout <= 0 || idleTimeout > sessionPolicyMaxWarmIdleTimeout {
		return acpFailure(sessionACPInvalidTurn, "warm idle timeout is invalid")
	}
	r.warmMu.Lock()
	existing := r.warm[bound.ID]
	ready := existing != nil && time.Now().Before(existing.expiresAt) && sessionWarmExecutionMatches(existing, bound)
	if existing != nil && !ready {
		delete(r.warm, bound.ID)
		if existing.timer != nil {
			existing.timer.Stop()
			existing.timer = nil
		}
	}
	full := !ready && len(r.warm)+r.warming >= sessionACPWarmLimit
	if !ready && !full {
		r.warming++
	}
	r.warmMu.Unlock()
	if ready {
		return nil
	}
	if !full {
		defer func() {
			r.warmMu.Lock()
			r.warming--
			r.warmMu.Unlock()
		}()
	}
	if existing != nil {
		if err := r.cleanupWarmExecution(existing); err != nil {
			return acpFailure(sessionACPCleanupError, err.Error())
		}
	}
	if full {
		return acpFailure(sessionACPWarmFull, "warm session limit reached")
	}
	target, err := agents.ParseTarget(bound.Target)
	if err != nil || len(target.Accounts) > 1 {
		return acpFailure(sessionACPInvalidTarget, "session target must be one explicit provider and account")
	}
	agent, ok := agents.Get(target.Provider)
	if !ok {
		return acpFailure(sessionACPInvalidTarget, "session target provider is unavailable")
	}
	credentialDeadline := time.Now().Add(idleTimeout + bound.TurnTimeout)
	projection, err := r.projectCredentials(bound, target, agent, credentialDeadline)
	if err != nil {
		if projection != nil {
			err = errors.Join(err, r.recordRuntimeCleanup(bound.ID, projection.remove()))
		}
		return err
	}
	child, err := r.startChildWithRunID(ctx, bound, sessionWarmRunID(bound.ID), projection.privateRoot)
	execution := &sessionWarmExecution{bound: bound, child: child, projection: projection}
	if err != nil {
		return errors.Join(err, r.cleanupWarmExecution(execution))
	}
	if _, _, _, _, err := r.runACP(ctx, child, bound, session.Turn{}, "", false); err != nil {
		return errors.Join(err, r.cleanupWarmExecution(execution))
	}
	if current, err := r.store.GetSession(ctx, bound.ID); err == nil {
		execution.bound = current
	} else {
		return errors.Join(err, r.cleanupWarmExecution(execution))
	}
	if !r.parkWarmExecution(execution, idleTimeout) {
		return errors.Join(acpFailure(sessionACPProcessError, "warm execution could not be retained"), r.cleanupWarmExecution(execution))
	}
	return nil
}

func (r *sessionTurnRunner) WarmSessionReady(bound session.Session) bool {
	r.warmMu.Lock()
	defer r.warmMu.Unlock()
	execution := r.warm[bound.ID]
	return execution != nil && time.Now().Before(execution.expiresAt) &&
		sessionWarmExecutionMatches(execution, bound)
}

func (r *sessionTurnRunner) CleanupParkedSession(ctx context.Context, bound session.Session) error {
	if err := r.cleanupPendingTurnRuntimes(ctx, bound); err != nil {
		return err
	}
	r.warmMu.Lock()
	execution := r.warm[bound.ID]
	ready := execution != nil && time.Now().Before(execution.expiresAt) && sessionWarmExecutionMatches(execution, bound)
	r.warmMu.Unlock()
	if ready {
		return nil
	}
	return r.cleanupKnownSessionRuntime(ctx, bound)
}

func (r *sessionTurnRunner) CleanupClosedSession(ctx context.Context, bound session.Session) error {
	return errors.Join(r.cleanupPendingTurnRuntimes(ctx, bound), r.cleanupKnownSessionRuntime(ctx, bound))
}

func (r *sessionTurnRunner) CloseWarmSessions() error {
	r.warmMu.Lock()
	executions := make([]*sessionWarmExecution, 0, len(r.warm))
	for _, execution := range r.warm {
		executions = append(executions, execution)
	}
	r.warmMu.Unlock()
	return closeWarmExecutions(executions, func(execution *sessionWarmExecution) error {
		return r.closeWarmExecution(execution.bound.ID, execution)
	})
}

// closeWarmExecutions cleans up warm executions. Sessions in different workspaces are independent, so
// their children stop together — a filtered one tears its own gateway down, about a second each, and
// up to sessionACPWarmLimit may be warm. Sessions sharing a workspace share its services, so those
// still stop one after another.
func closeWarmExecutions(executions []*sessionWarmExecution, cleanup func(*sessionWarmExecution) error) error {
	byWorkspace := map[string][]*sessionWarmExecution{}
	var order []string
	for _, execution := range executions {
		key := execution.bound.Repository + "\x00" + execution.bound.Workspace
		if _, seen := byWorkspace[key]; !seen {
			order = append(order, key)
		}
		byWorkspace[key] = append(byWorkspace[key], execution)
	}
	var mu sync.Mutex
	var errs []error
	var groups sync.WaitGroup
	slots := make(chan struct{}, sessionACPWarmCloseConcurrency)
	for _, key := range order {
		groups.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			for _, execution := range byWorkspace[key] {
				err := cleanup(execution)
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	groups.Wait()
	return errors.Join(errs...)
}

type sessionACPProjection struct {
	privateRoot string
	files       []string
}

func (p *sessionACPProjection) remove() error {
	if p == nil {
		return nil
	}
	var errs []error
	for _, path := range p.files {
		if err := removeProjectedSessionFile(path); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(acpFailure(sessionACPCleanupError, "projected credential cleanup failed"), errors.Join(errs...))
	}
	return nil
}

func removeProjectedSessionFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return errors.New("projected session file is not regular")
	}
	return os.Remove(path)
}

func (r *sessionTurnRunner) projectCredentials(bound session.Session, target agents.Target, agent agents.Agent, deadline time.Time) (*sessionACPProjection, error) {
	job, err := sessionJobSpec(bound)
	if err != nil {
		return nil, err
	}
	if job.ModelCredentials == "controller" {
		if err = ensurePrivateDirectory(r.sourceCfg.ConfigDir); err != nil {
			return nil, err
		}
	}
	if r.stateRoot == "" || !validSessionPathComponent(bound.ID) {
		return nil, acpFailure(sessionACPCredentialError, "private credential root is unavailable")
	}
	resolvedStateRoot, err := filepath.EvalSymlinks(r.stateRoot)
	if err != nil || !filepath.IsAbs(resolvedStateRoot) {
		return nil, acpFailure(sessionACPCredentialError, "private credential root is invalid")
	}
	privateRoot := filepath.Join(resolvedStateRoot, "acp", bound.ID)
	privateRoot, err = filepath.Abs(privateRoot)
	if err != nil || !filepath.IsAbs(privateRoot) {
		return nil, acpFailure(sessionACPCredentialError, "private credential root is invalid")
	}

	account := target.Account()
	if account == "" {
		account = r.sourceCfg.DefaultProfileOf(target.Provider)
	}
	if !validSessionPathComponent(account) {
		return nil, acpFailure(sessionACPCredentialError, "selected credential account is invalid")
	}
	if r.sourceCfg.ConfigDir == "" {
		return nil, acpFailure(sessionACPCredentialError, "source credential root is invalid")
	}
	sourceRoot, err := filepath.Abs(r.sourceCfg.ConfigDir)
	if err != nil || sourceRoot == "" {
		return nil, acpFailure(sessionACPCredentialError, "source credential root is invalid")
	}
	sourceRoot, err = filepath.EvalSymlinks(sourceRoot)
	if err != nil || !filepath.IsAbs(sourceRoot) {
		return nil, acpFailure(sessionACPCredentialError, "source credential root is invalid")
	}
	if sameOrBelow(privateRoot, sourceRoot) || sameOrBelow(sourceRoot, privateRoot) {
		return nil, acpFailure(sessionACPCredentialError, "private credential root overlaps source credentials")
	}
	target.Accounts = []string{account}
	accounts, err := projectedJobAccounts(job, target)
	if err != nil {
		return nil, err
	}
	mcpSnapshot, err := sessionMCPSnapshot(bound)
	if err != nil {
		return nil, err
	}
	if err := ensurePrivateDirectory(privateRoot); err != nil {
		return nil, acpFailure(sessionACPCredentialError, "private credential root is unsafe")
	}
	projection := &sessionACPProjection{privateRoot: privateRoot}
	if job.Preset != nil {
		data, _, err := box.EncodeControllerPreset(bound.JobDigest, job)
		if err != nil {
			return projection, err
		}
		path := filepath.Join(privateRoot, box.ControllerPresetFile)
		projection.files = append(projection.files, path)
		if err := writeCredentialArtifact(path, data); err != nil {
			return projection, acpFailure(sessionACPProcessError, "private controller preset could not be written")
		}
	}
	conf := filepath.Join(privateRoot, ".coop-conf-disabled")
	projection.files = append(projection.files, conf)
	if err := writeCredentialArtifact(conf, nil); err != nil {
		return projection, acpFailure(sessionACPCredentialError, "private config isolation could not be written")
	}
	if err := r.projectSessionConfigFiles(sourceRoot, bound, projection, mcpSnapshot); err != nil {
		return projection, err
	}
	startupDeadline := boxCredentialDeadline(bound, deadline)
	var defaults strings.Builder
	for _, selected := range accounts {
		provider := agent
		if selected.Provider != target.Provider {
			var ok bool
			provider, ok = agents.Get(selected.Provider)
			if !ok {
				return projection, acpFailure(sessionACPCredentialError, "preset role provider is unavailable")
			}
		}
		var err error
		if job.ModelCredentials == "controller" {
			if r.service == nil || r.service.modelAccess == nil {
				return projection, acpFailure(sessionACPCredentialError, "controller model relay is unavailable")
			}
		} else {
			err = r.prepareProjectedAccount(projection, selected, provider, startupDeadline)
		}
		if err != nil {
			return projection, err
		}
		defaults.WriteString(selected.Provider + "=" + selected.Account() + "\n")
	}
	// A child sees only the provider defaults for the accounts this box needs.
	path := filepath.Join(privateRoot, "defaults")
	projection.files = append(projection.files, path)
	if err := writePrivateConfig(path, []byte(defaults.String())); err != nil {
		return projection, acpFailure(sessionACPCredentialError, "private account selection could not be written")
	}
	return projection, nil
}

func projectedJobAccounts(job workerproto.JobSpec, lead agents.Target) ([]agents.Target, error) {
	if job.Preset == nil {
		return []agents.Target{lead}, nil
	}
	recipe, err := job.Preset.Recipe(job.Targets, job.RepositoryReadOnly)
	if err != nil {
		return nil, err
	}
	return workerproto.PresetAccounts(recipe, lead)
}

func (r *sessionTurnRunner) prepareProjectedAccount(projection *sessionACPProjection, target agents.Target, agent agents.Agent, startupDeadline time.Time) error {
	if !validSessionPathComponent(target.Provider) || !validSessionPathComponent(target.Account()) {
		return acpFailure(sessionACPCredentialError, "selected credential account is invalid")
	}
	privateProfile := filepath.Join(projection.privateRoot, target.Provider, "profiles", target.Account())
	if err := ensurePrivateDirectory(privateProfile); err != nil {
		return acpFailure(sessionACPCredentialError, "private credential account is unsafe")
	}
	instructionFile := agent.InstructionFile()
	if !validArtifactName(instructionFile) {
		return acpFailure(sessionACPCredentialError, "provider instruction filename is invalid")
	}
	privateInstruction := filepath.Join(privateProfile, instructionFile)
	if err := removeProjectedSessionFile(privateInstruction); err != nil {
		return acpFailure(sessionACPCredentialError, "private provider instructions are unsafe")
	}
	// The box overlays the trusted generated instructions read-only. Keep the underlying
	// session-private path absent so a prior turn cannot author its next trusted frame.
	projection.files = append(projection.files, privateInstruction)
	prepareCtx, cancel := context.WithDeadline(context.Background(), startupDeadline)
	canonical, err := box.PrepareNativeAccount(prepareCtx, r.sourceCfg, target.Provider, target.Account(), startupDeadline)
	cancel()
	if err != nil {
		return acpFailure(sessionACPCredentialError, "selected canonical account is unavailable")
	}
	if !canonical {
		return acpFailure(sessionACPCredentialError, "selected account needs host sign-in")
	}

	return nil
}

// sessionMCPSnapshot is a session's private MCP file, nil when it has none. A job never inherits the
// operator's shared servers, so the file holds only the controller's server, and an offline box
// reaches no server by URL, the controller's included.
func sessionMCPSnapshot(bound session.Session) ([]byte, error) {
	if bound.ControllerTools == nil || bound.NetworkMode == string(egress.None) {
		return nil, nil
	}
	snapshot, err := mcp.BindControllerTools(nil, bound.ControllerTools.Endpoint)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPCredentialError, "controller MCP binding is invalid"), err)
	}
	return snapshot, nil
}

// sessionEnvFile is the env file a session's child starts its box from, empty when it needs none: the
// job's environment and the controller's token. A job never inherits the operator's shared env file.
func sessionEnvFile(bound session.Session) ([]byte, error) {
	job, err := sessionJobSpec(bound)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPCredentialError, "session job environment is invalid"), err)
	}
	keys := make([]string, 0, len(job.Environment))
	for key := range job.Environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var data []byte
	for _, key := range keys {
		data = append(data, key+"="+job.Environment[key]+"\n"...)
	}
	// An offline session has no controller server to authenticate (sessionMCPSnapshot left it out).
	if bound.ControllerTools != nil && bound.NetworkMode != string(egress.None) {
		data, err = bindControllerToolsEnv(data, bound.ControllerTools.Token)
		if err != nil {
			return nil, acpFailure(sessionACPCredentialError, "controller MCP environment is invalid")
		}
	}
	return data, nil
}

func (r *sessionTurnRunner) projectSessionConfigFiles(
	sourceRoot string,
	bound session.Session,
	projection *sessionACPProjection,
	mcpSnapshot []byte,
) error {
	envDestination := filepath.Join(projection.privateRoot, "env")
	if err := removeProjectedSessionFile(envDestination); err != nil {
		return acpFailure(sessionACPCredentialError, "stale private config is unsafe")
	}
	env, err := sessionEnvFile(bound)
	if err != nil {
		return err
	}
	if len(env) != 0 {
		projection.files = append(projection.files, envDestination)
		if err := writeCredentialArtifact(envDestination, env); err != nil {
			return acpFailure(sessionACPCredentialError, "private config projection failed")
		}
	}
	instructionsDestination := filepath.Join(projection.privateRoot, "INSTRUCTIONS.md")
	if err := removeProjectedSessionFile(instructionsDestination); err != nil {
		return acpFailure(sessionACPCredentialError, "stale private config is unsafe")
	}
	sourcePath, err := filepath.Abs(filepath.Clean(filepath.Join(sourceRoot, "INSTRUCTIONS.md")))
	if err != nil {
		return acpFailure(sessionACPCredentialError, "source private config path is invalid")
	}
	if sameOrBelow(sourcePath, projection.privateRoot) {
		return acpFailure(sessionACPCredentialError, "source private config overlaps session state")
	}
	if err := ensureNoSymlinkPath(filepath.Dir(sourcePath)); err != nil {
		return acpFailure(sessionACPCredentialError, "source private config path is unsafe")
	}
	instructions, present, err := readCredentialArtifact(sourcePath)
	if err != nil {
		return acpFailure(sessionACPCredentialError, "source private config is unsafe")
	}
	if present {
		if bytes.IndexByte(instructions, 0) >= 0 {
			return acpFailure(sessionACPCredentialError, "source private config is invalid")
		}
		projection.files = append(projection.files, instructionsDestination)
		if err := writeCredentialArtifact(instructionsDestination, instructions); err != nil {
			return acpFailure(sessionACPCredentialError, "private config projection failed")
		}
	}
	mcpDestination := filepath.Join(projection.privateRoot, "mcp.json")
	if err := removeProjectedSessionFile(mcpDestination); err != nil {
		return acpFailure(sessionACPCredentialError, "stale private config is unsafe")
	}
	if mcpSnapshot != nil {
		projection.files = append(projection.files, mcpDestination)
		if err := writeCredentialArtifact(mcpDestination, mcpSnapshot); err != nil {
			return acpFailure(sessionACPCredentialError, "private config projection failed")
		}
	}
	return nil
}

func bindControllerToolsEnv(source []byte, token string) ([]byte, error) {
	for _, line := range strings.Split(string(source), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, _ := strings.Cut(line, "=")
		if strings.TrimSpace(key) == mcp.ControllerToolsTokenEnv {
			return nil, errors.New("reserved controller token environment is already present")
		}
	}
	bound := append([]byte(nil), source...)
	if len(bound) > 0 && bound[len(bound)-1] != '\n' {
		bound = append(bound, '\n')
	}
	bound = append(bound, mcp.ControllerToolsTokenEnv...)
	bound = append(bound, '=')
	bound = append(bound, token...)
	bound = append(bound, '\n')
	return bound, nil
}

// CleanupSession removes transient runtime state left by interrupted processes. Agent-owned
// session history and Compose volumes are deliberately preserved.
func (r *sessionTurnRunner) CleanupSession(ctx context.Context, bound session.Session) error {
	return errors.Join(
		r.cleanupPendingTurnRuntimes(ctx, bound),
		r.cleanupKnownSessionRuntime(ctx, bound),
	)
}

// A pre-owner-binding session proves only runtimes named by this store's session and turn IDs.
// Its workspace, services and fork registry have no proven owner and must not be consulted.
func (r *sessionTurnRunner) CleanupUnprovenSessionRuntime(ctx context.Context, bound session.Session) error {
	if r == nil || r.store == nil || r.rt.Name == "" || r.stateRoot == "" || !validSessionPathComponent(bound.ID) {
		return acpFailure(sessionACPCleanupError, "unproven session runtime authority is unavailable")
	}
	if err := r.failedSessionProcessGone(bound.ID); err != nil {
		return err
	}
	r.warmMu.Lock()
	warm := r.warm[bound.ID] != nil
	r.warmMu.Unlock()
	if warm {
		return acpFailure(sessionACPCleanupError, "unproven session has a live warm process")
	}
	root, err := filepath.EvalSymlinks(r.stateRoot)
	if err != nil || !filepath.IsAbs(root) || ensureNoSymlinkPath(filepath.Join(root, "acp", bound.ID)) != nil {
		return acpFailure(sessionACPCleanupError, "private session state is unsafe")
	}

	// Validate every saved receipt before touching any box: a foreign label in a later
	// page must not turn a partially completed cleanup into an authority grant.
	runIDs := []string{sessionWarmRunID(bound.ID)}
	var after int64
	for {
		turns, listErr := r.store.ListTurns(ctx, bound.ID, after, 1000)
		if listErr != nil {
			return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("list session turns", listErr.Error()))
		}
		for _, turn := range turns {
			if turn.SessionID != bound.ID || turn.ID == "" || turn.Ordinal <= after {
				return acpFailure(sessionACPCleanupError, "session turn identity is invalid")
			}
			runID := sessionTurnRunID(bound.ID, turn.ID)
			if turn.RuntimeRunID != "" && turn.RuntimeRunID != runID && turn.RuntimeRunID != runIDs[0] {
				return acpFailure(sessionACPCleanupError, "session turn runtime identity is invalid")
			}
			runIDs = append(runIDs, runID)
			after = turn.Ordinal
		}
		if len(turns) < 1000 {
			break
		}
	}
	for _, runID := range runIDs {
		reapCtx, cancel := context.WithTimeout(ctx, sessionRuntimeReapTimeout)
		_, err := r.rt.RemoveByLabel(reapCtx, box.LabelRun, runID)
		cancel()
		if err != nil {
			return acpFailure(sessionACPCleanupError, sessionACPBoundedDetail("runtime cleanup failed", err.Error()))
		}
	}
	// Credentials are transient; the provider's native transcript under this private
	// tree is not. The existing selective cleanup leaves that history intact.
	return r.cleanupSessionCredentials(bound)
}

func (r *sessionTurnRunner) cleanupPendingTurnRuntimes(ctx context.Context, bound session.Session) error {
	if r == nil || r.store == nil {
		return acpFailure(sessionACPCleanupError, "turn runtime authority is unavailable")
	}
	turns, err := r.store.ListSessionRuntimeCleanupTurns(ctx, bound.ID)
	if err != nil {
		return acpFailure(sessionACPCleanupError,
			sessionACPBoundedDetail("list runtime cleanup receipts", err.Error()))
	}
	var errs []error
	for _, turn := range turns {
		if err := r.ReapInterruptedTurn(ctx, bound, turn); err != nil {
			errs = append(errs, fmt.Errorf("turn %s: %w", turn.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (r *sessionTurnRunner) cleanupKnownSessionRuntime(ctx context.Context, bound session.Session) error {
	r.forgetRotation(bound.ID)
	return errors.Join(
		r.evictWarmExecution(bound.ID),
		r.failedSessionProcessGone(bound.ID),
		r.removeTurnBox(bound.Repository, sessionWarmRunID(bound.ID)),
		r.cleanupSessionCredentials(bound),
		r.stopSessionServices(ctx, bound),
	)
}

func (r *sessionTurnRunner) stopSessionChild(id string, child *sessionACPProcess) error {
	err := child.stop()
	if err != nil {
		r.warmMu.Lock()
		if r.failedProcesses == nil {
			r.failedProcesses = make(map[string]*sessionACPProcess)
		}
		r.failedProcesses[id] = child
		r.warmMu.Unlock()
	}
	return err
}

// A successful Docker removal cannot stand in for failed host process cleanup.
// Keep the exact process until both its wait and process group prove it is gone.
// Never signal a saved PID later: it may have been reused by another process.
func (r *sessionTurnRunner) failedSessionProcessGone(id string) error {
	r.warmMu.Lock()
	defer r.warmMu.Unlock()
	child := r.failedProcesses[id]
	if child == nil {
		return nil
	}
	if child.cmd == nil || child.cmd.Process == nil || !child.exited.Load() || processidentity.GroupAlive(child.cmd.Process.Pid) {
		return acpFailure(sessionACPCleanupError, "ACP process cleanup remains unproven")
	}
	delete(r.failedProcesses, id)
	return nil
}

func (r *sessionTurnRunner) cleanupSessionCredentials(bound session.Session) error {
	if r == nil || r.sourceCfg == nil || r.stateRoot == "" || !validSessionPathComponent(bound.ID) {
		return acpFailure(sessionACPCleanupError, "projected credential cleanup is unavailable")
	}
	root, err := filepath.EvalSymlinks(r.stateRoot)
	if err != nil || !filepath.IsAbs(root) {
		return acpFailure(sessionACPCleanupError, "private credential root is invalid")
	}
	privateRoot := filepath.Join(root, "acp", bound.ID)
	if _, err := os.Lstat(privateRoot); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return acpFailure(sessionACPCleanupError, "private credential root inspection failed")
	}
	target, err := agents.ParseTarget(bound.Target)
	if err != nil || len(target.Accounts) > 1 {
		return acpFailure(sessionACPCleanupError, "session target is invalid")
	}
	if err := ensureNoSymlinkPath(privateRoot); err != nil {
		return acpFailure(sessionACPCleanupError, "private credential root is unsafe")
	}
	if target.Account() == "" {
		target.Accounts = []string{r.sourceCfg.DefaultProfileOf(target.Provider)}
	}
	accounts := []agents.Target{target}
	if sessionHasJobField(bound, "preset") {
		job, jobErr := sessionJobSpec(bound)
		if jobErr == nil {
			var selected []agents.Target
			selected, jobErr = projectedJobAccounts(job, target)
			if jobErr == nil {
				accounts = selected
			}
		}
		if jobErr != nil {
			err = acpFailure(sessionACPCleanupError, "cannot verify preset accounts during cleanup")
		}
	}
	for _, selected := range accounts {
		err = errors.Join(err, cleanupProjectedAccount(privateRoot, selected))
	}
	var paths []string
	for _, name := range []string{"defaults", "env", "mcp.json", "INSTRUCTIONS.md", ".coop-conf-disabled", box.ControllerPresetFile} {
		paths = append(paths, filepath.Join(privateRoot, name))
	}
	err = errors.Join(err, (&sessionACPProjection{files: paths}).remove())
	// A filtered child's MCP handoff that a crash stranded between its write and the daemon's read.
	handoffs, _ := filepath.Glob(sessionMCPHandoffPath(privateRoot, "*"))
	for _, handoff := range handoffs {
		if removeErr := removeProjectedSessionFile(handoff); removeErr != nil {
			err = errors.Join(err, acpFailure(sessionACPCleanupError, "a stranded MCP handoff could not be removed"))
		}
	}
	return err
}

func cleanupProjectedAccount(privateRoot string, target agents.Target) error {
	provider, ok := agents.Get(target.Provider)
	account := target.Account()
	if !ok || !validSessionPathComponent(account) {
		return acpFailure(sessionACPCleanupError, "session credential account is invalid")
	}
	profile := filepath.Join(privateRoot, target.Provider, "profiles", account)
	if err := ensureNoSymlinkPath(profile); err != nil {
		return acpFailure(sessionACPCleanupError, "private credential account is unsafe")
	}
	var err error
	if name := provider.InstructionFile(); validArtifactName(name) {
		err = (&sessionACPProjection{files: []string{filepath.Join(profile, name)}}).remove()
	}
	if provider.HostCredential().Declared() {
		vault := filepath.Join(privateRoot, target.Provider, "host-credentials", account)
		if pathErr := ensureNoSymlinkPath(vault); pathErr != nil {
			return errors.Join(err, acpFailure(sessionACPCleanupError, "private host credential account is unsafe"))
		}
		if vaultErr := box.RemoveHostCredential(&config.Config{ConfigDir: privateRoot}, provider, account); vaultErr != nil {
			err = errors.Join(err, acpFailure(sessionACPCleanupError, "projected API key cleanup failed"))
		}
	}
	return err
}

func (r *sessionTurnRunner) stopSessionServices(parent context.Context, bound session.Session) error {
	if bound.State == session.SessionDiscarded {
		return nil
	}
	if bound.Workspace == "" && bound.Repository == "" && bound.ForkName == "" && bound.ForkGeneration == "" {
		return nil // a workspace-less session has no project whose services could have started
	}
	if r == nil || r.rt.Name == "" || bound.Workspace == "" || bound.Repository == "" {
		return acpFailure(sessionACPCleanupError, "session services cleanup is unavailable")
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, sessionRuntimeReapTimeout)
	defer cancel()
	stopServices := func() error {
		if sessionHasProjectRuntime(bound) {
			return box.StopControllerServices(ctx, r.rt, bound.Workspace, false)
		}
		return box.StopSessionServices(ctx, r.rt, bound.Workspace, bound.Repository)
	}
	if err := stopServices(); err != nil {
		// Carry the cause: "session services cleanup failed" alone cannot tell a
		// slow daemon from a broken compose project, and the difference is the fix.
		return acpFailure(
			sessionACPCleanupError,
			sessionACPBoundedDetail("session services cleanup failed", err.Error()),
		)
	}
	return nil
}

func validSessionPathComponent(value string) bool {
	if value == "" || value == "." || value == ".." || filepath.Base(value) != value || strings.HasPrefix(value, "-") {
		return false
	}
	return !strings.ContainsAny(value, "/\\\x00\r\n")
}

func validArtifactName(value string) bool {
	return validSessionPathComponent(value) && value != "defaults"
}

func sameOrBelow(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func ensurePrivateDirectory(path string) error {
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("private directory must be absolute")
	}
	if err := EnsureAncestors(path); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

func ensureNoSymlinkPath(path string) error {
	current := filepath.Clean(path)
	for {
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				current = filepath.Dir(current)
				if current == filepath.Dir(current) {
					break
				}
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("path is not a real directory")
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return nil
}

func readCredentialArtifact(path string) ([]byte, bool, error) {
	return agents.ReadOptionalCredentialArtifact(path, sessionACPArtifactLimit)
}

func writeCredentialArtifact(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return errors.New("existing credential artifact is unsafe")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		_ = os.Remove(path)
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		_ = os.Remove(path)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func writePrivateConfig(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func (r *sessionTurnRunner) startChildWithRunID(ctx context.Context, bound session.Session, runID, privateRoot string) (*sessionACPProcess, error) {
	if r.service != nil {
		r.service.runtimeMu.Lock()
		poisoned, held := r.service.runtimeSlots[bound.ID]
		r.service.runtimeMu.Unlock()
		if !held || poisoned {
			return nil, acpFailure(sessionACPProcessError, "session has no clean runtime capacity reservation")
		}
	}
	executable := r.executable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil || executable == "" {
			return nil, acpFailure(sessionACPProcessError, "Coop executable is unavailable")
		}
	}
	// A row stored in a removed execution mode never starts, least of all as a writable session.
	if bound.Mode != "normal" || bound.Target == "" {
		return nil, acpFailure(sessionACPProcessError, "bound session mode or target is invalid")
	}
	if !filepath.IsAbs(bound.Repository) || !filepath.IsAbs(bound.Workspace) ||
		bound.Workspace != forkspace.Workspace(bound.Repository, bound.ForkName) ||
		!forkspace.ValidExistingName(bound.ForkName) {
		return nil, acpFailure(sessionACPProcessError, "bound fork identity is invalid")
	}
	identity, ok, generationErr := forkspace.ReadGeneration(bound.Repository, bound.ForkName)
	if generationErr != nil || !ok || bound.ForkGeneration != "" && string(identity.Generation) != bound.ForkGeneration {
		return nil, acpFailure(sessionACPProcessError, "bound fork generation is invalid")
	}
	if generationErr := forkspace.ValidateGenerationWorkspace(bound.Repository, identity); generationErr != nil {
		return nil, acpFailure(sessionACPProcessError, "bound fork workspace was replaced")
	}
	if reservation, reserved, reserveErr := forkspace.ReadWorkspaceReservation(bound.Repository, identity); reserveErr != nil ||
		!reserved || r.store == nil || !reservation.MatchesSessionOwner(r.store.ID(), bound.ID) {
		return nil, acpFailure(sessionACPProcessError, "bound session workspace reservation is invalid")
	}
	if !validSessionRunID(runID) {
		return nil, acpFailure(sessionACPProcessError, "session run identity is invalid")
	}
	if err := ensurePrivateDirectory(privateRoot); err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session private state is unsafe"), err)
	}
	workdir := StableWorkdir
	// Every session's output root lives in private state, mounted over the fork's empty
	// .coop-output: a read-only fork could not hold it, and in a writable one staged attachments
	// would be untracked changes that block review and leak into checkpoints.
	if _, err := prepareSessionOutputRoot(bound.Workspace); err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session output root is invalid"), err)
	}
	outputRoot, err := preparePrivateSessionOutputRoot(r.stateRoot, bound.ID)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session output state is invalid"), err)
	}
	if !bound.RepositoryReadOnly {
		if err := moveWorkspaceTextArtifacts(bound.Workspace, outputRoot); err != nil {
			return nil, errors.Join(acpFailure(sessionACPProcessError, "session workspace attachments could not move"), err)
		}
	}
	// The capture is appended last, so a session's frozen posture wins over any COOP_EGRESS the
	// daemon's own configuration would otherwise have passed through.
	network, err := networkChildEnvironment(bound, runID)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session network capture is invalid"), err)
	}
	job, err := sessionJobSpec(bound)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session job authority is invalid"), err)
	}
	launchCfg, err := AdmitJobResources(r.sourceCfg, r.rt, job.Resources)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session job resources are unavailable"), err)
	}
	env := append(sessionACPChildEnvironment(
		bound.Repository, bound.Companions, bound.RepositoryReadOnly, privateRoot, runID,
		launchCfg, r.rt.Name,
	), network...)
	if r.store == nil || r.store.ID() == "" {
		return nil, acpFailure(sessionACPProcessError, "session store ownership is unavailable")
	}
	runtimeEnv, err := controllerRuntimeChildEnvironment(bound)
	if err != nil {
		return nil, errors.Join(acpFailure(sessionACPProcessError, "session project runtime is invalid"), err)
	}
	env = append(env, runtimeEnv...)
	if job.ModelCredentials == "controller" {
		encoded, err := box.ControllerModelEnvironment(filepath.Join(r.stateRoot, "control.sock"), bound.ID, bound.JobDigest)
		if err != nil {
			return nil, err
		}
		env = append(env, box.ControllerModelsEnv+"="+encoded)
	}
	secretsEnv, err := sessionSecretsEnv(r.stateRoot, bound.ID, job)
	if err != nil {
		return nil, acpFailure(sessionACPProcessError, err.Error())
	}
	env = append(env, secretsEnv...)
	if job.Preset != nil {
		_, digest, err := box.EncodeControllerPreset(bound.JobDigest, job)
		if err != nil {
			return nil, err
		}
		env = append(env, box.ControllerPresetDigestEnv+"="+digest)
	}
	env = append(env, "COOP_SESSION_STORE_ID="+r.store.ID())
	env = append(env, SessionOutputRootEnv+"="+outputRoot)
	activityRole := forkspace.ExecutionRoleActiveTurn
	if runID == sessionWarmRunID(bound.ID) {
		activityRole = forkspace.ExecutionRoleWarm
	}
	env = append(env, "COOP_ACP_ACTIVITY_ROLE="+string(activityRole))
	// An online child's secret-bearing MCP servers reach its credential broker — the filtered gateway's,
	// or the helper beside an open box — whose listeners and stand-ins only that child knows: it hands
	// over its adapter's list, and nothing is rendered from the real private env. An offline child has
	// no MCP servers.
	mcpHandoff := ""
	if bound.NetworkMode != string(egress.None) {
		mcpHandoff = sessionMCPHandoffPath(privateRoot, runID)
		if err := removeProjectedSessionFile(mcpHandoff); err != nil {
			return nil, acpFailure(sessionACPCredentialError, "a stale MCP handoff is unsafe")
		}
		env = append(env, box.SessionMCPHandoffEnv+"="+mcpHandoff)
	}
	var cmd *exec.Cmd
	if r.command != nil {
		cmd = r.command(executable, "fork", bound.ForkName, "acp", bound.Target)
	} else {
		cmd = exec.Command(executable, "fork", bound.ForkName, "acp", bound.Target)
	}
	if cmd == nil {
		return nil, acpFailure(sessionACPProcessError, "Coop child could not be constructed")
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := ctx.Err(); err != nil {
		return nil, classifyContextFailure(err)
	}
	target, err := agents.ParseTarget(bound.Target)
	if err != nil {
		return nil, acpFailure(sessionACPInvalidTarget, "session target must be one explicit provider and account")
	}
	if _, ok := agents.Get(target.Provider); !ok {
		return nil, acpFailure(sessionACPInvalidTarget, "session target provider is unavailable")
	}
	if mcpHandoff != "" {
		// The child renders the list, but a private copy it could not load never reaches it.
		if _, _, err := mcp.ReadValidatedSnapshot(filepath.Join(privateRoot, "mcp.json")); err != nil {
			return nil, errors.Join(acpFailure(sessionACPCredentialError, "private MCP projection is invalid"), err)
		}
	}
	stateRoot, rootErr := filepath.EvalSymlinks(r.stateRoot)
	if rootErr != nil || privateRoot != filepath.Join(stateRoot, "acp", bound.ID) {
		return nil, acpFailure(sessionACPProcessError, "private session history root is invalid")
	}
	privateCfg, configErr := r.sourceCfg.WithNativeAuthorityRoot(r.sourceCfg.ConfigDir)
	if configErr != nil {
		return nil, configErr
	}
	privateCfg.ConfigDir = privateRoot
	nativeHome, err := box.PrepareNativeHome(ctx, privateCfg, target.Provider, target.Account(), bound.Repository, true)
	if err != nil {
		return nil, acpFailure(sessionACPProcessError, "session native home identity is invalid")
	}
	process, err := startSessionACPProcess(cmd)
	if process != nil {
		process.runID = runID
		process.nativeHome = nativeHome
		process.mcpHandoff = mcpHandoff
		process.cwd = workdir
		process.outputRoot = outputRoot
		process.stopGrace = sessionACPStopGrace
		if bound.NetworkMode == string(egress.Filtered) {
			process.stopGrace = sessionACPFilteredStopGrace
		}
	}
	return process, err
}

// The canonical broker renews throughout a turn, including while its child is warm.
// Admission needs startup readiness, not a portable token covering the whole turn.
func boxCredentialDeadline(_ session.Session, deadline time.Time) time.Time {
	if horizon := time.Now().Add(2 * time.Minute); deadline.After(horizon) {
		return horizon
	}
	return deadline
}

// sessionMCPHandoffPath is where a filtered child of this run hands over its ACP MCP list: in the
// session's private root, named by the run, so an overlapping execution never reads another's.
func sessionMCPHandoffPath(privateRoot, runID string) string {
	return filepath.Join(privateRoot, "mcp-handoff-"+runID+".json")
}

// sessionACPMCPServerParam is the "mcpServers" value for session/new and session/load. The
// adapter fingerprints cwd plus this list to decide whether a load can reuse its process, so the
// two requests must carry the identical value — and an empty list, never a null.
func sessionACPMCPServerParam(servers []map[string]any) any {
	if len(servers) == 0 {
		return []any{}
	}
	return servers
}

func sessionACPChildEnvironment(
	repo string,
	companions []session.CompanionRepository,
	repositoryReadOnly bool,
	privateRoot, runID string,
	cfg *config.Config,
	runtimeName string,
) []string {
	blocked := map[string]bool{}
	for _, name := range agents.Names() {
		if agent, ok := agents.Get(name); ok {
			for _, key := range agent.CredentialEnvKeys() {
				blocked[key] = true
			}
		}
	}
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if blocked[key] || (strings.HasPrefix(key, "COOP_") && !strings.HasPrefix(key, "COOP_TEST_SESSION_")) {
			continue
		}
		env = append(env, item)
	}
	env = append(env,
		"COOP_REPO="+repo,
		"COOP_CONFIG_DIR="+privateRoot,
		"COOP_CONF="+filepath.Join(privateRoot, ".coop-conf-disabled"),
		"COOP_HOMES=1",
		"COOP_SESSION_RUN_ID="+runID,
	)
	if home := os.Getenv("COOP_HOME"); home != "" { // the child keeps the same settings folder
		env = append(env, "COOP_HOME="+home)
	}
	if repositoryReadOnly {
		env = append(env, "COOP_SESSION_REPOSITORY_READ_ONLY=1")
	}
	if len(companions) > 0 {
		// CompanionRepository contains strings only, so this encoding cannot fail.
		data, _ := json.Marshal(companions)
		env = append(env, "COOP_SESSION_COMPANIONS="+string(data))
	}
	if runtimeName != "" {
		env = append(env, "COOP_RUNTIME="+runtimeName)
	}
	if cfg != nil {
		env = append(env, "COOP_NATIVE_AUTHORITY_DIR="+cfg.NativeAuthorityConfig().ConfigDir)
		stringsByKey := map[string]string{
			"COOP_BASE_IMAGE":   cfg.BaseImage,
			"COOP_WORKDIR":      cfg.Workdir,
			"COOP_HOME_IN_BOX":  cfg.HomeInBox,
			"COOP_IMAGE":        cfg.ImageOverride,
			"COOP_SERVICES_NET": cfg.ServicesNet,
			"COOP_MEMORY":       cfg.Memory,
			"COOP_CPUS":         cfg.CPUs,
			"COOP_PIDS":         cfg.Pids,
			"COOP_EGRESS":       egress.Mode(cfg.Egress).Word(), // the child parses the person's word, not the internal none
		}
		for _, key := range []string{
			"COOP_BASE_IMAGE", "COOP_WORKDIR", "COOP_HOME_IN_BOX", "COOP_IMAGE",
			"COOP_SERVICES_NET", "COOP_MEMORY", "COOP_CPUS", "COOP_PIDS", "COOP_EGRESS",
		} {
			if cfg.Explicit(key) {
				env = append(env, key+"="+stringsByKey[key])
			}
		}
		boolsByKey := map[string]bool{
			"COOP_NETWORK":           cfg.Network,
			"COOP_AUTO_UP":           cfg.AutoUp,
			"COOP_CACHE":             cfg.Cache,
			"COOP_NO_NEW_PRIVILEGES": cfg.NoNewPrivileges,
		}
		for _, key := range []string{"COOP_NETWORK", "COOP_AUTO_UP", "COOP_CACHE", "COOP_NO_NEW_PRIVILEGES"} {
			if cfg.Explicit(key) {
				env = append(env, key+"="+strconv.FormatBool(boolsByKey[key]))
			}
		}
	}
	return env
}

func sessionTurnRunID(sessionID, turnID string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + turnID))
	return "session-" + fmt.Sprintf("%x", sum[:12])
}

func sessionWarmRunID(sessionID string) string {
	sum := sha256.Sum256([]byte("warm\x00" + sessionID))
	return "session-" + fmt.Sprintf("%x", sum[:12])
}

func validSessionRunID(value string) bool {
	if !strings.HasPrefix(value, "session-") || len(value) != len("session-")+24 {
		return false
	}
	for _, r := range value[len("session-"):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func RunIDFromEnv() string {
	value := os.Getenv("COOP_SESSION_RUN_ID")
	if validSessionRunID(value) {
		return value
	}
	return ""
}

func configureSessionTarget(settings []agents.ACPSessionSetting, sessionID string, request func(string, any, string) (json.RawMessage, error)) error {
	for _, setting := range settings {
		if setting.Method == agents.ACPSetModel {
			_, err := request("session/set_model", map[string]string{"sessionId": sessionID, "modelId": setting.Value}, sessionID)
			if err != nil {
				return err
			}
			continue
		}
		// Permission handling belongs to the session runner. Only apply the
		// model, effort and service options selected by the target.
		if setting.ConfigID == "mode" {
			continue
		}
		reply, err := request("session/set_config_option", map[string]string{
			"sessionId": sessionID, "configId": setting.ConfigID, "value": setting.Value,
		}, sessionID)
		var failure *sessionACPFailure
		if setting.Optional && errors.As(err, &failure) && failure.rejected {
			continue // the adapter does not offer it for this model: keep its default
		}
		if err != nil {
			return err
		}
		var result struct {
			Options []struct {
				ID    string `json:"id"`
				Value any    `json:"currentValue"`
			} `json:"configOptions"`
		}
		confirmed := false
		if json.Unmarshal(reply, &result) == nil {
			for _, option := range result.Options {
				value, ok := option.Value.(string)
				if option.ID == setting.ConfigID && ok && value != "" && (value == setting.Value || setting.ResolvesAlias) {
					confirmed = true
					break
				}
			}
		}
		if !confirmed {
			return acpFailure(sessionACPProtocolError, "the adapter did not select the requested "+setting.ConfigID)
		}
	}
	return nil
}

type sessionACPProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	wait      chan error
	waitDone  chan struct{}
	readStop  chan struct{}
	frames    chan sessionACPFrame
	closeOnce sync.Once
	stopOnce  sync.Once
	stopErr   error
	runID     string
	// cwd is the working directory INSIDE the box: stable for new sessions, but the
	// original host path for older native histories that must still load by cwd.
	cwd             string
	outputRoot      string
	mcpServers      []map[string]any
	mcpHandoff      string // a filtered child's MCP list, read once after initialize
	nextID          int64
	initialized     bool
	nativeSessionID string
	// nativeHome is the selected complete ACP home in session-private host state.
	nativeHome             string
	imageCapable           bool
	embeddedContextCapable bool
	stderr                 *sessionACPStderr
	exited                 atomic.Bool
	// stopGrace is how long this child may take to stop itself after its
	// input closes, before it is signalled. A launched child gets at least
	// sessionACPStopGrace, a filtered one sessionACPFilteredStopGrace.
	stopGrace time.Duration
}

type sessionACPStderr struct {
	mu    sync.Mutex
	tail  []byte
	bytes int64
	lines int64
}

func (w *sessionACPStderr) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.bytes += int64(len(p))
	w.lines += int64(bytes.Count(p, []byte{'\n'}))
	if len(p) >= sessionACPStderrLimit {
		w.tail = append(w.tail[:0], p[len(p)-sessionACPStderrLimit:]...)
		return len(p), nil
	}
	overflow := len(w.tail) + len(p) - sessionACPStderrLimit
	if overflow > 0 {
		copy(w.tail, w.tail[overflow:])
		w.tail = w.tail[:len(w.tail)-overflow]
	}
	w.tail = append(w.tail, p...)
	return len(p), nil
}

func (w *sessionACPStderr) String() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.tail)
}

// size is how much the child printed in all, not only the tail kept.
func (w *sessionACPStderr) size() (written, lines int64) {
	if w == nil {
		return 0, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytes, w.lines
}

// sessionACPStderrClasses are the fixed word classes an exit may name. Only a class name ever
// leaves Coop, never the words that matched.
var sessionACPStderrClasses = []struct {
	name    string
	pattern *regexp.Regexp
}{
	{"rate limit", regexp.MustCompile(`rate.?limit|too many requests|\b429\b`)},
	{"usage limit", regexp.MustCompile(`usage.?limit|quota|insufficient credit`)},
	{"authentication", regexp.MustCompile(`unauthori[sz]ed|unauthenticated|not authenticated|authentication|forbidden|\b40[13]\b|invalid api key|token expired|refresh token`)},
	{"timeout", regexp.MustCompile(`timeout|timed out|deadline exceeded`)},
	{"network", regexp.MustCompile(`connection (refused|reset)|econn(reset|refused)|enotfound|getaddrinfo|socket hang up|network|certificate|\btls\b`)},
	{"memory", regexp.MustCompile(`out of memory|cannot allocate memory|oom.?kill`)},
	{"crash", regexp.MustCompile(`panic|fatal|uncaught|unhandled|traceback|segmentation fault|stack overflow`)},
}

var sessionACPStderrNumber = regexp.MustCompile(`[0-9a-fA-F]*[0-9][0-9a-fA-F]*`)

// sessionACPExitShape says how a child that closed before its response ended, without a byte
// of what it printed.
//
// Six model processes in one campaign (2026-10-12) closed about 17 s into their turns with no
// usage and no events, and nothing on record said why: stderr is withheld, because a crashing
// process can print anything it had in memory, and safeSessionACPExitDetail's allowlist matched
// none of them. Whether the child exited or was killed, how much it printed, which fixed word
// classes its output contains, and a digest of its shape group identical exits and point at a
// cause. Digits and hex runs are masked before the digest, so timestamps, process ids and
// request ids do not split one cause into many shapes.
func sessionACPExitShape(process *sessionACPProcess, exited bool) string {
	written, lines := process.stderr.size()
	parts := []string{sessionACPExitStatus(process, exited)}
	if written == 0 {
		return strings.Join(append(parts, "no stderr"), "; ")
	}
	tail := process.stderr.String()
	masked := sessionACPStderrNumber.ReplaceAllString(strings.ToLower(tail), "#")
	digest := sha256.Sum256([]byte(masked))
	parts = append(parts, fmt.Sprintf("stderr %d lines, %d bytes, shape %x", lines, written, digest[:6]))
	text := strings.ToLower(tail)
	var classes []string
	for _, class := range sessionACPStderrClasses {
		if class.pattern.MatchString(text) {
			classes = append(classes, class.name)
		}
	}
	if len(classes) > 0 {
		parts = append(parts, "mentions "+strings.Join(classes, ", "))
	}
	return strings.Join(parts, "; ")
}

func sessionACPExitStatus(process *sessionACPProcess, exited bool) string {
	if !exited {
		return "process still running"
	}
	if process.cmd == nil || process.cmd.ProcessState == nil {
		return "exit status unknown"
	}
	state := process.cmd.ProcessState
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return fmt.Sprintf("killed by signal %d (%s)", int(status.Signal()), status.Signal())
	}
	return fmt.Sprintf("exit status %d", state.ExitCode())
}

// sessionACPRejectionDetail renders an adapter's JSON-RPC error as a bounded single line.
//
// The adapter's own `message` is the diagnostic: a spent quota, a retired model id and a revoked
// login need different fixes, and no log downstream can recover the payload. Box stderr, by
// contrast, stays allowlisted in safeSessionACPExitDetail because a crashing process can print
// anything it had in memory.
//
// It is normalised to one line, stripped of control characters, and truncated: it reaches an
// operator through a turn's error detail, and an adapter is not a trusted formatter.
//
// A bare "Internal error" is the one message that is not the diagnostic: the ACP SDKs answer
// any exception a handler did not expect with it and carry the exception's message in `data`.
// A worker failed ten turns in 40 minutes on 2026-10-17 with nothing on record but those two
// words, so that rejection names its data as well.
func sessionACPRejectionDetail(raw json.RawMessage) string {
	const rejected = "ACP request was rejected"
	const internal = "Internal error"
	var payload struct {
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return rejected
	}
	cause := payload.Message
	if strings.TrimSpace(cause) == internal {
		if data := sessionACPErrorData(payload.Data); data != "" {
			cause = internal + ": " + data
		}
	}
	return sessionACPBoundedDetail(rejected, cause)
}

// sessionACPErrorData is the cause a JSON-RPC error's data names: its text, its `details` text
// (codex-acp's shape for an exception), or else the data itself as compact JSON.
func sessionACPErrorData(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var described struct {
		Details string `json:"details"`
	}
	if json.Unmarshal(raw, &described) == nil && strings.TrimSpace(described.Details) != "" {
		return described.Details
	}
	var compact bytes.Buffer
	if len(raw) == 0 || json.Compact(&compact, raw) != nil {
		return ""
	}
	switch compact.String() {
	case "null", "{}", "[]":
		return ""
	}
	return compact.String()
}

// sessionACPBoundedDetail appends a cause to a fixed prefix as one bounded, control-free line —
// the shape a turn's error detail and an operator's log line both need. An empty or
// whitespace-only cause yields just the prefix, never a dangling colon.
func sessionACPBoundedDetail(prefix, cause string) string {
	message := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, cause)
	message = strings.Join(strings.Fields(message), " ")
	if message == "" {
		return prefix
	}
	if len(message) > sessionACPRejectionLimit {
		message = strings.TrimSpace(message[:sessionACPRejectionLimit]) + "…"
	}
	return prefix + ": " + message
}

func safeSessionACPExitDetail(stderr string) string {
	text := strings.ToLower(stderr)
	switch {
	case strings.Contains(text, "image \"") && strings.Contains(text, "not built") && strings.Contains(text, "coop build"):
		return "Coop box image is not built; run 'coop build'"
	case strings.Contains(text, "no space left on device"):
		return "Coop runtime storage is full"
	case strings.Contains(text, "cannot connect to the docker daemon") || strings.Contains(text, "is the docker daemon running"):
		return "Coop cannot reach the Docker runtime"
	case strings.Contains(text, "not authenticated") && strings.Contains(text, "coop login"):
		return "the configured Coop account is not authenticated; run 'coop login'"
	default:
		return ""
	}
}

func sessionACPChildClosedFailure(process *sessionACPProcess) error {
	detail := "ACP child closed before its response"
	if process != nil {
		// Stdout EOF can precede cmd.Wait's stderr copy. Give an exiting child a
		// bounded chance to finish so its safe launch diagnostic is not lost.
		exited := false
		if process.waitDone != nil {
			select {
			case <-process.waitDone:
				exited = true
			case <-time.After(sessionACPTermGrace):
			}
		}
		if diagnostic := safeSessionACPExitDetail(process.stderr.String()); diagnostic != "" {
			detail += ": " + diagnostic
		}
		detail += " (" + sessionACPExitShape(process, exited) + ")"
	}
	return acpFailure(sessionACPProcessError, detail)
}

func startSessionACPProcess(cmd *exec.Cmd) (*sessionACPProcess, error) {
	// Wait must not close stdout while the frame reader still has output to drain.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, acpFailure(sessionACPProcessError, "ACP stdout pipe could not be created")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stdout.Close()
		stdoutWriter.Close()
		return nil, acpFailure(sessionACPProcessError, "ACP stdin pipe could not be created")
	}
	process := &sessionACPProcess{
		cmd: cmd, stdin: stdin, stdout: stdout,
		wait: make(chan error, 1), waitDone: make(chan struct{}), readStop: make(chan struct{}),
		frames: make(chan sessionACPFrame, 1), stderr: &sessionACPStderr{},
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = process.stderr
	err = cmd.Start()
	_ = stdoutWriter.Close()
	if err != nil {
		process.closePipes()
		return nil, acpFailure(sessionACPProcessError, "ACP child could not be started")
	}
	go func() {
		err := cmd.Wait()
		process.exited.Store(true)
		process.wait <- err
		close(process.waitDone)
	}()
	go readSessionACPFrames(process.stdout, process.readStop, process.frames)
	return process, nil
}

func (p *sessionACPProcess) closePipes() {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		_ = p.stdout.Close()
	})
}

func (p *sessionACPProcess) stop() error {
	if p == nil {
		return nil
	}
	p.stopOnce.Do(func() { p.stopErr = p.stopProcess() })
	return p.stopErr
}

func (p *sessionACPProcess) stopProcess() error {
	close(p.readStop)
	_ = p.stdin.Close()
	// Closing its input is how this protocol says "we are done". A child that owns
	// host resources gets that chance first and keeps its output until it takes it,
	// because only the child itself can seal and remove what it created.
	stopped := p.stopGrace > 0 && waitSessionACP(p.wait, p.stopGrace)
	_ = p.stdout.Close()

	if p.cmd.Process != nil && !stopped {
		if _, done := pollWait(p.wait); !done {
			signalSessionACPGroup(p.cmd.Process.Pid, syscall.SIGTERM)
			if !waitSessionACP(p.wait, max(sessionACPTermGrace, p.stopGrace)) {
				signalSessionACPGroup(p.cmd.Process.Pid, syscall.SIGKILL)
				if !waitSessionACP(p.wait, sessionACPKillGrace) {
					return acpFailure(sessionACPCleanupError, "ACP child did not stop")
				}
			}
		}
	}
	if p.cmd.Process != nil && processidentity.GroupAlive(p.cmd.Process.Pid) {
		signalSessionACPGroup(p.cmd.Process.Pid, syscall.SIGKILL)
		if !waitSessionACPGroupGone(p.cmd.Process.Pid, sessionACPKillGrace) {
			return acpFailure(sessionACPCleanupError, "ACP process group survived cleanup")
		}
	}
	return nil
}

// sessionCancelCleanupWait is how long a cancel waits for its turn's cleanup: the longest an
// ordinary child's stopProcess takes without failing (its grace, in which the proxy removes its
// own box, SIGTERM with the same grace, then SIGKILL and the process-group check) plus the
// cancellation receipt, in every
// network mode. It is capped there because the worker connector sends write requests one at a
// time, so every other session's request waits behind a cancel. A slower cleanup answers
// operation_uncertain and settles the operation later.
const sessionCancelCleanupWait = sessionACPStopGrace + max(sessionACPTermGrace, sessionACPStopGrace) +
	2*sessionACPKillGrace + sessionACPCleanupTimeout

func pollWait(wait <-chan error) (error, bool) {
	select {
	case err := <-wait:
		return err, true
	default:
		return nil, false
	}
}

func waitSessionACP(wait <-chan error, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-wait:
		return true
	case <-timer.C:
		return false
	}
}

func signalSessionACPGroup(pid int, signal syscall.Signal) {
	if syscall.Kill(-pid, signal) != nil {
		_ = syscall.Kill(pid, signal)
	}
}

func waitSessionACPGroupGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for processidentity.GroupAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return !processidentity.GroupAlive(pid)
}

type sessionACPFrame struct {
	line []byte
	err  error
}

// Delivery happened. Keep its receipt even if the caller cancels, with the
// same bounded custody budget as a completed answer.
func (r *sessionTurnRunner) checkpointPromptSent(sessionID, turnID string) error {
	checkpointCtx, checkpointCancel := context.WithTimeout(context.Background(), sessionACPCompletionTimeout)
	_, err := r.store.MarkTurnSent(checkpointCtx, sessionID, turnID)
	checkpointErr := checkpointCtx.Err()
	checkpointCancel()
	if err != nil && errors.Is(checkpointErr, context.DeadlineExceeded) {
		return acpFailure(session.CodeInternal, "timed out recording delivered prompt")
	}
	return err
}

func (r *sessionTurnRunner) runACP(
	ctx context.Context,
	process *sessionACPProcess,
	bound session.Session,
	leased session.Turn,
	promptText string,
	checkpointSend bool,
) (message string, artifacts []session.OutputArtifact, reported session.Usage, stop session.StopReason, runErr error) {
	if process == nil || process.frames == nil {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProcessError, "ACP child is unavailable")
	}
	frames := process.frames
	// The adapter's own rate-limit markers, resolved from the rung this child is running.
	limitTarget, _ := agents.ParseTarget(bound.Target)
	limitProvider := limitTarget.Provider
	rungAgent, _ := agents.Get(limitProvider) // nil for an unknown provider: every chunk then counts as answer text
	var transcriptBytes int
	var assistant []byte
	var outputArtifacts []session.OutputArtifact
	var cumulativeCostUSD float64
	var costRecorded bool
	var observed session.Usage
	defer func() {
		reported = observed
		reported.CostUSD, reported.CostRecorded = cumulativeCostUSD, costRecorded
	}()
	collectAssistant := false
	// Narration is bound to the admitted prompt for the same reason assistant
	// text is: startup, auth, and status frames are not work the caller asked
	// for. close() runs before this function returns, so every activity event
	// is sequenced below the turn.completed that completeTurn appends after it.
	activity := newSessionActivity(r.store, bound, leased.ID, process.cwd, r.activityClock)
	defer func() {
		drainCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), sessionACPCleanupTimeout,
		)
		activity.close(drainCtx)
		cancel()
	}()
	next := func() json.RawMessage {
		process.nextID++
		return json.RawMessage(strconv.FormatInt(process.nextID, 10))
	}
	writeRequest := func(id json.RawMessage, method string, params any) error {
		line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil || len(line)+1 > sessionACPFrameLimit {
			return acpFailure(sessionACPProtocolError, "outgoing ACP frame exceeded its bound")
		}
		line = append(line, '\n')
		if err := writeSessionACP(ctx, process, line); err != nil {
			if ctx.Err() != nil {
				return turnDeadline(ctx.Err(), "sending "+method+" to the agent")
			}
			return err
		}
		return nil
	}
	handle := func(frame []byte, expectedSession string) (json.RawMessage, string, error) {
		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
			Result  json.RawMessage `json:"result"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(frame, &envelope); err != nil || envelope.JSONRPC != "2.0" {
			return nil, "", acpFailure(sessionACPProtocolError, "malformed ACP frame")
		}
		imageFrame := false
		if envelope.Method != "" {
			if envelope.Method == "session/update" {
				if collectAssistant {
					var err error
					imageFrame, err = accumulateSessionACPUpdateArtifacts(rungAgent, envelope.Params, expectedSession, &assistant, &outputArtifacts)
					if err != nil {
						return nil, "", err
					}
					if amount, ok := sessionACPReportedCost(envelope.Params); ok {
						cumulativeCostUSD, costRecorded = amount, true
					}
					if rungAgent != nil {
						activity.observePublicMessage(envelope.Params, rungAgent.ACPProgressChunk)
					}
					activity.observe(envelope.Params)
					// Only the admitted prompt's own updates are transcript. History an adapter
					// replays while answering session/load is read and discarded, and would
					// otherwise fail every turn once a long session's history passed the bound.
					transcriptBytes += sessionACPUpdateTranscriptBytes(
						envelope.Params,
						len(frame)+1,
						imageFrame,
					)
					if transcriptBytes > sessionACPTranscriptLimit {
						return nil, "", acpFailure(sessionACPProtocolError, "ACP transcript exceeded its bound")
					}
				}
				return nil, "", nil
			}
			if len(envelope.ID) == 0 || bytes.Equal(bytes.TrimSpace(envelope.ID), []byte("null")) {
				return nil, "", nil
			}
			if envelope.Method == "session/request_permission" {
				var params struct {
					Options  []permOption `json:"options"`
					ToolCall struct {
						ToolCallID string `json:"toolCallId"`
					} `json:"toolCall"`
				}
				if err := json.Unmarshal(envelope.Params, &params); err != nil {
					return nil, "", acpFailure(sessionACPProtocolError, "malformed permission request")
				}
				outcome := map[string]any{"outcome": "cancelled"}
				decision := "cancelled"
				option := chooseSessionACPAllow(params.Options)
				if option != "" {
					outcome = map[string]any{"outcome": "selected", "optionId": option}
					decision = "selected"
				}
				if collectAssistant {
					// Nobody human answered this. Which way the policy answered
					// on their behalf is exactly the kind of fact a trace owes.
					activity.permission(
						params.ToolCall.ToolCallID, decision,
						option, permOptionKind(params.Options, option),
					)
				}
				if err := writeSessionACPResponse(ctx, process, envelope.ID, map[string]any{"outcome": outcome}); err != nil {
					return nil, "", err
				}
				return nil, "", nil
			}
			if err := writeSessionACPError(ctx, process, envelope.ID, -32601, "no capability"); err != nil {
				return nil, "", err
			}
			return nil, "", nil
		}
		transcriptBytes += len(frame) + 1
		if transcriptBytes > sessionACPTranscriptLimit {
			return nil, "", acpFailure(sessionACPProtocolError, "ACP transcript exceeded its bound")
		}
		return envelope.ID, string(envelope.Result), nil
	}
	cancelSession := func(sessionID string) {
		cancelCtx, cancel := context.WithTimeout(context.Background(), sessionACPTermGrace)
		defer cancel()
		if err := writeSessionACPJSON(cancelCtx, process, map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/cancel",
			"params":  map[string]any{"sessionId": sessionID},
		}); err == nil {
			// A successful pipe write is not a child acknowledgement. Let shutdown
			// close stdin and drain before signalling, retaining any larger allowance.
			process.stopGrace = max(process.stopGrace, sessionACPTermGrace)
		}
	}
	waitResponse := func(method string, id json.RawMessage, expectedSession string, cancelPrompt bool) (json.RawMessage, error) {
		// Only the admitted prompt can go quiet after its tools. A frame checks it as it
		// arrives; the ticker checks a provider that sends none at all.
		watchQuiet := cancelPrompt && expectedSession != "" && activity != nil
		var quietCheck <-chan time.Time
		if watchQuiet {
			ticker := time.NewTicker(sessionActivityQuietCheck)
			defer ticker.Stop()
			quietCheck = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				if cancelPrompt && expectedSession != "" {
					cancelSession(expectedSession)
				}
				return nil, turnDeadline(ctx.Err(), "waiting for the agent to answer "+method)
			case <-quietCheck:
				if quiet := activity.quiet(); quiet != nil {
					cancelSession(expectedSession)
					return nil, quiet
				}
			case frame := <-frames:
				if frame.err != nil {
					if errors.Is(frame.err, io.EOF) {
						return nil, sessionACPChildClosedFailure(process)
					}
					return nil, frame.err
				}
				responseID, result, err := handle(frame.line, expectedSession)
				if err != nil {
					return nil, err
				}
				// After handling, and only for the admitted prompt: startup and auth frames
				// are not the turn's progress, and a frame that narrated something has
				// already moved the window it would otherwise be announced in.
				if collectAssistant {
					activity.frame(len(frame.line), sessionACPFrameKind(frame.line))
					if watchQuiet {
						if quiet := activity.quiet(); quiet != nil {
							cancelSession(expectedSession)
							return nil, quiet
						}
					}
				}
				if responseID != nil && bytes.Equal(bytes.TrimSpace(responseID), bytes.TrimSpace(id)) {
					var envelope struct {
						Error json.RawMessage `json:"error"`
					}
					if err := json.Unmarshal(frame.line, &envelope); err != nil {
						return nil, acpFailure(sessionACPProtocolError, "malformed ACP response")
					}
					if len(envelope.Error) != 0 && string(envelope.Error) != "null" {
						// A rate limit is the one rejection a target ladder can act on, so it is
						// classified here instead of being flattened into the generic rejection.
						// Output exhaustion is excluded: the same rung can continue that turn.
						if hint := ladder.ACPErrorLimitHint(
							envelope.Error, time.Now(), ladder.ACPRateSignals(limitProvider),
						); hint.Limited && !hint.OutputLimited {
							return nil, &sessionACPFailure{
								code:    sessionACPRateLimited,
								detail:  "provider rate limited the turn",
								resetAt: hint.ResetAt,
							}
						}
						return nil, &sessionACPFailure{
							code: sessionACPProtocolError, detail: sessionACPRejectionDetail(envelope.Error), rejected: true,
						}
					}
					return json.RawMessage(result), nil
				}
			}
		}
	}
	request := func(method string, params any, expectedSession string) (json.RawMessage, error) {
		id := next()
		if err := writeRequest(id, method, params); err != nil {
			return nil, err
		}
		return waitResponse(method, id, expectedSession, false)
	}

	createdNative := false
	if !process.initialized {
		initializeResult, err := request("initialize", map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": sessionACPClientCapabilities(),
		}, "")
		if err != nil {
			return "", nil, session.Usage{}, "", err
		}
		var initialized struct {
			ProtocolVersion   int `json:"protocolVersion"`
			AgentCapabilities struct {
				PromptCapabilities struct {
					Image           bool `json:"image"`
					EmbeddedContext bool `json:"embeddedContext"`
				} `json:"promptCapabilities"`
			} `json:"agentCapabilities"`
		}
		if json.Unmarshal(initializeResult, &initialized) != nil || initialized.ProtocolVersion != 1 {
			return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "ACP protocol version is unsupported")
		}
		process.imageCapable = initialized.AgentCapabilities.PromptCapabilities.Image
		process.embeddedContextCapable = initialized.AgentCapabilities.PromptCapabilities.EmbeddedContext
		if process.mcpHandoff != "" {
			// The adapter answered, so its box is running: the child wrote its list before starting it.
			servers, err := box.ReadSessionMCPHandoff(process.mcpHandoff, process.runID)
			_ = removeProjectedSessionFile(process.mcpHandoff)
			if err != nil {
				return "", nil, session.Usage{}, "", errors.Join(acpFailure(sessionACPCredentialError, "the session child handed over no MCP servers"), err)
			}
			process.mcpServers, process.mcpHandoff = servers.Forwarded, ""
		}
		mcpServers := sessionACPMCPServerParam(process.mcpServers)
		nativeID := bound.NativeSessionID
		if nativeID == "" {
			createdNative = true
			result, err := request("session/new", map[string]any{"cwd": process.cwd, "mcpServers": mcpServers}, "")
			if err != nil {
				return "", nil, session.Usage{}, "", err
			}
			var created struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(result, &created) != nil || !validACPSessionID(created.SessionID) {
				return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "session/new returned an invalid session id")
			}
			nativeID = created.SessionID
		} else if !validACPSessionID(nativeID) {
			return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "stored native session id is invalid")
		} else if _, err := request("session/load", map[string]any{"sessionId": nativeID, "cwd": process.cwd, "mcpServers": mcpServers}, nativeID); err != nil {
			return "", nil, session.Usage{}, "", err
		}
		// Daemon children run the adapter directly. A fresh or restored native
		// thread starts with its own model until it acknowledges this target.
		if rungAgent != nil {
			if err := configureSessionTarget(rungAgent.ACPSessionSettings(limitTarget), nativeID, request); err != nil {
				return "", nil, session.Usage{}, "", err
			}
		}
		process.nativeSessionID = nativeID
		process.initialized = true
	}
	nativeID := process.nativeSessionID
	if !validACPSessionID(nativeID) || (bound.NativeSessionID != "" && bound.NativeSessionID != nativeID) {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "warm ACP session identity changed")
	}
	if leased.ID == "" {
		return "", nil, session.Usage{}, "", nil
	}
	if bound.NativeSessionID == "" {
		_, err := r.store.BindNativeSession(ctx, bound.ID, nativeID)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil, session.Usage{}, "", turnDeadline(ctx.Err(), "recording native session identity")
			}
			return "", nil, session.Usage{}, "", err
		}
	}
	if checkpointSend {
		// This is startup, not cleanup: a busy store must not spend a live
		// turn's budget before its prompt has even been sent.
		_, err := r.store.MarkTurnSendIntent(ctx, bound.ID, leased.ID)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil, session.Usage{}, "", turnDeadline(ctx.Err(), "recording prompt send intent")
			}
			return "", nil, session.Usage{}, "", acpFailure(session.CodeInternal, "prompt send intent checkpoint failed")
		}
	}
	// Images and resources travel once per native session. A schema repair reloads the same native
	// session (session/load of bound.NativeSessionID; a different id is refused above), and a
	// semantic repair resumes the session the first delivery was bound to, so resending them
	// spent up to 8 MiB a round on content the session already holds. A first delivery, or any
	// send into a session created just now, still carries them. Text attachments are staged files
	// named in the text, so their notes stay.
	delivered := leased
	if !checkpointSend && !createdNative {
		delivered.Artifacts = nil
		for _, artifact := range leased.Artifacts {
			if isTextArtifact(artifact.MediaType) {
				delivered.Artifacts = append(delivered.Artifacts, artifact)
			}
		}
	}
	content, err := sessionACPInputContent(delivered, process.imageCapable, process.embeddedContextCapable, process.outputRoot)
	if err != nil {
		return "", nil, session.Usage{}, "", err
	}
	outputDir, outputRelative, err := prepareSessionOutputDirAtRoot(process.outputRoot, leased.ID)
	if err != nil {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "turn output directory could not be prepared")
	}
	defer removeSessionOutputDir(outputDir)
	if record := r.startPresetHistory(ctx, bound, leased, outputDir); record != nil {
		defer func() { record(runErr == nil) }()
	}
	// The note follows the caller's prompt. It names this turn's own
	// folder, so ahead of the prompt it ended the provider's prefix cache
	// before the caller's instructions: every routing and learning call
	// cached only Codex's own 12,160 tokens and paid for Ryker's ~5.5k
	// instructions in full (2026-09-27).
	content[0]["text"] = fmt.Sprintf("%s\n\n<coop-output>Save only final generated images and charts in %s. Use PNG, JPEG, WebP, or GIF; at most %d files and %d bytes total. Keep source data, virtual environments, caches, and other scratch content outside this directory. Do not put image bytes or data URLs in your reply. Refer to saved filenames in the structured response when the caller requests visuals. Direct image outputs returned by tools are captured in order as generated-1.png (or the matching image extension), generated-2.png, and so on.</coop-output>", promptText, outputRelative, session.MaxTurnArtifacts, session.MaxTurnArtifactBytes)
	prompt := map[string]any{"sessionId": nativeID, "prompt": content}
	id := next()
	sendErr := writeRequest(id, "session/prompt", prompt)
	r.recordPromptSent(ctx, bound, delivered, content, sendErr)
	if sendErr != nil {
		if ctx.Err() != nil {
			// Cancellation can win after delivery but before Write reports success.
			cancelSession(nativeID)
		}
		return "", nil, session.Usage{}, "", sendErr
	}
	if checkpointSend {
		if err := r.checkpointPromptSent(bound.ID, leased.ID); err != nil {
			return "", nil, session.Usage{}, "", err
		}
	}
	collectAssistant = true
	result, err := waitResponse("session/prompt", id, nativeID, true)
	if err != nil {
		return "", nil, session.Usage{}, "", err
	}
	// Usage, when the adapter reports it. ACP does not require it, and which
	// adapters populate it is not something this code can assume — so it is
	// read from both the documented _meta bag and a top-level field, and left
	// at zero otherwise. A caller distinguishes "nothing reported" from "free"
	// through Usage.Recorded rather than by reading a zero as a measurement.
	var promptResult struct {
		StopReason string    `json:"stopReason"`
		Usage      *acpUsage `json:"usage"`
		Meta       *struct {
			Usage     *acpUsage `json:"usage"`
			JetBrains struct {
				Air struct {
					Version        int                        `json:"version"`
					SessionFailure *sessionACPTerminalFailure `json:"sessionFailure"`
				} `json:"air"`
			} `json:"jetbrains"`
		} `json:"_meta"`
	}
	if json.Unmarshal(result, &promptResult) != nil || !validACPStopReason(promptResult.StopReason) {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "session/prompt returned an invalid stop reason")
	}
	observed = promptResult.Usage.session()
	if !observed.Recorded() && promptResult.Meta != nil {
		observed = promptResult.Meta.Usage.session()
	}
	// Some adapters report only the last model call; use their native turn record.
	if record, ok := turnRecordOf(limitProvider); ok {
		observed = wholeTurnUsage(ctx, record, process.nativeHome, nativeID, observed)
	}
	if promptResult.Meta != nil {
		if failure := sessionACPTerminalFailureError(
			promptResult.Meta.JetBrains.Air.Version,
			promptResult.Meta.JetBrains.Air.SessionFailure,
		); failure != nil {
			return "", nil, session.Usage{}, "", failure
		}
	}
	switch promptResult.StopReason {
	case "cancelled":
		return "", nil, session.Usage{}, "", acpFailure(sessionACPCancelledError, "ACP prompt was cancelled")
	case "error":
		// The agent failed on its own; nobody cancelled it.
		return "", nil, session.Usage{}, "", acpFailure(sessionACPAgentError, "the agent ended the turn with an error")
	}
	// max_tokens, max_turn_requests and refusal still carry a reply: the turn completes and
	// records the reason, so a controller can tell a cut-off or refused reply from a final one.
	if len(assistant) > sessionACPMessageLimit || !utf8.Valid(assistant) {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "assistant message exceeded its bound")
	}
	payload, err := json.Marshal(map[string]any{"text": string(assistant), "final": true})
	if err != nil || len(payload) > session.MaxEventPayloadBytes {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "assistant message exceeded its durable event bound")
	}
	files, err := collectSessionOutputDir(outputDir)
	if err != nil {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, err.Error())
	}
	for _, artifact := range files {
		outputArtifacts = appendOutputArtifact(outputArtifacts, artifact.Name, artifact.MediaType, artifact.Data)
	}
	if len(outputArtifacts) > session.MaxTurnArtifacts {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "turn produced too many output artifacts")
	}
	total := 0
	for _, artifact := range outputArtifacts {
		total += len(artifact.Data)
	}
	if total > session.MaxTurnArtifactBytes {
		return "", nil, session.Usage{}, "", acpFailure(sessionACPProtocolError, "turn output artifacts exceed their total bound")
	}
	return string(assistant), outputArtifacts, observed, session.StopReason(promptResult.StopReason), nil
}

// sessionACPClientCapabilities opts into typed failures and command-output deltas.
// Without these, adapters can flatten failures into answer text or omit shell output.
func sessionACPClientCapabilities() map[string]any {
	return map[string]any{
		"_meta": map[string]any{
			"terminal_output_delta": true,
			"jetbrains": map[string]any{
				"air": map[string]any{
					"version":      sessionACPAirVersion,
					"capabilities": []string{"sessionFailure"},
				},
			},
		},
	}
}

type sessionACPTerminalFailure struct {
	ID       string   `json:"id"`
	Revision int      `json:"revision"`
	Category string   `json:"category"`
	Severity string   `json:"severity"`
	Title    string   `json:"title"`
	Actions  []string `json:"actions"`
}

func sessionACPTerminalFailureError(version int, failure *sessionACPTerminalFailure) error {
	if failure == nil {
		return nil
	}
	if version < sessionACPAirVersion || failure.ID == "" || failure.Revision < 1 ||
		(failure.Severity != "error" && failure.Severity != "warning") ||
		strings.TrimSpace(failure.Title) == "" || len(failure.Actions) > 8 {
		return acpFailure(sessionACPProtocolError, "ACP typed provider failure was malformed")
	}
	if failure.Severity == "warning" {
		// The extension publishes warnings for advisories and retry-in-progress notices (an
		// `api_retry`); they describe the turn, not its outcome. The stop reason stays
		// authoritative, and the answer delivered beside a warning is a real answer. Only a
		// severity the extension does not define is malformed.
		return nil
	}

	switch failure.Category {
	case "limit":
		// Subscription exhaustion can offer account settings instead of retry.
		// Its typed provider diagnostic still permits the configured fallback;
		// output exhaustion belongs to the current turn and must never rotate.
		hint := ladder.DetectLimit(failure.Title, time.Now())
		if !hint.OutputLimited && (sessionACPFailureHasAction(failure, "retry") || hint.Limited) {
			return &sessionACPFailure{
				code:    sessionACPRateLimited,
				detail:  sessionACPBoundedDetail("provider rate limited the turn", failure.Title),
				resetAt: hint.ResetAt,
			}
		}
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider limit prevented the turn", failure.Title))
	case "connection":
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider connection failed", failure.Title))
	case "service":
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider service unavailable", failure.Title))
	case "access":
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider authentication failed", failure.Title))
	case "request":
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider rejected the request", failure.Title))
	case "unknown":
		return acpFailure(sessionACPProtocolError,
			sessionACPBoundedDetail("provider failed", failure.Title))
	default:
		return acpFailure(sessionACPProtocolError, "ACP typed provider failure was malformed")
	}
}

func sessionACPFailureHasAction(failure *sessionACPTerminalFailure, action string) bool {
	for _, candidate := range failure.Actions {
		if candidate == action {
			return true
		}
	}
	return false
}

func sessionACPUpdateTranscriptBytes(raw json.RawMessage, frameBytes int, imageFrame bool) int {
	if imageFrame {
		return 512
	}
	var envelope struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return frameBytes
	}
	switch envelope.Update.SessionUpdate {
	case "assistant_message_chunk", "agent_message_chunk":
		return frameBytes
	default:
		// Tool updates are inspected one frame at a time and then discarded. Charging their
		// cumulative bytes as retained transcript makes legitimate long turns fail without
		// adding a memory-safety boundary; the per-frame and turn deadline bounds still apply.
		return 0
	}
}

func readSessionACPFrames(reader io.Reader, stop <-chan struct{}, frames chan<- sessionACPFrame) {
	br := bufio.NewReaderSize(reader, sessionACPFrameLimit)
	for {
		line, err := readSessionACPLine(br)
		if len(line) > 0 {
			select {
			case frames <- sessionACPFrame{line: line}:
			case <-stop:
				return
			}
		}
		if err != nil {
			select {
			case frames <- sessionACPFrame{err: err}:
			case <-stop:
			}
			return
		}
	}
}

func readSessionACPLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		// ReadLine hands back a final unterminated fragment as if it were a whole line.
		part, err := reader.ReadSlice('\n')
		line = append(line, part...)
		if err == nil {
			line = bytes.TrimSuffix(line[:len(line)-1], []byte{'\r'})
		}
		if len(line) > sessionACPFrameLimit {
			return nil, acpFailure(sessionACPProtocolError, "ACP frame exceeded its bound")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			// A child that died mid-frame closed its output: drop the fragment so the
			// caller reports the exit instead of a malformed frame.
			return nil, err
		}
		return line, nil
	}
}

func writeSessionACP(ctx context.Context, process *sessionACPProcess, line []byte) error {
	result := make(chan error, 1)
	go func() {
		n, err := process.stdin.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			// A child that fails fast, such as one whose box image is missing, can exit before
			// this frame reaches it. The write then fails on a pipe the child no longer reads, or
			// one cmd.Wait has already closed, and only the child's exit says why.
			return sessionACPChildClosedFailure(process)
		}
		return nil
	case <-ctx.Done():
		return classifyContextFailure(ctx.Err())
	}
}

func writeSessionACPResponse(ctx context.Context, process *sessionACPProcess, id json.RawMessage, result any) error {
	return writeSessionACPJSON(ctx, process, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeSessionACPError(ctx context.Context, process *sessionACPProcess, id json.RawMessage, code int, message string) error {
	return writeSessionACPJSON(ctx, process, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func writeSessionACPJSON(ctx context.Context, process *sessionACPProcess, value any) error {
	line, err := json.Marshal(value)
	if err != nil || len(line)+1 > sessionACPFrameLimit {
		return acpFailure(sessionACPProtocolError, "ACP response exceeded its bound")
	}
	return writeSessionACP(ctx, process, append(line, '\n'))
}

func validACPSessionID(id string) bool {
	return id != "" && len(id) <= session.MaxIDBytes && utf8.ValidString(id) && !strings.ContainsAny(id, "\x00\r\n")
}

func validACPStopReason(reason string) bool {
	switch reason {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled", "error":
		return true
	default:
		return false
	}
}

// permOption is one choice in a session/request_permission request (ACP kinds: allow_once,
// allow_always, reject_once, reject_always). A four-line view of an EXTERNAL wire message, not
// shared logic: the ACP control plane decodes the same shape into its own struct and chooses with
// its own rules, which do not carry the id validation below.
type permOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// permOptionKind names the kind of the option that was actually chosen, so a
// recorded permission says "allow_always" rather than only an opaque id.
func permOptionKind(options []permOption, optionID string) string {
	if optionID == "" {
		return ""
	}
	for _, option := range options {
		if option.OptionID == optionID {
			return option.Kind
		}
	}
	return ""
}

func chooseSessionACPAllow(options []permOption) string {
	for _, want := range []string{"allow_always", "allow_once"} {
		for _, option := range options {
			if option.Kind == want && option.OptionID != "" && len(option.OptionID) <= session.MaxIDBytes && utf8.ValidString(option.OptionID) {
				return option.OptionID
			}
		}
	}
	return ""
}

// accumulateSessionACPUpdateArtifacts folds one session/update into the assistant text and output
// artifacts of the admitted prompt. agent (nil when the rung's provider is unknown) decides which
// assistant chunks are answer text rather than progress commentary — see Agent.ACPFinalChunk.
func accumulateSessionACPUpdateArtifacts(agent agents.Agent, raw json.RawMessage, expectedSession string, assistant *[]byte, artifacts *[]session.OutputArtifact) (bool, error) {
	var envelope struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			Meta          json.RawMessage `json:"_meta"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false, acpFailure(sessionACPProtocolError, "malformed session update")
	}
	if envelope.SessionID != "" && envelope.SessionID != expectedSession {
		return false, acpFailure(sessionACPProtocolError, "session update belongs to another session")
	}
	imageFrame, err := collectACPOutputImages(envelope.Update.Content, artifacts)
	if err != nil {
		return false, acpFailure(sessionACPProtocolError, err.Error())
	}
	if envelope.Update.SessionUpdate != "assistant_message_chunk" && envelope.Update.SessionUpdate != "agent_message_chunk" {
		return imageFrame, nil
	}
	// An adapter that streams progress commentary and the final answer through the same chunk
	// event marks them in _meta; only answer chunks join the assistant text. This runs for every
	// admitted prompt (the whole caller-visible reply, not just an output-contract candidate).
	if agent != nil && !agent.ACPFinalChunk(envelope.Update.Meta) {
		return imageFrame, nil
	}
	var content struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	}
	if err := json.Unmarshal(envelope.Update.Content, &content); err != nil {
		return false, acpFailure(sessionACPProtocolError, "malformed assistant message update")
	}
	if content.Type == "image" {
		return imageFrame, nil
	}
	if content.Type != "text" || content.Text == "" {
		// An embedded image resource is an image frame too: its bytes are not transcript.
		return imageFrame, nil
	}
	if !utf8.ValidString(content.Text) || len(*assistant)+len(content.Text) > sessionACPMessageLimit {
		return false, acpFailure(sessionACPProtocolError, "assistant message exceeded its bound")
	}
	*assistant = append(*assistant, content.Text...)
	return imageFrame, nil
}

func collectACPOutputImages(raw json.RawMessage, artifacts *[]session.OutputArtifact) (bool, error) {
	if artifacts == nil || len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, nil
	}
	var content any
	if err := json.Unmarshal(raw, &content); err != nil {
		return false, errors.New("malformed session update content")
	}
	nodes := 0
	return visitACPOutputImages(content, artifacts, 0, &nodes)
}

func visitACPOutputImages(value any, artifacts *[]session.OutputArtifact, depth int, nodes *int) (bool, error) {
	*nodes++
	if depth > 32 || *nodes > 4096 {
		return false, errors.New("session update content exceeded its structural bound")
	}
	switch value := value.(type) {
	case []any:
		found := false
		for _, item := range value {
			itemFound, err := visitACPOutputImages(item, artifacts, depth+1, nodes)
			if err != nil {
				return false, err
			}
			found = found || itemFound
		}
		return found, nil
	case map[string]any:
		if value["type"] == "image" {
			data, _ := value["data"].(string)
			mediaType, _ := value["mimeType"].(string)
			if err := addACPOutputImage(artifacts, data, mediaType); err != nil {
				return false, err
			}
			return true, nil
		}
		if value["type"] == "resource" {
			if resource, ok := value["resource"].(map[string]any); ok {
				blob, _ := resource["blob"].(string)
				mediaType, _ := resource["mimeType"].(string)
				if blob != "" && strings.HasPrefix(mediaType, "image/") {
					if err := addACPOutputImage(artifacts, blob, mediaType); err != nil {
						return false, err
					}
					return true, nil
				}
			}
		}
		found := false
		for _, item := range value {
			itemFound, err := visitACPOutputImages(item, artifacts, depth+1, nodes)
			if err != nil {
				return false, err
			}
			found = found || itemFound
		}
		return found, nil
	default:
		return false, nil
	}
}
