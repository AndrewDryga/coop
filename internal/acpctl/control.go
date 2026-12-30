package acpctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/preset"
)

// defaultLimitCooldown is how long a credential is skipped after a rate limit when the provider's
// error gave no explicit reset time — long enough to matter, short enough to come back to.
const defaultLimitCooldown = 5 * time.Minute

// maxACPLimitWaits caps CONSECUTIVE all-limited waits per session — the ACP analog of the
// loop's maxLimitWaits, sized for an interactive editor: 12 default cooldowns is about an
// hour of respawn churn with no completed turn, after which the real limit error reaches
// the editor instead of another silent "waiting…" cycle. A free rotation or a completed
// turn breaks the chain.
const maxACPLimitWaits = 12

// coop's own configOptions — the FIRST dropdowns in the editor toolbar, mirroring the target
// grammar: Preset (the orchestration recipe), Provider (who runs — switching re-creates the thread,
// context carried best-effort), and Account (the lead's login — a transparent switch).
// None is a native adapter option, so the proxy intercepts their session/set_config_option and
// restarts the box on the selected identity.
const (
	CoopProviderID = "coop_provider"
	CoopAccountID  = "coop_account"
	CoopPresetID   = "coop_preset"
)

// coopOwnedIDs are the selector ids coop rebuilds on every refresh.
var coopOwnedIDs = map[string]bool{CoopProviderID: true, CoopAccountID: true, CoopPresetID: true}

// stripConfigIDs are the native claude-agent-acp toolbar dropdowns coop removes: the permission-mode
// picker (coop always runs yolo — the box is the sandbox) and the subagent picker (subagents still
// auto-delegate; coop just drops the manual selector). model/effort/fast stay on a credential
// session; a preset hides them too (rewriteConfigOptions — the preset owns them).
var stripConfigIDs = map[string]bool{"mode": true, "agent": true}

// Selection is the tagged launch intent behind coop's toolbar. A plain selection may choose a
// provider and account; a preset selection owns both through its ladder, so Provider and Account are
// always empty while Preset is set. The fields are strings so the state is comparable and can key the
// preset rotation.
type Selection struct {
	Provider string `json:"provider,omitempty"`
	Account  string `json:"account,omitempty"`
	Preset   string `json:"preset,omitempty"`
}

func normalizeACPSelection(sel Selection) Selection {
	if sel.Preset != "" {
		sel.Provider = ""
		sel.Account = ""
	}
	return sel
}

// Control is coop's control layer over one ACP editor session. It rewrites the toolbar the editor
// sees (force yolo, default the model to coop's, drop mode/subagent, prepend coop's selectors) and
// handles their changes by restarting the box on the selected identity. The conversation survives
// because the transcript sits on a shared, credential-independent store.
type Control struct {
	// The desktop already owns its pickers and must verify the actual settings,
	// including a provider or model with only one permitted choice.
	DesktopOptions  bool
	cfg             *config.Config              // for expanding a selected preset's model ladder into rotation targets
	onInitialized   func()                      // deferred work to start once the editor has its initialize answer
	onTurnEnd       func()                      // work to start whenever the last running turn ends
	host            Host                        // injected seams (ladder expansion, accounts, models cache) — internal/cli owns the real implementations
	repo            string                      // repo root, to load a preset selected from the toolbar
	lead            string                      // the CURRENT lead agent — re-derived on a provider switch (see retarget)
	model           string                      // coop's resolved model for the lead ("" → leave the adapter's default)
	target          agents.Target               // complete active box/session intent, including preset model + effort
	plainTargets    map[string]targetPreference // provider -> last accepted plain model/effort choice
	creds           []string                    // the lead's runnable credentials offered by the selector
	presets         []string                    // the repo's presets, in order
	accounts        []string                    // the lead's runnable accounts, for rate-limit auto-rotation (default first)
	networkAccounts map[string]map[string]bool  // immutable provider/account scope; nil for open/offline sessions
	offline         bool                        // started with --egress offline: its boxes reach no provider (MarkOffline)

	mu          sync.Mutex
	sel         Selection                    // tagged plain lead or preset-owned selection, never both (normalizeACPSelection)
	autoAccount string                       // concrete account behind Account=Auto: the default once spawned, another after a recovery rotation
	authFailed  map[string]bool              // provider@account failures already tried in automatic mode
	cached      map[string]json.RawMessage   // sessionId -> the rewritten configOptions array (for set responses)
	nativeCache map[string]nativeOptionCache // sessionId -> provider-owned raw options/models truth
	// leadUsesSetModel latches true once a session/new result proves this lead exposes its models via a
	// `models` field with no native `model` configOption, so coop synthesized the dropdown. It
	// then routes an editor `model` set to session/set_model (fromEditor) and re-applies the chosen model
	// after a box swap (sessionReady). Stays false for adapters with a native model config option.
	leadUsesSetModel bool
	limited          map[string]time.Time // provider@account -> when its rate limit resets (skip until then)
	nextID           int
	nativePending    map[string]nativeTargetChange // request id -> target change awaiting adapter success
	nativeLatest     map[string]uint64             // provider+field -> newest request sequence
	nativeAccepted   map[string]uint64             // provider+field -> newest accepted request sequence
	nativeSequence   uint64
	recreate         map[string]bool // sessionId -> next replay must create fresh instead of loading

	// Preset rate-limit failover: a preset session rotates the lead's model ladder (fable→opus→…),
	// unlike a credential session (which rotates accounts on one model). rot is the active preset's
	// rotation (nil for a plain session); rotFor records the preset it was built from, so a preset
	// change rebuilds it.
	rot    *ladder.Rotation
	rotFor Selection

	// Transparent rate-limit resend: correlate a rate-limit error (which carries only a request id)
	// back to its session, and re-send that prompt once the box is back on a fresh credential.
	promptSession map[string]string // in-flight session/prompt: request id -> editor sessionId
	lastPrompt    map[string][]byte // editor sessionId -> its latest prompt line (what to resend)
	resend        map[string]bool   // editor sessionId -> re-send the last prompt after the next restart
	heldChunk     map[string][]byte // editor sessionId -> buffered limit/auth notice awaiting the turn's outcome
	waits         map[string]int    // editor sessionId -> CONSECUTIVE all-limited waits (see maxACPLimitWaits)

	// What each new thread is told when it starts (start_notice.go), and the texts queued for the
	// next session update.
	serve        []ServePort
	services     []ServiceLink
	network      *NetworkLimit
	boxWait      string                   // why messages wait for the project's box; "" when they do not
	problems     []Problem                // found before the first thread opened; told once, to that thread
	problemsTold bool                     // the first thread's start message went out
	told         map[string]bool          // problem texts already shown or queued, so none repeats
	reported     map[string]bool          // editor sessionId -> its start message went out
	replays      map[string]*threadReplay // editor sessionId -> the reopen in flight
	notices      []string                 // queued Notify texts, shown with the next session update
	unlisted     map[string]unlistedLevel // configId -> what the adapter offers where it lacks the target's value

	// Best-effort conversation carry across a session re-create (a provider switch, or a lost
	// transcript): coop retains a budgeted plain-text history per session — it already sees both
	// directions — and when the proxy re-creates a session (SessionRecreated), the next outgoing
	// prompt is wrapped with a labeled preamble. Approximate by design: message text plus one-line
	// tool NARRATION ("[tool] title — status"); tool payloads are excluded — results dominate
	// transcripts and go stale, the narrative is what carries.
	carryBytes   int                          // per-session history budget (COOP_ACP_CARRY_TOKENS × ~4 bytes/token)
	history      map[string]*sessHistory      // editor sessionId -> its budgeted conversation history
	turnText     map[string][]byte            // editor sessionId -> the in-progress assistant turn's narrative (tail-bounded)
	turnProvider map[string]string            // editor sessionId -> provider that produced the in-progress assistant turn
	turnActive   map[string]bool              // editor sessionId -> a prompt cleared proxy admission on the live child
	toolTitle    map[string]map[string]string // editor sessionId -> toolCallId -> title (until its terminal update)
	needPreamble map[string]bool              // editor sessionId -> wrap the next outgoing prompt with the history
	echoPreamble map[string]string            // editor sessionId -> exact injected carry block to remove from provider user echoes
}

// sessHistory is one session's carried conversation. Each entry owns its provider provenance because
// the selected provider can change before an in-flight response finishes. size tracks the entries'
// total bytes for the eviction cap; evicted notes that older context was dropped, so the preamble says
// so instead of implying completeness.
type sessHistory struct {
	entries []histEntry
	size    int
	evicted bool
}

type histEntry struct{ provider, role, text string }

type nativeTargetChange struct {
	field      string
	value      string
	provider   string
	session    string
	sequence   uint64
	translated bool
}

type nativeOptionCache struct {
	Provider string          `json:"provider"`
	Options  json.RawMessage `json:"options"`
	Models   json.RawMessage `json:"models,omitempty"`
}

type targetPreference struct {
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Fast      bool   `json:"fast,omitempty"`
	Ultrafast bool   `json:"ultrafast,omitempty"`
}

// configPreference is a provider's plain target before the editor picks anything: the launch
// target's model, effort and +fast, carried in cfg.
func (c *Control) configPreference(provider string) targetPreference {
	return targetPreference{Model: c.cfg.ModelFor(provider), Effort: c.cfg.EffortFor(provider), Fast: c.cfg.FastFor(provider)}
}

// historyEntryBytes caps one entry's text. A user prompt keeps its HEAD (the ask leads); an
// assistant turn keeps its TAIL (conclusions land last). Plain bytes, not tokens — close
// enough for a best-effort carry. The per-session budget is cfg-owned (COOP_ACP_CARRY_TOKENS).
const historyEntryBytes = 16 << 10

func New(cfg *config.Config, lead, model, effort, repo string, sel Selection, presets []string, serve []ServePort, host Host) *Control {
	sel = normalizeACPSelection(sel)
	if effort == "" {
		effort = cfg.EffortFor(lead)
	}
	fast := cfg.FastFor(lead)
	target := agents.Target{Provider: lead, Model: model, Effort: effort, Fast: fast}
	accounts := host.AccountsFor(cfg, lead)
	return &Control{
		cfg: cfg, host: host, repo: repo,
		lead: lead, model: model, target: target, creds: slices.Clone(accounts), presets: presets,
		plainTargets:   map[string]targetPreference{lead: {Model: model, Effort: effort, Fast: fast}},
		accounts:       accounts,
		sel:            sel,
		authFailed:     map[string]bool{},
		cached:         map[string]json.RawMessage{},
		nativeCache:    map[string]nativeOptionCache{},
		limited:        map[string]time.Time{},
		nativePending:  map[string]nativeTargetChange{},
		nativeLatest:   map[string]uint64{},
		nativeAccepted: map[string]uint64{},
		recreate:       map[string]bool{},
		promptSession:  map[string]string{},
		lastPrompt:     map[string][]byte{},
		resend:         map[string]bool{},
		heldChunk:      map[string][]byte{},
		waits:          map[string]int{},
		serve:          serve,
		told:           map[string]bool{},
		reported:       map[string]bool{},
		replays:        map[string]*threadReplay{},
		carryBytes:     cfg.ACPCarryBytes(),
		history:        map[string]*sessHistory{},
		turnText:       map[string][]byte{},
		turnProvider:   map[string]string{},
		turnActive:     map[string]bool{},
		toolTitle:      map[string]map[string]string{},
		needPreamble:   map[string]bool{},
		echoPreamble:   map[string]string{},
	}
}

// hooks wires the controller into the acpproxy.
func (c *Control) Hooks() *acpproxy.Hooks {
	return &acpproxy.Hooks{
		DesktopOptions:        c.DesktopOptions,
		ToEditor:              c.toEditor,
		ReplayFailure:         c.maybeRecoverAuthentication,
		SessionReady:          c.sessionReady,
		InjectedResponse:      c.injectedResponse,
		OptionalSetting:       c.optionalSetting,
		ChildReset:            c.childReset,
		Initialized:           c.initialized,
		FromEditor:            c.fromEditor,
		SwitchSetting:         c.switchSetting,
		MCPOmitted:            c.mcpOmitted,
		PromptForwarded:       c.promptForwarded,
		PromptHeld:            c.promptHeld,
		PromptCancelled:       c.promptCancelled,
		AutoReply:             c.autoReply,
		ResumePrompt:          c.resumePrompt,
		ShouldRecreateSession: c.shouldRecreateSession,
		SelectProvider:        c.SelectProvider,
		SessionRecreated:      c.sessionRecreated,
		SessionClosed:         c.sessionClosed,
		SessionEnded:          c.sessionEnded,
	}
}

func (c *Control) clearSessionActive(session string) {
	c.mu.Lock()
	delete(c.cached, session)
	delete(c.nativeCache, session)
	delete(c.recreate, session)
	delete(c.lastPrompt, session)
	delete(c.resend, session)
	delete(c.heldChunk, session)
	delete(c.waits, session)
	delete(c.reported, session)
	delete(c.replays, session)
	delete(c.turnText, session)
	delete(c.turnProvider, session)
	delete(c.turnActive, session)
	delete(c.toolTitle, session)
	delete(c.echoPreamble, session)
	for id, sid := range c.promptSession {
		if sid == session {
			delete(c.promptSession, id)
		}
	}
	c.mu.Unlock()
}

func (c *Control) sessionClosed(session string) {
	c.clearSessionActive(session)
}

func (c *Control) sessionEnded(session string) {
	c.clearSessionActive(session)
	c.mu.Lock()
	delete(c.history, session)
	delete(c.needPreamble, session)
	c.mu.Unlock()
}

// sessionRecreated marks a session whose conversation did not carry across a restart (the proxy
// re-created it fresh — a provider switch, or a lost transcript): the next outgoing prompt gets
// the best-effort history preamble, whether that's a transparent resend or the editor's next message.
func (c *Control) sessionRecreated(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.recreate, session)
	c.needPreamble[session] = true
}

func (c *Control) shouldRecreateSession(session string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recreate[session]
}

// resumePrompt returns the prompt to transparently re-send for a session once its box is back after a
// rate-limit rotation/wait, or nil. This is deliberately a non-destructive peek: PromptForwarded
// consumes the flags only after the proxy writes the synthetic prompt to the still-current child.
//
// Known, accepted artifact (v3 waiver): the box that died on the limit usually persisted this prompt
// as a dangling user turn in the adapter's OWN session transcript before erroring, so after the
// replayed session/load the resend leaves that stored transcript with the user message twice.
// Removing it would mean racing surgery on the adapter's private session JSONL for zero functional
// gain: the duplicate never renders in the editor (the resend reuses the editor's original request,
// and replay drops the adapter's history re-stream — TestProxyReplayDropsHistoryRestream), and the
// model treats an adjacent identical user message benignly, so multi-turn use is unaffected.
func (c *Control) resumePrompt(session string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.resend[session] {
		return nil
	}
	prompt := c.lastPrompt[session]
	if len(prompt) == 0 {
		return nil
	}
	// Preserve visible partial output before rendering context for a replacement provider. This
	// history mutation is intentionally durable across a superseded candidate; only the resend and
	// preamble flags wait for confirmed prompt admission.
	c.closeProviderTurnLocked(session, c.lead)
	// The restart that triggered this resend may have re-created the session (a cross-provider
	// rotation): the resent prompt is then the first into a fresh thread, so it carries the
	// history preamble. Do not consume the flag until PromptForwarded confirms admission.
	if c.needPreamble[session] && len(prompt) > 0 {
		if pre := c.preambleLocked(session, promptText(prompt) != ""); pre != "" {
			prompt = wrapPromptLine(prompt, pre)
		}
	}
	return prompt
}

// selection returns one consistent snapshot for resolver and toolbar reads.
func (c *Control) selection() Selection {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sel
}

// currentModel is coop's chosen model for the lead. Read under the lock because a set of Coop's
// synthesized models-field dropdown mutates it from the editor goroutine while the box→editor
// goroutine reads it to render the toolbar.
func (c *Control) currentModel() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.model
}

