package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/safefile"
)

type grokAgent struct{}

func checkGrokBroker(files map[string][]byte, seed NativeBrokerSeed) error {
	data, exists := files["auth.json"]
	if !exists {
		return nil
	}
	doc, err := nativePublicObject(data)
	if err != nil {
		return err
	}
	if len(doc) != 1 || len(doc[grokNativeScope]) == 0 {
		return errNativeBrokerDiverged
	}
	entry, err := nativePublicObject(doc[grokNativeScope])
	if err != nil {
		return err
	}
	for name, expected := range map[string]string{"key": seed.Marker, "auth_mode": "external", "oidc_issuer": grokIssuer, "refresh_token": "", "id_token": ""} {
		value, err := nativePublicString(entry, name)
		if err != nil || value != expected {
			return errNativeBrokerDiverged
		}
	}
	return nil
}

const grokNativeClientID = "b1a00492-073a-47ea-816f-4c329264a828"
const grokNativeScope = grokIssuer + "::" + grokNativeClientID

func (grokAgent) NativeCredentials() NativeCredentialSpec {
	return NativeCredentialSpec{Artifacts: []NativeCredentialArtifact{{Name: "auth.json", Limit: grokCredentialLimit, Required: true, Import: importGrokNative, AccessOnly: projectGrokCredential}},
		Inspect: inspectGrokNative, Renew: renewGrokNative, Complete: completeGrokNative, Broker: NativeBrokerSpec{Seed: seedGrokBroker, Routes: grokBrokerRoutes, Check: checkGrokBroker}}
}

func seedGrokBroker(selection string) (NativeBrokerSeed, error) {
	out := publicNativeSeed("coop-native-grok-v1")
	out.Family = "oauth"
	if selection != grokNativeScope {
		return out, errors.New("unsupported Grok broker selection")
	}
	helper, err := nativeJSON(map[string]any{"access_token": out.Marker, "expires_in": 3600, "issuer": grokIssuer})
	if err != nil {
		return out, err
	}
	out.Helper = helper
	out.Env["GROK_AUTH_PROVIDER_LABEL"] = "co:op broker - account selected in co:op"
	// Grok asks the helper only to sign in or to renew a record it already holds, and a headless run
	// never signs in, so a new home needs this record to start at all. It holds no grant, and it has
	// expired so that the first request renews it through the helper. Grok refuses one with no user_id.
	out.Files["auth.json"], err = nativeJSON(map[string]any{grokNativeScope: map[string]any{
		"key": out.Marker, "auth_mode": "external", "oidc_issuer": grokIssuer, "user_id": nativeBrokerUser, "email": nativeBrokerEmail,
		"create_time": "2026-01-01T00:00:00Z", "expires_at": "2026-01-01T01:00:00Z",
	}})
	return out, err
}

func grokBrokerRoutes(selection string) ([]NativeBrokerRoute, error) {
	if selection != grokNativeScope {
		return nil, errors.New("unsupported Grok broker selection")
	}
	var out []NativeBrokerRoute
	add := func(method, path, query string) {
		out = append(out, NativeBrokerRoute{Host: "cli-chat-proxy.grok.com", Method: method, Path: path, Query: query, Header: "Authorization", HeaderPrefix: "Bearer "})
	}
	add("POST", "/v1/responses", "")
	// The pinned client lists its provider's hosted MCP tools at start (GET /v1/mcp/tools/list, seen
	// refused on every run before 2026-11-07); it reads, like the lines beside it.
	for _, path := range []string{"/v1/models", "/v1/settings", "/v1/bundle/archive", "/v1/subagents/bundle", "/v1/feedback/config", "/v1/mcp/tools/list"} {
		add("GET", path, "")
	}
	// Since 1.0.77 the client asks for its account with this one fixed query (captured offline
	// through a TLS-terminating proxy); the bare line it sent before is no longer seen.
	add("GET", "/v1/user", "include=coding_data_team")
	add("GET", "/v1/billing", "format=credits")
	out = append(out, NativeBrokerRoute{Host: "cli-chat-proxy.grok.com", Method: "GET", Path: "/v1/sessions/search", Header: "Authorization", HeaderPrefix: "Bearer ",
		Queries: []NativeBrokerQuery{{Name: "limit", Values: []string{"100"}}, {Name: "query", Optional: true, MaxBytes: 4096}}})
	out = append(out, NativeBrokerRoute{Host: "code.grok.com", Method: "DELETE", Path: "/sessions/", Segment: "uuid", Suffix: "/data", Header: "Authorization", HeaderPrefix: "Bearer "})
	// The pinned client checks its API host with a bare GET / at every start. It sends no
	// credential, and Coop adds none.
	out = append(out, NativeBrokerRoute{CredentialFree: true, Host: "cli-chat-proxy.grok.com", Method: "GET", Path: "/"})
	return out, nil
}

func importGrokNative(data []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || len(doc[grokNativeScope]) == 0 {
		return nil, errors.New("native Grok selected native scope missing")
	}
	out, err := nativeJSON(map[string]json.RawMessage{grokNativeScope: doc[grokNativeScope]})
	if err != nil {
		return nil, err
	}
	_, err = inspectGrokNative(map[string][]byte{"auth.json": out}, time.Now())
	return out, err
}

func inspectGrokNative(files map[string][]byte, now time.Time) (NativeCredentialState, error) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(files["auth.json"], &doc) != nil || len(doc) != 1 {
		return NativeCredentialState{}, errors.New("invalid Grok selected inventory")
	}
	var credential grokSourceCredential
	if json.Unmarshal(doc[grokNativeScope], &credential) != nil || credential.OIDCIssuer != grokIssuer || credential.OIDCClientID != grokNativeClientID ||
		!validNativeIdentity(credential.PrincipalType) || !validNativeIdentity(credential.PrincipalID) ||
		!validNativeIdentity(credential.UserID) || credential.TeamID != "" && !validNativeIdentity(credential.TeamID) ||
		(credential.AuthMode != "oidc" && credential.AuthMode != "oauth") || !validNativeGrant(credential.Key) {
		return NativeCredentialState{}, errors.New("invalid Grok selected principal/grant")
	}
	expiry, err := time.Parse(time.RFC3339Nano, credential.ExpiresAt)
	if err != nil {
		return NativeCredentialState{}, errors.New("invalid Grok expiry")
	}
	if _, err := time.Parse(time.RFC3339Nano, credential.CreateTime); err != nil {
		return NativeCredentialState{}, errors.New("invalid Grok issuance time")
	}
	refreshable := validNativeGrant(credential.RefreshToken)
	if credential.RefreshToken != "" && !refreshable {
		return NativeCredentialState{}, errors.New("invalid Grok refresh grant")
	}
	return NativeCredentialState{Selection: grokNativeScope, Principal: nativeTuple(credential.PrincipalType, credential.PrincipalID, credential.UserID, credential.TeamID),
		AccessToken: credential.Key, AccountID: credential.UserID, ExpiresAt: expiry, Refreshable: refreshable, Ready: refreshable || expiry.After(now)}, nil
}

