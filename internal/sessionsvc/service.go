package sessionsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/secretscan"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const (
	// DefaultStopTimeout is how long the service waits for in-flight work to wind down, and the
	// budget a host's own HTTP shutdown should match.
	DefaultStopTimeout = 5 * time.Second
)

// errSessionForkUnproven marks a session whose workspace authority cannot be proved at start —
// its generation record or workspace is gone, or the fork was recreated under the same name. The
// daemon quarantines such a session (every operation on it keeps failing the live authority
// check) instead of refusing to start for everyone else; its durable history stays untouched.
var errSessionForkUnproven = errors.New("remote session workspace authority is unproven")

var errLegacySessionForkUnproven = fmt.Errorf("%w: legacy remote session has no store-bound fork ownership proof", errSessionForkUnproven)

// oldSessionRowRefusal names a stored session this build no longer reads: one with no saved job
// (made before controller jobs), a blank or removed execution mode (readonly, bare), or a blank
// network mode. Such a row is quarantined at start, never run, resumed or discarded on a guess,
// and its owner either retires the record or discards the session with a build that still reads it.
func oldSessionRowRefusal(sess session.Session) error {
	var what string
	switch {
	case sess.JobDigest == "" || len(sess.JobDocument) == 0:
		what = "has no saved job (it predates controller jobs)"
	case sess.Mode == "":
		what = "has no execution mode (it predates session schema 22)"
	case sess.Mode != "normal":
		what = fmt.Sprintf("was created in the removed %q mode", sess.Mode)
	case sess.NetworkMode == "":
		what = "has no network mode (it predates session schema 21)"
	default:
		return nil
	}
	return fmt.Errorf("session %s %s; retire its record with a retire_quarantined discard, or cancel, close and discard "+
		"it first with a coop build at or before commit 29133b0e (session schema 26), then upgrade", sess.ID, what)
}

const (
	sessionPolicyMaxWarmIdleTimeout = time.Hour
	sessionServiceCleanupInterval   = time.Minute
	sessionOperationStaleAfter      = 2 * time.Minute
	sessionCreateConcurrency        = 2
	runtimeCleanupBatchSize         = 2
	startupReapErrorLimit           = 8
	defaultParkedRuntimeWait        = 10 * time.Second
	parkedRuntimePoll               = 25 * time.Millisecond
)

// executionConfig is derived from one authenticated, immutable controller job.
// It is never loaded from a local registry or persisted as a second authority.
type executionConfig struct {
	Repository         string
	Companions         []executionCompanion
	Targets            []agents.Target
	Preset             *preset.Preset
	OmitEnv            bool
	OmitMCP            bool
	RepositoryReadOnly bool
	Egress             executionNetwork
	Environment        map[string]string
	Check              workerproto.JobCheck
	Resources          workerproto.JobResources
	Runtime            *workerproto.JobRuntime
	MaxTurns           int
	MaxQueuedTurns     int
	MaxQueuedBytes     int
	TurnTimeout        time.Duration
	WarmIdleTimeout    time.Duration
	MaxPatchBytes      int
}

type executionNetwork struct {
	Mode               egress.Mode
	Rules              []egress.Rule
	ExportDestinations bool
}

type executionCompanion struct {
	Name       string
	Repository string
}

// sessionTargetList renders a ladder back to the target grammar.
func sessionTargetList(targets []agents.Target) string {
	parts := make([]string, len(targets))
	for i, target := range targets {
		parts[i] = target.String()
	}
	return strings.Join(parts, " ")
}

type CreateRemoteSessionRequest struct {
	Task              string                   `json:"task"`
	Job               json.RawMessage          `json:"job"`
	ExpectedJobDigest string                   `json:"expected_job_digest"`
	ControllerTools   *session.ControllerTools `json:"controller_tools,omitempty"`
	// Secrets is each job secret's value, by the names job.secrets lists. Coop keeps them out of
	// the box and gives them only to the session's broker (session_secrets.go).
	Secrets map[string]string `json:"secrets,omitempty"`
}

type EnsureWorkspaceTaskRequest struct {
	SessionID        string                    `json:"session_id"`
	ExpectedRevision int64                     `json:"expected_revision"`
	Task             tasks.ControllerTaskDraft `json:"task"`
}

// EnsureWorkspaceTask projects the exact controller-approved task into a writable session before
// its first turn. The filesystem projection is deterministic and the session binding is immutable,
// so a receipt lost after either write is reconciled by a same-key retry in the same process, until
// the stale reconciler marks the operation uncertain. After that, or a restart, the key replays
// operation_uncertain; the same request under a new key recovers the binding.
func (s *Service) EnsureWorkspaceTask(
	ctx context.Context,
	key string,
	req EnsureWorkspaceTaskRequest,
) (session.Session, error) {
	unlock := s.lockOperation(key)
	defer unlock()
	op, replay, err := s.store.ReserveOperation(ctx, "EnsureWorkspaceTask", key, req)
	if err != nil {
		return session.Session{}, err
	}
	if replay && op.State != session.OperationReserved && op.State != session.OperationRunning {
		return replaySessionOperation(op)
	}
	return s.executeEnsureWorkspaceTask(ctx, op, req)
}

func (s *Service) executeEnsureWorkspaceTask(
	ctx context.Context,
	op session.Operation,
	req EnsureWorkspaceTaskRequest,
) (session.Session, error) {
	if req.SessionID == "" || req.ExpectedRevision <= 0 {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidRequest, Detail: "session and revision are required",
		})
	}
	digest, err := tasks.ControllerTaskDraftSHA256(req.Task)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidRequest, Detail: err.Error(),
		})
	}
	intent, _ := json.Marshal(req)
	if op.State == session.OperationReserved {
		if err := s.store.MarkOperationRunning(ctx, op.ID, intent); err != nil {
			return session.Session{}, err
		}
	}
	sess, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if sess.WorkspaceTask == nil {
		release, ok := s.beginWorkspaceMutation(ctx, req.SessionID)
		if !ok {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidSessionState, Detail: "workspace task requires a parked runtime",
			})
		}
		defer release()
		// A competing binding may have finished between the first read and this fence.
		sess, err = s.store.GetSession(ctx, req.SessionID)
		if err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
		}
	}
	var binding session.WorkspaceTaskBinding
	if sess.WorkspaceTask != nil {
		// The binding may have committed before the operation receipt. Recover that exact
		// durable result without filesystem work, even if the session has since been used.
		if sess.WorkspaceTask.OfferRef != req.Task.OfferRef || sess.WorkspaceTask.DraftSHA256 != digest {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidRequest, Detail: "session is already bound to another workspace task",
			})
		}
		binding = *sess.WorkspaceTask
	} else {
		if err := requireSessionWorkspace(sess); err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
		}
		if sess.Revision != req.ExpectedRevision {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, session.RevisionConflict(req.ExpectedRevision, sess.Revision))
		}
		if sess.State != session.SessionOpen || sess.RepositoryReadOnly || sess.Activity != session.ActivityParked ||
			sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 || sess.TurnsUsed != 0 {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidSessionState, Detail: "workspace task requires an unused writable open session",
			})
		}
		if err := s.validateSessionForkAuthority(ctx, sess); err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidSessionState, Detail: err.Error(),
			})
		}
		if sessionHasJobField(sess, "workspace_input") {
			if req.Task.OfferRef != sess.ExternalRef {
				return session.Session{}, s.failServiceOperation(ctx, op.ID, checkpointRefusal("workspace input requires its original task offer"))
			}
			if pending, err := s.store.HasPendingWorkspaceRestore(ctx, sess.ID, ""); err != nil || pending {
				return session.Session{}, s.failServiceOperation(ctx, op.ID, errors.Join(err, checkpointRefusal("checkpoint recovery must finish first")))
			}
			if err := s.initializeFleetWorkspace(ctx, sess); err != nil {
				return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
			}
		}
		instance, err := tasks.EnsureControllerTask(sess.Workspace, req.Task)
		if err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidSessionState, Detail: err.Error(),
			})
		}
		binding = session.WorkspaceTaskBinding{
			QueueID: instance.Ref.QueueID, TaskID: instance.Ref.TaskID, ID: instance.Ref.ID,
			OfferRef: req.Task.OfferRef, DraftSHA256: digest,
		}
		if err := excludeWorkspaceTaskMetadata(sess.Workspace, binding.ID); err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
				Code: session.CodeInvalidSessionState, Detail: err.Error(),
			})
		}
	}
	bound, err := s.store.BindWorkspaceTask(ctx, req.SessionID, req.ExpectedRevision, binding)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	result, err := json.Marshal(bound)
	if err != nil {
		return session.Session{}, err
	}
	if err := s.store.CompleteOperation(ctx, op.ID, "session", bound.ID, result); err != nil {
		return session.Session{}, err
	}
	return bound, nil
}

func cloneControllerTools(value *session.ControllerTools) *session.ControllerTools {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

type Runner interface {
	Run(context.Context, session.Session, session.Turn) (session.Turn, error)
}

type sessionRunnerRuntimeCleaner interface {
	CleanupSession(context.Context, session.Session) error
}

// A quarantined workspace grants no authority for ordinary session cleanup.
type sessionRunnerUnprovenRuntimeCleaner interface {
	CleanupUnprovenSessionRuntime(context.Context, session.Session) error
}

type sessionRunnerParkedCleaner interface {
	CleanupParkedSession(context.Context, session.Session) error
}

type sessionRunnerClosedCleaner interface {
	CleanupClosedSession(context.Context, session.Session) error
}

type sessionRunnerPreparer interface {
	PrepareSession(context.Context, session.Session, time.Duration) error
}

type sessionRunnerWarmInspector interface {
	WarmSessionReady(session.Session) bool
}

type sessionRunnerWarmEvicter interface {
	EvictWarmSession(string) error
}

type sessionRunnerCloser interface {
	CloseWarmSessions() error
}

type sessionRunnerTurnReaper interface {
	ReapInterruptedTurn(context.Context, session.Session, session.Turn) error
}

type RunnerFactory func(*session.Store) Runner

// SourceRefresher uses trusted host credentials to fetch only the saved job's default
// ref. It must leave the admitted source and its working tree unchanged.
type WorkspaceInputFetcher func(context.Context, string, workerproto.BodyReference, io.Writer) error

type SourceRefresher func(context.Context, string, workerproto.JobSource, string) (string, error)

type Config struct {
	ModelAccess           ModelAccess
	StateRoot             string
	SourceConfig          *config.Config
	Runtime               runtime.Runtime
	Executable            string
	Host                  Host
	Runner                Runner
	RunnerFactory         RunnerFactory
	ReviewGate            ReviewGate
	SourceRefresher       SourceRefresher
	WorkspaceInputFetcher WorkspaceInputFetcher
	ReviewPublisher       ReviewPublisher
	StopTimeout           time.Duration
	CleanupInterval       time.Duration
	OperationStaleAfter   time.Duration
	// StorageLimits overrides the storage policy derived from the volume's measured capacity.
	StorageLimits *StorageLimits
	Logger        *slog.Logger
	// PublicationJournalPruner, when set, drops the publisher's evidence of settled publications.
	PublicationJournalPruner PublicationJournalPruner
}

// errSessionServiceStopping is the cause a stopping service cancels its workers with. A turn it
// interrupts stays active for the next start to settle, exactly as after a crash: interrupted when
// its prompt may have reached the provider, queued again when it cannot have. Nobody cancelled it.
var errSessionServiceStopping = errors.New("session service is stopping")

func sessionServiceStopping(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errSessionServiceStopping)
}

type sessionWorker struct {
	sessionID string
	trigger   chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
}

type activeSessionTurn struct {
	cancel    context.CancelFunc
	done      chan struct{}
	key       string
	request   session.CancelTurnRequest
	requested bool
}

type pendingSessionCancel struct {
	key     string
	request session.CancelTurnRequest
	ready   chan struct{}
}

type sessionOperationLock struct {
	mu   sync.Mutex
	refs int
}

type runtimeCleanupStamp struct {
	revision        int64
	updatedAt       time.Time
	turnID          string
	candidateSHA256 string
}

type runtimeCleanupCandidate struct {
	session  session.Session
	turn     *session.Turn
	unproven bool
}

type Service struct {
	serviceRelays         map[string]struct{}
	modelAccess           ModelAccess
	store                 *session.Store
	stateRoot             string
	sourceCfg             *config.Config
	rt                    runtime.Runtime
	executable            string
	host                  Host
	runner                Runner
	reviewGate            ReviewGate
	sourceRefresher       SourceRefresher
	workspaceInputFetcher WorkspaceInputFetcher
	reviewPublisher       ReviewPublisher
	journalPruner         PublicationJournalPruner
	stopTimeout           time.Duration
	cleanupInterval       time.Duration
	operationStaleAfter   time.Duration
	log                   *slog.Logger

	stopMu         sync.Mutex
	mu             sync.Mutex
	started        bool
	starting       bool
	ctx            context.Context
	cancel         context.CancelFunc
	workers        map[string]*sessionWorker
	active         map[string]*activeSessionTurn
	pendingCancels map[string]*pendingSessionCancel
	quarantineMu   sync.Mutex
	quarantined    map[string]struct{}
	wg             sync.WaitGroup

	operationMu                  sync.Mutex
	operationLocks               map[string]*sessionOperationLock
	backgroundActive             map[string]bool
	backgroundSlots              chan struct{}
	testBeforeCreatePin          func() error
	testBeforeCompanionPurge     func(string)
	testAfterTurnLease           func(session.Turn)
	testBeforeSubmitAdmission    func()
	testBeforeRuntimeReservation func()
	// testCancelCleanupWait replaces the cancel's wait for turn cleanup, which is tens of seconds
	// in production. Zero in production.
	testCancelCleanupWait time.Duration
	// testAdmitNetwork replaces create-time network admission. Real admission needs an owner
	// key, an approval and a Docker qualification; a test that only cares what the create path
	// does with the answer injects one. nil in production.
	testAdmitNetwork func(jobDigest, sessionID string, policy executionConfig, workspace, forkName string) (sessionNetworkBinding, error)
	// testSessionNetworkReads replaces the evidence read's registry reads: a retained run with
	// denials needs a qualified gateway execution nobody can create in a unit test. nil in production.
	testSessionNetworkReads func(bound session.Session, now time.Time) sessionNetworkReads
	runtimeMu               sync.Mutex
	runtimeLocks            map[string]*sessionOperationLock
	runtimeSlots            map[string]bool
	machine                 *workerproto.MachineCapacity
	runtimeRequests         map[string]workerproto.JobResources
	runtimeChanged          chan struct{}
	parkedRuntimeWait       time.Duration   // how long a "parked" precondition waits out a held runtime
	restoring               map[string]bool // sessions whose workspace a restore is rewriting right now
	testDuringRestoreFiles  func()          // test seam: runs while the restore holds the runtime and rewrites files
	runtimeCleanupMu        sync.Mutex
	runtimeCleanupCursor    int
	runtimeCleanupStampMu   sync.Mutex
	runtimeCleanupDone      map[string]runtimeCleanupStamp
	testBeforeCleanupStamp  func()
	testAfterStartupDrain   func()
	testStartupExecution    func(sessionID string)
	historicalMu            sync.Mutex
	historicalPending       map[string]struct{}
	// storage is this worker's own account of the disk it executes on: the configured limits, the
	// sticky allocation decision, and the last measurement. See storage.go.
	storage storageAccountant
	// accountUsage is the last provider read of each account's allowance (account_usage.go).
	// testAccountQuota and testUsageAccounts replace the provider read and the account listing in
	// a test, which would otherwise need signed-in credentials; nil in production.
	accountUsage      accountUsageState
	testAccountQuota  accountQuotaReader
	testUsageAccounts usageAccountLister
}

