package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
)

type claudeAgent struct{}

func checkClaudeBroker(files map[string][]byte, seed NativeBrokerSeed) error {
	if _, ok := files["api-key"]; ok {
		return errNativeBrokerDiverged
	}
	if data, exists := files[".credentials.json"]; exists {
		doc, err := nativePublicObject(data)
		if err != nil {
			return err
		}
		oauth, err := nativePublicObject(doc["claudeAiOauth"])
		if err != nil {
			return err
		}
		access, err := nativePublicString(oauth, "accessToken")
		if err != nil || access != seed.Marker {
			return errNativeBrokerDiverged
		}
		refresh, err := nativePublicString(oauth, "refreshToken")
		if err != nil || refresh != "" {
			return errNativeBrokerDiverged
		}
	} else if _, required := seed.Files[".credentials.json"]; required {
		return errNativeBrokerDiverged
	}
	if data, exists := files[".claude.json"]; exists {
		doc, err := nativePublicObject(data)
		if err != nil {
			return err
		}
		key, err := nativePublicString(doc, "primaryApiKey")
		if err != nil || key != "" && key != seed.Marker {
			return errNativeBrokerDiverged
		}
	} else if _, required := seed.Files[".claude.json"]; required {
		return errNativeBrokerDiverged
	}
	return nil
}

type claudeNativeIdentity struct {
	OAuth struct {
		Account      string `json:"accountUuid"`
		Organization string `json:"organizationUuid"`
	} `json:"oauthAccount"`
}

func (claudeAgent) NativeCredentials() NativeCredentialSpec {
	return NativeCredentialSpec{ControllerImport: func(state NativeCredentialState, _ map[string][]byte) error {
		if !state.APIKey || !controllerToken(state.AccessToken) {
			return errors.New("use an Anthropic API key for Ryker or move this Claude subscription to another co:op")
		}
		return nil
	}, APIKeyFiles: func(key string) (map[string][]byte, error) { return map[string][]byte{"api-key": []byte(key)}, nil }, Environment: nativeAPIEnvironment("apikey", "ANTHROPIC_API_KEY"), Artifacts: []NativeCredentialArtifact{
		{Name: ".credentials.json", Limit: claudeCredentialLimit, RequiredAtSignIn: true, Import: importClaudeNative, AccessOnly: projectClaudeCredential},
		{Name: ".claude.json", Limit: 1 << 20, RequiredAtSignIn: true, Import: importClaudeIdentity, AccessOnly: importClaudeIdentity},
		{Name: "api-key", Limit: 4 << 10, Import: importNativeAPIKey, AccessOnly: importNativeAPIKey},
	}, Inspect: inspectClaudeNative, Renew: renewClaudeNative, Complete: completeClaudeNative, Broker: NativeBrokerSpec{MergeJSON: []string{"settings.json", ".claude.json"}, Seed: seedClaudeBroker, Routes: claudeBrokerRoutes, Check: checkClaudeBroker}}
}

func seedClaudeBroker(selection string) (NativeBrokerSeed, error) {
	out := publicNativeSeed("coop-native-claude-v1")
	out.Family = selection
	if selection == "apikey" {
		out.Env["ANTHROPIC_API_KEY"] = out.Marker
		return out, nil
	}
	if selection != "claude-oauth" {
		return out, errors.New("unsupported Claude broker selection")
	}
	out.Env["CLAUDE_CODE_OAUTH_TOKEN"] = out.Marker
	grant, err := nativeJSON(map[string]any{"claudeAiOauth": map[string]any{"accessToken": out.Marker, "expiresAt": nativeBrokerExpiry * 1000,
		"scopes": []string{"user:profile", "user:inference", "user:sessions:claude_code", "user:mcp_servers", "user:file_upload"}}})
	if err != nil {
		return out, err
	}
	out.Files[".credentials.json"] = grant
	identity, err := nativeJSON(map[string]any{"oauthAccount": map[string]any{
		"accountUuid": "00000000-0000-4000-8000-000000000001", "organizationUuid": "00000000-0000-4000-8000-000000000002",
		"emailAddress": nativeBrokerEmail, "displayName": "co:op broker - account selected in co:op"}})
	out.Files[".claude.json"] = identity
	return out, err
}

const (
	claudeMarketplaceHost       = "downloads.claude.ai"
	claudeMarketplacePath       = "/claude-code-releases/plugins/claude-plugins-official/"
	claudeMarketplacePointer    = "claude-plugins-official"
	claudeMarketplacePointerMax = 256
	claudeMarketplaceArchiveMax = 64 << 20
)

func claudeMarketplaceBrokerRoutes() []NativeBrokerRoute {
	return []NativeBrokerRoute{
		{
			CredentialFree: true, RejectCredentials: true,
			Host: claudeMarketplaceHost, Method: "GET", Path: claudeMarketplacePath + "latest",
			MaxResponseBytes: claudeMarketplacePointerMax, SetsPointer: claudeMarketplacePointer,
		},
		{
			CredentialFree: true, RejectCredentials: true,
			Host: claudeMarketplaceHost, Method: "GET", Path: claudeMarketplacePath, Segment: "sha1", Suffix: ".zip",
			MaxResponseBytes: claudeMarketplaceArchiveMax, UsesPointer: claudeMarketplacePointer,
		},
	}
}

func claudeBrokerRoutes(selection string) ([]NativeBrokerRoute, error) {
	if selection == "apikey" {
		out := []NativeBrokerRoute{
			{Host: "api.anthropic.com", Method: "POST", Path: "/v1/messages", Query: "beta=true", Header: "X-Api-Key"},
			{Host: "api.anthropic.com", Method: "GET", Path: "/api/claude_code/policy_limits", Header: "X-Api-Key"},
			{Host: "api.anthropic.com", Method: "GET", Path: "/api/claude_code/settings", Header: "X-Api-Key"},
		}
		return append(out, claudeMarketplaceBrokerRoutes()...), nil
	}
	if selection != "claude-oauth" {
		return nil, errors.New("unsupported Claude broker selection")
	}
	out := []NativeBrokerRoute{
		{Host: "api.anthropic.com", Method: "POST", Path: "/v1/messages", Query: "beta=true"},
		// A subscription client behind a proxy or a custom CA, which every box is, posts some model
		// requests to paths under /v1/messages/ (Claude Code changelog, 2.1.352; every paid
		// subscription from 2027-01-05). The changelog names the prefix and no query, so beta=true
		// is admitted and not required. 2.1.358 holds /v1/messages/threads/{id}/messages and
		// already posts /v1/messages/count_tokens?beta=true.
		{Host: "api.anthropic.com", Method: "POST", Path: "/v1/messages/", Segment: "segments",
			Queries: []NativeBrokerQuery{{Name: "beta", Values: []string{"true"}, Optional: true}}},
		{Host: "api.anthropic.com", Method: "GET", Path: "/v1/mcp_servers", Query: "limit=1000&include_additional_installs=true"},
		{Host: "api.anthropic.com", Method: "GET", Path: "/api/claude_code/policy_limits"},
		{Host: "api.anthropic.com", Method: "GET", Path: "/api/claude_code/settings"},
		{Host: "api.anthropic.com", Method: "GET", Path: "/api/oauth/profile"},
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		out = append(out, NativeBrokerRoute{Host: "mcp-proxy.anthropic.com", Method: method, Path: "/v1/mcp/mcpsrv_", Segment: "token"})
	}
	for i := range out {
		out[i].Header = "Authorization"
		out[i].HeaderPrefix = "Bearer "
	}
	return append(out, claudeMarketplaceBrokerRoutes()...), nil
}

func importClaudeIdentity(data []byte) ([]byte, error) {
	var identity claudeNativeIdentity
	if json.Unmarshal(data, &identity) != nil || !validNativeIdentity(identity.OAuth.Account) || !validNativeIdentity(identity.OAuth.Organization) {
		return nil, errors.New("native Claude sign-in has no selected native identity")
	}
	return nativeJSON(identity)
}

func importClaudeNative(data []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || len(doc["claudeAiOauth"]) == 0 {
		return nil, errors.New("invalid Claude OAuth credential")
	}
	return nativeJSON(map[string]json.RawMessage{"claudeAiOauth": doc["claudeAiOauth"]})
}

