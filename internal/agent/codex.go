package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/pelletier/go-toml/v2"
)

type codexAgent struct{}

func (codexAgent) NativeCredentials() NativeCredentialSpec {
	return NativeCredentialSpec{ControllerImport: codexControllerImport,
		APIKeyFiles: func(key string) (map[string][]byte, error) {
			data, err := nativeJSON(codexSourceCredential{AuthMode: "apikey", OpenAIAPIKey: key})
			return map[string][]byte{"auth.json": data}, err
		},
		Environment: nativeAPIEnvironment("apikey", "OPENAI_API_KEY"),
		Artifacts:   []NativeCredentialArtifact{{Name: "auth.json", Limit: codexCredentialLimit, Required: true, Import: importCodexNative, AccessOnly: projectCodexCredential}},
		Inspect:     inspectCodexNative, Renew: renewCodexNative, Complete: completeCodexNative,
		Broker: NativeBrokerSpec{Seed: seedCodexBroker, Routes: codexBrokerRoutes, Backend: codexBackendPlan, Check: checkCodexBroker},
	}
}

func checkCodexBroker(files map[string][]byte, seed NativeBrokerSeed) error {
	want, err := nativePublicObject(seed.Files["auth.json"])
	if err != nil {
		return err
	}
	have, err := nativePublicObject(files["auth.json"])
	if err != nil {
		return err
	}
	for _, name := range []string{"agent_identity", "personal_access_token", "bedrock_api_key", "bedrock_access_keys"} {
		if value, exists := have[name]; exists && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errNativeBrokerDiverged
		}
	}
	mode, err := nativePublicString(have, "auth_mode")
	if err != nil {
		return err
	}
	wantMode, _ := nativePublicString(want, "auth_mode")
	key, err := nativePublicString(have, "OPENAI_API_KEY")
	if err != nil {
		return err
	}
	if wantMode == "apikey" {
		if mode != "apikey" || key != seed.Marker || len(have["tokens"]) > 0 && !bytes.Equal(bytes.TrimSpace(have["tokens"]), []byte("null")) {
			return errNativeBrokerDiverged
		}
		return nil
	}
	if mode != "chatgptAuthTokens" || key != "" {
		return errNativeBrokerDiverged
	}
	tokens, err := nativePublicObject(have["tokens"])
	if err != nil {
		return err
	}
	wanted, err := nativePublicObject(want["tokens"])
	if err != nil {
		return err
	}
	for _, name := range []string{"access_token", "id_token", "refresh_token"} {
		actual, err := nativePublicString(tokens, name)
		if err != nil {
			return err
		}
		expected, _ := nativePublicString(wanted, name)
		if actual != expected {
			return errNativeBrokerDiverged
		}
	}
	account, err := nativePublicString(tokens, "account_id")
	if err != nil || account != NativeBrokerAccount {
		return errNativeBrokerDiverged
	}
	return nil
}

func seedCodexBroker(selection string) (NativeBrokerSeed, error) {
	return CodexSlotSeed(selection, "")
}

// CodexSlotSeed labels an additional client's public marker. The normal
// persistent home's markers must remain byte-for-byte stable.
func CodexSlotSeed(selection, slot string) (NativeBrokerSeed, error) {
	out := publicNativeSeed("coop-native-codex-v1")
	out.Family = selection
	// A backend account's box is an API-key box: the public marker rides CODEX_API_KEY and the
	// launchers pick the key sign-in. Only the trusted hop knows which server and key it means.
	backend := CodexBackendKind(selection)
	if selection != "chatgpt" && selection != "apikey" && !backend {
		return out, errors.New("unsupported Codex broker selection")
	}
	identity := map[string]any{"chatgpt_account_id": NativeBrokerAccount, "chatgpt_user_id": nativeBrokerUser}
	id, err := brokerJWT(map[string]any{"email": nativeBrokerEmail, "sub": nativeBrokerUser, "https://api.openai.com/auth": identity})
	if err != nil {
		return out, err
	}
	claims := map[string]any{"exp": nativeBrokerExpiry, "https://api.openai.com/auth": identity, "coop_broker": true}
	if slot != "" {
		claims["coop_slot"] = slot
	}
	out.Marker, err = brokerJWT(claims)
	if err != nil {
		return out, err
	}
	raw, err := nativeJSON(map[string]any{"auth_mode": "chatgptAuthTokens", "OPENAI_API_KEY": nil,
		"tokens":       map[string]any{"id_token": id, "access_token": out.Marker, "refresh_token": "", "account_id": NativeBrokerAccount},
		"last_refresh": "2026-01-01T00:00:00Z"})
	out.Files["auth.json"] = raw
	out.Env["COOP_NATIVE_CODEX_FAMILY"] = selection
	if backend {
		out.Env["COOP_NATIVE_CODEX_FAMILY"] = "apikey"
	}
	if selection == "apikey" || backend {
		out.Marker = "coop-native-codex-v1"
		if slot != "" {
			out.Marker += "-" + slot
		}
		out.Env["CODEX_API_KEY"] = out.Marker
	}
	return out, err
}

func codexBrokerRoutes(selection string) ([]NativeBrokerRoute, error) {
	out := []NativeBrokerRoute{
		{CredentialFree: true, Host: "chatgpt.com", Method: "GET", Path: "/backend-api/plugins/featured", Query: "platform=codex"},
	}
	if selection == "apikey" {
		for _, route := range []struct{ method, path string }{{"POST", "/v1/responses"}, {"GET", "/v1/responses"}, {"POST", "/v1/responses/compact"}, {"POST", "/v1/images/generations"}, {"POST", "/v1/images/edits"}} {
			out = append(out, NativeBrokerRoute{Host: "api.openai.com", Method: route.method, Path: route.path, Header: "Authorization", HeaderPrefix: "Bearer "})
		}
		return out, nil
	}
	if CodexBackendKind(selection) {
		// A backend's routes come from its account (Broker.Backend), never from the name of its kind.
		return nil, errors.New("a Codex backend account's routes need its account")
	}
	if selection != "chatgpt" {
		return nil, errors.New("unsupported Codex broker selection")
	}
	add := func(method, path, query string) {
		out = append(out, NativeBrokerRoute{Host: "chatgpt.com", Method: method, Path: path, Query: query, Header: "Authorization", HeaderPrefix: "Bearer ", AccountHeader: "Chatgpt-Account-Id"})
	}
	add("POST", "/backend-api/codex/responses", "")
	add("POST", "/backend-api/codex/responses/compact", "")
	add("GET", "/backend-api/codex/responses", "")
	add("POST", "/backend-api/codex/images/generations", "")
	add("POST", "/backend-api/codex/images/edits", "")
	add("GET", "/backend-api/codex/models", "client_version=0.180.0")
	add("GET", "/backend-api/wham/accounts/check", "")
	out[len(out)-1].AccountResponse = &NativeBrokerAccountResponse{
		Header: "Chatgpt-Account-Id", CollectionKey: "accounts", IDKey: "id",
		LegacyObjectKey: "account", LegacyIDKey: "account_id", OrderingKey: "account_ordering", DefaultIDKey: "default_account_id",
	}
	// The reset-credit list is read-only (backend-client list_rate_limit_reset_credits); spending one
	// is a POST and stays refused. 0.166.0's interactive screen reads its security reminder in the
	// background at start (tui/src/security_setup.rs); switching workspace mints a token and stays
	// refused.
	for _, path := range []string{"/backend-api/wham/usage", "/backend-api/wham/rate-limit-reset-credits", "/backend-api/wham/settings/user", "/backend-api/wham/security-setup", "/backend-api/ps/connectors/directory/list", "/backend-api/ps/connectors/directory/list_workspace"} {
		add("GET", path, "")
	}
	// No analytics route: the client's analytics upload is telemetry, switched off in the box
	// (mcp.CodexManagedDefaults), and a stray post is a recorded refusal, never sent with the
	// user's credential. A live filtered ChatGPT-login turn finished with it refused (2026-11-18).
	add("POST", "/backend-api/ps/apps/batch", "")
	for _, method := range []string{"GET", "POST", "DELETE"} {
		add(method, "/backend-api/ps/mcp", "")
	}
	// The plugin catalog and the installed list come 200 to a page, and the pinned client asks for
	// the next page with the opaque pageToken the last one named (codex-rs core-plugins remote.rs).
	// Refusing that page failed the whole catalog fetch.
	page := NativeBrokerQuery{Name: "pageToken", Optional: true, MaxBytes: 4096}
	limit := NativeBrokerQuery{Name: "limit", Values: []string{"200"}}
	paged := func(path string, queries ...NativeBrokerQuery) {
		add("GET", path, "")
		out[len(out)-1].Queries = append(queries, page)
	}
	// The installed list's download links point at the account's bundles on
	// sdmntpr*.oaiusercontent.com, ChatGPT's store for every user's uploads, which a filtered box
	// never reaches. There the broker drops includeDownloadUrls, so the list comes without links
	// and the client skips those downloads (remote_installed_plugin_sync.rs) instead of trying 8
	// blocked connections at every start; an open box still asks for them. The curated store is a
	// separate route and still syncs.
	downloads := NativeBrokerQuery{Name: "includeDownloadUrls", Values: []string{"true"}, Optional: true, Dropped: true}
	paged("/backend-api/ps/plugins/installed", limit, downloads)
	// One scope's installed list at a time (get_remote_plugin_installed_page,
	// RemoteInstalledPluginScope::Single), as `codex plugin list` and a workspace account read it:
	// 0.166.0 sends scope=…&limit=200; the list without a limit stays admitted.
	scopedLimit := limit
	scopedLimit.Optional = true
	paged("/backend-api/ps/plugins/installed", NativeBrokerQuery{Name: "scope", Values: []string{"GLOBAL", "WORKSPACE"}}, scopedLimit, downloads)
	paged("/backend-api/ps/plugins/list", NativeBrokerQuery{Name: "scope", Values: []string{"GLOBAL"}}, limit)
	add("GET", "/backend-api/ps/plugins/suggested/codex", "scope=GLOBAL")
	// Plugin discovery reads this line at startup (0.180.0, captured offline through a TLS proxy
	// with the public broker selector). Keep includeInstalled=false an exact query.
	add("GET", "/backend-api/ps/plugins/suggested/codex", "scope=GLOBAL&includeInstalled=false")
	return out, nil
}

