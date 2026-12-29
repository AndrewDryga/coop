package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

// TestModelsCacheRoundTrip: a written cache reads back current, carrying both stamps; the
// synthetic "default" choice never reaches the ids; an empty write is a no-op that never clobbers
// a good cache.
func TestModelsCacheRoundTrip(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if _, ok := loadModelsCache(cfg, "claude"); ok {
		t.Fatal("a cold cache must not read as present")
	}
	want := []agents.Model{{ID: "default", Name: "Default (recommended)"}, {ID: "opus"}, {ID: "sonnet"}}
	if err := writeModelsCache(cfg, "claude", want); err != nil {
		t.Fatal(err)
	}
	got, ok := loadModelsCache(cfg, "claude")
	if !ok || len(got.Models) != 3 {
		t.Fatalf("warm cache = (%v, %v), want the three written models", got, ok)
	}
	if ids := got.ids(); len(ids) != 2 || ids[0] != "opus" || ids[1] != "sonnet" {
		t.Errorf("ids() = %v, want the synthetic default dropped", ids)
	}
	now := time.Now()
	if !got.current(now) || !got.usable(now) || got.due(now) {
		t.Errorf("a just-written cache should be current, usable and not due: %+v", got)
	}
	if got.AttemptedAt.IsZero() || got.AttemptError != "" {
		t.Errorf("a success should stamp the attempt and clear any failure: %+v", got)
	}
	// An empty fetch is a no-op — it must not wipe the good cache.
	if err := writeModelsCache(cfg, "claude", nil); err != nil {
		t.Fatal(err)
	}
	if got, ok := loadModelsCache(cfg, "claude"); !ok || len(got.Models) != 3 {
		t.Fatalf("empty write clobbered the cache: (%v, %v)", got, ok)
	}
}

// Codex's list comes from the pinned client in a box, never a host codex CLI, which may be missing
// or another version than the box runs. A host codex on PATH is not even run.
func TestCodexModelDiscoveryNeverUsesHostCLI(t *testing.T) {
	a := modelsApp(t)
	dir := t.TempDir()
	called := filepath.Join(dir, "host-called")
	script := "#!/bin/sh\nprintf called > '" + called + "'\nprintf '{\"models\":[{\"slug\":\"host-only\",\"visibility\":\"list\"}]}'\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	a.acpModels = func(provider string) ([]agents.Model, error) {
		if provider != "codex" {
			t.Fatalf("wrong provider: %s", provider)
		}
		return []agents.Model{{ID: "box-catalog"}}, nil
	}
	if cause, failed := a.refreshCatalog("codex", nil); failed || cause != "" {
		t.Fatalf("refresh: %q, %v", cause, failed)
	}
	if cache, _ := loadModelsCache(a.cfg, "codex"); len(cache.Models) != 1 || cache.Models[0].ID != "box-catalog" {
		t.Fatal(cache)
	}
	if _, err := os.Stat(called); !os.IsNotExist(err) {
		t.Fatal("host codex was invoked")
	}
}