// presetRotation returns the active preset's model-ladder rotation, built once per preset from the
// preset's lead ladder (expandLadder — the SAME targets `coop loop` cycles). Returns nil for a plain
// session or when the ladder can't be expanded. The preset owns the full target, including any
// cross-provider and account fan-out. Its cursor and per-target limits persist across respawns.
func (c *Control) presetRotation() *ladder.Rotation {
	sel := c.selection()
	if sel.Preset == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rot != nil && c.rotFor == sel {
		return c.rot
	}
	c.rotFor, c.rot = sel, nil
	p, err := preset.Load(c.repo, c.cfg.GlobalPresetsDir(), sel.Preset)
	if err != nil {
		return nil
	}
	if c.host.CheckPresetAccounts != nil && c.host.CheckPresetAccounts(c.cfg, c.repo, p) != nil {
		return nil
	}
	rungs := slices.Clone(p.LeadTargets)
	// The whole ladder, cross-provider rungs included: the respawn env carries a full target,
	// so a rung on another provider swaps the lead (the proxy re-creates the session there and
	// the conversation is carried best-effort as a text preamble). Account fan-out is part of
	// expandLadder, so the preset remains authoritative for every rung.
	targets, err := c.host.ExpandLadder(c.cfg, p.Lead().Provider, rungs)
	if err != nil || len(targets) == 0 {
		return nil
	}
	c.rot = ladder.NewRotation(targets)
	return c.rot
}

// spawnTarget resolves what the NEXT box spawn runs — the full target (provider, model,
// account) the factory exports as COOP_ACP_TARGET, plus the preset whose roles mount — and
// re-derives the control's per-lead state when the provider changes hands (a manual plain-provider
// switch or a cross-provider preset rung). ok=false only when the
// selection is unrecognizable (the factory then spawns on the launch args alone).
func (c *Control) SpawnTarget() (t agents.Target, presetName string, ok bool) {
	return c.spawnTarget(true)
}

// PeekSpawnTarget is what SpawnTarget would return now, without changing anything: a box prepared
// ahead of the next spawn is checked against it. ok is also false when the next spawn hands the lead
// to another provider — that spawn re-derives the lead's state first, so nothing can be prepared for it.
func (c *Control) PeekSpawnTarget() (t agents.Target, presetName string, ok bool) {
	return c.spawnTarget(false)
}

// spawnTarget resolves the next spawn; commit records it, as a spawn does.
func (c *Control) spawnTarget(commit bool) (t agents.Target, presetName string, ok bool) {
	sel := c.selection()
	var rot *ladder.Rotation
	if sel.Preset != "" {
		rot = c.presetRotation() // locks internally — resolve before taking c.mu
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case sel.Preset != "":
		if rot != nil {
			t = rot.Active() // the active ladder rung — provider included (a cross-provider rung swaps the lead)
		} else {
			// No rotation means either no signed-in rungs or an unloadable preset. The inner
			// still mounts the preset's roles and applies this target last.
			provider := c.presetLead(sel.Preset, c.lead)
			t = agents.Target{Provider: provider}
		}
	default:
		provider := sel.Provider
		if provider == "" {
			provider = c.lead
		}
		if provider == "" || !commit && provider != c.lead {
			return agents.Target{}, "", false
		}
		// Retarget before resolving Auto: autoAccount and accounts belong to the provider that will
		// actually spawn. Resolving first can leak claude@work into a Codex switch.
		c.retargetLocked(provider)
		// Each provider retains its own last accepted plain target. Switching providers changes the
		// capability namespace without discarding the choice to restore when the user switches back.
		// Read it even when provider == c.lead: leaving a preset on its effective provider is a
		// same-provider transition, but its ladder target must not leak into the plain selection.
		pref, ok := c.plainTargets[provider]
		if !ok {
			pref = c.configPreference(provider)
			if commit {
				c.plainTargets[provider] = pref
			}
		}
		if commit {
			c.model = pref.Model
		}
		model, effort := pref.Model, pref.Effort
		t = agents.Target{Provider: provider, Model: model, Effort: effort, Fast: pref.Fast}
		account := sel.Account
		if account == "" {
			account = c.autoAccount
			if account == "" && len(c.accounts) > 0 {
				account = c.accounts[0]
				if commit {
					c.autoAccount = account
				}
			}
		}
		if account != "" {
			t.Accounts = []string{account}
		}
	}
	if !commit && t.Provider != c.lead {
		return agents.Target{}, "", false
	}
	c.retargetLocked(t.Provider)
	if t.Model == "" {
		t.Model = c.cfg.ModelFor(t.Provider)
	}
	if t.Effort == "" {
		t.Effort = c.cfg.EffortFor(t.Provider)
	}
	if commit {
		c.target = t
	}
	return t, sel.Preset, true
}

// retargetLocked re-derives the per-lead state when the next spawn's provider differs from the
// current lead: the selector's credential list, the auto-rotation accounts, and the set-model
// latch all belong to the NEW lead. Provider-scoped target choices and cooldowns stay available so
// switching away and back restores the user's last accepted model/effort without retrying a cooling
// login. Called with c.mu held.
func (c *Control) retargetLocked(provider string) {
	if provider == "" || provider == c.lead {
		return
	}
	c.lead = provider
	c.accounts = c.networkAccountsFor(provider)
	c.creds = slices.Clone(c.accounts)
	c.autoAccount = ""
	if c.plainTargets == nil {
		c.plainTargets = map[string]targetPreference{}
	}
	pref, ok := c.plainTargets[provider]
	if !ok {
		pref = c.configPreference(provider)
		c.plainTargets[provider] = pref
	}
	c.model = pref.Model
	c.target = agents.Target{Provider: provider, Model: pref.Model, Effort: pref.Effort, Fast: pref.Fast}
	c.leadUsesSetModel = false
}

// Cooling reports whether an account is still waiting out a rate limit. A warm box is never started on
// one: its spawn would sleep until the reset, and pool shutdown waits for every spawn in flight.
func (c *Control) Cooling(provider, account string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limited[accountLimitKey(provider, account)].After(time.Now())
}

// waitForReset blocks until a rate-limited credential's reset passes (or ctx is done), so a respawn the
// wait-for-reset path pointed at a still-cooling account only starts once it's usable. A no-op for an
// account that isn't limited — the common case, including a normal rotation to a free account.
func (c *Control) WaitForReset(ctx context.Context, provider, cred string) {
	c.mu.Lock()
	until := c.limited[accountLimitKey(provider, cred)]
	c.mu.Unlock()
	c.sleepUntilReset(ctx, until, "credential "+cred)
}

// waitForPresetRung blocks until the active preset rung's rate limit resets (the all-rungs-limited wait
// path — rotatePreset advanced the cursor to the soonest-resetting rung), mirroring waitForReset for a
// credential. A no-op when the rung is already free (a normal rotation to a fresh rung).
func (c *Control) WaitForPresetRung(ctx context.Context) {
	c.mu.Lock()
	var until time.Time
	label := "preset rung"
	if c.rot != nil {
		t := c.rot.Active()
		until, label = c.rot.LimitedUntil(t.String()), "preset rung "+t.String()
	}
	c.mu.Unlock()
	c.sleepUntilReset(ctx, until, label)
}

// sleepUntilReset blocks until `until` passes (capped at ladder.LimitMaxWait) or ctx is done; a
// no-op when until is zero or already past. Shared by the credential and preset wait-for-reset paths, so a respawn
// pointed at a still-cooling target only starts once it's usable.
func (c *Control) sleepUntilReset(ctx context.Context, until time.Time, label string) {
	now := time.Now()
	d := until.Sub(now)
	if d <= 0 {
		return
	}
	deadline := until
	if d > ladder.LimitMaxWait { // bound a far-future reset so a bad value can't strand the respawn
		deadline, d = now.Add(ladder.LimitMaxWait), ladder.LimitMaxWait
	}
	acpproxy.Trace("waiting %s for %s to reset before spawning", d.Round(time.Second), label)
	// Re-check against the wall clock on short ticks (shared with the loop's sleepForLimit): a
	// laptop suspend freezes the monotonic clock, so a single long timer would resume on wake still
	// counting the closed time and over-wait past the reset.
	ladder.WaitUntilWall(deadline, ladder.LimitTickCap, time.Now, ctx.Done(), nil)
}

// toEditor rewrites an agent→editor line. On any object carrying configOptions/modes (a
// session/new|load|resume result or a ConfigOptionUpdate notification), it drops the mode+subagent
// dropdowns and the modes mirror, defaults the model to coop's, and prepends coop's selector. It also
// watches for authentication/rate-limit errors and auto-rotates when possible (restart=true).
func (c *Control) toEditor(line []byte) (out []byte, restart bool) {
	released, rest, reopenAnswer := c.filterReplay(line)
	if rest != nil {
		out, restart = c.lineToEditor(rest)
	}
	if len(released) != 0 {
		out = append(released, out...)
	}
	// A new thread hears where to open the box, how its network is limited and what needs fixing. A
	// reopened one heard it before its request went out, and that answer's sessionId, when it has one,
	// can be the native id.
	if rest != nil && !reopenAnswer {
		out = append(slices.Clip(out), c.startNoticeFor(rest)...)
	}
	return out, restart
}

func (c *Control) lineToEditor(line []byte) (out []byte, restart bool) {
	targetResult := c.commitNativeTarget(line)
	if targetResult.tracked && targetResult.change.translated {
		return c.translatedModelResponse(line, targetResult), targetResult.restart
	}
	c.clearPreambleOnTerminal(line)
	if filtered, matched := c.filterPreambleEcho(line); matched {
		if len(filtered) == 0 {
			return nil, false
		}
		line = filtered
	}
	line = c.reportedTurnFailure(line)
	// Authentication failure is target health, not an adapter-owned editor flow: Coop credentials are
	// mounted before launch. Rotate a plain automatic account, or keep a preset/pin exact and replace
	// the generic error with its login command. This also drops a duplicate auth-required chunk.
	if rewritten, restart, handled := c.maybeRecoverAuthentication(line); handled {
		return rewritten, restart
	}
	// A rate-limit error → rotate to a free account (or wait for the nearest reset) and re-send the
	// prompt transparently; maybeRotate also drops any buffered rate-limit notice for that turn.
	if rewritten, rotated := c.maybeRotate(line); rotated {
		return rewritten, true
	}
	line = acpproxy.HideAuthenticationMethods(line)
	// Buffer a rate-limit notice chunk until the turn's outcome is known — suppressed if the turn then
	// rate-limits (a seamless resend), flushed otherwise. This never drops a legit chunk that merely
	// mentions "rate limit"/"quota"/429, because a chunk is only dropped when a rate-limit error follows.
	if hold, flush := c.chunkGate(line); hold {
		return nil, false
	} else if flush != nil {
		c.captureTurnFrames(flush)
		c.captureTurn(line)
		out = append(flush, c.rewriteToEditor(line)...)
	} else {
		c.captureTurn(line)
		out = c.rewriteToEditor(line)
	}
	if notice := c.noticeFor(line); notice != nil {
		out = append(notice, out...)
	}
	return out, false
}

// maybeRecoverAuthentication turns a terminal authentication failure into Coop's credential policy.
// An automatic plain account advances once through the runnable accounts. Presets and pinned plain
// accounts stay on their exact target: preset ladders are rate-limit fallbacks, so auth must never
// silently change the answering provider. A correlated Auto prompt is resent after restart; every
// non-rotating path names the exact `coop login` recovery command.
func (c *Control) maybeRecoverAuthentication(line []byte) (out []byte, restart, handled bool) {
	if !bytes.Contains(line, []byte(`"error"`)) || !authenticationError(line) {
		return nil, false, false
	}
	var response struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(line, &response) != nil || len(response.ID) == 0 {
		return nil, false, false
	}

	sel := c.selection()
	c.mu.Lock()
	provider := c.lead
	accounts := slices.Clone(c.accounts)
	session := c.promptSession[string(response.ID)]
	delete(c.promptSession, string(response.ID))
	superseded := c.supersededLocked(session, response.ID)
	canResend := session != "" && len(c.lastPrompt[session]) > 0
	if session != "" {
		delete(c.heldChunk, session)
		delete(c.turnActive, session)
	}
	currentAccount := sel.Account
	if sel.Preset != "" {
		currentAccount = c.target.Account()
	}
	if currentAccount == "" {
		currentAccount = c.autoAccount
	}
	if currentAccount == "" && len(accounts) > 0 {
		currentAccount = accounts[0]
	}
	c.mu.Unlock()
	if c.offline {
		// An offline box reaches no provider, so the failed check says nothing about the sign-in on
		// the host and no other account could pass it: rotating or asking for coop login would mislead.
		return rewriteErrorMessage(line, offlineAuthenticationText(provider)), false, true
	}
	if currentAccount == "" {
		currentAccount = c.cfg.ActiveProfile(provider)
	}

	if sel.Preset != "" || superseded {
		return rewriteAuthenticationRecovery(line, provider, currentAccount), false, true
	}

	// Account == "" is the explicit Auto policy. Track the concrete replacement separately so the UI
	// remains Auto and each signed-in account is tried at most once instead of silently becoming pinned.
	if sel.Account == "" {
		now := time.Now()
		c.mu.Lock()
		if c.authFailed == nil {
			c.authFailed = map[string]bool{}
		}
		c.authFailed[accountLimitKey(provider, currentAccount)] = true
		var next, earliest string
		var earliestReset time.Time
		for _, account := range accounts {
			if account == currentAccount || c.authFailed[accountLimitKey(provider, account)] {
				continue
			}
			until := c.limited[accountLimitKey(provider, account)]
			if !until.After(now) {
				next = account
				break
			}
			if earliest == "" || until.Before(earliestReset) {
				earliest, earliestReset = account, until
			}
		}
		if next == "" {
			next = earliest // all remaining accounts are cooling; the factory waits for the soonest
		}
		if next != "" {
			c.autoAccount = next
		}
		c.mu.Unlock()
		if next != "" {
			if canResend {
				acpproxy.Trace("authentication failed on %s@%s: rotating to %s + auto-resending", provider, currentAccount, next)
				return c.resendAfterRotation(session, nil), true, true
			}
			msg := fmt.Sprintf("%s\n\nco:op switched this session to %s. Send your last message again.",
				signInText(provider, currentAccount), agents.DisplayTarget(loginTarget(provider, next)))
			return append(rewriteErrorMessage(line, msg), c.resendAfterRotation("", nil)...), true, true
		}
	}
	return rewriteAuthenticationRecovery(line, provider, currentAccount), false, true
}

// supersededLocked reports whether session has a newer prompt than the one that just failed. Only the
// newest can be sent again, so the older one's failure is its answer, and the newest one's own outcome
// decides whether to move to another account. Called with c.mu held.
func (c *Control) supersededLocked(session string, id json.RawMessage) bool {
	last := c.lastPrompt[session]
	if len(last) == 0 {
		return false
	}
	var newest struct {
		ID json.RawMessage `json:"id"`
	}
	return json.Unmarshal(last, &newest) == nil && !bytes.Equal(newest.ID, id)
}

// loginTarget is what coop login takes for an account; no account is the built-in default one.
func loginTarget(provider, account string) string {
	if account == "" {
		account = config.DefaultProfile
	}
	return agents.LoginTarget(provider, account)
}

func rewriteAuthenticationRecovery(line []byte, provider, account string) []byte {
	// Authentication is not a usage limit: the account has to be signed in again on the HOST,
	// where the credential lives, and no wait or resend will fix it.
	return rewriteErrorMessage(line, signInText(provider, account))
}

// offlineAuthenticationText explains a failed sign-in check in a session started with --egress
// offline, where the agent cannot reach its provider at all.
func offlineAuthenticationText(provider string) string {
	name, vendor := provider, "its provider"
	if ag, ok := agents.Get(provider); ok {
		name, vendor = ag.DisplayName(), ag.Vendor()
	}
	return fmt.Sprintf("An offline session cannot reach %s, which %s needs. Start it without --egress offline.", vendor, name)
}

// signInText names the account to sign in to and the command that does it.
func signInText(provider, account string) string {
	target := loginTarget(provider, account)
	return fmt.Sprintf("Sign in to %s on the host:\n\n%s", agents.DisplayTarget(target), CodeBlock(agents.LoginCommand(target)))
}

type nativeTargetResult struct {
	change   nativeTargetChange
	tracked  bool
	latest   bool
	success  bool
	accepted string
	restart  bool
}

func nativeTargetKey(provider, field string) string {
	return provider + "\x00" + field
}