func NewService(cfg Config) (*Service, error) {
	if cfg.StateRoot == "" {
		return nil, errors.New("session state root is required")
	}
	sourceCfg := cfg.SourceConfig
	if sourceCfg == nil {
		var err error
		sourceCfg, err = config.Load()
		if err != nil {
			return nil, err
		}
		box.ResolveBaseImage(sourceCfg)
	}
	store, err := session.Open(cfg.StateRoot)
	if err != nil {
		return nil, err
	}
	service := &Service{
		modelAccess: cfg.ModelAccess,
		store:       store, stateRoot: cfg.StateRoot,
		sourceCfg: sourceCfg,
		rt:        cfg.Runtime, executable: cfg.Executable, host: cfg.Host, runner: cfg.Runner,
		reviewGate:            cfg.ReviewGate,
		sourceRefresher:       cfg.SourceRefresher,
		workspaceInputFetcher: cfg.WorkspaceInputFetcher,
		reviewPublisher:       cfg.ReviewPublisher,
		journalPruner:         cfg.PublicationJournalPruner,
		stopTimeout:           cfg.StopTimeout,
		cleanupInterval:       cfg.CleanupInterval,
		operationStaleAfter:   cfg.OperationStaleAfter,
		log:                   cfg.Logger,
		workers:               make(map[string]*sessionWorker), active: make(map[string]*activeSessionTurn),
		pendingCancels:   make(map[string]*pendingSessionCancel),
		quarantined:      make(map[string]struct{}),
		operationLocks:   make(map[string]*sessionOperationLock),
		backgroundActive: make(map[string]bool), backgroundSlots: make(chan struct{}, sessionCreateConcurrency),
		runtimeLocks:       make(map[string]*sessionOperationLock),
		runtimeCleanupDone: make(map[string]runtimeCleanupStamp),
		historicalPending:  make(map[string]struct{}),
		parkedRuntimeWait:  defaultParkedRuntimeWait,
	}
	if service.stopTimeout <= 0 {
		service.stopTimeout = DefaultStopTimeout
	}
	if service.cleanupInterval <= 0 {
		service.cleanupInterval = sessionServiceCleanupInterval
	}
	if service.operationStaleAfter <= 0 {
		service.operationStaleAfter = sessionOperationStaleAfter
	}
	if service.log == nil {
		service.log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if cfg.StorageLimits != nil {
		if err := service.setStorageLimits(*cfg.StorageLimits); err != nil {
			return nil, errors.Join(err, store.Close())
		}
	}
	if cfg.RunnerFactory != nil {
		service.runner = cfg.RunnerFactory(store)
	}
	if runner, ok := service.runner.(*sessionTurnRunner); ok {
		runner.service = service
	}
	return service, nil
}

// validSessionDigest is the shape every pinned digest takes: lowercase hex SHA-256.
func validSessionDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func (s *Service) Store() *session.Store { return s.store }

func (s *Service) lockOperation(key string) func() {
	s.operationMu.Lock()
	lock := s.operationLocks[key]
	if lock == nil {
		lock = &sessionOperationLock{}
		s.operationLocks[key] = lock
	}
	lock.refs++
	s.operationMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.operationMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.operationLocks, key)
		}
		s.operationMu.Unlock()
	}
}

// tryLockOperation reserves an idle operation key for watchdog reconciliation
// without waiting behind a live request. Registration and ownership are one
// critical section, so a replay cannot slip between the idle check and claim.
func (s *Service) tryLockOperation(key string) (func(), bool) {
	s.operationMu.Lock()
	if s.operationLocks[key] != nil {
		s.operationMu.Unlock()
		return nil, false
	}
	lock := &sessionOperationLock{refs: 1}
	lock.mu.Lock()
	s.operationLocks[key] = lock
	s.operationMu.Unlock()
	return func() {
		lock.mu.Unlock()
		s.operationMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.operationLocks, key)
		}
		s.operationMu.Unlock()
	}, true
}

func (s *Service) lockSessionRuntime(sessionID string) func() {
	unlock, _ := s.acquireSessionRuntime(sessionID, false)
	return unlock
}

// tryLockSessionRuntime is lockSessionRuntime without the wait: ok is false when a turn, review,
// or cleanup already owns the session's runtime, for callers whose precondition is "parked".
func (s *Service) tryLockSessionRuntime(sessionID string) (func(), bool) {
	return s.acquireSessionRuntime(sessionID, true)
}

// lockParkedRuntime takes the runtime for a caller whose precondition is "parked". The runtime
// janitor holds each parked session's runtime while it checks it, so a runtime held while the
// session has no turn is waited out for a few seconds. On 2026-10-11 a Ryker task follow-up
// stopped for a person on "restore requires a parked runtime" one second after its session was
// created, while the janitor checked that new, parked session. A session with a turn running or
// queued is still refused at once.
func (s *Service) lockParkedRuntime(ctx context.Context, sessionID string) (func(), bool) {
	deadline := time.Now().Add(s.parkedRuntimeWait)
	for {
		if unlock, ok := s.tryLockSessionRuntime(sessionID); ok {
			return unlock, true
		}
		if s.sessionHasTurn(ctx, sessionID) || !time.Now().Before(deadline) {
			return nil, false
		}
		timer := time.NewTimer(parkedRuntimePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
	}
}

// sessionHasTurn reports whether the store records a turn running or queued on the session, so a
// held runtime is that turn's and not a moment's housekeeping. A session it cannot read counts as
// having one.
func (s *Service) sessionHasTurn(ctx context.Context, sessionID string) bool {
	sess, err := s.store.GetSession(ctx, sessionID)
	return err != nil || sess.Activity != session.ActivityParked || sess.ActiveTurnID != "" ||
		sess.QueuedTurnCount > 0
}

// beginWorkspaceMutation fences checkpoint restore and initial controller-task projection
// against both runtime execution and turn admission. A turn queued first makes the caller's
// unused-session check refuse before any file work; SubmitTurn refuses while the mark is set.
func (s *Service) beginWorkspaceMutation(ctx context.Context, sessionID string) (func(), bool) {
	unlock, ok := s.lockParkedRuntime(ctx, sessionID)
	if !ok {
		return nil, false
	}
	s.runtimeMu.Lock()
	if s.restoring == nil {
		s.restoring = map[string]bool{}
	}
	s.restoring[sessionID] = true
	s.runtimeMu.Unlock()
	return func() {
		s.runtimeMu.Lock()
		delete(s.restoring, sessionID)
		s.runtimeMu.Unlock()
		unlock()
	}, true
}

func (s *Service) acquireSessionRuntime(sessionID string, try bool) (func(), bool) {
	s.runtimeMu.Lock()
	lock := s.runtimeLocks[sessionID]
	if lock == nil {
		lock = &sessionOperationLock{}
		s.runtimeLocks[sessionID] = lock
	}
	lock.refs++
	s.runtimeMu.Unlock()

	release := func() {
		s.runtimeMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.runtimeLocks, sessionID)
		}
		s.runtimeMu.Unlock()
	}
	if try {
		if !lock.mu.TryLock() {
			release()
			return nil, false
		}
	} else {
		lock.mu.Lock()
	}
	return func() {
		lock.mu.Unlock()
		release()
	}, true
}

func (s *Service) Start(parent context.Context) error {
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	if s.started || s.starting {
		s.mu.Unlock()
		return nil
	}
	s.starting = true
	s.mu.Unlock()
	if err := s.ensureRunner(); err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	if s.rt.Name == "docker" {
		s.measureRuntimeMachine(parent)
	}
	sessions, err := s.store.ListSessionsForRecovery(parent)
	if err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	quarantined := make(map[string]struct{})
	retired, err := s.store.RetiredQuarantinedSessions(parent)
	if err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	skipRuntimeRecovery := make(map[string]struct{}, len(retired))
	s.historicalMu.Lock()
	for _, id := range retired {
		s.historicalPending[id] = struct{}{}
		skipRuntimeRecovery[id] = struct{}{}
	}
	s.historicalMu.Unlock()
	var quarantinedIDs []string
	for index := range sessions {
		if sessions[index].State == session.SessionDiscarded {
			continue
		}
		if refusal := oldSessionRowRefusal(sessions[index]); refusal != nil {
			s.host.warnf("remote session %s is quarantined: %v; its record, workspace, and services were kept", sessions[index].ID, refusal)
			quarantined[sessions[index].ID] = struct{}{}
			quarantinedIDs = append(quarantinedIDs, sessions[index].ID)
			skipRuntimeRecovery[sessions[index].ID] = struct{}{}
			continue
		}
		bound, bindErr := s.ensureSessionForkAuthority(parent, sessions[index])
		if bindErr != nil {
			if errors.Is(bindErr, errSessionForkUnproven) {
				s.host.warnf("remote session %s is quarantined: %v; its record, workspace, and services were kept", sessions[index].ID, bindErr)
				quarantined[sessions[index].ID] = struct{}{}
				quarantinedIDs = append(quarantinedIDs, sessions[index].ID)
				skipRuntimeRecovery[sessions[index].ID] = struct{}{}
				continue
			}
			s.mu.Lock()
			s.starting = false
			s.mu.Unlock()
			return fmt.Errorf("bind remote session %s workspace authority: %w", sessions[index].ID, bindErr)
		}
		// Rebuild this preserving fence before startup can schedule or admit
		// work. Its still-valid workspace must never make the old warm box reusable.
		if s.sessionQuarantined(bound.ID) || s.quarantineUnusedWarmRuntime(parent, bound) {
			quarantined[bound.ID] = struct{}{}
			quarantinedIDs = append(quarantinedIDs, bound.ID)
			skipRuntimeRecovery[bound.ID] = struct{}{}
		}
		sessions[index] = bound
	}
	s.historicalMu.Lock()
	for id := range quarantined {
		s.historicalPending[id] = struct{}{}
	}
	s.historicalMu.Unlock()
	s.quarantineMu.Lock()
	clear(s.quarantined)
	for sessionID := range quarantined {
		s.quarantined[sessionID] = struct{}{}
	}
	s.quarantineMu.Unlock()
	cleanupTurns, err := s.store.ListRuntimeCleanupTurns(parent)
	if err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	reaper, canReap := s.runner.(sessionRunnerTurnReaper)
	byID := make(map[string]session.Session, len(sessions))
	startupAwaitingClean := make(map[string]session.Turn)
	for _, sess := range sessions {
		byID[sess.ID] = sess
	}
	needsReaper := false
	for _, turn := range cleanupTurns {
		if _, skip := skipRuntimeRecovery[turn.SessionID]; !skip {
			needsReaper = true
			break
		}
	}
	if needsReaper && !canReap {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return errors.New("startup recovery cannot prove interrupted runtime cleanup")
	}
	var reapErrors []error
	reapFailures := 0
	recordReapError := func(turnID string, err error) {
		reapFailures++
		if len(reapErrors) < startupReapErrorLimit {
			reapErrors = append(reapErrors, fmt.Errorf("turn %s: %s", turnID,
				sessionACPBoundedDetail("runtime cleanup failed", err.Error())))
		}
	}
	for _, turn := range cleanupTurns {
		if _, skip := skipRuntimeRecovery[turn.SessionID]; skip {
			continue
		}
		sess, ok := byID[turn.SessionID]
		if !ok {
			recordReapError(turn.ID, fmt.Errorf("session %s is missing", turn.SessionID))
			continue
		}
		if err := requireSessionForkAuthority(sess); err != nil {
			recordReapError(turn.ID, err)
			continue
		}
		if turn.State == session.TurnAwaitingValidation {
			stamp := runtimeCleanupStampFor(sess, &turn)
			if s.runtimeCleanupMatches(sess.ID, stamp) {
				startupAwaitingClean[turn.SessionID] = turn
				continue
			}
		}
		if err := reaper.ReapInterruptedTurn(parent, sess, turn); err != nil {
			recordReapError(turn.ID, err)
			continue
		}
		if turn.State == session.TurnAwaitingValidation {
			startupAwaitingClean[turn.SessionID] = turn
			s.markRuntimeCleanupDone(sess.ID, runtimeCleanupStampFor(sess, &turn))
		}
	}
	if reapFailures > 0 {
		if omitted := reapFailures - len(reapErrors); omitted > 0 {
			reapErrors = append(reapErrors, fmt.Errorf("%d additional runtime cleanup failures", omitted))
		}
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return fmt.Errorf("startup runtime cleanup failed: %w", errors.Join(reapErrors...))
	}
	if _, err := s.store.ReconcileInterruptedTurns(parent, append(retired, quarantinedIDs...)...); err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	sessions, err = s.store.ListSessionsForRecovery(parent)
	if err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return err
	}
	// Startup does not synchronously scan every historical runtime. Remember
	// the exact pre-existing sessions instead: the janitor handles the idle
	// backlog in bounded batches, while a recovered queued turn cleans its own
	// session just before execution.
	s.historicalMu.Lock()
	_, hasRuntimeCustody := s.runner.(sessionRunnerRuntimeCleaner)
	for _, sess := range sessions {
		if hasRuntimeCustody && sess.State != session.SessionDiscarded && requireSessionForkAuthority(sess) == nil {
			if turn, ok := startupAwaitingClean[sess.ID]; ok &&
				sess.Activity == session.ActivityRunning && sess.ActiveTurnID == turn.ID {
				s.markRuntimeCleanupDone(sess.ID, runtimeCleanupStampFor(sess, &turn))
				continue
			}
			s.historicalPending[sess.ID] = struct{}{}
		}
	}
	s.historicalMu.Unlock()
	// The caller's context ending is the service stopping too: `coop sessions connect` cancels it on
	// SIGTERM before it ever calls Stop. Derived plainly, that cancellation reached every turn as a
	// bare context.Canceled and was recorded as a person's cancel, so name the cause on that path as
	// well, and let nothing but this cancel end the service's context.
	ctx, cancelCause := context.WithCancelCause(context.WithoutCancel(parent))
	cancel := func() { cancelCause(errSessionServiceStopping) }
	context.AfterFunc(parent, cancel)
	s.mu.Lock()
	if s.started {
		s.starting = false
		s.mu.Unlock()
		cancel()
		return nil
	}
	s.started, s.starting, s.ctx, s.cancel = true, false, ctx, cancel
	s.wg.Add(1)
	go s.runSessionMaintenance(ctx)
	s.mu.Unlock()
	// Recover durable cancellation and create intents before re-leasing queued
	// turns. Otherwise a restart can run a turn whose cancellation was already
	// admitted before the crash.
	if err := s.reconcileInterruptedOperations(ctx, true); err != nil {
		_ = s.Stop()
		return fmt.Errorf("reconcile interrupted session operations: %w", err)
	}
	s.prunePublicationJournal(ctx)
	s.mu.Lock()
	for _, sess := range sessions {
		if sess.State == session.SessionDiscarded {
			continue // never runs again; resolving its job cost git calls per row, past the start window
		}
		if _, isQuarantined := quarantined[sess.ID]; isQuarantined {
			continue // no worker for a session whose workspace authority is unproven
		}
		if sess.QueuedTurnCount == 0 || requireSessionForkAuthority(sess) != nil {
			continue // nothing to run; resolving its job would only cost git calls under s.mu
		}
		if s.testStartupExecution != nil {
			s.testStartupExecution(sess.ID)
		}
		if _, err := s.sessionExecution(ctx, sess); err != nil {
			continue // Historical rows remain readable; only saved jobs may execute.
		}
		s.ensureWorkerLocked(sess.ID)
	}
	for _, worker := range s.workers {
		s.triggerWorker(worker)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.drainHistoricalRuntimes(ctx)
		if s.testAfterStartupDrain != nil {
			s.testAfterStartupDrain()
		}
	}()
	s.mu.Unlock()
	return nil
}

// drainHistoricalRuntimes proves a restart's backlog without waiting for the ticker. Every session
// that outlived the previous daemon starts unproven, and capacity stays at zero until the last one
// is proven, so two proofs a minute kept a worker with a few dozen parked sessions unplaceable for
// tens of minutes. Batches stay bounded; a pass that proves nothing ends the drain and leaves what
// failed to the ticker, still unproven.
func (s *Service) drainHistoricalRuntimes(ctx context.Context) {
	for ctx.Err() == nil && s.historicalRuntimePending() {
		if s.cleanupIdleSessionRuntimes(ctx) == 0 {
			return
		}
	}
}

func (s *Service) historicalRuntimePending() bool {
	s.historicalMu.Lock()
	defer s.historicalMu.Unlock()
	return len(s.historicalPending) != 0
}