func renewGrokNative(ctx context.Context, files map[string][]byte, deadline time.Time, retain func([]byte) error) (map[string][]byte, error) {
	before, err := inspectGrokNative(files, time.Now())
	if err != nil {
		return nil, err
	}
	if !before.Refreshable {
		return nil, errors.New("native Grok authority needs host sign-in")
	}
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(files["auth.json"], &doc)
	var credential grokSourceCredential
	_ = json.Unmarshal(doc[grokNativeScope], &credential)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {credential.RefreshToken}, "client_id": {grokNativeClientID},
		"principal_type": {credential.PrincipalType}, "principal_id": {credential.PrincipalID}}
	raw, err := requestNativeRefresh(ctx, grokTokenURL, "application/x-www-form-urlencoded", []byte(form.Encode()), retain)
	if err != nil {
		return nil, err
	}
	next, err := completeGrokNative(files, raw, time.Now())
	if next == nil || err != nil {
		return next, err
	}
	if after, err := inspectGrokNative(next, time.Now()); err != nil || !after.ExpiresAt.After(deadline) {
		return next, errors.New("native Grok renewed; access does not cover requested deadline")
	}
	return next, nil
}

// completeGrokNative applies Grok's renewal answer, received at the given time, to the files.
func completeGrokNative(files map[string][]byte, raw []byte, at time.Time) (map[string][]byte, error) {
	before, err := inspectGrokNative(files, at)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(files["auth.json"], &doc) != nil || doc == nil {
		return nil, errors.New("native Grok authority needs host sign-in")
	}
	var response grokRefreshResponse
	if json.Unmarshal(raw, &response) != nil || !validNativeIssuedStrings(raw, "refresh_token") || !validNativeGrant(response.AccessToken) ||
		response.RefreshToken != "" && !validNativeGrant(response.RefreshToken) || response.ExpiresIn <= 0 ||
		response.ExpiresIn > int64(time.Duration(1<<63-1)/time.Second) {
		return nil, errors.New("invalid Grok issued credential; retained for recovery")
	}
	entry, err := mergeGrokCredentialRefresh(doc[grokNativeScope], response, at)
	if err != nil {
		return nil, err
	}
	doc[grokNativeScope] = entry
	out, err := nativeJSON(doc)
	if err != nil {
		return nil, err
	}
	next := cloneNativeFiles(files)
	next["auth.json"] = out
	after, err := inspectGrokNative(next, at)
	if err != nil || before.Principal != after.Principal || before.Selection != after.Selection {
		return nil, errors.New("native Grok issued authority changed identity; retained for recovery")
	}
	return next, nil
}

func (grokAgent) Usage() UsageSpec {
	return UsageSpec{Quota: grokUsageQuota, HistoryDirs: []string{"sessions"},
		Reports:       usageReportSpec{format: reportTeamUSD, label: "xAI API", endpoint: "https://management-api.x.ai/v1/billing/teams/", scope: func(s UsageReportSource) string { return "API team " + s.Team }},
		HostHomes:     func() []string { return nativeUsageHomes(".grok", "GROK_HOME", false) },
		HistoryFile:   func(path string) bool { return filepath.Base(path) == "usage.json" },
		HistoryFilter: grokUsageHistoryFilter, HistoryCacheID: "grok", ParseHistory: grokUsageHistory, Price: grokUsagePrice}
}