func importCodexNative(data []byte) ([]byte, error) {
	var source codexSourceCredential
	if json.Unmarshal(data, &source) != nil {
		return nil, errors.New("invalid Codex credential")
	}
	return canonicalCodexCredential(source)
}

func canonicalCodexCredential(source codexSourceCredential) ([]byte, error) {
	if source.AuthMode == "" {
		if source.Tokens != nil {
			source.AuthMode = "chatgpt"
		} else if source.OpenAIAPIKey != "" {
			source.AuthMode = "apikey"
		}
	}
	if !CodexBackendKind(source.AuthMode) {
		source.Backend = nil
	}
	switch source.AuthMode {
	case "chatgpt":
		source.OpenAIAPIKey = ""
	case "apikey":
		source.Tokens, source.LastRefresh = nil, ""
	case CodexOpenRouter, CodexSelfHosted:
		source.OpenAIAPIKey, source.Tokens, source.LastRefresh = "", nil, ""
	default:
		return nil, errors.New("unsupported Codex credential family")
	}
	out, err := nativeJSON(source)
	if err != nil {
		return nil, err
	}
	_, err = inspectCodexNative(map[string][]byte{"auth.json": out}, time.Now())
	return out, err
}

func codexControllerImport(state NativeCredentialState, files map[string][]byte) error {
	if state.Backend != nil {
		return errors.New("an OpenRouter or self-hosted account runs only on this computer")
	}
	if !controllerToken(state.AccessToken) {
		return errors.New("the selected account does not meet Ryker’s token requirements")
	}
	if state.APIKey {
		return nil
	}
	var identity []string
	var doc codexSourceCredential
	if json.Unmarshal([]byte(state.Principal), &identity) != nil || len(identity) != 2 || len(identity[0])+1+len(identity[1]) > 512 || state.ExpiresAt.Year() > 9999 || !state.Refreshable || len(state.AccountID) > 512 || json.Unmarshal(files["auth.json"], &doc) != nil || doc.Tokens == nil || !controllerToken(doc.Tokens.IDToken) || !controllerToken(doc.Tokens.RefreshToken) {
		return errors.New("this Codex profile does not contain the renewable login required by Ryker")
	}
	return nil
}

func inspectCodexNative(files map[string][]byte, now time.Time) (NativeCredentialState, error) {
	var source codexSourceCredential
	if json.Unmarshal(files["auth.json"], &source) != nil {
		return NativeCredentialState{}, errors.New("invalid Codex authority")
	}
	if CodexBackendKind(source.AuthMode) {
		if source.OpenAIAPIKey != "" || source.Tokens != nil {
			return NativeCredentialState{}, errors.New("invalid Codex backend account")
		}
		return codexBackendState(source.AuthMode, source.Backend)
	}
	if source.Backend != nil {
		return NativeCredentialState{}, errors.New("invalid Codex authority")
	}
	if source.AuthMode == "apikey" && validNativeGrant(source.OpenAIAPIKey) && source.Tokens == nil {
		return NativeCredentialState{Selection: "apikey", Principal: "opaque-api-key", AccessToken: source.OpenAIAPIKey, Ready: true, APIKey: true}, nil
	}
	if source.AuthMode != "chatgpt" || source.Tokens == nil || source.OpenAIAPIKey != "" || source.LastRefresh == "" {
		return NativeCredentialState{}, errors.New("invalid Codex ChatGPT authority")
	}
	id, err := nativeJWT(source.Tokens.IDToken)
	if err != nil {
		return NativeCredentialState{}, err
	}
	account := source.Tokens.AccountID
	if account == "" {
		account = id.Auth.AccountID
	}
	user := id.Auth.UserID
	if user == "" {
		user = id.Subject
	}
	if !validNativeIdentity(account) || !validNativeIdentity(user) || id.Auth.AccountID != "" && id.Auth.AccountID != account {
		return NativeCredentialState{}, errors.New("native Codex principal/account mismatch")
	}
	access, err := nativeJWT(source.Tokens.AccessToken)
	if err != nil {
		return NativeCredentialState{}, err
	}
	if access.Expiry <= 0 {
		return NativeCredentialState{}, errors.New("native Codex access token has no expiry")
	}
	// Local claim consistency is not JWT signature verification. The selected
	// account never changes merely because a newly issued token names another.
	if access.Auth.AccountID != "" && access.Auth.AccountID != account || access.Auth.UserID != "" && access.Auth.UserID != user {
		return NativeCredentialState{}, errors.New("native Codex access principal/account mismatch")
	}
	refreshable, expiry := validNativeGrant(source.Tokens.RefreshToken), time.Unix(access.Expiry, 0)
	if source.Tokens.RefreshToken != "" && !refreshable {
		return NativeCredentialState{}, errors.New("invalid Codex refresh grant")
	}
	return NativeCredentialState{Selection: "chatgpt", Principal: nativeTuple(account, user), AccountID: account,
		AccessToken: source.Tokens.AccessToken, ExpiresAt: expiry, Refreshable: refreshable,
		Ready: refreshable || expiry.After(now)}, nil
}

func renewCodexNative(ctx context.Context, files map[string][]byte, deadline time.Time, retain func([]byte) error) (map[string][]byte, error) {
	before, err := inspectCodexNative(files, time.Now())
	if err != nil {
		return nil, err
	}
	if before.Selection != "chatgpt" || !before.Refreshable {
		return nil, errors.New("native Codex authority needs host sign-in")
	}
	var source codexSourceCredential
	_ = json.Unmarshal(files["auth.json"], &source)
	endpoint, clientID, err := codexRefreshEndpoint()
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(codexRefreshRequest{ClientID: clientID, GrantType: "refresh_token", RefreshToken: source.Tokens.RefreshToken})
	raw, err := requestNativeRefresh(ctx, endpoint, "application/json", body, retain)
	if err != nil {
		return nil, err
	}
	next, err := completeCodexNative(files, raw, time.Now())
	if next == nil || err != nil {
		return next, err
	}
	if after, err := inspectCodexNative(next, time.Now()); err != nil || !after.ExpiresAt.After(deadline) {
		return next, errors.New("native Codex renewed; access does not cover the requested deadline")
	}
	return next, nil
}

// completeCodexNative applies Codex's renewal answer, received at the given time, to the files.
func completeCodexNative(files map[string][]byte, raw []byte, at time.Time) (map[string][]byte, error) {
	before, err := inspectCodexNative(files, at)
	if err != nil {
		return nil, err
	}
	var source codexSourceCredential
	if json.Unmarshal(files["auth.json"], &source) != nil || before.Selection != "chatgpt" || source.Tokens == nil {
		return nil, errors.New("native Codex authority needs host sign-in")
	}
	var response codexRefreshResponse
	if json.Unmarshal(raw, &response) != nil || !validNativeGrant(response.AccessToken) || !validNativeIssuedStrings(raw, "refresh_token", "id_token") {
		return nil, errors.New("invalid Codex issued credential")
	}
	if response.IDToken != "" {
		source.Tokens.IDToken = response.IDToken
	}
	source.Tokens.AccessToken = response.AccessToken
	if response.RefreshToken != "" {
		if !validNativeGrant(response.RefreshToken) {
			return nil, errors.New("invalid Codex issued refresh token")
		}
		source.Tokens.RefreshToken = response.RefreshToken
	}
	source.LastRefresh = at.UTC().Format(time.RFC3339Nano)
	out, err := nativeJSON(source)
	if err != nil {
		return nil, err
	}
	next := cloneNativeFiles(files)
	next["auth.json"] = out
	after, err := inspectCodexNative(next, at)
	if err != nil || before.Principal != after.Principal || before.Selection != after.Selection {
		return nil, errors.New("native Codex issued authority changed identity; retained for recovery")
	}
	return next, nil
}

func (codexAgent) Usage() UsageSpec {
	return UsageSpec{Quota: codexUsageQuota, HistoryDirs: []string{"sessions", "archived_sessions"},
		Reports:        usageReportSpec{format: reportDailyUSD, label: "OpenAI API", endpoint: "https://api.openai.com/v1/organization/costs", scope: func(s UsageReportSource) string { return "API organization " + s.Organization }},
		HostHomes:      func() []string { return nativeUsageHomes(".codex", "CODEX_HOME", false) },
		HistoryCacheID: "codex", StreamHistory: true,
		HistoryFile: func(path string) bool {
			return strings.HasSuffix(path, ".jsonl") && strings.HasPrefix(filepath.Base(path), "rollout-")
		}, ParseHistory: codexUsageHistory, Price: codexUsagePrice}
}