func TestGrokModelDiscoveryNeverUsesHostLogin(t *testing.T) {
	a := modelsApp(t)
	dir := t.TempDir()
	called := filepath.Join(dir, "host-called")
	script := "#!/bin/sh\nprintf called > '" + called + "'\nprintf 'You are not authenticated.\\n'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "grok"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	a.cfg.SetActiveProfile("grok", "work")
	a.acpModels = func(provider string) ([]agents.Model, error) {
		if provider != "grok" || a.cfg.ActiveProfile(provider) != "work" {
			t.Fatalf("wrong account source: %s", provider)
		}
		return []agents.Model{{ID: "account-catalog"}}, nil
	}
	if cause, failed := a.refreshCatalog("grok", nil); failed || cause != "" {
		t.Fatalf("refresh: %q, %v", cause, failed)
	}
	cache, _ := loadModelsCache(a.cfg, "grok")
	if len(cache.Models) != 1 || cache.Models[0].ID != "account-catalog" {
		t.Fatal(cache)
	}
	a.acpModels = nil
	if _, _, err := a.fetchModelCatalog("grok"); modelFetchCause("grok", err) != "Sign in: coop login grok@work" {
		t.Fatalf("signed-out cause: %v", err)
	}
	if _, err := os.Stat(called); !os.IsNotExist(err) {
		t.Fatal("host Grok was invoked")
	}
	// The sign-in check asked no provider, so it leaves no failed attempt to wait out.
	before, _ := loadModelsCache(a.cfg, "grok")
	if cause, failed := a.refreshCatalog("grok", nil); !failed || cause != "Sign in: coop login grok@work" {
		t.Fatalf("signed-out refresh: %q, %v", cause, failed)
	}
	if after, _ := loadModelsCache(a.cfg, "grok"); !after.AttemptedAt.Equal(before.AttemptedAt) || after.AttemptError != "" {
		t.Fatalf("a refused sign-in check was saved as a failed fetch: %+v", after)
	}
}

// A default account that needs a new sign-in must not freeze the menu while another account works:
// the catalog is read with the next account runs fail over to, and the note names it beside the
// dead account's remedy. With every account dead the refresh is refused with that remedy, as before.
func TestModelCatalogFallsBackToAnotherSignedInAccount(t *testing.T) {
	cfg := freshConfig(t)
	writeAccount(t, cfg, "claude", "personal", claudeExpiredCredential)
	writeAccount(t, cfg, "claude", "personal_backup", claudeExpiredCredential)
	writeAccount(t, cfg, "claude", "work", claudeReadyCredential)
	setDefault(t, cfg, "claude", "personal")

	account, note, err := modelCatalogAccount(cfg, "claude")
	if err != nil || account != "work" {
		t.Fatalf("account = %q, %v; want the signed-in work account", account, err)
	}
	if want := "Reading Claude models with claude@work. Sign in again: coop login claude@personal"; note != want {
		t.Fatalf("note = %q, want %q", note, want)
	}

	// Every account dead: the real fetch is refused before any runtime, naming the default's login.
	cfg = freshConfig(t)
	writeAccount(t, cfg, "claude", "personal", claudeExpiredCredential)
	writeAccount(t, cfg, "claude", "work", claudeExpiredCredential)
	setDefault(t, cfg, "claude", "personal")
	if account, note, err := modelCatalogAccount(cfg, "claude"); err == nil || account != "" || note != "" {
		t.Fatalf("all dead: account = %q, note = %q, err = %v", account, note, err)
	}
	_, _, err = (&app{cfg: cfg}).fetchModelCatalog("claude")
	var refusal modelFetchError
	if !errors.As(err, &refusal) || !refusal.refused || refusal.cause != "Sign in again: coop login claude@personal" {
		t.Fatalf("all dead: %v", err)
	}
}

