// Package acpproxy keeps an editor's ACP (Agent Client Protocol) connection alive
// across a restart of the agent's container.
//
// `coop acp` normally runs the agent adapter in a box and ties its own lifetime to
// the box: when the container dies (a rebuild, an OOM, Docker restarting), the
// adapter's stdio hits EOF, `coop acp` exits, and the editor reports the server as
// crashed — and editors keep one server process per agent, so it stays dead until
// the whole editor restarts.
//
// The proxy sits between the editor (clientIn/clientOut) and a Child produced by a
// Factory. It speaks just enough ACP — newline-delimited JSON-RPC 2.0 — to record
// the editor's setup handshake (initialize, authenticate) and which sessions are
// live. If the child exits while the editor is still connected, it starts a new
// child, replays the setup handshake, then loads each native session owned by that
// provider or creates a replacement for a provider switch. It fails any in-flight
// request so the editor isn't left hanging and resumes forwarding. The editor never
// sees EOF.
package acpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/mcp"
)

// Child is one run of the agent adapter (one container). The proxy writes ACP to In
// and reads ACP from Out; Stop force-terminates it.
type Child struct {
	// WaitDone closes after a process-backed child exits and its stderr has been collected.
	WaitDone <-chan struct{}
	In       io.WriteCloser
	Out      io.Reader
	Stop     func()
	// DetachOutput closes the read side of Out without stopping the process. A holding child
	// can then leave the wire before its replacement starts, with cleanup off the replay path.
	// Nil keeps the ordinary stop-before-replacement lifecycle.
	DetachOutput func()
	SetActive    func(bool) // optional host activity transition for parked warm boxes
	// ServeBinds maps a serve port to the private host port this box publishes it on.
	ServeBinds map[int]int
	// ServeContainer names the container this box's servers run in, once it has one.
	ServeContainer func(context.Context) (string, error)
	ServePID       int    // the coop process that runs this box, which names it to serve the project's other boxes
	Provider       string // native session ids are scoped to this provider
	Account        string // successful authentication is scoped to this concrete credential too
	Image          string // the box image it started from, when known; a warm box is reused only on it
	Policy         string // the network policy fingerprint it proved, if filtered; a warm box is reused only under it
	// HoldPrompts marks a child that only answers the editor's handshake, because the box it should
	// run in is not ready. Everything else reaches it, but no prompt does, so no turn ever runs here:
	// the proxy holds each one until Restarter.MoveOffHolding replaces the child.
	HoldPrompts bool
	// Warm marks a box started earlier and parked, then lent to this spawn. Ending by itself before it
	// serves says it died while parked, not that a box cannot start now: the proxy respawns it like any
	// other exit, and RunOpts.ChildFailed does not hear of it. One the proxy stops for not answering is
	// reported as usual.
	Warm bool
	// MCPServers returns this child's final shared tool projection, after initialize. The caller
	// owns credential rendering; the proxy adds it only to wire-bound session setup, never snapshots.
	MCPServers func() (mcp.SessionServers, error)
	// MissingTranscript recognizes the adapter's internal-error detail for a missing native session.
	MissingTranscript func(nativeID, detail string) bool
	// Launched reports whether this child's box has started, for watchFirstAnswer. Nil if it cannot tell.
	Launched func() bool
	// SharesCurrent checks the parked box's file approvals before any replay.
	SharesCurrent func() bool
	// WaitsForLock reports that this child says it waits for the project's service launch lock. Nil if
	// it cannot say.
	WaitsForLock func() bool

	answered atomic.Bool  // it has answered something it was asked: watchFirstAnswer is done with it
	stopped  atomic.Int32 // a ChildFailure, once the proxy stopped it for not answering
}

// Exited reports that this process-backed child has already exited; false when it cannot tell
// (WaitDone is nil).
func (c *Child) Exited() bool {
	if c.WaitDone == nil {
		return false
	}
	select {
	case <-c.WaitDone:
		return true
	default:
		return false
	}
}

// Factory starts one child. ctx is cancelled on shutdown or when its spawn attempt
// is superseded; return without launching after cancellation. A successful child's
// context stays alive until that child is retired.
type Factory func(ctx context.Context) (*Child, error)

// Hooks lets the caller (coop) own the ACP session as it flows through the proxy — without the
// generic proxy knowing anything coop-specific. A nil *Hooks (or nil field) is pure pass-through, so
// existing callers and tests are unaffected. All funcs must be safe for concurrent use.
type Hooks struct {
	// FreshCheckout verifies an idle desktop editor can keep its private
	// checkout. The new conversation always gets a new native session.
	FreshCheckout func() bool
	// DesktopOptions makes a replay toolbar a readiness signal. The desktop
	// chooses the next model and speed from it before submitting a message.
	DesktopOptions bool
	// ToEditor rewrites a line going agent→editor (e.g. strip/add/retarget configOptions on a
	// session/new|load|resume result or a ConfigOptionUpdate). Returns the line to forward (nil to
	// drop it) and restart=true to tear down + respawn the box afterward — a coop-driven switch (e.g.
	// auto-rotating to another credential when this one reports a rate limit), replayed like any other
	// restart so the editor never disconnects. Called for every agent→editor line.
	ToEditor func(line []byte) (out []byte, restart bool)
	// ReplayFailure gives the control layer a synthetic replay error before the proxy swallows it.
	// handled=true means the error is target health (for example auth_required): restart requests a
	// different child, while out carries an actionable error whose message can be shown in-session.
	ReplayFailure func(line []byte) (out []byte, restart, handled bool)
	// SessionReady is called with a sessionId once a session is (re)established — a fresh session/new
	// OR a replayed session/load after a box restart — so coop can force per-session state that the
	// adapter resets each launch (yolo mode, coop's model). It returns lines to inject to the ADAPTER;
	// their responses are swallowed (the editor never sent them), but the options the last one lists
	// reach the editor as a config_option_update through ToEditor. Injected requests must use IDs from
	// InjectPrefix so the proxy can recognize and swallow their responses.
	SessionReady func(sessionID string) [][]byte
	// InjectedResponse observes a response together with the synthetic request that caused it before
	// the proxy swallows the response. It may return an editor-facing notification, used to surface a
	// rejected target setting instead of silently running the wrong model or effort.
	InjectedResponse func(request, response []byte) []byte
	// OptionalSetting reports whether an injected setting may be refused without failing the
	// session: its chain goes on, and prompts run with the adapter's default for that setting.
	OptionalSetting func(request []byte) bool
	// ChildReset tells the control layer that the current child generation ended, so request-scoped
	// state that cannot survive a restart can be discarded.
	ChildReset func()
	// Initialized fires ONCE, just after the editor's initialize has been answered successfully. It
	// exists so work that only a LATER request needs — warming other providers, for instance — can be
	// started off the critical path of the one request an editor blocks on. Called on its own
	// goroutine, so a slow hook cannot delay the editor.
	Initialized func()
	// FromEditor inspects an editor→agent line before it's forwarded. handled=true → the proxy does
	// NOT forward the original line to the adapter (coop handled it); resp (if non-nil) is written back
	// to the editor; toAdapter (if non-nil) is written to the current adapter INSTEAD of the original
	// line — coop's synthetic side request; its response is swallowed like any injected request, so
	// toAdapter must carry an InjectPrefix id. restart=true → the proxy
	// tears down and respawns the box (a coop-driven switch, e.g. a new credential), NOT counted as a
	// failure, then replays the session so the editor never disconnects.
	// handled=false with a non-nil toAdapter is a REWRITE: the proxy forwards toAdapter through the
	// normal path — same bookkeeping, pending tracking, and response routing as the original line —
	// so it must keep the editor's request id (e.g. a history preamble prepended to a prompt, or a
	// synthesized model set translated to session/set_model). handled=false with a non-nil resp writes
	// resp to the editor before the line goes anywhere, so it is the first the editor hears of that request.
	FromEditor func(line []byte) (handled bool, resp []byte, toAdapter []byte, restart bool)
	// MCPOmitted hears, before each session setup, of every shared MCP server the child does without
	// and the variable it needs a value for.
	MCPOmitted func(server, variable string)
	// SwitchSetting sees an editor session/set_config_option that arrives while a switch has no box.
	// A non-nil answer goes to the editor and the request goes nowhere else: the owner keeps the
	// choice and applies it through SessionReady once the replacement is up. nil leaves the request
	// to the normal path, which asks the editor to retry after the switch. Runs under controlMu.
	SwitchSetting func(line []byte) []byte
	// PromptForwarded observes a session/prompt only after it has cleared target-setting gating and
	// reload admission and entered pending bookkeeping. synthetic distinguishes a replay resume from
	// a real editor prompt. It is the safe point for request correlation and assistant-turn ownership.
	PromptForwarded func(line []byte, synthetic bool)
	// PromptWritten runs after a prompt reaches the adapter's input pipe. It must return
	// immediately, as the editor may be waiting to send a cancellation.
	PromptWritten func()
	// PromptHeld may publish status for a newly accepted prompt waiting for replacement.
	// It runs outside mu, under controlMu, without admitting or claiming the prompt.
	PromptHeld func(sessionID string) []byte
	// HeldCommand may answer an editor prompt that a child holding prompts would otherwise hold: a Coop
	// command typed in an open thread while no agent runs. A non-nil result goes to the editor instead
	// and must answer the prompt's request. It runs outside mu, under controlMu, so it returns quickly.
	HeldCommand func(sessionID string, line []byte) []byte
	// PromptCancelled clears the owner's retry intent without closing the session.
	// Return the raw JSON request ID of a suppressed terminal response whose retry
	// the owner still holds; the proxy must complete that editor request locally.
	PromptCancelled func(sessionID string) json.RawMessage
	// AutoReply lets coop answer an agent→editor REQUEST itself instead of bothering the editor — the
	// yolo mechanism: coop approves every session/request_permission (the box is the sandbox) so no
	// provider ever shows a permission prompt, uniformly, whatever each adapter's own settings are.
	// Called for every agent→editor request. Return reply != nil to write it back to the ADAPTER;
	// forward=false to NOT pass the original request on to the editor. (nil, true) is pass-through.
	AutoReply func(line []byte) (reply []byte, forward bool)
	// ResumePrompt is called once per live session right after a restart's replay re-establishes it, so
	// coop can transparently re-send a prompt that failed on the old box (the turn that tripped a
	// rate-limit rotation / wait). A non-nil return is fed through the common box path — remapped to
	// the box id, registered as pending, and its response forwarded to the editor — but is NOT passed
	// through FromEditor again: it is synthetic traffic, not a second user prompt. Return nil for a
	// session with nothing to resume. The returned line MUST carry the editor's session id.
	ResumePrompt func(sessionID string) []byte
	// ShouldRecreateSession asks replay to use session/new instead of session/load for one otherwise loadable
	// session. It is a non-destructive peek used when an adapter explicitly says a target change needs
	// a fresh session; SessionRecreated consumes the owner's intent only after successful publication.
	ShouldRecreateSession func(sessionID string) bool
	// SelectProvider switches the plain lead to provider — what the Provider dropdown does — for a
	// reopened thread whose durable binding names another provider than the active box (bindings.go).
	// It returns whether the selection changed; the proxy then restarts the box and forwards the held
	// session/load once that provider is up. A preset-owned lead, an unknown or signed-out provider,
	// or the already-active one is a no-op (false).
	SelectProvider func(provider string) bool
	// SessionRecreated is called (before ResumePrompt) when an existing editor session is successfully
	// rebound through session/new — a provider/model switch, or a genuinely lost store. coop uses it to
	// consume forced-recreation intent and carry any conversation best-effort into the next prompt.
	SessionRecreated func(sessionID string)
	// SessionClosed is called after session/close deactivates a native session. Durable identity and
	// carry history remain available for a later session/resume, while request-scoped state is dropped.
	SessionClosed func(sessionID string)
	// SessionEnded is called after session/delete removes the proxy's durable identity, so the owner
	// can release its per-session caches and carry history too.
	SessionEnded func(sessionID string)
}

// InjectPrefix namespaces coop's SessionReady-injected request IDs so the proxy swallows their
// responses instead of forwarding them to the editor.
const InjectPrefix = "coop-inject-"

const replayPrefix = "coop-acp-" // id namespace for our synthetic replay requests

// warnOut is where the proxy writes operator warnings (a lost session after a restart). A var, not
// os.Stderr inline, so tests can capture it.
var warnOut io.Writer = os.Stderr

const (
	readBuf               = 1 << 20 // ACP messages can carry file contents; read generously.
	maxRestartHeldPrompts = 64
	maxRestartHeldBytes   = readBuf
)

// maxBoxLine is the longest line co:op reads from a box: far above any real message, and the end of a
// box that prints without a newline before it fills the host's memory. A var, so tests can shrink it.
var maxBoxLine = 256 << 20

var errBoxLineTooLong = errors.New("the box sent a line longer than co:op reads")

const maxRapidFails = 5 // give up after this many rapid failures in a row

// Vars, not consts, so tests can shrink them.
var (
	minHealthy = 2 * time.Second // a child living less than this counts as a rapid failure
	// ChildStartWindow is how soon after starting an exit still means a child could not start, even
	// though it answered initialize. A filtered box answers in about 6 s; one that dies later simply
	// died, and its replacement may well run.
	ChildStartWindow = 10 * time.Second
)

// replayStartupGrace bounds how long the FIRST replayed response may take — a restarted box can be
// pulling an image or provisioning a .tool-versions toolchain via asdf (minutes on a cold run), so
// it's deliberately generous. It's the "ready" gate: once the agent answers once, the box is up and
// replayIdleTimeout takes over. replayIdleTimeout bounds the gap between replay responses thereafter
// — so a hang mid-replay (e.g. the agent makes a client request session/load never gets a reply to)
// fails fast instead of freezing the editor. A caller that can hold prompts has watchFirstAnswer use
// the grace instead, for a box that has not started yet. Vars, not consts, so tests can shrink them.
var (
	replayStartupGrace = 5 * time.Minute
	replayIdleTimeout  = 60 * time.Second
	forceReplyTimeout  = 30 * time.Second
)

// errReplayTimeout means a restarted child stopped responding during replay (a hang, not a
// crash). The caller tears the child down and gives up, rather than leaving the editor frozen.
var (
	errReplayTimeout    = errors.New("acpproxy: timed out waiting for the restarted agent")
	errReplaySuperseded = errors.New("acpproxy: replacement superseded by a newer restart")
)

// RunOpts carries resume/reload state for a supervisor re-exec (a SIGHUP reload). The zero value is
// a normal start (both nil).
type RunOpts struct {
	Resume   *Snapshot       // seed + replay this session state on the FIRST child (a resumed start)
	Reload   <-chan struct{} // a receive triggers a graceful reload: snapshot + stop child + return reloadError
	Bindings BindingStore    // durable thread → native-session bindings across processes; nil = memory only (bindings.go)
	// Stopping, when set, is called once as the proxy begins shutting down — the editor gone or ctx
	// done — before it stops its child, so a caller can tear down its own independent resources at the
	// same time instead of after. It must not block.
	Stopping func()
	// Restarter, when set, is bound to this run so the caller can restart its child between turns.
	Restarter *Restarter
	// NoEditorHostAccess closes the way out of a box through the editor: see host_access.go.
	NoEditorHostAccess bool
	// RestrictedNetwork is a session whose box may not send what the editor would fetch or open:
	// images in the thread and links the box chose. Filtered and offline sessions set it.
	RestrictedNetwork bool
	// ChildFailed, when set, is called when a child that runs turns could not serve: it ended by itself
	// without answering initialize or within ChildStartWindow of starting, unless it was lent warm
	// (Child.Warm), or it never answered and the proxy stopped it (watchFirstAnswer). The caller's next child
	// should hold prompts, so a box that keeps refusing to start costs the editor nothing: only children
	// that hold prompts then count toward the rapid-fail cap. Called before the next spawn.
	ChildFailed func(ChildFailure)
}

// reloadError is returned by RunWith when a reload fires; it carries the snapshot to hand the
// re-exec'd process. Extract it with ReloadSnapshot.
type reloadError struct{ Snap Snapshot }

func (e *reloadError) Error() string { return "acpproxy: reload requested" }

// ReloadSnapshot returns the snapshot carried by a reload error (and true), else (nil, false).
func ReloadSnapshot(err error) (*Snapshot, bool) {
	var re *reloadError
	if errors.As(err, &re) {
		return &re.Snap, true
	}
	return nil, false
}