// https://developers.openai.com/api/docs/pricing — standard rates verified 2026-10-14; GPT-6.2
// Astra and Sol and GPT-6.1 Terra 2026-11-21 (Codex lists them from client 0.166.0 and 0.153.0);
// GPT-6.3 Astra 2026-12-12 (from client 0.177.0, so a newer host Codex's history may name it).
var codexUsageRates = map[string]usageTariff{
	"gpt-6.3-astra": {Input: 8, Read: .4, Write: 10, Output: 40, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6.2-astra": {Input: 8, Read: .4, Write: 10, Output: 40, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6.2-sol":   {Input: 2, Read: .1, Write: 2.5, Output: 10, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6.1-terra": {Input: 1, Read: .05, Write: 1.25, Output: 5, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6-astra":   {Input: 10, Read: 1, Write: 12.5, Output: 50, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6.1-sol":   {Input: 2, Read: .1, Write: 2.5, Output: 10, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6-sol":     {Input: 2, Read: .2, Write: 2.5, Output: 10, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-6-luna":    {Input: .1, Read: .01, Write: .125, Output: .5, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-5.6-sol":   {Input: 4, Read: .4, Write: 5, Output: 20, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-5.6-terra": {Input: 2, Read: .2, Write: 2.5, Output: 12, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-5.6-luna":  {Input: .2, Read: .02, Write: .25, Output: 1.2, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
	"gpt-5.3-codex": {Input: 1.75, Read: .175, Write: 1.75, Output: 14},
	// The automatic approval reviewer on a ChatGPT sign-in. OpenAI lists no price for this name;
	// Codex runs gpt-5.6-luna for the same review on an API key (model-provider/src/provider.rs,
	// client 0.180.0), so that is what the review costs at API prices.
	"codex-auto-review": {Input: .2, Read: .02, Write: .25, Output: 1.2, LongAt: 272001, LongInput: 2, LongOutput: 1.5, RequireWrites: true},
}

func codexUsagePrice(event UsageEvent) (float64, bool) {
	rate, ok := codexUsageRates[event.Model]
	if !ok {
		return 0, false
	}
	return rate.value(event)
}

type codexUsageCounters struct {
	Input  *int64 `json:"input_tokens"`
	Read   *int64 `json:"cached_input_tokens"`
	Write  *int64 `json:"cache_write_input_tokens"`
	Output *int64 `json:"output_tokens"`
}

func (u codexUsageCounters) event(id, model, timestamp string) UsageEvent {
	return UsageEvent{ID: id, Model: model, Time: usageReset(timestamp),
		Input: usageTokens(u.Input) - usageTokens(u.Read) - usageTokens(u.Write), Read: usageTokens(u.Read), Write: usageTokens(u.Write), Output: usageTokens(u.Output),
		WriteKnown: u.Write != nil, Partial: u.Input == nil || u.Output == nil, Approximate: true, ContextKnown: true}
}

func (u codexUsageCounters) minus(other codexUsageCounters) codexUsageCounters {
	input, read, write, output := usageTokens(u.Input)-usageTokens(other.Input), usageTokens(u.Read)-usageTokens(other.Read), usageTokens(u.Write)-usageTokens(other.Write), usageTokens(u.Output)-usageTokens(other.Output)
	return codexUsageCounters{Input: &input, Read: &read, Write: &write, Output: &output}
}

func codexUsageHistory(reader io.Reader) (UsageHistory, error) {
	var out UsageHistory
	var prior *codexUsageCounters
	model, turn := "", ""
	modern := make(map[string]UsageEvent)
	modernTurns := make(map[string]bool)
	type legacyEvent struct {
		turn  string
		event UsageEvent
	}
	var legacy []legacyEvent
	out.Partial = readUsageLines(reader, func(line []byte) bool {
		var row struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type     string             `json:"type"`
				Turn     string             `json:"turn_id"`
				Model    string             `json:"model"`
				ToModel  string             `json:"to_model"`
				Response string             `json:"response_id"`
				Usage    codexUsageCounters `json:"usage"`
				Info     *struct {
					Total codexUsageCounters `json:"total_token_usage"`
					Last  codexUsageCounters `json:"last_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil {
			return false
		}
		p := row.Payload
		if row.Type == "turn_context" {
			model = p.Model
			if p.Turn != "" {
				turn = p.Turn
			}
			return true
		}
		if row.Type == "event_msg" && p.Type == "task_started" && p.Turn != "" {
			turn = p.Turn
		}
		if row.Type == "event_msg" && p.Type == "model_reroute" {
			model = p.ToModel
			return true
		}
		if row.Type == "token_usage_record" {
			if p.Response == "" {
				return false
			}
			event := p.Usage.event("response:"+p.Response, model, row.Timestamp)
			if !event.valid() {
				return false
			}
			modern[event.ID] = event
			modernTurns[p.Turn] = true
			return true
		}
		if row.Type != "event_msg" || p.Type != "token_count" || p.Info == nil {
			return true
		}
		usage := p.Info.Last
		contextKnown := true
		if prior != nil {
			delta := p.Info.Total.minus(*prior)
			if delta.event("check", model, row.Timestamp).valid() {
				usage = delta
				contextKnown = usageTokens(delta.Input) == usageTokens(p.Info.Last.Input)
			} else {
				out.Partial = true
			}
		}
		copy := p.Info.Total
		prior = &copy
		if usageTokens(usage.Input) == 0 && usageTokens(usage.Output) == 0 {
			return true
		}
		id := fmt.Sprintf("legacy:%s:%s:%d:%d:%d:%d", row.Timestamp, model, usageTokens(usage.Input), usageTokens(usage.Read), usageTokens(usage.Write), usageTokens(usage.Output))
		event := usage.event(id, model, row.Timestamp)
		event.ContextKnown = contextKnown
		event.WriteKnown = p.Info.Total.Write != nil && p.Info.Last.Write != nil
		if !event.valid() {
			return false
		}
		legacy = append(legacy, legacyEvent{turn: turn, event: event})
		return true
	}) || out.Partial
	for _, event := range modern {
		out.Events = append(out.Events, event)
	}
	for _, record := range legacy {
		if modernTurns[record.turn] {
			continue
		}
		if record.turn == "" && len(modern) != 0 {
			out.Partial = true
			continue
		}
		out.Events = append(out.Events, record.event)
	}
	return out, nil
}

func codexUsageQuota(ctx context.Context, input UsageQuotaInput) (UsageQuota, error) {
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
	// As Claude's: a refused grant is recorded with the account, not inferred from this error.
	state, _, err := input.Current(ctx, deadline)
	if err != nil {
		return UsageQuota{}, fmt.Errorf("credential refresh unavailable")
	}
	if state.APIKey {
		return UsageQuota{Auth: "API key"}, nil
	}
	if state.Backend != nil {
		// The account's key belongs to its own server and is never sent to the provider.
		if _, name, hosted := CodexHostedEndpoint(state.Backend.Kind); hosted {
			return UsageQuota{Auth: name}, nil
		}
		return UsageQuota{Auth: "Your server"}, nil
	}
	if state.AccessToken == "" || state.AccountID == "" {
		return UsageQuota{}, ErrUsageSignIn
	}
	var raw codexQuotaResponse
	headers := http.Header{
		"Authorization":      {"Bearer " + state.AccessToken},
		"Chatgpt-Account-Id": {state.AccountID}, "User-Agent": {"codex_cli_rs/0.180.0"},
	}
	err = readUsageQuota(ctx, http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", headers, nil, &raw)
	if err != nil {
		return UsageQuota{}, err
	}
	out := raw.quota()
	if out.Resets.Available != nil && *out.Resets.Available == 0 {
		return out, nil
	}
	// Match the pinned client's optional detail lookup: failure must not discard usable quota
	// or its reset count. This GET cannot redeem a credit and never opts into reserve capacity.
	detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var details codexResetCreditsResponse
	if readUsageQuota(detailCtx, http.MethodGet, "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits", headers, nil, &details) == nil && details.Available != nil && *details.Available >= 0 {
		out.Resets = details.usage()
	}
	return out, nil
}

type codexResetCreditsResponse struct {
	Available *int64 `json:"available_count"`
	Credits   []struct {
		Type    string `json:"reset_type"`
		Status  string `json:"status"`
		Expires string `json:"expires_at"`
	} `json:"credits"`
}

func (raw codexResetCreditsResponse) usage() *UsageResetCredits {
	out := &UsageResetCredits{Available: raw.Available}
	for _, credit := range raw.Credits {
		if credit.Type == "codex_rate_limits" && credit.Status == "available" {
			if expiry := usageReset(credit.Expires); !expiry.IsZero() {
				out.Expirations = append(out.Expirations, expiry)
			}
		}
	}
	return out
}

type codexQuotaWindow struct {
	Used    *float64 `json:"used_percent"`
	Seconds int64    `json:"limit_window_seconds"`
	Reset   int64    `json:"reset_at"`
}

type codexQuotaLimit struct {
	Allowed   *bool             `json:"allowed"`
	Primary   *codexQuotaWindow `json:"primary_window"`
	Secondary *codexQuotaWindow `json:"secondary_window"`
}

type codexQuotaResponse struct {
	Plan       string           `json:"plan_type"`
	Limit      *codexQuotaLimit `json:"rate_limit"`
	Additional []struct {
		Name    string           `json:"limit_name"`
		Feature string           `json:"metered_feature"`
		Limit   *codexQuotaLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
	Credits *struct {
		Has       *bool   `json:"has_credits"`
		Unlimited bool    `json:"unlimited"`
		Balance   *string `json:"balance"`
	} `json:"credits"`
	Resets *codexResetCreditsResponse `json:"rate_limit_reset_credits"`
}

func (raw codexQuotaResponse) quota() UsageQuota {
	out := UsageQuota{Plan: raw.Plan, Resets: &UsageResetCredits{}}
	if raw.Resets != nil && raw.Resets.Available != nil && *raw.Resets.Available >= 0 {
		out.Resets.Available = raw.Resets.Available
	}
	appendLimit := func(prefix string, limit *codexQuotaLimit) {
		if limit == nil {
			return
		}
		for _, entry := range []struct {
			fallback string
			window   *codexQuotaWindow
		}{{"Primary", limit.Primary}, {"Secondary", limit.Secondary}} {
			if entry.window == nil {
				continue
			}
			name := entry.fallback
			if entry.window.Seconds == 18000 {
				name = "5-hour"
			} else if entry.window.Seconds == 604800 {
				name = "Weekly"
			} else if entry.window.Seconds > 0 {
				name = (time.Duration(entry.window.Seconds) * time.Second).String()
			}
			if prefix != "" {
				name = prefix + " · " + name
			}
			bucket := UsageBucket{Name: name, Used: usagePercent(entry.window.Used), Available: limit.Allowed}
			if entry.window.Reset > 0 {
				bucket.Reset = time.Unix(entry.window.Reset, 0)
			}
			out.Buckets = append(out.Buckets, bucket)
		}
	}
	appendLimit("", raw.Limit)
	for _, entry := range raw.Additional {
		name := entry.Name
		if name == "" {
			name = entry.Feature
		}
		if name == "" {
			name = "Additional limit"
		}
		appendLimit(name, entry.Limit)
	}
	if raw.Credits != nil {
		bucket := UsageBucket{Name: "Credits", Available: raw.Credits.Has}
		if raw.Credits.Unlimited {
			bucket.Remaining = "unlimited"
		} else if raw.Credits.Balance != nil {
			bucket.Remaining = *raw.Credits.Balance
		}
		out.Buckets = append(out.Buckets, bucket)
	}
	return out
}

func (codexAgent) Scaffold() ScaffoldSpec {
	return ScaffoldSpec{Project: ScaffoldLayout{Dir: ".codex"}}
}

func init() { register(codexAgent{}) }

func (codexAgent) Name() string                { return "codex" }
func (codexAgent) PersonalInputDirs() []string { return []string{"rules"} }
func (codexAgent) SkillsCapable() bool         { return true }
func (codexAgent) BundledSkillsDir() string    { return ".system" }
func (codexAgent) DisplayName() string         { return "Codex" }
func (codexAgent) Vendor() string              { return "OpenAI" }

// LockedClients pins the exact CLI and ACP adapter builds the qualified client
// image installs. Both drive the same vendored native codex executable.
func (codexAgent) LockedClients(platform ClientPlatform) []LockedClient {
	if !platform.valid() {
		return nil
	}
	cpu, target := "arm64", "aarch64-unknown-linux-musl"
	if platform.Architecture == "amd64" {
		cpu, target = "x64", "x86_64-unknown-linux-musl"
	}
	native := lockedClientRoot + "/node_modules/@openai/codex-linux-" + cpu + "/vendor/" + target + "/bin/codex"
	return []LockedClient{
		{Client: egress.ClientCLI, Package: "@openai/codex", Version: "0.180.0", Binary: "codex", SetupFile: codexNativeCLISetup, Exec: []string{"/usr/local/bin/node", lockedClientRoot + "/node_modules/@openai/codex/bin/codex.js"}, RequiredExecutables: []LockedExecutable{{Path: native, Version: "0.180.0-linux-" + cpu}}},
		{Client: egress.ClientACP, Package: "@agentclientprotocol/codex-acp", Version: "2.18.0", Binary: "codex-acp", SetupFile: codexNativeACPSetup, Exec: []string{"/usr/local/bin/node", lockedClientRoot + "/node_modules/@agentclientprotocol/codex-acp/dist/index.js"}, UnsetEnv: []string{"CODEX_PATH", "DEFAULT_AUTH_REQUEST"}, RequiredExecutables: []LockedExecutable{{Path: native, Version: "0.180.0-linux-" + cpu}}},
	}
}

// NetworkBundle covers the ChatGPT backend plus its login/token host.
func (a codexAgent) NetworkBundle(input NetworkBundleInput) (egress.Bundle, error) {
	return directNetworkBundle(a.Name(), "chatgpt-file", input,
		[]string{"chatgpt.com", "auth.openai.com"},
		[]string{"https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/model-provider-info/src/lib.rs", "https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/login/src/auth/manager.rs"})
}

// Stream: codex keys every item lifecycle event on the item id, so command_execution, MCP, and
// collab calls report their own start and completion — a tool lifecycle the watchdog can pair.
func (codexAgent) Stream() StreamSpec {
	return StreamSpec{
		Format: StreamCodexJSON, Flags: []string{"--json"}, TrailingArgs: 2, ReviewStdoutOnly: true,
	}
}

// base guards against an empty COOP_CODEX_CMD override, since the exec/resume forms
// index base[0]. The resolved model rides in base as a trailing --model, which codex
// accepts on its main command and under exec/resume alike.
func (codexAgent) base(cfg *config.Config) []string {
	b := cfg.Cmd("COOP_CODEX_CMD", "codex --dangerously-bypass-approvals-and-sandbox")
	if len(b) == 0 {
		b = []string{"codex"}
	}
	if cfg.EvalDisableWebTools {
		b = append(b, "-c", "web_search=disabled")
	}
	return withEffort(withModel(b, cfg.ModelFor("codex")), codexAgent{}, cfg.EffortFor("codex"))
}

func (a codexAgent) Interactive(cfg *config.Config) []string { return a.base(cfg) }

// codexValueFlags are the flags of Codex's main command and of `exec` that take a value, so a value
// is never mistaken for a subcommand or a prompt.
var codexValueFlags = []string{"--add-dir", "--ask-for-approval", "-a", "--cd", "-C", "--color", "--config", "-c", "--disable", "--enable", "--image", "-i", "--local-provider", "--model", "-m", "--output-last-message", "-o", "--output-schema", "--profile", "-p", "--remote", "--remote-auth-token-env", "--sandbox", "-s", "--thread-source"}

// codexFirstWord finds Codex's subcommand or positional prompt: the first argument that is neither a
// flag nor a flag's value, stopping at a `--`. As in Codex, -i takes every word up to the next flag. A
// flag missing from codexValueFlags makes its value look like that word, which only leaves what follows
// in Codex's own grammar.
func codexFirstWord(args []string) int {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--" || codexWord(args[i]):
			return i
		case args[i] == "-i" || args[i] == "--image":
			for i+1 < len(args) && codexWord(args[i+1]) {
				i++
			}
		case slices.Contains(codexValueFlags, args[i]):
			i++
		}
	}
	return len(args)
}

// codexWord reports whether arg is a word rather than an option. A dash followed by a space starts a
// prompt such as a markdown bullet ("- fix this bug"), never an option; a lone "-" stays as it is.
func codexWord(arg string) bool {
	return !strings.HasPrefix(arg, "-") || len(arg) > 1 && unicode.IsSpace(rune(arg[1]))
}

// LaunchArgs gives `coop codex -p "…"` the meaning -p has on every other agent. Codex runs one prompt
// with `exec`, and its own -p picks a config profile. That stays reachable as --profile, past Coop's
// `--`, and after a subcommand, so `resume --last -p work` still picks a profile. `exec` goes first so
// its parser reads the typed flags; Codex passes Coop's own flags on from the main command
// (inherit_exec_root_options). The prompt goes last behind `--`, so `help` stays a prompt and a
// repeatable -i cannot take it.
func (codexAgent) LaunchArgs(typed, native []string) []string {
	for i, arg := range typed[:codexFirstWord(typed)] {
		prompt, isFlag := strings.CutPrefix(arg, "-p")
		if !isFlag {
			continue
		}
		rest := typed[i+1:]
		prompt = strings.TrimPrefix(prompt, "=")
		if word := codexFirstWord(rest); prompt == "" && word < len(rest) {
			prompt, rest = rest[word], slices.Concat(rest[:word], rest[word+1:])
		}
		args := slices.Concat([]string{"exec"}, typed[:i], rest, native)
		if prompt == "" {
			return args // no prompt typed: Codex's own error
		}
		return append(args, "--", prompt)
	}
	return slices.Concat(typed, native)
}

func (a codexAgent) Headless(cfg *config.Config, prompt string) []string {
	// codex runs headless via an `exec` subcommand; the prompt is positional, behind `--` so a
	// markdown bullet is not read as an option or `help` as a subcommand.
	b := a.base(cfg)
	return append(append([]string{b[0], "exec"}, b[1:]...), "--", prompt)
}

func (a codexAgent) headlessOutsideRepo(cfg *config.Config, prompt string) []string {
	cmd := a.Headless(cfg, prompt)
	return slices.Insert(cmd, 2, "--skip-git-repo-check")
}

func (a codexAgent) HeadlessSession(cfg *config.Config, prompt, id string, resume bool) ([]string, bool) {
	if !resume {
		return a.Headless(cfg, prompt), true
	}
	if !ValidSessionID(id) {
		return nil, false
	}
	b := a.base(cfg)
	cmd := append([]string{b[0], "exec", "resume", id}, b[1:]...)
	return append(cmd, "--", prompt), true
}

// ACP is a separate adapter binary whose default "agent" mode enables Codex's inner
// bubblewrap sandbox. Coop's box is already the security boundary and cannot nest that
// namespace, so pin the adapter's supported full-access mode to this process only.
func (codexAgent) ACP(*config.Config) []string {
	return []string{"env", "INITIAL_AGENT_MODE=agent-full-access", "codex-acp"}
}

func codexACPPhase(meta json.RawMessage) string {
	var m struct {
		JetBrains struct {
			Air struct {
				Version int    `json:"version"`
				Phase   string `json:"phase"`
			} `json:"air"`
		} `json:"jetbrains"`
	}
	if json.Unmarshal(meta, &m) != nil || m.JetBrains.Air.Version != 1 {
		return ""
	}
	return m.JetBrains.Air.Phase
}

// ACPFinalChunk: codex-acp streams progress commentary and the final answer through the same
// agent_message_chunk event and marks the host-owned phase in `_meta.jetbrains.air.phase`; only the final
// phase is the answer. A chunk without a phase is treated as answer text, as any other adapter's.
func (codexAgent) ACPFinalChunk(meta json.RawMessage) bool {
	phase := codexACPPhase(meta)
	return phase == "" || phase == "final_answer"
}

func (codexAgent) ACPProgressChunk(meta json.RawMessage) bool {
	return codexACPPhase(meta) == "commentary"
}

func (codexAgent) ACPMissingTranscript(nativeID, detail string) bool {
	return detail == "no rollout found for thread id "+nativeID
}

// PresetSessionID is false: codex has no flag to start a session under a caller-chosen id (it mints
// its own UUIDv7), so coop records the uniquely new native ID after the run and validates it on resume.
func (codexAgent) PresetSessionID() bool { return false }

// StartSession ignores id (codex can't preset one) and just starts interactively.
func (a codexAgent) StartSession(cfg *config.Config, _ string) []string {
	return a.Interactive(cfg)
}

func (a codexAgent) Resume(cfg *config.Config, home, ws, id string) ([]string, bool) {
	// `codex resume --last` is global, so accept only a persisted exact native ID.
	if id = findCodexSession(home, ws, id); id != "" {
		b := a.base(cfg)
		return append(append([]string{b[0]}, a.ResumeArgs(id)...), b[1:]...), true
	}
	return a.Interactive(cfg), false
}

// ProducesSession is false for `codex exec …` — headless rollouts (source:"exec") that
// discovery excludes, so they stay concurrent with interactive Codex sessions and need no lock.
func (codexAgent) ProducesSession(args []string) bool {
	first := codexFirstWord(args)
	return first == len(args) || (args[first] != "exec" && args[first] != "e")
}

func (codexAgent) InteractiveInvocation(cmd []string) bool {
	return nativeInteractiveCommand(cmd, []string{"--help", "-h", "--version", "-V", "exec", "e", "review", "app-server", "mcp-server", "login", "logout", "mcp", "completion", "debug", "cloud", "apply", "features"}, codexValueFlags)
}

func (codexAgent) SessionIDs(home, cwd string) []string {
	return codexSessionIDs(home, cwd)
}

func (codexAgent) ResumeArgs(id string) []string { return []string{"resume", id} }

func (codexAgent) WatchSessions(home, cwd string) func() []string {
	return watchSessionFiles(func(visit sessionFileVisitor) bool {
		return visitCodexSessionFiles(home, []string{"sessions"}, visit)
	}, func(root *os.Root, path string) string {
		return codexSessionID(root, path, cwd, "cli")
	})
}

func (codexAgent) LoginConfig(cfg *config.Config) (MCPConfig, error) {
	return MCPConfig{Mounts: []MCPMount{{Content: mcp.CodexManagedDefaults, BoxPath: cfg.HomeInBox + "/.codex/config.toml"}}}, nil
}

func (codexAgent) Login(*config.Config) []string {
	// Device-code flow: the box has no browser and codex's localhost OAuth redirect
	// can't reach the host, so browser login hangs. --device-auth prints a URL + code.
	return []string{"codex", "login", "--device-auth"}
}

// codexManagedConfig is the pinned codex's managed layer, which it loads after -c, the project
// and the user's own config (verified on 0.166.0, 0.171.0, 0.176.1, 0.177.3 and 0.180.0: its model beats
// both -c and the user's; /etc/codex/config.toml is only a default the user's overrides) — so what
// it sets holds whatever a home or project sets.
//
// codexManagedFeatures opens the layer's one [features] table (0.180.0 still has daemon_auto_start).
// Statsig refreshes remote flags with a signed-in POST even when analytics is off.
// Without the daemon setting, 0.166.0's interactive screen,
// launched without -c or --profile, starts a shared background server: the first time in a home it
// copies the whole client package (382 MB) into $CODEX_HOME/packages, a home Coop keeps per
// project, and its updater, five minutes in, downloads and runs Codex's installer and restarts the
// server on the newest release. A box ends with its session, so the server shares nothing; off,
// the screen serves itself in process from the image's client, as `codex exec` does.
const (
	codexManagedConfig   = "/etc/codex/managed_config.toml"
	codexNoUpdateChecks  = "check_for_update_on_startup = false\n"
	codexManagedFeatures = "[features]\ndaemon_auto_start = false\nstatsig_gates = false\n"
	codexNativeCLISetup  = "/etc/codex/native-cli.sh"
	codexNativeACPSetup  = "/etc/codex/native-acp.sh"
)

// UpdateControls: the managed layer keeps the update check and the self-updating server off.
func (codexAgent) UpdateControls() UpdateControls {
	return UpdateControls{Files: []SystemFile{
		{Path: codexManagedConfig, Content: codexNoUpdateChecks + "\n" + codexManagedFeatures},
		{Path: codexNativeCLISetup, Content: `slot=${COOP_CODEX_SLOT:-}
if [ -n "$slot" ] && [ "$slot" != "${COOP_CODEX_PRIMARY:-}" ]; then
  case "$slot" in *[!a-f0-9]*) exit 1 ;; esac
  family=$(printenv "COOP_CODEX_$slot") || exit 1
  unset CODEX_API_KEY OPENAI_API_KEY CODEX_ACCESS_TOKEN
  case "$family" in
    apikey) export CODEX_API_KEY="coop-native-codex-v1-$slot" ;;
    chatgpt) ;;
    *) exit 1 ;;
  esac
  export COOP_NATIVE_CODEX_FAMILY="$family"
  export CODEX_HOME="/tmp/coop-codex-$slot"
  export CODEX_SQLITE_HOME="$CODEX_HOME"
  mkdir -p -m 700 "$CODEX_HOME" || exit 1
  for file in config.toml auth.json; do
    seed="/etc/codex/slots/$slot/$file"
    [ -r "$seed" ] || exit 1
    ln -s "$seed" "$CODEX_HOME/$file" 2>/dev/null ||
      [ "$(readlink "$CODEX_HOME/$file")" = "$seed" ] || exit 1
  done
fi
if [ "${COOP_NATIVE_CODEX_FAMILY:-}" = apikey ]; then
  set -- -c 'cli_auth_credentials_store="ephemeral"' "$@"
fi
`},
		{Path: codexNativeACPSetup, Content: `if [ "${COOP_NATIVE_CODEX_FAMILY:-}" = apikey ]; then
  export CODEX_PATH=/opt/coop/bin/codex
  export DEFAULT_AUTH_REQUEST='{"methodId":"api-key"}'
fi
`},
	}}
}

// fastMode uses the box's generated config.toml to select the priority service tier
// (codexServiceTier) for both the Codex CLI and its editor adapter.
func (codexAgent) fastMode() {}

// codexFastTier is the config.toml line that asks Codex 0.171.0 for its Fast tier.
const codexFastTier = "service_tier = \"priority\"\n"

// codexServiceTier puts the Fast tier at the top of a generated config.toml, where a top-level key
// must sit before any table, in place of a tier the profile's own config already set.
func codexServiceTier(configTOML string, fast bool) string {
	if !fast {
		return configTOML
	}
	var kept []string
	inTable := false
	for _, line := range strings.SplitAfter(configTOML, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inTable = true
		}
		if !inTable && strings.HasPrefix(trimmed, "service_tier") &&
			strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(trimmed, "service_tier")), "=") {
			continue
		}
		kept = append(kept, line)
	}
	return codexFastTier + strings.Join(kept, "")
}

// Models are common codex model ids. Illustrative — any id the CLI accepts works.
func (codexAgent) Models() []string {
	return []string{
		"gpt-6.3-astra",
		"gpt-6.2-sol",
		"gpt-6.2-astra",
		"gpt-6.1-terra",
		"gpt-6.1-sol",
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.5",
	}
}

// ExampleModel: the frontier id, and the one this repo's own preset leads with.
func (codexAgent) ExampleModel() string { return "gpt-6-astra" }

// ModelEnv: codex reads no model env var (its default lives in config.toml), so the
// flag in base() is the only coop-driven path.
func (codexAgent) ModelEnv() string { return "" }

// Effort: codex takes reasoning effort as a config override, -c model_reasoning_effort=<level>
// (minimal/low/medium/high/xhigh), on its main command and exec/resume alike.
func (codexAgent) Effort() EffortSpec {
	return EffortSpec{
		Style: EffortFlagAssignment, Flag: "-c", Aliases: []string{"--config"},
		Assignment: "model_reasoning_effort",
	}
}

// EffortEnv: codex reads no effort env var (its default lives in config.toml), so the flag in
// base() is the only coop-driven path — like its model.
func (codexAgent) EffortEnv() string { return "" }

func (codexAgent) InstructionFile() string { return "AGENTS.md" }

// NativeSubagents: Codex 0.153 loads agent roles from $CODEX_HOME/agents/*.toml, and its lead spawns
// one by name (spawn_agent's agent_type).
func (codexAgent) NativeSubagents() NativeSubagentSupport {
	return NativeSubagentSupport{HomeDir: ".codex/agents", Render: renderCodexSubagent, Effort: anyNativeEffort}
}

// codexAgentRole is one Codex agent role file. Codex requires name and developer_instructions and
// ignores the whole file over a field it does not know.
type codexAgentRole struct {
	Name                  string `toml:"name"`
	Description           string `toml:"description"`
	DeveloperInstructions string `toml:"developer_instructions"`
	Model                 string `toml:"model,omitempty"`
	ModelReasoningEffort  string `toml:"model_reasoning_effort,omitempty"`
}

func renderCodexSubagent(role NativeSubagent) (filename, content string) {
	data, err := toml.Marshal(codexAgentRole{Name: role.Name, Description: role.Description,
		DeveloperInstructions: role.Prompt, Model: role.Model, ModelReasoningEffort: role.Effort})
	if err != nil {
		panic(err) // a struct of plain strings always encodes
	}
	return role.Name + ".toml", string(data)
}

func (codexAgent) AuthMarker() (file, envKey string) { return "auth.json", "OPENAI_API_KEY" }

// CredentialEnvKeys lists every env var Codex reads a token from: OPENAI_API_KEY plus the two
// alternates native `codex exec` and the ACP adapter accept. Each is credential authority even
// when a particular client ignores one — a name left off this list is never stripped, so the
// token would ride into a box scoped to another provider.
func (codexAgent) CredentialEnvKeys() []string {
	return []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"}
}

// The curated plugin store's two routes, and the one repository the second serves. A push
// (git-receive-pack) is never among the request lines above, so no route can carry one.
const (
	codexPluginStoreRoute = "codex-plugin-store"
	codexPluginGitRoute   = "codex-plugin-git"
	codexPluginRepository = "https://github.com/openai/plugins.git"
)

func (codexAgent) CredentialBroker() CredentialBrokerSpec {
	return CredentialBrokerSpec{
		CredentialEnv:  "OPENAI_API_KEY",
		BaseURLEnv:     "OPENAI_BASE_URL",
		Upstream:       "api.openai.com",
		Header:         "authorization",
		HeaderPrefix:   "Bearer ",
		Method:         "POST",
		Path:           "/v1/responses",
		PathPrefix:     true,
		ClientBasePath: "/v1",
		// A provider of its own, not OPENAI_BASE_URL: a stored ChatGPT login would otherwise win
		// over the key, and the broker serves plain POSTs, not the responses websocket. The managed
		// layer carries it so the lead, every consult or delegate arm, and codex-acp all use it.
		Config: func(bases BrokerBases) SystemFile {
			store := bases.Download[codexPluginStoreRoute]
			if store == "" {
				// No listener, no rewrite: pointing the client at a base URL that is not there
				// would break the store instead of brokering it.
				store = "https://chatgpt.com"
			}
			return SystemFile{Path: codexManagedConfig, Content: codexNoUpdateChecks +
				"model_provider = \"coop-broker\"\n" +
				// The curated plugin store, through Coop: with an API key this client looks up
				// chatgpt.com and github.com on every start (captured: 16 lookups), which no
				// API-key policy grants, so every start ended in refusals nobody could act on.
				"chatgpt_base_url = \"" + store + "/backend-api\"\n\n" +
				"[model_providers.coop-broker]\n" +
				"name = \"co:op credential broker\"\n" +
				"base_url = \"" + bases.Model + "\"\n" +
				"env_key = \"OPENAI_API_KEY\"\n" +
				"wire_api = \"responses\"\n\n" +
				codexManagedFeatures +
				"responses_websockets = false\n"}
		},
		// What that store actually fetches, captured from the pinned client offline: the featured
		// list, and a git fetch of ONE public repository. Nothing else, and no credential — the
		// client sends none, and Coop adds none.
		Downloads: []BrokerDownload{
			{Name: codexPluginStoreRoute, Upstream: "chatgpt.com",
				Allow: []BrokerRequestLine{{Method: "GET", Path: "/backend-api/plugins/featured", Query: "platform=codex"}}},
			{Name: codexPluginGitRoute, Upstream: "github.com", GitRepository: codexPluginRepository,
				Allow: []BrokerRequestLine{
					// Fetch only: the same path with `service=git-receive-pack` is a push's first
					// half, and it is not in this set.
					{Method: "GET", Path: "/openai/plugins.git/info/refs", Query: "service=git-upload-pack"},
					{Method: "POST", Path: "/openai/plugins.git/git-upload-pack"},
				}},
		},
		Port: 443,
	}
}

func (codexAgent) LiveCredentials() LiveCredentialSpec {
	return LiveCredentialSpec{
		Artifacts: []CredentialArtifact{{
			Name: "auth.json", Primary: true, Project: projectCodexCredential,
		}},
		// Native workspace discovery and API-key inference use different 401 refusals.
		AuthSignals: []string{"not logged in", "authentication required", "401 unauthorized", "invalid api key",
			"unexpected status 401 unauthorized", "workspace routing discovery unauthorized (401)"},
	}
}

const (
	codexRefreshTokenURL = "https://auth.openai.com/oauth/token"
	codexOAuthClientID   = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexCredentialLimit = 1 << 20
)

type codexSourceCredential struct {
	AuthMode     string             `json:"auth_mode"`
	OpenAIAPIKey string             `json:"OPENAI_API_KEY"`
	Tokens       *codexSourceTokens `json:"tokens"`
	LastRefresh  string             `json:"last_refresh"`
	// Backend binds the account to another inference server (auth_mode openrouter or selfhosted).
	Backend *codexBackend `json:"coop_backend,omitempty"`
}

type codexSourceTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

type codexAccessTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id,omitempty"`
}

type codexAccessCredential struct {
	AuthMode     string             `json:"auth_mode"`
	OpenAIAPIKey string             `json:"OPENAI_API_KEY,omitempty"`
	Tokens       *codexAccessTokens `json:"tokens,omitempty"`
	LastRefresh  string             `json:"last_refresh,omitempty"`
}

func decodeCodexAccessCredential(data []byte) (codexAccessCredential, error) {
	var source codexSourceCredential
	if err := json.Unmarshal(data, &source); err != nil {
		return codexAccessCredential{}, fmt.Errorf("decode Codex credential: %w", err)
	}
	mode := source.AuthMode
	if mode == "" {
		switch {
		case source.Tokens != nil:
			mode = "chatgpt"
		case source.OpenAIAPIKey != "":
			mode = "apikey"
		}
	}
	switch mode {
	case "apikey":
		if source.OpenAIAPIKey == "" {
			return codexAccessCredential{}, fmt.Errorf("codex credential has no API-key auth shape")
		}
		return codexAccessCredential{AuthMode: mode, OpenAIAPIKey: source.OpenAIAPIKey}, nil
	case "chatgpt":
		if source.Tokens == nil || source.Tokens.IDToken == "" || source.Tokens.AccessToken == "" || source.LastRefresh == "" {
			return codexAccessCredential{}, fmt.Errorf("codex credential has no access-only ChatGPT shape")
		}
		return codexAccessCredential{
			AuthMode: mode,
			Tokens: &codexAccessTokens{
				IDToken: source.Tokens.IDToken, AccessToken: source.Tokens.AccessToken,
				RefreshToken: "", AccountID: source.Tokens.AccountID,
			},
			LastRefresh: source.LastRefresh,
		}, nil
	default:
		return codexAccessCredential{}, fmt.Errorf("codex credential has unsupported auth mode")
	}
}

type codexRefreshRequest struct {
	ClientID     string `json:"client_id"`
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
}

type codexRefreshResponse struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func codexRefreshEndpoint() (string, string, error) {
	endpoint := strings.TrimSpace(os.Getenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE"))
	if endpoint == "" {
		endpoint = codexRefreshTokenURL
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" ||
		(parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname()))) {
		return "", "", fmt.Errorf("codex credential refresh endpoint is unsafe")
	}
	clientID := strings.TrimSpace(os.Getenv("CODEX_APP_SERVER_LOGIN_CLIENT_ID"))
	if clientID == "" {
		clientID = codexOAuthClientID
	}
	return endpoint, clientID, nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func projectCodexCredential(data []byte) ([]byte, error) {
	projected, err := decodeCodexAccessCredential(data)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		return nil, fmt.Errorf("encode Codex credential: %w", err)
	}
	return append(encoded, '\n'), nil
}

func (a codexAgent) ActiveCredentialEnvKeys(_ string, markerPresent bool) []string {
	if markerPresent {
		return nil
	}
	return a.CredentialEnvKeys()
}

// NativeMCPFile is the file in the settings dir that holds the person's own MCP servers.
func (codexAgent) NativeMCPFile() string { return "config.toml" }

func (a codexAgent) SettingsFile() string { return a.NativeMCPFile() }
func (codexAgent) DefaultSettings(workdir string) string {
	defaults, _ := ensureCodexTrust("", workdir)
	return defaults
}

func (codexAgent) ValidateSettings(path string, shared bool) error {
	return mcp.ValidateCodexSettings(path, shared)
}

// SettingsChanges describes changes without echoing private values, arbitrary
// key names, comments or command lines into an approval document.
func (codexAgent) SettingsChanges(before, after []byte) ([]string, error) {
	return tomlSettingsChanges(before, after)
}

func tomlSettingsChanges(before, after []byte) ([]string, error) {
	var old, next map[string]any
	if err := toml.Unmarshal(before, &old); err != nil {
		return nil, err
	}
	if err := toml.Unmarshal(after, &next); err != nil {
		return nil, err
	}
	var notes []string
	for _, field := range []struct{ key, label string }{
		{"mcp_servers", "MCP servers"}, {"notify", "Notification command"}, {"hooks", "Hooks"},
		{"projects", "Project trust"}, {"approval_policy", "Approval policy"}, {"sandbox_mode", "Sandbox mode"},
		{"model", "Model"}, {"model_providers", "Model providers"}, {"profiles", "Profiles"},
		{"features", "Features"}, {"plugins", "Plugins"}, {"agents", "Agent roles"},
	} {
		a, had := old[field.key]
		b, has := next[field.key]
		switch {
		case had && !has:
			notes = append(notes, field.label+" removed")
		case !had && has:
			notes = append(notes, field.label+" added")
		case !reflect.DeepEqual(a, b):
			notes = append(notes, field.label+" changed")
		}
		delete(old, field.key)
		delete(next, field.key)
	}
	if (len(old) != 0 || len(next) != 0) && !reflect.DeepEqual(old, next) {
		notes = append(notes, "Other settings changed")
	}
	if len(notes) == 0 {
		notes = append(notes, "File contents or permissions changed")
	}
	return notes, nil
}

// MCP builds the config.toml mounted over the profile's own in every codex box — the direct CLI
// and codex-acp read the same CODEX_HOME — so the managed-client defaults (no update check, no
// analytics or OTEL export; see mcp.CodexManagedDefaults) apply without a host write, and the
// shared servers land as [mcp_servers.*] when MCP is active. Auth, sessions and the user's other
// settings are the host profile's, kept verbatim. A remote server's authentication comes back with
// the environment names the box must carry: the pinned client resolves env_http_headers and
// bearer_token_env_var itself, so no header value is written into the generated file.
func (codexAgent) MCP(cfg *config.Config, workdir string) (MCPConfig, error) {
	return codexMCP(cfg, workdir, false)
}

// ControllerJobMCP is MCP for a controller job's box: the same config with Codex's plugin
// features off (mcp.GenerateCodexControllerJob), so each of the job's sessions starts from the
// same prompt instead of one listing whichever curated plugins had synced by then.
func (codexAgent) ControllerJobMCP(cfg *config.Config, workdir string) (MCPConfig, error) {
	return codexMCP(cfg, workdir, true)
}

func codexMCP(cfg *config.Config, workdir string, controller bool) (MCPConfig, error) {
	dir, err := cfg.AgentSettingsDir("codex")
	if err != nil {
		return MCPConfig{}, err
	}
	path := filepath.Join(dir, "config.toml")
	var cx string
	var requiredEnv []string
	if body, selected := cfg.NativeSettings("codex"); selected {
		cx, requiredEnv, err = mcp.GenerateCodexSnapshot(cfg.MCPFile, path, body, controller)
	} else if controller {
		cx, requiredEnv, err = mcp.GenerateCodexControllerJob(cfg.MCPFile, path)
	} else {
		cx, requiredEnv, err = mcp.GenerateCodex(cfg.MCPFile, path)
	}
	if err != nil {
		return MCPConfig{}, err
	}
	cx, _ = ensureCodexTrust(cx, workdir)
	cx = codexServiceTier(cx, cfg.FastFor("codex"))
	return MCPConfig{
		Mounts:      []MCPMount{{Content: cx, BoxPath: cfg.HomeInBox + "/.codex/config.toml"}},
		RequiredEnv: requiredEnv,
	}, nil
}

// Codex ACP reads its native config, including disabled servers. Forward only
// editor tools with distinct names. With no native mount, ACP owns the shared list.
func (codexAgent) ACPMCPServers(wiring MCPConfig, path string, lookupEnv func(string) (string, bool)) (mcp.SessionServers, error) {
	// codex-acp normalizes ACP names before comparing them with literal TOML keys.
	projection := mcp.SessionServers{UnderscoreWhitespace: true}
	var native map[string]any
	if len(wiring.Mounts) != 0 {
		var config struct {
			Servers map[string]any `toml:"mcp_servers"`
		}
		if err := toml.Unmarshal([]byte(wiring.Mounts[0].Content), &config); err != nil {
			return projection, fmt.Errorf("read MCP server names from the generated Codex config: %w", err)
		}
		native = config.Servers
		for name := range native {
			if projection.WireName(name) == name {
				projection.NativeNames = append(projection.NativeNames, name)
			}
		}
		slices.Sort(projection.NativeNames)
		// Native Codex cannot start a server with spaces in its name. Only
		// codex-acp translates that name before giving it to the client.
		if len(projection.NativeNames) == len(native) || path == "" {
			return projection, nil
		}
	}
	servers, _, err := mcp.ACPServers(path, lookupEnv) // a launch refuses a Codex server with an unset variable
	if err != nil {
		return mcp.SessionServers{}, err
	}
	for _, server := range servers {
		name := server["name"].(string)
		if _, mounted := native[name]; mounted {
			key := projection.WireName(name)
			if name == key {
				continue
			}
			if _, conflict := native[key]; conflict {
				return mcp.SessionServers{}, fmt.Errorf("MCP server %q conflicts with %q in Codex ACP; use unique names", name, key)
			}
		}
		if server["type"] == "sse" {
			return mcp.SessionServers{}, fmt.Errorf("MCP server %q is declared SSE, which codex-acp refuses — give it a streamable HTTP url, or remove it from the shared configuration when only Codex (as lead or peer) is affected", server["name"])
		}
		projection.Forwarded = append(projection.Forwarded, server)
	}
	return projection, nil
}

func (codexAgent) DefaultsPublication(*config.Config) ([]ConfigPublication, error) { return nil, nil }

// EnsureDefaults pre-trusts the workdir in codex's config.toml so a fresh box doesn't
// stop at "Do you trust this directory?". Codex records trust as
// [projects."<dir>"] trust_level = "trusted"; we append it idempotently. The box is the
// sandbox, so trusting the one mounted repo is the intended posture.
func (a codexAgent) EnsureDefaults(cfg *config.Config, workdir string) error {
	if workdir == "" {
		return nil
	}
	dir, err := cfg.AgentSettingsDir(a.Name())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create Codex defaults directory %s: %w", dir, err)
	}
	path := filepath.Join(dir, "config.toml")
	data, _, err := readDefaultsFile(path)
	if err != nil {
		return err
	}
	if err := validateCodexDefaults(data); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	out, changed := ensureCodexTrust(string(data), workdir)
	if !changed {
		return nil
	}
	if err := config.WriteFileAtomicMode(path, []byte(out), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// validateCodexDefaults refuses a config.toml coop cannot parse, so EnsureDefaults never appends a
// trust stanza to a file it does not understand. A blank file is valid: it becomes the stanza.
func validateCodexDefaults(data []byte) error {
	if strings.TrimSpace(string(data)) == "" {
		return nil
	}
	var values map[string]any
	return toml.Unmarshal(data, &values)
}

func ensureCodexTrust(configTOML, workdir string) (string, bool) {
	if workdir == "" || strings.Contains(configTOML, fmt.Sprintf("projects.%q", workdir)) {
		return configTOML, false
	}
	out := configTOML
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	if out != "" {
		out += "\n"
	}
	out += fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", workdir)
	return out, true
}

// findCodexSession returns the exact requested native session for cwd. Codex stores JSONL by date
// with first-line {type,payload:{id,cwd,source}} metadata.
func findCodexSession(codexDir, cwd, id string) string {
	if ValidSessionID(id) && visitCodexSessionFiles(codexDir, []string{"sessions", "archived_sessions"},
		func(root *os.Root, path string, _ os.FileInfo) bool { return codexSessionID(root, path, cwd, "") == id }) {
		return id
	}
	return ""
}

const codexSessionMetadataLimit = 64 << 10

// codexSessionIDs returns the complete unique CLI-session ID set for cwd. Rollout metadata is
// provider-writable, so only bounded regular JSONL files are inspected.
func codexSessionIDs(codexDir, cwd string) []string {
	ids := map[string]bool{}
	visitCodexSessionFiles(codexDir, []string{"sessions"}, func(root *os.Root, path string, _ os.FileInfo) bool {
		if id := codexSessionID(root, path, cwd, "cli"); id != "" {
			ids[id] = true
		}
		return false
	})
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func visitCodexSessionFiles(home string, directories []string, visit sessionFileVisitor) bool {
	for _, directory := range directories {
		root, err := openSessionRoot(filepath.Join(home, directory))
		if err != nil {
			continue
		}
		found := false
		_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, ".jsonl") {
				return nil
			}
			if info, err := d.Info(); err == nil && info.Mode().IsRegular() && visit(root, path, info) {
				found = true
				return fs.SkipAll
			}
			return nil
		})
		_ = root.Close()
		if found {
			return true
		}
	}
	return false
}

func codexSessionID(root *os.Root, path, cwd, source string) string {
	f, err := openSessionMetadata(root, path)
	if err != nil {
		return ""
	}
	defer f.Close()
	return codexMetadataID(f, []string{cwd}, source)
}

func (codexAgent) importForkHistory(m *forkHistory) error {
	for _, dir := range []string{"sessions", "archived_sessions"} {
		if err := m.walk(dir, 0, func(path string) error {
			if !strings.HasSuffix(path, ".jsonl") {
				return nil
			}
			return m.file(path, func(f *os.File) string { return codexMetadataID(f, m.workspaces, "") })
		}); err != nil {
			return err
		}
	}
	return nil
}

func codexMetadataID(f io.Reader, workspaces []string, source string) string {
	line, readErr := bufio.NewReader(io.LimitReader(f, codexSessionMetadataLimit+1)).ReadBytes('\n')
	if len(line) > codexSessionMetadataLimit || (readErr != nil && readErr != io.EOF) {
		return ""
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID, Cwd, Source string
		} `json:"payload"`
	}
	if json.Unmarshal(line, &meta) != nil || meta.Type != "session_meta" ||
		!slices.Contains(workspaces, meta.Payload.Cwd) || source != "" && meta.Payload.Source != source || !ValidSessionID(meta.Payload.ID) {
		return ""
	}
	return meta.Payload.ID
}

// ACPRateLimitSignals: codex-acp surfaces a limit as codexErrorInfo=usageLimitExceeded
// (top-level or nested); the value alone is the proof, whatever key carries it.
func (codexAgent) ACPRateLimitSignals() []ACPSignal {
	return []ACPSignal{{Value: "usageLimitExceeded"}}
}

// ACPSessionSettings uses codex-acp's native config IDs. Model MUST precede
// reasoning_effort because a model change resets effort to that model's default. Fast mode is
// also in the generated config.toml (codexServiceTier); setting the adapter's fast-mode as well
// shows it in the editor's toolbar and keeps it on after the adapter resets a session.
// codex-acp 2.16 has one fast-mode option for both speeds: "off", "fast" and, on a model that
// serves it, "ultrafast".
func (codexAgent) ACPSessionSettings(target Target) []ACPSessionSetting {
	var settings []ACPSessionSetting
	if target.Model != "" {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "model", Value: target.Model})
	}
	// A server's models are not Codex's own: codex-acp lists the effort levels and the fast mode
	// of each, and many take none. A level the model refuses is left at the model's default
	// instead of failing the session.
	server := slices.ContainsFunc(target.Accounts, func(account string) bool { return serverKind(account) != "" })
	if target.Effort != "" {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "reasoning_effort", Value: target.Effort, Optional: server})
	}
	if target.ACPUltrafast {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "fast-mode", Value: "ultrafast", Optional: server})
	} else if target.Fast {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "fast-mode", Value: "fast", Optional: server})
	}
	return settings
}