// Global standard endpoint, https://docs.x.ai/developers/pricing — 2026-10-01.
var grokUsageRates = map[string]usageTariff{
	"grok-4.7":                     {Input: 2, Read: .5, Write: 2, Output: 6, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.6":                     {Input: 2, Read: .5, Write: 2, Output: 6, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.5":                     {Input: 2, Read: .3, Write: 2, Output: 6, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.3":                     {Input: 1.25, Read: .2, Write: 1.25, Output: 2.5, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-build-0.1":               {Input: 1, Read: .2, Write: 1, Output: 2, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.20-multi-agent-0309":   {Input: 1.25, Read: .2, Write: 1.25, Output: 2.5, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.20-0309-reasoning":     {Input: 1.25, Read: .2, Write: 1.25, Output: 2.5, LongAt: 200000, LongInput: 2, LongOutput: 2},
	"grok-4.20-0309-non-reasoning": {Input: 1.25, Read: .2, Write: 1.25, Output: 2.5, LongAt: 200000, LongInput: 2, LongOutput: 2},
}

func grokUsagePrice(event UsageEvent) (float64, bool) {
	rate, ok := grokUsageRates[event.Model]
	if !ok {
		return 0, false
	}
	return rate.value(event)
}

func grokUsageHistoryFilter(root *os.Root, path string) (bool, error) {
	data, err := readRootUsageArtifact(root, filepath.Join(filepath.Dir(path), "summary.json"), 1<<20)
	if err != nil {
		return false, fmt.Errorf("session summary unavailable")
	}
	var summary struct {
		Kind   string `json:"session_kind"`
		Parent string `json:"parent_session_id"`
	}
	if json.Unmarshal(data, &summary) != nil {
		return false, fmt.Errorf("session summary has an unsupported format")
	}
	if summary.Kind == "" {
		return false, fmt.Errorf("session kind unavailable")
	}
	// Native parent turns fold child usage. Reading the separately persisted child as well
	// would double-charge it; user-created forks must still be read.
	if !strings.HasPrefix(summary.Kind, "subagent") {
		return true, nil
	}
	if summary.Parent == "" || filepath.Base(summary.Parent) != summary.Parent || summary.Parent == "." || summary.Parent == ".." {
		return false, fmt.Errorf("subagent parent identity unavailable")
	}
	parent := filepath.Join(filepath.Dir(filepath.Dir(path)), summary.Parent, "usage.json")
	_, err = root.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	} // surviving child-only usage is still recorded spend
	return false, err
}

type grokUsageCounters struct {
	Input       *int64 `json:"inputTokens"`
	Read        *int64 `json:"cachedReadTokens"`
	Write       *int64 `json:"cacheCreationTokens"`
	Output      *int64 `json:"outputTokens"`
	Incomplete  bool   `json:"usageIsIncomplete"`
	CostPartial bool   `json:"costIsPartial"`
	Calls       *int64 `json:"modelCalls"`
}

func grokUsageHistory(reader io.Reader) (UsageHistory, error) {
	var raw struct {
		Turns []struct {
			grokUsageCounters
			Ended  string                       `json:"endedAt"`
			Models map[string]grokUsageCounters `json:"modelUsage"`
		} `json:"turns"`
	}
	if json.NewDecoder(reader).Decode(&raw) != nil {
		return UsageHistory{}, fmt.Errorf("usage history has an unsupported format")
	}
	// No per-request ID is retained. Copies preserve endedAt, so equal unchanged inherited
	// rows can be deduplicated, but this remains weaker identity than a provider response ID.
	out := UsageHistory{Partial: true}
	for _, turn := range raw.Turns {
		models := turn.Models
		if len(models) == 0 {
			models = map[string]grokUsageCounters{"": turn.grokUsageCounters}
		}
		for model, u := range models {
			id := fmt.Sprintf("turn:%s:%s:%d:%d:%d:%d", turn.Ended, model, usageTokens(u.Input), usageTokens(u.Read), usageTokens(u.Write), usageTokens(u.Output))
			event := UsageEvent{ID: id, Model: model, Time: usageReset(turn.Ended),
				Input: usageTokens(u.Input) - usageTokens(u.Read) - usageTokens(u.Write), Read: usageTokens(u.Read), Write: usageTokens(u.Write), Output: usageTokens(u.Output), WriteKnown: u.Write != nil,
				Partial: u.Incomplete || u.CostPartial || turn.Incomplete || turn.CostPartial || u.Input == nil || u.Output == nil, ContextKnown: u.Calls != nil && *u.Calls == 1}
			if event.valid() {
				out.Events = append(out.Events, event)
			}
		}
	}
	return out, nil
}

func grokUsageQuota(ctx context.Context, input UsageQuotaInput) (UsageQuota, error) {
	if input.APIKey {
		return UsageQuota{Auth: "API key"}, nil
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return UsageQuota{}, fmt.Errorf("quota lookup requires a deadline")
	}
	if input.Current == nil {
		return UsageQuota{}, ErrUsageSignIn
	}
	state, _, err := input.Current(ctx, deadline)
	if err != nil {
		return UsageQuota{}, fmt.Errorf("credential refresh unavailable")
	}
	if state.Selection != grokNativeScope || state.AccessToken == "" || state.AccountID == "" {
		return UsageQuota{}, ErrUsageSignIn
	}
	var raw grokQuotaResponse
	err = readUsageQuota(ctx, http.MethodGet, "https://cli-chat-proxy.grok.com/v1/billing?format=credits", http.Header{
		"Authorization": {"Bearer " + state.AccessToken}, "X-Xai-Token-Auth": {"xai-grok-cli"},
		"X-Userid": {state.AccountID}, "X-Grok-Client-Version": {"1.0.116"}, "X-Grok-Client-Mode": {"headless"},
	}, nil, &raw)
	if err != nil {
		return UsageQuota{}, err
	}
	return raw.quota(), nil
}

type grokQuotaResponse struct {
	Config *struct {
		Used   *float64 `json:"creditUsagePercent"`
		Period *struct {
			Type string `json:"type"`
			End  string `json:"end"`
		} `json:"currentPeriod"`
		Unified      *bool           `json:"isUnifiedBillingUser"`
		MonthlyLimit *grokQuotaCents `json:"monthlyLimit"`
		Spent        *grokQuotaCents `json:"used"`
		End          string          `json:"billingPeriodEnd"`
	} `json:"config"`
}

type grokQuotaCents struct {
	Value int64 `json:"val"`
}

func (raw grokQuotaResponse) quota() UsageQuota {
	var out UsageQuota
	if raw.Config == nil {
		return out
	}
	bucket := UsageBucket{Name: "Credits", Used: usagePercent(raw.Config.Used)}
	if raw.Config.Used == nil && raw.Config.MonthlyLimit != nil && raw.Config.Spent != nil && raw.Config.MonthlyLimit.Value > 0 && raw.Config.Spent.Value >= 0 {
		used := float64(raw.Config.Spent.Value) / float64(raw.Config.MonthlyLimit.Value) * 100
		bucket.Used = usagePercent(&used)
		bucket.Name = "Monthly credits"
	}
	bucket.Reset = usageReset(raw.Config.End)
	if raw.Config.Period != nil {
		if raw.Config.Period.Type != "" {
			switch raw.Config.Period.Type {
			case "USAGE_PERIOD_TYPE_WEEKLY":
				bucket.Name = "Weekly credits"
			case "USAGE_PERIOD_TYPE_MONTHLY":
				bucket.Name = "Monthly credits"
			default:
				bucket.Name = raw.Config.Period.Type + " credits"
			}
		}
		if raw.Config.Period.End != "" {
			bucket.Reset = usageReset(raw.Config.Period.End)
		}
	}
	if raw.Config.Unified != nil && *raw.Config.Unified {
		out.Note = "shared credit pool"
	}
	out.Buckets = append(out.Buckets, bucket)
	return out
}

// Scaffold: the pinned 1.0.77 client reads a project's AGENTS.md itself (InstructionFile) and its
// skills from <repo>/.grok/skills, so a selected Grok gets that link to the shared source, as Codex
// does. Both are project scope, which this client loads only in a trusted folder (BoxEnv).
func (grokAgent) Scaffold() ScaffoldSpec {
	return ScaffoldSpec{Project: ScaffoldLayout{Dir: ".grok"}}
}

func (grokAgent) ReviewOutput(raw string, _ ReviewOutputContract) (string, bool) { return raw, true }
func (grokAgent) ReviewFooterLine(string) bool                                   { return false }
func (grokAgent) PlainOutputProbe() PlainOutputProbe                             { return nil }

func init() { register(grokAgent{}) }

func (grokAgent) Name() string { return "grok" }

// SkillsCapable: the pinned 1.0.77 client discovers skills natively from ~/.grok/skills/<name>/
// SKILL.md — the directory Coop's shared projection already targets (~/.<agent>/skills) — and lists
// them in `grok inspect`. Project-scope .grok/skills outranks user scope in its own precedence, so a
// repository's own skills still win over the projected copy; that scope needs the folder trust
// BoxEnv turns off.
func (grokAgent) SkillsCapable() bool { return true }
func (grokAgent) DisplayName() string { return "Grok" }
func (grokAgent) Vendor() string      { return "xAI" }

// Stream: grok's streaming-json carries a tool lifecycle with ids. Captured against the 1.0.25
// client (the v0.2.101 CLI emitted only `thought`, `text` and `end`): every tool opens with a
// `tool_call` under a `toolCallId` and ends at ACP's completed, failed or cancelled — on a
// `tool_call_update`, or on the `tool_call` itself — as the binary's own format notes say the
// stream is "derived from the agent's ACP session updates". A shell command that exits non-zero still completes — its exit code is in
// rawOutput. Re-probe before changing this: the watchdog suspends its idle deadline on these
// events.
func (grokAgent) Stream() StreamSpec {
	return StreamSpec{
		Format: StreamGrokJSON, Flags: []string{"--output-format", "streaming-json"}, TrailingArgs: 2,
	}
}

// grokReadOnlyTools locks a consult to file-read + search only. grok's --permission-mode
// plan is a NO-OP in headless (only bypassPermissions takes effect via that flag —
// artifacts/doc-14-headless-mode.md), so it can't make a peer read-only. With --tools set,
// ONLY the listed tools exist and default/MCP tool injection is disabled, so the agent
// physically can't edit, write, or run shell — a genuine read-only advisor.
const grokReadOnlyTools = "read_file,grep,list_dir"

// base is grok's command plus the resolved model. The box IS the sandbox, so the default
// bakes in bypassPermissions — the ONE permission mode grok honors via --permission-mode in
// headless, and it applies in the TUI too. An empty COOP_GROK_CMD still yields a runnable grok.
func (grokAgent) base(cfg *config.Config) []string {
	b := cfg.Cmd("COOP_GROK_CMD", "grok --permission-mode bypassPermissions")
	if len(b) == 0 { // an explicitly-empty override must still leave a runnable executable
		b = []string{"grok"}
	}
	if cfg.EvalDisableWebTools {
		b = append(b, "--disable-web-search")
	}
	return withEffort(withModel(b, cfg.ModelFor("grok")), grokAgent{}, cfg.EffortFor("grok"))
}

func (a grokAgent) Interactive(cfg *config.Config) []string { return a.base(cfg) }

// LaunchArgs changes nothing: grok's own -p already runs one prompt and exits.
func (grokAgent) LaunchArgs(typed, native []string) []string { return slices.Concat(typed, native) }

func (grokAgent) InteractiveInvocation(cmd []string) bool {
	return nativeInteractiveCommand(cmd, []string{"-p", "--single", "--prompt-file", "--prompt-json", "--output-format", "--help", "-h", "--version", "-v", "login", "logout", "auth", "mcp", "inspect", "update", "agent", "doctor", "sessions", "models", "usage"}, []string{"--model", "--effort"})
}

// Headless is grok's single-turn form: `grok -p "<prompt>"` prints one response and exits.
// -p/--single takes the prompt as its VALUE, so the prompt must be the token right after it
// (never a flag) — hence it's appended last, after base's model/permission flags.
func (a grokAgent) Headless(cfg *config.Config, prompt string) []string {
	return append(a.base(cfg), "-p", prompt)
}

func (a grokAgent) HeadlessSession(cfg *config.Config, prompt, id string, resume bool) ([]string, bool) {
	if !ValidSessionID(id) {
		return nil, false
	}
	flag := "--session-id"
	if resume {
		flag = "--resume"
	}
	return append(a.base(cfg), flag, id, "-p", prompt), true
}

// ACP is grok's own binary running an ACP (JSON-RPC-over-stdio) server. The model flag
// belongs to `grok agent` and must come BEFORE the `stdio` mode (the stdio subcommand takes
// no options — artifacts/doc-15-agent-mode-ACP.md), so it's `grok agent [--model <m>] stdio`.
func (grokAgent) ACP(cfg *config.Config) []string {
	a := withEffort(withModel([]string{"grok", "agent"}, cfg.ModelFor("grok")), grokAgent{}, cfg.EffortFor("grok"))
	return append(a, "stdio")
}

// ACPFinalChunk: every assistant chunk is answer text — grok's adapter streams no separate commentary phase.
func (grokAgent) ACPFinalChunk(json.RawMessage) bool { return true }

func (grokAgent) ACPProgressChunk(json.RawMessage) bool { return false }

func (grokAgent) ACPMissingTranscript(string, string) bool { return false }

// PresetSessionID: grok's -s/--session-id names a NEW conversation by UUID and --resume
// re-enters one, so coop can pin its own id like claude.
func (grokAgent) PresetSessionID() bool { return true }

func (a grokAgent) StartSession(cfg *config.Config, id string) []string {
	if id == "" {
		return a.Interactive(cfg)
	}
	return append(a.base(cfg), "--session-id", id)
}

// Resume re-enters the coop-owned session id in Grok's cwd-scoped native store. No exact
// cwd/id match means fresh, so another fork, loop, or consult session cannot be selected.
func (a grokAgent) Resume(cfg *config.Config, home, ws, id string) ([]string, bool) {
	if ValidSessionID(id) && grokHasSession(home, ws, id) {
		return append(a.base(cfg), a.ResumeArgs(id)...), true
	}
	return a.Interactive(cfg), false
}

func (grokAgent) ResumeArgs(id string) []string { return []string{"--resume", id} }

func (grokAgent) WatchSessions(home, cwd string) func() []string {
	return watchSessionFiles(func(visit sessionFileVisitor) bool {
		return visitGrokBuckets(home, cwd, func(root *os.Root, bucket string) bool {
			dir, err := root.Open(bucket)
			if err != nil {
				return false
			}
			defer dir.Close()
			return scanSessionDir(dir, func(entry os.DirEntry) bool {
				if !entry.IsDir() || !ValidSessionID(entry.Name()) {
					return false
				}
				path, info := grokSessionSummary(root, filepath.Join(bucket, entry.Name()))
				return info != nil && visit(root, path, info)
			})
		})
	}, func(root *os.Root, path string) string {
		data, err := readRootUsageArtifact(root, path, 1<<20)
		var summary struct {
			Kind string `json:"session_kind"`
		}
		// Older interactive summaries omit the kind. A marked automation or child
		// session can share this bucket but cannot identify the interactive run.
		if err != nil || json.Unmarshal(data, &summary) != nil || summary.Kind != "" && summary.Kind != "interactive" {
			return ""
		}
		return filepath.Base(filepath.Dir(path))
	})
}

func grokImportSummary(m *forkHistory, path string) (os.FileInfo, error) {
	f, err := safefile.OpenRegular(m.root, filepath.Join(path, "summary.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

func (grokAgent) importForkHistory(m *forkHistory) error {
	return m.each("sessions", func(e os.DirEntry) error {
		if !e.IsDir() {
			return nil
		}
		bucket := filepath.Join("sessions", e.Name())
		decoded, err := url.PathUnescape(e.Name())
		marker := err != nil || !filepath.IsAbs(decoded)
		if marker {
			data, err := safefile.ReadRegular(m.root, filepath.Join(bucket, ".cwd"), 4096)
			if err != nil {
				return nil
			}
			decoded = strings.TrimSpace(string(data))
		}
		if !slices.Contains(m.workspaces, decoded) {
			return nil
		}
		return m.each(bucket, func(session os.DirEntry) error {
			if !session.IsDir() || !ValidSessionID(session.Name()) {
				return nil
			}
			path := filepath.Join(bucket, session.Name())
			dir, err := safefile.OpenDir(m.root, path)
			if err != nil {
				return err
			}
			mode, err := safefile.LstatMode(dir, "summary.json")
			dir.Close()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !mode.IsRegular() {
				return nil
			}
			info, err := grokImportSummary(m, path)
			if err != nil {
				return err
			}
			if info.ModTime().Before(m.since) {
				return nil
			}
			if err := m.sidecars(path); err != nil {
				return err
			}
			if copied, err := os.Stat(filepath.Join(m.dest, path, "summary.json")); err != nil || !copied.Mode().IsRegular() {
				return errors.New("session changed during import")
			}
			if marker {
				check, err := safefile.ReadRegular(m.root, filepath.Join(bucket, ".cwd"), 4096)
				if err != nil || strings.TrimSpace(string(check)) != decoded {
					return errors.New("session folder changed during import")
				}
				if err := os.WriteFile(filepath.Join(m.dest, bucket, ".cwd"), []byte(decoded), 0600); err != nil {
					return err
				}
			}
			m.ids[session.Name()] = true
			return nil
		})
	})
}

// grokHasSession matches Grok's native sessions/<cwd-bucket>/<session-id> layout. Ordinary
// buckets URL-encode cwd; overlong names record it in a bounded .cwd file instead.
func grokHasSession(home, ws, id string) bool {
	return visitGrokBuckets(home, ws, func(root *os.Root, bucket string) bool {
		_, info := grokSessionSummary(root, filepath.Join(bucket, id))
		return info != nil
	})
}

func grokSessionSummary(root *os.Root, session string) (string, os.FileInfo) {
	info, err := root.Lstat(session)
	if err != nil || !info.IsDir() {
		return "", nil
	}
	path := filepath.Join(session, "summary.json")
	marker, err := root.Lstat(path)
	if err != nil || !marker.Mode().IsRegular() {
		return "", nil
	}
	return path, marker
}

func visitGrokBuckets(home, ws string, visit func(*os.Root, string) bool) bool {
	root, err := openSessionRoot(filepath.Join(home, "sessions"))
	if err != nil {
		return false
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	defer dir.Close()
	return scanSessionDir(dir, func(entry os.DirEntry) bool {
		return entry.IsDir() && grokBucketCWD(root, entry.Name()) == ws && visit(root, entry.Name())
	})
}

func grokBucketCWD(root *os.Root, bucket string) string {
	if cwd, err := url.PathUnescape(bucket); err == nil && filepath.IsAbs(cwd) {
		return cwd
	}
	path := filepath.Join(bucket, ".cwd")
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4<<10 {
		return ""
	}
	f, err := openSessionMetadata(root, path)
	if err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, (4<<10)+1))
	_ = f.Close()
	if err != nil || len(data) > 4<<10 {
		return ""
	}
	cwd := strings.TrimSpace(string(data))
	if !filepath.IsAbs(cwd) {
		return ""
	}
	return cwd
}

func (grokAgent) LoginConfig(*config.Config) (MCPConfig, error) { return MCPConfig{}, nil }

// Login: device-code flow for the box (no browser, and grok's OAuth redirect can't reach the
// host), mirroring codex's split.
func (grokAgent) Login(*config.Config) []string {
	return []string{"grok", "login", "--device-auth"}
}

// UpdateControls: the pinned 1.0.77 checks for a CLI update on launch unless
// GROK_DISABLE_AUTOUPDATER is set (its own documentation, embedded in the binary).
func (grokAgent) UpdateControls() UpdateControls {
	return UpdateControls{Env: []string{"GROK_DISABLE_AUTOUPDATER=1"}}
}

// Models are grok's current model ids. Illustrative — any id the CLI accepts works.
func (grokAgent) Models() []string {
	return []string{"grok-4.7", "grok-4.6", "grok-4.5", "grok-composer-2.5-fast"}
}

// ExampleModel: the flagship id.
func (grokAgent) ExampleModel() string { return "grok-4.5" }

// ModelEnv: grok reads no default-model env var; the model is -m/--model or config.toml.
func (grokAgent) ModelEnv() string { return "" }

// Effort: grok takes --reasoning-effort <level> (alias --effort) on `grok` and `grok agent`.
func (grokAgent) Effort() EffortSpec {
	return EffortSpec{Flag: "--reasoning-effort", Aliases: []string{"--effort"}}
}

// EffortEnv: grok reads no effort env var; the flag in base()/ACP is the coop-driven path.
func (grokAgent) EffortEnv() string { return "" }

// InstructionFile: grok's primary project-rules file is AGENTS.md (it also reads CLAUDE.md
// for compatibility).
func (grokAgent) InstructionFile() string { return "AGENTS.md" }

// NativeSubagents: Grok 1.0 loads agent definitions from ~/.grok/agents/*.md.
func (grokAgent) NativeSubagents() NativeSubagentSupport {
	return NativeSubagentSupport{HomeDir: ".grok/agents", Render: renderGrokSubagent, Effort: grokNativeEffort}
}

func renderGrokSubagent(role NativeSubagent) (filename, content string) {
	return role.Name + ".md", nativeMarkdown(role.Prompt, [2]string{"name", role.Name},
		[2]string{"description", role.Description}, [2]string{"model", role.Model}, [2]string{"effort", role.Effort})
}

// grokNativeEffort: a Grok agent definition takes exactly these; Grok drops a definition with any
// other effort without a word.
func grokNativeEffort(effort string) error {
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return nil
	}
	return fmt.Errorf("a Grok subagent's effort is low, medium, high, xhigh or max, not %q", effort)
}

func (grokAgent) AuthMarker() (file, envKey string) { return "auth.json", "XAI_API_KEY" }

// CredentialEnvKeys is grok's only token env var (the OIDC/auth-provider vars configure a
// mechanism, not a token coop scopes).
func (grokAgent) CredentialEnvKeys() []string { return []string{"XAI_API_KEY"} }

func (grokAgent) CredentialBroker() CredentialBrokerSpec { return CredentialBrokerSpec{} }

func (grokAgent) LiveCredentials() LiveCredentialSpec {
	return LiveCredentialSpec{
		Artifacts: []CredentialArtifact{{
			Name: "auth.json", Primary: true, Project: projectGrokCredential,
		}},
		AuthSignals: []string{"not signed in", "authentication required", "unauthorized"},
	}
}

type grokAccessCredential struct {
	Key           string `json:"key"`
	ExpiresAt     string `json:"expires_at"`
	AuthMode      string `json:"auth_mode"`
	OIDCIssuer    string `json:"oidc_issuer"`
	OIDCClientID  string `json:"oidc_client_id"`
	PrincipalID   string `json:"principal_id"`
	PrincipalType string `json:"principal_type"`
	UserID        string `json:"user_id"`
	TeamID        string `json:"team_id"`
	CreateTime    string `json:"create_time"`
}

type grokSourceCredential struct {
	grokAccessCredential
	RefreshToken string `json:"refresh_token"`
}

func decodeGrokSourceCredential(data []byte) (map[string]grokSourceCredential, error) {
	var source map[string]json.RawMessage
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, fmt.Errorf("decode Grok credential: %w", err)
	}
	if len(source) == 0 {
		return nil, fmt.Errorf("grok credential has no access-only auth shape")
	}
	credentials := make(map[string]grokSourceCredential, len(source))
	for key, raw := range source {
		var entry grokSourceCredential
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, fmt.Errorf("grok credential contains a non-object entry")
		}
		if entry.Key == "" || entry.AuthMode == "" || entry.OIDCIssuer == "" ||
			entry.OIDCClientID == "" || entry.PrincipalID == "" || entry.PrincipalType == "" ||
			entry.UserID == "" || entry.TeamID == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, entry.ExpiresAt); err != nil {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, entry.CreateTime); err != nil {
			continue
		}
		credentials[key] = entry
	}
	if len(credentials) == 0 {
		return nil, fmt.Errorf("grok credential has no access-only auth shape")
	}
	return credentials, nil
}