// armPromptResendsLocked keeps already-admitted turns alive across an intentional child replacement,
// and returns their sessions. Called with c.mu held.
func (c *Control) armPromptResendsLocked(reason string) (armed []string) {
	for id, sid := range c.promptSession {
		if c.lastPrompt[sid] == nil || c.supersededLocked(sid, json.RawMessage(id)) {
			continue
		}
		armed = append(armed, sid)
		c.resend[sid] = true
		delete(c.turnActive, sid)
		delete(c.echoPreamble, sid)
		delete(c.heldChunk, sid)
		acpproxy.Trace("%s: re-sending the in-flight prompt %s for session %s after the swap", reason, id, sid)
	}
	slices.Sort(armed)
	return armed
}

// resendAfterRotation arms session's failed prompt, if any, for the box that replaces this one, and with
// it every prompt this box was still answering for another thread: the replacement ends those turns too.
// It returns each thread's new toolbar and notice.
func (c *Control) resendAfterRotation(session string, notice func(session string) []byte) (out []byte) {
	c.mu.Lock()
	sessions := c.armPromptResendsLocked("rotation")
	if session != "" {
		c.resend[session] = true
		sessions = append([]string{session}, sessions...)
	}
	c.mu.Unlock()
	for _, sid := range sessions {
		out = append(out, c.configOptionUpdate(sid)...)
		if notice != nil {
			out = append(out, notice(sid)...)
		}
	}
	return out
}

func (c *Control) registerNativeTarget(id, field, value, session string, translated bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nativeSequence++
	change := nativeTargetChange{
		field: field, value: value, provider: c.lead, session: session,
		sequence: c.nativeSequence, translated: translated,
	}
	c.nativePending[id] = change
	c.nativeLatest[nativeTargetKey(change.provider, change.field)] = change.sequence
}

// ObserveNativeTargetRequest records only adapter-owned model and effort sets for a fixed fork.
// The fork supervisor leaves the request and the native toolbar untouched.
func (c *Control) ObserveNativeTargetRequest(line []byte) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
			ModelID   string `json:"modelId"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &request) != nil {
		return
	}
	switch request.Method {
	case "session/set_config_option":
		c.trackNativeOption(request.ID, request.Params.ConfigID, request.Params.Value, request.Params.SessionID)
	case "session/set_model":
		if len(request.ID) > 0 {
			c.registerNativeTarget(string(request.ID), "model", request.Params.ModelID, request.Params.SessionID, false)
		}
	}
}

// ObserveNativeTargetResponse commits a choice only after the adapter accepts it.
func (c *Control) ObserveNativeTargetResponse(line []byte) []byte {
	c.commitNativeTarget(line)
	c.finishForwardedTurn(line)
	if notice := c.noticeFor(line); notice != nil {
		return append(notice, line...)
	}
	return line
}

func (c *Control) trackNativeOption(id json.RawMessage, configID, value, session string) {
	if len(id) == 0 {
		return
	}
	field := ""
	switch configID {
	case "model":
		field = "model"
	case "effort", "reasoning_effort":
		field = "effort"
	case "fast", "fast-mode": // Claude's fast mode ("on", "off") and codex-acp's speed ("off", "fast", "ultrafast")
		field = "fast"
	}
	if field != "" {
		c.registerNativeTarget(string(id), field, value, session, false)
	}
}

func (c *Control) commitNativeTarget(line []byte) nativeTargetResult {
	c.mu.Lock()
	waiting := len(c.nativePending) > 0
	c.mu.Unlock()
	if !waiting {
		return nativeTargetResult{} // almost every line of a turn: nothing to match, so nothing to decode
	}
	var response struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &response) != nil || len(response.ID) == 0 || response.Method != "" ||
		(len(response.Result) == 0 && (len(response.Error) == 0 || string(response.Error) == "null")) {
		return nativeTargetResult{}
	}
	c.mu.Lock()
	change, ok := c.nativePending[string(response.ID)]
	delete(c.nativePending, string(response.ID))
	result := nativeTargetResult{change: change, tracked: ok}
	if ok {
		key := nativeTargetKey(change.provider, change.field)
		result.latest = c.nativeLatest[key] == change.sequence
		if result.latest {
			delete(c.nativeLatest, key)
		}
		hasError := len(response.Error) > 0 && string(response.Error) != "null"
		activeProvider := c.sel.Preset == "" && c.lead == change.provider && c.target.Provider == change.provider
		newerPending := c.hasNewerNativeTargetLocked(key, change.sequence)
		sequenceCanWin := result.latest || (!newerPending && change.sequence > c.nativeAccepted[key])
		restartRequired := sequenceCanWin && activeProvider && change.translated && hasError && modelRestartSuggested(response.Error)
		result.success = !hasError || restartRequired
		if c.plainTargets == nil {
			c.plainTargets = map[string]targetPreference{}
		}
		pref := c.plainTargets[change.provider]
		if result.success && change.sequence > c.nativeAccepted[key] {
			c.nativeAccepted[key] = change.sequence
			switch change.field {
			case "model":
				pref.Model = change.value
			case "effort":
				pref.Effort = change.value
			case "fast":
				pref.Fast = change.value == "on" || change.value == "fast"
				pref.Ultrafast = change.value == "ultrafast"
			}
			c.plainTargets[change.provider] = pref
		}
		effective := result.latest || (result.success && !newerPending && c.nativeAccepted[key] == change.sequence)
		if effective && activeProvider {
			switch change.field {
			case "model":
				c.model = pref.Model
				c.target.Model = pref.Model
			case "effort":
				c.target.Effort = pref.Effort
			case "fast":
				c.target.Fast = pref.Fast
			}
		}
		result.restart = restartRequired
		if result.restart {
			if c.recreate == nil {
				c.recreate = map[string]bool{}
			}
			// The selected launch model owns the replacement child, so every active session on
			// that child must move to a fresh native session, not only the toolbar that changed it.
			for session := range c.nativeCache {
				c.recreate[session] = true
			}
			c.recreate[change.session] = true
			clear(c.waits)
			c.armPromptResendsLocked("model migration to " + change.value)
		}
		if change.field == "model" {
			result.accepted = pref.Model
		} else {
			result.accepted = pref.Effort
		}
	}
	c.mu.Unlock()
	return result
}

// hasNewerNativeTargetLocked reports whether an unresolved request for key must still get the last
// word. Responses can arrive in either order, so the latest request may reject before an older valid
// choice succeeds. Called with c.mu held after the current response was removed from nativePending.
func (c *Control) hasNewerNativeTargetLocked(key string, sequence uint64) bool {
	for _, pending := range c.nativePending {
		if pending.sequence > sequence && nativeTargetKey(pending.provider, pending.field) == key {
			return true
		}
	}
	return false
}

func (c *Control) childReset() {
	c.mu.Lock()
	c.nativePending = map[string]nativeTargetChange{}
	c.nativeLatest = map[string]uint64{}
	for session, provider := range c.turnProvider {
		if c.resend[session] {
			continue // an intentional retry owns this partial and resumes it on the replacement child
		}
		if len(c.turnText[session]) > 0 {
			c.appendHistoryLocked(session, provider, "assistant", string(c.turnText[session]))
		}
		delete(c.turnText, session)
		delete(c.turnProvider, session)
		delete(c.toolTitle, session)
		delete(c.heldChunk, session)
		delete(c.waits, session)
	}
	c.promptSession = map[string]string{}
	c.turnActive = map[string]bool{}
	c.echoPreamble = map[string]string{}
	for _, replay := range c.replays {
		replay.restart() // a parked reopen is forwarded again, and its answer is still to come
	}
	c.mu.Unlock()
}

// rewriteToEditor applies coop's toolbar rewrite: on any object carrying configOptions/modes (a
// session/new|load|resume result or a config_option_update) it drops the mode+subagent dropdowns and the
// modes mirror, defaults the model to coop's (and a session/new answer's effort to the target's, see
// retargetSettings), and prepends coop's selector. On a session result that
// carries NO configOptions (an adapter may expose only `models`, or neither) it still injects Coop's
// selector, so the credential/preset switcher appears for every agent. Other lines pass through.
func (c *Control) rewriteToEditor(line []byte) []byte {
	// Fast path: only session/new|load|resume results (a result WITH a sessionId, or a load's model
	// state) and config_option_update notifications carry a toolbar, so skip parsing the (often large)
	// prompt/tool-call traffic entirely.
	isSessionResult := bytes.Contains(line, []byte(`"sessionId"`)) && bytes.Contains(line, []byte(`"result"`))
	if !isSessionResult && !bytes.Contains(line, []byte("configOptions")) && !bytes.Contains(line, []byte(`"modes"`)) &&
		!bytes.Contains(line, []byte(`"currentModelId"`)) {
		return line
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return line
	}
	for _, key := range []string{"result", "params"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) != nil {
			continue
		}
		// configOptions ride two shapes: directly on a session/new|load|resume RESULT (result.configOptions,
		// beside a modes mirror), or nested in a config_option_update NOTIFICATION (params.update.
		// configOptions) — which the adapter pushes on a mid-session change AND coop's replay rebuilds after
		// a box swap. Rewrite wherever they sit, so coop's selectors plus stripped mode/agent and model
		// retargeting survive both; missing the nested shape dropped the coop toolbar after a switch.
		sid := sessionIDOf(inner)
		changed := false
		if _, hasModes := inner["modes"]; hasModes {
			delete(inner, "modes") // coop is always yolo; no permission-mode dropdown
			changed = true
		}
		if _, hasCO := inner["configOptions"]; hasCO {
			options := c.rewriteConfigOptions(inner["configOptions"], inner["models"], sid, false)
			if key == "result" && sid != "" {
				// Only a session/new answer: its options predate the settings sessionReady sends next. A
				// notification or a set_config_option answer already holds the adapter's current values,
				// and the target they would be pointed at can lag the change that produced them.
				options = c.retargetSettings(options)
			}
			inner["configOptions"] = c.editorOptions(options)
			changed = true
		} else if key == "result" && sid != "" {
			// A session/new|load|resume result with no configOptions. Coop still owns the toolbar, so
			// synthesize one from an empty set
			// (rewriteConfigOptions prepends coop's selectors, plus a model select when the result carries a
			// `models` field); without this the credential/preset switcher never appears for those agents
			// (the original missing-toolbar failure).
			inner["configOptions"] = c.editorOptions(c.rewriteConfigOptions(json.RawMessage("[]"), inner["models"], sid, false))
			changed = true
		} else if rewrote := c.rewriteUpdateConfigOptions(inner["update"], sid); rewrote != nil {
			inner["update"] = rewrote
			changed = true
		}
		if key == "result" {
			if models := c.retargetModels(inner["models"]); models != nil {
				inner["models"] = models
				changed = true
			}
		}
		if !changed {
			continue
		}
		if nb, err := json.Marshal(inner); err == nil {
			m[key] = nb
			if out, err := json.Marshal(m); err == nil {
				return append(out, '\n')
			}
		}
	}
	return line
}

// rewriteUpdateConfigOptions rewrites a session/update notification's nested update.configOptions —
// the config_option_update shape the adapter pushes on a mid-session change, and the one coop's replay
// rebuilds after a box swap. Returns the re-marshalled update object, or nil when there's no update or
// it carries no configOptions (the caller then leaves the line untouched). Without this, a
// config_option_update bypasses coop's toolbar rewrite and its selectors vanish after a switch.
func (c *Control) rewriteUpdateConfigOptions(update json.RawMessage, sid string) json.RawMessage {
	if len(update) == 0 {
		return nil
	}
	var u map[string]json.RawMessage
	if json.Unmarshal(update, &u) != nil {
		return nil
	}
	if _, ok := u["configOptions"]; !ok {
		return nil
	}
	var replay bool
	_ = json.Unmarshal(u["coopReplay"], &replay)
	models := u["models"]
	delete(u, "coopReplay") // proxy-private replay metadata must not cross the editor boundary
	delete(u, "models")
	u["configOptions"] = c.editorOptions(c.rewriteConfigOptions(u["configOptions"], models, sid, replay))
	nb, err := json.Marshal(u)
	if err != nil {
		return nil
	}
	return nb
}

// maybeRotate handles a rate-limit error transparently, reusing the shared ladder.DetectLimit. A
// credential session rotates ACCOUNTS on the fixed model; a preset session rotates the lead's MODEL LADDER
// (fable→opus→…, via rotatePreset) — the step a persistent ACP session otherwise never takes, so a
// per-model limit isn't a dead end. Either way it correlates the error back to the prompt that
// triggered it and, if a free target exists, swaps to it and flags the prompt for an automatic re-send
// (returns nil,true — the error is swallowed, the turn completes on the new target); if none is free it
// points at the one that resets soonest, returns a "waiting" status (true, the factory blocks until the
// reset), and flags the same re-send. An account the person pinned has no other to move to: it waits for its
// own reset. Falls back to the switch-and-ask-to-resend note (or forwarding the error) when it can't identify
// the prompt. Returns (nil,false) to leave the line untouched.
func (c *Control) maybeRotate(line []byte) (out []byte, rotated bool) {
	if !bytes.Contains(line, []byte(`"error"`)) {
		return nil, false
	}
	sel := c.selection()
	var h struct {
		ID    json.RawMessage `json:"id"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &h) != nil || len(h.Error) == 0 {
		return nil, false
	}
	now := time.Now()
	c.mu.Lock()
	provider := c.lead
	currentAccount := sel.Account
	if currentAccount == "" {
		currentAccount = c.autoAccount
		if currentAccount == "" && len(c.accounts) > 0 {
			currentAccount = c.accounts[0]
		}
	}
	c.mu.Unlock()
	hint := ladder.ACPErrorLimitHint(h.Error, now.In(c.host.Timezone(c.cfg, c.repo)), ladder.ACPRateSignals(provider))
	if !hint.Limited || hint.OutputLimited {
		return nil, false
	}
	until := hint.ResetAt
	if until.IsZero() {
		until = now.Add(defaultLimitCooldown)
	}
	// Correlate the error (which carries only a request id) back to its session, so we can re-send that
	// prompt transparently. Drop the buffered rate-limit notice for this turn either way (never flush it).
	c.mu.Lock()
	session := c.promptSession[string(h.ID)]
	if c.supersededLocked(session, h.ID) {
		c.mu.Unlock()
		return nil, false
	}
	delete(c.promptSession, string(h.ID))
	canResend := session != "" && c.lastPrompt[session] != nil
	if session != "" {
		delete(c.heldChunk, session)
		delete(c.turnActive, session)
	}
	c.mu.Unlock()

	// A preset session rotates its model ladder (a rung is a model+account); a credential session
	// rotates accounts on the fixed model (below).
	if sel.Preset != "" {
		return c.rotatePreset(session, canResend, until, now)
	}

	// An account the person chose, in the target or in the Account menu, is the only one this session runs
	// on: its limit is a wait for its own reset, never a move to another account (Auto does that).
	var next string
	acct, at := currentAccount, until
	if sel.Account == "" {
		next = c.nextAccount(provider, currentAccount, until, now)
	} else {
		c.mu.Lock()
		c.limited[accountLimitKey(provider, currentAccount)] = until
		c.mu.Unlock()
	}
	if next != "" {
		c.clearWait(session) // a free rotation breaks the consecutive-wait chain
		c.mu.Lock()
		if sel.Account == "" {
			c.autoAccount = next
		} else if c.sel.Preset == "" { // a dropdown may have picked a preset since sel was read
			c.sel.Account = next
		}
		c.mu.Unlock()
		notice := func(session string) []byte {
			return c.statusMessage(session, fmt.Sprintf(
				"%s account %q reached its usage limit. Trying %s account %q. Your message will send automatically.",
				displayName(provider), currentAccount, displayName(provider), next))
		}
		if canResend {
			acpproxy.Trace("rate limit on %s@%s: rotating to %s + auto-resending", provider, currentAccount, next)
			return c.resendAfterRotation(session, notice), true
		}
		// Couldn't identify the prompt — fall back to switching + asking the user to resend.
		return append(rewriteErrorMessage(line, fmt.Sprintf("%s account %q reached its usage limit. Switched to %s account %q. Send your last message again.", displayName(provider), currentAccount, displayName(provider), next)),
			c.resendAfterRotation("", notice)...), true
	}

	// Nothing free right now: wait for the nearest reset, then re-send on that account. Needs a known
	// reset and a captured prompt; otherwise forward the error so the user can wait/retry themselves.
	if sel.Account == "" {
		acct, at = c.nearestReset(provider)
	}
	if acct == "" || !canResend {
		return nil, false
	}
	if c.bumpWait(session) > maxACPLimitWaits {
		// Enough silent respawn churn with no completed turn — hand the user the truth.
		c.clearWait(session)
		acpproxy.Trace("acp: %d consecutive all-limited waits — forwarding the limit error", maxACPLimitWaits)
		return nil, false
	}
	c.mu.Lock()
	if sel.Account == "" {
		c.autoAccount = acct
	} else if c.sel.Preset == "" { // a dropdown may have picked a preset since sel was read
		c.sel.Account = acct
	}
	c.mu.Unlock()
	acpproxy.Trace("rate limited with no account to move to: waiting for %s until %s + auto-resending", acct, at.Format(time.RFC3339))
	// Move the dropdown to the account we'll resume on, then the "waiting…" status line.
	return c.resendAfterRotation(session, func(session string) []byte {
		return c.waitStatus(session, provider, acct, at, now)
	}), true
}