func inspectClaudeNative(files map[string][]byte, now time.Time) (NativeCredentialState, error) {
	if value, ok := files["api-key"]; ok {
		if len(files) != 1 {
			return NativeCredentialState{}, errors.New("mixed Claude sign-in methods")
		}
		return nativeAPIEnvironment("apikey", "ANTHROPIC_API_KEY")("apikey", "ANTHROPIC_API_KEY", string(value))
	}
	var identity claudeNativeIdentity
	if json.Unmarshal(files[".claude.json"], &identity) != nil || !validNativeIdentity(identity.OAuth.Account) || !validNativeIdentity(identity.OAuth.Organization) {
		return NativeCredentialState{}, errors.New("native Claude native identity missing")
	}
	grant, err := parseClaudeSourceCredential(files[".credentials.json"])
	if err != nil {
		return NativeCredentialState{}, err
	}
	refreshable, access := validNativeGrant(grant.RefreshToken), validNativeGrant(grant.AccessToken)
	if !refreshable && (!access || grant.ExpiresAt <= 0) {
		return NativeCredentialState{}, errors.New("native Claude authority has no usable grant shape")
	}
	if grant.AccessToken != "" && !access || grant.RefreshToken != "" && !refreshable {
		return NativeCredentialState{}, errors.New("invalid Claude native grant")
	}
	expiry := time.UnixMilli(grant.ExpiresAt)
	return NativeCredentialState{Selection: "claude-oauth", Principal: nativeTuple(identity.OAuth.Account, identity.OAuth.Organization),
		AccessToken: grant.AccessToken, AccountID: identity.OAuth.Account, ExpiresAt: expiry, Refreshable: refreshable,
		Ready: slices.Contains(grant.Scopes, "user:inference") && (refreshable || access && expiry.After(now))}, nil
}

func renewClaudeNative(ctx context.Context, files map[string][]byte, deadline time.Time, retain func([]byte) error) (map[string][]byte, error) {
	before, err := inspectClaudeNative(files, time.Now())
	if err != nil {
		return nil, err
	}
	grant, err := parseClaudeSourceCredential(files[".credentials.json"])
	if err != nil {
		return nil, err
	}
	if !before.Refreshable {
		return nil, errors.New("native Claude authority needs host sign-in")
	}
	body, err := json.Marshal(claudeRefreshRequest{GrantType: "refresh_token", RefreshToken: grant.RefreshToken,
		ClientID: claudeOAuthClientID, Scope: strings.Join(grant.Scopes, " ")})
	if err != nil {
		return nil, err
	}
	raw, err := requestNativeRefresh(ctx, claudeRefreshTokenURL, "application/json", body, retain)
	if err != nil {
		return nil, err
	}
	next, err := completeClaudeNative(files, raw, time.Now())
	if next == nil || err != nil {
		return next, err
	}
	if after, err := inspectClaudeNative(next, time.Now()); err != nil || !after.ExpiresAt.After(deadline) {
		return next, errors.New("native Claude renewed; access does not cover requested deadline")
	}
	return next, nil
}

// completeClaudeNative applies Claude's renewal answer, received at the given time, to the files.
func completeClaudeNative(files map[string][]byte, raw []byte, at time.Time) (map[string][]byte, error) {
	before, err := inspectClaudeNative(files, at)
	if err != nil {
		return nil, err
	}
	grant, err := parseClaudeSourceCredential(files[".credentials.json"])
	if err != nil {
		return nil, err
	}
	var response claudeRefreshResponse
	if json.Unmarshal(raw, &response) != nil || !validNativeIssuedStrings(raw, "refresh_token", "scope") {
		return nil, errors.New("invalid Claude issued document")
	}
	if !validNativeGrant(response.AccessToken) || response.RefreshToken != "" && !validNativeGrant(response.RefreshToken) {
		return nil, errors.New("invalid Claude issued grant; retained for recovery")
	}
	if response.ExpiresIn <= 0 || response.ExpiresIn > int64(time.Duration(1<<63-1)/time.Second) ||
		response.RefreshTokenExpiresIn > int64(time.Duration(1<<63-1)/time.Second) {
		return nil, errors.New("invalid Claude issued expiry; retained for recovery")
	}
	out, issued, err := mergeClaudeCredentialRefresh(files[".credentials.json"], grant, response, at)
	if err != nil {
		return nil, err
	}
	next := cloneNativeFiles(files)
	next[".credentials.json"] = out
	after, err := inspectClaudeNative(next, at)
	if err != nil || before.Principal != after.Principal {
		return nil, errors.New("native Claude issued identity invalid; retained for recovery")
	}
	if !slices.Contains(issued.Scopes, "user:inference") {
		return next, errors.New("native Claude renewed without inference scope")
	}
	return next, nil
}

func (claudeAgent) Usage() UsageSpec {
	return UsageSpec{Quota: claudeUsageQuota, HistoryDirs: []string{"projects"},
		Reports: usageReportSpec{format: reportDailyCents, label: "Claude API", endpoint: "https://api.anthropic.com/v1/organizations/cost_report", scope: func(UsageReportSource) string {
			return "API organization for the configured key; excludes Priority Tier"
		}},
		HostHomes:      func() []string { return nativeUsageHomes(".claude", "CLAUDE_CONFIG_DIR", false) },
		HistoryCacheID: "claude", StreamHistory: true,
		HistoryFile: func(path string) bool { return strings.HasSuffix(path, ".jsonl") }, ParseHistory: claudeUsageHistory, Price: claudeUsagePrice}
}

// https://platform.claude.com/docs/en/about-claude/pricing — Opus and Sonnet 5.6 verified 2026-12-26.
// Earlier rates verified 2026-10-01, with Fable 5.2,
// Mythos 5.2, Haiku 5.5 and Sonnet 5.5's cache reads verified 2026-11-20. Haiku 5.5 prices a
// request whose prompt is over 100,000 tokens at five times its rates, cache reads and writes too.
var claudeUsageRates = map[string]usageTariff{
	"claude-fable-5-2":          {Input: 8, Read: .2, Write: 10, Write1h: 16, Output: 40},
	"claude-mythos-5-2":         {Input: 8, Read: .2, Write: 10, Write1h: 16, Output: 40},
	"claude-fable-5-1":          {Input: 10, Read: .25, Write: 12.5, Write1h: 20, Output: 50},
	"claude-mythos-5-1":         {Input: 10, Read: .25, Write: 12.5, Write1h: 20, Output: 50},
	"claude-fable-5":            {Input: 10, Read: 1, Write: 12.5, Write1h: 20, Output: 50},
	"claude-mythos-5":           {Input: 10, Read: 1, Write: 12.5, Write1h: 20, Output: 50},
	"claude-opus-5-6":           {Input: 4, Read: .2, Write: 5, Write1h: 8, Output: 20},
	"claude-opus-5-5":           {Input: 4, Read: .2, Write: 5, Write1h: 8, Output: 20},
	"claude-opus-5":             {Input: 5, Read: .5, Write: 6.25, Write1h: 10, Output: 25},
	"claude-opus-4-8":           {Input: 5, Read: .5, Write: 6.25, Write1h: 10, Output: 25},
	"claude-opus-4-7":           {Input: 5, Read: .5, Write: 6.25, Write1h: 10, Output: 25},
	"claude-opus-4-6":           {Input: 5, Read: .5, Write: 6.25, Write1h: 10, Output: 25},
	"claude-opus-4-5":           {Input: 5, Read: .5, Write: 6.25, Write1h: 10, Output: 25},
	"claude-sonnet-5-6":         {Input: 2, Read: .1, Write: 2.5, Write1h: 4, Output: 10},
	"claude-sonnet-5-5":         {Input: 2, Read: .1, Write: 2.5, Write1h: 4, Output: 10},
	"claude-sonnet-5":           {Input: 2, Read: .2, Write: 2.5, Write1h: 4, Output: 10},
	"claude-sonnet-4-6":         {Input: 3, Read: .3, Write: 3.75, Write1h: 6, Output: 15},
	"claude-haiku-5-5":          {Input: .1, Read: .01, Write: .125, Write1h: .2, Output: .5, LongAt: 100001, LongInput: 5, LongOutput: 5},
	"claude-haiku-4-5":          {Input: 1, Read: .1, Write: 1.25, Write1h: 2, Output: 5},
	"claude-haiku-4-5-20251001": {Input: 1, Read: .1, Write: 1.25, Write1h: 2, Output: 5},
}