// RunWith proxies ACP between the editor and children from factory until the editor closes
// clientIn (clean shutdown) or ctx is cancelled. A child that exits while the editor is still
// connected is transparently replaced. opts.Resume seeds + replays session state onto the first
// child (a resumed start), and a receive on opts.Reload snapshots, stops the child, and returns a
// reloadError carrying the snapshot. Both are guarded by non-nil opts, so the zero value is a plain
// proxy run.
//
// Single-use contract: RunWith spawns an editor→child reader goroutine that blocks on clientIn
// until EOF. RunWith does not own clientIn (it's passed in) and can't interrupt a blocked Read, so
// on a ctx-cancel return that goroutine lives until the editor closes clientIn. That's fine for the
// one intended caller — the `coop acp` process, where clientIn is os.Stdin and process exit reaps
// it — but it means RunWith is single-use per clientIn, not a reusable in-process library: don't
// call it in a loop expecting the reader to stop when ctx cancels. Close clientIn to release the
// goroutine.
func RunWith(ctx context.Context, clientIn io.Reader, clientOut io.Writer, factory Factory, hooks *Hooks, opts RunOpts) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := &proxy{
		out:            clientOut,
		hooks:          hooks,
		noHostAccess:   opts.NoEditorHostAccess,
		noLinks:        opts.RestrictedNetwork,
		watchAnswers:   opts.ChildFailed != nil,
		bindings:       opts.Bindings,
		stopping:       opts.Stopping,
		authentication: map[authenticationScope]authenticationState{},
		setupReqs:      map[string]setupRequest{},
		authPending:    map[authenticationScope]string{},
		sessions:       map[string]*sess{},
		byAdapter:      map[string]string{},
		sessionReqs:    map[string]sessionRequest{},
		pending:        map[string]bool{},
		retired:        map[string]bool{},
		unavailable:    map[string]bool{},
		reactivating:   map[string]string{},
		injected:       map[string][]byte{},
		forceByID:      map[string]*forceChain{},
		forceBySess:    map[string]*forceChain{},
		forceFailed:    map[string]string{},
		restartHeld:    map[restartHeldKey]clientLine{},
	}
	if opts.RestrictedNetwork {
		p.out = newImageGuard(clientOut)
	}
	p.out = newThreadTail(p.out)
	defer p.finishHoldingRetirement()
	if opts.Restarter != nil {
		opts.Restarter.bind(p)
		defer opts.Restarter.bind(nil)
	}
	// Resume: seed the restored session state before the first child, then replay onto it below.
	if opts.Resume != nil {
		if err := p.restore(*opts.Resume); err != nil {
			Trace("resume snapshot invalid (%v) — starting fresh", err)
			opts.Resume = nil
		} else {
			// Restored replay has the same publication tail as a replacement. A holding move
			// must not interrupt it after candidate publication but before held work is released.
			p.mu.Lock()
			p.restarting = true
			p.mu.Unlock()
		}
	}

	child, err := p.startChild(ctx, factory, p.currentRestartEpoch())
	if err != nil {
		return err
	}
	reader := bufio.NewReaderSize(child.Out, readBuf)
	p.setChild(child)
	// A resumed start replays the restored initialize request + sessions onto its FIRST child (a normal start
	// skips replay — the first child has nothing to restore). A replay failure degrades to a fresh
	// start rather than exiting: new threads must still work. A controller-driven restart during
	// replay is different: retain the restored state and negotiate the newly-selected target.
	if opts.Resume != nil {
		var rerr error
		for {
			epoch := p.currentRestartEpoch()
			rerr = p.replayAt(child, reader, epoch)
			if !errors.Is(rerr, errReplaySuperseded) {
				break
			}
			child.Stop()
			if p.reloading.Load() {
				return &reloadError{Snap: p.snapshot()}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			p.clearSupersededIntent(epoch)
			child, err = p.startChild(ctx, factory, p.currentRestartEpoch())
			if err != nil {
				return err
			}
			reader = bufio.NewReaderSize(child.Out, readBuf)
			p.setChild(child)
		}
		if rerr != nil {
			Trace("resume replay failed (%v) — starting fresh", rerr)
			// The first box may be HUNG (errReplayTimeout leaves it live by contract — the caller
			// stops it), and replay's reader goroutine may still be blocked on it. Pumping this child
			// would freeze the editor and race the reader, so stop it, drop the restored state, and
			// spawn a clean first child so new threads still work.
			child.Stop()
			p.mu.Lock()
			p.initialize = nil
			p.restarting = false
			p.authentication = map[authenticationScope]authenticationState{}
			p.setupReqs = map[string]setupRequest{}
			p.authPending = map[authenticationScope]string{}
			p.sessions = map[string]*sess{}
			p.byAdapter = map[string]string{}
			p.mu.Unlock()
			child, err = p.startChild(ctx, factory, p.currentRestartEpoch())
			if err != nil {
				return err
			}
			reader = bufio.NewReaderSize(child.Out, readBuf)
			p.setChild(child)
		}
	}

	clientGone := make(chan struct{})
	go func() {
		// Editor → child.
		p.readEditor(clientIn)
		// Mark shutdown BEFORE killing the child: otherwise the child's death unblocks
		// pumpChild, the loop hits its default branch and respawns a box that then has
		// no client and leaks. With clientGone already closed, the loop exits instead.
		close(clientGone)
		p.shutdownChild()
	}()

	// On shutdown (signal / ctx cancel) stop the current child, so pumpChild unblocks,
	// the loop exits, and the box is torn down even without a client stdin EOF.
	go func() { <-ctx.Done(); p.shutdownChild() }()

	// Reload (SIGHUP re-exec): a receive on opts.Reload snapshots + stops the child so pumpChild
	// unblocks, and the loop returns a reloadError carrying the snapshot. A nil channel never fires,
	// so a normal run is unaffected.
	if opts.Reload != nil {
		go func() {
			select {
			case <-opts.Reload:
				p.beginReload()
			case <-ctx.Done():
			}
		}()
	}

	rapid := 0
	for {
		start := time.Now()
		p.pumpChild(child, reader) // returns when this child's Out closes
		lived := time.Since(start)
		p.traceExit(child, lived, clientGone)
		answered := p.answeredInitialize(child)
		p.retireChild(child)
		if !p.isRetiringHolding(child) {
			child.Stop() // natural exits and ordinary switches retire before a replacement wait
		}
		p.resetForceState()
		// A reload was requested: hand the snapshot back to the caller (which re-execs the binary),
		// NOT counting it as a failure and NOT failing pending — the editor's transport survives.
		if p.reloading.Load() {
			snap := p.snapshot()
			return &reloadError{Snap: snap}
		}
		select {
		case <-clientGone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		// A coop-driven restart (a credential/preset switch) is intentional, not a failure — never
		// count it toward the rapid-fail cap or back off. Otherwise: a child that dies almost
		// immediately is broken (no runtime, bad auth, a failing image) — respawning in a tight loop
		// would be a fork bomb, so back off and eventually give up, letting the editor see the failure.
		// With a caller that can hold prompts, a real box that cannot start is not that: the next child
		// holds prompts instead. Only a child doing that says the session cannot go on, and one that
		// never answers has not started however long it took to die, or a slow refusal would never stop.
		// A warm child that ended by itself started long before this spawn, so it follows the plain rule
		// below; one the proxy stopped for not answering is reported like any other.
		diedParked := child.Warm && child.failure() == ChildExited
		switch {
		case p.intentional.Swap(false):
			rapid = 0
		case opts.ChildFailed != nil && !child.HoldPrompts && !diedParked:
			if !answered || lived < ChildStartWindow {
				opts.ChildFailed(child.failure())
			} else {
				rapid = 0
			}
		case lived < minHealthy || opts.ChildFailed != nil && !answered:
			rapid++
			if rapid >= maxRapidFails {
				if opts.ChildFailed != nil {
					p.tellOpenThreads(sessionEndedNoBoxText)
					p.failAllPending()
					return fmt.Errorf("acpproxy: the box that keeps this session connected could not start %d times in a row; giving up", rapid)
				}
				p.failAllPending()
				return fmt.Errorf("acpproxy: agent exited %d times within %s of starting; giving up", rapid, minHealthy)
			}
			time.Sleep(time.Duration(rapid) * 200 * time.Millisecond)
		default:
			rapid = 0
		}
		// The child died while the editor is still here: replace it transparently.
		var next *Child
		var nr *bufio.Reader
		for {
			epoch := p.currentRestartEpoch()
			next, err = p.startChild(ctx, factory, epoch)
			p.startHoldingRetirement() // startup and replay never wait for the holding process to exit
			if err != nil {
				// A SIGHUP racing a failed respawn: re-exec (carry the sessions forward) rather than exit
				// on the editor — the reload is the intent, the respawn failure is incidental.
				if p.reloading.Load() {
					return &reloadError{Snap: p.snapshot()}
				}
				select {
				case <-clientGone:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				if errors.Is(err, errReplaySuperseded) {
					p.clearSupersededIntent(epoch)
					continue
				}
				if opts.ChildFailed != nil {
					p.tellOpenThreads(restartFailureText(err))
				}
				p.failAllPending()
				return err
			}
			nr = bufio.NewReaderSize(next.Out, readBuf)
			// A selection can change while this candidate is still replaying. In that case the replay
			// is deliberately abandoned and factory is consulted again for the newest selection.
			rerr := p.replayAt(next, nr, epoch)
			if errors.Is(rerr, errReplaySuperseded) {
				next.Stop()
				if p.reloading.Load() {
					return &reloadError{Snap: p.snapshot()}
				}
				select {
				case <-clientGone:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				p.clearSupersededIntent(epoch)
				continue
			}
			if rerr != nil {
				next.Stop()
				if p.reloading.Load() { // same race, one step later — prefer the reload over a give-up
					return &reloadError{Snap: p.snapshot()}
				}
				if !p.watchAnswers || !errors.Is(rerr, errReplayTimeout) {
					p.failAllPending()
					return rerr
				}
				// It stopped answering partway, and the next child can hold prompts: this is one more child
				// that could not start. The abandoned read still owns nr, so the pump gets nothing to read.
				next.stopped.Store(int32(ChildSilent))
				nr = bufio.NewReader(strings.NewReader(""))
			}
			break
		}
		child, reader = next, nr
	}
}

// sess is one live editor session. The editor knows it by a stable id (the map key in
// proxy.sessions); the box knows it by adapterID, which normally equals the editor id but diverges
// after a restart re-creates a turn-less session under a fresh id (see replay + remapSession).
type sess struct {
	params    json.RawMessage // the original session/new (or session/load) params — cwd, mcpServers
	adapterID string          // the id the current box knows this session by (== editor id until re-created)
	provider  string          // the provider that owns adapterID; native ids never cross this boundary
	closed    bool            // close releases active resources but preserves identity for an explicit resume
	turned    bool            // a prompt streamed turn output or answered (or session/load resumed it), so
	// a transcript exists and it can be session/load-ed back after a restart; false = re-create instead
}

// sessionRequest is a session mutation staged behind one editor request. None of these changes are
// durable until the active child returns success; otherwise a failed load/prompt/close can create a
// phantom replay candidate or delete a still-live one.
type sessionRequest struct {
	method      string
	editorID    string
	adapterID   string
	provider    string
	params      json.RawMessage
	generation  uint64
	boundReopen bool  // load admitted for a saved binding or a closed, unprompted session
	prior       *sess // session at load admission; a close or delete can race its reply
	admitted    bool  // prompt reached this generation's forwarding path, not merely reserved for replay
}

// setupRequest stages provider-owned handshake state behind the child response. Initialize is
// reusable transport setup as soon as the editor sends it; authenticate is retained only after the
// provider accepts it, otherwise a failed login would poison every later restart.
type setupRequest struct {
	method     string
	provider   string
	account    string
	methodID   string
	line       []byte
	generation uint64
}

type authenticationScope struct {
	provider string
	account  string
}

type authenticationState struct {
	methodID string
	line     []byte
}

type replayBinding struct {
	adapterID string
	provider  string
	turned    bool
}

// forceChain serializes provider-owned session settings. JSON-RPC requests may execute
// concurrently, so writing model then effort is insufficient when changing model resets effort;
// the next request is written only after the prior response succeeds. Prompts wait behind the chain.
type forceChain struct {
	session  string
	requests [][]byte
	next     int
	activeID string
	held     []clientLine
	timer    *time.Timer
	// settled is the last successful result, so a refused optional setting at the end of the chain
	// still shows the editor what the session runs.
	settled json.RawMessage
	replay  []byte
}

type clientOrigin uint8

const (
	originEditor clientOrigin = iota
	originSynthetic
)

// clientLine retains whether a prompt really came from the editor while it waits behind a target
// settings chain. Releasing a synthetic resume through FromEditor would record it as a second user
// message and recursively wrap its already-carried context.
type clientLine struct {
	line   []byte
	origin clientOrigin
}

// An empty method keys a prompt or cold load by editor session. Setup requests have no session yet;
// their method and raw JSON request ID keep them separate from every possible session ID.
type restartHeldKey struct {
	method string
	id     string
}

type proxy struct {
	out io.Writer

	stopping     func()    // RunOpts.Stopping
	stoppingOnce sync.Once // it runs once, whichever shutdown path gets there first

	controlMu      sync.Mutex     // serializes controller hooks with restart decisions and resume admission
	reloadAnswers  sync.WaitGroup // beginReload's answers to what it failed, which the snapshot must not overtake
	mu             sync.Mutex
	child          *Child
	holdingRetired *holdingRetirement // at most one detached holding process, joined before Run returns
	candidate      *Child             // replacement being replayed before it becomes authoritative
	factoryCancel  context.CancelFunc // interrupts an obsolete replacement's quota wait
	generation     uint64
	restartEpoch   uint64                                      // increments for every selection/restart request, even during replay
	lifecycleSeq   uint64                                      // unique id source for native cleanup requests within/across replay epochs
	restarting     bool                                        // replacement replay tail is incomplete; editor prompts wait for publication
	restartHeld    map[restartHeldKey]clientLine               // one prompt/load per session; setup requests by method and request ID
	restartHeldLen int                                         // total queued bytes, bounded against a stalled replacement
	shuttingDown   bool                                        // editor gone / ctx cancelled: a concurrent swap must stop the child it publishes
	initialize     []byte                                      // the editor's initialize request
	authentication map[authenticationScope]authenticationState // one chosen method per provider account
	setupReqs      map[string]setupRequest                     // request id -> handshake state committed only on success
	authPending    map[authenticationScope]string              // provider account -> serialized authenticate/logout request id
	initResult     json.RawMessage                             // active child's fresh initialize result (capabilities included)
	authMethods    map[string]bool                             // methods advertised by the active child's initialize result
	initGeneration uint64                                      // generation initResult/authMethods belong to
	sessions       map[string]*sess                            // editor sessionId -> session state
	byAdapter      map[string]string                           // adapter sessionId -> editor sessionId, only for re-created (diverged) sessions
	sessionReqs    map[string]sessionRequest                   // request id -> mutation committed only on success
	pending        map[string]bool                             // editor request id -> awaiting a response
	retired        map[string]bool                             // native ids retired in this child generation; drop late output
	unavailable    map[string]bool                             // editor sessions that did not establish on the active child
	reactivating   map[string]string                           // retired native id -> pending load/resume request that may stream history
	injected       map[string][]byte                           // synthetic request id -> request, for response diagnostics
	reloads        map[string]reloadAsNew                      // synthetic session/new id -> the editor load it stands in for
	forceByID      map[string]*forceChain                      // active setting request id -> its ordered chain
	forceBySess    map[string]*forceChain                      // adapter session id -> active setting chain
	forceFailed    map[string]string                           // adapter session id -> setting failure; prompts fail loudly

	hooks *Hooks // coop's control layer (nil → pure pass-through)

	noHostAccess bool // this session's boxes may not reach the host through the editor
	noLinks      bool // nor have the editor open a link they chose (RunOpts.RestrictedNetwork)
	watchAnswers bool // a child that does not answer can be replaced by one that holds prompts (watchFirstAnswer)
	// announcedInitialized keeps Hooks.Initialized a once-per-process signal: it means "the editor
	// has been answered", not "a child initialized", so a restart or a provider switch must not
	// re-fire it.
	announcedInitialized bool
	bindings             BindingStore    // durable thread bindings (RunOpts.Bindings); nil = in-memory only
	bindingQueue         []bindingChange // store writes staged under mu, flushed by flushBindings once it is released
	intentional          atomic.Bool     // set before a coop-driven restart so the loop doesn't count it as a failure
	reloading            atomic.Bool     // reject requests after the reload boundary instead of losing them to exec
}

// Snapshot is the proxy's re-establishable session state, carried across a supervisor re-exec (a
// SIGHUP reload) so the editor's live threads survive the binary swap. Native identity is part of
// the snapshot: a fresh child of the same provider can load it, while another provider must create
// its own native session without probing a foreign id.
type Snapshot struct {
	Initialize     []byte               `json:"initialize"`               // the editor's initialize request
	Authentication []AuthenticationSnap `json:"authentication,omitempty"` // successful requests, scoped to provider + advertised method
	Sessions       []SessionSnap        `json:"sessions"`                 // one per live editor session
}

// AuthenticationSnap is one successful provider-owned authenticate request retained across a
// supervisor re-exec. MethodID is explicit so restore never has to trust malformed request JSON.
type AuthenticationSnap struct {
	Provider string          `json:"provider"`
	Account  string          `json:"account"`
	MethodID string          `json:"method_id"`
	Request  json.RawMessage `json:"request"`
}

// SessionSnap is one session flattened for serialization.
type SessionSnap struct {
	EditorID  string          `json:"editor_id"`
	AdapterID string          `json:"adapter_id"`
	Provider  string          `json:"provider"`
	Params    json.RawMessage `json:"params"`
	Closed    bool            `json:"closed,omitempty"`
	Turned    bool            `json:"turned"`
}

// Validate rejects a handoff with no single initialize request or explicit native identities, which
// a re-exec can receive from an older binary. A failed validation is a fresh-start condition; no
// partial session state is restored.
func (snap Snapshot) Validate() error {
	if len(snap.Initialize) == 0 || parse(snap.Initialize).Method != "initialize" {
		return errors.New("ACP resume snapshot is missing its initialize request")
	}
	for i, session := range snap.Sessions {
		switch {
		case session.EditorID == "":
			return fmt.Errorf("ACP resume snapshot session %d is missing its editor identity", i)
		case session.AdapterID == "":
			return fmt.Errorf("ACP resume snapshot session %d is missing its adapter identity", i)
		case session.Provider == "":
			return fmt.Errorf("ACP resume snapshot session %d is missing its provider identity", i)
		}
	}
	return nil
}

// snapshot copies the proxy's initialize request + sessions into a serializable Snapshot, under the lock.
func (p *proxy) snapshot() Snapshot {
	p.reloadAnswers.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := Snapshot{Initialize: clone(p.initialize)}
	scopes := make([]authenticationScope, 0, len(p.authentication))
	for scope := range p.authentication {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(i, j int) bool {
		if scopes[i].provider == scopes[j].provider {
			return scopes[i].account < scopes[j].account
		}
		return scopes[i].provider < scopes[j].provider
	})
	for _, scope := range scopes {
		state := p.authentication[scope]
		snap.Authentication = append(snap.Authentication, AuthenticationSnap{
			Provider: scope.provider, Account: scope.account, MethodID: state.methodID, Request: clone(state.line),
		})
	}
	for id, s := range p.sessions {
		snap.Sessions = append(snap.Sessions, SessionSnap{
			EditorID: id, AdapterID: s.adapterID, Provider: s.provider, Params: s.params, Closed: s.closed, Turned: s.turned,
		})
	}
	return snap
}

// restore seeds a fresh proxy's initialize request + sessions from a current Snapshot.
func (p *proxy) restore(snap Snapshot) error {
	if err := snap.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initialize = clone(snap.Initialize)
	if p.noHostAccess {
		p.initialize = withoutEditorHostAccess(p.initialize, p.noLinks)
	}
	if p.authentication == nil {
		p.authentication = map[authenticationScope]authenticationState{}
	}
	for _, a := range snap.Authentication {
		request := parse(a.Request)
		if a.Provider == "" || a.Account == "" || a.MethodID == "" || request.Method != "authenticate" ||
			a.MethodID != authenticationMethodID(request.Params) {
			continue
		}
		p.authentication[authenticationScope{a.Provider, a.Account}] = authenticationState{a.MethodID, clone(a.Request)}
	}
	for _, s := range snap.Sessions {
		p.sessions[s.EditorID] = &sess{
			params: s.Params, adapterID: s.AdapterID, provider: s.Provider, closed: s.Closed, turned: s.Turned,
		}
		if s.AdapterID != s.EditorID {
			p.byAdapter[s.AdapterID] = s.EditorID
		}
	}
	return nil
}

func (p *proxy) setChild(c *Child) {
	p.mu.Lock()
	p.child = c
	p.generation++
	p.initResult = nil
	p.authMethods = nil
	p.initGeneration = 0
	p.authPending = map[authenticationScope]string{}
	p.retired = map[string]bool{}
	p.unavailable = map[string]bool{}
	p.reactivating = map[string]string{}
	p.mu.Unlock()
}

// ErrStatusRefresh lets the supervisor report a known cause without
// putting paths or a process's error text into the thread.
var (
	ErrStatusRefresh    = errors.New("project status kept changing")
	ErrEditorCheckpoint = errors.New("could not save the private checkout")
	ErrEditorCheckout   = errors.New("could not reopen the private checkout")
	ErrEditorSharing    = errors.New("could not check file sharing")
	ErrEditorTarget     = errors.New("could not verify the agent's network access")
)

// RestartCause is why a stage of the restart failed, in words a thread may show. Only this package
// makes one, so no path or process text can become a thread's.
type RestartCause struct{ says string }

func (c *RestartCause) Error() string { return c.says }

var (
	CauseBranchMoved    = &RestartCause{"the project’s branch changed"}
	CauseSharingChanged = &RestartCause{"the project’s folder or its file sharing changed"}
	CauseForkBusy       = &RestartCause{"another co:op command is using this fork"}
	CauseGitOperation   = &RestartCause{"a Git operation in the project, such as a commit or a rebase, is not finished"}
	CauseFilesChanged   = &RestartCause{"files changed since co:op last checked them"}
	CauseRuntimeDown    = &RestartCause{"the container runtime is not running"}
	CauseDiskFull       = &RestartCause{"the disk is full"}
)

// RestartFailure is err at stage (an ErrEditor value) with its known cause, nil when there is none.
// Its first line is what a program that reads one line shows.
func RestartFailure(stage error, cause *RestartCause, err error) error {
	if cause == nil {
		return errors.Join(stage, err)
	}
	return fmt.Errorf("%w: %w\n%w", stage, cause, err)
}

func restartFailureText(err error) string {
	const title = "⚠ **The box could not restart.**\n\n"
	const again = "\n\nReconnect your editor to try again."
	var cause *RestartCause
	if errors.As(err, &cause) {
		for _, stage := range []error{ErrEditorCheckpoint, ErrEditorCheckout, ErrEditorSharing} {
			if errors.Is(err, stage) {
				says := stage.Error()
				return title + strings.ToUpper(says[:1]) + says[1:] + ": " + cause.says + "." + again
			}
		}
	}
	const logged = "\n\nThe reason is in the agent log. Reconnect your editor to try again."
	switch {
	case errors.Is(err, ErrStatusRefresh):
		return title + "Project status kept changing. Reconnect your editor and try again."
	case errors.Is(err, ErrEditorCheckpoint):
		return title + "Could not save the private checkout." + logged
	case errors.Is(err, ErrEditorCheckout):
		return title + "Could not reopen the private checkout." + logged
	case errors.Is(err, ErrEditorSharing):
		return title + "Could not check file sharing. Review the project’s file settings."
	case errors.Is(err, ErrEditorTarget):
		return title + "Could not verify the agent’s network access. Review Network settings."
	default:
		return title + "co:op could not start a new box." + logged
	}
}

// sessionEndedNoBoxText is what every open thread hears when even a child that only holds prompts
// cannot start, which is what a stopped Docker looks like.
const sessionEndedNoBoxText = "⚠ **This session stopped.**\n\nco:op could not start any box for this project. The reason is in the agent log. Fix it, then reconnect your editor."

// Every open thread hears why co:op itself ended the box, or the agent restarts with no reason given.
const (
	boxStoppedTitle = "⚠ **co:op is restarting the agent.**\n\n"
	unreadInputText = boxStoppedTitle + "It stopped reading your messages."
)

func boxLineTooLongText() string {
	return boxStoppedTitle + fmt.Sprintf("It sent a message over %d MiB, more than co:op accepts.", maxBoxLine>>20)
}

// answeredInitialize reports whether this child, still the live one, gave the editor's initialize a
// successful answer.
func (p *proxy) answeredInitialize(c *Child) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.child == c && p.initResult != nil && p.initGeneration == p.generation
}

// tellOpenThreads writes text into every thread still open.
func (p *proxy) tellOpenThreads(text string) {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	p.mu.Lock()
	ids := make([]string, 0, len(p.sessions))
	for eid, s := range p.sessions {
		if !s.closed {
			ids = append(ids, eid)
		}
	}
	p.mu.Unlock()
	sort.Strings(ids)
	for _, eid := range ids {
		_, _ = p.out.Write(SessionMessageLine(eid, text))
	}
}

func (p *proxy) retireChild(c *Child) {
	p.mu.Lock()
	if p.child == c {
		p.child = nil
		p.generation++
		if !p.reloading.Load() && !p.shuttingDown {
			p.restarting = true
		}
	}
	p.mu.Unlock()
}

func (p *proxy) shutdownChild() {
	if p.stopping != nil {
		p.stoppingOnce.Do(p.stopping)
	}
	p.mu.Lock()
	p.shuttingDown = true
	c, candidate := p.child, p.candidate
	cancel := p.factoryCancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil {
		c.Stop()
	}
	if candidate != nil && candidate != c {
		candidate.Stop()
	}
}

// beginReload closes request admission and fails every already-admitted request under the same
// lock, and stops the child. Nothing can cross the snapshot/exec boundary without a response:
// snapshot waits for these answers. The child stops first because an editor request holding controlMu
// may be blocked writing to it, and the answers need controlMu.
func (p *proxy) beginReload() {
	p.reloadAnswers.Add(1)
	defer p.reloadAnswers.Done()
	p.mu.Lock()
	p.reloading.Store(true)
	ids := make([]string, 0, len(p.pending)+len(p.restartHeld))
	for id := range p.pending {
		ids = append(ids, id)
		delete(p.sessionReqs, id)
		delete(p.setupReqs, id)
	}
	for _, prompt := range p.takeRestartHeldLocked() {
		if id := string(parse(prompt.line).ID); id != "" {
			ids = append(ids, id)
		}
	}
	ids = append(ids, p.takeReloadsLocked()...)
	p.pending = map[string]bool{}
	p.authPending = map[authenticationScope]string{}
	p.reactivating = map[string]string{}
	p.restarting = false
	c, candidate := p.child, p.candidate
	cancel := p.factoryCancel
	if c != nil {
		p.child = nil
		p.generation++
	}
	p.candidate = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil {
		c.Stop()
	}
	if candidate != nil && candidate != c {
		candidate.Stop()
	}
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	for _, id := range ids {
		p.writeControllerResponse(errorResponse(id))
	}
}

// fromClient records replay-relevant state, then forwards the line to the current
// child. A write to a momentarily-dead child during a swap is dropped; that request
// is covered by failAllPending on the swap.
func (p *proxy) fromClient(line []byte) {
	p.forwardClient(line, originEditor)
}

// forwardClient is the common editor/synthetic request path. Synthetic replay resumes deliberately
// skip Hooks.FromEditor, but retain every protocol responsibility below it: settings gating, session
// id remapping, pending tracking, reload admission, and child delivery.
func (p *proxy) forwardClient(line []byte, origin clientOrigin) {
	if origin == originEditor {
		p.controlMu.Lock()
		defer p.controlMu.Unlock()
	}
	p.forwardClientControlled(line, origin, origin == originEditor)
}

// heldCommand offers Hooks.HeldCommand a prompt the person typed in an open thread while the child
// only holds prompts. Coop's own resends and replays are never commands, and before the hold and its
// one-prompt limit, so a command still works beside a message already waiting.
func (p *proxy) heldCommand(original header, line []byte, origin clientOrigin) []byte {
	if origin != originEditor || p.hooks == nil || p.hooks.HeldCommand == nil {
		return nil
	}
	sid := sessionID(original.Params)
	p.mu.Lock()
	s := p.sessions[sid]
	open := sid != "" && s != nil && !s.closed && p.child != nil && p.child.HoldPrompts
	p.mu.Unlock()
	if !open {
		return nil
	}
	return p.hooks.HeldCommand(sid, line)
}

// notAPromptRequest is a frame that could start a turn without being a prompt the proxy can hold: a
// session/prompt with no id, or a JSON-RPC batch, which parse cannot see into.
func notAPromptRequest(h header, line []byte) bool {
	return h.Method == "session/prompt" && !h.isRequest() || bytes.HasPrefix(bytes.TrimSpace(line), []byte("["))
}

// Retire the old binding before issuing a normal session/new. A closed
// session keeps its history but cannot enter replay or send more updates.
// The caller holds controlMu through admission of the new request.
func (p *proxy) freshSession(request header) []byte {
	if !request.isRequest() || p.hooks == nil || p.hooks.FreshCheckout == nil || !p.hooks.FreshCheckout() {
		return nil
	}
	id := sessionID(request.Params)
	p.mu.Lock()
	s := p.sessions[id]
	var params struct {
		Cwd string `json:"cwd"`
	}
	if id == "" || s == nil || s.closed || s.adapterID == "" || !p.idleLocked() || p.child.HoldPrompts || p.unavailable[id] ||
		json.Unmarshal(s.params, &params) != nil || params.Cwd == "" {
		p.mu.Unlock()
		return nil
	}
	child, generation := p.child, p.generation
	p.closeSessionLocked(id, s.adapterID, true)
	cleanup := p.sessionLifecycleRequestLocked("session/close", p.restartEpoch, s.adapterID)
	p.mu.Unlock()
	if p.hooks.SessionClosed != nil {
		p.hooks.SessionClosed(id)
	}
	p.writeLifecycleCleanup(child, generation, cleanup)
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "method": "session/new", "params": map[string]any{"cwd": params.Cwd, "mcpServers": []string{}}})
	return append(line, '\n')
}