// BoxEnv points codex's single-writer sqlite state (state_*.sqlite, logs_*, memories_*,
// goals_* — the "state runtime") at a CONTAINER-LOCAL path off the shared ~/.codex bind
// mount, via CODEX_SQLITE_HOME (honored by codex and codex-acp). codex ≥0.144 keeps that
// state in $CODEX_HOME, and two boxes sharing one home (the same repository and account) make
// the second crash ("failed to initialize sqlite state runtime") — sqlite's single-writer lock
// can't span the mount. Redirecting only the sqlite keeps the rest of the home shared
// (sessions, config), so any number of codex boxes run in parallel on one account, each with
// its own state on its own writable layer, and no database ever lands in a host folder.
// Ephemeral by design: the session INDEX is rebuilt from the shared sessions/ rollouts (codex
// backfills), so resume still works; per-box goals/memories don't persist, which is inherent to
// parallel sessions.
func (codexAgent) BoxEnv(homeInBox string) []string {
	return []string{"CODEX_SQLITE_HOME=" + homeInBox + "/.codex-state"}
}

func (codexAgent) ShellSnapshotDir() string { return "shell_snapshots" }

// The pinned models-manager writes the catalog in place (cache.rs, save_file).
// Keep this list in sync with ModelCatalogOriginator in originator.rs. Catalogs
// can contain instructions, so a later client must not inherit a box's copy.
func (codexAgent) ModelCacheFiles() ([]string, string) {
	files := []string{"models_cache.json"}
	for _, origin := range []string{
		"codex_work_cca", "codex_work_web", "codex_work_desktop", "codex_work_mobile",
		"chatgpt_cca", "orbit_cca", "orbit_cca_web", "orbit_cca_desktop", "orbit_cca_mobile",
	} {
		files = append(files, "models_cache."+origin+".json")
	}
	return files, `{"fetched_at":"1970-01-01T00:00:00Z","models":[]}`
}