func (s *Service) ensureSessionForkAuthority(ctx context.Context, bound session.Session) (session.Session, error) {
	// Store-level tests and databases created before remote workspaces existed can
	// contain deliberately unbound sessions. They have no fork to reserve; a
	// partially populated binding is still corruption and must fail closed.
	if bound.Repository == "" && bound.Workspace == "" && bound.ForkName == "" && bound.ForkGeneration == "" {
		return bound, nil
	}
	if !validSessionForkBinding(bound) {
		return session.Session{}, errors.New("session workspace binding is invalid")
	}
	if bound.ForkGeneration == "" {
		return session.Session{}, errLegacySessionForkUnproven
	}
	owned, err := s.store.OwnsSessionFork(ctx, bound.ID)
	if err != nil {
		return session.Session{}, err
	}
	if !owned {
		return session.Session{}, fmt.Errorf("%w: session has no owner-store binding", errSessionForkUnproven)
	}
	unlock, err := forkspace.LockStateContext(ctx, bound.Repository, bound.ForkName)
	if err != nil {
		return session.Session{}, err
	}
	defer unlock()
	identity, ok, err := forkspace.ReadGeneration(bound.Repository, bound.ForkName)
	if err != nil {
		return session.Session{}, err
	}
	// A missing record, a recreated fork, or a vanished workspace is state that is gone, not a
	// corrupt binding: quarantine this session (its live authority check keeps refusing every
	// operation) rather than refuse to start the daemon for every other session.
	if !ok {
		return session.Session{}, fmt.Errorf("%w: workspace generation record is missing", errSessionForkUnproven)
	}
	if forkspace.Generation(bound.ForkGeneration) != identity.Generation {
		return session.Session{}, fmt.Errorf("%w: workspace generation changed", errSessionForkUnproven)
	}
	if err := forkspace.ValidateGenerationWorkspace(bound.Repository, identity); err != nil {
		return session.Session{}, fmt.Errorf("%w: %v", errSessionForkUnproven, err)
	}
	// Generation anchors can survive a consistent volume copy while a shared
	// primary's inode receipt cannot. Quarantine that exact known condition;
	// do not renew its reservation or invent authority over the copied bytes.
	if err := validateSessionPrimaryDirectory(bound); err != nil {
		return session.Session{}, err
	}
	current, reserved, err := forkspace.ReadWorkspaceReservation(bound.Repository, identity)
	if err != nil {
		return session.Session{}, err
	}
	if reserved && !current.MatchesSessionOwner(s.store.ID(), bound.ID) {
		return session.Session{}, fmt.Errorf("%w: workspace reservation has another or unproven owner", errSessionForkUnproven)
	}
	if !reserved {
		if err := forkspace.RequireForkNameAvailable(bound.Repository, bound.ForkName); err != nil {
			return session.Session{}, fmt.Errorf("%w: %v", errSessionForkUnproven, err)
		}
		if forkspace.NeedsStop(bound.Repository, bound.ForkName) {
			return session.Session{}, fmt.Errorf("%w: workspace runtime still needs cleanup", errSessionForkUnproven)
		}
		if err := forkspace.RequireNoForkExecutionsLocked(bound.Repository, identity); err != nil {
			return session.Session{}, fmt.Errorf("%w: %v", errSessionForkUnproven, err)
		}
	}
	reservation := forkspace.WorkspaceReservation{
		Version: forkspace.WorkspaceReservationVersion, Fork: identity,
		Kind: forkspace.WorkspaceReservationRemoteSession, OwnerStoreID: s.store.ID(),
		OwnerID: bound.ID, CreatedAt: time.Now().UTC(),
	}
	if err := forkspace.ReserveWorkspaceLocked(bound.Repository, reservation); err != nil {
		return session.Session{}, err
	}
	return bound, nil
}

func (s *Service) sessionQuarantined(sessionID string) bool {
	s.quarantineMu.Lock()
	defer s.quarantineMu.Unlock()
	_, quarantined := s.quarantined[sessionID]
	return quarantined
}

func validSessionForkBinding(bound session.Session) bool {
	return bound.ID != "" && filepath.IsAbs(bound.Repository) && filepath.IsAbs(bound.Workspace) &&
		forkspace.ValidExistingName(bound.ForkName) &&
		bound.Workspace == forkspace.Workspace(bound.Repository, bound.ForkName)
}

// validateSessionForkAuthority is the operation-time half of startup recovery. It never creates
// or adopts authority: a caller about to read or mutate a workspace must prove that the DB binding,
// host anchored generation record, workspace path, and durable remote-session reservation agree.
func (s *Service) validateSessionForkAuthority(ctx context.Context, bound session.Session) error {
	return s.validateSessionForkAuthorityState(ctx, bound, false)
}

func (s *Service) validateSessionForkAuthorityForDiscardPlan(ctx context.Context, bound session.Session) error {
	return s.validateSessionForkAuthorityState(ctx, bound, true)
}

func (s *Service) validateSessionForkAuthorityState(ctx context.Context, bound session.Session, allowMissingWorkspace bool) error {
	if bound.Repository == "" && bound.Workspace == "" && bound.ForkName == "" && bound.ForkGeneration == "" {
		return nil
	}
	if err := requireSessionForkAuthority(bound); err != nil {
		return err
	}
	if s.sessionQuarantined(bound.ID) {
		return errors.New("session is quarantined; its retained workspace cannot be reused or discarded")
	}
	owned, err := s.store.OwnsSessionFork(ctx, bound.ID)
	if err != nil {
		return err
	}
	if !owned {
		return errors.New("session has no owner-store binding")
	}
	if !validSessionForkBinding(bound) {
		return errors.New("session workspace binding is invalid")
	}
	unlock, err := forkspace.LockStateContext(ctx, bound.Repository, bound.ForkName)
	if err != nil {
		return err
	}
	defer unlock()
	identity, ok, err := forkspace.ReadGeneration(bound.Repository, bound.ForkName)
	if err != nil {
		return err
	}
	if !ok || identity.Generation != forkspace.Generation(bound.ForkGeneration) {
		return errors.New("session workspace generation changed")
	}
	if err := forkspace.ValidateGenerationWorkspace(bound.Repository, identity); err != nil &&
		!(allowMissingWorkspace && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if err := validateSessionPrimaryDirectory(bound); err != nil {
		return err
	}
	reservation, reserved, err := forkspace.ReadWorkspaceReservation(bound.Repository, identity)
	if err != nil {
		return err
	}
	if !reserved || !reservation.MatchesSessionOwner(s.store.ID(), bound.ID) {
		return errors.New("session workspace reservation changed")
	}
	return nil
}

// Called under the fork lock before any reservation is renewed or used.
func validateSessionPrimaryDirectory(bound session.Session) error {
	if !bound.RepositoryReadOnly {
		return nil
	}
	_, _, err := forkspace.ReadImmutablePrimarySnapshot(bound.Workspace)
	if errors.Is(err, forkspace.ErrImmutablePrimaryDirectoryChanged) {
		return fmt.Errorf("%w: %v", errSessionForkUnproven, err)
	}
	return err
}

// requireSessionWorkspace refuses a repository-specific operation on a session that has no
// workspace: a store-only record nothing ever bound. One sentence, one code (a state conflict,
// not a malformed request), so the client learns what the session is rather than what its
// request lacked.
func requireSessionWorkspace(bound session.Session) error {
	if bound.Workspace != "" {
		return nil
	}
	return &session.Error{Code: session.CodeInvalidSessionState, Detail: "session has no workspace"}
}

// refuseDiscardedSessionChanges names the discard when a client reads a discarded session's
// changes. Its workspace and generation record are gone, so the authority check would refuse
// anyway, but with an internal reason ("generation changed") that hides what happened.
func refuseDiscardedSessionChanges(sess session.Session) error {
	if sess.State != session.SessionDiscarded {
		return nil
	}
	return &session.Error{
		Code: session.CodeInvalidSessionState, Detail: "session was discarded; its workspace and changes no longer exist",
	}
}

// requireSessionForkAuthority is the runtime/destructive-operation fence for a persisted session.
// Fully unbound store-only sessions remain supported, but a bound legacy session cannot touch a
// workspace until an exact host reservation proves which generation it owns.
func requireSessionForkAuthority(bound session.Session) error {
	if bound.Repository == "" && bound.Workspace == "" && bound.ForkName == "" && bound.ForkGeneration == "" {
		return nil
	}
	if bound.ForkGeneration == "" {
		return fmt.Errorf("%w; recreate the session after preserving its workspace", errLegacySessionForkUnproven)
	}
	return nil
}

func (s *Service) runSessionMaintenance(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.measureRuntimeMachine(ctx)
			s.cleanupIdleSessionRuntimes(ctx)
			if err := s.reconcileInterruptedOperations(ctx, false); err != nil && ctx.Err() == nil {
				s.log.Error("session operation reconciliation failed", "error", err)
			}
			s.reclaimStorageOnce(ctx)
		}
	}
}

// cleanupIdleSessionRuntimes proves at most runtimeCleanupBatchSize idle runtimes and reports how
// many it proved clean.
func (s *Service) cleanupIdleSessionRuntimes(ctx context.Context) (proven int) {
	s.runtimeCleanupMu.Lock()
	defer s.runtimeCleanupMu.Unlock()

	parkedCleaner, parkedOK := s.runner.(sessionRunnerParkedCleaner)
	cleaner, cleanupOK := s.runner.(sessionRunnerRuntimeCleaner)
	unprovenCleaner, unprovenOK := s.runner.(sessionRunnerUnprovenRuntimeCleaner)
	reaper, reapOK := s.runner.(sessionRunnerTurnReaper)
	warmInspector, canInspectWarm := s.runner.(sessionRunnerWarmInspector)
	if !parkedOK && !cleanupOK && !reapOK && !unprovenOK {
		return
	}
	// A discarded session is a candidate only while its historical cleanup is pending, so the
	// janitor skips the rest instead of decoding every session the worker ever discarded. One
	// marked pending after this read waits for the next pass.
	sessions, err := s.store.ListLiveSessionsForRecovery(ctx, s.historicalPendingIDs())
	if err != nil {
		if ctx.Err() == nil {
			s.host.warnf("could not list sessions for runtime cleanup: %v", err)
		}
		return
	}
	awaiting := make(map[string]session.Turn)
	if reapOK {
		turns, listErr := s.store.ListRuntimeCleanupTurns(ctx)
		if listErr != nil {
			if ctx.Err() == nil {
				s.host.warnf("could not list turns for runtime cleanup: %v", listErr)
			}
			return
		}
		for _, turn := range turns {
			if turn.State == session.TurnAwaitingValidation {
				awaiting[turn.SessionID] = turn
			}
		}
	}
	candidates := make([]runtimeCleanupCandidate, 0, len(sessions))
	eligible := make(map[string]struct{})
	for _, candidate := range sessions {
		if s.historicalRuntimeNeedsCleanup(candidate.ID) &&
			(candidate.State == session.SessionDiscarded || s.sessionQuarantined(candidate.ID)) {
			if unprovenOK {
				candidates = append(candidates, runtimeCleanupCandidate{session: candidate, unproven: true})
			}
			continue
		}
		if candidate.State == session.SessionDiscarded {
			continue
		}
		if err := s.validateSessionForkAuthority(ctx, candidate); err != nil {
			continue
		}
		var turn *session.Turn
		if awaitingTurn, ok := awaiting[candidate.ID]; ok &&
			candidate.Activity == session.ActivityRunning && candidate.ActiveTurnID == awaitingTurn.ID {
			copy := awaitingTurn
			turn = &copy
		} else if !parkedOK && !cleanupOK {
			continue
		} else if candidate.Activity != session.ActivityParked || candidate.ActiveTurnID != "" {
			continue
		}
		candidates = append(candidates, runtimeCleanupCandidate{session: candidate, turn: turn})
		eligible[candidate.ID] = struct{}{}
	}
	s.pruneRuntimeCleanupDone(eligible)
	if len(candidates) == 0 {
		s.runtimeCleanupCursor = 0
		return
	}
	start := s.runtimeCleanupCursor % len(candidates)
	scanned, attempts := 0, 0
	for scanned < len(candidates) && attempts < runtimeCleanupBatchSize {
		candidate := candidates[(start+scanned)%len(candidates)]
		scanned++
		stamp := runtimeCleanupStampFor(candidate.session, candidate.turn)
		if !candidate.unproven && s.runtimeCleanupMatches(candidate.session.ID, stamp) {
			continue
		}
		// A held runtime is not idle: a review gate or a turn may own it for many minutes, and this
		// is the one maintenance goroutine. A historical candidate stays pending for the next pass.
		unlock, ok := s.tryLockSessionRuntime(candidate.session.ID)
		if !ok {
			continue
		}
		attempts++
		current, getErr := s.store.GetSession(ctx, candidate.session.ID)
		currentTurn := session.Turn{}
		cleaned, warmReady := false, false
		if getErr == nil && candidate.unproven {
			if s.historicalRuntimeNeedsCleanup(current.ID) &&
				(current.State == session.SessionDiscarded || s.sessionQuarantined(current.ID)) {
				getErr = unprovenCleaner.CleanupUnprovenSessionRuntime(ctx, current)
				cleaned = getErr == nil
			}
		} else if getErr == nil && candidate.turn != nil {
			currentTurn, getErr = s.store.GetTurn(ctx, current.ID, candidate.turn.ID)
			if getErr == nil && current.Activity == session.ActivityRunning &&
				current.ActiveTurnID == currentTurn.ID && currentTurn.State == session.TurnAwaitingValidation &&
				currentTurn.Candidate != nil && currentTurn.CandidateSHA256 == candidate.turn.CandidateSHA256 {
				getErr = reaper.ReapInterruptedTurn(ctx, current, currentTurn)
				cleaned = getErr == nil
			}
		} else if getErr == nil && current.Activity == session.ActivityParked && current.ActiveTurnID == "" {
			warmReady = canInspectWarm && warmInspector.WarmSessionReady(current)
			ranCleanup := false
			if parkedOK {
				ranCleanup = true
				getErr = parkedCleaner.CleanupParkedSession(ctx, current)
			} else if cleanupOK {
				ranCleanup = true
				getErr = cleaner.CleanupSession(ctx, current)
			}
			cleaned = ranCleanup && getErr == nil && !warmReady
		}
		if getErr != nil && unprovenOK && s.quarantineUnusedWarmRuntime(ctx, current) {
			getErr = unprovenCleaner.CleanupUnprovenSessionRuntime(ctx, current)
			cleaned = getErr == nil
			candidate.unproven = true
		}
		if cleaned {
			if s.testBeforeCleanupStamp != nil {
				s.testBeforeCleanupStamp()
			}
			if !candidate.unproven {
				var turn *session.Turn
				if currentTurn.ID != "" {
					turn = &currentTurn
				}
				s.markRuntimeCleanupDone(current.ID, runtimeCleanupStampFor(current, turn))
			}
			s.markHistoricalRuntimeClean(current.ID)
			proven++
		}
		unlock()
		if getErr != nil && ctx.Err() == nil {
			s.host.warnf("could not clean session runtime state %s: %v", candidate.session.ID, getErr)
		}
	}
	s.runtimeCleanupCursor = (start + scanned) % len(candidates)
	return proven
}

// An unused read-only warm box may outlive its worker's PID namespace. Its
// foreign supervisor cannot be proved dead here. Preserve that evidence and
// fence the session, rather than letting it hold every unrelated runtime slot.
// runtimeMu makes the zero-turn decision atomic with final turn admission.
func (s *Service) quarantineUnusedWarmRuntime(ctx context.Context, bound session.Session) bool {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	current, err := s.store.GetSession(ctx, bound.ID)
	if err != nil || current.Revision != bound.Revision || !current.RepositoryReadOnly ||
		(current.State != session.SessionOpen && current.State != session.SessionClosed) ||
		current.Activity != session.ActivityParked || current.ActiveTurnID != "" ||
		current.QueuedTurnCount != 0 || current.TurnsUsed != 0 || s.restoring[current.ID] {
		return false
	}
	turns, err := s.store.ListTurns(ctx, current.ID, 0, 1)
	if err != nil || len(turns) != 0 || s.validateSessionForkAuthority(ctx, current) != nil {
		return false
	}
	identity := forkspace.Identity{Name: current.ForkName, Generation: forkspace.Generation(current.ForkGeneration)}
	observations, problems := forkspace.Executions(current.Repository)
	if len(problems) != 0 {
		return false
	}
	found := false
	source := sessionWarmRunID(current.ID)
	for _, observation := range observations {
		record := observation.Record
		sameFork := record.Fork != nil && *record.Fork == identity
		if !sameFork && record.SourceID != source && record.Workspace != current.Workspace {
			continue
		}
		if found || !sameFork || !observation.Foreign || record.Kind != forkspace.ExecutionRemoteSession ||
			record.Role != forkspace.ExecutionRoleWarm || record.Workspace != current.Workspace ||
			record.SourceID != source {
			return false
		}
		found = true
	}
	if !found {
		return false
	}
	s.quarantineMu.Lock()
	s.quarantined[current.ID] = struct{}{}
	s.quarantineMu.Unlock()
	// A quarantine discovered after startup needs the same retry custody as
	// the historical backlog, including when its first runtime proof fails.
	s.historicalMu.Lock()
	s.historicalPending[current.ID] = struct{}{}
	s.historicalMu.Unlock()
	return true
}

func runtimeCleanupStampFor(sess session.Session, turn *session.Turn) runtimeCleanupStamp {
	stamp := runtimeCleanupStamp{revision: sess.Revision, updatedAt: sess.UpdatedAt}
	if turn != nil {
		stamp.turnID = turn.ID
		stamp.candidateSHA256 = turn.CandidateSHA256
	}
	return stamp
}

func (s *Service) runtimeCleanupMatches(sessionID string, stamp runtimeCleanupStamp) bool {
	s.runtimeCleanupStampMu.Lock()
	defer s.runtimeCleanupStampMu.Unlock()
	cleaned, ok := s.runtimeCleanupDone[sessionID]
	return ok && cleaned == stamp
}

func (s *Service) markRuntimeCleanupDone(sessionID string, stamp runtimeCleanupStamp) {
	s.runtimeCleanupStampMu.Lock()
	s.runtimeCleanupDone[sessionID] = stamp
	s.runtimeCleanupStampMu.Unlock()
}