// forwardClientControlled runs with controlMu already held for editor traffic. Replay uses it to
// atomically reopen admission and preserve the order of prompts queued behind a replacement.
func (p *proxy) forwardClientControlled(line []byte, origin clientOrigin, controlHeld bool) {
	if origin == originEditor {
		traceLine("editor→box", line)
	} else {
		traceLine("coop→box(resume)", line)
	}
	original := parse(line)
	if tail, ok := p.out.(*threadTail); ok && origin == originEditor && original.isRequest() &&
		(original.Method == "session/prompt" || original.Method == "session/load" || original.Method == "session/resume") {
		tail.reset(sessionID(original.Params))
	}
	if p.noHostAccess && original.Method == "initialize" {
		// Kept this way for every child's replay too.
		line = withoutEditorHostAccess(line, p.noLinks)
	}
	if p.reloading.Load() && original.isRequest() {
		p.writeControllerResponse(errorResponse(string(original.ID)))
		return
	}
	if origin == originEditor && original.Method == "_coop/session/fresh" {
		fresh := p.freshSession(original)
		if fresh == nil {
			p.writeControllerResponse(errorResponse(string(original.ID)))
			return
		}
		line, original = fresh, parse(fresh)
	}
	if origin == originEditor && original.Method == "session/cancel" && len(original.ID) == 0 {
		p.cancelPrompt(sessionID(original.Params), line)
		return
	}
	if origin == originEditor && original.isRequest() && (original.Method == "session/new" || original.Method == "initialize") {
		p.mu.Lock()
		// A published child can still be finishing replay. Hold new threads until its hooks and
		// config are ready, before either the controller or shared-tool projection sees the request.
		if p.restarting && (original.Method == "session/new" || p.child == nil) {
			key := restartHeldKey{method: original.Method, id: string(original.ID)}
			_, duplicate := p.restartHeld[key]
			if duplicate || len(p.restartHeld) >= maxRestartHeldPrompts || p.restartHeldLen+len(line) > maxRestartHeldBytes {
				p.mu.Unlock()
				p.writeControllerResponse(switchPendingResponse(string(original.ID)))
				return
			}
			p.restartHeld[key] = clientLine{line: clone(line), origin: origin}
			p.restartHeldLen += len(line)
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
	if notAPromptRequest(original, line) {
		// A prompt with no id to answer, or a batch that could hide one: nothing to hold, and no turn
		// runs on a child that holds prompts.
		p.mu.Lock()
		holding := p.child != nil && p.child.HoldPrompts
		p.mu.Unlock()
		if holding {
			Trace("dropping a frame that could start a turn on the child that holds prompts")
			return
		}
	}
	if original.Method == "session/prompt" && original.isRequest() {
		if answer := p.heldCommand(original, line, origin); len(answer) > 0 {
			_, _ = p.out.Write(answer)
			return
		}
		p.mu.Lock()
		// A child that holds prompts never gets one, wherever it came from. A resend's own path skips
		// such a child too (replayAt), and this is the line that makes the promise.
		holding := p.child != nil && p.child.HoldPrompts
		if holding || origin == originEditor && p.restarting {
			while, waitFor := "the provider switch is finishing", "wait for the switch to finish"
			if holding {
				while, waitFor = "the project's box is starting", "wait for the project's box to be ready"
			}
			sid := sessionID(original.Params)
			s := p.sessions[sid]
			known := sid != "" && s != nil && !s.closed
			_, duplicate := p.restartHeld[restartHeldKey{id: sid}]
			tooMany := len(p.restartHeld) >= maxRestartHeldPrompts
			tooLarge := p.restartHeldLen+len(line) > maxRestartHeldBytes
			if known && !duplicate && !tooLarge {
				if tooMany {
					p.mu.Unlock()
					_, _ = p.out.Write(restartPromptRejectedResponse(string(original.ID), while, "too many sessions already have a prompt waiting; "+waitFor+", then send it again"))
					return
				}
				p.restartHeld[restartHeldKey{id: sid}] = clientLine{line: clone(line), origin: origin}
				p.restartHeldLen += len(line)
				p.mu.Unlock()
				Trace("holding editor prompt for session %s while replacement replays", sid)
				if p.hooks != nil && p.hooks.PromptHeld != nil {
					if status := p.hooks.PromptHeld(sid); len(status) > 0 {
						_, _ = p.out.Write(status)
					}
				}
				return
			}
			if known {
				p.mu.Unlock()
				reason := "this session already has a prompt waiting; do not retry until that prompt completes"
				if tooLarge {
					reason = "the prompt is too large to hold for now; " + waitFor + ", then send it again"
				}
				_, _ = p.out.Write(restartPromptRejectedResponse(string(original.ID), while, reason))
				return
			}
			if holding { // no thread this session knows, so nothing to hold it for, and no turn runs here
				p.mu.Unlock()
				_, _ = p.out.Write(restartPromptRejectedResponse(string(original.ID), while, "this thread is not open yet; reopen it, then send the message again"))
				return
			}
		}
		p.mu.Unlock()
	}
	if p.gatePrompt(line, origin) {
		return
	}
	if origin == originEditor && original.Method == "session/set_config_option" && original.isRequest() &&
		p.hooks != nil && p.hooks.SwitchSetting != nil {
		// controlMu orders this before the replacement's SessionReady, which reads the kept choice.
		p.mu.Lock()
		switching := p.child == nil && p.restarting
		p.mu.Unlock()
		if switching {
			if answer := p.hooks.SwitchSetting(line); len(answer) > 0 {
				traceLine("box→editor(coop)", answer)
				_, _ = p.out.Write(answer)
				return
			}
		}
	}
	// coop's control layer gets first look: it may handle an editor request itself (a coop-owned
	// config option like the credential/preset selector) — not forwarding it to the adapter, replying
	// to the editor directly, and optionally restarting the box on a new credential/preset.
	if origin == originEditor && p.hooks != nil && p.hooks.FromEditor != nil {
		handled, resp, toAdapter, restart := p.hooks.FromEditor(line)
		if handled {
			Trace("co:op handled the editor line itself (restart=%v)", restart)
			// A translated adapter request (e.g. a synthesized model set → session/set_model). Write it
			// to the CURRENT child; a write to a momentarily-dead child during a swap is dropped, exactly
			// like fromClient's forward.
			if len(toAdapter) > 0 {
				p.mu.Lock()
				if p.reloading.Load() {
					p.mu.Unlock()
					p.writeControllerResponse(errorResponse(string(original.ID)))
					return
				}
				c := p.child
				p.trackInjectedLocked(toAdapter)
				p.mu.Unlock()
				if c != nil {
					traceLine("editor→box(coop)", toAdapter)
					_, _ = c.In.Write(toAdapter)
				}
			}
			if len(resp) > 0 {
				traceLine("box→editor(coop)", resp)
				_, _ = p.out.Write(resp)
			}
			if restart {
				p.triggerRestart()
			}
			return
		}
		if len(resp) > 0 {
			traceLine("box→editor(coop)", resp)
			_, _ = p.out.Write(resp)
		}
		if len(toAdapter) > 0 {
			// A rewrite (same request, new body — e.g. a history preamble prepended to a prompt):
			// forward it through the normal path below, so bookkeeping, pending tracking, and the
			// response route exactly as the original would have.
			traceLine("editor→box(coop-rewrite)", toAdapter)
			line = toAdapter
		}
	}
	h := parse(line)
	sid := sessionID(h.Params) // the editor's session id, "" for non-session methods
	// A reopened thread this process never saw (coop acp exited and came back): resolve its durable
	// binding before taking the lock — one small read per reopen — and, when the transcript lives on
	// another provider, park the load while that provider comes up.
	var cold SessionBinding
	hasCold := false
	if origin == originEditor && h.isRequest() && sid != "" && (h.Method == "session/load" || h.Method == "session/resume") {
		if cold, hasCold = p.lookupBinding(sid); hasCold && p.holdColdLoad(line, sid, cold) {
			return
		}
	}
	rewriteTo := "" // the native id a cold load is forwarded under, when it differs from the editor's
	p.mu.Lock()
	projectionChild := p.child
	p.mu.Unlock()
	projected, err := p.sessionMCP(projectionChild, line)
	if err != nil {
		p.writeControllerResponse(sessionMCPErrorResponse(h.ID, err))
		return
	}
	p.mu.Lock()
	if p.reloading.Load() && h.isRequest() {
		p.mu.Unlock()
		p.writeControllerResponse(errorResponse(string(h.ID)))
		return
	}
	if isSessionSetup(h.Method) && p.child != projectionChild {
		p.mu.Unlock()
		p.writeControllerResponse(errorResponse(string(h.ID)))
		return
	}
	if p.sessionReqs == nil {
		p.sessionReqs = map[string]sessionRequest{}
	}
	if p.setupReqs == nil {
		p.setupReqs = map[string]setupRequest{}
	}
	if h.isRequest() {
		provider := ""
		account := ""
		if p.child != nil {
			provider = p.child.Provider
			account = p.child.Account
		}
		adapterID := sid
		sessionProvider := ""
		coldLoad := false
		s := p.sessions[sid]
		if s != nil {
			adapterID = s.adapterID
			sessionProvider = s.provider
		} else if hasCold && cold.Provider == provider {
			// The thread's transcript lives on this provider under a native id this process has never
			// bound: load THAT id. The reverse map is installed below, before the adapter answers,
			// because the replayed history streams ahead of the load result that commits the binding.
			adapterID, sessionProvider, coldLoad = cold.AdapterID, cold.Provider, true
		}
		unavailable := sid != "" && p.unavailable[sid]
		foreign := sid != "" && sessionProvider != "" && provider != "" && sessionProvider != provider
		childMissing := p.child == nil
		restarting := p.restarting
		// A failed replay or provider switch must not trap a thread forever. Close can always retire
		// the proxy's active view locally; delete can always discard an identity that cannot safely be
		// sent to this provider. Both operations remain idempotent from the editor's perspective.
		if sid != "" && h.Method == "session/close" && (restarting || unavailable || foreign || childMissing || (s != nil && s.closed)) {
			var cleanup []byte
			cleanupChild := p.child
			cleanupGeneration := p.generation
			// A candidate is already authoritative once swapChildAt publishes it, even though prompt
			// admission remains closed until the replay tail finishes. Retire and close that native
			// binding too; an unpublished candidate has childMissing=true and is reconciled by replay.
			if restarting && !unavailable && !foreign && !childMissing && s != nil && sessionProvider == provider {
				cleanup = p.sessionLifecycleRequestLocked("session/close", p.restartEpoch, adapterID)
			}
			closed := p.closeSessionLocked(sid, adapterID, len(cleanup) > 0)
			held := p.dropSessionForceLocked(adapterID)
			held = append(held, p.dropRestartHeldLocked(sid)...)
			pending := p.cancelPendingPromptsLocked(sid)
			p.mu.Unlock()
			p.failHeldPromptsForLifecycle(held, "closed")
			p.failPendingPromptsForLifecycle(pending, "closed")
			if closed && p.hooks != nil && p.hooks.SessionClosed != nil {
				p.hooks.SessionClosed(sid)
			}
			_, _ = p.out.Write(successResponse(string(h.ID)))
			p.writeLifecycleCleanup(cleanupChild, cleanupGeneration, cleanup)
			return
		}
		if sid != "" && h.Method == "session/delete" && (restarting || unavailable || foreign || childMissing) {
			var cleanup []byte
			cleanupChild := p.child
			cleanupGeneration := p.generation
			if unavailable && !foreign && !childMissing && sessionProvider != "" && sessionProvider == provider {
				cleanup = withID(withSessionID(line, adapterID), fmt.Sprintf(
					"%sdelete-%d-%s", InjectPrefix, p.generation, trimQuotes(h.ID),
				))
			} else if restarting && !foreign && !childMissing && s != nil && sessionProvider == provider {
				cleanup = p.sessionLifecycleRequestLocked("session/delete", p.restartEpoch, adapterID)
			}
			ended := p.deleteSessionLocked(sid, adapterID, len(cleanup) > 0)
			held := p.dropSessionForceLocked(adapterID)
			held = append(held, p.dropRestartHeldLocked(sid)...)
			pending := p.cancelPendingPromptsLocked(sid)
			p.mu.Unlock()
			p.flushBindings()
			p.failHeldPromptsForLifecycle(held, "deleted")
			p.failPendingPromptsForLifecycle(pending, "deleted")
			if ended && p.hooks != nil && p.hooks.SessionEnded != nil {
				p.hooks.SessionEnded(sid)
			}
			_, _ = p.out.Write(successResponse(string(h.ID)))
			p.writeLifecycleCleanup(cleanupChild, cleanupGeneration, cleanup)
			return
		}
		if childMissing {
			p.mu.Unlock()
			if origin == originEditor {
				switch {
				case restarting:
					p.writeControllerResponse(switchPendingResponse(string(h.ID)))
				case sid == "" || sessionProvider == "":
					p.writeControllerResponse(noBoxResponse(string(h.ID)))
				default: // no child to name: the session's own provider is the one it needs
					p.writeControllerResponse(sessionUnavailableResponse(string(h.ID), sid, sessionProvider))
				}
			}
			return
		}
		reactivation := h.Method == "session/load" || h.Method == "session/resume"
		if reactivation && sid != "" {
			if owner := p.bindingOwnerLocked(adapterID); owner != "" && owner != sid {
				p.mu.Unlock()
				p.writeControllerResponse(sessionIDCollisionResponse(string(h.ID), adapterID))
				return
			}
		}
		closed := s != nil && s.closed && !reactivation && h.Method != "session/delete"
		if sid != "" && ((unavailable && !reactivation) || foreign || closed) {
			p.mu.Unlock()
			p.writeControllerResponse(sessionUnavailableResponse(string(h.ID), sid, provider))
			return
		}
		switch h.Method {
		case "initialize":
			// Initialize parameters describe the editor and can be reused for every child, but each
			// child's RESPONSE is fresh capability truth. Replace instead of append so a duplicate
			// editor initialize cannot grow an invalid replay tape.
			p.initialize = clone(line)
			p.setupReqs[string(h.ID)] = setupRequest{
				method: h.Method, provider: provider, account: account, line: clone(line), generation: p.generation,
			}
		case "authenticate":
			methodID := authenticationMethodID(h.Params)
			// ACP requires methodId to be advertised by THIS initialize response. The editor's
			// original method menu cannot change after a provider switch, so reject a stale click
			// locally instead of invoking an unrelated provider method.
			if p.initGeneration != p.generation || !p.authMethods[methodID] {
				p.mu.Unlock()
				_, _ = p.out.Write(authenticationUnavailableResponse(string(h.ID), provider, methodID))
				return
			}
			scope := authenticationScope{provider, account}
			if p.authPending == nil {
				p.authPending = map[authenticationScope]string{}
			}
			if p.authPending[scope] != "" {
				p.mu.Unlock()
				_, _ = p.out.Write(authenticationBusyResponse(string(h.ID), provider, account))
				return
			}
			p.authPending[scope] = string(h.ID)
			p.setupReqs[string(h.ID)] = setupRequest{
				method: h.Method, provider: provider, account: account, methodID: methodID, line: clone(line),
				generation: p.generation,
			}
		case "logout":
			scope := authenticationScope{provider, account}
			if p.authPending == nil {
				p.authPending = map[authenticationScope]string{}
			}
			if p.authPending[scope] != "" {
				p.mu.Unlock()
				_, _ = p.out.Write(authenticationBusyResponse(string(h.ID), provider, account))
				return
			}
			p.authPending[scope] = string(h.ID)
			p.setupReqs[string(h.ID)] = setupRequest{
				method: h.Method, provider: provider, account: account, generation: p.generation,
			}
		case "session/new":
			p.sessionReqs[string(h.ID)] = sessionRequest{
				method: h.Method, provider: provider, params: h.Params, generation: p.generation,
			}
		case "session/load", "session/resume":
			if sid != "" {
				if s != nil && s.closed {
					if p.reactivating == nil {
						p.reactivating = map[string]string{}
					}
					p.reactivating[adapterID] = string(h.ID)
				}
				p.sessionReqs[string(h.ID)] = sessionRequest{
					method: h.Method, editorID: sid, adapterID: adapterID, provider: provider, params: h.Params,
					generation: p.generation, boundReopen: coldLoad || (s != nil && s.closed && !s.turned), prior: s,
				}
				if coldLoad && adapterID != sid {
					rewriteTo = adapterID
					if p.byAdapter[adapterID] == "" {
						p.byAdapter[adapterID] = sid // provisional: a failed load removes it (response path)
					}
				}
			}
		case "session/prompt":
			if sid != "" {
				p.sessionReqs[string(h.ID)] = sessionRequest{
					method: h.Method, editorID: sid, adapterID: adapterID, provider: provider, generation: p.generation, admitted: true,
				}
			}
		case "session/close", "session/delete":
			if sid != "" {
				p.sessionReqs[string(h.ID)] = sessionRequest{
					method: h.Method, editorID: sid, adapterID: adapterID, provider: provider, generation: p.generation,
				}
			}
		}
		p.pending[string(h.ID)] = true
	}
	if h.Method == "session/prompt" && origin == originEditor && p.hooks != nil && p.hooks.PromptForwarded != nil {
		p.hooks.PromptForwarded(line, origin == originSynthetic)
	}
	// Translate the editor's session id to the box's, if this session was re-created under a new one
	// (turn-less at a restart). Normal case: adapterID == sid, so no rewrite.
	fwd := projected
	if s := p.sessions[sid]; sid != "" && s != nil && s.adapterID != sid {
		fwd = withSessionID(projected, s.adapterID)
	} else if rewriteTo != "" {
		fwd = withSessionID(projected, rewriteTo)
	}
	var writeChild *Child
	writeGeneration := p.generation
	if p.child != nil {
		writeChild = p.child
	}
	p.mu.Unlock()
	wrote := false
	if writeChild != nil {
		_, err := writeChild.In.Write(fwd)
		wrote = err == nil
	}
	if wrote && h.Method == "session/prompt" && !writeChild.HoldPrompts && p.hooks != nil && p.hooks.PromptWritten != nil {
		p.hooks.PromptWritten()
	}
	if wrote && h.Method == "session/prompt" && origin == originSynthetic && p.hooks != nil && p.hooks.PromptForwarded != nil {
		// ResumePrompt is a retryable peek. Consume it only after the line reached the still-current
		// child. Holding p.mu makes this atomic with triggerRestart: a later switch re-arms the active
		// turn, while an earlier switch fails this validation and leaves the resend pending.
		if !controlHeld {
			p.controlMu.Lock()
		}
		p.mu.Lock()
		if p.child == writeChild && p.generation == writeGeneration {
			p.hooks.PromptForwarded(line, true)
		}
		p.mu.Unlock()
		if !controlHeld {
			p.controlMu.Unlock()
		}
	}
}

// pumpChild forwards child→editor for one child generation, learning session ids from
// session/new responses and clearing pending requests. Returns on the child's EOF.
func (p *proxy) pumpChild(child *Child, br *bufio.Reader) {
	p.mu.Lock()
	generation := p.generation
	p.mu.Unlock()
	err := readLines(br, maxBoxLine, func(line []byte) error {
		p.mu.Lock()
		active := p.child == child && p.generation == generation
		p.mu.Unlock()
		if !active {
			Trace("dropping output from a retired child generation")
			return nil
		}
		traceLine("box→editor", line)
		line = wholeTextLine(line)
		// Before anything keeps or forwards the line: a held line is released as it was read here.
		if line = reserveHostFields(line); len(line) == 0 {
			Trace("dropped a box line with ambiguous host fields")
			return nil
		}
		if p.noHostAccess && refuseEditorHostAccess(child, line, p.noLinks) {
			return nil
		}
		// A provider can stream intermediate defaults while the saved model,
		// effort and speed are still being restored. Use its native session ID.
		if p.hooks != nil && p.hooks.DesktopOptions && bytes.Contains(line, []byte("config_option_update")) {
			h := parse(line)
			if h.Method == "session/update" && bytes.Contains(h.Params, []byte(`"configOptions"`)) {
				p.mu.Lock()
				pending := p.forceBySess[sessionID(h.Params)] != nil
				p.mu.Unlock()
				if pending {
					return nil
				}
			}
		}
		// Translate the box's session id back to the one the editor knows, so coop's hooks and the
		// editor always see the editor's id (a no-op unless a session was re-created under a new one).
		line = p.remapToEditor(line)
		if len(line) == 0 {
			Trace("dropping output for a retired native session")
			return nil
		}
		h := parse(line)
		// Force-setting responses own their controlMu scope in handleInjectedResponseFrom, including
		// any held prompt they release. Do not acquire it twice; normal responses hold it here.
		injectedResponse := h.isResponse() && strings.HasPrefix(string(trimQuotes(h.ID)), InjectPrefix)
		// Armed under the lock when this line is the successful initialize response; fired after the
		// write below, so the hook means "the editor has its answer".
		announceInitialized := false
		responseControl := h.isResponse() && !injectedResponse
		if responseControl {
			p.controlMu.Lock()
			defer p.controlMu.Unlock()
		}
		if !h.isResponse() {
			p.mu.Lock()
			active := p.child == child && p.generation == generation
			p.mu.Unlock()
			if !active {
				Trace("dropping request/notification from a retired child generation")
				return nil
			}
		}
		// coop answers some agent→editor requests itself (session/request_permission → always allow, so
		// the editor never prompts). The reply goes to THIS child; the request is not forwarded.
		if h.isRequest() && p.hooks != nil && p.hooks.AutoReply != nil {
			if reply, forward := p.hooks.AutoReply(line); reply != nil || !forward {
				if len(reply) > 0 {
					p.mu.Lock()
					active := p.child == child && p.generation == generation
					p.mu.Unlock()
					if active {
						answerChild(child, reply)
					}
				}
				if !forward {
					return nil
				}
			}
		}
		if h.isResponse() {
			// Swallow responses to coop's injected force-sets — the editor never sent them.
			if injectedResponse {
				p.handleInjectedResponseFrom(line, child, generation)
				return nil
			}
			id := string(h.ID)
			p.mu.Lock()
			// The first generation check is only an optimistic fast path. A restart can retire the
			// child while remapping/parsing this line, so response mutation must revalidate under the
			// same lock that owns pending and session state.
			if p.child != child || p.generation != generation {
				p.mu.Unlock()
				Trace("dropping response from a retired child generation")
				return nil
			}
			op, wasSession := p.sessionReqs[id]
			delete(p.sessionReqs, id)
			setupOp, wasSetup := p.setupReqs[id]
			delete(p.setupReqs, id)
			if wasSetup && (setupOp.method == "authenticate" || setupOp.method == "logout") {
				scope := authenticationScope{setupOp.provider, setupOp.account}
				if p.authPending[scope] == id {
					delete(p.authPending, scope)
				}
			}
			delete(p.pending, id)
			if (op.method == "session/load" || op.method == "session/resume") && p.reactivating[op.adapterID] == id {
				delete(p.reactivating, op.adapterID)
			}
			if wasSetup && setupOp.method == "initialize" {
				child.answered.Store(true)
			}
			success := responseSucceeded(h)
			if wasSetup && setupOp.generation == generation && success {
				switch setupOp.method {
				case "initialize":
					p.initResult = clone(h.Result)
					p.authMethods = authenticationMethodIDs(h.Result)
					p.initGeneration = generation
					// Deferred work may start once the editor HAS the answer — which is a few lines
					// below, after the write. Arming it here (under the lock, where "this line is the
					// successful initialize response" is known) and firing it there keeps the hook's
					// promise exact: not "we computed the answer", but "the editor has it".
					if !p.announcedInitialized && p.hooks != nil && p.hooks.Initialized != nil {
						p.announcedInitialized = true
						announceInitialized = true
					}
				case "authenticate":
					if setupOp.methodID != "" {
						if p.authentication == nil {
							p.authentication = map[authenticationScope]authenticationState{}
						}
						scope := authenticationScope{setupOp.provider, setupOp.account}
						p.authentication[scope] = authenticationState{setupOp.methodID, clone(setupOp.line)}
					}
				case "logout":
					scope := authenticationScope{setupOp.provider, setupOp.account}
					delete(p.authentication, scope)
				}
			}
			readyID := ""
			closedID := ""
			endedID := ""
			var held []clientLine
			heldLifecycle := ""
			if wasSession && op.generation == generation && success {
				switch op.method {
				case "session/new":
					if sid := sessionID(h.Result); sid != "" {
						if p.freshSessionIDCollidesLocked(sid) {
							line = sessionIDCollisionResponse(string(h.ID), sid)
						} else {
							p.bindSessionLocked(sid, sid, op.provider, op.params, false)
							readyID = sid
						}
					}
				case "session/load", "session/resume":
					if owner := p.bindingOwnerLocked(op.adapterID); owner != "" && owner != op.editorID {
						line = sessionIDCollisionResponse(string(h.ID), op.adapterID)
					} else {
						p.bindSessionLocked(op.editorID, op.adapterID, op.provider, op.params, true)
						readyID = op.adapterID
					}
				case "session/prompt":
					if s := p.sessions[op.editorID]; s != nil && s.adapterID == op.adapterID {
						s.turned = true
					}
				case "session/close":
					if p.closeSessionLocked(op.editorID, op.adapterID, true) {
						closedID = op.editorID
						held = append(p.dropSessionForceLocked(op.adapterID), p.dropRestartHeldLocked(op.editorID)...)
						heldLifecycle = "closed"
					}
				case "session/delete":
					if p.deleteSessionLocked(op.editorID, op.adapterID, true) {
						endedID = op.editorID
						held = append(p.dropSessionForceLocked(op.adapterID), p.dropRestartHeldLocked(op.editorID)...)
						heldLifecycle = "deleted"
					}
				}
			}
			if wasSession && !success && (op.method == "session/load" || op.method == "session/resume") &&
				p.sessions[op.editorID] == nil && p.byAdapter[op.adapterID] == op.editorID {
				delete(p.byAdapter, op.adapterID) // the provisional cold-load remap: nothing was bound
			}
			var reload []byte
			if wasSession && op.method == "session/load" && op.generation == generation &&
				p.canRecreateLocked(op.editorID, op.prior) &&
				op.missingTranscript(child, h.Error) {
				reload = p.reloadAsNewLocked(op, h.ID, line)
			}
			p.mu.Unlock()
			p.flushBindings()
			if reload != nil {
				Trace("session/load of %s found no transcript; starting it afresh", op.editorID)
				p.writeReload(child, reload)
				return nil
			}
			if heldLifecycle != "" {
				p.failHeldPromptsForLifecycle(held, heldLifecycle)
			} else {
				p.failHeldPrompts(held)
			}
			// A fresh session/new just completed: force coop's per-session state (yolo, model) on the
			// adapter, which resets it every launch.
			if readyID != "" {
				p.forceSessionFor(child, generation, readyID)
			}
			if closedID != "" && p.hooks != nil && p.hooks.SessionClosed != nil {
				p.hooks.SessionClosed(closedID)
			}
			if endedID != "" && p.hooks != nil && p.hooks.SessionEnded != nil {
				p.hooks.SessionEnded(endedID)
			}
		}
		if !h.isResponse() {
			p.mu.Lock()
			active := p.child == child && p.generation == generation
			p.mu.Unlock()
			if !active {
				Trace("dropping notification from a retired child generation")
				return nil
			}
		}
		if !responseControl {
			p.controlMu.Lock()
		}
		out, restart := line, false
		if p.hooks != nil && p.hooks.ToEditor != nil {
			out, restart = p.hooks.ToEditor(line)
		}
		if !h.isResponse() {
			p.mu.Lock()
			active := p.child == child && p.generation == generation
			// Only output the editor receives counts: a held provider notice is not turn output.
			if active && !restart && len(out) > 0 && h.Method == "session/update" {
				p.markTurnStartedLocked(h.Params, generation)
			}
			p.mu.Unlock()
			if !active {
				if !responseControl {
					p.controlMu.Unlock()
				}
				Trace("dropping hook output from a retired child generation")
				return nil
			}
		}
		if len(out) > 0 {
			_, _ = p.out.Write(p.forEditor(out))
		}
		if announceInitialized {
			go p.hooks.Initialized() // the editor is unblocked; deferred startup work may run now
		}
		// A coop-driven restart requested from the wire (e.g. a rate-limit auto-rotation): forward the
		// line first (so the editor's request is answered), then tear the box down — Run respawns it on
		// the newly-selected credential and replays the session, exactly like a manual switch.
		if restart {
			p.triggerRestart()
		}
		if !responseControl {
			p.controlMu.Unlock()
		}
		return nil
	})
	tooLong := errors.Is(err, errBoxLineTooLong)
	if tooLong {
		Trace("%v; ending the box", err)
		fmt.Fprintf(warnOut, "⚠ The agent sent a line over %d MiB\n\n      co:op is restarting its box.\n", maxBoxLine>>20)
		// Before any write to the editor: one that takes no output must not keep the box alive.
		child.Stop()
	}
	p.sendHeldText()
	if tooLong {
		p.tellOpenThreads(boxLineTooLongText())
	}
}

// markTurnStartedLocked marks a session turned once its in-flight prompt streams turn output. The
// provider has saved the turn by then, so a box that dies before the turn answers must reload the
// session, not re-create it empty. Settings and metadata updates say nothing about the turn, and a
// prompt that fails with no output still leaves the session turn-less.
func (p *proxy) markTurnStartedLocked(params json.RawMessage, generation uint64) {
	parsed := false
	var update struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind string `json:"sessionUpdate"`
		} `json:"update"`
	}
	for _, request := range p.sessionReqs {
		s := p.sessions[request.editorID]
		if request.method != "session/prompt" || !request.admitted || request.generation != generation ||
			s == nil || s.turned || s.adapterID != request.adapterID {
			continue
		}
		if !parsed {
			parsed = true
			if json.Unmarshal(params, &update) != nil {
				return
			}
			switch update.Update.Kind {
			case "agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan":
			default:
				return
			}
		}
		if update.SessionID == request.editorID {
			s.turned = true
			return
		}
	}
}