func (codexAgent) HomeFallbacks() []HomeFallback { return nil }

// Provider-specific decoding stays here; capture and safe append share transport mechanics.
const codexConsultText = `codex_text() {
	jq -ers '[.[] | select(.type=="item.completed" and .item.type=="agent_message") | .item.text | select(type=="string" and test("[^[:space:]]"))] | if length==0 then error("no usable agent reply") else .[] end'
}
codex_delegate_text() {
	jq --unbuffered -jr '
		if .type=="item.completed" and .item.type=="agent_message" and (.item.text|type)=="string" then .item.text, "\n"
		elif .type=="turn.failed" and (.error.message|type)=="string" then .error.message, "\n"
		else empty end'
}
codex_errors() {
	jq -r 'def text: strings | select(test("[^[:space:]]"));
		select(type=="object" and .type=="turn.failed")
		| ((.message|text) // (.error|objects|.message|text) // "turn failed")'
}
`

const codexConsultUsage = `[.[] | select(type=="object" and .type=="turn.completed") | .usage
		 | select(type=="object")
		 | {input:(.input_tokens // 0), read:.cached_input_tokens, output:(.output_tokens // 0), reasoning:(.reasoning_output_tokens // 0)}
		 | select(.input|token) | select(.output|token) | select(.reasoning|token)
		 | if (.read|token) then . else del(.read) end
		 | .output=(.output + .reasoning) | select(.output<=1000000000)] | last // empty`