// An account's name may hold a space or a shell character, so every command printed for it quotes it.
func TestAccountCommandsQuoteTheName(t *testing.T) {
	cfg := freshConfig(t)
	writeAccount(t, cfg, "claude", "personal", claudeReadyCredential)
	writeAccount(t, cfg, "claude", "my work; id", claudeReadyCredential)
	setDefault(t, cfg, "claude", "personal")
	out := captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).profilePath("claude", "my work; id", nil); code != 0 || err != nil {
			t.Fatalf("coop credentials claude 'my work; id' = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"coop 'claude@my work; id'\n", "coop login 'claude@my work; id'\n",
		"coop credentials claude 'my work; id' default\n", "coop credentials claude 'my work; id' export\n", "coop credentials claude 'my work; id' rm\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestGrokMissingCatalogRetainsGoodCache(t *testing.T) {
	a := modelsApp(t)
	if err := writeModelsCache(a.cfg, "grok", []agents.Model{{ID: "last-good"}}); err != nil {
		t.Fatal(err)
	}
	a.acpModels = func(string) ([]agents.Model, error) {
		return parseACPModelResult("grok", json.RawMessage(`{"sessionId":"s","models":{"availableModels":[{"modelId":4}]}}`)), nil
	}
	if cause, failed := a.refreshCatalog("grok", nil); !failed || cause != "Grok returned no usable model catalog." {
		t.Fatalf("refresh: %q, %v", cause, failed)
	}
	cache, _ := loadModelsCache(a.cfg, "grok")
	if len(cache.Models) != 1 || cache.Models[0].ID != "last-good" || cache.AttemptError != "Grok returned no usable model catalog." {
		t.Fatal(cache)
	}
}

// TestModelsCacheAges: the three ages answer different questions — refresh-due at 24h, still
// presentable as last-known until the retention horizon, and never both.
func TestModelsCacheAges(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                          string
		age                           time.Duration
		current, usable, due, showsID bool
	}{
		{"fresh", time.Hour, true, true, false, true},
		{"past the refresh age", 30 * time.Hour, false, true, true, true},
		{"past retention", modelsCacheRetention + time.Hour, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := modelsApp(t)
			seedModelsCache(t, a.cfg, "claude", now.Add(-tc.age), time.Time{}, "", "cached-id")
			mc, _ := loadModelsCache(a.cfg, "claude")
			if mc.current(now) != tc.current || mc.usable(now) != tc.usable || mc.due(now) != tc.due {
				t.Errorf("current/usable/due = %v/%v/%v, want %v/%v/%v",
					mc.current(now), mc.usable(now), mc.due(now), tc.current, tc.usable, tc.due)
			}
			out := captureStdout(t, func() { _, _ = a.cmdModels([]string{"claude"}) })
			if strings.Contains(out, "cached-id") != tc.showsID {
				t.Errorf("cached id shown = %v, want %v:\n%s", !tc.showsID, tc.showsID, out)
			}
		})
	}
}