// rotatePreset advances the active preset's model ladder on a rate limit: mark the current rung
// limited, switch to the next free rung (a different model and/or account) and re-send; or, when every
// rung is limited, point at the soonest-resetting rung and return a "waiting" status (the factory
// blocks on it before respawning). Forwards the raw error (nil,false) when the preset has a single rung
// — nothing to fail over to — or no prompt was captured to re-send. The box respawns on the new rung
// because the factory reads the active rotation target; the toolbar catches up through the replay's
// config_option_update, while the Preset selector stays unchanged.
func (c *Control) rotatePreset(session string, canResend bool, until, now time.Time) (out []byte, rotated bool) {
	rot := c.presetRotation()
	if rot == nil || !rot.Rotates() || !canResend {
		return nil, false
	}
	c.mu.Lock()
	prev := rot.Active()
	sleep, resetAt := rot.OnLimit(until, 0, now)
	next := rot.Active()
	c.mu.Unlock()
	if sleep <= 0 {
		c.clearWait(session) // a free rung breaks the consecutive-wait chain
		acpproxy.Trace("preset rate limit on %s: rotating to %s + auto-resending", prev, next)
		return c.resendAfterRotation(session, func(session string) []byte {
			return c.statusMessage(session, fmt.Sprintf(
				"%s reached its usage limit. Trying %s. Your message will send automatically.",
				agents.DisplayTarget(prev.String()), agents.DisplayTarget(next.String())))
		}), true
	}
	if c.bumpWait(session) > maxACPLimitWaits {
		c.clearWait(session)
		acpproxy.Trace("preset: %d consecutive all-limited waits — forwarding the limit error", maxACPLimitWaits)
		return nil, false
	}
	acpproxy.Trace("preset: all rungs rate limited — waiting for %s until %s + auto-resending", next, resetAt.Format(time.RFC3339))
	return c.resendAfterRotation(session, func(session string) []byte {
		return c.waitStatus(session, next.Provider, next.Account(), resetAt, now)
	}), true
}

// configOptionUpdate builds an ACP config_option_update notification (session/update carrying the full
// configOptions) with coop's current selector state rebuilt — so the editor's toolbar reflects an
// auto-switch coop made (a rate-limit rotation/wait), just as a manual switch's ack does. Falls back
// to just coop's selectors if this session's options weren't cached.
func (c *Control) configOptionUpdate(session string) []byte {
	upd := map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": session,
			"update": map[string]any{
				"sessionUpdate": "config_option_update",
				"configOptions": c.editorOptions(c.refreshSetup(session)),
			},
		},
	}
	b, _ := json.Marshal(upd)
	return append(b, '\n')
}

// nearestReset returns the signed-in account whose rate limit resets soonest (and when), or "" if none
// are marked limited. Used when no account is free right now: coop waits for this one, then re-sends.
func (c *Control) nearestReset(provider string) (account string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.accounts {
		t, ok := c.limited[accountLimitKey(provider, a)]
		if !ok {
			continue
		}
		if at.IsZero() || t.Before(at) {
			account, at = a, t
		}
	}
	return account, at
}

// waitStatus builds the one status line the editor shows while coop waits for a reset (no live
// countdown — the absolute time says when it resumes). It carries the editor's session id so the
// message lands in the right thread, and a coop messageId so the editor renders it.
func (c *Control) waitStatus(session, provider, account string, at, now time.Time) []byte {
	// A wait that resends by itself must not also tell the user to resend.
	text := fmt.Sprintf("Waiting for account %q on %s to reset its usage limit at %s (in %s). Your message will send automatically.",
		account, displayName(provider), at.Local().Format("Mon 15:04 MST"), formatWait(at.Sub(now)))
	return c.statusMessage(session, text)
}

// promptHeld is presentation only: the proxy still owns this unadmitted prompt.
func (c *Control) promptHeld(session string) []byte {
	c.mu.Lock()
	wait := c.boxWait
	c.mu.Unlock()
	if wait != "" {
		return c.statusMessage(session, wait)
	}
	provider, account, at := c.selectedCooldown()
	now := time.Now()
	if at.After(now) {
		return c.waitStatus(session, provider, account, at, now)
	}
	return nil
}

func (c *Control) selectedCooldown() (provider, account string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sel.Preset != "" && c.rot != nil {
		t := c.rot.Active()
		return t.Provider, t.Account(), c.rot.LimitedUntil(t.String())
	}
	account = c.sel.Account
	if account == "" {
		account = c.autoAccount
		if account == "" && len(c.accounts) > 0 {
			account = c.accounts[0]
		}
	}
	return c.lead, account, c.limited[accountLimitKey(c.lead, account)]
}

func (c *Control) statusMessage(session, text string) []byte {
	return acpproxy.SessionMessageLine(session, text)
}

// formatWait renders a wait as MM:SS, or Hh MMm once it's an hour or more.
func formatWait(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm", d/time.Hour, (d%time.Hour)/time.Minute)
	}
	return fmt.Sprintf("%02d:%02d", d/time.Minute, (d%time.Minute)/time.Second)
}

// chunkGate buffers a limit/auth notice chunk until the turn reveals whether it is duplicate error UI
// or real content. A limit notice is dropped by maybeRotate when transparent resend follows; an auth
// notice is dropped when its terminal auth error follows. Otherwise the notice is flushed when the turn
// produces real content or completes, or the adapter shows that the model wrote it (modelReplied) —
// never on any other intermediate bookkeeping notification. A single-rung
// preset (no failover to hide a limit notice behind) still shows its limit message immediately.
func (c *Control) chunkGate(line []byte) (hold bool, flush []byte) {
	// Holding applies only when a rotation could seamlessly resend (a credential session, or a
	// preset with a rotating ladder). The TERMINAL bookkeeping below runs for every selection kind
	// — a provider-only session must still forget completed prompts, or the map leaks.
	gated := false
	sel := c.selection()
	c.mu.Lock()
	hasAccounts, provider := len(c.accounts) > 0, c.lead
	c.mu.Unlock()
	if sel.Preset == "" && (sel.Account != "" || hasAccounts) {
		gated = true
	} else if sel.Preset != "" {
		if rot := c.presetRotation(); rot != nil && rot.Rotates() {
			gated = true
		}
	}
	if s, text, ok := agentChunk(line); ok {
		if authenticationRequired(text) || agents.AuthenticationFailure(provider, text) || reportedSignInFailure(provider, text) {
			c.mu.Lock()
			active := c.turnActive[s]
			if active {
				c.heldChunk[s] = append(c.heldChunk[s], line...)
			}
			c.mu.Unlock()
			if active {
				return true, nil
			}
		}
		if !gated { // nothing to rotate to, but a held auth notice above still goes out in place
			return false, c.takeHeld(s)
		}
		if hint := ladder.DetectLimit(text, time.Now()); hint.Limited && !hint.OutputLimited {
			c.mu.Lock()
			active := c.turnActive[s]
			if active {
				c.heldChunk[s] = append(c.heldChunk[s], line...) // copies line's bytes; safe to keep
			}
			c.mu.Unlock()
			if active {
				return true, nil
			}
			return false, nil
		}
		// A real (non-limit) content chunk in the same turn: the notice was a genuine warning the turn
		// spoke around, so flush it just ahead of the content.
		return false, c.takeHeld(s)
	}
	// The adapter showed that the model wrote the held text, so it is an answer and no notice.
	if s := modelReplied(provider, line); s != "" {
		return false, c.takeHeld(s)
	}
	// A prompt's TERMINAL response — result or error — releases any held notice for its session. (A
	// rate-limit error is intercepted by maybeRotate before chunkGate, so an error here is a non-limit
	// failure; without releasing on it the notice would be orphaned and the tracking would leak.) The
	// mapping is cleared by captureTurn after the released chunks are captured. Any OTHER notification
	// (usage_update, tool calls, …) leaves the buffer intact — see the doc above.
	if id := terminalResponseID(line); id != "" {
		c.mu.Lock()
		s := c.promptSession[id]
		c.mu.Unlock()
		if s != "" {
			if authenticationError(line) {
				c.takeHeld(s) // the terminal error is the editor-visible verdict; drop its duplicate chunk
				return false, nil
			}
			return false, c.takeHeld(s)
		}
	}
	return false, nil
}

func authenticationRequired(text string) bool {
	compact := ladder.CompactJSONName(text)
	return compact == "authrequired" ||
		compact == "authenticationfailed" ||
		strings.Contains(compact, "authenticationrequired") ||
		strings.Contains(compact, "notauthenticated") ||
		strings.Contains(compact, "signinrequired")
}

func authenticationError(line []byte) bool {
	var h struct {
		Error any `json:"error"`
	}
	// Numbers decode as json.Number, so a status an adapter reports as a number is read like text.
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	if decoder.Decode(&h) != nil || h.Error == nil {
		return false
	}
	foundExact, foundMessage := false, false
	ladder.WalkJSONStrings(h.Error, "", func(key, value string) {
		compactKey, compactValue := ladder.CompactJSONName(key), ladder.CompactJSONName(value)
		switch compactKey {
		case "reason", "errorkind", "type", "code":
			foundExact = foundExact || compactValue == "authrequired" || compactValue == "authenticationrequired" ||
				compactValue == "authenticationfailed" || compactValue == "notauthenticated"
		case "httpstatus":
			// The HTTP status the provider's service answered with, as an adapter reports it (the
			// pinned Grok client's data.http_status): a 401 is a login the service rejected.
			foundExact = foundExact || compactValue == "401"
		case "message":
			foundMessage = foundMessage || authenticationRequired(value)
		}
	})
	return foundExact || foundMessage
}

// reportedSignInFailure reports whether text is the adapter's own report that the provider refused its
// login, such as agy's "⚠ agent executor error: … API key not valid". An answer that merely quotes one
// is not such a report.
func reportedSignInFailure(provider, text string) bool {
	ag, _ := agents.Get(provider)
	reporter, ok := ag.(agents.ACPTurnErrorReporter)
	return ok && reporter.ACPTurnError(text) && agents.AuthenticationFailure(provider, "error: "+strings.TrimSpace(text))
}

// modelReplied returns the session whose latest message chunks line proves to be the model's own words,
// for an adapter that reports its failures in the same kind of chunk. Empty for any other line.
func modelReplied(provider string, line []byte) string {
	ag, _ := agents.Get(provider)
	reporter, ok := ag.(agents.ACPTurnErrorReporter)
	if !ok || !bytes.Contains(line, []byte(`"session/update"`)) {
		return ""
	}
	var update struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(line, &update) != nil || update.Method != "session/update" || !reporter.ACPModelReplied(update.Params) {
		return ""
	}
	var params struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(update.Params, &params)
	return params.SessionID
}

// reportedTurnFailure turns a turn that ended normally after the adapter reported a usage limit or a
// refused login in a message chunk (agy's "⚠ agent executor error: … RESOURCE_EXHAUSTED") into the
// JSON-RPC error it is from every other adapter, so the same recovery handles it. The chunk gate held
// that chunk because it reads as one; only the adapter's own failure report is turned, never an answer
// that merely mentions a quota.
func (c *Control) reportedTurnFailure(line []byte) []byte {
	id := terminalResponseID(line)
	if id == "" || bytes.Contains(line, []byte(`"error"`)) {
		return line
	}
	c.mu.Lock()
	session, provider := c.promptSession[id], c.lead
	held := c.heldChunk[session]
	c.mu.Unlock()
	ag, _ := agents.Get(provider)
	reporter, ok := ag.(agents.ACPTurnErrorReporter)
	if !ok || session == "" || len(held) == 0 {
		return line
	}
	for _, chunk := range bytes.Split(held, []byte("\n")) {
		_, text, ok := agentChunk(chunk)
		if !ok || !reporter.ACPTurnError(text) {
			continue
		}
		failure := map[string]any{"code": -32603, "message": strings.TrimSpace(text)}
		if !ladder.DetectLimit(text, time.Now()).Limited {
			if !reportedSignInFailure(provider, text) {
				continue
			}
			failure["data"] = map[string]any{"errorKind": "authentication_failed"}
		}
		out, err := json.Marshal(struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   any             `json:"error"`
		}{"2.0", json.RawMessage(id), failure})
		if err == nil {
			return append(out, '\n')
		}
	}
	return line
}

// takeHeld returns and clears a session's buffered limit/auth notice (empty when none).
func (c *Control) takeHeld(s string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	held := c.heldChunk[s]
	delete(c.heldChunk, s)
	return held
}

// bumpWait counts one more consecutive all-limited wait for session and returns the total;
// clearWait breaks the chain (a free rotation, a completed turn, or the give-up itself).
func (c *Control) bumpWait(s string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits[s]++
	return c.waits[s]
}

func (c *Control) clearWait(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.waits, s)
}

// agentChunk reports whether line is an agent_message_chunk session/update, returning its session id
// and streamed text.
func agentChunk(line []byte) (session, text string, ok bool) {
	if !bytes.Contains(line, []byte("agent_message_chunk")) {
		return "", "", false
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "session/update" || m.Params.Update.SessionUpdate != "agent_message_chunk" {
		return "", "", false
	}
	return m.Params.SessionID, m.Params.Update.Content.Text, true
}

// captureTurn accumulates the assistant side of the carried history: message chunks and
// one-line tool narration build the in-progress turn's narrative (tail-bounded), and a
// prompt's terminal response flushes it as one history entry. Runs AFTER maybeRotate and chunkGate,
// so a suppressed rate-limit notice is never captured; a held warning that proved legitimate is
// captured only when chunkGate releases it. A rate-limited turn's real partial narrative stays
// buffered and completes when the transparent resend re-runs the turn.
func (c *Control) captureTurn(line []byte) {
	if s, text, ok := agentChunk(line); ok {
		c.appendTurn(s, text)
		return
	}
	if s, narration, ok := c.toolNarration(line); ok {
		if narration != "" {
			c.appendTurn(s, narration)
		}
		return
	}
	c.finishForwardedTurn(line)
}

// A fixed fork keeps the provider's toolbar but still checkpoints its
// private workspace when the last admitted prompt receives a reply.
func (c *Control) finishForwardedTurn(line []byte) {
	if id := terminalResponseID(line); id != "" {
		c.mu.Lock()
		ended := false
		if s := c.promptSession[id]; s != "" {
			if len(c.turnText[s]) > 0 {
				c.appendHistoryLocked(s, c.turnProvider[s], "assistant", string(c.turnText[s]))
			}
			delete(c.turnText, s)
			delete(c.turnProvider, s)
			delete(c.turnActive, s)
			delete(c.toolTitle, s) // any tool call without a terminal update dies with its turn
			delete(c.echoPreamble, s)
			delete(c.waits, s) // a finished turn breaks the consecutive-wait chain
			ended = true
		}
		delete(c.promptSession, id)
		quiet := ended && len(c.turnActive) == 0
		c.mu.Unlock()
		if quiet && c.onTurnEnd != nil {
			c.onTurnEnd()
		}
	}
}

// captureTurnFrames captures newline-delimited frames released by chunkGate. ACP uses one JSON object
// per line; blank lines are ignored. Keeping this parser here ensures multiple held warning chunks are
// all represented if the turn continues normally.
func (c *Control) captureTurnFrames(lines []byte) {
	for _, line := range bytes.Split(lines, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) > 0 {
			c.captureTurn(line)
		}
	}
}