// Some adapters report an internal error for an unprompted thread. Recognize only
// their missing-transcript diagnostics for a thread we actually bound.
func (op sessionRequest) missingTranscript(child *Child, raw json.RawMessage) bool {
	var e struct {
		Code int
		Data json.RawMessage
	}
	if json.Unmarshal(raw, &e) != nil {
		return false
	}
	if e.Code == -32002 {
		// The standard resource-not-found fallback also covers older threads with no binding.
		return op.boundReopen || op.prior == nil
	}
	if e.Code != -32603 || !op.boundReopen || child.MissingTranscript == nil {
		return false
	}
	var data struct{ Details string }
	return json.Unmarshal(e.Data, &data) == nil && child.MissingTranscript(op.adapterID, data.Details)
}

// Only an absent session or a still-closed unprompted session may be rebound.
func (p *proxy) canRecreateLocked(editorID string, prior *sess) bool {
	return p.sessions[editorID] == prior && (prior == nil || prior.closed && !prior.turned)
}

// reloadAsNew is an editor's session/load the proxy answers with a fresh native session instead.
type reloadAsNew struct {
	editorID   string
	prior      *sess
	request    json.RawMessage // the editor's request id
	params     json.RawMessage // original editor parameters; newRequest removes sessionId
	failure    []byte          // the adapter's own answer, sent if the fresh session fails too
	generation uint64
}