func decodeGrokAccessCredential(data []byte) (map[string]grokAccessCredential, error) {
	source, err := decodeGrokSourceCredential(data)
	if err != nil {
		return nil, err
	}
	projected := make(map[string]grokAccessCredential, len(source))
	for key, entry := range source {
		projected[key] = entry.grokAccessCredential
	}
	return projected, nil
}

func projectGrokCredential(data []byte) ([]byte, error) {
	projected, err := decodeGrokAccessCredential(data)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		return nil, fmt.Errorf("encode Grok credential: %w", err)
	}
	return append(encoded, '\n'), nil
}

func (a grokAgent) ActiveCredentialEnvKeys(_ string, markerPresent bool) []string {
	if markerPresent {
		return nil
	}
	return a.CredentialEnvKeys()
}

// NativeMCPFile is the file in the settings dir that holds the person's own MCP servers.
func (grokAgent) NativeMCPFile() string { return "config.toml" }

func (a grokAgent) SettingsFile() string        { return a.NativeMCPFile() }
func (grokAgent) DefaultSettings(string) string { return "" }
func (grokAgent) SettingsHistoryDir() string    { return "sessions" }
func (grokAgent) ValidateSettings(path string, shared bool) error {
	return mcp.ValidateGrokSettings(path, shared)
}
func (grokAgent) SettingsChanges(before, after []byte) ([]string, error) {
	return tomlSettingsChanges(before, after)
}