func (s *Service) invalidateRuntimeCleanup(sessionID string) {
	s.runtimeCleanupStampMu.Lock()
	delete(s.runtimeCleanupDone, sessionID)
	s.runtimeCleanupStampMu.Unlock()
}

func (s *Service) pruneRuntimeCleanupDone(eligible map[string]struct{}) {
	s.runtimeCleanupStampMu.Lock()
	defer s.runtimeCleanupStampMu.Unlock()
	for sessionID := range s.runtimeCleanupDone {
		if _, ok := eligible[sessionID]; !ok {
			delete(s.runtimeCleanupDone, sessionID)
		}
	}
}

func (s *Service) runBoundSessionTurn(ctx context.Context, bound session.Session, leased session.Turn) (session.Turn, error) {
	if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
		return leased, err
	}
	turnCtx, err := s.sessionTurnContext(ctx, bound)
	if err != nil {
		return leased, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	return s.runner.Run(turnCtx, bound, leased)
}

// historicalPendingIDs are the sessions whose historical runtime cleanup is still pending.
func (s *Service) historicalPendingIDs() []string {
	s.historicalMu.Lock()
	defer s.historicalMu.Unlock()
	ids := make([]string, 0, len(s.historicalPending))
	for id := range s.historicalPending {
		ids = append(ids, id)
	}
	return ids
}

func (s *Service) historicalRuntimeNeedsCleanup(sessionID string) bool {
	s.historicalMu.Lock()
	defer s.historicalMu.Unlock()
	_, pending := s.historicalPending[sessionID]
	return pending
}

func (s *Service) markHistoricalRuntimeClean(sessionID string) {
	s.historicalMu.Lock()
	delete(s.historicalPending, sessionID)
	s.historicalMu.Unlock()
	s.runtimeCleaned(sessionID)
}

// sessionTurnContext derives warm lifetime and target rotation from the saved job.
func (s *Service) sessionTurnContext(ctx context.Context, bound session.Session) (context.Context, error) {
	policy, err := s.sessionExecution(ctx, bound)
	if err != nil {
		return nil, err
	}
	if policy.WarmIdleTimeout > 0 {
		ctx = context.WithValue(ctx, sessionWarmIdleTimeoutContextKey{}, policy.WarmIdleTimeout)
	}
	if len(policy.Targets) > 1 {
		for _, rung := range policy.Targets {
			if rung.String() == bound.Target {
				return context.WithValue(ctx, sessionTargetLadderContextKey{}, policy.Targets), nil
			}
		}
	}
	return ctx, nil
}

// ensureRunner keeps host-local construction (and runtime detection) out of service creation.
// Opening the service first lets callers acquire the durable state-root lock before doing any
// runner-specific startup work, and lets pure local commands remain usable without a runtime.
func (s *Service) ensureRunner() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runner != nil {
		s.defaultReviewGateLocked()
		return nil
	}
	if s.rt.Name == "" {
		rt, err := runtime.Detect(s.sourceCfg.RuntimeName)
		if err != nil {
			return err
		}
		s.rt = rt
	}
	runner := newSessionTurnRunner(s.sourceCfg, s.store.Root(), s.store, s.rt, s.executable)
	runner.host = s.host
	runner.service = s
	s.runner = runner
	s.defaultReviewGateLocked()
	return nil
}

// defaultReviewGateLocked fills in the host's gate for a caller that injected none, and only then
// — the detected runtime is an input, so the gate cannot be built before this point.
func (s *Service) defaultReviewGateLocked() {
	if s.reviewGate == nil && s.host.ReviewGateFactory != nil {
		s.reviewGate = s.host.ReviewGateFactory(s.sourceCfg, s.rt)
	}
}

func (s *Service) Stop() error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		if closer, ok := s.runner.(sessionRunnerCloser); ok {
			if err := closer.CloseWarmSessions(); err != nil {
				return err
			}
		}
		return s.store.Close()
	}
	cancel := s.cancel
	s.started = false
	workers := make([]*sessionWorker, 0, len(s.workers))
	for _, worker := range s.workers {
		workers = append(workers, worker)
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, worker := range workers {
		worker.cancel()
	}
	// Every session-create lock and Git subprocess is context-aware. Waiting
	// here is therefore the proof that no old worker can mutate after the store
	// closes or a replacement service starts.
	s.wg.Wait()
	s.mu.Lock()
	s.workers = make(map[string]*sessionWorker)
	s.active = make(map[string]*activeSessionTurn)
	s.pendingCancels = make(map[string]*pendingSessionCancel)
	s.mu.Unlock()
	if closer, ok := s.runner.(sessionRunnerCloser); ok {
		if err := closer.CloseWarmSessions(); err != nil {
			return err
		}
	}
	if err := s.store.Close(); err != nil {
		return err
	}
	return nil
}

func (s *Service) ensureWorkerLocked(sessionID string) *sessionWorker {
	if worker := s.workers[sessionID]; worker != nil {
		return worker
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	workerCtx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(errSessionServiceStopping) } // only Stop cancels a worker
	worker := &sessionWorker{sessionID: sessionID, trigger: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	s.workers[sessionID] = worker
	s.wg.Add(1)
	go s.runSessionWorker(workerCtx, worker)
	return worker
}

func (s *Service) triggerWorker(worker *sessionWorker) {
	if worker == nil {
		return
	}
	select {
	case worker.trigger <- struct{}{}:
	default:
	}
}

func (s *Service) schedule(sessionID string) {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	worker := s.ensureWorkerLocked(sessionID)
	s.triggerWorker(worker)
	s.mu.Unlock()
}

func (s *Service) runSessionWorker(ctx context.Context, worker *sessionWorker) {
	defer s.wg.Done()
	defer s.removeWorker(worker)
	defer close(worker.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-worker.trigger:
			for {
				s.drainSession(ctx, worker.sessionID)
				s.mu.Lock()
				if s.workers[worker.sessionID] != worker {
					s.mu.Unlock()
					return
				}
				select {
				case <-worker.trigger:
					s.mu.Unlock()
					continue
				default:
					delete(s.workers, worker.sessionID)
					s.mu.Unlock()
					return
				}
			}
		}
	}
}

func (s *Service) removeWorker(worker *sessionWorker) {
	if worker == nil {
		return
	}
	s.mu.Lock()
	if s.workers[worker.sessionID] == worker {
		delete(s.workers, worker.sessionID)
	}
	s.mu.Unlock()
}

func (s *Service) drainSession(ctx context.Context, sessionID string) {
	for ctx.Err() == nil {
		unlock, err := s.lockRuntimeCapacity(ctx, sessionID, true, func(bound session.Session) error {
			if bound.State == session.SessionClosed || bound.State == session.SessionDiscarded ||
				bound.Activity != session.ActivityParked || bound.ActiveTurnID != "" || bound.QueuedTurnCount == 0 {
				return &session.Error{Code: session.CodeTurnNotRunnable, Detail: "session has no runnable queued turn"}
			}
			return s.validateSessionForkAuthority(ctx, bound)
		})
		if err != nil {
			return
		}
		bound, err := s.store.GetSession(ctx, sessionID)
		if err != nil {
			s.finishRuntimeSlot(session.Session{ID: sessionID}, nil)
			unlock()
			return
		}
		if bound.State == session.SessionClosed || bound.State == session.SessionDiscarded {
			s.finishRuntimeSlot(bound, nil)
			unlock()
			return
		}
		if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
			s.finishRuntimeSlot(bound, nil)
			unlock()
			return
		}
		leased, ok, err := s.store.LeaseNextTurn(ctx, sessionID)
		if err != nil || !ok {
			s.finishRuntimeSlot(bound, nil)
			unlock()
			return
		}
		if s.testAfterTurnLease != nil {
			s.testAfterTurnLease(leased)
		}
		turnCtx, turnCancel := context.WithTimeout(ctx, bound.TurnTimeout)
		active := &activeSessionTurn{cancel: turnCancel, done: make(chan struct{})}
		s.mu.Lock()
		pending := s.pendingCancels[leased.ID]
		if pending != nil {
			active.key, active.request, active.requested = pending.key, pending.request, true
			delete(s.pendingCancels, leased.ID)
		}
		s.active[leased.ID] = active
		s.mu.Unlock()
		if pending != nil {
			close(pending.ready)
			turnCancel()
		}
		runCtx := context.WithValue(turnCtx, sessionCancelRequestContextKey{}, func() (string, session.CancelTurnRequest, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !active.requested {
				return "", session.CancelTurnRequest{}, false
			}
			return active.key, active.request, true
		})
		_, runErr := s.runBoundSessionTurn(runCtx, bound, leased)
		turnCancel()
		s.finishRuntimeSlot(bound, runErr)
		cleanupPending := s.runtimeCleanupPending(bound.ID)
		unlock()
		s.mu.Lock()
		requested, cancelKey, cancelReq := active.requested, active.key, active.request
		delete(s.active, leased.ID)
		s.mu.Unlock()
		if requested && !cleanupPending && !errors.Is(runErr, errTurnUsageUnsettled) {
			// The real ACP runner performs this after child cleanup. This fallback makes injected
			// runners obey the same durable rule without making tests depend on ACP internals.
			_, cancelErr := s.store.CompleteTurnCancellation(context.Background(), cancelKey, cancelReq)
			if cancelErr != nil && session.CodeOf(cancelErr) != session.CodeTurnNotRunnable {
				runErr = errors.Join(runErr, cancelErr)
			}
		}
		close(active.done)
		if runErr != nil && !requested && sessionServiceStopping(ctx) {
			s.log.Info("session turn interrupted by the service stopping; the next start settles it",
				"session_id", sessionID, "turn_id", leased.ID)
		} else if runErr != nil {
			// A test runner may return an error without terminalizing its lease. Do not leave a
			// durable starting turn wedged; the production runner already records its own detail.
			current, getErr := s.store.GetTurn(context.Background(), sessionID, leased.ID)
			if getErr == nil && (current.State == session.TurnStarting || current.State == session.TurnRunning) && !requested && !errors.Is(runErr, errTurnUsageUnsettled) {
				_, _ = s.store.FailTurn(context.Background(), session.FailTurnRequest{SessionID: sessionID, TurnID: leased.ID, ErrorCode: session.CodeInternal, ErrorDetail: boundedSessionServiceError(runErr)})
			}
			code := session.CodeOf(runErr)
			if code == "" {
				code = session.CodeInternal
			}
			s.log.Error("session turn failed",
				"session_id", sessionID, "turn_id", leased.ID,
				"error_code", code, "error_detail", s.operationalErrorDetail(runErr),
			)
		}
	}
}

func sessionRunnerCleanupFailed(err error) bool {
	if failure, ok := err.(*sessionACPFailure); ok && failure.code == sessionACPCleanupError {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range wrapped.Unwrap() {
			if sessionRunnerCleanupFailed(cause) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return sessionRunnerCleanupFailed(wrapped.Unwrap())
	}
	return false
}

func boundedSessionServiceError(err error) string {
	if err == nil {
		return "session turn failed"
	}
	return truncateErrorDetail(strings.ToValidUTF8(err.Error(), "�"))
}

// truncateErrorDetail cuts a valid UTF-8 detail to the store's bound on a rune boundary: the store
// refuses invalid UTF-8, so a cut through a rune would lose the whole receipt.
func truncateErrorDetail(detail string) string {
	if len(detail) > session.MaxErrorDetailBytes {
		detail = detail[:session.MaxErrorDetailBytes]
		for !utf8.ValidString(detail) {
			detail = detail[:len(detail)-1]
		}
	}
	return detail
}

func (s *Service) CreateRemoteSession(ctx context.Context, key string, req CreateRemoteSessionRequest) (session.Session, error) {
	op, err := s.beginCreateOperation(ctx, key, req)
	if err != nil {
		return session.Session{}, err
	}
	if s.serviceRunning() {
		if op.State == session.OperationRunning {
			s.scheduleBackgroundOperation(op.ID)
		}
		return s.waitForCreateOperation(ctx, op)
	}
	return s.replayCreateOperation(ctx, op)
}

func (s *Service) serviceRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started && s.ctx != nil
}

func (s *Service) waitForCreateOperation(
	ctx context.Context,
	op session.Operation,
) (session.Session, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for op.State == session.OperationReserved || op.State == session.OperationRunning {
		select {
		case <-ctx.Done():
			return session.Session{}, wrapServiceOperationError(op.ID, ctx.Err())
		case <-ticker.C:
		}
		// A failed read returns an empty operation, so keep the id from the last good one.
		latest, err := s.store.GetOperationByID(ctx, op.ID)
		if err != nil {
			return session.Session{}, wrapServiceOperationError(op.ID, err)
		}
		op = latest
	}
	return s.replayCreateOperation(ctx, op)
}

// CreateRemoteSessionAsync durably admits a create before returning. Slow Git
// resolution and workspace materialization run under the service lifetime,
// independent of the HTTP request that admitted them.
func (s *Service) CreateRemoteSessionAsync(
	ctx context.Context,
	key string,
	req CreateRemoteSessionRequest,
) (session.Operation, error) {
	op, err := s.beginCreateOperation(ctx, key, req)
	if err != nil {
		return session.Operation{}, err
	}
	if op.State == session.OperationRunning {
		s.scheduleBackgroundOperation(op.ID)
	}
	return op, nil
}