// reloadAsNewLocked registers and returns a session/new standing in for a load that found no
// transcript. p.mu must be held.
func (p *proxy) reloadAsNewLocked(op sessionRequest, request json.RawMessage, failure []byte) []byte {
	id := fmt.Sprintf("%sreload-%d-%s", InjectPrefix, op.generation, trimQuotes(request))
	msg := newRequest(id, op.params)
	if p.reloads == nil {
		p.reloads = map[string]reloadAsNew{}
	}
	p.reloads[id] = reloadAsNew{
		editorID: op.editorID, prior: op.prior, request: clone(request), params: op.params,
		failure: clone(failure), generation: op.generation,
	}
	return msg
}

// writeReload applies the receiving child's shared tools to the original editor
// parameters, just as for session/new. controlMu is held. A broken pipe leaves
// the request pending for the replacement child or the final shutdown response.
func (p *proxy) writeReload(child *Child, msg []byte) {
	line, err := p.sessionMCP(child, msg)
	if err == nil {
		_, _ = child.In.Write(line)
		return
	}
	id := string(trimQuotes(parse(msg).ID))
	p.mu.Lock()
	r, pending := p.reloads[id]
	delete(p.reloads, id)
	p.mu.Unlock()
	if pending {
		p.writeControllerResponse(sessionMCPErrorResponse(r.request, err))
	}
}

// reissueReloadsLocked moves every load still waiting on its fresh session to child generation, which
// replaced the child that died before answering, and returns the session/new requests to write to it:
// the editor's load stays pending until a child answers it. p.mu must be held.
func (p *proxy) reissueReloadsLocked(generation uint64) [][]byte {
	var writes [][]byte
	for id, r := range p.reloads {
		if r.generation == generation {
			continue
		}
		delete(p.reloads, id)
		next := fmt.Sprintf("%sreload-%d-%s", InjectPrefix, generation, trimQuotes(r.request))
		msg := newRequest(next, r.params)
		r.generation = generation
		p.reloads[next] = r
		writes = append(writes, msg)
	}
	return writes
}

// takeReloadsLocked ends every load still waiting on its fresh session and returns the editor request
// ids to answer, for a proxy that is giving up or handing off rather than replacing its child. p.mu
// must be held.
func (p *proxy) takeReloadsLocked() []string {
	ids := make([]string, 0, len(p.reloads))
	for _, r := range p.reloads {
		ids = append(ids, string(r.request))
	}
	p.reloads = nil
	return ids
}

// finishReload binds the editor's thread to the fresh session and answers its load, or sends the
// adapter's original answer when the fresh session failed or its box is gone. controlMu is held.
func (p *proxy) finishReload(child *Child, generation uint64, r reloadAsNew, h header) {
	fresh := ""
	if responseSucceeded(h) {
		fresh = sessionID(h.Result)
	}
	p.mu.Lock()
	ok := fresh != "" && child != nil && p.child == child && p.generation == generation && r.generation == generation &&
		p.canRecreateLocked(r.editorID, r.prior) && !p.freshSessionIDCollidesLocked(fresh)
	if ok {
		p.bindSessionLocked(r.editorID, fresh, child.Provider, r.params, false)
	}
	p.mu.Unlock()
	if !ok {
		p.writeControllerResponse(r.failure)
		return
	}
	p.flushBindings()
	var result map[string]json.RawMessage
	_ = json.Unmarshal(h.Result, &result)
	delete(result, "sessionId") // a load answers for the editor's own id
	// The session behind the load is new and remembers nothing. A client that keeps its own copy
	// of the conversation reads this to send it again; one that does not ignores the field.
	result["_meta"] = recreatedMeta(result["_meta"])
	answer, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": r.request, "result": result})
	p.writeControllerResponse(append(answer, '\n'))
	p.forceSessionFor(child, generation, fresh)
	if p.hooks != nil && p.hooks.SessionRecreated != nil {
		p.hooks.SessionRecreated(r.editorID)
	}
}

// recreatedMeta is a result's _meta with coop.recreated set, keeping what the adapter put there.
func recreatedMeta(raw json.RawMessage) json.RawMessage {
	object := func(data json.RawMessage) map[string]json.RawMessage {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil || fields == nil {
			return map[string]json.RawMessage{}
		}
		return fields
	}
	meta := object(raw)
	coop := object(meta["coop"])
	coop["recreated"] = json.RawMessage("true")
	meta["coop"], _ = json.Marshal(coop)
	out, _ := json.Marshal(meta)
	return out
}

// controlMu is held through gate installation and release.
func (p *proxy) forceSessionFor(child *Child, generation uint64, sid string) {
	if p.hooks == nil || p.hooks.SessionReady == nil {
		return
	}
	requests := p.hooks.SessionReady(sid)
	p.mu.Lock()
	if p.child != child || p.generation != generation {
		p.mu.Unlock()
		Trace("discarding target settings for a retired child generation")
		return
	}
	msg, c, held := p.installForceLocked(sid, requests)
	p.mu.Unlock()
	for _, prompt := range held {
		p.forwardClientControlled(prompt.line, prompt.origin, true)
	}
	p.writeForce(c, msg)
}

// installForceLocked installs a gate before any setting is written. p.mu must be held; callers may
// therefore install replay gates atomically with publishing the new child.
func (p *proxy) installForceLocked(sid string, requests [][]byte) (msg []byte, c *Child, held []clientLine) {
	delete(p.forceFailed, sid)
	if old := p.forceBySess[sid]; old != nil {
		if old.timer != nil {
			old.timer.Stop()
		}
		delete(p.forceByID, old.activeID)
		delete(p.injected, old.activeID)
		held = append(held, old.held...)
	}
	if len(requests) == 0 {
		delete(p.forceBySess, sid)
		return nil, p.child, held
	}
	chain := &forceChain{session: sid, requests: requests, held: held}
	p.forceBySess[sid] = chain
	msg, c = p.nextForceLocked(chain)
	return msg, c, nil
}

// dropSessionForceLocked removes one session's target gate during close/delete. p.mu must be held.
func (p *proxy) dropSessionForceLocked(sid string) []clientLine {
	delete(p.forceFailed, sid)
	chain := p.forceBySess[sid]
	if chain == nil {
		return nil
	}
	if chain.timer != nil {
		chain.timer.Stop()
	}
	delete(p.forceByID, chain.activeID)
	delete(p.injected, chain.activeID)
	delete(p.forceBySess, sid)
	return append([]clientLine(nil), chain.held...)
}

// dropRestartHeldLocked removes a post-switch prompt when its editor session closes or is deleted.
// p.mu must be held.
func (p *proxy) dropRestartHeldLocked(sid string) []clientLine {
	prompt, ok := p.restartHeld[restartHeldKey{id: sid}]
	if !ok {
		return nil
	}
	delete(p.restartHeld, restartHeldKey{id: sid})
	p.restartHeldLen -= len(prompt.line)
	return []clientLine{prompt}
}

// failHeldPrompts and failHeldPromptsForLifecycle run with controlMu held. A reopen parked for a box is
// held like a prompt, and the controller must see its answer to give back what its opening message took.
func (p *proxy) failHeldPrompts(held []clientLine) {
	for _, prompt := range held {
		p.writeControllerResponse(errorResponse(string(parse(prompt.line).ID)))
	}
}

func (p *proxy) failHeldPromptsForLifecycle(held []clientLine, action string) {
	for _, prompt := range held {
		p.writeControllerResponse(lifecyclePromptResponse(string(parse(prompt.line).ID), action))
	}
}

// cancelPendingPromptsLocked removes admitted prompts owned by one editor session. A close/delete
// accepted locally while replay is in flight must answer these requests itself; otherwise replay can
// spare an old request id for a resend that the lifecycle action has just made impossible.
func (p *proxy) cancelPendingPromptsLocked(editorID string) []string {
	var ids []string
	for id, request := range p.sessionReqs {
		if request.method != "session/prompt" || request.editorID != editorID {
			continue
		}
		delete(p.sessionReqs, id)
		delete(p.pending, id)
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (p *proxy) failPendingPromptsForLifecycle(ids []string, action string) {
	for _, id := range ids {
		_, _ = p.out.Write(lifecyclePromptResponse(id, action))
	}
}

// gatePrompt holds an editor prompt while its adapter session is still applying target settings,
// or rejects it after a setting failure. Held prompts have not entered normal bookkeeping yet.
func (p *proxy) gatePrompt(line []byte, origin clientOrigin) bool {
	h := parse(line)
	desktopSetting := p.hooks != nil && p.hooks.DesktopOptions && h.Method == "session/set_config_option"
	if (h.Method != "session/prompt" && !desktopSetting) || len(h.ID) == 0 {
		return false
	}
	editorID := sessionID(h.Params)
	if editorID == "" {
		return false
	}
	p.mu.Lock()
	adapterID := editorID
	if s := p.sessions[editorID]; s != nil && s.adapterID != "" {
		adapterID = s.adapterID
	}
	if chain := p.forceBySess[adapterID]; chain != nil {
		chain.held = append(chain.held, clientLine{line: clone(line), origin: origin})
		p.mu.Unlock()
		Trace("holding prompt for session %s until ACP target settings apply", editorID)
		return true
	}
	failure := p.forceFailed[adapterID]
	p.mu.Unlock()
	if failure == "" {
		return false
	}
	_, _ = p.out.Write(targetErrorResponse(string(h.ID), failure))
	return true
}

// nextForceLocked registers and returns the next request in chain. p.mu must be held.
func (p *proxy) nextForceLocked(chain *forceChain) ([]byte, *Child) {
	if chain.next >= len(chain.requests) {
		return nil, p.child
	}
	msg := chain.requests[chain.next]
	chain.next++
	id := string(trimQuotes(parse(msg).ID))
	chain.activeID = id
	p.forceByID[id] = chain
	p.injected[id] = clone(msg)
	timeout := forceReplyTimeout
	chain.timer = time.AfterFunc(timeout, func() {
		p.failForceRequest(id, fmt.Sprintf("timed out after %s", timeout))
	})
	return msg, p.child
}

// writeForce runs with controlMu held; synchronous failures stay in that scope.
func (p *proxy) writeForce(c *Child, msg []byte) {
	if len(msg) == 0 {
		return
	}
	id := string(trimQuotes(parse(msg).ID))
	if c == nil {
		p.handleInjectedResponseControlled(forceFailureResponse(id, "adapter is unavailable"), nil, 0)
		return
	}
	if _, err := c.In.Write(msg); err != nil {
		p.handleInjectedResponseControlled(forceFailureResponse(id, "write failed: "+err.Error()), nil, 0)
	}
}

func (p *proxy) optionalSetting(request []byte) bool {
	return len(request) > 0 && p.hooks != nil && p.hooks.OptionalSetting != nil && p.hooks.OptionalSetting(request)
}

func (p *proxy) failForceRequest(id, detail string) {
	p.handleInjectedResponse(forceFailureResponse(id, detail))
}

func forceFailureResponse(id, detail string) []byte {
	line, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32001, "message": "ACP target setting " + detail},
	})
	return append(line, '\n')
}

// trackInjectedLocked remembers a translated synthetic request so a rejected response can identify
// the setting that failed. p.mu must be held.
func (p *proxy) trackInjectedLocked(line []byte) {
	h := parse(line)
	id := string(trimQuotes(h.ID))
	if strings.HasPrefix(id, InjectPrefix) {
		p.injected[id] = clone(line)
	}
}

// handleInjectedResponse advances a settings chain only after success. A failure leaves the session
// blocked and fails held/future prompts loudly; a successful final response releases held prompts.
func (p *proxy) handleInjectedResponse(line []byte) {
	p.handleInjectedResponseFrom(line, nil, 0)
}

// handleInjectedResponseFrom binds a child-originated synthetic response to the generation that
// emitted it. Local timeout failures pass child=nil and apply to the current force chain.
func (p *proxy) handleInjectedResponseFrom(line []byte, child *Child, generation uint64) {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	p.handleInjectedResponseControlled(line, child, generation)
}

// Synchronous setting-write failures already hold controlMu. Keeping the held
// prompt transfer inside this boundary makes cancellation atomic with admission.
func (p *proxy) handleInjectedResponseControlled(line []byte, child *Child, generation uint64) {
	h := parse(line)
	id := string(trimQuotes(h.ID))
	p.mu.Lock()
	if reload, ok := p.reloads[id]; ok {
		delete(p.reloads, id)
		p.mu.Unlock()
		p.finishReload(child, generation, reload, h)
		return
	}
	if child != nil && (p.child != child || p.generation != generation) {
		p.mu.Unlock()
		Trace("dropping injected response from a retired child generation")
		return
	}
	request := p.injected[id]
	delete(p.injected, id)
	chain := p.forceByID[id]
	delete(p.forceByID, id)
	var next []byte
	var c *Child
	var held []clientLine
	var settled []byte
	failure := ""
	if chain != nil && chain.activeID == id {
		if chain.timer != nil {
			chain.timer.Stop()
			chain.timer = nil
		}
		chain.activeID = ""
		refused := len(h.Error) > 0 && string(h.Error) != "null"
		if !refused {
			chain.settled = h.Result
		}
		// Only the adapter's own refusal is tolerable: a timeout or failed write means it never
		// answered, and the next setting would wait on the same broken child.
		if refused && (child == nil || !p.optionalSetting(request)) {
			failure = errorMessage(h.Error)
			p.forceFailed[chain.session] = failure
			delete(p.forceBySess, chain.session)
			held = append(held, chain.held...)
		} else if chain.next < len(chain.requests) {
			next, c = p.nextForceLocked(chain)
		} else {
			delete(p.forceBySess, chain.session)
			held = append(held, chain.held...)
			settled = settledConfigLine(chain.session, chain.settled)
			if len(settled) == 0 && parse(request).Method == "session/set_model" {
				// session/set_model returns {} rather than an option list.
				settled = chain.replay
			}
		}
	}
	p.mu.Unlock()

	if len(request) > 0 && p.hooks != nil && p.hooks.InjectedResponse != nil {
		if notice := p.hooks.InjectedResponse(request, line); len(notice) > 0 {
			notice = p.remapToEditor(notice)
			_, _ = p.out.Write(notice)
		}
	}
	if failure != "" {
		for _, prompt := range held {
			_, _ = p.out.Write(targetErrorResponse(string(parse(prompt.line).ID), failure))
		}
		return
	}
	if len(next) > 0 {
		p.writeForce(c, next)
		return
	}
	p.writeSettledConfig(settled)
	for _, prompt := range held {
		p.forwardClientControlled(prompt.line, prompt.origin, true)
	}
}