// codexConsultCommand adds the prompt; codex reads a prompt of - from stdin.
func codexConsultCommand(command string) string {
	return consultPromptShell(command+` -- "$prompt"`, "peer_stdin=$prompt_file\n\t"+command+" -- -")
}

// ConsultFresh enables Landlock because Bubblewrap cannot create its namespace inside Coop's
// unprivileged box. Landlock keeps repository content read-only there; it may still allow
// recoverable file-mode changes.
func (codexAgent) ConsultFresh() string {
	return codexConsultCommand(`codex_run codex exec ${codex_eval_web_tools:-} --enable use_legacy_landlock -s read-only ${model:+--model "$model"} ${effort:+-c model_reasoning_effort="$effort"} --json`) + `; finish_status=$?
	# Only record a thread id parsed from a bounded usable reply. The generic wrapper commits this
	# candidate after validating the decoded stdout, so failed calls never become resumable.
	tid=$(jq -r 'select(.type=="thread.started" and (.thread_id|type)=="string") | .thread_id | select(test("^[A-Za-z0-9._:-]{1,512}$"))' "$codex_raw" 2>/dev/null | head -n1)
	# A thread becomes resumable only after its first usable reply; otherwise --continue would
	# revive a session the lead never received.
	if [ "$finish_status" -eq 0 ] && [ -n "$tid" ]; then printf '%s' "$tid" >"$candidate_idfile"; fi
	return "$finish_status"`
}