func (s *Service) beginCreateOperation(
	ctx context.Context,
	key string,
	req CreateRemoteSessionRequest,
) (session.Operation, error) {
	if req.Task == "" || len(req.Task) > session.MaxExternalRefBytes || !utf8SessionText(req.Task) {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: "bounded task is required"}
	}
	job, err := canonicalCreateJob(&req)
	if err != nil {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: err.Error()}
	}
	if job.ModelCredentials == "controller" && !s.supportsControllerModels() {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: "controller model access requires a configured Linux worker with local Docker"}
	}
	if _, err := jobEgressRules(job); err != nil {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: err.Error()}
	}
	if err := refuseJobProviderRules(job); err != nil {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: err.Error()}
	}
	if _, err := jobTargets(job); err != nil {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: err.Error()}
	}
	digest, err := job.Digest()
	if err != nil || digest != req.ExpectedJobDigest {
		return session.Operation{}, &session.Error{Code: session.CodeInvalidRequest, Detail: "job digest does not match the controller document"}
	}
	if err := session.ValidateControllerTools(req.ControllerTools); err != nil {
		return session.Operation{}, err
	}
	op, replay, err := s.store.ReserveOperation(ctx, "CreateRemoteSession", key, req)
	if err != nil {
		return session.Operation{}, err
	}
	if replay {
		if op.State != session.OperationReserved {
			return op, nil
		}
	}
	intent, err := s.captureCreateIntent(ctx, op, req)
	if err != nil {
		return session.Operation{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if job, err := workerproto.DecodeJobSpec(intent.JobDocument); err == nil {
		if err := writeSessionSecrets(s.stateRoot, intent.SessionID, intent.JobDigest, job, intent.Secrets); err != nil {
			return session.Operation{}, s.failServiceOperation(ctx, op.ID, err)
		}
	}
	clear(intent.Secrets)
	data, err := json.Marshal(intent)
	if err != nil {
		return session.Operation{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if err := s.store.MarkOperationRunning(ctx, op.ID, data); err != nil {
		if replay {
			latest, getErr := s.store.GetOperationByID(ctx, op.ID)
			if getErr == nil && latest.State != session.OperationReserved {
				return latest, nil
			}
		}
		return session.Operation{}, err
	}
	return s.store.GetOperationByID(ctx, op.ID)
}

func (s *Service) replayCreateOperation(ctx context.Context, op session.Operation) (session.Session, error) {
	switch op.State {
	case session.OperationSucceeded:
		sess, err := session.DecodeSessionOperationResult(op.Result)
		if err != nil {
			return session.Session{}, wrapServiceOperationError(op.ID,
				fmt.Errorf("decode create operation result: %w", err))
		}
		return sess, nil
	case session.OperationFailed:
		return session.Session{}, &serviceOperationError{
			operationID: op.ID,
			err:         &session.Error{Code: op.ErrorCode, Detail: op.ErrorDetail},
		}
	case session.OperationRunning:
		var intent sessionCreateIntent
		decoder := json.NewDecoder(bytes.NewReader(op.Result))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&intent); err != nil {
			return s.rejectCreateIntent(ctx, op.ID, "create operation intent is unreadable")
		}
		if decoder.Decode(&struct{}{}) != io.EOF {
			return s.rejectCreateIntent(ctx, op.ID, "create operation intent has trailing data")
		}
		return s.executeCreateIntent(ctx, op, intent)
	default:
		return session.Session{}, &serviceOperationError{
			operationID: op.ID,
			err:         session.ErrOperationUncertain,
		}
	}
}

type sessionCreateIntent struct {
	OperationID     string                   `json:"operation_id"`
	OwnerStoreID    string                   `json:"owner_store_id"`
	JobDocument     json.RawMessage          `json:"job_document"`
	JobDigest       string                   `json:"job_digest"`
	Task            string                   `json:"task"`
	SessionID       string                   `json:"session_id"`
	ForkName        string                   `json:"fork_name"`
	ControllerTools *session.ControllerTools `json:"controller_tools,omitempty"`
	// Secrets lives only in memory while the create writes the session's secrets file; the stored
	// intent keeps SecretsDigest.
	Secrets       map[string]string `json:"-"`
	SecretsDigest string            `json:"secrets_digest,omitempty"`
}

func (s *Service) captureCreateIntent(ctx context.Context, op session.Operation, req CreateRemoteSessionRequest) (sessionCreateIntent, error) {
	job, err := workerproto.DecodeJobSpec(req.Job)
	if err != nil {
		return sessionCreateIntent{}, err
	}
	execution, err := s.resolveJobExecution(ctx, job)
	if err != nil {
		return sessionCreateIntent{}, err
	}
	if req.ControllerTools != nil && execution.Egress.Mode == egress.None {
		return sessionCreateIntent{}, &session.Error{Code: session.CodeInvalidRequest, Detail: controllerToolsNeedsNetwork}
	}
	if err := checkJobSecrets(job, req.Secrets); err != nil {
		return sessionCreateIntent{}, &session.Error{Code: session.CodeInvalidRequest, Detail: err.Error()}
	}
	return sessionCreateIntent{
		OperationID: op.ID, OwnerStoreID: s.store.ID(), Task: req.Task,
		JobDocument: append(json.RawMessage(nil), req.Job...), JobDigest: req.ExpectedJobDigest,
		SessionID: deterministicSessionID(op.ID), ForkName: deterministicForkName(op.ID),
		ControllerTools: cloneControllerTools(req.ControllerTools), Secrets: maps.Clone(req.Secrets), SecretsDigest: secretsDigest(req.Secrets),
	}, nil
}

func (s *Service) runCreateOperation(ctx context.Context, operationID string) error {
	op, err := s.store.GetOperationByID(ctx, operationID)
	if err != nil || op.State != session.OperationRunning || op.Method != "CreateRemoteSession" {
		return err
	}
	unlock := s.lockOperation(op.IdempotencyKey)
	defer unlock()
	op, err = s.store.GetOperationByID(ctx, operationID)
	if err != nil || op.State != session.OperationRunning {
		return err
	}
	_, err = s.replayCreateOperation(ctx, op)
	return err
}

func deterministicSessionID(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return "remote_" + hex.EncodeToString(sum[:16])
}

func deterministicForkName(operationID string) string {
	sum := sha256.Sum256([]byte("fork\x00" + operationID))
	return "remote-" + hex.EncodeToString(sum[:12])
}

func (s *Service) executeCreateIntent(ctx context.Context, op session.Operation, intent sessionCreateIntent) (session.Session, error) {
	if intent.OwnerStoreID != s.store.ID() {
		return session.Session{}, s.makeOperationUncertain(ctx, op, "create operation store owner is unproven")
	}
	if intent.OperationID != op.ID || intent.SessionID != deterministicSessionID(op.ID) ||
		intent.ForkName != deterministicForkName(op.ID) {
		return s.rejectCreateIntent(ctx, op.ID, "create operation intent is invalid")
	}
	job, err := workerproto.DecodeJobSpec(intent.JobDocument)
	if err != nil {
		return s.rejectCreateIntent(ctx, op.ID, "create operation has no valid controller job authority; request a new session")
	}
	digest, err := job.Digest()
	if err != nil || digest != intent.JobDigest {
		return s.rejectCreateIntent(ctx, op.ID, "create operation job digest or reference is invalid")
	}
	execution, err := s.resolveJobExecution(ctx, job)
	if err != nil {
		return s.rejectCreateIntent(ctx, op.ID, "create operation job authority is unproven")
	}
	expectedIntent := op.Result
	createReq := session.CreateSessionRequest{
		ID: intent.SessionID, ExternalRef: intent.Task, Target: execution.Targets[0].String(),
		JobDocument: append(json.RawMessage(nil), intent.JobDocument...), JobDigest: intent.JobDigest,
		Mode: job.Mode, OmitEnv: execution.OmitEnv, OmitMCP: execution.OmitMCP,
		ControllerTools: cloneControllerTools(intent.ControllerTools), RepositoryReadOnly: execution.RepositoryReadOnly,
		MaxTurns: execution.MaxTurns, MaxQueuedTurns: execution.MaxQueuedTurns, MaxQueuedBytes: execution.MaxQueuedBytes,
		TurnTimeout: execution.TurnTimeout, MaxPatchBytes: execution.MaxPatchBytes,
	}
	var workspace sessionWorkspace
	var companions []session.CompanionRepository
	failCreate := func(cause error) (session.Session, error) {
		if ctx.Err() != nil && errors.Is(cause, ctx.Err()) {
			return session.Session{}, cause
		}
		if workspace.Path != "" {
			if cleanupErr := rollbackSessionCreate(workspace, companions); cleanupErr != nil {
				cause = errors.Join(cause, fmt.Errorf("rollback partial session creation: %w", cleanupErr))
			}
		}
		if len(job.Secrets) != 0 {
			if err := removeSessionSecrets(s.stateRoot, intent.SessionID); err != nil {
				cause = errors.Join(cause, fmt.Errorf("remove the session's secrets: %w", err))
			}
		}
		return session.Session{}, s.failServiceOperation(ctx, op.ID, cause)
	}
	if s.testBeforeCreatePin != nil {
		if err := s.testBeforeCreatePin(); err != nil {
			return failCreate(err)
		}
	}
	selected, base := emptyJobCommit, emptyJobCommit
	if job.Source != nil {
		selected, base = job.Source.Binding.SelectedCommit, job.Source.Binding.BaseCommit
		createReq.Source = session.CloneSourceBinding(&job.Source.Binding)
	}
	s.reclaimBeforeAllocation(ctx)
	started := time.Now()
	var primary *primarySnapshotSource
	if execution.RepositoryReadOnly && job.Source != nil {
		primary = &primarySnapshotSource{stateRoot: s.stateRoot, source: *job.Source}
	}
	workspace, err = ensureSessionWorkspaceForJobContext(ctx, s, execution.Repository, intent.ForkName, selected, intent.OwnerStoreID, intent.SessionID, primary, job.Source != nil && !execution.RepositoryReadOnly)
	if err != nil {
		if errors.Is(err, errSessionWorkspacePublicationPending) {
			// The generation or reservation may already be visible. Keep the
			// intent runnable to repeat the exact owner's durability barrier.
			return session.Session{}, wrapServiceOperationError(op.ID, err)
		}
		return failCreate(fmt.Errorf("ensure session workspace: %w", err))
	}
	workspaceDone := time.Now()
	bindings := make([]session.CompanionRepository, 0, len(execution.Companions))
	for index, companion := range execution.Companions {
		path, err := sessionCompanionWorkspace(s.store.Root(), intent.SessionID, companion.Name)
		if err != nil {
			return failCreate(err)
		}
		bindings = append(bindings, session.CompanionRepository{
			Name: companion.Name, Repository: companion.Repository, Workspace: path,
			BaseCommit: job.Companions[index].Source.Binding.SelectedCommit,
		})
	}
	companions, err = ensureSessionCompanionsContext(ctx, s.store.Root(), intent.SessionID, bindings)
	if err != nil {
		return failCreate(err)
	}
	// Where a creation's time went, without names or paths: the controller
	// only sees the operation running until it is done.
	s.log.Info("session workspaces prepared", "operation_id", op.ID,
		"workspace_ms", workspaceDone.Sub(started).Milliseconds(),
		"companions", len(companions), "companions_ms", time.Since(workspaceDone).Milliseconds())
	network, err := s.admitControllerJobNetwork(intent.JobDigest, intent.SessionID, execution, workspace.Path, intent.ForkName, companions)
	if err != nil {
		return failCreate(&session.Error{Code: session.CodeNetworkUnavailable, Detail: err.Error()})
	}
	createReq.Repository, createReq.Workspace, createReq.ForkName = execution.Repository, workspace.Path, intent.ForkName
	createReq.ForkGeneration = string(workspace.Fork.Generation)
	createReq.BaseCommit, createReq.Companions = base, companions
	createReq.RepositoryFreshness = jobRepositoryFreshness(job, op.CreatedAt)
	createReq.NetworkMode, createReq.NetworkFingerprint = string(network.Mode), network.Fingerprint
	createReq.NetworkQualification = network.Qualification
	latest, err := s.store.GetOperationByID(ctx, op.ID)
	if err != nil {
		return session.Session{}, err
	}
	if latest.State != session.OperationRunning {
		return s.replayCreateOperation(ctx, latest)
	}
	if latest.Method != "CreateRemoteSession" || !bytes.Equal(latest.Result, expectedIntent) {
		return session.Session{}, session.ErrOperationIntentConflict
	}
	if err := verifySessionSecrets(s.stateRoot, intent.SessionID, job, intent.SecretsDigest); err != nil {
		return failCreate(err)
	}
	sess, err := s.store.CompleteCreateSessionOperation(ctx, latest, createReq)
	if err != nil {
		receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		current, readErr := s.store.GetOperationByID(receiptCtx, op.ID)
		if readErr == nil && current.State == session.OperationSucceeded {
			return s.replayCreateOperation(receiptCtx, current)
		}
		if readErr != nil || current.State != session.OperationRunning ||
			current.Method != "CreateRemoteSession" || !bytes.Equal(current.Result, expectedIntent) {
			return session.Session{}, errors.Join(err, readErr)
		}
		return failCreate(err)
	}
	return sess, nil
}

func (s *Service) rejectCreateIntent(
	ctx context.Context,
	operationID string,
	detail string,
) (session.Session, error) {
	op, _ := s.store.GetOperationByID(context.WithoutCancel(ctx), operationID)
	if op.ID == "" {
		op.ID = operationID
	}
	_ = removeSessionSecrets(s.stateRoot, deterministicSessionID(operationID)) // no session will use them
	return session.Session{}, s.makeOperationUncertain(ctx, op, detail)
}

func (s *Service) makeOperationUncertain(
	ctx context.Context,
	op session.Operation,
	detail string,
) error {
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := s.store.MarkOperationUncertain(receiptCtx, op.ID); err != nil {
		return &serviceOperationError{
			operationID: op.ID,
			err:         fmt.Errorf("mark operation uncertain: %w", err),
		}
	}
	detail = s.operationalErrorDetail(errors.New(detail))
	s.log.Warn("session operation outcome is uncertain",
		"operation_id", op.ID, "method", op.Method,
		"resource_type", op.ResourceType, "resource_id", op.ResourceID,
		"error_code", session.CodeOperationUncertain, "error_detail", detail,
	)
	return &serviceOperationError{
		operationID: op.ID,
		err: &session.Error{
			Code: session.CodeOperationUncertain, Detail: detail,
		},
	}
}

func rollbackSessionCreate(
	workspace sessionWorkspace,
	companions []session.CompanionRepository,
) error {
	var cleanupErrors []error
	for index := len(companions) - 1; index >= 0; index-- {
		companion := companions[index]
		plan, err := planSessionCompanionDiscard(companion)
		if err == nil {
			err = discardSessionCompanion(plan)
		}
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf(
				"companion %q: %w", companion.Name, err,
			))
		}
	}
	plan, err := planSessionWorkspaceDiscardAtParent(
		workspace.Repo, workspace.Path, workspace.BaseCommit, false, false,
	)
	if err == nil {
		err = discardSessionWorkspace(plan)
	}
	if err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf(
			"primary workspace: %w", err,
		))
	}
	return errors.Join(cleanupErrors...)
}

func (s *Service) failServiceOperation(ctx context.Context, id string, err error) error {
	// The request's own cancellation is the client leaving, not the operation failing. Leave the
	// row unsettled so a same-key retry reruns it; the stale reconciler settles it otherwise.
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return &serviceOperationError{operationID: id, err: err}
	}
	code := session.CodeOf(err)
	if code == "" {
		code = session.CodeInternal
	}
	detail := s.operationalErrorDetail(err)
	// A replay answers the saved detail, so save what the first answer said: the typed error's own
	// detail, without the code or the wrapping context in front of it. The log keeps the whole chain.
	storedDetail := detail
	var typed *session.Error
	if errors.As(err, &typed) && typed.Detail != "" {
		storedDetail = s.operationalErrorDetail(errors.New(typed.Detail))
	}
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	op, _ := s.store.GetOperationByID(receiptCtx, id)
	failErr := s.store.FailOperation(receiptCtx, id, code, storedDetail)
	attributes := []any{
		"operation_id", id, "method", op.Method,
		"resource_type", op.ResourceType, "resource_id", op.ResourceID,
		"error_code", code, "error_detail", detail,
	}
	if failErr != nil {
		attributes = append(attributes, "receipt_error", s.operationalErrorDetail(failErr))
	}
	s.log.Error("session operation failed", attributes...)
	return &serviceOperationError{operationID: id, err: err}
}

// correlateOperationError handles mutations whose store transaction owns the
// operation reservation and failure receipt. It preserves the store's typed
// error while adding the same correlation and redacted log surface as service-
// owned operations.
func (s *Service) correlateOperationError(
	ctx context.Context,
	key string,
	err error,
) error {
	if err == nil || key == "" {
		return err
	}
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	op, getErr := s.store.GetOperation(receiptCtx, key)
	if getErr != nil || op.ID == "" {
		return err
	}
	code := session.CodeOf(err)
	if code == "" {
		code = session.CodeInternal
	}
	detail := s.operationalErrorDetail(err)
	if op.State == session.OperationFailed {
		code = op.ErrorCode
		detail = s.operationalErrorDetail(errors.New(op.ErrorDetail))
	}
	s.log.Error("session operation failed",
		"operation_id", op.ID, "method", op.Method,
		"resource_type", op.ResourceType, "resource_id", op.ResourceID,
		"error_code", code, "error_detail", detail,
	)
	return wrapServiceOperationError(op.ID, err)
}

func wrapServiceOperationError(operationID string, err error) error {
	if err == nil || operationID == "" {
		return err
	}
	var correlated interface{ OperationID() string }
	if errors.As(err, &correlated) {
		return err
	}
	return &serviceOperationError{operationID: operationID, err: err}
}

type serviceOperationError struct {
	operationID string
	err         error
}

func (e *serviceOperationError) Error() string       { return e.err.Error() }
func (e *serviceOperationError) Unwrap() error       { return e.err }
func (e *serviceOperationError) OperationID() string { return e.operationID }

func (s *Service) operationalErrorDetail(err error) string {
	if err == nil {
		return "session operation failed"
	}
	detail := err.Error()
	detail = strings.ToValidUTF8(detail, "�")
	if s.stateRoot != "" {
		detail = strings.ReplaceAll(detail, s.stateRoot, "<state-root>")
	}
	lines := strings.Split(detail, "\n")
	for index, line := range lines {
		if len(secretscan.ScanSecrets(line)) > 0 {
			lines[index] = "<redacted secret-bearing diagnostic line>"
		}
	}
	return truncateErrorDetail(strings.Join(lines, "\n"))
}

func utf8SessionText(value string) bool {
	return !strings.ContainsRune(value, '\x00') && utf8.ValidString(value)
}

func (s *Service) GetSession(ctx context.Context, id string) (session.Session, error) {
	return s.store.GetSession(ctx, id)
}

// controllerProject reads the source bound to the admitted session, never its writable checkout.
func (s *Service) controllerProject(ctx context.Context, id string) (*box.ControllerProject, error) {
	bound, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	job, err := sessionJobSpec(bound)
	if err != nil || bound.State != session.SessionOpen || bound.Workspace == "" || job.Source == nil {
		return nil, &session.Error{Code: "service_unavailable", Detail: "no active project service session"}
	}
	if job.Runtime == nil || job.Runtime.Compose == "" {
		return nil, nil
	}
	repository, err := stagedJobRepository(s.store.Root(), *job.Source)
	if err != nil {
		return nil, err
	}
	machine := s.runtimeMachine()
	if machine == nil {
		return nil, &session.Error{Code: "service_unavailable", Detail: "worker has no current runtime measurement"}
	}
	return &box.ControllerProject{Workspace: bound.Workspace, Repository: repository, Definition: job.Runtime.Compose, JobDigest: bound.JobDigest, Daemon: machine.Daemon}, nil
}

func (s *Service) ControllerServices(ctx context.Context, id string) ([]box.ControllerService, error) {
	project, err := s.controllerProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return []box.ControllerService{}, nil
	}
	return project.Services(ctx, s.rt)
}