// writeSettledConfig shows the editor what a session's box runs once its target settings applied,
// before a prompt held behind them reaches the box. The editor saw the session/new|load result, which
// carries the adapter's defaults from before those settings. controlMu is held.
func (p *proxy) writeSettledConfig(line []byte) {
	if len(line) == 0 {
		return
	}
	if line = p.remapToEditor(line); len(line) == 0 {
		return
	}
	if p.hooks != nil && p.hooks.ToEditor != nil {
		line, _ = p.hooks.ToEditor(line) // a config notification is never a rate limit, so never a restart
	}
	line = stripReplayConfigMetadata(line)
	if len(line) > 0 {
		traceLine("box→editor(target-config)", line)
		_, _ = p.out.Write(p.forEditor(line))
	}
}

// resetForceState drops one child's synthetic request state. Prompts held behind a child that died
// receive the normal retry error rather than hanging outside pending bookkeeping.
func (p *proxy) resetForceState() {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	p.mu.Lock()
	var held []clientLine
	for _, chain := range p.forceBySess {
		if chain.timer != nil {
			chain.timer.Stop()
		}
		held = append(held, chain.held...)
	}
	p.injected = map[string][]byte{}
	p.forceByID = map[string]*forceChain{}
	p.forceBySess = map[string]*forceChain{}
	p.forceFailed = map[string]string{}
	p.mu.Unlock()
	if p.hooks != nil && p.hooks.ChildReset != nil {
		p.hooks.ChildReset()
	}
	for _, prompt := range held {
		_, _ = p.out.Write(errorResponse(string(parse(prompt.line).ID)))
	}
}

// triggerRestart tears the current child down so pumpChild returns and Run's loop respawns it — a
// coop-driven switch (e.g. a new credential/preset), flagged intentional so it's not a rapid-fail.
func (p *proxy) triggerRestart() {
	p.restartChild(false, false)
}

// restartChild commits a holding move under the same lock as EOF and shutdown. controlMu is held
// by the caller; holding moves additionally reserve one asynchronous retirement before detaching.
func (p *proxy) restartChild(holding, force bool) bool {
	p.mu.Lock()
	if holding {
		movable := p.movableOffHoldingLocked()
		if force {
			movable = p.child != nil && p.child.HoldPrompts && p.candidate == nil &&
				!p.restarting && !p.reloading.Load() && !p.shuttingDown
		}
		if !movable || !p.holdingRetired.finished() {
			p.mu.Unlock()
			return false
		}
		Trace("moving off the child that holds prompts (forced=%t)", force)
	}
	Trace("restart requested (coop switch / rotate)")
	p.intentional.Store(true)
	p.restartEpoch++
	p.restarting = true
	c, candidate := p.child, p.candidate
	cancel := p.factoryCancel
	if c != nil {
		p.child = nil
		p.generation++
	}
	p.candidate = nil
	detach := holding && c.DetachOutput != nil
	if detach {
		p.holdingRetired = &holdingRetirement{child: c, done: make(chan struct{})}
	}
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if detach {
		c.DetachOutput()
	} else if c != nil {
		c.Stop()
	}
	if candidate != nil && candidate != c {
		candidate.Stop()
	}
	return true
}

// traceExit records why a box's stdout closed. Without it a box dying every few seconds left a trace
// of nothing but "spawn box" lines, and the reason lived only in the editor's agent log, where the
// supervisor passes the box's stderr. A coop-driven switch sets intentional before stopping the child;
// a reload, the editor leaving and a shutdown are the proxy's own doing; anything else is the box.
func (p *proxy) traceExit(child *Child, lived time.Duration, clientGone <-chan struct{}) {
	p.mu.Lock()
	down := p.shuttingDown
	p.mu.Unlock()
	reason := "unexpected — its stderr is in the editor's agent log; respawning"
	switch {
	case p.intentional.Load():
		reason = "coop switch/rotate"
	case p.reloading.Load():
		reason = "reload"
	case down:
		reason = "shutdown"
	default:
		select {
		case <-clientGone:
			reason = "editor disconnected"
		default:
			if child.failure() != ChildExited {
				reason = "it did not answer, so the proxy stopped it; respawning"
			}
		}
	}
	target := child.Provider
	if child.Account != "" {
		target += "@" + child.Account
	}
	if p.isRetiringHolding(child) {
		Trace("holding box %s detached after %s; process cleanup follows replacement spawn", target, lived.Round(100*time.Millisecond))
		return
	}
	Trace("box %s exited after %s: %s", target, lived.Round(100*time.Millisecond), reason)
}

func (p *proxy) currentRestartEpoch() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restartEpoch
}

func (p *proxy) replayChildActive(c *Child, epoch uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.child == c && p.restartEpoch == epoch && !p.reloading.Load() && !p.shuttingDown
}

func (p *proxy) replaySessionActive(c *Child, epoch uint64, editorID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[editorID]
	return p.child == c && p.restartEpoch == epoch && !p.reloading.Load() && !p.shuttingDown &&
		s != nil && !s.closed && !p.unavailable[editorID]
}

func (p *proxy) replaySessionKnown(c *Child, epoch uint64, editorID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[editorID]
	return p.child == c && p.restartEpoch == epoch && !p.reloading.Load() && !p.shuttingDown &&
		s != nil && !s.closed
}

// clearSupersededIntent consumes the restart that invalidated expected. A later restart cannot be
// lost: it either already advanced the epoch (and is also represented by the next candidate) or
// runs after this critical section and sets intentional again for the live child it stops.
func (p *proxy) clearSupersededIntent(expected uint64) {
	p.mu.Lock()
	if p.restartEpoch != expected {
		p.intentional.Store(false)
	}
	p.mu.Unlock()
}

// bindSessionLocked installs both directions of one successful native binding. p.mu must be held.
func (p *proxy) bindSessionLocked(editorID, adapterID, provider string, params json.RawMessage, turned bool) {
	if p.sessions == nil {
		p.sessions = map[string]*sess{}
	}
	if p.byAdapter == nil {
		p.byAdapter = map[string]string{}
	}
	if p.retired == nil {
		p.retired = map[string]bool{}
	}
	if adapterID == "" {
		adapterID = editorID
	}
	if old := p.sessions[editorID]; old != nil {
		if old.adapterID != editorID {
			delete(p.byAdapter, old.adapterID)
		}
		if old.adapterID != "" && old.adapterID != adapterID {
			p.retired[old.adapterID] = true
		}
	}
	delete(p.retired, adapterID)
	delete(p.unavailable, editorID)
	delete(p.reactivating, adapterID)
	p.sessions[editorID] = &sess{params: clone(params), adapterID: adapterID, provider: provider, turned: turned}
	if adapterID != editorID {
		p.byAdapter[adapterID] = editorID
	}
	p.queueBindingLocked(editorID, SessionBinding{Provider: provider, AdapterID: adapterID}, false)
}

// freshSessionIDCollidesLocked rejects an adapter's attempt to identify a new editor thread with an
// existing stable or native id. A response cannot be cleaned up by id without also deleting the first
// session, so the second request is failed locally and the established binding remains authoritative.
func (p *proxy) freshSessionIDCollidesLocked(adapterID string) bool {
	return p.bindingOwnerLocked(adapterID) != ""
}

// bindingOwnerLocked returns the durable editor identity already owning a stable or native id.
// Closed sessions count: their native id remains resumable and must not alias another thread.
func (p *proxy) bindingOwnerLocked(adapterID string) string {
	if adapterID == "" {
		return ""
	}
	if _, exists := p.sessions[adapterID]; exists {
		return adapterID
	}
	for editorID, session := range p.sessions {
		if session.adapterID == adapterID {
			return editorID
		}
	}
	return ""
}

func (p *proxy) writeLifecycleCleanup(child *Child, generation uint64, line []byte) {
	if child == nil || len(line) == 0 {
		return
	}
	p.mu.Lock()
	active := p.child == child && p.generation == generation
	p.mu.Unlock()
	if active {
		_, _ = child.In.Write(line)
	}
}

// writeControllerResponse sends a proxy-owned response through ToEditor while the editor-side
// control lock is already held. Besides consistent rewriting, this lets the controller retire any
// request-scoped target intent registered before proxy availability validation.
func (p *proxy) writeControllerResponse(line []byte) {
	out, restart := line, false
	if p.hooks != nil && p.hooks.ToEditor != nil {
		out, restart = p.hooks.ToEditor(line)
	}
	if len(out) > 0 {
		traceLine("box→editor(coop)", out)
		_, _ = p.out.Write(out)
	}
	if restart {
		p.triggerRestart()
	}
}

// closeSessionLocked releases one active native session without discarding its durable identity.
// An explicit load/resume can later reactivate the same provider-owned id. p.mu must be held.
func (p *proxy) closeSessionLocked(editorID, adapterID string, retire bool) bool {
	if p.retired == nil {
		p.retired = map[string]bool{}
	}
	s := p.sessions[editorID]
	if s == nil || s.adapterID != adapterID || s.closed {
		return false
	}
	s.closed = true
	if retire {
		p.retired[s.adapterID] = true
		delete(p.unavailable, editorID)
	}
	delete(p.reactivating, s.adapterID)
	return true
}

// deleteSessionLocked retires and removes a durable binding without letting an older response
// remove a newer binding for the same stable editor id. p.mu must be held.
func (p *proxy) deleteSessionLocked(editorID, adapterID string, retire bool) bool {
	if p.retired == nil {
		p.retired = map[string]bool{}
	}
	s := p.sessions[editorID]
	if s == nil || s.adapterID != adapterID {
		return false
	}
	if s.adapterID != editorID {
		delete(p.byAdapter, s.adapterID)
	}
	if retire {
		p.retired[s.adapterID] = true
	}
	delete(p.reactivating, s.adapterID)
	delete(p.sessions, editorID)
	delete(p.unavailable, editorID)
	p.queueBindingLocked(editorID, SessionBinding{}, true)
	return true
}

// remapToEditor rewrites a box→editor line's sessionId from the box's id back to the editor's, when
// this session was re-created under a new box id. A no-op (no parse) in the normal case, so it's cheap
// on the streaming hot path.
func (p *proxy) remapToEditor(line []byte) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.byAdapter) == 0 && len(p.retired) == 0 {
		return line
	}
	aid := sessionID(parse(line).Params)
	if aid == "" {
		return line
	}
	if p.retired[aid] && p.reactivating[aid] == "" {
		return nil
	}
	if eid, ok := p.byAdapter[aid]; ok {
		return withSessionID(line, eid)
	}
	return line
}