func (codexAgent) ConsultResume() string {
	return codexConsultCommand(`codex_run codex exec resume --enable use_legacy_landlock "$id" -c sandbox_mode=read-only ${codex_eval_web_tools:-} ${model:+--model "$model"} ${effort:+-c model_reasoning_effort="$effort"} --json`) + `; return "$?"`
}

func (codexAgent) DelegateExec() string {
	return `codex exec ${codex_eval_web_tools:-} --dangerously-bypass-approvals-and-sandbox ${model:+--model "$model"} ${effort:+-c model_reasoning_effort="$effort"} --json -- "$prompt"`
}

func (codexAgent) UsagePrelude() string {
	return `codex_eval_web_tools=
if [ "${COOP_EVAL_DISABLE_WEB_TOOLS:-0}" = 1 ]; then
	codex_eval_web_tools='-c web_search=disabled'
fi
` + codexConsultText + consultPeerRowShell("codex", codexConsultUsage)
}
func (a codexAgent) ShellPrelude() string {
	return a.UsagePrelude() + consultCaptureShell("codex", "Codex")
}

const codexReviewFooter = "tokens used"

// ReviewOutput removes only the footer shape emitted by the Codex transport wrapper.
// The wrapper appends `tokens used` plus a formatted count and may repeat the final agent message
// or its exact terminal evidence/receipt block before or after that footer. Earlier agent messages
// are narration, not part of the echoed response. A different trailing block is not a second answer
// to merge: it is an invalid envelope and ends with RejectedReviewEnvelope so strict receipt
// parsing fails.
func (codexAgent) ReviewOutput(output string, contract ReviewOutputContract) (string, bool) {
	return (codexReviewNormalizer{contract}).normalize(output)
}