// MCP: Grok reads [mcp_servers.*] TOML from ~/.grok/config.toml. Its HTTP servers accept headers
// with ${VAR} expansion, so GenerateGrok translates shared bearer references and returns the names
// whose values the box must capture. The user's other settings are preserved and never rewritten.
func (grokAgent) MCP(cfg *config.Config, _ string) (MCPConfig, error) {
	if cfg.MCPFile == "" {
		return MCPConfig{}, nil
	}
	dir, err := cfg.AgentSettingsDir("grok")
	if err != nil {
		return MCPConfig{}, err
	}
	var gx string
	var requiredEnv []string
	file := filepath.Join(dir, "config.toml")
	if body, selected := cfg.NativeSettings("grok"); selected {
		gx, requiredEnv, err = mcp.GenerateGrokSnapshot(cfg.MCPFile, file, body)
	} else {
		gx, requiredEnv, err = mcp.GenerateGrok(cfg.MCPFile, file)
	}
	if err != nil {
		return MCPConfig{}, err
	}
	return MCPConfig{
		Mounts:      []MCPMount{{Content: gx, BoxPath: cfg.HomeInBox + "/.grok/config.toml"}},
		RequiredEnv: requiredEnv,
	}, nil
}

// ACPMCPServers is nil: this agent's ACP adapter reads the config.toml MCP mounts,
// so passing the servers again would register every one of them twice.
func (grokAgent) ACPMCPServers(MCPConfig, string, func(string) (string, bool)) (mcp.SessionServers, error) {
	return mcp.SessionServers{}, nil
}