func (s *Service) PrepareSession(ctx context.Context, id string, expectedRevision int64) (session.Session, error) {
	var bound session.Session
	var policy executionConfig
	unlock, err := s.lockRuntimeCapacity(ctx, id, false, func(current session.Session) error {
		var err error
		bound = current
		policy, err = s.prepareSessionExecution(ctx, bound, expectedRevision)
		return err
	})
	if err != nil {
		return session.Session{}, err
	}
	defer unlock()
	defer func() { s.finishRuntimeSlot(bound, nil) }()
	if inspector, ok := s.runner.(sessionRunnerWarmInspector); ok && inspector.WarmSessionReady(bound) {
		return bound, nil
	}
	preparer := s.runner.(sessionRunnerPreparer)
	prepareCtx, cancel := context.WithTimeout(ctx, policy.TurnTimeout)
	defer cancel()
	// Even a failed Prepare may have launched a child whose cleanup needs retry.
	s.invalidateRuntimeCleanup(id)
	if err := preparer.PrepareSession(prepareCtx, bound, policy.WarmIdleTimeout); err != nil {
		cleanupFailed := sessionRunnerCleanupFailed(err)
		if cleanupFailed {
			s.runtimeCleanupFailed(id)
		}
		return session.Session{}, s.preparedSessionError(id, err, cleanupFailed)
	}
	return s.store.GetSession(ctx, id)
}

// preparedSessionError logs why a prepare failed and gives the caller the same code a failed turn
// would carry, since prepare records no operation and the cause would otherwise be lost. A runtime
// left behind outranks the failure that left it: the session cannot run until it is cleaned up.
func (s *Service) preparedSessionError(id string, err error, cleanupFailed bool) error {
	code, detail := session.CodeInternal, "warm execution could not start"
	var failure *sessionACPFailure
	switch {
	case cleanupFailed:
		code, detail = sessionACPCleanupError, "session runtime cleanup is temporarily unavailable"
	case errors.As(err, &failure):
		code, detail = failure.code, failure.detail
	case session.CodeOf(err) != "":
		code, detail = session.CodeOf(err), ""
	case errors.Is(err, context.DeadlineExceeded):
		code, detail = sessionACPTimeoutError, "warm execution deadline exceeded"
	}
	s.log.Error("session prepare failed",
		"session_id", id, "error_code", code, "error_detail", s.operationalErrorDetail(err),
	)
	if detail == "" {
		return err // already a typed session error
	}
	return &session.Error{Code: code, Detail: detail}
}

func (s *Service) prepareSessionExecution(ctx context.Context, bound session.Session, expectedRevision int64) (executionConfig, error) {
	if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
		return executionConfig{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	policy, err := s.sessionExecution(ctx, bound)
	if err != nil {
		return executionConfig{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	if bound.Revision != expectedRevision {
		if inspector, ok := s.runner.(sessionRunnerWarmInspector); ok && inspector.WarmSessionReady(bound) {
			return policy, nil
		}
		return executionConfig{}, session.RevisionConflict(expectedRevision, bound.Revision)
	}
	if bound.State != session.SessionOpen || bound.Activity != session.ActivityParked ||
		bound.ActiveTurnID != "" || bound.QueuedTurnCount != 0 {
		return executionConfig{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: "session must be open and idle before it can be prepared"}
	}
	if policy.WarmIdleTimeout <= 0 {
		return executionConfig{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: "session job does not enable warm execution"}
	}
	if _, ok := s.runner.(sessionRunnerPreparer); !ok {
		return executionConfig{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: "session runner does not support warm execution"}
	}
	return policy, nil
}

func (s *Service) ListSessions(ctx context.Context, after string, limit int) ([]session.Session, error) {
	return s.store.ListSessions(ctx, after, limit)
}

// SubmitTurn admits a turn without taking the session's runtime lock: admission is one store
// transaction fenced by expected_revision, and the fork-authority check takes its own lock. The
// runtime lock belongs to whoever runs, reviews, or cleans up the workspace — a submit made while a
// turn is executing must queue behind it, never wait on the line for it to finish.
func (s *Service) SubmitTurn(ctx context.Context, key string, req session.SubmitTurnRequest) (session.Turn, error) {
	if pending, err := s.store.HasPendingWorkspaceRestore(ctx, req.SessionID, ""); err != nil {
		// A store that could not answer is not a restore in progress.
		return session.Turn{}, fmt.Errorf("check for a pending workspace restore: %w", err)
	} else if pending {
		return session.Turn{}, &session.Error{Code: session.CodeInvalidSessionState,
			Detail: "a workspace restore is in progress on this session; retry once it completes"}
	}
	if err := s.validateTurnEscalation(ctx, req); err != nil {
		return session.Turn{}, err
	}
	if s.testBeforeSubmitAdmission != nil {
		s.testBeforeSubmitAdmission()
	}
	// Serialize the final check and durable admission with beginWorkspaceMutation.
	// Taking the runtime lock instead would block queued turns behind a running model.
	s.runtimeMu.Lock()
	if s.sessionQuarantined(req.SessionID) {
		s.runtimeMu.Unlock()
		return session.Turn{}, &session.Error{Code: session.CodeInvalidSessionState,
			Detail: "session is quarantined; recreate it after preserving its workspace"}
	}
	if s.restoring[req.SessionID] {
		s.runtimeMu.Unlock()
		// Refused before any receipt is journaled, so the same key succeeds once the restore is
		// done and the turn then runs on the restored workspace it was meant for.
		return session.Turn{}, &session.Error{Code: session.CodeInvalidSessionState,
			Detail: "workspace preparation is in progress on this session; retry once it completes"}
	}
	turn, err := s.store.SubmitTurn(ctx, key, req)
	s.runtimeMu.Unlock()
	if err == nil {
		s.schedule(req.SessionID)
	} else {
		err = s.correlateOperationError(ctx, key, err)
	}
	return turn, err
}

// validateTurnEscalation resolves a turn's escalation floor against the ladder it names, at
// admission — this is the layer that knows the policy, so it is the only one whose refusal can
// say how many rungs there are. The runner refuses an unresolvable floor as well, but a caller
// that mistyped a rung index should hear it while it is still on the line, not a minute later as
// a failed turn.
func (s *Service) validateTurnEscalation(ctx context.Context, req session.SubmitTurnRequest) error {
	bound, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		// Not this check's failure to report: the store admits the turn against its own
		// canonical errors and records the operation a retry reads back.
		return nil
	}
	if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
		return &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	if bound.NetworkMode == string(egress.None) && req.ControllerTools != nil {
		return &session.Error{Code: session.CodeInvalidRequest, Detail: controllerToolsNeedsNetwork}
	}
	policy, err := s.sessionExecution(ctx, bound)
	if err != nil {
		return &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	if req.MinTargetIndex <= 0 {
		return nil
	}
	if req.MinTargetIndex >= len(policy.Targets) {
		return &session.Error{Code: session.CodeInvalidRequest, Detail: fmt.Sprintf(
			"min_target_index %d is not a rung of this session's %d-rung target ladder",
			req.MinTargetIndex, len(policy.Targets),
		)}
	}
	return nil
}

// controllerToolsNeedsNetwork is shared by both admissions: a controller endpoint is reached
// by URL, and an offline box reaches none.
const controllerToolsNeedsNetwork = "an offline session binds no controller MCP endpoint — its box reaches no server by URL"

func (s *Service) GetTurn(ctx context.Context, sessionID, turnID string) (session.Turn, error) {
	return s.store.GetTurn(ctx, sessionID, turnID)
}

func (s *Service) AcceptTurnCandidate(ctx context.Context, key, sessionID, turnID, digest string) (session.Turn, error) {
	request := struct {
		SessionID, TurnID, Digest, Verdict string
	}{sessionID, turnID, digest, "accept"}
	applied := func(turn session.Turn) bool { return turn.SemanticAcceptanceApplied(digest) }
	turn, err := s.validateTurnCandidateOperation(ctx, key, request, sessionID, turnID, applied, func() (session.Turn, error) {
		unlock, err := s.lockAndReapAwaitingCandidateRuntime(ctx, sessionID, turnID, digest)
		if err != nil {
			return session.Turn{}, err
		}
		defer unlock()
		return s.store.CompleteTurn(ctx, session.CompleteTurnRequest{
			SessionID: sessionID, TurnID: turnID, CandidateSHA256: digest,
		})
	})
	if err == nil {
		s.schedule(sessionID)
	}
	return turn, err
}

func (s *Service) RejectTurnCandidate(ctx context.Context, key string, req session.RejectTurnCandidateRequest) (session.Turn, error) {
	request := struct {
		Request session.RejectTurnCandidateRequest
		Verdict string
	}{req, "reject"}
	applied := func(turn session.Turn) bool { return turn.SemanticRejectionApplied(req.CandidateSHA256) }
	turn, err := s.validateTurnCandidateOperation(ctx, key, request, req.SessionID, req.TurnID, applied, func() (session.Turn, error) {
		unlock, err := s.lockAndReapAwaitingCandidateRuntime(ctx, req.SessionID, req.TurnID, req.CandidateSHA256)
		if err != nil {
			return session.Turn{}, err
		}
		defer unlock()
		return s.store.RejectTurnCandidate(ctx, req)
	})
	if err == nil {
		s.schedule(req.SessionID)
	}
	return turn, err
}

func (s *Service) validateTurnCandidateOperation(
	ctx context.Context,
	key string,
	request any,
	sessionID, turnID string,
	applied func(session.Turn) bool,
	apply func() (session.Turn, error),
) (session.Turn, error) {
	unlock := s.lockOperation(key)
	defer unlock()
	op, replay, err := s.store.ReserveOperation(ctx, "ValidateTurnCandidate", key, request)
	if err != nil {
		return session.Turn{}, err
	}
	if replay {
		switch op.State {
		case session.OperationSucceeded:
			turn, err := session.DecodeTurnOperationResult(op.Result)
			if err != nil {
				return session.Turn{}, wrapServiceOperationError(op.ID,
					fmt.Errorf("decode semantic validation operation result: %w", err))
			}
			return turn, nil
		case session.OperationFailed:
			return session.Turn{}, wrapServiceOperationError(op.ID,
				&session.Error{Code: op.ErrorCode, Detail: op.ErrorDetail})
		}
	}
	// Record the attempt before it can take effect: a crash then reconciles as uncertain, not as
	// "interrupted before execution".
	if op.State == session.OperationReserved {
		intent, err := json.Marshal(request)
		if err == nil {
			err = s.store.MarkOperationRunning(ctx, op.ID, intent)
		}
		if err != nil {
			return session.Turn{}, s.failServiceOperation(ctx, op.ID, err)
		}
	}
	// A lost receipt leaves the decision applied but its operation unsettled. A retry, under this
	// key or a new one, returns that settled turn instead of refusing a turn that no longer awaits
	// validation. A turn settled with another verdict or digest still goes to apply and is refused.
	turn, err := s.store.GetTurn(ctx, sessionID, turnID)
	if err != nil || !applied(turn) {
		turn, err = apply()
	}
	if err != nil {
		return session.Turn{}, s.failServiceOperation(ctx, op.ID, err)
	}
	result, err := session.EncodeTurnOperationResult(turn)
	if err != nil {
		return session.Turn{}, err
	}
	if err := s.store.CompleteOperation(ctx, op.ID, "turn_validation", turn.ID, result); err != nil {
		return session.Turn{}, err
	}
	return turn, nil
}

// lockAndReapAwaitingCandidateRuntime serializes the caller's decision with
// the provider runtime that produced the candidate. The durable transition is
// allowed only after exact runtime cleanup succeeds; otherwise moving the turn
// out of awaiting_validation would erase the janitor's last ownership signal.
func (s *Service) lockAndReapAwaitingCandidateRuntime(
	ctx context.Context,
	sessionID, turnID, candidateSHA256 string,
) (func(), error) {
	unlock := s.lockSessionRuntime(sessionID)
	fail := func(err error) (func(), error) {
		unlock()
		return nil, err
	}
	bound, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
		return fail(&session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()})
	}
	turn, err := s.store.GetTurn(ctx, sessionID, turnID)
	if err != nil {
		return fail(err)
	}
	if bound.Activity != session.ActivityRunning || bound.ActiveTurnID != turn.ID ||
		turn.State != session.TurnAwaitingValidation || turn.Candidate == nil {
		return fail(&session.Error{Code: session.CodeTurnNotRunnable, Detail: "turn does not await semantic validation"})
	}
	if candidateSHA256 != "" && turn.CandidateSHA256 != candidateSHA256 {
		return fail(&session.Error{Code: session.CodeRevisionConflict, Detail: "semantic candidate digest is stale"})
	}
	stamp := runtimeCleanupStampFor(bound, &turn)
	if s.runtimeCleanupMatches(sessionID, stamp) {
		return unlock, nil
	}
	reaper, ok := s.runner.(sessionRunnerTurnReaper)
	if !ok {
		return fail(&session.Error{Code: sessionACPCleanupError, Detail: "runtime cleanup is unavailable"})
	}
	if err := reaper.ReapInterruptedTurn(ctx, bound, turn); err != nil {
		return fail(&session.Error{
			Code:   sessionACPCleanupError,
			Detail: sessionACPBoundedDetail("runtime cleanup failed", err.Error()),
		})
	}
	s.markRuntimeCleanupDone(sessionID, stamp)
	s.markHistoricalRuntimeClean(sessionID)
	return unlock, nil
}

func (s *Service) ListTurns(ctx context.Context, sessionID string, afterOrdinal int64, limit int) ([]session.Turn, error) {
	return s.store.ListTurns(ctx, sessionID, afterOrdinal, limit)
}

func (s *Service) GetOutputArtifact(ctx context.Context, sessionID, turnID, artifactID string) (session.OutputArtifact, error) {
	return s.store.GetOutputArtifact(ctx, sessionID, turnID, artifactID)
}

func (s *Service) ListEvents(ctx context.Context, sessionID string, after int64, limit, maxBytes int) ([]session.Event, error) {
	return s.store.ListEventPage(ctx, sessionID, after, limit, maxBytes)
}

func (s *Service) ExtendBudget(ctx context.Context, key string, req session.ExtendBudgetRequest) (session.Session, error) {
	bound, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return session.Session{}, err
	}
	if err := requireSessionForkAuthority(bound); err != nil {
		return session.Session{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	sess, err := s.store.ExtendBudget(ctx, key, req)
	return sess, s.correlateOperationError(ctx, key, err)
}

func (s *Service) Close(ctx context.Context, key string, req session.CloseSessionRequest) (session.Session, error) {
	unlock := s.lockSessionRuntime(req.SessionID)
	defer unlock()
	current, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return session.Session{}, err
	}
	// A saved close is immutable history, not a new grant over today's workspace.
	if current.State == session.SessionClosed {
		closed, closeErr := s.store.CloseSession(ctx, key, req)
		return closed, s.correlateOperationError(ctx, key, closeErr)
	}
	if s.sessionQuarantined(current.ID) {
		return s.closeQuarantinedSession(ctx, key, req, current)
	}
	if err := s.validateSessionForkAuthority(ctx, current); err != nil {
		return session.Session{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	if current.Revision != req.ExpectedRevision {
		return session.Session{}, session.RevisionConflict(req.ExpectedRevision, current.Revision)
	}
	if current.ActiveTurnID != "" || current.QueuedTurnCount != 0 {
		// The store refuses this close; refuse it before tearing down the runtime the turn needs,
		// with the same durable receipt the store would write.
		return s.refuseCloseWithTurns(ctx, key, req)
	}
	if cleaner, ok := s.runner.(sessionRunnerClosedCleaner); ok {
		if err := cleaner.CleanupClosedSession(ctx, current); err != nil {
			return session.Session{}, s.closeCleanupFailed(current.ID, err)
		}
		s.markHistoricalRuntimeClean(current.ID)
	} else if cleaner, ok := s.runner.(sessionRunnerRuntimeCleaner); ok {
		if err := cleaner.CleanupSession(ctx, current); err != nil {
			return session.Session{}, s.closeCleanupFailed(current.ID, err)
		}
		s.markHistoricalRuntimeClean(current.ID)
	}
	closed, closeErr := s.store.CloseSession(ctx, key, req)
	return closed, s.correlateOperationError(ctx, key, closeErr)
}

// closeCleanupFailed answers a close whose session runtime could not be proven gone. The close is
// refused as retryable (503 session_cleanup_error): the janitor keeps trying, and the same close
// succeeds once it has. The runner's own failure carries no session code, so returned as is it
// reached the controller as a bare 500 internal_error; its cause belongs in the service log.
func (s *Service) closeCleanupFailed(id string, err error) error {
	s.runtimeCleanupFailed(id)
	if session.CodeOf(err) != "" {
		return err
	}
	s.log.Error("session close cleanup failed", "session_id", id, "error_detail", s.operationalErrorDetail(err))
	return &session.Error{Code: sessionACPCleanupError, Detail: sessionACPBoundedDetail("runtime cleanup failed", err.Error())}
}

func (s *Service) refuseCloseWithTurns(ctx context.Context, key string, req session.CloseSessionRequest) (session.Session, error) {
	op, replay, err := s.store.ReserveOperation(ctx, "CloseSession", key, req)
	if err != nil {
		return session.Session{}, err
	}
	if replay {
		return replaySessionOperation(op)
	}
	return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
		Code: session.CodeInvalidSessionState, Detail: "session must have no active or queued turns",
	})
}

// Closing quarantine proves only the private runtime stopped. It must not adopt,
// repair or clean the workspace, and no active or queued turn may be hidden by it.
func (s *Service) closeQuarantinedSession(ctx context.Context, key string, req session.CloseSessionRequest, current session.Session) (session.Session, error) {
	if current.Revision != req.ExpectedRevision {
		return session.Session{}, session.RevisionConflict(req.ExpectedRevision, current.Revision)
	}
	if (current.State != session.SessionOpen && current.State != session.SessionExhausted) ||
		current.Activity != session.ActivityParked || current.ActiveTurnID != "" || current.QueuedTurnCount != 0 {
		return session.Session{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: "quarantined session must have no active or queued turns"}
	}
	cleaner, ok := s.runner.(sessionRunnerUnprovenRuntimeCleaner)
	if !ok {
		return session.Session{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: "quarantined session requires exact private runtime cleanup proof"}
	}
	if err := cleaner.CleanupUnprovenSessionRuntime(ctx, current); err != nil {
		return session.Session{}, s.closeCleanupFailed(current.ID, err)
	}
	s.markHistoricalRuntimeClean(current.ID)
	// Admission does not take the runtime lock: the store must recheck the
	// revision and queue atomically after proof, without changing old receipts.
	closed, closeErr := s.store.CloseSession(ctx, key, req)
	return closed, s.correlateOperationError(ctx, key, closeErr)
}

func (s *Service) GetChanges(ctx context.Context, sessionID string) (WorkspaceChanges, error) {
	return s.getWorkspaceChanges(ctx, sessionID, false)
}

// The candidate is visible before its child and Compose cleanup finishes. Share
// validation's runtime fence so no job process can change the inspected inputs.
func (s *Service) getVerificationChanges(ctx context.Context, sessionID, turnID, candidate string) (WorkspaceChanges, error) {
	unlock, err := s.lockAndReapAwaitingCandidateRuntime(ctx, sessionID, turnID, candidate)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	defer unlock()
	return s.getWorkspaceChanges(ctx, sessionID, true)
}

func (s *Service) getWorkspaceChanges(ctx context.Context, sessionID string, verifyInput bool) (WorkspaceChanges, error) {
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	if err := requireSessionWorkspace(sess); err != nil {
		return WorkspaceChanges{}, err
	}
	if err := refuseDiscardedSessionChanges(sess); err != nil {
		return WorkspaceChanges{}, err
	}
	if err := s.validateSessionForkAuthority(ctx, sess); err != nil {
		return WorkspaceChanges{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	parentHead, err := s.pinCurrentSessionParent(ctx, sess)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	changes, err := inspectSessionChangesPageAtParent(
		sess.Repository, sess.Workspace, sess.BaseCommit, parentHead, 0, sess.MaxPatchBytes,
	)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	if sess.Source != nil {
		changes.AdmittedSourceTree, err = sessionWorkspaceTree(
			sess.Workspace, sess.Source.SelectedCommit,
		)
	}
	if err == nil && verifyInput {
		changes.WorkingSourceDigest, err = fleetWorkingSourceDigest(ctx, sess, changes.ForkHead)
	}
	return changes, err
}

func (s *Service) GetChangesPage(
	ctx context.Context,
	sessionID string,
	patchOffset int64,
	patchLimit int,
) (WorkspaceChanges, error) {
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	if err := requireSessionWorkspace(sess); err != nil {
		return WorkspaceChanges{}, err
	}
	if err := refuseDiscardedSessionChanges(sess); err != nil {
		return WorkspaceChanges{}, err
	}
	if err := s.validateSessionForkAuthority(ctx, sess); err != nil {
		return WorkspaceChanges{}, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()}
	}
	if patchLimit < 1 || patchLimit > sess.MaxPatchBytes {
		return WorkspaceChanges{}, &session.Error{
			Code: session.CodeInvalidRequest,
			Detail: fmt.Sprintf(
				"patch limit must be between 1 and %d bytes",
				sess.MaxPatchBytes,
			),
		}
	}
	parentHead, err := s.pinCurrentSessionParent(ctx, sess)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	changes, err := inspectSessionChangesPageAtParent(
		sess.Repository,
		sess.Workspace,
		sess.BaseCommit,
		parentHead,
		patchOffset,
		patchLimit,
	)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	if sess.Source != nil {
		changes.AdmittedSourceTree, err = sessionWorkspaceTree(
			sess.Workspace, sess.Source.SelectedCommit,
		)
	}
	return changes, err
}

type PlanDiscardRequest struct {
	SessionID        string `json:"session_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	AcceptDirty      bool   `json:"accept_dirty"`
	AcceptUnmerged   bool   `json:"accept_unmerged"`
}

type DiscardPlan struct {
	SessionID  string                        `json:"session_id"`
	Revision   int64                         `json:"revision"`
	Workspace  WorkspaceDiscardPlan          `json:"workspace"`
	Companions []sessionCompanionDiscardPlan `json:"companions,omitempty"`
}

type PlanDiscardResult struct {
	OperationID string      `json:"operation_id"`
	Plan        DiscardPlan `json:"plan"`
}

func (s *Service) PlanDiscard(ctx context.Context, key string, req PlanDiscardRequest) (PlanDiscardResult, error) {
	unlock := s.lockOperation(key)
	defer unlock()

	op, replay, err := s.store.ReserveOperation(ctx, "PlanDiscard", key, req)
	if err != nil {
		return PlanDiscardResult{}, err
	}
	if replay {
		if op.State == session.OperationReserved {
			return s.executePlanDiscard(ctx, op, req)
		}
		result, err := replayPlanDiscard(op)
		if err != nil || op.State != session.OperationRunning {
			return result, err
		}
		data, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return PlanDiscardResult{}, marshalErr
		}
		if completeErr := s.store.CompleteOperation(ctx, op.ID, "discard_plan", result.Plan.SessionID, data); completeErr != nil {
			return PlanDiscardResult{}, completeErr
		}
		return result, nil
	}
	return s.executePlanDiscard(ctx, op, req)
}

func (s *Service) executePlanDiscard(ctx context.Context, op session.Operation, req PlanDiscardRequest) (PlanDiscardResult, error) {
	if req.SessionID == "" || req.ExpectedRevision <= 0 {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidRequest, Detail: "session and revision are required"})
	}
	sess, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if s.sessionQuarantined(sess.ID) {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidSessionState, Detail: "session is quarantined; retire its record with a retire_quarantined discard",
		})
	}
	if err := s.validateSessionForkAuthorityForDiscardPlan(ctx, sess); err != nil {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()})
	}
	if sess.Revision != req.ExpectedRevision || sess.State != session.SessionClosed || sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidSessionState, Detail: "discard planning requires a closed idle session"})
	}
	if sess.Workspace == "" {
		// Nothing to plan against: a session without a workspace (an unbound record) discards its
		// private state and retires the record. The plan still pins the revision the discard must find.
		return s.completePlanDiscard(ctx, op, PlanDiscardResult{
			OperationID: op.ID, Plan: DiscardPlan{SessionID: sess.ID, Revision: sess.Revision},
		})
	}
	parentHead, err := s.pinDiscardSessionParent(ctx, sess)
	if err != nil {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, err)
	}
	plan, err := planSessionWorkspaceDiscardAtParent(
		sess.Repository, sess.Workspace, parentHead, req.AcceptDirty, req.AcceptUnmerged,
	)
	if err != nil {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if plan.Running {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidSessionState, Detail: "workspace has active or pending work"})
	}
	companions := make([]sessionCompanionDiscardPlan, 0, len(sess.Companions))
	for _, companion := range sess.Companions {
		companionPlan, err := planSessionCompanionDiscardContext(ctx, companion)
		if err != nil {
			return PlanDiscardResult{}, s.failServiceOperation(
				ctx, op.ID,
				fmt.Errorf("plan companion %q discard: %w", companion.Name, err),
			)
		}
		companions = append(companions, companionPlan)
	}
	return s.completePlanDiscard(ctx, op, PlanDiscardResult{
		OperationID: op.ID,
		Plan: DiscardPlan{
			SessionID: sess.ID, Revision: sess.Revision,
			Workspace: plan, Companions: companions,
		},
	})
}

func (s *Service) completePlanDiscard(ctx context.Context, op session.Operation, result PlanDiscardResult) (PlanDiscardResult, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return PlanDiscardResult{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if err := s.store.MarkOperationRunning(ctx, op.ID, data); err != nil {
		return PlanDiscardResult{}, err
	}
	if err := s.store.CompleteOperation(ctx, op.ID, "discard_plan", result.Plan.SessionID, data); err != nil {
		return PlanDiscardResult{}, err
	}
	return result, nil
}

func replayPlanDiscard(op session.Operation) (PlanDiscardResult, error) {
	if op.State == session.OperationFailed {
		return PlanDiscardResult{}, wrapServiceOperationError(op.ID,
			&session.Error{Code: op.ErrorCode, Detail: op.ErrorDetail})
	}
	if op.State != session.OperationSucceeded && op.State != session.OperationRunning {
		return PlanDiscardResult{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	var result PlanDiscardResult
	if err := json.Unmarshal(op.Result, &result); err != nil {
		return PlanDiscardResult{}, wrapServiceOperationError(op.ID, err)
	}
	return result, nil
}

type DiscardRequest struct {
	PlanOperationID string `json:"plan_operation_id"`

	// RetireQuarantined retires a session the daemon quarantined at start — a legacy record with
	// no fork ownership proof, or one whose workspace is gone — as a discarded tombstone WITHOUT
	// touching a workspace or service Coop cannot prove it owns. SessionID and ExpectedRevision
	// name the exact record; the ordinary plan-then-discard path is refused for such sessions.
	RetireQuarantined bool   `json:"retire_quarantined,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	ExpectedRevision  int64  `json:"expected_revision,omitempty"`
}

func (s *Service) Discard(ctx context.Context, key string, req DiscardRequest) (session.Session, error) {
	unlock := s.lockOperation(key)
	defer unlock()

	op, replay, err := s.store.ReserveOperation(ctx, "Discard", key, req)
	if err != nil {
		return session.Session{}, err
	}
	if replay {
		if op.State == session.OperationRunning {
			var intent discardIntent
			if err := json.Unmarshal(op.Result, &intent); err != nil {
				return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
			}
			return s.executeDiscard(ctx, op, intent.Plan)
		}
		if op.State == session.OperationReserved {
			return s.executeDiscardRequest(ctx, op, req)
		}
		return replaySessionOperation(op)
	}
	return s.executeDiscardRequest(ctx, op, req)
}

type discardIntent struct {
	Plan PlanDiscardResult `json:"plan"`
}

// executeRetireQuarantined tombstones a quarantined session's record. Quarantine means Coop could
// not prove workspace authority at start, so nothing on disk is touched: the workspace, services,
// and private ACP state stay exactly where the operator can inspect them. A session that is not
// quarantined must go through plan-then-discard, which does hold that authority.
func (s *Service) executeRetireQuarantined(ctx context.Context, op session.Operation, req DiscardRequest) (session.Session, error) {
	release := s.lockSessionRuntime(req.SessionID)
	defer release()
	if err := s.requireNoPendingPublication(ctx, req.SessionID); err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if req.PlanOperationID != "" || req.SessionID == "" || req.ExpectedRevision <= 0 {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidRequest, Detail: "retiring a quarantined session takes session_id and expected_revision, not a plan",
		})
	}
	sess, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	// Retirement leaves quarantine before its receipt is written, so a retry after a lost receipt
	// settles on the durable retirement event at exactly the next revision.
	if !s.sessionQuarantined(sess.ID) && sess.State == session.SessionDiscarded && sess.Revision == req.ExpectedRevision+1 {
		retired, err := s.store.SessionRetiredFromQuarantine(ctx, sess.ID)
		if err != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
		}
		if retired {
			return s.completeDiscardOperation(ctx, op.ID, sess)
		}
	}
	if !s.sessionQuarantined(sess.ID) {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidSessionState, Detail: "session is not quarantined; plan and execute an ordinary discard",
		})
	}
	if sess.Revision != req.ExpectedRevision {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeRevisionConflict, Detail: "session revision changed",
		})
	}
	sess, err = s.store.RetireQuarantinedSession(ctx, sess.ID)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	s.quarantineMu.Lock()
	delete(s.quarantined, sess.ID)
	s.quarantineMu.Unlock()
	return s.completeDiscardOperation(ctx, op.ID, sess)
}