func (p *proxy) replayAt(c *Child, br *bufio.Reader, epoch uint64) error {
	type snap struct {
		editorID, adapterID, provider string
		params                        json.RawMessage
		turned                        bool
		forceNew                      bool
	}
	p.mu.Lock()
	if p.restartEpoch != epoch {
		p.mu.Unlock()
		return errReplaySuperseded
	}
	p.candidate = c
	initialize := clone(p.initialize)
	providerAuth, hasProviderAuth := p.authentication[authenticationScope{c.Provider, c.Account}]
	providerAuth.line = clone(providerAuth.line)
	snaps := make([]snap, 0, len(p.sessions))
	for eid, s := range p.sessions {
		if s.closed {
			continue
		}
		snaps = append(snaps, snap{
			editorID: eid, adapterID: s.adapterID, provider: s.provider, params: s.params, turned: s.turned,
		})
	}
	p.mu.Unlock()
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].editorID < snaps[j].editorID })
	// Controller hooks use their own lock. Query them only after releasing proxy state, and keep the
	// result in this candidate's immutable snapshot. A failed candidate does not consume the intent.
	if p.hooks != nil && p.hooks.ShouldRecreateSession != nil {
		for i := range snaps {
			snaps[i].forceNew = p.hooks.ShouldRecreateSession(snaps[i].editorID)
		}
	}
	defer func() {
		p.mu.Lock()
		if p.candidate == c {
			p.candidate = nil
		}
		p.mu.Unlock()
	}()

	Trace("replay: negotiating %s and restoring %d session(s) on the restarted box", c.Provider, len(snaps))
	var sessionMsgs [][]byte
	for _, s := range snaps {
		// Native ids belong to one provider. Load only when the replacement child is that provider;
		// otherwise create directly and let Coop carry context without probing a foreign id.
		canLoad := s.turned && !s.forceNew && c.Provider != "" && s.provider == c.Provider
		if canLoad {
			id := replayPrefix + "load-" + s.editorID
			if msg := loadRequest(id, s.adapterID, s.params); msg != nil {
				sessionMsgs = append(sessionMsgs, msg)
			}
		} else {
			id := replayPrefix + "new-" + s.editorID
			if msg := newRequest(id, s.params); msg != nil {
				sessionMsgs = append(sessionMsgs, msg)
			}
		}
	}
	// The editor never sees the replayed load/new results (they answer OUR synthetic requests), so it
	// would keep showing the config it knew before the restart — stale after a credential/preset
	// switch (e.g. the model dropdown). Collect each re-established session's configOptions from its
	// result and, once the child is live, forward them as config_option_update notifications: the
	// box's truth, pushed through the normal ToEditor path so coop's toolbar rewrite applies.
	type configUpdate struct {
		editorID string
		options  json.RawMessage
		models   json.RawMessage
	}
	var configUpdates []configUpdate
	ready := map[string]bool{} // editor sessions successfully established on this child
	bindings := map[string]replayBinding{}
	var recreated []string
	// A session whose re-create FAILED is dead on the new box — collect it and tell the thread
	// after the swap (SessionMessageLine), so the failure is visible where the user is looking.
	type replayFailure struct {
		editorID string
		msg      string
	}
	var failures []replayFailure

	// Bounded read: allow a generous wait for the FIRST response (the box may still be starting),
	// then a tighter idle bound once the agent has answered and is provably up. A child EOF here
	// means it died during replay — break and let Run respawn it; a timeout means it hung — abort.
	snapByEditor := make(map[string]snap, len(snaps))
	for _, s := range snaps {
		snapByEditor[s.editorID] = s
	}
	var recreate []string // turned sessions whose transcript didn't reload — re-created in a second round
	timeout := replayStartupGrace
	if p.watchAnswers {
		timeout += childAnswerWindow // watchFirstAnswer decides this and ends the read: this is its backstop
	}
	childEOF := false
	initID := replayPrefix + "initialize"
	authReplayID := replayPrefix + "authenticate"
	var freshInitResult json.RawMessage
	replayRecovery := func(line []byte) (message string, handled bool, err error) {
		if p.hooks == nil || p.hooks.ReplayFailure == nil {
			return "", false, nil
		}
		p.controlMu.Lock()
		p.mu.Lock()
		current := p.restartEpoch == epoch && p.candidate == c && !p.reloading.Load() && !p.shuttingDown
		p.mu.Unlock()
		if !current {
			p.controlMu.Unlock()
			return "", false, errReplaySuperseded
		}
		out, restart, handled := p.hooks.ReplayFailure(line)
		if restart {
			p.triggerRestart()
		}
		p.controlMu.Unlock()
		if restart {
			return "", true, errReplaySuperseded
		}
		if handled && len(out) > 0 {
			message = errorMessage(parse(out).Error)
		}
		return message, handled, nil
	}
	process := func(expect map[string]bool) error {
		for len(expect) > 0 {
			line, err := readLineCtx(br, timeout)
			if len(line) > 0 {
				c.answered.Store(true)
				if h := parse(line); h.isResponse() {
					id := string(trimQuotes(h.ID))
					recoveryMessage, recoveryHandled := "", false
					if !responseSucceeded(h) {
						var recoveryErr error
						recoveryMessage, recoveryHandled, recoveryErr = replayRecovery(line)
						if recoveryErr != nil {
							return recoveryErr
						}
					}
					if id == initID {
						if !responseSucceeded(h) {
							message := errorMessage(h.Error)
							if recoveryMessage != "" {
								message = recoveryMessage
							}
							return fmt.Errorf("replay initialize failed for provider %s: %s", c.Provider, message)
						}
						freshInitResult = clone(h.Result)
					} else if id == authReplayID && !responseSucceeded(h) {
						// A stored method can expire between children. Retire it immediately so later
						// restarts do not loop; session setup then exposes normal auth_required recovery.
						p.mu.Lock()
						delete(p.authentication, authenticationScope{c.Provider, c.Account})
						p.mu.Unlock()
						message := errorMessage(h.Error)
						if recoveryMessage != "" {
							message = recoveryMessage
						}
						Trace("replay: authentication failed for %s@%s and was retired: %s", c.Provider, c.Account, message)
					} else if eid, ok := strings.CutPrefix(id, replayPrefix+"new-"); ok {
						// A re-created session — turn-less in round one, or a turned one whose reload
						// failed in round two: bind the editor's id to the fresh box id so both directions
						// translate from here on. If even session/new failed, the box is broken.
						if newID := sessionID(h.Result); newID != "" {
							bindings[eid] = replayBinding{adapterID: newID, provider: c.Provider}
							ready[eid] = true
							configUpdates = append(configUpdates, configUpdate{eid, resultConfigOptions(h.Result), resultModels(h.Result)})
							// A TURNED session landed here only because its conversation didn't carry —
							// tell coop, so it can inject its best-effort history preamble.
							if snapByEditor[eid].turned || snapByEditor[eid].forceNew {
								recreated = append(recreated, eid)
							}
						} else if !responseSucceeded(h) {
							message := errorMessage(h.Error)
							if recoveryMessage != "" {
								message = recoveryMessage
							}
							fmt.Fprintf(warnOut, "\n✗ Could not restore the editor session\n\n      The agent could not reopen the session after its box restarted.\n      %s\n\n  Start a new session in your editor.\n", message)
							Trace("replay: session %s re-create failed: %s", eid, message)
							failures = append(failures, replayFailure{eid, message})
						}
					} else if eid, ok := strings.CutPrefix(id, replayPrefix+"load-"); ok {
						// A session that DID have a transcript failed to reload — a provider switch (the
						// new agent can't read the old one's store), or a genuinely lost transcript.
						// Re-create it fresh in a second round; coop carries the conversation best-effort.
						if !responseSucceeded(h) && recoveryHandled {
							message := recoveryMessage
							if message == "" {
								message = errorMessage(h.Error)
							}
							failures = append(failures, replayFailure{eid, message})
						} else if !responseSucceeded(h) {
							fmt.Fprintf(warnOut, "⚠ Could not restore the editor session\n\n      The saved session state could not be read.\n      %s\n\n  Starting a new session.\n", h.Error)
							Trace("replay: session %s did NOT reload — re-creating: %s", eid, h.Error)
							recreate = append(recreate, eid)
						} else {
							bindings[eid] = replayBinding{
								adapterID: snapByEditor[eid].adapterID, provider: c.Provider, turned: true,
							}
							ready[eid] = true
							configUpdates = append(configUpdates, configUpdate{eid, resultConfigOptions(h.Result), resultModels(h.Result)})
						}
					}
					delete(expect, id)
				}
			}
			if errors.Is(err, errReplayTimeout) {
				return err
			}
			if err != nil {
				childEOF = true
				return nil // child EOF: it died mid-replay; fall through, Run's loop respawns it
			}
			timeout = replayIdleTimeout
		}
		return nil
	}
	// Run replay in protocol phases. Initialize must finish before its authMethods can select compatible
	// provider-owned authentication, and authentication must finish before a session can rely on it.
	// Each phase writes concurrently with reads so a large session batch cannot fill the child's stdin.
	sendPhase := func(msgs [][]byte) error {
		if len(msgs) == 0 || childEOF {
			return nil
		}
		projected := make([][]byte, 0, len(msgs))
		for _, msg := range msgs {
			line, err := p.sessionMCP(c, msg)
			if err != nil {
				return err
			}
			projected = append(projected, line)
		}
		msgs = projected
		expect := map[string]bool{}
		for _, msg := range msgs {
			if h := parse(msg); h.isRequest() {
				expect[string(trimQuotes(h.ID))] = true
			}
		}
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for _, msg := range msgs {
				if _, err := c.In.Write(msg); err != nil {
					return
				}
			}
		}()
		err := process(expect)
		if err != nil || childEOF {
			// This candidate is not published. Release a blocked setup writer before joining it;
			// otherwise a provider that stops reading defeats the replay response timeout.
			_ = c.In.Close()
		}
		<-sent
		return err
	}
	if len(initialize) > 0 {
		if err := sendPhase([][]byte{withID(initialize, initID)}); err != nil {
			return err
		}
	}
	freshAuthMethods := authenticationMethodIDs(freshInitResult)
	var authMsgs [][]byte
	if hasProviderAuth && freshAuthMethods[providerAuth.methodID] {
		authMsgs = append(authMsgs, withID(providerAuth.line, authReplayID))
	} else if hasProviderAuth {
		Trace("replay: %s@%s no longer advertises auth method %q; not replaying it", c.Provider, c.Account, providerAuth.methodID)
	}
	if err := sendPhase(authMsgs); err != nil {
		return err
	}
	if err := sendPhase(sessionMsgs); err != nil {
		return err
	}
	// Second round: re-create the turned sessions whose reload failed, reusing their original
	// session/new params (cwd, mcpServers). Serialized after the first writer, so no concurrent
	// c.In writes; the shared processor remaps them and fires SessionRecreated.
	if len(recreate) > 0 && !childEOF {
		var recreateMsgs [][]byte
		for _, eid := range recreate {
			id := replayPrefix + "new-" + eid
			if msg := newRequest(id, snapByEditor[eid].params); msg != nil {
				recreateMsgs = append(recreateMsgs, msg)
			}
		}
		if err := sendPhase(recreateMsgs); err != nil {
			return err
		}
	}
	if childEOF {
		// None of this candidate child's bindings are authoritative. Its EOF will make the main loop
		// start another child and replay the last committed identities again.
		bindings = map[string]replayBinding{}
		recreated = nil
		ready = map[string]bool{}
		configUpdates = nil
		failures = nil
		freshInitResult = nil
		freshAuthMethods = nil
	}
	p.mu.Lock()
	current := p.restartEpoch == epoch && p.candidate == c && !p.reloading.Load() && !p.shuttingDown
	p.mu.Unlock()
	if !current {
		return errReplaySuperseded
	}
	// A session may have a prompt to re-send transparently — a turn that failed on the old box (a
	// rate-limit rotation/wait) or was in flight when a manual switch killed it. Collect the resends
	// BEFORE the swap so swapChild can spare their still-pending request ids from the fail: a
	// mid-turn switch's prompt is still awaiting its response, and the resend completes the editor's
	// original request on the new box. (A rate-limit resend's id was already consumed by the error
	// response, so sparing it is a no-op there.)
	keep := map[string]bool{}
	keepSessions := map[string]string{}
	p.controlMu.Lock()
	if p.hooks != nil && p.hooks.ResumePrompt != nil {
		for _, eid := range sortedKeys(ready) {
			if line := p.hooks.ResumePrompt(eid); len(line) > 0 {
				if id := parse(line).ID; len(id) > 0 {
					keep[string(id)] = true
					keepSessions[string(id)] = eid
				}
			}
		}
	}
	if adapterID, first, second, duplicate := duplicateReplayBinding(bindings); duplicate {
		p.controlMu.Unlock()
		return fmt.Errorf("replay returned duplicate native session id %q for editor sessions %q and %q", adapterID, first, second)
	}
	if childEOF {
		// A prompt only reserved for a resend still waits for a child that lives.
		p.mu.Lock()
		for id := range p.pending {
			if request, ok := p.sessionReqs[id]; ok && request.method == "session/prompt" && !request.admitted {
				keep[id] = true
			}
		}
		p.mu.Unlock()
	}
	swapped, accepted, swapErr := p.swapChildAt(c, keep, keepSessions, nil, bindings, freshInitResult, freshAuthMethods, epoch, true)
	p.controlMu.Unlock()
	if swapErr != nil {
		return swapErr
	}
	if !swapped {
		return errReplaySuperseded
	}
	if !childEOF { // a candidate that already exited swaps in nothing; the next child replays again
		Trace("replay: %s@%s is live on %s", c.Provider, c.Account, adapterIdentity(freshInitResult))
	}
	// Install target gates only for sessions that survived the atomic swap reconciliation. Editor
	// prompts remain behind p.restarting until releaseRestartHeld, so this post-swap installation is
	// still an admission boundary and a close/delete during candidate replay cannot fire stale hooks.
	for _, eid := range sortedReplayBindings(accepted) {
		p.controlMu.Lock()
		if !p.replaySessionActive(c, epoch, eid) {
			p.controlMu.Unlock()
			continue
		}
		p.mu.Lock()
		generation := p.generation
		p.mu.Unlock()
		p.forceSessionFor(c, generation, accepted[eid].adapterID)
		p.controlMu.Unlock()
	}
	for _, eid := range recreated {
		if _, ok := accepted[eid]; !ok {
			continue
		}
		p.controlMu.Lock()
		if !p.replaySessionActive(c, epoch, eid) {
			p.controlMu.Unlock()
			continue
		}
		if !p.replayChildActive(c, epoch) {
			p.controlMu.Unlock()
			return errReplaySuperseded
		}
		if p.hooks != nil && p.hooks.SessionRecreated != nil {
			p.hooks.SessionRecreated(eid)
		}
		p.controlMu.Unlock()
	}
	// Tell the editor what the restarted box's sessions ACTUALLY look like (the model in force after a
	// credential/preset switch, say) — it never saw the load/new results. Synthesized on the editor
	// side of the boundary with the editor's ids, and run through ToEditor so coop's toolbar rewrite
	// (drop mode, prepend coop_setup, refresh its cache) applies. The restart flag is ignored: a
	// config notification can't be a rate-limit error.
	for _, cu := range configUpdates {
		if _, ok := accepted[cu.editorID]; !ok {
			continue
		}
		p.controlMu.Lock()
		if !p.replaySessionActive(c, epoch, cu.editorID) {
			p.controlMu.Unlock()
			continue
		}
		if !p.replayChildActive(c, epoch) {
			p.controlMu.Unlock()
			return errReplaySuperseded
		}
		if p.hooks != nil && p.hooks.DesktopOptions {
			sid := accepted[cu.editorID].adapterID
			p.mu.Lock()
			chain, failed := p.forceBySess[sid], p.forceFailed[sid] != ""
			if chain != nil {
				chain.replay = configOptionUpdateLine(sid, cu.options, cu.models)
			}
			p.mu.Unlock()
			if chain != nil || failed {
				p.controlMu.Unlock()
				continue
			}
		}
		line := configOptionUpdateLine(cu.editorID, cu.options, cu.models)
		if p.hooks != nil && p.hooks.ToEditor != nil {
			line, _ = p.hooks.ToEditor(line)
		}
		line = stripReplayConfigMetadata(line)
		if len(line) > 0 {
			traceLine("box→editor(replay-config)", line)
			_, _ = p.out.Write(line)
		}
		p.controlMu.Unlock()
	}
	// A dead session gets a visible verdict in its thread — until now the failure lived only in
	// stderr/trace, so the user saw a stripped toolbar and silently failing prompts (e.g. a codex
	// box that can't start because the account's sqlite state is held by another box).
	for _, f := range failures {
		p.controlMu.Lock()
		if !p.replaySessionKnown(c, epoch, f.editorID) {
			p.controlMu.Unlock()
			continue
		}
		if !p.replayChildActive(c, epoch) {
			p.controlMu.Unlock()
			return errReplaySuperseded
		}
		line := SessionMessageLine(f.editorID, replayFailedText(f.msg))
		traceLine("box→editor(replay-failed)", line)
		_, _ = p.out.Write(line)
		p.controlMu.Unlock()
	}
	// Feed the resends through the normal client path AFTER the swap, so each is remapped, tracked
	// as pending, and its response reaches the editor, completing the turn the editor still shows
	// as running. ResumePrompt is deliberately called again here: the first call only reserved the
	// request id, while SessionRecreated above armed the carry preamble for the final prompt bytes.
	// A child that holds prompts runs no turn, so a resend stays reserved for the box that replaces it.
	if p.hooks != nil && p.hooks.ResumePrompt != nil && !c.HoldPrompts {
		for _, eid := range sortedReplayBindings(accepted) {
			p.controlMu.Lock()
			if !p.replaySessionActive(c, epoch, eid) {
				p.controlMu.Unlock()
				continue
			}
			if !p.replayChildActive(c, epoch) {
				p.controlMu.Unlock()
				return errReplaySuperseded
			}
			if line := p.hooks.ResumePrompt(eid); len(line) > 0 {
				p.forwardClientControlled(line, originSynthetic, true)
			}
			p.controlMu.Unlock()
		}
	}
	if !p.replayChildActive(c, epoch) {
		return errReplaySuperseded
	}
	if childEOF {
		// Held prompts wait for the next child: a thread was told its message goes out when the box is
		// ready, and this one never was. failAllPending still answers them if the proxy gives up.
		return nil
	}
	return p.releaseRestartHeld(c, epoch)
}

// releaseRestartHeld is the final replay publication boundary. SessionRecreated must run first so
// cross-provider prompts receive carry, and synthetic resends must retain their original ordering.
func (p *proxy) releaseRestartHeld(c *Child, epoch uint64) error {
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	p.mu.Lock()
	if p.child != c || p.restartEpoch != epoch || p.reloading.Load() || p.shuttingDown {
		p.mu.Unlock()
		return errReplaySuperseded
	}
	queued := p.takeRestartHeldLocked()
	held := make([]clientLine, 0, len(queued))
	var rejected []clientLine
	for _, prompt := range queued {
		frame := parse(prompt.line)
		sid := sessionID(frame.Params)
		// A reopened thread's held session/load has no session yet by definition: it is re-resolved
		// against its durable binding on the way back through forwardClientControlled.
		reopen := frame.Method == "session/load" || frame.Method == "session/resume"
		if s := p.sessions[sid]; frame.Method == "initialize" || frame.Method == "session/new" || sid != "" && (reopen || s != nil && !s.closed && !p.unavailable[sid]) {
			held = append(held, prompt)
		} else {
			rejected = append(rejected, prompt)
		}
	}
	p.restarting = false
	p.mu.Unlock()
	p.failHeldPrompts(rejected)
	for _, prompt := range held {
		p.forwardClientControlled(prompt.line, prompt.origin, true)
	}
	return nil
}

// takeRestartHeldLocked drains setup and session requests in deterministic order, with initialize
// first so a replacement with no prior handshake can answer new threads too. p.mu must be held.
func (p *proxy) takeRestartHeldLocked() []clientLine {
	keys := make([]restartHeldKey, 0, len(p.restartHeld))
	for key := range p.restartHeld {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.method != b.method {
			if a.method == "initialize" || b.method == "initialize" {
				return a.method == "initialize"
			}
			return a.method < b.method
		}
		return a.id < b.id
	})
	held := make([]clientLine, 0, len(keys))
	for _, key := range keys {
		held = append(held, p.restartHeld[key])
	}
	p.restartHeld = map[restartHeldKey]clientLine{}
	p.restartHeldLen = 0
	return held
}

func (p *proxy) swapChildAt(
	c *Child,
	keep map[string]bool,
	keepSessions map[string]string,
	forces map[string][][]byte,
	bindings map[string]replayBinding,
	initResult json.RawMessage,
	authMethods map[string]bool,
	epoch uint64,
	requireCandidate bool,
) (bool, map[string]replayBinding, error) {
	p.mu.Lock()
	if p.restartEpoch != epoch || (requireCandidate && p.candidate != c) || p.reloading.Load() {
		p.mu.Unlock()
		return false, nil, nil
	}
	if adapterID, owner, editorID, collision := p.retainedReplayBindingCollisionLocked(bindings); collision {
		p.mu.Unlock()
		return false, nil, fmt.Errorf(
			"replay native session id %q for editor %q collides with retained editor session %q",
			adapterID, editorID, owner,
		)
	}
	accepted := map[string]replayBinding{}
	var cleanupWrites [][]byte
	if bindings != nil {
		p.unavailable = map[string]bool{}
		// Native mappings belong to the candidate generation. Rebuild them from the accepted final
		// bindings instead of mutating the retired child's map in order-dependent steps.
		p.byAdapter = map[string]string{}
		for eid, s := range p.sessions {
			if !s.closed {
				p.unavailable[eid] = true
			}
		}
		for eid, binding := range bindings {
			s := p.sessions[eid]
			if s == nil {
				cleanupWrites = append(cleanupWrites, p.sessionLifecycleRequestLocked("session/delete", epoch, binding.adapterID))
				continue
			}
			if s.closed {
				cleanupWrites = append(cleanupWrites, p.sessionLifecycleRequestLocked("session/close", epoch, binding.adapterID))
				continue
			}
			p.bindSessionLocked(eid, binding.adapterID, binding.provider, s.params, binding.turned)
			accepted[eid] = binding
		}
	}
	ids := make([]string, 0, len(p.pending))
	retained := map[string]bool{}
	nextGeneration := p.generation + 1
	var lateInitialize []string
	for id := range p.pending {
		request := p.sessionReqs[id]
		setup := p.setupReqs[id]
		// Even a kept prompt is re-admitted below. Its mutation must be replaced with the new
		// generation's staged request before a response with the reused JSON-RPC id can arrive.
		delete(p.sessionReqs, id)
		delete(p.setupReqs, id)
		// The child the editor asked ended first, and this one has just answered the same question
		// in replay. An editor treats an error here as a dead server, so it gets this answer, or if
		// this one died too, it keeps waiting for the next: failAllPending answers it if none comes.
		if setup.method == "initialize" {
			if initResult != nil {
				lateInitialize = append(lateInitialize, id)
			} else {
				p.setupReqs[id] = setup
				retained[id] = true
			}
			continue
		}
		keepID := keep[id]
		if eid, scoped := keepSessions[id]; scoped {
			_, keepID = accepted[eid]
		}
		if keepID {
			// Keep the editor request cancellable until its transparent resend is re-admitted below.
			// A close/delete can arrive after this child is published but before that resend; retaining
			// the prompt mutation lets the lifecycle path answer the original request instead of hanging it.
			if editorID := keepSessions[id]; editorID != "" {
				binding := accepted[editorID]
				request = sessionRequest{
					method: "session/prompt", editorID: editorID, adapterID: binding.adapterID,
					provider: binding.provider, generation: nextGeneration,
				}
			} else {
				request.generation = nextGeneration
				request.admitted = false
			}
			p.sessionReqs[id] = request
			retained[id] = true
			continue
		}
		ids = append(ids, id)
	}
	// A consumed rate-limit/auth response is no longer in pending, but its editor request still waits
	// for the controller's transparent resend. Reserve every accepted resend id so lifecycle actions in
	// the post-swap window can answer it before SessionClosed/Ended clears the controller-owned bytes.
	for id, editorID := range keepSessions {
		if retained[id] {
			continue
		}
		binding, ok := accepted[editorID]
		if !ok {
			continue
		}
		p.sessionReqs[id] = sessionRequest{
			method: "session/prompt", editorID: editorID, adapterID: binding.adapterID,
			provider: binding.provider, generation: nextGeneration,
		}
		retained[id] = true
	}
	p.pending = retained
	p.authPending = map[authenticationScope]string{}
	p.retired = map[string]bool{}
	p.reactivating = map[string]string{}
	p.child = c
	if p.candidate == c {
		p.candidate = nil
	}
	p.generation = nextGeneration
	p.initResult = clone(initResult)
	p.authMethods = maps.Clone(authMethods)
	p.initGeneration = p.generation
	reloadWrites := p.reissueReloadsLocked(nextGeneration)
	var forceWrites [][]byte
	var released []clientLine
	activeAdapters := map[string]bool{}
	for _, binding := range accepted {
		activeAdapters[binding.adapterID] = true
	}
	for sid, requests := range forces {
		if bindings != nil && !activeAdapters[sid] {
			continue
		}
		msg, _, held := p.installForceLocked(sid, requests)
		if len(msg) > 0 {
			forceWrites = append(forceWrites, msg)
		}
		released = append(released, held...)
	}
	down := p.shuttingDown
	p.mu.Unlock()
	p.flushBindings()
	// The editor disconnected while replay was in flight: shutdownChild already stopped the OLD child,
	// so stop the one we just published too — otherwise its Out never closes and Run blocks forever in
	// pumpChild. Serialized with shutdownChild under p.mu, so exactly one of them stops this child.
	if down {
		c.Stop()
	}
	for _, id := range ids {
		p.writeControllerResponse(errorResponse(id))
	}
	for _, id := range lateInitialize {
		p.answerInitialize(id, initResult)
	}
	if !down {
		for _, msg := range cleanupWrites {
			_, _ = c.In.Write(msg)
		}
		// A load that became session/new on the child that died gets its fresh session here. If the write
		// fails, this child is dying too, and the next replacement or the give-up answers the load.
		for _, msg := range reloadWrites {
			p.writeReload(c, msg)
		}
		for _, msg := range forceWrites {
			p.writeForce(c, msg)
		}
		for _, prompt := range released {
			p.forwardClientControlled(prompt.line, prompt.origin, true)
		}
	}
	return true, accepted, nil
}