// EnsureDefaults is a no-op: grok launches in the mounted repo (a project dir) with its
// auth.json mounted, so it goes straight to work without a first-run prompt to pre-answer.
// (Any config.toml keys a fresh box turns out to need are a box-verified finalization item.)
func (grokAgent) EnsureDefaults(*config.Config, string) error                     { return nil }
func (grokAgent) DefaultsPublication(*config.Config) ([]ConfigPublication, error) { return nil, nil }

// ACPRateLimitSignals: the 1.0.25 ACP adapter, replayed against each quota status, reports a
// 402 — its "run out of credits" — as a generic -32603 "Internal error" whose only mark is
// data.http_status 402, set from the HTTP response whatever the server's body says. Its 429 needs no
// signal: the error's own message is "Rate limited", which the shared prose check already reads.
func (grokAgent) ACPRateLimitSignals() []ACPSignal {
	return []ACPSignal{{Key: "http_status", Value: "402"}}
}

// ACPSessionSettings: Grok carries Coop's restart target in the `grok agent ... stdio` launch
// command. Its adapter exposes models through session/new and session/set_model; a cross-agent
// selection asks for a fresh session, which the ACP controller handles by restarting at this target.
func (grokAgent) ACPSessionSettings(Target) []ACPSessionSetting { return nil }