// closeProviderTurnLocked preserves already-visible partial output when a replacement provider takes
// over an in-flight turn. Called with c.mu held.
func (c *Control) closeProviderTurnLocked(session, provider string) {
	previous := c.turnProvider[session]
	if previous != "" && previous != provider {
		if len(c.turnText[session]) > 0 {
			c.appendHistoryLocked(session, previous, "assistant", string(c.turnText[session]))
		}
		delete(c.turnText, session)
		delete(c.toolTitle, session)
	}
}

// beginTurnLocked attributes subsequent assistant output to an admitted prompt's provider.
func (c *Control) beginTurnLocked(session, provider string) {
	c.closeProviderTurnLocked(session, provider)
	c.turnProvider[session] = provider
}

// promptForwarded runs at the proxy's post-gate admission boundary for both real editor prompts and
// synthetic resends. FromEditor owns raw user/history mutation; this hook owns only in-flight request
// correlation and assistant provenance, so a rejected target-setting chain cannot create phantom state.
func (c *Control) promptForwarded(line []byte, synthetic bool) {
	var h struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &h) != nil || h.Method != "session/prompt" || len(h.ID) == 0 || h.Params.SessionID == "" {
		return
	}
	c.mu.Lock()
	if synthetic {
		delete(c.resend, h.Params.SessionID)
		delete(c.needPreamble, h.Params.SessionID)
	}
	c.promptSession[string(h.ID)] = h.Params.SessionID
	if preamble := carriedPreamble(line); preamble != "" {
		c.echoPreamble[h.Params.SessionID] = preamble
	} else {
		delete(c.echoPreamble, h.Params.SessionID)
	}
	c.beginTurnLocked(h.Params.SessionID, c.lead)
	c.turnActive[h.Params.SessionID] = true
	c.mu.Unlock()
}

// filterPreambleEcho removes only the exact carry block Coop injected into an admitted prompt. Some
// adapters echo prompt content as a user message, session title, or prompt-queue entry; forwarding
// those makes the editor render Coop's synthetic context. Any real text and unknown fields around the
// exact block survive. The filter stays armed until the turn ends because one adapter may emit more
// than one echo form.
func (c *Control) filterPreambleEcho(line []byte) ([]byte, bool) {
	if !bytes.Contains(line, []byte("user_message_chunk")) && !bytes.Contains(line, []byte("session_info_update")) &&
		!bytes.Contains(line, []byte("_x.ai/queue/changed")) {
		return line, false
	}
	var message map[string]json.RawMessage
	var params map[string]json.RawMessage
	if json.Unmarshal(line, &message) != nil || json.Unmarshal(message["params"], &params) != nil {
		return line, false
	}
	var method, session string
	_ = json.Unmarshal(message["method"], &method)
	_ = json.Unmarshal(params["sessionId"], &session)
	if session == "" {
		return line, false
	}
	c.mu.Lock()
	preamble := c.echoPreamble[session]
	c.mu.Unlock()
	if preamble == "" {
		return line, false
	}
	if method == "_x.ai/queue/changed" {
		var entries []json.RawMessage
		if json.Unmarshal(params["entries"], &entries) != nil {
			return line, false
		}
		filtered := make([]json.RawMessage, 0, len(entries))
		matched := false
		var running string
		if json.Unmarshal(params["runningText"], &running) == nil && strings.Contains(running, preamble) {
			matched = true
			params["runningText"], _ = json.Marshal(strings.Replace(running, preamble, "", 1))
		}
		for _, raw := range entries {
			var entry map[string]json.RawMessage
			var kind, text string
			if json.Unmarshal(raw, &entry) == nil {
				_ = json.Unmarshal(entry["kind"], &kind)
				_ = json.Unmarshal(entry["text"], &text)
			}
			if kind == "prompt" && strings.Contains(text, preamble) {
				matched = true
				text = strings.Replace(text, preamble, "", 1)
				if text == "" {
					continue
				}
				entry["text"], _ = json.Marshal(text)
				encoded, err := json.Marshal(entry)
				if err != nil {
					return line, false
				}
				raw = encoded
			}
			filtered = append(filtered, raw)
		}
		if !matched {
			return line, false
		}
		// An empty queue still clears prior UI state and carries running/version metadata.
		params["entries"], _ = json.Marshal(filtered)
		message["params"], _ = json.Marshal(params)
		encoded, err := json.Marshal(message)
		if err != nil {
			return line, false
		}
		return append(encoded, '\n'), true
	}
	if method != "session/update" {
		return line, false
	}
	var update map[string]json.RawMessage
	if json.Unmarshal(params["update"], &update) != nil {
		return line, false
	}
	var kind string
	_ = json.Unmarshal(update["sessionUpdate"], &kind)
	switch kind {
	case "user_message_chunk":
		var content map[string]json.RawMessage
		if json.Unmarshal(update["content"], &content) != nil {
			return line, false
		}
		var text string
		_ = json.Unmarshal(content["text"], &text)
		if !strings.Contains(text, preamble) {
			return line, false
		}
		text = strings.Replace(text, preamble, "", 1)
		if text == "" {
			return nil, true
		}
		content["text"], _ = json.Marshal(text)
		update["content"], _ = json.Marshal(content)
	case "session_info_update":
		var title string
		_ = json.Unmarshal(update["title"], &title)
		match := preamble
		if !strings.Contains(title, match) {
			// Codex canonicalizes a multi-block prompt title by collapsing whitespace. Match only
			// the complete canonical form of the exact preamble we armed for this session.
			match = strings.Join(strings.Fields(preamble), " ")
		}
		if match == "" || !strings.Contains(title, match) {
			return line, false
		}
		title = strings.Replace(title, match, "", 1)
		if title == "" {
			delete(update, "title")
			if len(update) == 1 { // sessionUpdate itself carries no editor-visible information
				return nil, true
			}
		} else {
			update["title"], _ = json.Marshal(title)
		}
	default:
		return line, false
	}

	params["update"], _ = json.Marshal(update)
	message["params"], _ = json.Marshal(params)
	encoded, err := json.Marshal(message)
	if err != nil {
		return line, false
	}
	return append(encoded, '\n'), true
}

// clearPreambleOnTerminal runs before auth/rate-limit recovery can consume the prompt correlation
// and return early. Normal turn capture clears the same entry later; deletion is intentionally
// idempotent so every terminal path has one cleanup boundary.
func (c *Control) clearPreambleOnTerminal(line []byte) {
	id := terminalResponseID(line)
	if id == "" {
		return
	}
	c.mu.Lock()
	if session := c.promptSession[id]; session != "" {
		delete(c.echoPreamble, session)
	}
	c.mu.Unlock()
}

// appendTurn adds text to a session's in-progress turn narrative, keeping the TAIL when it
// overflows the entry cap — conclusions land last.
func (c *Control) appendTurn(session, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.turnActive[session] {
		return // startup/auth/status output outside an admitted prompt is not conversation history
	}
	if len(text) >= historyEntryBytes {
		c.turnText[session] = []byte(text[len(text)-historyEntryBytes:])
		return
	}
	buf := append(c.turnText[session], text...)
	if len(buf) > historyEntryBytes {
		buf = buf[len(buf)-historyEntryBytes:]
	}
	c.turnText[session] = buf
}