// seedModelsCache writes agent's cache file with exactly the stamps a test needs — the only way to
// reach an age or a recorded failure without waiting for one.
func seedModelsCache(t *testing.T, cfg *config.Config, agent string, fetched, attempted time.Time, attemptErr string, ids ...string) {
	t.Helper()
	mc := modelsCache{FetchedAt: fetched, AttemptedAt: attempted, AttemptError: attemptErr}
	for _, id := range ids {
		mc.Models = append(mc.Models, agents.Model{ID: id})
	}
	b, err := json.Marshal(mc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.ConfigDir, agent), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsCachePath(cfg, agent), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestACPModelHandshake proves a probe without bootstrap sends initialize + session/new, refuses an
// adapter-to-client request instead of deadlocking, and preserves each provider's raw result for
// the existing parser.
func TestACPModelHandshake(t *testing.T) {
	cases := []struct {
		agent  string
		result string
		want   string
	}{
		{
			agent: "claude",
			result: `{"sessionId":"c1","configOptions":[{"id":"model","options":[` +
				`{"value":"opus[1m]","name":"Opus"}]}]}`,
			want: "opus[1m]",
		},
		{
			agent:  "antigravity",
			result: `{"sessionId":"a1","models":{"availableModels":[{"modelId":"gemini-3.8-flash-high","name":"Gemini 3.8 Flash (High)"}]}}`,
			want:   "gemini-3.8-flash", // the family a target pairs with an effort
		},
		{
			agent:  "grok",
			result: `{"sessionId":"x1","models":{"availableModels":[{"modelId":"grok-live","name":"Live"}]}}`,
			want:   "grok-live",
		},
	}
	for _, tc := range cases {
		t.Run(tc.agent, func(t *testing.T) {
			child, adapterDone := fakeACPModelChild(json.RawMessage(tc.result))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			result, err := acpModelHandshake(ctx, child, "/repo", agents.ModelCatalogSpec{})
			cancel()
			if err != nil {
				child.Stop()
				t.Fatal(err)
			}
			if err := <-adapterDone; err != nil {
				child.Stop()
				t.Fatal(err)
			}
			child.Stop()
			models := parseACPModelResult(tc.agent, result)
			if len(models) != 1 || models[0].ID != tc.want {
				t.Fatalf("%s models = %v, want %q", tc.agent, models, tc.want)
			}
		})
	}
}

func TestACPModelHandshakeTimeout(t *testing.T) {
	toAdapterR, toAdapterW := io.Pipe()
	fromAdapterR, fromAdapterW := io.Pipe()
	child := &acpproxy.Child{
		In:  toAdapterW,
		Out: fromAdapterR,
		Stop: func() {
			_ = toAdapterR.Close()
			_ = toAdapterW.Close()
			_ = fromAdapterR.Close()
			_ = fromAdapterW.Close()
		},
	}
	go func() {
		var req map[string]any
		_ = json.NewDecoder(toAdapterR).Decode(&req) // consume initialize, then deliberately hang
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err := acpModelHandshake(ctx, child, "/repo", agents.ModelCatalogSpec{})
	cancel()
	child.Stop()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung adapter error = %v, want context deadline", err)
	}
}

func fakeACPModelChild(sessionResult json.RawMessage) (*acpproxy.Child, <-chan error) {
	toAdapterR, toAdapterW := io.Pipe()
	fromAdapterR, fromAdapterW := io.Pipe()
	var stopOnce sync.Once
	child := &acpproxy.Child{
		In:  toAdapterW,
		Out: fromAdapterR,
		Stop: func() {
			stopOnce.Do(func() {
				_ = toAdapterR.Close()
				_ = toAdapterW.Close()
				_ = fromAdapterR.Close()
				_ = fromAdapterW.Close()
			})
		},
	}
	done := make(chan error, 1)
	go func() {
		dec := json.NewDecoder(toAdapterR)
		enc := json.NewEncoder(fromAdapterW)
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := dec.Decode(&req); err != nil || req.ID != 1 || req.Method != "initialize" {
			done <- fmt.Errorf("initialize request = %+v, err=%v", req, err)
			return
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}}); err != nil {
			done <- err
			return
		}
		if err := dec.Decode(&req); err != nil || req.ID != 2 || req.Method != "session/new" || req.Params["cwd"] != "/repo" {
			done <- fmt.Errorf("session/new request = %+v, err=%v", req, err)
			return
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "fs-1", "method": "fs/read_text_file", "params": map[string]any{}}); err != nil {
			done <- err
			return
		}
		var refusal struct {
			ID    string `json:"id"`
			Error struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := dec.Decode(&refusal); err != nil || refusal.ID != "fs-1" || refusal.Error.Code != -32601 {
			done <- fmt.Errorf("client-request refusal = %+v, err=%v", refusal, err)
			return
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "result": sessionResult}); err != nil {
			done <- err
			return
		}
		done <- nil
	}()
	return child, done
}

// TestRefreshModelsUsesACPFetcher locks the command boundary: --refresh invokes the boxed fetcher
// for account-scoped providers and writes its result; failure preserves a prior cache;
// fresh caches avoid discovery without --refresh.
func TestRefreshModelsUsesACPFetcher(t *testing.T) {
	for _, agent := range []string{"antigravity", "claude", "grok"} {
		t.Run(agent+" success", func(t *testing.T) {
			a := modelsApp(t)
			calls := 0
			a.acpModels = func(got string) ([]agents.Model, error) {
				calls++
				if got != agent {
					t.Fatalf("fetch agent = %q, want %q", got, agent)
				}
				return []agents.Model{{ID: agent + "-live", Name: "Live"}}, nil
			}
			if code, err := a.cmdModels([]string{agent, "--refresh"}); code != 0 || err != nil {
				t.Fatalf("cmdModels = (%d, %v)", code, err)
			}
			if calls != 1 {
				t.Fatalf("ACP fetch calls = %d, want 1", calls)
			}
			mc, ok := loadModelsCache(a.cfg, agent)
			if !ok || len(mc.Models) != 1 || mc.Models[0].ID != agent+"-live" {
				t.Fatalf("cache = (%+v, %v)", mc, ok)
			}
		})
	}

	t.Run("failure preserves cache", func(t *testing.T) {
		a := modelsApp(t)
		if err := writeModelsCache(a.cfg, "claude", []agents.Model{{ID: "still-good"}}); err != nil {
			t.Fatal(err)
		}
		a.acpModels = func(string) ([]agents.Model, error) { return nil, errors.New("box down") }
		out := captureStdout(t, func() { _, _ = a.cmdModels([]string{"claude", "--refresh"}) })
		if !strings.Contains(out, "still-good") || !strings.Contains(out, "Could not refresh") {
			t.Fatalf("failed refresh did not preserve/describe the cache:\n%s", out)
		}
	})

}