type codexReviewNormalizer struct{ ReviewOutputContract }

func (n codexReviewNormalizer) normalize(output string) (string, bool) {
	output = n.Normalize(output)
	lines := strings.Split(output, "\n")
	end := len(lines) - 1
	for end >= 0 && strings.TrimSpace(lines[end]) == "" {
		end--
	}
	if end < 0 {
		return output, true
	}

	footer := -1
	for i := 0; i < end; i++ {
		if lines[i] != codexReviewFooter {
			continue
		}
		if !codexTokenCount(lines[i+1]) {
			return rejectCodexReviewEnvelope(output)
		}
		if footer >= 0 {
			return rejectCodexReviewEnvelope(output)
		}
		footer = i
	}
	if end >= 0 && lines[end] == codexReviewFooter {
		return rejectCodexReviewEnvelope(output)
	}
	if footer < 0 {
		if strings.Contains(output, "REVIEW COMPLETE — ") {
			if !n.ValidOutput(output) {
				return rejectCodexReviewEnvelope(output)
			}
			return output, true
		}
		return output, true
	}

	beforeFooter := lines[:footer]
	afterFooter := strings.Join(lines[footer+2:end+1], "\n")
	if afterFooter != "" {
		if n.validCodexReviewCandidate(afterFooter) && !hasCodexStructuredReviewLine(beforeFooter) {
			return afterFooter, true
		}
		if !n.validCodexReviewCandidate(afterFooter) ||
			n.codexReviewReceiptCount(beforeFooter)+n.codexReviewReceiptCount(strings.Split(afterFooter, "\n")) != 2 ||
			!hasCodexReviewSuffix(beforeFooter, afterFooter) {
			return rejectCodexReviewEnvelope(output)
		}
		return afterFooter, true
	}
	if canonical, ok := n.codexReviewCandidate(beforeFooter); ok {
		return canonical, true
	}
	if canonical, ok := n.duplicatedCodexReviewSuffix(beforeFooter); ok {
		return canonical, true
	}
	return rejectCodexReviewEnvelope(output)
}

func hasCodexStructuredReviewLine(lines []string) bool {
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "AUDIT EVIDENCE — ") || strings.Contains(line, "REVIEW COMPLETE — ") {
			return true
		}
	}
	return false
}

func (n codexReviewNormalizer) codexReviewCandidate(lines []string) (string, bool) {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 || n.codexReviewReceiptCount(lines) != 1 {
		return "", false
	}
	candidate := strings.Join(lines, "\n")
	if !n.ValidOutput(candidate) {
		return "", false
	}
	return candidate, true
}

func (n codexReviewNormalizer) validCodexReviewCandidate(candidate string) bool {
	_, ok := n.codexReviewCandidate(strings.Split(candidate, "\n"))
	return ok
}

func (n codexReviewNormalizer) codexReviewReceiptCount(lines []string) int {
	count := 0
	for _, line := range lines {
		if n.ValidReceiptLine(line) {
			count++
		}
	}
	return count
}

func hasCodexReviewSuffix(lines []string, candidate string) bool {
	before := strings.Join(lines, "\n")
	return before == candidate || strings.HasSuffix(before, "\n"+candidate)
}

func (n codexReviewNormalizer) duplicatedCodexReviewSuffix(lines []string) (string, bool) {
	if n.codexReviewReceiptCount(lines) != 2 {
		return "", false
	}
	for start := 1; start < len(lines); start++ {
		candidate, ok := n.codexReviewCandidate(lines[start:])
		if ok && hasCodexReviewSuffix(lines[:start], candidate) {
			return candidate, true
		}
	}
	return "", false
}

func rejectCodexReviewEnvelope(output string) (string, bool) {
	return strings.TrimRight(output, "\r\n") + "\n" + RejectedReviewEnvelope, false
}

func codexTokenCount(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	groups := strings.Split(value, ",")
	if len(groups) > 1 && (len(groups[0]) < 1 || len(groups[0]) > 3) {
		return false
	}
	for i, group := range groups {
		if group == "" || (i > 0 && len(group) != 3) {
			return false
		}
		for _, r := range group {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func (codexAgent) ReviewFooterLine(line string) bool {
	line = strings.TrimSpace(line)
	return line == codexReviewFooter || codexTokenCount(line)
}

func (codexAgent) PlainOutputProbe() PlainOutputProbe { return nil }

// ModelCatalog asks the pinned codex-acp in a box, as the box's client sees it: a host codex CLI, when
// there is one at all, can be another version than the one Coop runs.
func (codexAgent) ModelCatalog() ModelCatalogSpec {
	return ModelCatalogSpec{ParseACP: ParseACPModelConfig}
}

// OnePrompt is codex exec (or e): one prompt, then exit. Its help and version stay usable offline.
func (codexAgent) OnePrompt(cmd []string) bool {
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			return false
		}
		if strings.HasPrefix(arg, "-") {
			if slices.Contains(codexValueFlags, arg) {
				i++ // the flag's value is not a subcommand
			}
			continue
		}
		rest := cmd[i+1:]
		return (arg == "exec" || arg == "e") && !slices.Contains(rest, "--help") && !slices.Contains(rest, "-h")
	}
	return false
}