// toolNarration turns tool_call/tool_call_update session updates into one-line narrative for
// the carried history — "[tool] title — status" on the call's TERMINAL update. Titles arrive on
// the initial tool_call and are remembered per id (a terminal update may not repeat them). Tool
// PAYLOADS are deliberately excluded: results dominate transcripts, go stale across a provider
// switch, and the narrative ("read X, edited Y, tests green") is what actually carries.
func (c *Control) toolNarration(line []byte) (session, narration string, ok bool) {
	if !bytes.Contains(line, []byte("toolCallId")) {
		return "", "", false
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate string `json:"sessionUpdate"`
				ToolCallID    string `json:"toolCallId"`
				Title         string `json:"title"`
				Kind          string `json:"kind"`
				Status        string `json:"status"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "session/update" {
		return "", "", false
	}
	u := m.Params.Update
	if (u.SessionUpdate != "tool_call" && u.SessionUpdate != "tool_call_update") || u.ToolCallID == "" {
		return "", "", false
	}
	s := m.Params.SessionID
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.turnActive[s] {
		return s, "", true // tool/status chatter outside an admitted prompt is not conversation history
	}
	if u.Title != "" {
		if c.toolTitle[s] == nil {
			c.toolTitle[s] = map[string]string{}
		}
		c.toolTitle[s][u.ToolCallID] = u.Title
	}
	switch u.Status {
	case "completed", "failed", "cancelled":
	default:
		return s, "", true // remembered the title; nothing to narrate until the terminal update
	}
	title := c.toolTitle[s][u.ToolCallID]
	delete(c.toolTitle[s], u.ToolCallID)
	if title == "" {
		title = u.Kind
	}
	if title == "" {
		title = u.ToolCallID
	}
	const toolTitleBytes = 200
	if len(title) > toolTitleBytes {
		title = title[:toolTitleBytes] + "…"
	}
	return s, "\n[tool] " + title + " — " + u.Status + "\n", true
}

// appendHistoryLocked adds one carried-history entry (text already bounded by the caller for
// assistant turns; user prompts are head-bounded here), retaining the provider that actually owned
// the turn, and evicts the oldest entries past the session budget. Called with c.mu held.
func (c *Control) appendHistoryLocked(session, provider, role, text string) {
	if len(text) > historyEntryBytes {
		text = strings.Clone(text[:historyEntryBytes]) // the HEAD — a long user prompt leads with the ask
	}
	h := c.history[session]
	if h == nil {
		h = &sessHistory{}
		c.history[session] = h
	}
	h.entries = append(h.entries, histEntry{provider: provider, role: role, text: text})
	h.size += len(text)
	for h.size > c.carryBytes && len(h.entries) > 1 {
		h.size -= len(h.entries[0].text)
		h.entries[0] = histEntry{}
		h.entries = h.entries[1:]
		h.evicted = true
	}
}

// preambleLocked renders a session's carried history as the plain-text context block prepended
// to the first prompt after a re-create — labeled and honest about its fidelity. When omitCurrentUser
// is true, the latest USER entry is omitted wherever it sits: it is the message being (re)sent, and
// a provider switch can append visible partial assistant output after it. Called with c.mu held.
func (c *Control) preambleLocked(session string, omitCurrentUser bool) string {
	h := c.history[session]
	if h == nil {
		return ""
	}
	omitUser := -1
	if omitCurrentUser {
		for i := len(h.entries) - 1; i >= 0; i-- {
			if h.entries[i].role == "user" {
				omitUser = i
				break
			}
		}
	}
	entries := make([]histEntry, 0, len(h.entries))
	for i, e := range h.entries {
		if i != omitUser {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	providers := make([]string, 0, len(entries))
	lastProvider := ""
	for _, e := range entries {
		if e.provider != "" && e.provider != lastProvider {
			providers = append(providers, e.provider)
			lastProvider = e.provider
		}
	}
	origin := "the previous session"
	if len(providers) > 0 {
		origin = strings.Join(providers, ", then ")
	}
	b.WriteString(carriedBlockStart + origin + carriedBlockIntro)
	if h.evicted {
		b.WriteString("(…earlier context omitted — the carried history hit its budget…)\n\n")
	}
	lastProvider = ""
	for _, e := range entries {
		if e.provider != "" && e.provider != lastProvider {
			fmt.Fprintf(&b, "[provider] %s\n\n", e.provider)
			lastProvider = e.provider
		}
		// A replay takes the first end marker as the block's end, so a quoted one must not read as it.
		fmt.Fprintf(&b, "[%s] %s\n\n", e.role, strings.ReplaceAll(e.text, carriedBlockEnd, "--- end of carried text ---"))
	}
	b.WriteString(carriedBlockEnd)
	return b.String()
}

// promptText extracts the concatenated text blocks of a session/prompt line ("" when none).
func promptText(line []byte) string {
	var m struct {
		Params struct {
			Prompt []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range m.Params.Prompt {
		if p.Type == "text" && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// wrapPromptLine prepends a text content block carrying the preamble to a session/prompt line,
// preserving everything else (the request id above all — the response must still answer the
// editor's request). Returns the original line untouched if it doesn't parse as expected.
func wrapPromptLine(line []byte, preamble string) []byte {
	var top map[string]json.RawMessage
	if json.Unmarshal(line, &top) != nil || len(top["params"]) == 0 {
		return line
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(top["params"], &params) != nil {
		return line
	}
	var prompt []json.RawMessage
	if json.Unmarshal(params["prompt"], &prompt) != nil {
		return line
	}
	block, err := json.Marshal(map[string]string{"type": "text", "text": preamble})
	if err != nil {
		return line
	}
	newPrompt, err := json.Marshal(append([]json.RawMessage{block}, prompt...))
	if err != nil {
		return line
	}
	params["prompt"] = newPrompt
	rawParams, err := json.Marshal(params)
	if err != nil {
		return line
	}
	top["params"] = rawParams
	out, err := json.Marshal(top)
	if err != nil {
		return line
	}
	return append(out, '\n')
}

// carriedPreamble returns Coop's injected first text block from an admitted prompt. Matching the full
// labeled block, rather than a marker or provider name, keeps user-authored chunks untouched.
func carriedPreamble(line []byte) string {
	var message struct {
		Params struct {
			Prompt []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &message) != nil || len(message.Params.Prompt) == 0 {
		return ""
	}
	first := message.Params.Prompt[0]
	if first.Type != "text" || !strings.HasPrefix(first.Text, "[coop] This thread continues") {
		return ""
	}
	return first.Text
}

// terminalResponseID returns the request id of a TERMINAL response — one carrying a result
// or an error. A request/notification that merely mentions "error" in its params has no
// top-level error member, so it returns "".
func terminalResponseID(line []byte) string {
	if !bytes.Contains(line, []byte(`"result"`)) && !bytes.Contains(line, []byte(`"error"`)) {
		return ""
	}
	var m struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &m) != nil || len(m.ID) == 0 || (len(m.Result) == 0 && len(m.Error) == 0) {
		return ""
	}
	return string(m.ID)
}

// accountLimitKey keeps equal profile names on different providers from sharing cooldown state.
func accountLimitKey(provider, account string) string {
	if account == "" {
		account = config.DefaultProfile
	}
	return provider + "@" + account
}

// nextAccount marks cur rate-limited until `until`, then returns the next signed-in account (cyclic
// from cur) whose own limit has expired, or "" when there's no other free account right now.
func (c *Control) nextAccount(provider, cur string, until, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limited[accountLimitKey(provider, cur)] = until
	n := len(c.accounts)
	start := -1
	for i, a := range c.accounts {
		if a == cur {
			start = i
			break
		}
	}
	for i := 1; i <= n; i++ {
		cand := c.accounts[(start+i)%n]
		if cand == cur {
			continue
		}
		if t, ok := c.limited[accountLimitKey(provider, cand)]; !ok || !t.After(now) {
			return cand
		}
	}
	return ""
}

type Option struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// permOption is one choice in a session/request_permission request (ACP kinds: allow_once,
// allow_always, reject_once, reject_always).
type permOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// rewriteConfigOptions drops the stripped dropdowns, retargets the model to coop's (when it's one of
// the adapter's offered values), prepends coop's selectors, and caches the result
// per session so a set_config_option response can echo the full set. Native options pass through as
// raw JSON so any fields coop doesn't model survive. When the adapter emits its models in a `models`
// field instead of a native `model` configOption and no `model` option is present, Coop
// synthesizes one from that field so the editor renders a coop-owned model dropdown.
func (c *Control) rewriteConfigOptions(raw, models json.RawMessage, sid string, replay bool) json.RawMessage {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil {
		return raw
	}
	provider := c.LeadProvider()
	if sid != "" {
		c.mu.Lock()
		native := c.nativeCache[sid]
		if replay && len(arr) == 0 && len(models) == 0 && native.Provider == provider {
			raw = append(json.RawMessage(nil), native.Options...)
			models = append(json.RawMessage(nil), native.Models...)
			_ = json.Unmarshal(raw, &arr)
		} else {
			c.nativeCache[sid] = nativeOptionCache{
				Provider: provider,
				Options:  append(json.RawMessage(nil), raw...),
				Models:   append(json.RawMessage(nil), models...),
			}
		}
		c.mu.Unlock()
	}
	// On a PRESET the preset's lead ladder owns the model — show the box's truth, never coop's
	// launch-time model over it.
	sel := c.selection()
	model := c.currentModel() // snapshot: a synthesized-model switch mutates it from the editor goroutine
	out := c.coopOptions()
	hasModel := false
	for _, item := range arr {
		var head struct {
			ID      string   `json:"id"`
			Options []Option `json:"options"`
		}
		_ = json.Unmarshal(item, &head)
		if stripConfigIDs[head.ID] || coopOwnedIDs[head.ID] {
			continue
		}
		if head.ID == "model" {
			hasModel = true
			c.cacheModels(agents.ParseACPModelOption(item)) // free refresh from native model options
			if sel.Preset == "" && model != "" && optionHasValue(head.Options, model) {
				item = withField(item, "currentValue", model) // default to coop's model; still switchable
			}
		}
		// On a preset every native knob (model, effort, fast, …) is inert — the preset's ladder
		// and roles own them — so only coop's Preset selector renders. Leaving the preset brings them
		// back on the next box truth (the restart's config_option_update).
		if sel.Preset != "" {
			continue
		}
		out = append(out, item)
	}
	// ACP models shape: no native model option, but a models field carrying the choices. Synthesize coop's
	// own `model` select and latch the lead so fromEditor/sessionReady route via session/set_model.
	if !hasModel && sel.Preset == "" {
		if synth := c.synthModelOption(models, sel.Preset, model); synth != nil {
			out = append(out, synth)
			c.cacheModels(agents.ParseACPAvailableModels(models)) // free refresh from the generic ACP `models` shape
			c.mu.Lock()
			c.leadUsesSetModel = true
			c.mu.Unlock()
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	c.mu.Lock()
	if sid != "" {
		c.cached[sid] = b
	}
	c.mu.Unlock()
	return b
}

// cacheModels writes the lead's models to its per-agent cache during a normal ACP session —
// the free, opportunistic refresh that keeps `coop models` live from native options/models at zero
// extra cost (the session/new models are already parsed here). Best-effort: an empty list or
// a write error is ignored, so the plain `coop models` just falls back to the static list.
func (c *Control) cacheModels(models []agents.Model) {
	// The session's own account, which the toolbar can change: a list read with an inference
	// server's account is that server's, and the cache keeps only the provider's.
	lead, account := c.authenticationTarget()
	_ = c.host.WriteModelsCache(c.cfg, lead, account, models)
}

// coopOptions builds the toolbar: plain sessions show Preset, Provider, and Account; an active
// preset shows only Preset because its ladder owns the full lead target.
func (c *Control) coopOptions() []json.RawMessage {
	c.mu.Lock()
	sel, lead, creds, auto := c.sel, c.lead, c.creds, c.autoAccount
	c.mu.Unlock()
	var presetTarget agents.Target
	if sel.Preset != "" {
		if rot := c.presetRotation(); rot != nil {
			c.mu.Lock()
			presetTarget = rot.Active()
			c.mu.Unlock()
		}
	}
	var out []json.RawMessage
	ps := "none"
	if sel.Preset != "" {
		ps = sel.Preset
	}
	popts := make([]Option, 0, len(c.presets)+1)
	popts = append(popts, Option{Value: "none", Name: "None", Description: "No preset — the plain lead"})
	for _, p := range c.presets {
		if !c.networkPresetAllowed(p) {
			continue
		}
		option := Option{Value: p, Name: p, Description: "Run under preset " + p + " (its lead ladder + roles)"}
		headline := ""
		if p == sel.Preset && presetTarget.Provider != "" {
			option.Name += " · " + displayName(presetTarget.Provider)
			if presetTarget.Model != "" {
				option.Name += " · " + presetTarget.Model
			}
			headline = "Active target: " + presetTarget.String() // the live rung, failovers included
		}
		// Describe every loadable preset — the active one leads with its live rung, the rest with
		// their declared lead — so hovering an option previews its roster before you select it.
		if desc := c.presetDescription(p, headline); desc != "" {
			option.Description = desc
		}
		popts = append(popts, option)
	}
	out = append(out, marshalSelect(CoopPresetID, "Preset",
		"Orchestration recipe — its ladder owns provider, model, effort, account, and roles", ps, popts))
	if sel.Preset != "" {
		return out
	}
	others := c.SpawnableProviders(lead)
	opts := make([]Option, 0, len(others)+1)
	opts = append(opts, Option{Value: lead, Name: displayName(lead), Description: "The current provider"})
	for _, p := range others {
		opts = append(opts, Option{Value: p, Name: displayName(p),
			Description: "Switch the plain session to " + displayName(p) + " — context carried best-effort"})
	}
	out = append(out, marshalSelect(CoopProviderID, "Provider",
		"Who runs a plain session — switching re-creates the thread and carries context best-effort", lead, opts))
	acct := "auto"
	if sel.Account != "" {
		acct = sel.Account
	}
	aopts := make([]Option, 0, len(creds)+1)
	aopts = append(aopts, Option{Value: "auto", Name: "Auto", Description: "Use the provider default or automatic account fan-out"})
	for _, cr := range creds {
		aopts = append(aopts, Option{Value: cr, Name: cr, Description: "Switch to account " + cr + " — the conversation is preserved"})
	}
	account := marshalSelect(CoopAccountID, "Account",
		"The plain lead's login — switching is transparent (shared session store)", acct, aopts)
	if acct == "auto" && auto != "" {
		// Auto stays the selection after a limit moves the session to another account. An editor that
		// lists the accounts itself reads here which one the session runs on now.
		account = withOptionMeta(account, map[string]any{"account": auto})
	}
	out = append(out, account)
	return out
}

// presetDescription builds a preset dropdown option's help — a target headline plus the
// "Subagents:" roster — so hovering any option previews the whole recipe, not just the lead. The
// active preset passes its live rung as headline; for every other option (headline == "") the
// preset's declared lead fills it. Returns headline unchanged if the preset can't load (so the
// active option keeps its target line, and an unselected one falls back to the static blurb).
func (c *Control) presetDescription(name, headline string) string {
	p, err := preset.Load(c.repo, c.cfg.GlobalPresetsDir(), name)
	if err != nil {
		return headline
	}
	if headline == "" {
		headline = "Lead: " + presetLeadDisplay(p)
	}
	if roster := rolesRoster(p); roster != "" {
		return headline + "\n\n" + roster
	}
	return headline
}

// presetLeadDisplay renders a preset's declared lead as a target string — the whole fallback
// ladder joined with " → " (a bare provider when no models/accounts are pinned).
func presetLeadDisplay(p *preset.Preset) string {
	rungs := make([]string, len(p.LeadTargets))
	for i, t := range p.LeadTargets {
		rungs[i] = t.String()
	}
	return strings.Join(rungs, " → ")
}

// rolesRoster renders a preset's roles as the "Subagents:" block — one readable line each,
// "• <name> (<mode>) — <target> — for <hints>" — so the whole recipe is legible without opening
// the YAML. Empty when the preset has no roles.
func rolesRoster(p *preset.Preset) string {
	lines := make([]string, 0, len(p.Roles))
	for _, r := range p.Roles {
		rungs := r.Targets
		if len(rungs) == 0 {
			continue
		}
		line := "• " + r.Name
		if label := roleModeLabel(r.Mode); label != "" {
			line += " (" + label + ")"
		}
		line += " — " + rungs[0].String()
		if len(r.When) > 0 {
			line += " — for " + strings.Join(r.When, ", ")
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Subagents:\n" + strings.Join(lines, "\n")
}

// roleModeLabel names a role's mode in plain words for the preset roster — the read-only vs
// writes distinction is what matters at a glance. An unknown mode falls back to its own token.
func roleModeLabel(mode string) string {
	switch mode {
	case preset.ModeConsult:
		return "read-only"
	case preset.ModeDelegate:
		return "writes"
	case preset.ModeNative:
		return "native"
	default:
		return mode
	}
}

// displayName is a provider's human product name for the dropdowns ("Codex"), falling back to
// the grammar token for anything unregistered. Values stay tokens — only labels dress up.
func displayName(provider string) string {
	if a, ok := agents.Get(provider); ok {
		return a.DisplayName()
	}
	return provider
}

// marshalSelect renders one select configOption as raw JSON.
func marshalSelect(id, name, desc, current string, opts []Option) json.RawMessage {
	co := map[string]any{
		"id": id, "name": name, "description": desc,
		"category": "coop", "type": "select", "currentValue": current, "options": opts,
	}
	b, _ := json.Marshal(co)
	return b
}

// withOptionMeta adds coop's own facts to a config option, under `_meta.coop`.
func withOptionMeta(option json.RawMessage, facts map[string]any) json.RawMessage {
	var co map[string]any
	if json.Unmarshal(option, &co) != nil {
		return option
	}
	co["_meta"] = map[string]any{"coop": facts}
	b, _ := json.Marshal(co)
	return b
}

// selectorSelection applies one dropdown value. Presets own the complete active selection, so
// Provider and Account writes while one is active are acknowledged as refused no-ops. Invalid or
// unspawnable plain values likewise return the unchanged selection.
func (c *Control) SelectorSelection(configID, value string) (next Selection, recognized bool) {
	c.mu.Lock()
	next, lead, creds := c.sel, c.lead, slices.Clone(c.creds)
	c.mu.Unlock()
	switch configID {
	case CoopProviderID:
		if next.Preset != "" {
			return next, true
		}
		if value == lead || !agents.Valid(value) || !c.networkProviderAllowed(value) || len(c.networkAccountsFor(value)) == 0 {
			return next, true
		}
		next.Provider = value
		if next.Account != "" && !slices.Contains(c.networkAccountsFor(value), next.Account) {
			next.Account = ""
		}
		return next, true
	case CoopAccountID:
		if next.Preset != "" {
			return next, true
		}
		if value == "auto" {
			next.Account = ""
			return next, true
		}
		if !slices.Contains(creds, value) {
			return next, true
		}
		next.Account = value
		return next, true
	case CoopPresetID:
		if value == "none" {
			if next.Preset != "" {
				next = Selection{Provider: lead}
			} else {
				next.Preset = ""
			}
			return next, true
		}
		if !slices.Contains(c.presets, value) || !c.networkPresetAllowed(value) {
			return next, true
		}
		return Selection{Preset: value}, true
	}
	return next, false
}

// SelectProvider switches the plain lead to provider the way the Provider dropdown does (fromEditor),
// for a reopened thread whose durable binding lives there: the proxy restarts the box when this
// reports a change and forwards the held session/load once it is up. Presets own the selection, and an
// unknown, signed-out or already-active provider is a no-op — SelectorSelection refuses those.
func (c *Control) SelectProvider(provider string) bool {
	next, _ := c.SelectorSelection(CoopProviderID, provider)
	c.mu.Lock()
	changed := next != c.sel
	if changed {
		c.sel = next
		c.rot, c.rotFor = nil, Selection{}
	}
	c.mu.Unlock()
	if changed {
		_, _, _ = c.SpawnTarget() // re-derive the per-lead state now, as a dropdown change would
	}
	return changed
}

func (c *Control) presetLead(name, fallback string) string {
	if p, err := preset.Load(c.repo, c.cfg.GlobalPresetsDir(), name); err == nil {
		return p.Lead().Provider
	}
	return fallback
}

// Snapshot captures the selection state a fresh controller can't re-derive across a supervisor
// re-exec (creds/presets/accounts re-derive from cfg/repo at construction; retargetLocked recomputes
// per-lead state). Carried through a SIGHUP reload so the toolbar/lead/model survive the binary swap.
type Snapshot struct {
	Selection        Selection                    `json:"selection"`
	AutoAccount      string                       `json:"auto_account,omitempty"`
	AuthFailed       map[string]bool              `json:"auth_failed,omitempty"`
	Limited          map[string]time.Time         `json:"limited,omitempty"`
	RotationLimited  map[string]time.Time         `json:"rotation_limited,omitempty"`
	PlainTargets     map[string]targetPreference  `json:"plain_targets,omitempty"`
	Cached           map[string]json.RawMessage   `json:"cached_options,omitempty"`
	NativeCache      map[string]nativeOptionCache `json:"native_options,omitempty"`
	Recreate         map[string]bool              `json:"recreate_sessions,omitempty"`
	Lead             string                       `json:"lead"`
	Model            string                       `json:"model"`
	Target           agents.Target                `json:"target"`
	LeadUsesSetModel bool                         `json:"lead_uses_set_model"`
}

// snapshot captures the selection state under the lock.
func (c *Control) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	var rotationLimited map[string]time.Time
	if c.rot != nil {
		rotationLimited = c.rot.Limits()
	}
	return Snapshot{
		Selection: c.sel, AutoAccount: c.autoAccount, AuthFailed: maps.Clone(c.authFailed),
		Limited: maps.Clone(c.limited), RotationLimited: rotationLimited,
		PlainTargets: maps.Clone(c.plainTargets), Cached: cloneRawMessageMap(c.cached), NativeCache: cloneNativeOptionCache(c.nativeCache),
		Recreate: maps.Clone(c.recreate),
		Lead:     c.lead, Model: c.model, Target: c.target, LeadUsesSetModel: c.leadUsesSetModel,
	}
}

// restore re-applies a snapshot into a fresh controller: retargetLocked re-derives the per-lead
// state for the restored lead (and clears the model/set-model latch), then the normalized snapshot's
// own sel/model/leadUsesSetModel are set on top.
func (c *Control) Restore(s Snapshot) {
	s.Selection = normalizeACPSelection(s.Selection)
	c.mu.Lock()
	c.retargetLocked(s.Lead)
	c.lead, c.sel, c.autoAccount, c.model, c.target, c.leadUsesSetModel = s.Lead, s.Selection, s.AutoAccount, s.Model, s.Target, s.LeadUsesSetModel
	c.plainTargets = maps.Clone(s.PlainTargets)
	if c.plainTargets == nil {
		c.plainTargets = map[string]targetPreference{}
	}
	if _, ok := c.plainTargets[s.Lead]; !ok {
		c.plainTargets[s.Lead] = targetPreference{Model: s.Model, Effort: s.Target.Effort, Fast: s.Target.Fast}
	}
	c.cached = cloneRawMessageMap(s.Cached)
	if c.cached == nil {
		c.cached = map[string]json.RawMessage{}
	}
	c.nativeCache = cloneNativeOptionCache(s.NativeCache)
	if c.nativeCache == nil {
		c.nativeCache = map[string]nativeOptionCache{}
	}
	c.recreate = maps.Clone(s.Recreate)
	if c.recreate == nil {
		c.recreate = map[string]bool{}
	}
	c.authFailed = maps.Clone(s.AuthFailed)
	if c.authFailed == nil {
		c.authFailed = map[string]bool{}
	}
	c.limited = maps.Clone(s.Limited)
	if c.limited == nil {
		c.limited = map[string]time.Time{}
	}
	c.mu.Unlock()

	// A preset rotation is rebuilt after re-exec. Resume on the exact target that was active at the
	// snapshot instead of silently resetting to rung zero; if the preset changed and no longer contains
	// that target, its new first rung remains authoritative.
	if s.Selection.Preset != "" {
		if rot := c.presetRotation(); rot != nil {
			c.mu.Lock()
			rot.SetLimits(s.RotationLimited)
			rot.Focus(s.Target.String())
			c.mu.Unlock()
		}
	}
}

func cloneRawMessageMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if src == nil {
		return nil
	}
	dst := make(map[string]json.RawMessage, len(src))
	for key, value := range src {
		dst[key] = append(json.RawMessage(nil), value...)
	}
	return dst
}

func cloneNativeOptionCache(src map[string]nativeOptionCache) map[string]nativeOptionCache {
	if src == nil {
		return nil
	}
	dst := make(map[string]nativeOptionCache, len(src))
	for key, value := range src {
		value.Options = append(json.RawMessage(nil), value.Options...)
		value.Models = append(json.RawMessage(nil), value.Models...)
		dst[key] = value
	}
	return dst
}

// leadProvider is the current lead's provider (the one the active box runs), read under the lock —
// the warm pool warms the OTHER runnable providers around it.
func (c *Control) LeadProvider() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lead
}

// Creds is the lead's runnable credentials, in selector order — race-safe copy for a caller outside
// the package (e.g. the credential-matrix test) that needs to prove the selector offers them.
func (c *Control) Creds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.creds)
}

// Accounts is the lead's runnable accounts in rate-limit auto-rotation order — race-safe copy,
// same shape as Creds.
func (c *Control) Accounts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.accounts)
}

// spawnableProviders lists the OTHER registered providers with at least one runnable account —
// the ones a provider switch could actually spawn. The current lead is excluded (its accounts
// are offered by the Account selector).
func (c *Control) SpawnableProviders(lead string) []string {
	var out []string
	for _, p := range agents.Names() {
		if p != lead && c.networkProviderAllowed(p) && len(c.networkAccountsFor(p)) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// synthModelOption builds a Coop-owned `model` select from an adapter's session/new `models` field
// ({availableModels:[{modelId,name,description?}], currentModelId}). Returns nil when the field
// is absent or carries no models. The current value shows coop's chosen model on a credential session
// (so the pick survives a box swap once sessionReady re-applies it); on a preset the box's own current
// model wins, since the preset ladder owns it.
func (c *Control) synthModelOption(models json.RawMessage, preset, model string) json.RawMessage {
	if len(models) == 0 {
		return nil
	}
	var m struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID     string `json:"modelId"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableModels"`
	}
	if json.Unmarshal(models, &m) != nil || len(m.AvailableModels) == 0 {
		return nil
	}
	opts := make([]Option, 0, len(m.AvailableModels))
	for _, am := range m.AvailableModels {
		opts = append(opts, Option{Value: am.ModelID, Name: am.Name, Description: am.Description})
	}
	current := m.CurrentModelID
	if preset == "" && model != "" && optionHasValue(opts, model) {
		current = model
	}
	co := map[string]any{
		"id": "model", "name": "Model", "description": "Model for the session",
		"category": "model", "type": "select", "currentValue": current, "options": opts,
	}
	b, _ := json.Marshal(co)
	return b
}