func claudeUsagePrice(event UsageEvent) (float64, bool) {
	rate, ok := claudeUsageRates[event.Model]
	if !ok {
		return 0, false
	}
	return rate.value(event)
}

func claudeUsageHistory(reader io.Reader) (UsageHistory, error) {
	var out UsageHistory
	events := make(map[string]UsageEvent)
	out.Partial = readUsageLines(reader, func(line []byte) bool {
		var row struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Request   string `json:"requestId"`
			Message   struct {
				ID    string  `json:"id"`
				Model string  `json:"model"`
				Stop  *string `json:"stop_reason"`
				Usage *struct {
					Input    *int64 `json:"input_tokens"`
					Read     *int64 `json:"cache_read_input_tokens"`
					Write    *int64 `json:"cache_creation_input_tokens"`
					Output   *int64 `json:"output_tokens"`
					Creation *struct {
						Five *int64 `json:"ephemeral_5m_input_tokens"`
						Hour *int64 `json:"ephemeral_1h_input_tokens"`
					} `json:"cache_creation"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &row) != nil {
			return false
		}
		// Claude Code writes its own error and notice lines as zero-usage "<synthetic>" rows,
		// usually without a request id; no tokens were spent, so they are not usage.
		if row.Type != "assistant" || row.Message.Usage == nil || row.Message.Model == "<synthetic>" {
			return true
		}
		u := row.Message.Usage
		event := UsageEvent{ID: row.Request + ":" + row.Message.ID, Model: row.Message.Model, Time: usageReset(row.Timestamp),
			Input: usageTokens(u.Input), Read: usageTokens(u.Read), Output: usageTokens(u.Output), WriteKnown: u.Write != nil,
			Partial: row.Message.Stop == nil || u.Input == nil || u.Output == nil, ContextKnown: true}
		if row.Request == "" || row.Message.ID == "" {
			return false
		}
		if u.Creation != nil && u.Creation.Five != nil && u.Creation.Hour != nil {
			event.Write, event.Write1h = *u.Creation.Five, *u.Creation.Hour
			if event.Write+event.Write1h != usageTokens(u.Write) {
				return false
			}
		} else {
			event.UnknownWrite = usageTokens(u.Write)
		}
		if !event.valid() {
			return false
		}
		prior, exists := events[event.ID]
		if !exists || (prior.Partial && !event.Partial) || (prior.Partial == event.Partial && event.Time.After(prior.Time)) {
			events[event.ID] = event
		}
		return true
	})
	for _, event := range events {
		out.Events = append(out.Events, event)
	}
	return out, nil
}

func claudeUsageQuota(ctx context.Context, input UsageQuotaInput) (UsageQuota, error) {
	if input.EnvKey == "CLAUDE_CODE_OAUTH_TOKEN" {
		return UsageQuota{Auth: "setup token"}, nil
	}
	if input.APIKey {
		return UsageQuota{Auth: "API key"}, nil
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return UsageQuota{}, fmt.Errorf("quota lookup requires a deadline")
	}
	// Only an account with a canonical record has a sign-in to read.
	if input.Current == nil {
		return UsageQuota{}, ErrUsageSignIn
	}
	// A renewal that failed is not proof of a dead sign-in: a refused grant is recorded with the
	// account, and the caller reads that record instead of this error.
	_, files, err := input.Current(ctx, deadline)
	if err != nil {
		return UsageQuota{}, fmt.Errorf("credential refresh unavailable")
	}
	data := files[".credentials.json"]
	source, err := parseClaudeSourceCredential(data)
	if err != nil || source.AccessToken == "" {
		return UsageQuota{}, ErrUsageSignIn
	}
	if !slices.Contains(source.Scopes, "user:profile") {
		return UsageQuota{Note: "limits unavailable for this token's scopes"}, nil
	}
	var raw claudeQuotaResponse
	headers := http.Header{
		"Authorization": {"Bearer " + source.AccessToken}, "Anthropic-Beta": {"oauth-2025-04-20"},
		"Content-Type": {"application/json"}, "User-Agent": {"claude-cli/2.1.358 (external, cli)"},
	}
	err = readUsageQuota(ctx, http.MethodGet, "https://api.anthropic.com/api/oauth/usage", headers, nil, &raw)
	if err != nil {
		return UsageQuota{}, err
	}
	quota := raw.quota()
	// The pinned client requests reset grants separately without fetching spend again. Optional
	// metadata must not discard useful limits when the program is absent or unavailable.
	detailsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var details struct {
		Resets json.RawMessage `json:"cedar_ember"`
	}
	if readUsageQuota(detailsCtx, http.MethodGet, "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1", headers, nil, &details) == nil {
		quota.Resets = claudeUsageResets(details.Resets)
	}
	var metadata struct {
		OAuth struct {
			Plan string `json:"subscriptionType"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &metadata) == nil {
		quota.Plan = metadata.OAuth.Plan
	}
	return quota, nil
}

func claudeUsageResets(data json.RawMessage) *UsageResetCredits {
	var raw struct {
		Eligible *bool `json:"eligible"`
		Grants   *[]struct {
			ID   string          `json:"id"`
			Left *int64          `json:"resets_left"`
			Ends json.RawMessage `json:"ends_at"`
		} `json:"grants"`
	}
	if json.Unmarshal(data, &raw) != nil || raw.Eligible == nil || !*raw.Eligible || raw.Grants == nil {
		return nil
	}
	var count int64
	out := &UsageResetCredits{Available: &count}
	// Match the native client's sum of remaining resets, not the number of grants. usable_now
	// describes redemption at the current limit, not whether a reset remains on the account.
	for _, grant := range *raw.Grants {
		if len(grant.ID) < 1 || len(grant.ID) > 40 || strings.ContainsFunc(grant.ID, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) || grant.Left == nil || *grant.Left < 0 || *grant.Left > math.MaxInt64-count {
			return nil
		}
		count += *grant.Left
		var expiry string
		if *grant.Left > 0 && json.Unmarshal(grant.Ends, &expiry) == nil {
			if at := usageReset(expiry); !at.IsZero() {
				out.Expirations = append(out.Expirations, at)
			}
		}
	}
	return out
}

type claudeQuotaWindow struct {
	Used  *float64 `json:"utilization"`
	Reset string   `json:"resets_at"`
}

type claudeQuotaResponse struct {
	FiveHour  *claudeQuotaWindow `json:"five_hour"`
	SevenDay  *claudeQuotaWindow `json:"seven_day"`
	OAuthApps *claudeQuotaWindow `json:"seven_day_oauth_apps"`
	Opus      *claudeQuotaWindow `json:"seven_day_opus"`
	Sonnet    *claudeQuotaWindow `json:"seven_day_sonnet"`
	Limits    []struct {
		Kind  string `json:"kind"`
		Scope struct {
			Model struct {
				Name string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
		Used  *float64 `json:"percent"`
		Reset string   `json:"resets_at"`
	} `json:"limits"`
	Extra *struct {
		Enabled *bool    `json:"is_enabled"`
		Used    *float64 `json:"utilization"`
	} `json:"extra_usage"`
}

func (raw claudeQuotaResponse) quota() UsageQuota {
	var out UsageQuota
	for _, limit := range raw.Limits {
		name := limit.Scope.Model.Name
		if name == "" {
			name = limit.Kind
			switch limit.Kind {
			case "session":
				name = "5-hour"
			case "weekly_all":
				name = "Weekly"
			}
		}
		if name == "" {
			name = "Reported limit"
		}
		out.Buckets = append(out.Buckets, UsageBucket{Name: name, Used: usagePercent(limit.Used), Reset: usageReset(limit.Reset)})
	}
	for _, entry := range []struct {
		name   string
		window *claudeQuotaWindow
	}{
		{"5-hour", raw.FiveHour}, {"Weekly", raw.SevenDay}, {"OAuth apps", raw.OAuthApps},
		{"Opus", raw.Opus}, {"Sonnet", raw.Sonnet},
	} {
		if entry.window != nil && !slices.ContainsFunc(out.Buckets, func(bucket UsageBucket) bool { return bucket.Name == entry.name }) {
			out.Buckets = append(out.Buckets, UsageBucket{Name: entry.name, Used: usagePercent(entry.window.Used), Reset: usageReset(entry.window.Reset)})
		}
	}
	if raw.Extra != nil {
		bucket := UsageBucket{Name: "Extra usage", Used: usagePercent(raw.Extra.Used)}
		if raw.Extra.Enabled != nil && !*raw.Extra.Enabled {
			bucket.Note = "disabled"
		}
		out.Buckets = append(out.Buckets, bucket)
	}
	return out
}

func (claudeAgent) Scaffold() ScaffoldSpec {
	return ScaffoldSpec{
		Project: ScaffoldLayout{
			Dir: ".claude", Dirs: []string{".claude/hooks"},
			Files:          []ScaffoldFile{{".claude/settings.json", "templates/claude/settings.json", 0o644}},
			CommitGatePath: ".claude/hooks/commit-gate.sh",
		},
		Fallback: ScaffoldLayout{
			Dirs:           []string{".agent/claude/hooks"},
			Files:          []ScaffoldFile{{".agent/claude/settings.json", "templates/agent/claude/settings.json", 0o644}},
			CommitGatePath: ".agent/claude/hooks/commit-gate.sh",
		},
		EstablishedSkills: ".claude/skills",
		KnowledgeIgnore:   []string{"!**/.agent/claude/"},
		AlwaysIgnore:      []string{"# preset native subagents coop generates in the box (coop-<role>) — never committed", ".claude/agents/coop-*.md"},
		CommitGate: &ScaffoldCommitGate{Prefix: `#!/bin/bash
# Fast commit gate: format staged files, block the commit if they're dirty.
# Reads the tool call on stdin; only acts on git commit. Fails open.
set -f          # the file lists below are word-split on purpose; don't also glob-expand a name
IFS=$'\n'       # …and split only on newlines, so a staged filename with a space stays one path
input=$(cat)
echo "$input" | grep -q '"command"[^}]*git commit' || exit 0
staged=$(git diff --cached --name-only --diff-filter=ACMR 2>/dev/null) || exit 0

`, Suffix: "\n\nexit 0\n", FailureCode: "2"},
	}
}

func (claudeAgent) ModelCatalog() ModelCatalogSpec {
	return ModelCatalogSpec{Aliases: claudeAliases, Versions: claudeVersions, ParseACP: ParseACPModelConfig}
}

func (claudeAgent) ReviewOutput(raw string, _ ReviewOutputContract) (string, bool) { return raw, true }
func (claudeAgent) ReviewFooterLine(string) bool                                   { return false }

func init() { register(claudeAgent{}) }

func (claudeAgent) Name() string { return "claude" }

// Claude receives MCP through the CLI or ACP. Its personal settings are
// independent of the generated server list.
func (claudeAgent) SettingsFile() string { return "settings.json" }
func (claudeAgent) HistorySidecars() []string {
	return []string{"file-history", "plans", "todos", "paste-cache", "image-cache"}
}
func (claudeAgent) SettingsHistoryDir() string    { return "projects" }
func (claudeAgent) DefaultSettings(string) string { return string(fillClaudeSettings([]byte("{}"))) }
func (claudeAgent) ValidateSettings(path string, _ bool) error {
	_, _, err := readJSONDefaults(path)
	return err
}
func (claudeAgent) SettingsChanges(before, after []byte) ([]string, error) {
	next, _, err := parseJSONDefaults(after)
	if err != nil {
		return nil, err
	}
	old, _, _ := parseJSONDefaults(before)
	var notes []string
	for _, field := range []struct{ key, label string }{
		{"hooks", "Automatic hooks"}, {"permissions", "Tool permissions"}, {"env", "Environment variables"}, {"enabledPlugins", "Enabled plugins"}, {"extraKnownMarketplaces", "Plugin sources"}, {"statusLine", "Status command"}, {"apiKeyHelper", "API key command"}, {"model", "Model"}, {"theme", "Theme"},
	} {
		prev, was := old[field.key]
		current, now := next[field.key]
		if was != now || !reflect.DeepEqual(prev, current) {
			notes = append(notes, field.label+" changed")
		}
	}
	if len(notes) == 0 {
		notes = []string{"Claude settings changed"}
	}
	return notes, nil
}

func (claudeAgent) PersonalInputDirs() []string { return []string{"commands", "rules", "hooks"} }
func (claudeAgent) SkillsCapable() bool         { return true }
func (claudeAgent) DisplayName() string         { return "Claude Code" }
func (claudeAgent) Vendor() string              { return "Anthropic" }

// LockedClients pins the exact CLI and ACP adapter builds the qualified client
// image installs. The ACP adapter carries its own separately versioned SDK.
func (claudeAgent) LockedClients(platform ClientPlatform) []LockedClient {
	if !platform.valid() {
		return nil
	}
	cpu := platform.Architecture
	if cpu == "amd64" {
		cpu = "x64"
	}
	return []LockedClient{
		{Client: egress.ClientCLI, Package: "@anthropic-ai/claude-code", Version: "2.1.358", Binary: "claude", Exec: []string{lockedClientRoot + "/node_modules/@anthropic-ai/claude-code-linux-" + cpu + "/claude"}, RequiredExecutables: []LockedExecutable{{Path: lockedClientRoot + "/node_modules/@anthropic-ai/claude-code-linux-" + cpu + "/claude", Version: "2.1.358"}}},
		{Client: egress.ClientACP, Package: "@agentclientprotocol/claude-agent-acp", Version: "0.119.2", Binary: "claude-agent-acp", Exec: []string{"/usr/local/bin/node", lockedClientRoot + "/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js"}, UnsetEnv: []string{"CLAUDE_CODE_EXECUTABLE"}, RequiredExecutables: []LockedExecutable{{Path: lockedClientRoot + "/node_modules/@anthropic-ai/claude-agent-sdk-linux-" + cpu + "/claude", Version: "0.3.355"}}},
	}
}

// NetworkBundle covers what a signed-in Claude needs to FUNCTION: the direct Anthropic API, the
// OAuth token endpoint, and the proxy every claude.ai connector is reached through (connectors
// are on by default for a claude.ai login, so a session without the proxy meets a refusal it
// cannot act on). The client's own release feed (raw.githubusercontent.com), package registry
// (registry.npmjs.org) and telemetry intakes (Datadog) are deliberately NOT here: BoxEnv switches
// that traffic off instead, so a later request to one of them is a real refusal to explain.
func (a claudeAgent) NetworkBundle(input NetworkBundleInput) (egress.Bundle, error) {
	return directNetworkBundle(a.Name(), "oauth-file", input,
		[]string{"api.anthropic.com", "platform.claude.com", "mcp-proxy.anthropic.com"},
		[]string{"https://code.claude.com/docs/en/network-config", "https://platform.claude.com/v1/oauth/token"})
}

// Stream: claude's stream-json carries the full tool lifecycle — a `tool_use` block names both the
// tool and the id its `tool_result` arrives under — so the watchdog can supervise foreground tools.
func (claudeAgent) Stream() StreamSpec {
	return StreamSpec{
		Format: StreamClaudeJSON,
		Flags:  []string{"--output-format", "stream-json", "--verbose"},
	}
}

// base is Claude's ordinary command plus the resolved model and effort. MCP presence is frozen
// later by box.Run, which appends MCP.CommandArgs from the same validated snapshot it mounts.
func (claudeAgent) base(cfg *config.Config) []string {
	cmd := cfg.Cmd("COOP_CLAUDE_CMD", "claude --dangerously-skip-permissions")
	if len(cmd) == 0 { // an explicitly-empty override would otherwise yield a no-executable argv
		cmd = []string{"claude"}
	}
	cmd = withModel(cmd, cfg.ModelFor("claude"))
	cmd = withEffort(cmd, claudeAgent{}, cfg.EffortFor("claude"))
	if cfg.FastFor("claude") {
		cmd = append(cmd, "--settings", `{"fastMode":true}`)
	}
	if cfg.EvalDisableWebTools {
		cmd = append(cmd, "--disallowedTools", "WebSearch,WebFetch")
	}
	return cmd
}

func (a claudeAgent) Interactive(cfg *config.Config) []string { return a.base(cfg) }

// LaunchArgs changes nothing: claude's own -p already runs one prompt and exits.
func (claudeAgent) LaunchArgs(typed, native []string) []string { return slices.Concat(typed, native) }

func (claudeAgent) InteractiveInvocation(cmd []string) bool {
	return nativeInteractiveCommand(cmd, []string{"-p", "--print", "--output-format", "--input-format", "--help", "-h", "--version", "-v", "auth", "mcp", "plugin", "plugins", "doctor", "install", "update", "setup-token"}, []string{"--model", "--effort", "--append-system-prompt", "--system-prompt", "--settings", "--permission-mode", "--add-dir"})
}

func (a claudeAgent) Headless(cfg *config.Config, prompt string) []string {
	return append(a.base(cfg), "-p", prompt)
}

func (a claudeAgent) HeadlessSession(cfg *config.Config, prompt, id string, resume bool) ([]string, bool) {
	if !ValidSessionID(id) {
		return nil, false
	}
	flag := "--session-id"
	if resume {
		flag = "--resume"
	}
	return append(a.base(cfg), flag, id, "-p", prompt), true
}

// ACP is a separate adapter binary that takes no agent flags — the chosen model reaches
// the claude it spawns via ModelEnv (ANTHROPIC_MODEL), which box.Run exports.
func (claudeAgent) ACP(*config.Config) []string { return []string{"claude-agent-acp"} }

// CachePrivateDirs: Claude Code keeps per-project MCP server logs (cwd, session id, tool traffic)
// in ~/.cache/claude-cli-nodejs/<project>/mcp-logs-<server>/, where the shared cache volume would
// show them to every other box.
func (claudeAgent) CachePrivateDirs() []string { return []string{"claude-cli-nodejs"} }

// ACPFinalChunk: every assistant chunk is answer text — claude's adapter streams no separate commentary phase.
func (claudeAgent) ACPFinalChunk(json.RawMessage) bool { return true }

func (claudeAgent) ACPProgressChunk(json.RawMessage) bool { return false }

func (claudeAgent) ACPMissingTranscript(string, string) bool { return false }

func (claudeAgent) PresetSessionID() bool { return true }

func (a claudeAgent) StartSession(cfg *config.Config, id string) []string {
	if id == "" {
		return a.Interactive(cfg)
	}
	return append(a.base(cfg), "--session-id", id)
}

func (claudeAgent) importForkHistory(m *forkHistory) error {
	seen := map[string]bool{}
	for _, cwd := range m.workspaces {
		dir := filepath.Join("projects", ClaudeProjectKey(cwd))
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if err := importClaudeBucket(m, dir); err != nil {
			return err
		}
	}
	return nil
}

func importClaudeBucket(m *forkHistory, dir string) error {
	return m.each(dir, func(e os.DirEntry) error {
		id, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok || e.IsDir() || !ValidSessionID(id) || m.ids[id] {
			return nil
		}
		// Punctuation collapses to dashes in the bucket name. Check the
		// transcript itself before crediting an ID to this workspace.
		err := m.file(filepath.Join(dir, e.Name()), func(f *os.File) string {
			dec := json.NewDecoder(io.LimitReader(f, 1<<20))
			for {
				var event struct{ Cwd, SessionID string }
				if dec.Decode(&event) != nil {
					return ""
				}
				if event.Cwd == "" {
					continue
				}
				if !slices.Contains(m.workspaces, event.Cwd) || event.SessionID != "" && event.SessionID != id {
					return ""
				}
				return id
			}
		})
		if err != nil || !m.ids[id] {
			return err
		}
		if err := m.sidecars(filepath.Join(dir, id)); err != nil {
			return err
		}
		return m.sidecars(filepath.Join("file-history", id))
	})
}

// Resume pins the coop-owned session id — claude stores a session at
// projects/<cwd>/<id>.jsonl — so re-entry lands on exactly that conversation, never a
// loop or consult session that merely shares the cwd (which `--continue` would pick).
// No file for id yet → it was never created; the caller starts it fresh under that id.
func (a claudeAgent) Resume(cfg *config.Config, home, ws, id string) ([]string, bool) {
	if !ValidSessionID(id) {
		return a.Interactive(cfg), false
	}
	root, err := openSessionRoot(filepath.Join(home, "projects"))
	if err != nil {
		return a.Interactive(cfg), false
	}
	defer root.Close()
	bucket := ClaudeProjectKey(ws)
	info, err := root.Lstat(bucket)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return a.Interactive(cfg), false
	}
	info, err = root.Lstat(filepath.Join(bucket, id+".jsonl"))
	if err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return append(a.base(cfg), "--resume", id), true
	}
	return a.Interactive(cfg), false
}

// WatchSessions finds the sessions a run wrote by reading the projects/<cwd>/<id>.jsonl file Claude
// keeps for each, the same path Resume checks, before and after it: a session the run began is not
// there before, and one it continued has grown. Claude prints its own `claude --resume <id>` as it
// exits, and only when that file exists.
func (claudeAgent) WatchSessions(home, cwd string) func() []string {
	before := claudeSessionStamps(home, cwd)
	return func() []string {
		var written []string
		for id, stamp := range claudeSessionStamps(home, cwd) {
			if before[id] != stamp {
				written = append(written, id)
			}
		}
		slices.Sort(written)
		return written
	}
}

// claudeSessionStamps maps each session in cwd's folder to its size and modification time, which
// differ after any write. The box can write here, so only a regular file named for a valid session
// id counts, and nothing in it is read.
func claudeSessionStamps(home, cwd string) map[string]string {
	root, err := openSessionRoot(filepath.Join(home, "projects"))
	if err != nil {
		return nil
	}
	defer root.Close()
	bucket := ClaudeProjectKey(cwd)
	info, err := root.Lstat(bucket)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	dir, err := root.Open(bucket)
	if err != nil {
		return nil
	}
	defer dir.Close()
	stamps := map[string]string{}
	scanSessionDir(dir, func(entry os.DirEntry) bool {
		id, isSession := strings.CutSuffix(entry.Name(), ".jsonl")
		if !isSession || !ValidSessionID(id) || !entry.Type().IsRegular() {
			return false
		}
		if info, err := entry.Info(); err == nil {
			stamps[id] = fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
		}
		return false
	})
	return stamps
}

// ResumeArgs: `coop claude --resume <id>` passes --resume through to Claude, which finds the id in
// the repository's native home.
func (claudeAgent) ResumeArgs(id string) []string { return []string{"--resume", id} }

// Login forces the sign-in flow via the explicit subcommand. Bare `claude` only
// prompts to log in when no credentials exist, so it's a no-op once authenticated
// (it just opens a session) — `auth login` re-authenticates and switches accounts.
func (claudeAgent) Login(*config.Config) []string { return []string{"claude", "auth", "login"} }

func (claudeAgent) LoginConfig(*config.Config) (MCPConfig, error) { return MCPConfig{}, nil }

// UpdateControls: DISABLE_UPDATES is the first switch the updater checks, and a manual `claude
// update` refuses under it too — read out of the 2.1.319 binary and its ACP adapter's SDK, and still
// in Claude Code 2.1.331, including the adapter's bundled binary.
func (claudeAgent) UpdateControls() UpdateControls {
	return UpdateControls{Env: []string{"DISABLE_UPDATES=1"}}
}

// claudeAliases are the stable Claude Code aliases; each resolves to that family's current model.
var claudeAliases = []string{"fable", "opus", "sonnet", "haiku"}

// claudeVersions are the full ids a menu offers under each alias, newest first. Claude Code's
// adapter lists only the current model of a family, so the older ones are kept here: recheck the
// list when the pin moves. Opus 4.8 is the model Claude Code itself retries a declined request on.
var claudeVersions = map[string][]string{
	"fable":  {"claude-fable-5-2"},
	"opus":   {"claude-opus-5-6", "claude-opus-5-5", "claude-opus-4-8"},
	"sonnet": {"claude-sonnet-5-6", "claude-sonnet-5-5"},
	"haiku":  {"claude-haiku-5-5"},
}

// Models are the aliases plus full ids as examples. Illustrative — any id the CLI accepts works.
func (claudeAgent) Models() []string {
	return append(slices.Clone(claudeAliases), "claude-fable-5-2", "claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5")
}

// ExampleModel: the alias people recognize, and the one coop's examples have always used.
func (claudeAgent) ExampleModel() string { return "opus" }

// ModelEnv: Claude Code reads its default model from ANTHROPIC_MODEL — how the model
// reaches the claude-agent-acp adapter (and any claude subprocess) that takes no flags.
func (claudeAgent) ModelEnv() string { return "ANTHROPIC_MODEL" }

// Effort: Claude Code takes --effort <level> (low/medium/high/xhigh/max) on its command.
func (claudeAgent) Effort() EffortSpec {
	return EffortSpec{Flag: "--effort", Levels: claudeEfforts, Validate: validateClaudeEffort}
}

// claudeEfforts are the levels the pinned Claude Code lists for --effort (2.1.358). It only warns
// about any other level and runs at its default effort, so a typo in a preset would quietly lower
// every run: Coop refuses the rest itself. Recheck this list when the pin moves.
var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

func validateClaudeEffort(model, effort string) error {
	if effort != "" && !slices.Contains(claudeEfforts, effort) {
		return fmt.Errorf("claude takes effort %s, not %q", list(claudeEfforts, "or"), effort)
	}
	if effort != "" {
		// The pinned SDK drops effort for Haiku 4.5, while ACP exposes no effort option.
		// Refuse the impossible control instead of accepting a target the client cannot honor.
		// The haiku alias names Haiku 5.5 since Claude Code made it the default Haiku, and it
		// takes an effort like the other current models.
		switch model {
		case "claude-haiku-4-5", "claude-haiku-4-5-20251001":
			return fmt.Errorf("haiku 4.5 does not support reasoning effort; run %s without /%s or choose a supporting model", model, effort)
		}
	}
	return nil
}

// EffortEnv: the claude-agent-acp adapter takes no flags, so its effort rides
// CLAUDE_CODE_EFFORT_LEVEL — the effort analog of ANTHROPIC_MODEL, which box.Run exports.
func (claudeAgent) EffortEnv() string { return "CLAUDE_CODE_EFFORT_LEVEL" }

func (claudeAgent) InstructionFile() string { return "CLAUDE.md" }

func (claudeAgent) NativeSubagents() NativeSubagentSupport {
	return NativeSubagentSupport{HomeDir: ".claude/agents", Render: renderClaudeSubagent, Effort: anyNativeEffort}
}

func renderClaudeSubagent(role NativeSubagent) (filename, content string) {
	return role.Name + ".md", nativeMarkdown(role.Prompt, [2]string{"name", role.Name},
		[2]string{"description", role.Description}, [2]string{"model", role.Model}, [2]string{"effort", role.Effort})
}

func (claudeAgent) AuthMarker() (file, envKey string) {
	return ".credentials.json", "ANTHROPIC_API_KEY"
}

// CredentialEnvKeys lists every env var Claude Code reads a token from: the API key plus
// the two alternates (a custom auth token and a headless OAuth token).
func (claudeAgent) CredentialEnvKeys() []string {
	return []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
}

func (claudeAgent) CredentialBroker() CredentialBrokerSpec {
	return CredentialBrokerSpec{
		CredentialEnv: "ANTHROPIC_API_KEY",
		BaseURLEnv:    "ANTHROPIC_BASE_URL",
		Upstream:      "api.anthropic.com",
		Header:        "x-api-key",
		Method:        "POST",
		Path:          "/v1/messages",
		// The pinned client posts to the beta Messages endpoint, /v1/messages?beta=true.
		AllowQuery: true,
		Port:       443,
	}
}

func (claudeAgent) LiveCredentials() LiveCredentialSpec {
	return LiveCredentialSpec{
		Artifacts: []CredentialArtifact{{
			Name: ".credentials.json", Primary: true, Project: projectClaudeCredential,
		}},
		// "failed to authenticate" / "oauth session expired" are what the CLI actually prints when a
		// stored refresh token is dead ("Failed to authenticate: OAuth session expired and could not
		// be refreshed"). Without them an expired account reads as an ordinary process failure and
		// burns the loop's whole retry budget on a rung no retry can fix. With no usable login the
		// pinned CLI's whole failed result is "Not logged in · Please run /login", which no shorter
		// signal anchors. Since 2.1.319 a rejected key's whole result is "Invalid API key · Fix
		// external API key" (it was "Failed to authenticate. API Error: 401 …").
		AuthSignals: []string{"not logged in", "invalid auth", "authentication_error", "please run /login",
			"failed to authenticate", "oauth session expired", "not logged in · please run /login",
			"invalid api key · fix external api key"},
	}
}

type claudeAccessCredential struct {
	AccessToken string   `json:"accessToken"`
	ExpiresAt   int64    `json:"expiresAt"`
	Scopes      []string `json:"scopes"`
}

type claudeSourceCredential struct {
	claudeAccessCredential
	RefreshToken string `json:"refreshToken"`
}

func parseClaudeSourceCredential(data []byte) (claudeSourceCredential, error) {
	var source struct {
		OAuth *claudeSourceCredential `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		return claudeSourceCredential{}, fmt.Errorf("decode Claude credential: %w", err)
	}
	if source.OAuth == nil {
		return claudeSourceCredential{}, fmt.Errorf("claude credential has no OAuth shape")
	}
	return *source.OAuth, nil
}

func parseClaudeAccessCredential(data []byte) (claudeAccessCredential, error) {
	source, err := parseClaudeSourceCredential(data)
	return source.claudeAccessCredential, err
}

func projectClaudeCredential(data []byte) ([]byte, error) {
	projected, err := parseClaudeAccessCredential(data)
	if err != nil {
		return nil, err
	}
	// A refresh-only login is safe to stage after stripping refresh authority, but unusable.
	if !slices.Contains(projected.Scopes, "user:inference") {
		return nil, fmt.Errorf("claude credential has no inference scope")
	}
	projected.Scopes = []string{"user:inference"}
	encoded, err := json.Marshal(struct {
		OAuth claudeAccessCredential `json:"claudeAiOauth"`
	}{OAuth: projected})
	if err != nil {
		return nil, fmt.Errorf("encode Claude credential: %w", err)
	}
	return append(encoded, '\n'), nil
}

func (a claudeAgent) ActiveCredentialEnvKeys(_ string, markerPresent bool) []string {
	if markerPresent {
		return nil
	}
	return a.CredentialEnvKeys()
}

const (
	// Claude Code's own token endpoint and public client. Read out of the shipped CLI
	// rather than recalled: the credential coop stores is the one that CLI wrote, so the
	// grant has to be the one that CLI sends.
	claudeRefreshTokenURL = "https://platform.claude.com/v1/oauth/token"
	claudeOAuthClientID   = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	claudeCredentialLimit = 1 << 20
)

type claudeRefreshRequest struct {
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	Scope        string `json:"scope"`
}

type claudeRefreshResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
}

// mergeClaudeCredentialRefresh edits the renewed fields into the stored document instead of
// rebuilding it, so account facts coop does not model — subscriptionType, rateLimitTier, and
// whatever Claude Code adds next — survive a refresh coop performed.
// Validation here is structural only — whether there is a credential worth keeping at all.
// Whether it is good enough for this turn is the caller's decision, made after the write.
func mergeClaudeCredentialRefresh(
	data []byte, source claudeSourceCredential, response claudeRefreshResponse, issuedAt time.Time,
) ([]byte, claudeAccessCredential, error) {
	var granted claudeAccessCredential
	if response.AccessToken == "" || response.ExpiresIn <= 0 {
		return nil, granted, fmt.Errorf("claude credential refresh returned an unusable access token")
	}
	expiresAt := issuedAt.Add(time.Duration(response.ExpiresIn) * time.Second)
	scopes := source.Scopes
	if issued := strings.Fields(response.Scope); len(issued) > 0 {
		scopes = issued
	}
	granted = claudeAccessCredential{
		AccessToken: response.AccessToken, ExpiresAt: expiresAt.UnixMilli(), Scopes: scopes,
	}
	refreshToken := response.RefreshToken
	if refreshToken == "" {
		refreshToken = source.RefreshToken
	}

	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, granted, fmt.Errorf("decode Claude credential document: %w", err)
	}
	var oauth map[string]json.RawMessage
	if err := json.Unmarshal(document["claudeAiOauth"], &oauth); err != nil {
		return nil, granted, fmt.Errorf("decode Claude OAuth document: %w", err)
	}
	setJSON := func(key string, value any) error {
		encoded, err := json.Marshal(value)
		if err == nil {
			oauth[key] = encoded
		}
		return err
	}
	if err := setJSON("accessToken", response.AccessToken); err != nil {
		return nil, granted, err
	}
	if err := setJSON("refreshToken", refreshToken); err != nil {
		return nil, granted, err
	}
	if err := setJSON("expiresAt", expiresAt.UnixMilli()); err != nil {
		return nil, granted, err
	}
	if err := setJSON("scopes", scopes); err != nil {
		return nil, granted, err
	}
	if response.RefreshTokenExpiresIn > 0 {
		refreshExpiry := issuedAt.Add(time.Duration(response.RefreshTokenExpiresIn) * time.Second)
		if err := setJSON("refreshTokenExpiresAt", refreshExpiry.UnixMilli()); err != nil {
			return nil, granted, err
		}
	}
	encodedOAuth, err := json.Marshal(oauth)
	if err != nil {
		return nil, granted, fmt.Errorf("encode refreshed Claude OAuth document: %w", err)
	}
	document["claudeAiOauth"] = encodedOAuth
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, granted, fmt.Errorf("encode refreshed Claude credential: %w", err)
	}
	return append(encoded, '\n'), granted, nil
}

// MCP points Claude's ordinary CLI at the exact validated snapshot box.Run mounts. The ACP
// adapter gets its servers through ACPMCPServers instead and never receives these arguments.
func (claudeAgent) MCP(cfg *config.Config, _ string) (MCPConfig, error) {
	if cfg.MCPFile == "" {
		return MCPConfig{}, nil
	}
	return MCPConfig{
		CommandArgs:      []string{"--mcp-config", cfg.MCPInBox},
		NestedCommandEnv: []string{"COOP_CLAUDE_MCP_CONFIG=" + cfg.MCPInBox},
	}, nil
}

// ACPMCPServers is how claude gets MCP in an ACP session, and the only way it can: claude-agent-acp
// takes no flags, so the ordinary CLI's --mcp-config wiring never reaches it. Production ran that
// way — 706 tool calls from claude sessions with not one
// mcp.*, against 924 mcp.emisar.* from codex, which mounts a generated [mcp_servers.*] file — and
// what the model did instead was curl the API by hand and collect 401s.
func (claudeAgent) ACPMCPServers(_ MCPConfig, mcpFile string, lookupEnv func(string) (string, bool)) (mcp.SessionServers, error) {
	servers, omitted, err := mcp.ACPServers(mcpFile, lookupEnv)
	return mcp.SessionServers{Forwarded: servers, Omitted: omitted}, err
}

// ClaudeProjectKey is how Claude Code names a project's session dir: the absolute cwd with
// every non-alphanumeric character (not just "/") turned into a dash. coop must match it
// exactly to find the session file to resume.
func ClaudeProjectKey(ws string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, ws)
}

// EnsureDefaults pre-answers Claude Code's first-run prompts (theme, folder-trust, the
// bypass-permissions warning) and pins its bash OS-sandbox off — the box is itself the
// sandbox and ships no bubblewrap. Existing values are preserved; only missing flags
// are filled, and a file is rewritten only when something changes.
func (a claudeAgent) EnsureDefaults(cfg *config.Config, workdir string) error {
	dir, err := cfg.AgentSettingsDir(a.Name())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create Claude defaults directory %s: %w", dir, err)
	}
	// settings.json: a default theme (kept if already chosen), the flag that skips the
	// bypass warning, and the sandbox pinned off.
	settings := filepath.Join(dir, "settings.json")
	sm, _, err := readJSONDefaults(settings)
	if err != nil {
		return err
	}
	cj := filepath.Join(dir, ".claude.json")
	m, _, err := readJSONDefaults(cj)
	if err != nil {
		return err
	}

	if ensureClaudeSettingsDefaults(sm) {
		if err := writeJSONFile(settings, sm, 0o644); err != nil {
			return err
		}
	}
	// .claude.json: accept onboarding/bypass and trust the workdir, merged so the
	// account/onboarding state survives the disposable box.
	if ensureClaudeAccountDefaults(m, workdir) {
		if err := writeJSONFile(cj, m, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// RefreshDefaults fills the answers Claude drops from the native home's .claude.json as it runs, and
// the ones a new folder never had. Claude moves bypassPermissionsModeAccepted into its settings.json
// and deletes it here on its first start, and a fork is a new folder in the shared home of its
// project, so seeding only a new home left every later launch, and every new fork, facing the bypass
// warning or the trust prompt, both of which exit by default. It touches .claude.json alone: the
// settings.json the box reads can be the project's own (see HomeFallbacks). It writes only when
// something is missing.
func (a claudeAgent) RefreshDefaults(cfg *config.Config, workdir string) error {
	dir, err := cfg.AgentSettingsDir(a.Name())
	if err != nil {
		return err
	}
	cj := filepath.Join(dir, ".claude.json")
	m, _, err := readJSONDefaults(cj)
	if err != nil {
		return err
	}
	if !ensureClaudeAccountDefaults(m, workdir) {
		return nil
	}
	return writeJSONFile(cj, m, 0o600)
}

// ensureClaudeSettingsDefaults fills the settings.json answers: a default theme (kept if already
// chosen), the flag that skips the bypass warning, and the bash sandbox pinned off. It reports
// whether it added any.
func ensureClaudeSettingsDefaults(m map[string]any) bool {
	changed := false
	if _, ok := m["theme"]; !ok {
		m["theme"] = "dark"
		changed = true
	}
	if ensureTrue(m, "skipDangerousModePermissionPrompt") {
		changed = true
	}
	if ensureSandboxOff(m) {
		changed = true
	}
	return changed
}

// ensureClaudeAccountDefaults fills the .claude.json answers: onboarding done, the bypass warning
// accepted, and workdir trusted. It reports whether it added any.
func ensureClaudeAccountDefaults(m map[string]any, workdir string) bool {
	changed := ensureTrue(m, "hasCompletedOnboarding")
	if ensureTrue(m, "bypassPermissionsModeAccepted") {
		changed = true
	}
	if ensureWorkdirTrusted(m, workdir) {
		changed = true
	}
	return changed
}

// fillClaudeSettings adds the settings.json answers to a project's committed fallback copy, which the
// box reads in place of the home's own settings.json: without them the warning that file's absence of
// skipDangerousModePermissionPrompt leaves comes back at every launch. Every value the file sets stays.
// A file that is not a JSON object is returned as it was, for Claude to refuse in its own words.
func fillClaudeSettings(data []byte) []byte {
	m, _, err := parseJSONDefaults(data)
	if err != nil || !ensureClaudeSettingsDefaults(m) {
		return data
	}
	filled, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return data
	}
	return append(filled, '\n')
}

func (a claudeAgent) DefaultsPublication(cfg *config.Config) ([]ConfigPublication, error) {
	dir, err := cfg.AgentSettingsDir(a.Name())
	if err != nil {
		return nil, err
	}
	// settings.json may deliberately be overlaid by a project fallback; the
	// mutable native account/trust document is always the selected profile's.
	publication, err := snapshotJSONDefaults(filepath.Join(dir, ".claude.json"), cfg.HomeInBox+"/."+a.Name()+"/.claude.json")
	if err != nil {
		return nil, err
	}
	return []ConfigPublication{publication}, nil
}

// ensureSandboxOff pins Claude Code's bash OS-sandbox off in settings.json, filling
// only the missing keys so a user's explicit choice survives. Reports a change.
func ensureSandboxOff(m map[string]any) bool {
	sb, _ := m["sandbox"].(map[string]any)
	if sb == nil {
		sb = map[string]any{}
		m["sandbox"] = sb
	}
	changed := false
	if _, ok := sb["enabled"]; !ok {
		sb["enabled"] = false
		changed = true
	}
	if _, ok := sb["failIfUnavailable"]; !ok {
		sb["failIfUnavailable"] = false
		changed = true
	}
	return changed
}

// ensureWorkdirTrusted marks the box workdir as a trusted project in .claude.json.
func ensureWorkdirTrusted(m map[string]any, workdir string) bool {
	projects, _ := m["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
		m["projects"] = projects
	}
	wp, _ := projects[workdir].(map[string]any)
	if wp == nil {
		wp = map[string]any{}
		projects[workdir] = wp
	}
	if v, ok := wp["hasTrustDialogAccepted"].(bool); ok && v {
		return false
	}
	wp["hasTrustDialogAccepted"] = true
	return true
}

// ACPRateLimitSignals: claude-agent-acp tags a limit error with errorKind=rate_limit
// in the error data (both rate_limit and rateLimit spellings compact-match).
func (claudeAgent) ACPRateLimitSignals() []ACPSignal {
	return []ACPSignal{{Key: "errorKind", Value: "rate_limit"}}
}

// fastMode: Claude Code's fast mode, which claude-agent-acp exposes as its "fast" option and the
// CLI reads as the fastMode setting.
func (claudeAgent) fastMode() {}

// ACPSessionSettings keeps Claude's live session aligned with Coop's target. Model
// precedes effort because each model owns its available effort levels, and fast mode comes last:
// Fable 5.2 keeps only a fast mode turned on while it is the selected model (claude-agent-acp
// 0.110.1). The adapter offers "fast" only for a model that has it, so the setting is optional: for
// any other model the adapter refuses it ("Unknown config option: fast") and the run keeps standard
// speed instead of failing every prompt.
func (claudeAgent) ACPSessionSettings(target Target) []ACPSessionSetting {
	settings := []ACPSessionSetting{{Method: ACPSetConfigOption, ConfigID: "mode", Value: "bypassPermissions"}}
	if target.Model != "" {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "model", Value: target.Model, ResolvesAlias: true})
	}
	if target.Effort != "" {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "effort", Value: target.Effort})
	}
	if target.Fast {
		settings = append(settings, ACPSessionSetting{Method: ACPSetConfigOption, ConfigID: "fast", Value: "on", Optional: true})
	}
	return settings
}

// BoxEnv: point $CLAUDE_CONFIG_DIR at the mounted ~/.claude so account + onboarding
// state persists across disposable boxes (the default ~/.claude.json in $HOME would be
// lost every run, re-prompting login), and turn off the bubblewrap subprocess env scrub
// — the box ships no bubblewrap and is itself the isolation boundary.
//
// The rest are the managed-client controls, box-only and never written to a settings file:
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC stops auto-updates, telemetry, error reports, the
// release-notes fetch, feedback and availability checks (and with them feature-flag fetching);
// the update controls also refuse a manual `claude update`, because Coop qualifies the exact
// installed client and a self-update would run one nobody qualified. Read out of the locked
// 2.1.319 binary and code.claude.com/docs/en/env-vars: inference, the OAuth refresh and the
// claude.ai connectors — whose eligibility never consults the traffic mode — keep working.
func (a claudeAgent) BoxEnv(homeInBox string) []string {
	return append([]string{
		"CLAUDE_CONFIG_DIR=" + homeInBox + "/.claude",
		"CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=0",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}, a.UpdateControls().Env...)
}

func (claudeAgent) HomeFallbacks() []HomeFallback {
	return []HomeFallback{
		{Source: ".agent/claude/settings.json", Project: ".claude/settings.json", Target: ".claude/settings.json", Fill: fillClaudeSettings},
		{Source: ".agent/claude/hooks", Project: ".claude/hooks", Target: ".claude/hooks", Dir: true},
	}
}

// coop-consult / coop-delegate shell — the wrapper generators concatenate these per-agent
// arms (see internal/consult/wrapper.go, internal/preset/wrapper.go). They run against the
// wrapper's $prompt/$id/$model/$candidate_idfile and its run/new_id helpers.

const claudeNestedMCPArgs = `${COOP_CLAUDE_MCP_CONFIG:+--mcp-config "$COOP_CLAUDE_MCP_CONFIG"}`

// JSON result/usage shape captured from a native Claude consult on 2026-09-08.
// output_tokens already includes thinking; cache reads/writes are additional input.
const claudeConsultText = `claude_text() {
	jq -ers 'select(length==1) | .[0] | select(type=="object" and .type=="result" and .is_error!=true) | .result | select(type=="string" and test("[^[:space:]]"))'
}
claude_delegate_text() {
	jq --unbuffered -jr 'select(type=="object" and .type=="result")
		| (.result | select(type=="string")), "\n"'
}
claude_errors() {
	jq -r 'select(type=="object" and .type=="result" and .is_error==true) | .result | select(type=="string")'
}
`

const claudeConsultUsage = `select(length==1) | .[0]
		| select(type=="object" and .type=="result" and .is_error!=true)
		| select((.usage|type)=="object")
		| {input:(.usage.input_tokens // 0), fresh:(.usage.input_tokens // 0), output:(.usage.output_tokens // 0),
		   write:(.usage.cache_creation_input_tokens // 0), read:(.usage.cache_read_input_tokens // 0),
		   duration:.duration_ms, cost:.total_cost_usd}
		| select(.input|token) | select(.output|token) | select(.write|token) | select(.read|token)
		| if (.duration|token) then . else del(.duration) end
		| .input=(.input + .write + .read) | select(.input<=1000000000)
		| if (.cost|type=="number" and isfinite and .>=0) then . else del(.cost) end`

// claudeConsultCommand is the read-only consult of one session. claude 2.1.358 reads the prompt from
// stdin when -p has none; its help does not say so.
func claudeConsultCommand(session string) string {
	command := `claude_run claude ${claude_eval_web_tools:-} -p --permission-mode plan ` + session + ` --output-format json ${model:+--model "$model"} ${effort:+--effort "$effort"} ` + claudeNestedMCPArgs
	return consultPromptShell(command+` -- "$prompt"`, "peer_stdin=$prompt_file\n\t"+command)
}

func (claudeAgent) ConsultFresh() string {
	return "printf '%s' \"$id\" >\"$candidate_idfile\"\n" + claudeConsultCommand(`--session-id "$id"`)
}

func (claudeAgent) ConsultResume() string {
	return claudeConsultCommand(`--resume "$id"`)
}

func (claudeAgent) DelegateExec() string {
	return `claude ${claude_eval_web_tools:-} -p --dangerously-skip-permissions --output-format json ${model:+--model "$model"} ${effort:+--effort "$effort"} ` + claudeNestedMCPArgs + ` -- "$prompt"`
}

func (claudeAgent) UsagePrelude() string {
	return `claude_eval_web_tools=
if [ "${COOP_EVAL_DISABLE_WEB_TOOLS:-0}" = 1 ]; then
	claude_eval_web_tools='--disallowedTools WebSearch,WebFetch'
fi
` + claudeConsultText + consultPeerRowShell("claude", claudeConsultUsage)
}
func (a claudeAgent) ShellPrelude() string {
	return a.UsagePrelude() + consultCaptureShell("claude", "Claude")
}

const maxClaudePlainLimitBytes = 512

// claudePlainLimitProbe keeps only small, complete non-streaming stdout. Claude can print its
// model-credit denial there and exit nonzero, but ordinary assistant prose also uses stdout, so a
// truncated tail is unsafe: any overflow or extra text must invalidate the signal.
type claudePlainLimitProbe struct {
	mu       sync.Mutex
	buf      []byte
	overflow bool
}

func (p *claudePlainLimitProbe) Write(chunk []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.overflow || len(chunk) > maxClaudePlainLimitBytes-len(p.buf) {
		p.buf = nil
		p.overflow = true
		return len(chunk), nil
	}
	p.buf = append(p.buf, chunk...)
	return len(chunk), nil
}

func (p *claudePlainLimitProbe) Limited(code int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if code == 0 || p.overflow {
		return false
	}
	return ClaudeCreditLimitNotice(strings.TrimSpace(string(p.buf)))
}

// ClaudeCreditLimitNotice is the exact denial shared by plain and structured Claude output.
func ClaudeCreditLimitNotice(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if !strings.HasPrefix(lower, "you've reached your ") &&
		!strings.HasPrefix(lower, "you have reached your ") {
		return false
	}
	const action = "run /usage-credits to continue or switch models with /model"
	actionAt := strings.Index(lower, action)
	if actionAt < 0 {
		return false
	}
	prefix := strings.TrimSpace(lower[:actionAt])
	if !strings.HasSuffix(prefix, " limit.") || !CLIRateLimited(prefix) {
		return false
	}
	suffix := strings.TrimSpace(lower[actionAt+len(action):])
	return suffix == "" || suffix == "."
}

func (claudeAgent) PlainOutputProbe() PlainOutputProbe { return &claudePlainLimitProbe{} }

// OnePrompt is -p, --print: one prompt, then exit.
func (claudeAgent) OnePrompt(cmd []string) bool { return onePromptCommand(cmd, "-p", "--print") }