func (s *Service) executeDiscardRequest(ctx context.Context, op session.Operation, req DiscardRequest) (session.Session, error) {
	if req.RetireQuarantined {
		return s.executeRetireQuarantined(ctx, op, req)
	}
	if req.PlanOperationID == "" {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidRequest, Detail: "discard plan operation id is required"})
	}
	planOp, err := s.store.GetOperationByID(ctx, req.PlanOperationID)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	if planOp.Method != "PlanDiscard" || planOp.State != session.OperationSucceeded {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, session.ErrOperationUncertain)
	}
	var planned PlanDiscardResult
	if err := json.Unmarshal(planOp.Result, &planned); err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, session.ErrOperationUncertain)
	}
	return s.executeDiscard(ctx, op, planned)
}

func (s *Service) executeDiscard(ctx context.Context, op session.Operation, planned PlanDiscardResult) (session.Session, error) {
	release := s.lockSessionRuntime(planned.Plan.SessionID)
	defer release()
	if err := s.requireNoPendingPublication(ctx, planned.Plan.SessionID); err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	intentData, err := json.Marshal(discardIntent{Plan: planned})
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	sess, err := s.store.GetSession(ctx, planned.Plan.SessionID)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, err)
	}
	// A plan recorded before the session was quarantined must not reach its files.
	if s.sessionQuarantined(sess.ID) {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{
			Code: session.CodeInvalidSessionState, Detail: "session is quarantined; retire its record with a retire_quarantined discard",
		})
	}
	if err := requireSessionForkAuthority(sess); err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()})
	}
	if sess.Workspace != "" {
		owned, ownerErr := s.store.OwnsSessionFork(ctx, sess.ID)
		if ownerErr != nil {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, ownerErr)
		}
		if !owned {
			return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeDiscardPlanStale, Detail: "session has no owner-store binding"})
		}
	}
	if err := validateDiscardSessionBinding(sess, planned.Plan, s.store.ID()); err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeDiscardPlanStale, Detail: boundedSessionServiceError(err)})
	}
	if op.State == session.OperationReserved {
		if err := s.store.MarkOperationRunning(ctx, op.ID, intentData); err != nil {
			return session.Session{}, err
		}
	}
	if sess.State == session.SessionDiscarded {
		if err := s.removeSessionArtifacts(ctx, sess.ID); err != nil {
			return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
		}
		completed, err := s.completeDiscardOperation(ctx, op.ID, sess)
		if err != nil {
			return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
		}
		return completed, nil
	}
	if sess.Revision != planned.Plan.Revision || sess.State != session.SessionClosed || sess.ActiveTurnID != "" || sess.QueuedTurnCount != 0 {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeDiscardPlanStale, Detail: "discard plan no longer matches session state"})
	}
	if sess.Workspace == "" {
		return s.retireWorkspacelessSession(ctx, op, sess)
	}
	workspacePlan := planned.Plan.Workspace
	unlockWorkspace, err := forkspace.LockStateContext(ctx, workspacePlan.Repo, workspacePlan.Name)
	if err != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, fmt.Errorf("lock session workspace discard: %w", err))
	}
	preflight, err := validateSessionWorkspaceDiscardLocked(workspacePlan)
	if err != nil {
		unlockWorkspace()
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeDiscardPlanStale, Detail: boundedSessionServiceError(err)})
	}
	// Controller services are selected by immutable ownership labels: project files may be
	// edited or gone at discard. Settle their runtime custody before deleting the workspace.
	if s.rt.Name != "" && sessionHasProjectRuntime(sess) {
		if err := box.StopControllerServices(ctx, s.rt, workspacePlan.Workspace, true); err != nil {
			_ = preflight.close()
			unlockWorkspace()
			return session.Session{}, s.failServiceOperation(ctx, op.ID, fmt.Errorf("remove controller project services: %w", err))
		}
	}
	// The lock has been held since the validation, so the destruction uses that plan instead of
	// validating it again. Session services may still write into the workspace while they stop;
	// that is box output, which the discard destroys with the rest.
	workspaceErr := applySessionWorkspaceDiscardLocked(workspacePlan, preflight)
	_ = preflight.close()
	unlockWorkspace()
	if workspaceErr != nil {
		return session.Session{}, s.failServiceOperation(ctx, op.ID, &session.Error{Code: session.CodeDiscardPlanStale, Detail: boundedSessionServiceError(workspaceErr)})
	}
	for _, companion := range planned.Plan.Companions {
		if err := discardSessionCompanionContext(ctx, companion); err != nil {
			return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
		}
	}
	if err := removePrivateSessionState(s.store.Root(), planned.Plan.SessionID); err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	sess, err = s.store.MarkSessionDiscarded(ctx, planned.Plan.SessionID)
	if err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	if err := s.removeSessionArtifacts(ctx, sess.ID); err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	completed, err := s.completeDiscardOperation(ctx, op.ID, sess)
	if err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	return completed, nil
}