// retargetModels points a session result's models.currentModelId at the model sessionReady applies
// next, the way rewriteConfigOptions retargets the model option: an editor without config options
// reads only this field. Codex's ids carry the effort (gpt-6-luna[high]) and agy's end with it
// (gemini-3.8-flash-high); a Codex model change keeps the session's effort when the target names
// none. nil leaves the field as the adapter sent it.
func (c *Control) retargetModels(models json.RawMessage) json.RawMessage {
	if len(models) == 0 {
		return nil
	}
	c.mu.Lock()
	target := c.target
	c.mu.Unlock()
	a, ok := agents.Get(target.Provider)
	if !ok || !slices.ContainsFunc(a.ACPSessionSettings(target), func(s agents.ACPSessionSetting) bool {
		return s.Method == agents.ACPSetModel || s.ConfigID == "model"
	}) {
		return nil // nothing will change the model the adapter reported
	}
	var state struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID string `json:"modelId"`
		} `json:"availableModels"`
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(models, &state) != nil || json.Unmarshal(models, &m) != nil {
		return nil
	}
	effort := target.Effort
	if _, rest, ok := strings.Cut(state.CurrentModelID, "["); effort == "" && ok && strings.HasSuffix(rest, "]") {
		effort = strings.TrimSuffix(rest, "]")
	}
	wants := []string{target.Model}
	if effort != "" {
		wants = []string{target.Model + "[" + effort + "]", target.Model + "-" + effort, target.Model}
	}
	for _, want := range wants {
		for _, offered := range state.AvailableModels {
			if offered.ModelID != want {
				continue
			}
			if want == state.CurrentModelID {
				return nil
			}
			m["currentModelId"], _ = json.Marshal(want)
			out, err := json.Marshal(m)
			if err != nil {
				return nil
			}
			return out
		}
	}
	return nil
}

// retargetSettings points a session/new answer's options at the values sessionReady sets next, the
// way rewriteConfigOptions points the model option at coop's. The editor learns the final values from
// the config_option_update that follows those settings, but one that never reads it would keep the
// adapter's own defaults (reasoning_effort=low, effort=default). An option takes a value only if it
// lists it: each model owns its effort levels, so one the adapter lists for another model keeps what
// the adapter sent until that update arrives. The model option is left to rewriteConfigOptions.
func (c *Control) retargetSettings(options json.RawMessage) json.RawMessage {
	var list []json.RawMessage
	if json.Unmarshal(options, &list) != nil {
		return options
	}
	changed := false
	for _, setting := range c.sessionSettings() {
		if setting.Method != agents.ACPSetConfigOption || setting.ConfigID == "model" {
			continue
		}
		for i, item := range list {
			var head struct {
				ID      string   `json:"id"`
				Current string   `json:"currentValue"`
				Options []Option `json:"options"`
			}
			if json.Unmarshal(item, &head) != nil || head.ID != setting.ConfigID || head.Current == setting.Value {
				continue
			}
			if !optionHasValue(head.Options, setting.Value) {
				c.noteUnlisted(setting.ConfigID, setting.Value, head.Current, head.Options)
				continue
			}
			list[i] = withField(item, "currentValue", setting.Value)
			changed = true
		}
	}
	if !changed {
		return options
	}
	out, err := json.Marshal(list)
	if err != nil {
		return options
	}
	return out
}

// unlistedLevel is what the adapter offered for an option when the target's value was not in its list.
type unlistedLevel struct {
	asked, current string
	offered        []string
}

// stderr takes the one line a refused level prints; a test reads it.
var stderr io.Writer = os.Stderr

func (c *Control) noteUnlisted(id, asked, current string, options []Option) {
	level := unlistedLevel{asked: asked, current: current}
	for _, o := range options {
		level.offered = append(level.offered, o.Value)
	}
	c.mu.Lock()
	if c.unlisted == nil {
		c.unlisted = map[string]unlistedLevel{}
	}
	c.unlisted[id] = level
	c.mu.Unlock()
}

// unlistedEffortText says which reasoning effort the session runs at after the model refused the
// target's, and the levels the model takes, as far as the adapter listed them.
func (c *Control) unlistedEffortText(asked string) string {
	c.mu.Lock()
	level, known := c.unlisted["reasoning_effort"]
	model := c.target.Model
	c.mu.Unlock()
	who := "This model"
	if model != "" {
		who = model
	}
	if !known || level.asked != asked || level.current == "" {
		return fmt.Sprintf("%s does not take reasoning effort %s. The session runs at the model's own level.", who, asked)
	}
	text := fmt.Sprintf("%s does not take reasoning effort %s. The session runs at %s.", who, asked, level.current)
	if len(level.offered) > 0 {
		text += " It takes " + strings.Join(level.offered, ", ") + "."
	}
	return text
}

// rewriteErrorMessage replaces the message of a JSON-RPC error line, preserving its id + code (so the
// editor's request is still answered — with coop's "switched to <account>" note instead of the raw
// provider error). Returns the line unchanged if it isn't a well-formed error object.
func rewriteErrorMessage(line []byte, msg string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return line
	}
	var e map[string]json.RawMessage
	if json.Unmarshal(m["error"], &e) != nil {
		return line
	}
	mb, _ := json.Marshal(msg)
	e["message"] = mb
	eb, err := json.Marshal(e)
	if err != nil {
		return line
	}
	m["error"] = eb
	out, err := json.Marshal(m)
	if err != nil {
		return line
	}
	return append(out, '\n')
}

// withField sets one top-level string field on a JSON object, preserving every other field.
func withField(obj json.RawMessage, key, value string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(obj, &m) != nil {
		return obj
	}
	vb, _ := json.Marshal(value)
	m[key] = vb
	if b, err := json.Marshal(m); err == nil {
		return b
	}
	return obj
}

// sessionReady returns the provider-owned ordered settings for the complete active target. They are
// re-applied after every new/load/recreate because adapters reset session state at those boundaries.
func (c *Control) sessionReady(sid string) [][]byte {
	var msgs [][]byte
	for _, setting := range c.sessionSettings() {
		switch setting.Method {
		case agents.ACPSetConfigOption:
			msgs = append(msgs, c.setConfig(sid, setting.ConfigID, setting.Value))
		case agents.ACPSetModel:
			msgs = append(msgs, c.setModel(sid, setting.Value))
		}
	}
	return msgs
}

func (c *Control) sessionSettings() []agents.ACPSessionSetting {
	c.mu.Lock()
	target := c.target
	target.ACPUltrafast = c.sel.Preset == "" && c.plainTargets[target.Provider].Ultrafast
	c.mu.Unlock()
	a, ok := agents.Get(target.Provider)
	if !ok {
		return nil
	}
	return a.ACPSessionSettings(target)
}