// TestModelsRefreshesOnlyWhatIsDue is the upkeep contract of the plain menu: a catalog inside the
// refresh age costs no fetch, an older one is refetched silently, and a failure inside the retry
// window is not paid for twice — while --refresh ignores both.
func TestModelsRefreshesOnlyWhatIsDue(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name              string
		fetched, attempts time.Time
		args              []string
		wantCalls         int
	}{
		{"fresh costs no fetch", now.Add(-time.Hour), time.Time{}, []string{"claude"}, 0},
		{"stale is refetched", now.Add(-30 * time.Hour), time.Time{}, []string{"claude"}, 1},
		{"a recent failure backs off", now.Add(-30 * time.Hour), now.Add(-time.Minute), []string{"claude"}, 0},
		{"--refresh ignores freshness", now.Add(-time.Hour), time.Time{}, []string{"claude", "--refresh"}, 1},
		{"--refresh ignores the backoff", now.Add(-30 * time.Hour), now.Add(-time.Minute), []string{"claude", "--refresh"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := modelsApp(t)
			seedModelsCache(t, a.cfg, "claude", tc.fetched, tc.attempts, "provider was down", "cached-id")
			calls := 0
			a.acpModels = func(string) ([]agents.Model, error) {
				calls++
				return []agents.Model{{ID: "refetched-id"}}, nil
			}
			out := captureStdout(t, func() {
				if code, err := a.cmdModels(tc.args); code != 0 || err != nil {
					t.Fatalf("cmdModels = (%d, %v)", code, err)
				}
			})
			if calls != tc.wantCalls {
				t.Errorf("provider fetches = %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantCalls > 0 {
				// A successful refresh shows the new ids and says nothing about having done it.
				if !strings.Contains(out, "refetched-id") || strings.Contains(out, "⚠") {
					t.Errorf("a successful refresh should be silent and current:\n%s", out)
				}
			}
		})
	}
}

// TestModelsBacksOffWithTheRecordedCause: inside the retry window the menu still explains itself —
// last-known ids, one warning on that agent, naming the cause the failed attempt recorded.
func TestModelsBacksOffWithTheRecordedCause(t *testing.T) {
	a := modelsApp(t)
	seedModelsCache(t, a.cfg, "claude", time.Now().Add(-50*time.Hour), time.Now().Add(-time.Minute),
		"Docker is not running", "cached-id")
	a.acpModels = func(string) ([]agents.Model, error) { t.Fatal("backed-off agent was refetched"); return nil, nil }
	out := captureStdout(t, func() { _, _ = a.cmdModels([]string{"claude"}) })
	want := "  ⚠ Could not refresh. Showing the list saved 2 days ago\n\n      Docker is not running\n"
	if !strings.Contains(out, want) || !strings.Contains(out, "cached-id") {
		t.Errorf("menu missing %q with its last-known ids:\n%s", want, out)
	}
}