// BoxEnv: grok reads its config + auth from ~/.grok, where coop mounts its profile. The telemetry
// switch is off: left on, the pinned 1.0.77 client looks up api.mixpanel.com and grok.com dozens
// of times per prompt, and api.x.ai too — 128 blocked lookups in one filtered run, a burst alert
// every time, and detail the record had to drop — and with it off it looks up none of them and
// answers the same.
//
// Folder trust is off too, as it is pre-answered for Claude and Codex: the box is
// the sandbox. The client loads the project's AGENTS.md and .grok/skills (with its MCP, LSP and
// hooks) only after `--trust` or an interactive grant, which a headless run never gives; untrusted,
// `grok inspect` lists none of them. Its embedded docs say GROK_FOLDER_TRUST=0 ungates them all,
// and with it `grok inspect` lists both.
func (a grokAgent) BoxEnv(string) []string {
	return append([]string{"GROK_TELEMETRY_ENABLED=false", "GROK_FOLDER_TRUST=0"}, a.UpdateControls().Env...)
}

func (grokAgent) HomeFallbacks() []HomeFallback { return nil }

// Native 1.0.25 fresh/resume captures (2026-09-13): text deltas exclude thought,
// end carries invocation-local usage/cost, and output_tokens includes reasoning.
// A total matching input+output identifies this format; otherwise keep older
// streams' separate reasoning count, as the loop decoder does.
const grokConsultText = `grok_text() {
	jq -ers 'select(all(.[]; type=="object")) | select(.[-1].type=="end")
		| select([.[] | select(.type=="end")]|length==1)
		| select(all(.[]; .type!="error"))
		| [.[] | select(.type=="text") | .data | select(type=="string")]
		| join("") | select(test("[^[:space:]]"))'
}
grok_delegate_text() {
	jq --unbuffered -jr '
		if .type=="text" and (.data|type)=="string" then .data
		elif .type=="error" and (.message|type)=="string" then .message, "\n"
		elif .type=="end" then "\n"
		else empty end'
}
grok_errors() {
	jq -r 'select(type=="object" and (.type|type)=="string" and (.type|ascii_downcase|contains("error")))
		| tojson, ((.message | select(type=="string") | sub("^[^{]*"; "") | try fromjson catch null
			| objects | .http_status) as $status
			| if $status==401 then "authentication required" elif $status==402 then "rate limit exceeded" else empty end)'
}
`

const grokConsultUsage = `select(.[-1].type=="end")
		| select([.[] | select(.type=="end")]|length==1) | .[-1]
		| select((.usage|type)=="object")
		| {input:.usage.input_tokens, fresh:.usage.input_tokens, output:.usage.output_tokens,
		   read:(.usage.cache_read_input_tokens // 0), write:(.usage.cache_creation_input_tokens // 0),
		   reasoning:(.usage.reasoning_tokens // 0), total:.usage.total_tokens, cost:.total_cost_usd}
		| select(.input|token) | select(.output|token) | select(.read|token) | select(.write|token)
		| .input=(.input + .read + .write) | select(.input<=1000000000)
		| if .total>0 and .total==(.input + .output) then .
		  else select(.reasoning|token) | .output=(.output + .reasoning) | select(.output<=1000000000) end
		| if (.cost|type=="number" and isfinite and .>=0) then . else del(.cost) end`

// grokConsultCommand is the read-only consult of one session, read-only through the tool allowlist
// (see grokReadOnlyTools). -p takes the prompt as its value, so the prompt goes last. grok 1.0.116
// shows its model only an excerpt of a prompt of about 100 KB or more, in either form, with the path
// of the whole prompt and the lines to read from it.
func grokConsultCommand(session string) string {
	command := `grok_run grok ${grok_eval_web_tools:-} --tools "` + grokReadOnlyTools + `" ` + session + ` --output-format streaming-json ${model:+--model "$model"} ${effort:+--reasoning-effort "$effort"}`
	return consultPromptShell(command+` -p "$prompt"`, command+` --prompt-file "$prompt_file"`)
}