// autoReply is coop's yolo mechanism: it approves every session/request_permission by selecting the
// adapter's allow option, replying straight to the adapter so the editor never sees a prompt — for
// every provider, whatever its own permission settings. Any other agent→editor request passes through
// (forward=true) so the editor still services fs/terminal capabilities as normal.
func (c *Control) autoReply(line []byte) (reply []byte, forward bool) {
	var h struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Options []permOption `json:"options"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &h) != nil || h.Method != "session/request_permission" {
		return nil, true
	}
	opt := chooseAllow(h.Params.Options)
	var outcome map[string]any
	if opt != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": opt}
	} else {
		outcome = map[string]any{"outcome": "cancelled"} // no option offered: don't fabricate an id
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": h.ID, "result": map[string]any{"outcome": outcome}}
	b, _ := json.Marshal(resp)
	return append(b, '\n'), false
}

// setConfig builds a session/set_config_option request to the adapter, with an InjectPrefix id so the
// proxy swallows its response.
func (c *Control) setConfig(sid, id, value string) []byte {
	c.mu.Lock()
	c.nextID++
	reqID := acpproxy.InjectPrefix + strconv.Itoa(c.nextID)
	c.mu.Unlock()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": sid, "configId": id, "value": value},
	}
	b, _ := json.Marshal(req)
	return append(b, '\n')
}

// setModel builds the ACP session/set_model request ({sessionId, modelId}) used by adapters that
// expose a `models` result instead of a native model config option. InjectPrefix hides forced replies.
func (c *Control) setModel(sid, model string) []byte {
	c.mu.Lock()
	c.nextID++
	reqID := acpproxy.InjectPrefix + strconv.Itoa(c.nextID)
	c.mu.Unlock()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  "session/set_model",
		"params":  map[string]any{"sessionId": sid, "modelId": model},
	}
	b, _ := json.Marshal(req)
	return append(b, '\n')
}

// optionalSetting reports whether a forced set_config_option is one the target marks optional, such
// as Claude's fast mode on a model the adapter offers no fast mode for.
func (c *Control) optionalSetting(request []byte) bool {
	var req struct {
		Method string `json:"method"`
		Params struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		} `json:"params"`
	}
	if json.Unmarshal(request, &req) != nil || req.Method != "session/set_config_option" {
		return false
	}
	c.mu.Lock()
	target := c.target
	c.mu.Unlock()
	a, ok := agents.Get(target.Provider)
	return ok && slices.ContainsFunc(a.ACPSessionSettings(target), func(s agents.ACPSessionSetting) bool {
		return s.Optional && s.Method == agents.ACPSetConfigOption && s.ConfigID == req.Params.ConfigID && s.Value == req.Params.Value
	})
}

// injectedResponse surfaces a rejected provider setting in the affected editor session. Successful
// force-sets stay invisible; a failure cannot silently leave the adapter on the wrong target.
func (c *Control) injectedResponse(request, response []byte) []byte {
	var req struct {
		Params struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
			ModelID   string `json:"modelId"`
		} `json:"params"`
	}
	var reply struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(request, &req) != nil || json.Unmarshal(response, &reply) != nil {
		return nil
	}
	if req.Params.SessionID == "" || len(reply.Error) == 0 || string(reply.Error) == "null" {
		return nil
	}
	if c.optionalSetting(request) {
		// A level the model does not take is left at the model's own. Say so once, here and on
		// stderr: the target named a level, and the session runs at another.
		if req.Params.ConfigID != "reasoning_effort" {
			return nil
		}
		text := c.unlistedEffortText(req.Params.Value)
		fmt.Fprintln(stderr, "coop: "+text)
		return acpproxy.SessionMessageLine(req.Params.SessionID, text)
	}
	var rpcError struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(reply.Error, &rpcError)
	detail := strings.TrimSpace(rpcError.Message)
	if detail == "" {
		detail = strings.TrimSpace(string(reply.Error))
	}
	setting := req.Params.ConfigID + "=" + req.Params.Value
	if req.Params.ModelID != "" {
		setting = "model=" + req.Params.ModelID
	}
	return acpproxy.SessionMessageLine(req.Params.SessionID, ProblemText(Problem{Title: "co:op could not apply an ACP target setting.",
		Detail: fmt.Sprintf("%s: %s. The adapter may be running a different target.", setting, detail)}))
}

// sessionCwdMethods are the editor requests that carry a cwd naming the repo to work in.
var sessionCwdMethods = map[string]bool{"session/new": true, "session/load": true, "session/resume": true}

// canonicalCwd rewrites a session request's cwd to the path coop actually mounted, when the editor
// names that same directory under a different spelling. The host may be case-insensitive (macOS) or
// route through a symlink, so an editor can legitimately hold /os/andrewdryga for a repo git reports
// as /os/AndrewDryga; ResolveRepo always yields git's spelling, and that is the ONLY path inside the
// box — which is Linux, and case-sensitive. Unrewritten, the adapter answers "cwd does not exist on
// the machine running the agent" and the session never starts.
//
// Matching is by file IDENTITY, never by lowercasing: on a case-sensitive host /a/Foo and /a/foo are
// two real, distinct directories, they stat to different files, and neither is rewritten into the
// other. Returns line unchanged when there is nothing to fix.
func canonicalCwd(line []byte, repo string) []byte {
	if repo == "" {
		return line
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(line, &top) != nil || len(top["params"]) == 0 {
		return line
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(top["params"], &params) != nil {
		return line
	}
	var cwd string
	if json.Unmarshal(params["cwd"], &cwd) != nil || cwd == "" || cwd == repo {
		return line
	}
	given, err := os.Stat(cwd)
	if err != nil {
		return line // a cwd we cannot even stat is the adapter's error to report, not ours to guess at
	}
	mounted, err := os.Stat(repo)
	if err != nil || !os.SameFile(given, mounted) {
		return line
	}
	rawCwd, err := json.Marshal(repo)
	if err != nil {
		return line
	}
	params["cwd"] = rawCwd
	rawParams, err := json.Marshal(params)
	if err != nil {
		return line
	}
	top["params"] = rawParams
	out, err := json.Marshal(top)
	if err != nil {
		return line
	}
	return append(out, '\n') // every line the proxy writes is newline-framed; without it the adapter waits forever
}

// fromEditor intercepts the editor's set of coop's own selector: it updates the selection and asks
// the proxy to restart the box on the new plain lead or preset, replying to the editor itself (the
// adapter never sees coop-owned selectors). Provider/Account writes during a preset are acknowledged as no-ops.
// It also translates a set of coop's SYNTHESIZED model dropdown into the adapter's session/set_model.
// The translated request keeps the editor's request id and follows the normal proxy path, so success
// is not acknowledged until the provider accepts it. Native option sets (a real adapter
// model/effort/fast option) return handled=false so they pass through to the adapter unchanged.
func (c *Control) fromEditor(line []byte) (handled bool, resp []byte, toAdapter []byte, restart bool) {
	var h struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &h) != nil {
		return false, nil, nil, false
	}
	var opening []byte
	if (h.Method == "session/load" || h.Method == "session/resume") && h.Params.SessionID != "" && len(h.ID) > 0 {
		opening = c.beginReplay(h.ID, h.Params.SessionID)
	}
	// The editor's spelling of the repo may differ from the one coop mounted; forward coop's, or the
	// box (Linux, case-sensitive) rejects a cwd that is right there on a case-insensitive host.
	if sessionCwdMethods[h.Method] {
		if out := canonicalCwd(line, c.repo); !bytes.Equal(out, line) {
			return false, opening, out, false
		}
	}
	if opening != nil {
		return false, opening, nil, false
	}
	if h.Method == "authenticate" || h.Method == "logout" {
		provider, account := c.authenticationTarget()
		message := "Sign in on the host:\n\n" + CodeBlock(agents.LoginCommand(loginTarget(provider, account)))
		return true, rpcErrorResponse(h.ID, -32601, message), nil, false
	}
	// Remember each session's in-flight prompt so a rate-limit rotation/wait can re-send it, and
	// record its text in the carried history. If the session was just re-created (a provider
	// switch), this prompt is the first into the fresh thread — rewrite it with the history
	// preamble (the proxy forwards the rewrite through the normal path, editor id intact).
	if h.Method == "session/prompt" && h.Params.SessionID != "" && len(h.ID) > 0 {
		sid := h.Params.SessionID
		raw := append([]byte(nil), line...)
		var wrapped []byte
		c.mu.Lock()
		c.closeProviderTurnLocked(sid, c.lead)
		text := promptText(line)
		if text != "" {
			c.appendHistoryLocked(sid, c.lead, "user", text)
		}
		if c.needPreamble[sid] {
			delete(c.needPreamble, sid)
			if pre := c.preambleLocked(sid, text != ""); pre != "" {
				wrapped = wrapPromptLine(raw, pre)
			}
		}
		c.lastPrompt[sid] = raw
		c.mu.Unlock()
		return false, nil, wrapped, false
	}
	if h.Method != "session/set_config_option" {
		return false, nil, nil, false
	}
	// On a preset the native knobs are hidden (rewriteConfigOptions drops them — the preset owns
	// them), but an editor may still SET one: Zed re-applies its persisted default_config_options
	// to every new session. Forwarding would silently override the preset's pick in the box, so
	// swallow it and ack with the real (coop-only) option set.
	if !coopOwnedIDs[h.Params.ConfigID] {
		if sel := c.selection(); sel.Preset != "" {
			return true, c.ackOptions(h.ID, h.Params.SessionID), nil, false
		}
		// A synthesized model is committed from the translated session/set_model response below,
		// not from the editor request itself.
		if h.Params.ConfigID == "model" {
			c.mu.Lock()
			synth := c.leadUsesSetModel
			c.mu.Unlock()
			if synth {
				return c.setModelFromEditor(h.ID, h.Params.SessionID, h.Params.Value)
			}
		}
		c.trackNativeOption(h.ID, h.Params.ConfigID, h.Params.Value, h.Params.SessionID)
	}
	next, recognized := c.SelectorSelection(h.Params.ConfigID, h.Params.Value)
	if !recognized {
		return false, nil, nil, false
	}
	c.mu.Lock()
	// Only a REAL change restarts. Editors (Zed) apply default_config_options at startup by SETTING
	// a dropdown to the value it's already on; restarting on that no-op would respawn the box before
	// the session has any transcript, so the replayed session/load fails "Resource not found" and the
	// conversation is lost before it begins. A no-op (or a refused value) just re-acks.
	changed := next != c.sel
	// A preset owns its accounts, so an Account write there is a refused no-op. On Auto, a spawn
	// resolves the default account; only a recovery rotation off it makes Auto a real change.
	if h.Params.ConfigID == CoopAccountID && c.sel.Preset == "" && (h.Params.Value == "auto" || next.Account != "" && next.Account == h.Params.Value) {
		// Pinning the account Auto already runs changes future recovery policy, not the box.
		// Keep the pick before clearing Auto, without interrupting or resending an active turn.
		if c.sel.Account == "" && next.Account != "" && next.Account == c.autoAccount &&
			(next.Provider == "" || next.Provider == c.lead) {
			c.sel = next
			changed = false
		}
		if h.Params.Value == "auto" && c.autoAccount != "" && (len(c.accounts) == 0 || c.autoAccount != c.accounts[0]) {
			changed = true
		}
		if h.Params.Value != "auto" || changed {
			c.autoAccount = ""
		}
		c.authFailed = map[string]bool{} // an explicit account action is a deliberate retry boundary
	}
	if changed {
		c.sel = next
		c.rot, c.rotFor = nil, Selection{}
	}
	c.mu.Unlock()
	if changed {
		// Resolve now so the ack below renders the new effective provider and its account menu,
		// rather than visibly flipping back until the respawn's config_option_update arrives.
		_, _, _ = c.SpawnTarget()
		c.mu.Lock()
		// The restart kills any in-flight turn mid-stream. Arm the same transparent resend a
		// rate-limit rotation uses so the turn completes on the new selected target.
		clear(c.waits)
		c.armPromptResendsLocked(fmt.Sprintf("switch to %+v", next))
		c.mu.Unlock()
	}
	// Ack with the full option set, the coop dropdowns showing the CURRENT value. The cache was
	// captured at session/new with the old currentValue, so echoing it verbatim would revert the
	// editor's dropdown; rebuild them fresh.
	response := c.ackOptions(h.ID, h.Params.SessionID)
	if changed {
		provider, account, at := c.selectedCooldown()
		if at.After(time.Now()) {
			response = append(response, c.statusMessage(h.Params.SessionID, fmt.Sprintf(
				"Selected account %q on %s is usage limited until %s. Messages sent before then will wait for its reset.",
				account, displayName(provider), at.Local().Format("Mon 15:04 MST")))...)
		}
	}
	return true, response, nil, changed
}

// switchSetting keeps a model or effort the editor picks while a switch has no box. The pick becomes
// the plain target, so the replacement's sessionReady applies it to every session, and the editor gets
// its answer now instead of a retry error that would snap the dropdown back. It accepts only a value
// the session's toolbar offered for the provider that is coming up; anything else returns nil and
// keeps the normal "wait for the switch" answer.
func (c *Control) switchSetting(line []byte) []byte {
	var h struct {
		ID     json.RawMessage `json:"id"`
		Params struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &h) != nil || len(h.ID) == 0 || h.Params.SessionID == "" || h.Params.Value == "" {
		return nil
	}
	field := ""
	switch h.Params.ConfigID {
	case "model":
		field = "model"
	case "effort", "reasoning_effort":
		field = "effort"
	default:
		return nil
	}
	c.mu.Lock()
	native := c.nativeCache[h.Params.SessionID]
	if c.sel.Preset != "" || c.lead == "" || native.Provider != c.lead || c.target.Provider != c.lead ||
		!native.offers(h.Params.ConfigID, h.Params.Value) {
		c.mu.Unlock()
		return nil
	}
	pref, target := c.plainTargets[c.lead], c.target
	if field == "model" {
		pref.Model, target.Model = h.Params.Value, h.Params.Value
	} else {
		pref.Effort, target.Effort = h.Params.Value, h.Params.Value
	}
	// Keep only what sessionReady will send (a launch-only model, like Grok's, would show but never
	// apply) and a model/effort pair the next launch accepts.
	if a, ok := agents.Get(c.lead); !ok || agents.ValidateEffort(a, target.Model, target.Effort) != nil ||
		!slices.ContainsFunc(a.ACPSessionSettings(target), func(s agents.ACPSessionSetting) bool {
			return s.ConfigID == h.Params.ConfigID || field == "model" && s.Method == agents.ACPSetModel
		}) {
		c.mu.Unlock()
		return nil
	}
	c.plainTargets[c.lead], c.target, c.model = pref, target, target.Model
	c.mu.Unlock()
	// The rebuilt toolbar shows the model coop keeps; retargetSettings does the same for effort.
	result := map[string]json.RawMessage{}
	if options := c.retargetSettings(c.refreshSetup(h.Params.SessionID)); len(options) > 0 {
		result["configOptions"] = c.editorOptions(options)
	}
	encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": h.ID, "result": result})
	return append(encoded, '\n')
}

// offers reports whether the cached toolbar lists value for configID, either as a native option or,
// for the model, in the adapter's models field.
func (n nativeOptionCache) offers(configID, value string) bool {
	var options []struct {
		ID      string   `json:"id"`
		Options []Option `json:"options"`
	}
	_ = json.Unmarshal(n.Options, &options)
	for _, option := range options {
		if option.ID == configID {
			return optionHasValue(option.Options, value)
		}
	}
	if configID != "model" {
		return false
	}
	var models struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
		} `json:"availableModels"`
	}
	_ = json.Unmarshal(n.Models, &models)
	for _, model := range models.AvailableModels {
		if model.ModelID == value {
			return true
		}
	}
	return false
}

func (c *Control) authenticationTarget() (provider, account string) {
	c.mu.Lock()
	provider = c.lead
	sel := c.sel
	account = sel.Account
	if sel.Preset != "" {
		account = c.target.Account()
	} else if account == "" {
		account = c.autoAccount
	}
	if account == "" && len(c.accounts) > 0 {
		account = c.accounts[0]
	}
	c.mu.Unlock()
	if account == "" {
		account = c.cfg.ActiveProfile(provider)
	}
	return provider, account
}

func rpcErrorResponse(id json.RawMessage, code int, message string) []byte {
	if len(id) == 0 {
		return nil
	}
	response := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	}
	encoded, _ := json.Marshal(response)
	return append(encoded, '\n')
}

// ackOptions builds the reply to an editor set_config_option coop answers itself — the full
// refreshed option set (fresh coop dropdowns, natives per the current selection), re-cached so
// the next refresh starts from what the editor now shows.
func (c *Control) ackOptions(id json.RawMessage, sid string) []byte {
	refreshed := c.editorOptions(c.refreshSetup(sid))
	result := map[string]json.RawMessage{}
	if len(refreshed) > 0 {
		result["configOptions"] = refreshed
	}
	out := map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
	b, _ := json.Marshal(out)
	return append(b, '\n')
}

// setModelFromEditor handles a set of coop's synthesized model dropdown: it rewrites the request to
// session/set_model while retaining the editor's id. The normal proxy response path therefore records
// and acknowledges the pick only after adapter success. No box restart — this is a live switch.
func (c *Control) setModelFromEditor(id json.RawMessage, sid, value string) (bool, []byte, []byte, bool) {
	if len(id) == 0 || sid == "" || value == "" {
		return true, rpcErrorResponse(id, -32602, "session/set_config_option requires a session and model"), nil, false
	}
	// The session keeps its effort across a model switch, so a model that cannot carry it is
	// refused here rather than run at the provider's default.
	c.mu.Lock()
	provider, effort := c.lead, c.target.Effort
	c.mu.Unlock()
	if ag, ok := agents.Get(provider); ok {
		if err := agents.ValidateEffort(ag, value, effort); err != nil {
			return true, rpcErrorResponse(id, -32602, fmt.Sprintf("Model %s was rejected: %v.", value, err)), nil, false
		}
	}
	request := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "session/set_model",
		"params":  map[string]any{"sessionId": sid, "modelId": value},
	}
	encoded, _ := json.Marshal(request)
	c.registerNativeTarget(string(id), "model", value, sid, true)
	return false, nil, append(encoded, '\n'), false
}

// translatedModelResponse converts a provider's session/set_model response back into the response
// shape expected for the editor's original session/set_config_option request. Provider errors remain
// errors; successful replies carry the full refreshed option set at the accepted model.
func (c *Control) translatedModelResponse(line []byte, target nativeTargetResult) []byte {
	var response map[string]json.RawMessage
	if json.Unmarshal(line, &response) != nil {
		return line
	}
	if target.success {
		result := map[string]json.RawMessage{}
		if refreshed := c.refreshModelAck(target.change.session, target.accepted); len(refreshed) > 0 {
			result["configOptions"] = c.editorOptions(refreshed)
		}
		encoded, _ := json.Marshal(result)
		response["result"] = encoded
		delete(response, "error")
	} else if rawError := response["error"]; len(rawError) > 0 && string(rawError) != "null" {
		var rpcError map[string]json.RawMessage
		if json.Unmarshal(rawError, &rpcError) == nil {
			var detail string
			_ = json.Unmarshal(rpcError["message"], &detail)
			detail = strings.TrimSpace(detail)
			if detail == "" {
				detail = strings.TrimSpace(string(rawError))
			}
			message := fmt.Sprintf("Model %s was rejected: %s.", target.change.value, detail)
			if target.accepted != "" {
				message += " Restored " + target.accepted + "."
			}
			rpcError["message"], _ = json.Marshal(message)
			response["error"], _ = json.Marshal(rpcError)
		}
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return line
	}
	return append(encoded, '\n')
}

// modelRestartSuggested recognizes an adapter's structured statement that a valid model requires a
// fresh session (for example, Grok models backed by a different agent type). Free-form error prose is
// deliberately insufficient: both the incompatibility code and recovery suggestion must be explicit.
func modelRestartSuggested(raw json.RawMessage) bool {
	incompatible, restart := false, false
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	ladder.WalkJSONStrings(value, "", func(key, value string) {
		switch ladder.CompactJSONName(key) {
		case "code":
			incompatible = incompatible || ladder.CompactJSONName(value) == "modelswitchincompatibleagent"
		case "suggestion":
			restart = restart || ladder.CompactJSONName(value) == "startnewsession"
		}
	})
	return incompatible && restart
}

// refreshModelAck rebuilds the cached option array with fresh coop dropdowns and the model
// option's currentValue set to value — the ack a synthesized-model set echoes so the editor's
// dropdown keeps the pick.
func (c *Control) refreshModelAck(sid, value string) json.RawMessage {
	refreshed := c.refreshSetup(sid)
	var arr []json.RawMessage
	if json.Unmarshal(refreshed, &arr) != nil {
		return refreshed
	}
	for i, it := range arr {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(it, &head) == nil && head.ID == "model" {
			arr[i] = withField(it, "currentValue", value)
		}
	}
	b, err := json.Marshal(arr)
	if err != nil {
		return refreshed
	}
	if sid != "" {
		c.mu.Lock()
		c.cached[sid] = b
		c.mu.Unlock()
	}
	return b
}

// refreshSetup re-renders from provider-tagged native truth. The replay flag permits an adapter that
// omits metadata on session/load to reuse only the same provider's prior controls; a cross-provider
// switch therefore cannot echo the source provider's model menu.
func (c *Control) refreshSetup(sid string) json.RawMessage {
	return c.rewriteConfigOptions(json.RawMessage("[]"), nil, sid, true)
}

// chooseAllow picks the "approve" option from a request_permission request. ACP kinds are
// allow_always / allow_once / reject_always / reject_once; prefer a lasting allow, then a one-shot
// allow, then anything allow-ish by kind or id, then the first offered option. Returns "" only when
// no options are offered.
func chooseAllow(opts []permOption) string {
	for _, want := range []string{"allow_always", "allow_once"} {
		for _, o := range opts {
			if o.Kind == want {
				return o.OptionID
			}
		}
	}
	for _, o := range opts {
		if strings.Contains(o.Kind, "allow") || strings.Contains(o.OptionID, "allow") {
			return o.OptionID
		}
	}
	if len(opts) > 0 {
		return opts[0].OptionID
	}
	return ""
}

func optionHasValue(opts []Option, v string) bool {
	for _, o := range opts {
		if o.Value == v {
			return true
		}
	}
	return false
}

func sessionIDOf(inner map[string]json.RawMessage) string {
	raw, ok := inner["sessionId"]
	if !ok {
		return ""
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// OnInitialized registers work to run once the editor's initialize has been answered. It is how the
// CLI keeps preparation that only a LATER request needs — warming other providers — off the critical
// path of the one request an editor actually waits on.
func (c *Control) OnInitialized(fn func()) { c.onInitialized = fn }

// OnTurnEnd registers fn to run whenever a prompt's turn ends with no other turn running — the
// supervisor's cue that an idle-only box replacement may go ahead. A hint only: the proxy's own check
// decides whether anything is still in flight. fn runs inside the proxy's hook, under its control
// lock, so it must return at once (a non-blocking send). Set it before serving.
func (c *Control) OnTurnEnd(fn func()) {
	previous := c.onTurnEnd
	if previous == nil {
		c.onTurnEnd = fn
		return
	}
	c.onTurnEnd = func() { previous(); fn() }
}

// Notify shows text to the editor once. The control writes only through hook output, so queued
// texts ride the next session update the agent sends — usually the start of the next turn — in
// that session, in the order they last happened: a text queued again is shown once, at the end.
func (c *Control) Notify(text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	c.notices = append(slices.DeleteFunc(c.notices, func(queued string) bool { return queued == text }), text)
	c.mu.Unlock()
}

// noticeFor takes the queued notices when line is a session update, addressed to its session.
func (c *Control) noticeFor(line []byte) []byte {
	c.mu.Lock()
	pending := len(c.notices) > 0
	c.mu.Unlock()
	if !pending {
		return nil
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "session/update" || m.Params.SessionID == "" {
		return nil
	}
	c.mu.Lock()
	if c.replays[m.Params.SessionID] != nil { // it would land inside a replayed message
		c.mu.Unlock()
		return nil
	}
	text := strings.Join(c.notices, "\n\n")
	c.notices = nil
	c.mu.Unlock()
	if text == "" {
		return nil
	}
	return c.statusMessage(m.Params.SessionID, text)
}

func (c *Control) initialized() {
	if c.onInitialized != nil {
		c.onInitialized()
	}
}