// TestModelsFailureWarnsOnlyTheAffectedAgent: one provider's refresh failing keeps the command
// useful — its own last-known list under one honest warning — and leaves every other agent alone.
func TestModelsFailureWarnsOnlyTheAffectedAgent(t *testing.T) {
	a := modelsApp(t)
	seedModelsCache(t, a.cfg, "claude", time.Now().Add(-30*time.Hour), time.Time{}, "", "still-good")
	seedModelsCache(t, a.cfg, "antigravity", time.Now().Add(-time.Hour), time.Time{}, "", "antigravity-fresh-id")
	a.acpModels = func(agent string) ([]agents.Model, error) {
		return nil, errors.New("box down")
	}
	out := captureStdout(t, func() { _, _ = a.cmdModels(nil) })
	if !strings.Contains(out, "still-good") {
		t.Errorf("a failed refresh must keep the last-known list:\n%s", out)
	}
	if n := strings.Count(out, "⚠"); n != 3 { // claude (last-known) + codex and grok (no catalog: the box is down)
		t.Errorf("warnings = %d, want one per affected agent:\n%s", n, out)
	}
	antigravity := out[strings.Index(out, "Antigravity"):]
	if strings.Contains(antigravity[:strings.Index(antigravity, "Claude")], "⚠") {
		t.Errorf("a fresh agent must not be turned into a warning:\n%s", out)
	}
	// The failure is recorded so the next read backs off instead of paying the same timeout.
	mc, _ := loadModelsCache(a.cfg, "claude")
	if mc.AttemptedAt.IsZero() || mc.due(time.Now()) {
		t.Errorf("a failed attempt should be stamped and back off: %+v", mc)
	}
	if len(mc.ids()) != 1 || mc.ids()[0] != "still-good" {
		t.Errorf("a failed attempt must not disturb the models it holds: %+v", mc)
	}
}

// TestRefreshFallsBackToExamples: a forced refresh whose catalog probe fails writes no catalog, so the
// block shows the bundled examples under one warning that names the real cause — never an error,
// never a blank menu.
func TestRefreshFallsBackToExamples(t *testing.T) {
	a := modelsApp(t)
	a.acpModels = func(string) ([]agents.Model, error) { return nil, context.DeadlineExceeded }
	out := captureStdout(t, func() {
		if code, err := a.cmdModels([]string{"codex", "--refresh"}); code != 0 || err != nil {
			t.Fatalf("cmdModels --refresh = (%d, %v), want a clean (0, nil)", code, err)
		}
	})
	if mc, _ := loadModelsCache(a.cfg, "codex"); len(mc.Models) != 0 {
		t.Error("a failed refresh must not write a catalog")
	}
	want := "  ⚠ Could not refresh. Showing example models\n\n      The model request timed out.\n"
	if !strings.Contains(out, "gpt-6.1-sol") || !strings.Contains(out, "gpt-5.5") ||
		!strings.Contains(out, want) {
		t.Errorf("after a failed refresh the codex block should show examples and %q:\n%s", want, out)
	}
	for _, removed := range []string{"gpt-5-codex", "gpt-5 ·", "o4-mini"} {
		if strings.Contains(out, removed) {
			t.Errorf("failed-refresh fallback still advertises removed model %q:\n%s", removed, out)
		}
	}
}

// writeModelsCache records a successful fetch read with the agent's default account.
func writeModelsCache(cfg *config.Config, agent string, models []agents.Model) error {
	return writeModelsCacheFrom(cfg, agent, cfg.DefaultProfileOf(agent), models)
}

func TestCodexLastKnownChoiceSurvivesOfflineLaunch(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	a := &app{cfg: cfg}
	ag, _ := agents.Get("codex")
	const custom = "coop-account-only"
	seedModelsCache(t, cfg, "codex", time.Now().Add(-48*time.Hour), time.Now(), "offline", custom)
	if ids, cached := a.agentModels("codex", ag); !cached || len(ids) != 1 || ids[0] != custom {
		t.Fatalf("offline choices %v cached=%v", ids, cached)
	}
}