// retireWorkspacelessSession is the discard of an unbound record that never had a workspace:
// its private ACP state goes, the record is tombstoned, and no fork, service or companion is
// touched because none exists.
func (s *Service) retireWorkspacelessSession(ctx context.Context, op session.Operation, sess session.Session) (session.Session, error) {
	if err := removePrivateSessionState(s.store.Root(), sess.ID); err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	sess, err := s.store.MarkSessionDiscarded(ctx, sess.ID)
	if err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	completed, err := s.completeDiscardOperation(ctx, op.ID, sess)
	if err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	return completed, nil
}

func validateDiscardSessionBinding(sess session.Session, plan DiscardPlan, storeID string) error {
	if plan.SessionID != sess.ID || plan.Revision != sess.Revision {
		return errors.New("discard plan does not belong to this session revision")
	}
	if sess.Workspace == "" && sess.Repository == "" && sess.ForkName == "" && sess.ForkGeneration == "" {
		// DeepEqual, not ==: WorkspaceIdentity is deliberately not comparable (see sameDirectory).
		if !reflect.DeepEqual(plan.Workspace, WorkspaceDiscardPlan{}) || len(plan.Companions) != 0 {
			return errors.New("discard plan names a workspace for a session that has none")
		}
		return nil
	}
	workspace := plan.Workspace
	if workspace.Repo != sess.Repository || workspace.Workspace != sess.Workspace || workspace.Name != sess.ForkName {
		return errors.New("discard plan workspace does not match the session binding")
	}
	if sess.ForkGeneration == "" {
		return errLegacySessionForkUnproven
	}
	expected := forkspace.Identity{Name: sess.ForkName, Generation: forkspace.Generation(sess.ForkGeneration)}
	if workspace.Fork == nil || *workspace.Fork != expected {
		return errors.New("discard plan fork generation does not match the session binding")
	}
	if workspace.Reservation == nil || workspace.Reservation.Fork != expected ||
		!workspace.Reservation.MatchesSessionOwner(storeID, sess.ID) {
		return errors.New("discard plan reservation does not belong to this session")
	}
	if len(plan.Companions) != len(sess.Companions) {
		return errors.New("discard plan companion set changed")
	}
	for i, companion := range sess.Companions {
		planned := plan.Companions[i]
		if planned.Name != companion.Name || planned.Repo != companion.Repository ||
			planned.Workspace != companion.Workspace || planned.Head != companion.BaseCommit {
			return errors.New("discard plan companion binding changed")
		}
	}
	return nil
}

func (s *Service) removeSessionArtifacts(
	ctx context.Context,
	sessionID string,
) error {
	if err := s.removeSessionCheckpointArtifacts(ctx, sessionID); err != nil {
		return err
	}
	operationIDs, err := s.store.ListSessionArtifactOperationIDs(ctx, "RunReview", sessionID)
	if err != nil {
		return err
	}
	root := filepath.Join(s.stateRoot, "review-artifacts")
	for _, operationID := range operationIDs {
		if !validSessionPathComponent(operationID) {
			return errors.New("stored review operation has an invalid artifact identity")
		}
		op, err := s.store.GetOperationByID(ctx, operationID)
		if err != nil {
			return err
		}
		if op.State == session.OperationRunning || op.State == session.OperationUncertain {
			if err := s.store.FailOperation(ctx, operationID, session.CodeInvalidSessionState, "review session was discarded"); err != nil {
				return err
			}
		}
		path := filepath.Join(root, operationID+".diff")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove review patch artifact: %w", err)
		}
		gateOutput, err := s.reviewGateOutputPath(operationID)
		if err != nil {
			return err
		}
		if err := os.Remove(gateOutput); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove review gate output: %w", err)
		}
		candidate, err := s.reviewCandidatePath(operationID)
		if err != nil {
			return err
		}
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe retained review candidate path")
		}
		if err := os.RemoveAll(candidate); err != nil {
			return fmt.Errorf("remove reviewed candidate: %w", err)
		}
	}
	return nil
}

func replaySessionOperation(op session.Operation) (session.Session, error) {
	if op.State == session.OperationFailed {
		return session.Session{}, wrapServiceOperationError(op.ID,
			&session.Error{Code: op.ErrorCode, Detail: op.ErrorDetail})
	}
	if op.State != session.OperationSucceeded {
		return session.Session{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	sess, err := session.DecodeSessionOperationResult(op.Result)
	if err != nil {
		return session.Session{}, wrapServiceOperationError(op.ID, err)
	}
	return sess, nil
}

func (s *Service) completeDiscardOperation(ctx context.Context, operationID string, sess session.Session) (session.Session, error) {
	data, err := json.Marshal(sess)
	if err != nil {
		return session.Session{}, err
	}
	if err := s.store.CompleteOperation(ctx, operationID, "session", sess.ID, data); err != nil {
		return session.Session{}, err
	}
	return sess, nil
}

func removePrivateSessionState(stateRoot, sessionID string) error {
	if stateRoot == "" || sessionID == "" || !validSessionPathComponent(sessionID) {
		return &session.Error{Code: session.CodeInvalidRequest, Detail: "invalid private session state path"}
	}
	return errors.Join(
		removePrivateSessionDir(filepath.Join(stateRoot, "acp"), sessionID),
		removePrivateSessionDir(filepath.Join(stateRoot, "output"), sessionID),
	)
}

func removePrivateSessionDir(root, sessionID string) error {
	path := filepath.Join(root, sessionID)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &session.Error{Code: session.CodeInvalidRequest, Detail: "private session state escaped its root"}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect private session directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("private session directory is ambiguous")
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove private session directory: %w", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("private session directory remains after removal")
		}
		return fmt.Errorf("verify private session directory removal: %w", err)
	}
	return nil
}

func (s *Service) CancelTurn(ctx context.Context, key string, req session.CancelTurnRequest) (session.Turn, error) {
	unlock := s.lockOperation(key)
	defer unlock()
	op, replay, err := s.store.ReserveOperation(ctx, "CancelTurn", key, req)
	if err != nil {
		return session.Turn{}, err
	}
	if replay && op.State != session.OperationReserved && op.State != session.OperationRunning {
		return replayCancelOperation(op)
	}
	if req.SessionID == "" || req.TurnID == "" || req.ExpectedRevision <= 0 {
		err := &session.Error{Code: session.CodeInvalidRequest, Detail: "session, turn, and revision are required"}
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	bound, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	if err := s.validateSessionForkAuthority(ctx, bound); err != nil {
		return session.Turn{}, s.failCancelOperation(ctx, op,
			&session.Error{Code: session.CodeInvalidSessionState, Detail: err.Error()})
	}
	turn, err := s.store.GetTurn(ctx, req.SessionID, req.TurnID)
	if err != nil {
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	if sessionTurnTerminal(turn.State) {
		if replay {
			if s.runtimeCleanupPending(bound.ID) {
				return s.uncertainCancelOperation(ctx, op, "active turn runtime cleanup is still pending")
			}
			return s.completeObservedCancel(ctx, op, turn)
		}
		err := &session.Error{Code: session.CodeTurnNotRunnable, Detail: "turn is already terminal"}
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	if req.ExpectedRevision != bound.Revision {
		err := &session.Error{Code: session.CodeRevisionConflict, Detail: "cancellation revision is stale"}
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	if turn.State == session.TurnQueued || turn.State == session.TurnAwaitingValidation {
		var unlockRuntime func()
		if turn.State == session.TurnAwaitingValidation {
			unlockRuntime, err = s.lockAndReapAwaitingCandidateRuntime(ctx, req.SessionID, req.TurnID, "")
			if err != nil {
				return session.Turn{}, s.failCancelOperation(ctx, op, err)
			}
			defer unlockRuntime()
		}
		cancelled, err := s.store.CancelTurn(ctx, key, req)
		if err == nil {
			s.schedule(req.SessionID)
		} else {
			err = s.correlateOperationError(ctx, key, err)
		}
		return cancelled, err
	}
	if turn.State != session.TurnStarting && turn.State != session.TurnRunning {
		if replay {
			return s.completeObservedCancel(ctx, op, turn)
		}
		err := &session.Error{Code: session.CodeTurnNotRunnable, Detail: "turn is already terminal"}
		return session.Turn{}, s.failCancelOperation(ctx, op, err)
	}
	if op.State == session.OperationReserved {
		intent, marshalErr := json.Marshal(req)
		if marshalErr != nil {
			return session.Turn{}, s.failCancelOperation(ctx, op, marshalErr)
		}
		if err := s.store.MarkOperationRunning(ctx, op.ID, intent); err != nil {
			return session.Turn{}, wrapServiceOperationError(op.ID, err)
		}
		op.State = session.OperationRunning
	}
	s.mu.Lock()
	active := s.active[req.TurnID]
	if active == nil {
		pending := s.pendingCancels[req.TurnID]
		if pending != nil && (pending.key != key || pending.request != req) {
			s.mu.Unlock()
			return session.Turn{}, s.failCancelOperation(ctx, op, session.ErrIdempotencyConflict)
		}
		if pending == nil {
			pending = &pendingSessionCancel{key: key, request: req, ready: make(chan struct{})}
			s.pendingCancels[req.TurnID] = pending
		}
		s.mu.Unlock()
		timer := time.NewTimer(s.stopTimeout)
		defer timer.Stop()
		select {
		case <-pending.ready:
			s.mu.Lock()
			active = s.active[req.TurnID]
			s.mu.Unlock()
			if active == nil {
				return s.uncertainCancelOperation(ctx, op, "active turn finished during cancellation handoff")
			}
		case <-timer.C:
			s.dropUnclaimedCancel(req.SessionID, req.TurnID, pending)
			return session.Turn{}, wrapServiceOperationError(op.ID,
				errors.New("active turn worker did not register before the cancellation deadline"))
		case <-ctx.Done():
			s.dropUnclaimedCancel(req.SessionID, req.TurnID, pending)
			return session.Turn{}, wrapServiceOperationError(op.ID, ctx.Err())
		}
		s.mu.Lock()
	}
	if active.requested {
		if active.key != key || active.request != req {
			s.mu.Unlock()
			return session.Turn{}, s.failCancelOperation(ctx, op, session.ErrIdempotencyConflict)
		}
	} else {
		active.key, active.request, active.requested = key, req, true
		active.cancel()
	}
	done := active.done
	s.mu.Unlock()
	cleanupWait := sessionCancelCleanupWait
	if s.testCancelCleanupWait > 0 {
		cleanupWait = s.testCancelCleanupWait
	}
	timer := time.NewTimer(cleanupWait)
	defer timer.Stop()
	select {
	case <-done:
		// A terminal turn can retain an unfinished runtime. Only the cleanup owner's
		// cancellation receipt proves that this request finished.
		latest, err := s.store.GetOperationByID(context.Background(), op.ID)
		if err == nil && (latest.State == session.OperationSucceeded || latest.State == session.OperationFailed) {
			return replayCancelOperation(latest)
		}
		return s.uncertainCancelOperation(ctx, op, "active turn cleanup finished without a settled cancellation receipt")
	case <-timer.C:
		return s.uncertainCancelOperation(ctx, op, "active turn cleanup is still pending")
	case <-ctx.Done():
		return s.uncertainCancelOperation(ctx, op, "caller stopped waiting during active turn cleanup")
	}
}

func sessionTurnTerminal(state session.TurnState) bool {
	switch state {
	case session.TurnCompleted, session.TurnFailed, session.TurnCancelled, session.TurnInterrupted, session.TurnBudgetExhausted:
		return true
	default:
		return false
	}
}

// dropUnclaimedCancel forgets a pending cancel no worker can still claim. A session worker holds
// the runtime from before lease until its turn returns, so a free runtime proves no worker is
// between lease and registration; a held one keeps the entry for that worker to pick up.
// Otherwise the entry outlived its turn and refused every later cancel under a new key.
func (s *Service) dropUnclaimedCancel(sessionID, turnID string, pending *pendingSessionCancel) {
	unlock, ok := s.tryLockSessionRuntime(sessionID)
	if !ok {
		return
	}
	defer unlock()
	s.mu.Lock()
	if s.pendingCancels[turnID] == pending {
		delete(s.pendingCancels, turnID)
	}
	s.mu.Unlock()
}

func (s *Service) failCancelOperation(ctx context.Context, op session.Operation, err error) error {
	if op.ID != "" {
		return s.failServiceOperation(ctx, op.ID, err)
	}
	return err
}

func (s *Service) uncertainCancelOperation(
	ctx context.Context,
	op session.Operation,
	detail string,
) (session.Turn, error) {
	err := s.makeOperationUncertain(ctx, op, detail)
	if session.CodeOf(err) == session.CodeInvalidRequest {
		latest, getErr := s.store.GetOperationByID(context.WithoutCancel(ctx), op.ID)
		if getErr == nil {
			return replayCancelOperation(latest)
		}
	}
	return session.Turn{}, err
}

func (s *Service) completeObservedCancel(ctx context.Context, op session.Operation, turn session.Turn) (session.Turn, error) {
	data, err := session.EncodeTurnOperationResult(turn)
	if err != nil {
		return session.Turn{}, err
	}
	if err := s.store.CompleteOperation(ctx, op.ID, "turn", turn.ID, data); err != nil {
		latest, getErr := s.store.GetOperationByID(context.Background(), op.ID)
		if getErr == nil && latest.State != session.OperationReserved && latest.State != session.OperationRunning {
			return replayCancelOperation(latest)
		}
		return session.Turn{}, err
	}
	return turn, nil
}

func replayCancelOperation(op session.Operation) (session.Turn, error) {
	if op.State == session.OperationFailed {
		return session.Turn{}, wrapServiceOperationError(op.ID,
			&session.Error{Code: op.ErrorCode, Detail: op.ErrorDetail})
	}
	if op.State != session.OperationSucceeded {
		return session.Turn{}, wrapServiceOperationError(op.ID, session.ErrOperationUncertain)
	}
	turn, err := session.DecodeTurnOperationResult(op.Result)
	if err != nil {
		return session.Turn{}, wrapServiceOperationError(op.ID,
			fmt.Errorf("decode cancel operation result: %w", err))
	}
	return turn, nil
}

func (s *Service) GetOperation(ctx context.Context, key string) (session.Operation, error) {
	return s.store.GetOperation(ctx, key)
}

func (s *Service) GetOperationByID(ctx context.Context, id string) (session.Operation, error) {
	return s.store.GetOperationByID(ctx, id)
}

// FenceCreateRemoteSession and FenceSubmitTurn occupy the target mutation's
// exact ledger identity when host authority is revoked before execution. They
// intentionally return the target operation, not a second cleanup operation.
func (s *Service) FenceCreateRemoteSession(
	ctx context.Context,
	key string,
	req CreateRemoteSessionRequest,
) (session.Operation, error) {
	// A job that does not decode was never admitted, so its raw form fences nothing real either way.
	_, _ = canonicalCreateJob(&req)
	return s.store.FenceOperation(ctx, "CreateRemoteSession", key, req)
}

// canonicalCreateJob decodes a create's job and replaces it with the canonical document, the
// form the create operation hashes. A fence must hash the same form, or a controller whose job
// keys are in any other order could not fence its own accepted create.
func canonicalCreateJob(req *CreateRemoteSessionRequest) (workerproto.JobSpec, error) {
	job, err := workerproto.DecodeJobSpec(req.Job)
	if err != nil {
		return workerproto.JobSpec{}, err
	}
	canonical, err := job.CanonicalDocument()
	if err != nil {
		return workerproto.JobSpec{}, err
	}
	req.Job = canonical
	return job, nil
}

func (s *Service) FenceSubmitTurn(
	ctx context.Context,
	key string,
	req session.SubmitTurnRequest,
) (session.Operation, error) {
	return s.store.FenceOperation(ctx, "SubmitTurn", key, req)
}