func (grokAgent) ConsultFresh() string {
	return "printf '%s' \"$id\" >\"$candidate_idfile\"\n" + grokConsultCommand(`--session-id "$id"`)
}

func (grokAgent) ConsultResume() string {
	return grokConsultCommand(`--resume "$id"`)
}

func (grokAgent) DelegateExec() string {
	return `grok ${grok_eval_web_tools:-} --permission-mode bypassPermissions --output-format streaming-json ${model:+--model "$model"} ${effort:+--reasoning-effort "$effort"} -p "$prompt"`
}

func (grokAgent) UsagePrelude() string {
	return `grok_eval_web_tools=
if [ "${COOP_EVAL_DISABLE_WEB_TOOLS:-0}" = 1 ]; then
	grok_eval_web_tools='--disable-web-search'
fi
` + grokConsultText + consultPeerRowShell("grok", grokConsultUsage)
}
func (a grokAgent) ShellPrelude() string {
	return a.UsagePrelude() + consultCaptureShell("grok", "Grok")
}

// LockedClients uses the exact native build whose CLI and ACP behavior is
// retained in this repository. The immutable vendor object is checked against
// Coop's embedded digest before it is decompressed or made executable.
func (grokAgent) LockedClients(platform ClientPlatform) []LockedClient {
	if !platform.valid() {
		return nil
	}
	arch, digest := "aarch64", "022c2aa1f02922cdb19cb2cfbc39830bb6fae21c3e53147cb4bffb08f22d86ce"
	if platform.Architecture == "amd64" {
		arch, digest = "x86_64", "042653b4480e9f43e7de448e0fb79a10c720dd85109c316ff7202fb6f5b77861"
	}
	destination := lockedClientRoot + "/native/grok"
	client := LockedClient{Version: "1.0.116", Binary: "grok", Exec: []string{destination},
		RequiredExecutables: []LockedExecutable{{Path: destination, Version: "1.0.116"}},
		NativeArtifact: &LockedNativeArtifact{
			URL:    "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-" + arch + ".gz",
			SHA256: digest, Destination: destination,
		}}
	cli, acp := client, client
	cli.Client, acp.Client = egress.ClientCLI, egress.ClientACP
	return []LockedClient{cli, acp}
}

func (a grokAgent) NetworkBundle(input NetworkBundleInput) (egress.Bundle, error) {
	return directNetworkBundle(a.Name(), "access-file", input,
		[]string{"auth.x.ai", "cli-chat-proxy.grok.com", "code.grok.com"},
		[]string{"https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-aarch64.gz"})
}

// NetworkAuthSelection: restricted networking serves Grok's signed-in login, never an API key.
func (grokAgent) NetworkAuthSelection(_ string, markerPresent bool) (NetworkAuthSelection, error) {
	if !markerPresent {
		return NetworkAuthSelection{}, fmt.Errorf("grok API-key authentication is unsupported for filtered networking")
	}
	return NetworkAuthSelection{AuthMode: "access-file"}, nil
}

const (
	// grokIssuer is the pinned client's OIDC issuer, and grokTokenURL the token endpoint its
	// discovery document names. Both are constants, never read from the stored login: the profile
	// is mounted read-write into boxes, so a stored or discovered endpoint would let an agent aim
	// the host's refresh — a POST of fields it chose — anywhere, past any network filter.
	grokIssuer          = "https://auth.x.ai"
	grokTokenURL        = "https://auth.x.ai/oauth2/token"
	grokCredentialLimit = 1 << 20
)

// mergeGrokCredentialRefresh edits the renewed fields into one stored entry, as the client writes
// them — key, refresh_token, create_time and expires_at — and keeps every field coop does not model.
func mergeGrokCredentialRefresh(stored json.RawMessage, response grokRefreshResponse, issuedAt time.Time) (json.RawMessage, error) {
	if response.AccessToken == "" || response.ExpiresIn <= 0 {
		return nil, errors.New("grok credential refresh returned an unusable access token")
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(stored, &entry); err != nil {
		return nil, fmt.Errorf("decode Grok credential entry: %w", err)
	}
	issued := issuedAt.UTC()
	expiresAt := issued.Add(time.Duration(response.ExpiresIn) * time.Second)
	fields := map[string]string{
		"key": response.AccessToken, "create_time": issued.Format(time.RFC3339Nano), "expires_at": expiresAt.Format(time.RFC3339Nano),
	}
	if response.RefreshToken != "" {
		fields["refresh_token"] = response.RefreshToken // an omitted one means the stored one still stands
	}
	for name, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		entry[name] = encoded
	}
	renewed, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("encode Grok credential entry: %w", err)
	}
	return renewed, nil
}

type grokRefreshResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (grokAgent) ModelCatalog() ModelCatalogSpec {
	return ModelCatalogSpec{ACPAuthMethod: grokCatalogAuthMethod, ParseACP: func(raw json.RawMessage) []Model {
		var doc acpModelCatalog
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		return ParseACPAvailableModels(doc.Models)
	}}
}

func grokCatalogAuthMethod(raw json.RawMessage) (string, error) {
	var initialized struct {
		AuthMethods []struct {
			ID   string `json:"id"`
			Meta struct {
				ExternalProvider bool `json:"external_provider"`
			} `json:"_meta"`
		} `json:"authMethods"`
	}
	const method = "grok.com"
	count, external := 0, false
	if json.Unmarshal(raw, &initialized) == nil {
		for _, advertised := range initialized.AuthMethods {
			if advertised.ID == method {
				count++
				external = advertised.Meta.ExternalProvider
			}
		}
	}
	// The same method can start device sign-in without this exact external-helper marker.
	if count != 1 || !external {
		return "", errors.New("grok's noninteractive credential broker is unavailable")
	}
	return method, nil
}

// OnePrompt is -p, --single: one prompt, then exit.
func (grokAgent) OnePrompt(cmd []string) bool { return onePromptCommand(cmd, "-p", "--single") }