// answerInitialize answers the editor's initialize with a replacement's result, as the child it asked
// would have: through the control layer's rewrite, and announced once the editor has it. controlMu is
// held, as it is for any response.
func (p *proxy) answerInitialize(id string, result json.RawMessage) {
	line := []byte(`{"jsonrpc":"2.0","id":` + id + `,"result":` + string(result) + "}\n")
	if p.hooks != nil && p.hooks.ToEditor != nil {
		line, _ = p.hooks.ToEditor(line)
	}
	if len(line) > 0 {
		traceLine("box→editor(replay-initialize)", line)
		_, _ = p.out.Write(p.forEditor(line))
	}
	p.mu.Lock()
	announce := !p.announcedInitialized && p.hooks != nil && p.hooks.Initialized != nil
	if announce {
		p.announcedInitialized = true
	}
	p.mu.Unlock()
	if announce {
		go p.hooks.Initialized()
	}
}

// wholeTextLine makes a box's line one an editor can read. An editor reads its input as UTF-8 text and
// may end the session at any other byte, and a last line that a box ended without a newline would run
// into the next message.
func wholeTextLine(line []byte) []byte {
	if !utf8.Valid(line) {
		line = bytes.ToValidUTF8(line, []byte("\uFFFD"))
	}
	if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	return line
}

// readLineCtx reads one newline-terminated line from br, returning errReplayTimeout if d elapses
// first. On a timeout the blocked read is abandoned: its goroutine sends into a buffered channel and
// exits once the child is stopped (which EOFs the reader), so the caller MUST tear the child down
// after a timeout — it must not keep reading br. Used only during replay, where reads are sequential.
func readLineCtx(br *bufio.Reader, d time.Duration) ([]byte, error) {
	type res struct {
		line []byte
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := ReadBoxLine(br)
		if len(line) > 0 {
			line = wholeTextLine(line)
		}
		ch <- res{line, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.line, r.err
	case <-t.C:
		return nil, errReplayTimeout
	}
}

// failAllPending answers every in-flight editor request with a JSON-RPC error so the
// editor retries instead of hanging on a response the dead child will never send.
func (p *proxy) failAllPending() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.pending)+len(p.restartHeld))
	seen := make(map[string]bool, len(p.pending)+len(p.restartHeld))
	for id := range p.pending {
		ids = append(ids, id)
		seen[id] = true
		// A staged session mutation on a dead child will never get a response. Drop it so a
		// later generation reusing the JSON-RPC id cannot commit stale state.
		delete(p.sessionReqs, id)
		delete(p.setupReqs, id)
	}
	p.pending = map[string]bool{}
	p.authPending = map[authenticationScope]string{}
	p.reactivating = map[string]string{}
	for _, prompt := range p.takeRestartHeldLocked() {
		id := string(parse(prompt.line).ID)
		if id != "" && !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	// A load waiting on its fresh session is answered too: no child is left to give it one.
	for _, id := range p.takeReloadsLocked() {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	p.restarting = false
	p.mu.Unlock()
	p.controlMu.Lock()
	defer p.controlMu.Unlock()
	for _, id := range ids {
		p.writeControllerResponse(errorResponse(id))
	}
}

// --- JSON-RPC helpers --------------------------------------------------------

type header struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

func parse(line []byte) header {
	var h header
	_ = json.Unmarshal(line, &h)
	return h
}

func responseSucceeded(h header) bool {
	return len(h.Error) == 0 || string(h.Error) == "null"
}

func (h header) isRequest() bool  { return h.Method != "" && len(h.ID) > 0 }
func (h header) isResponse() bool { return h.Method == "" && len(h.ID) > 0 }

func sessionID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &v)
	return v.SessionID
}

func authenticationMethodID(raw json.RawMessage) string {
	var v struct {
		MethodID string `json:"methodId"`
	}
	_ = json.Unmarshal(raw, &v)
	return v.MethodID
}

// adapterIdentity names the adapter an initialize result came from — "name version" from its
// agentInfo — so a trace says which client a restarted box actually runs.
func adapterIdentity(result json.RawMessage) string {
	var v struct {
		AgentInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agentInfo"`
	}
	if json.Unmarshal(result, &v) != nil || v.AgentInfo.Name == "" {
		return "an unnamed adapter"
	}
	return strings.TrimSpace(v.AgentInfo.Name + " " + v.AgentInfo.Version)
}

// authenticationMethodIDs extracts the only method ids valid for authenticate on one initialized
// child. ACP explicitly scopes methodId to the initialize response, so absent/malformed means none.
func authenticationMethodIDs(result json.RawMessage) map[string]bool {
	var v struct {
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	_ = json.Unmarshal(result, &v)
	methods := make(map[string]bool, len(v.AuthMethods))
	for _, method := range v.AuthMethods {
		if method.ID != "" {
			methods[method.ID] = true
		}
	}
	return methods
}

func sortedKeys(src map[string]bool) []string {
	keys := make([]string, 0, len(src))
	for key := range src {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedReplayBindings(src map[string]replayBinding) []string {
	keys := make([]string, 0, len(src))
	for key := range src {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func duplicateReplayBinding(bindings map[string]replayBinding) (adapterID, first, second string, duplicate bool) {
	owners := make(map[string]string, len(bindings))
	for _, editorID := range sortedReplayBindings(bindings) {
		adapterID := bindings[editorID].adapterID
		if owner := owners[adapterID]; adapterID != "" && owner != "" && owner != editorID {
			return adapterID, owner, editorID, true
		}
		owners[adapterID] = editorID
	}
	return "", "", "", false
}

// retainedReplayBindingCollisionLocked rejects a candidate native id owned by another durable
// session. Reassigning even two active owners is unsafe: sequential publication can delete a mapping
// installed earlier in the same swap, making the final routing depend on map iteration order.
func (p *proxy) retainedReplayBindingCollisionLocked(bindings map[string]replayBinding) (adapterID, owner, editorID string, collision bool) {
	for _, editorID := range sortedReplayBindings(bindings) {
		adapterID := bindings[editorID].adapterID
		owner := p.bindingOwnerLocked(adapterID)
		if owner == "" || owner == editorID {
			continue
		}
		return adapterID, owner, editorID, true
	}
	return "", "", "", false
}

// resultConfigOptions extracts a session/load|new result's configOptions, or nil (an adapter that
// doesn't send them there has nothing to forward).
func resultConfigOptions(result json.RawMessage) json.RawMessage {
	if len(result) == 0 {
		return nil
	}
	var v struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(result, &v)
	return v.ConfigOptions
}

func resultModels(result json.RawMessage) json.RawMessage {
	if len(result) == 0 {
		return nil
	}
	var v struct {
		Models json.RawMessage `json:"models"`
	}
	_ = json.Unmarshal(result, &v)
	return v.Models
}

// configOptionUpdateLine builds the ACP config_option_update notification — the full configOptions
// state for one session — used after a replay to bring the editor's toolbar up to the box's truth.
func configOptionUpdateLine(sid string, options, models json.RawMessage) []byte {
	if len(options) == 0 {
		// Some adapters (currently Grok) omit configOptions entirely on session/load. Still push an
		// empty native list through ToEditor so Coop can restore its own preset/provider/account truth
		// and give callers a deterministic replay-complete boundary.
		options = json.RawMessage("[]")
	}
	update := map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": options,
		"coopReplay":    true,
	}
	if len(models) > 0 {
		update["models"] = models
	}
	upd := map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": sid,
			"update":    update,
		},
	}
	b, _ := json.Marshal(upd)
	return append(b, '\n')
}

// settledConfigLine is the config_option_update for a session whose last target setting just
// applied. ACP has an adapter answer session/set_config_option with its complete option list, so these
// are the values the box now runs. nil when the answer lists none: session/set_model answers {}.
func settledConfigLine(sid string, result json.RawMessage) []byte {
	options := resultConfigOptions(result)
	var list []json.RawMessage
	if json.Unmarshal(options, &list) != nil || len(list) == 0 {
		return nil
	}
	line, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": sid,
			"update":    map[string]any{"sessionUpdate": "config_option_update", "configOptions": options},
		},
	})
	if err != nil {
		return nil
	}
	return append(line, '\n')
}

func stripReplayConfigMetadata(line []byte) []byte {
	if !bytes.Contains(line, []byte(`"coopReplay"`)) && !bytes.Contains(line, []byte(`"models"`)) {
		return line
	}
	var message map[string]json.RawMessage
	if json.Unmarshal(line, &message) != nil {
		return line
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(message["params"], &params) != nil {
		return line
	}
	var update map[string]json.RawMessage
	if json.Unmarshal(params["update"], &update) != nil {
		return line
	}
	delete(update, "coopReplay")
	delete(update, "models")
	encodedUpdate, err := json.Marshal(update)
	if err != nil {
		return line
	}
	params["update"] = encodedUpdate
	encodedParams, err := json.Marshal(params)
	if err != nil {
		return line
	}
	message["params"] = encodedParams
	encoded, err := json.Marshal(message)
	if err != nil {
		return line
	}
	return append(encoded, '\n')
}

// sessionLifecycleRequestLocked constructs a provider-facing cleanup request. Callers hold p.mu so
// lifecycleSeq cannot collide when close/delete/idempotent close interleave in one published replay.
func (p *proxy) sessionLifecycleRequestLocked(method string, epoch uint64, sid string) []byte {
	if sid == "" {
		return nil
	}
	p.lifecycleSeq++
	action := strings.TrimPrefix(method, "session/")
	request := map[string]any{
		"jsonrpc": "2.0",
		"id":      fmt.Sprintf("%sreplay-cleanup-%d-%d-%s-%s", InjectPrefix, epoch, p.lifecycleSeq, action, sid),
		"method":  method,
		"params":  map[string]any{"sessionId": sid},
	}
	encoded, _ := json.Marshal(request)
	return append(encoded, '\n')
}

// SessionMessageLine is a synthetic agent_message_chunk to the editor — how Coop says anything in a
// thread, like a replay failure, which would otherwise die in stderr while the toolbar silently keeps
// stale options and every next prompt errors against a session that no longer exists.
func SessionMessageLine(sid, text string) []byte {
	upd := map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": sid,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": ThreadText(text)},
				"messageId":     fmt.Sprintf("%s%d", noticeIDPrefix, noticeIDs.Add(1)),
			},
		},
	}
	b, _ := json.Marshal(upd)
	return append(b, '\n')
}

// replayFailedText is what a thread hears when its session did not come back on a restarted box. The
// message is the adapter's, or a recovery of Coop's that can hold a code block, so it stands alone.
func replayFailedText(message string) string {
	return "⚠ **This session could not be re-established after the box restarted.**\n\n" + message +
		"\n\nSwitch the provider or account back (or close the conflicting session), then send a message to retry."
}

// ThreadText sets what Coop writes into a thread apart from what is around it. An editor appends the
// chunks of a running message with nothing between them, and a closing code fence with the agent's next
// words on its line does not close.
func ThreadText(text string) string {
	return "\n\n" + text + "\n\n"
}

// errorMessage extracts the human message from a JSON-RPC error object, falling back to the
// raw JSON so a malformed error still surfaces something actionable.
func errorMessage(raw json.RawMessage) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Message != "" {
		return e.Message
	}
	return string(raw)
}

// withID re-stamps a request line with a new (string) id.
func withID(line []byte, id string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return nil
	}
	idJSON, _ := json.Marshal(id)
	m["id"] = idJSON
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return append(out, '\n')
}

// newRequest builds a session/new request reusing the original params (cwd, mcpServers) under a
// fresh synthetic id — used to re-create a session that has no reloadable transcript yet.
func newRequest(id string, params json.RawMessage) []byte {
	p := map[string]json.RawMessage{}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &p)
	}
	if p == nil {
		p = map[string]json.RawMessage{}
	}
	delete(p, "sessionId") // session/new mints a new id; it never carries one
	paramsJSON, _ := json.Marshal(p)
	idJSON, _ := json.Marshal(id)
	msg := map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      idJSON,
		"method":  json.RawMessage(`"session/new"`),
		"params":  paramsJSON,
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return append(out, '\n')
}

// withSessionID returns line with params.sessionId replaced by sid — both directions of the
// editor↔box id remap use it. Returns the line unchanged if it carries no params object.
func withSessionID(line []byte, sid string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return line
	}
	raw, ok := m["params"]
	if !ok {
		return line
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(raw, &params) != nil {
		return line
	}
	sidJSON, _ := json.Marshal(sid)
	params["sessionId"] = sidJSON
	pj, err := json.Marshal(params)
	if err != nil {
		return line
	}
	m["params"] = pj
	out, err := json.Marshal(m)
	if err != nil {
		return line
	}
	return append(out, '\n')
}

// loadRequest builds a session/load request reusing the original session/new params
// (cwd, mcpServers, …) with the sessionId set.
func loadRequest(id, sid string, params json.RawMessage) []byte {
	p := map[string]json.RawMessage{}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &p)
	}
	if p == nil {
		p = map[string]json.RawMessage{}
	}
	sidJSON, _ := json.Marshal(sid)
	p["sessionId"] = sidJSON
	paramsJSON, _ := json.Marshal(p)
	idJSON, _ := json.Marshal(id)
	msg := map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      idJSON,
		"method":  json.RawMessage(`"session/load"`),
		"params":  paramsJSON,
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return append(out, '\n')
}

// Operational failures use internal error; ACP reserves -32000 for authentication required.
func errorResponse(id string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32603,"message":"The agent restarted — send your message again."}}` + "\n")
}

func switchPendingResponse(id string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32603,"message":"The agent is switching. Wait for the switch to finish, then retry this request."}}` + "\n")
}

func successResponse(id string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"result":{}}` + "\n")
}

func sessionUnavailableResponse(id, sessionID, provider string) []byte {
	message, _ := json.Marshal(fmt.Sprintf(
		"Session %s is not available on provider %s. Switch back, or start a new thread.", sessionID, provider,
	))
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32002,"message":` + string(message) + `}}` + "\n")
}

// noBoxResponse answers a request no box is running to take, as when every start failed: there is no
// session or provider to name, only where the reason is.
func noBoxResponse(id string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32603,"message":"co:op could not start this project's box, so this request has nowhere to go. The reason is in the agent log."}}` + "\n")
}

func sessionIDCollisionResponse(id, sessionID string) []byte {
	message, _ := json.Marshal(fmt.Sprintf(
		"The provider returned a duplicate session id %s. The existing thread remains active.", sessionID,
	))
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32603,"message":` + string(message) + `}}` + "\n")
}

func authenticationUnavailableResponse(id, provider, methodID string) []byte {
	message, _ := json.Marshal(fmt.Sprintf(
		"Authentication method %q is not advertised by provider %s.\n\nUse its Account selector, or run this on the host with your account's name:\n\n```\ncoop login %s@account\n```",
		methodID, provider, provider,
	))
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32602,"message":` + string(message) + `}}` + "\n")
}

func authenticationBusyResponse(id, provider, account string) []byte {
	message, _ := json.Marshal(fmt.Sprintf(
		"Authentication is already in progress for %s@%s. Wait for it to finish, then retry.",
		provider, account,
	))
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32003,"message":` + string(message) + `}}` + "\n")
}

func targetErrorResponse(id, detail string) []byte {
	message, _ := json.Marshal("The session settings could not be applied: " + detail + ". Switch the target, or retry the session.")
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":` + string(message) + `}}` + "\n")
}

func restartPromptRejectedResponse(id, while, reason string) []byte {
	message, _ := json.Marshal("This prompt cannot be accepted while " + while + ": " + reason)
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":` + string(message) + `}}` + "\n")
}

func lifecyclePromptResponse(id, action string) []byte {
	recovery := "resume the thread before sending another prompt"
	if action == "deleted" {
		recovery = "start a new thread"
	}
	message, _ := json.Marshal(fmt.Sprintf("The prompt was cancelled because the thread was %s. %s", action, recovery))
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32004,"message":` + string(message) + `}}` + "\n")
}

func trimQuotes(raw json.RawMessage) []byte {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1]
	}
	return raw
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

// Most writes carry one complete frame. Only a batch needs a new buffer.
func rewriteLines(lines []byte, rewrite func([]byte) []byte) []byte {
	if i := bytes.IndexByte(lines, '\n'); i < 0 || i == len(lines)-1 {
		return rewrite(lines)
	}
	out := make([]byte, 0, len(lines))
	for line := range bytes.SplitAfterSeq(lines, []byte{'\n'}) {
		if len(line) != 0 {
			out = append(out, rewrite(line)...)
		}
	}
	return out
}

// readLines calls fn for each newline-terminated message of at most limit bytes read from br.
func readLines(br *bufio.Reader, limit int, fn func([]byte) error) error {
	for {
		line, err := readLineWithin(br, limit)
		if len(line) > 0 {
			if e := fn(line); e != nil {
				return e
			}
		}
		if err != nil {
			return err
		}
	}
}

// ReadBoxLine reads one line a box printed. The box's output is over after an error, so a line that is
// too long ends it like a box that exited: the caller must stop the box.
func ReadBoxLine(br *bufio.Reader) ([]byte, error) {
	return readLineWithin(br, maxBoxLine)
}

// readLineWithin is br.ReadBytes('\n') that gives up on a line longer than limit.
func readLineWithin(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return nil, errBoxLineTooLong
		}
		line = append(line, part...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}
