package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/acpctl"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
)

func TestACPSameProviderPeerUsesSelectedAccount(t *testing.T) {
	for _, presetLaunch := range []bool{false, true} {
		t.Run(map[bool]string{false: "target", true: "preset"}[presetLaunch], func(t *testing.T) {
			cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()})
			signInCred(t, cfg, "claude", "personal")
			who := "claude:opus@personal"
			if presetLaunch {
				who = "audit"
				dir := filepath.Join(cfg.RepoOverride, ".agent", "presets", who)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead:\n  agent: [claude:opus@personal]\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				approveTestProjectAccounts(t, cfg, cfg.RepoOverride)
			}
			called := false
			a := &app{cfg: cfg, acpSupervise: func(_ []string, ctrl *acpctl.Control) (int, error) {
				called = true
				target, _, ok := ctrl.SpawnTarget()
				if !ok || target.Account() != "personal" {
					t.Fatalf("spawn = %v, %v", target, ok)
				}
				return 0, nil
			}}
			if code, err := a.cmdACP([]string{who, "--peer", "claude:haiku"}); code != 0 || err != nil || !called {
				t.Fatalf("named-account peer = (%d, %v), supervised=%v", code, err, called)
			}
			if cfg.ActiveProfile("claude") != "default" {
				t.Fatal("supervisor mutated default account selection")
			}
		})
	}
}

func TestLoopSameProviderPeerUsesSelectedAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "personal")
	if err := os.MkdirAll(filepath.Join(cfg.RepoOverride, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.RepoOverride, ".agent", "project.yaml"), []byte("peer_validation_sentinel: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}
	_, err := a.cmdLoop([]string{"claude:opus@personal", "--peer", "claude:haiku"})
	// A deterministic later prerequisite proves validation without detecting a host runtime.
	if err == nil || !strings.Contains(err.Error(), "peer_validation_sentinel") {
		t.Fatalf("named-account loop did not pass peer validation: %v", err)
	}
}

func TestSameProviderPeerChecksEveryLeadAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	signInCred(t, cfg, "claude", "personal")
	signInCred(t, cfg, "codex", "work")
	a := &app{cfg: cfg}
	leads := []agents.Target{{Provider: "claude", Accounts: []string{"personal"}}}
	if _, err := a.resolvePeersForLeads("coop loop", []string{"claude:haiku"}, leads); err != nil {
		t.Fatal(err)
	}
	leads = append(leads, agents.Target{Provider: "codex", Accounts: []string{"work"}})
	if _, err := a.resolvePeersForLeads("coop loop", []string{"claude:haiku"}, leads); err == nil {
		t.Fatal("cross-provider rung borrowed the other rung's Claude account")
	}
	if cfg.ActiveProfile("claude") != "default" || cfg.ActiveProfile("codex") != "default" {
		t.Fatal("peer validation mutated supervisor selections")
	}
}

func TestACPFilteredSameProviderPeerBindsLeadAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "personal")
	signInCred(t, cfg, "claude", "other")
	a := &app{cfg: cfg, acpPeers: []agents.Target{{Provider: "claude", Model: "haiku"}}}
	for _, account := range []string{"personal", "other"} {
		lead := agents.Target{Provider: "claude", Model: "opus", Accounts: []string{account}}
		targets, bindings, err := a.acpFilteredSpawnScope(lead, "")
		if err != nil || len(targets) != 2 || len(bindings) != 1 || bindings["claude"].Account != account {
			t.Fatalf("spawn account %s = (%v, %v, %v)", account, targets, bindings, err)
		}
		for _, target := range targets {
			if target.Account() != account {
				t.Fatalf("peer uses wrong account: %v", target)
			}
		}
		scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, lead, a.acpPeers, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range scope {
			if target.Provider == "claude" && target.Account() == "default" {
				t.Fatalf("admitted unsigned default: %v", scope)
			}
		}
	}
}

func TestACPNetworkScopeSkipsOptionalLeadMissingPeerAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "personal")
	signInCred(t, cfg, "codex", "work")
	a := &app{cfg: cfg}
	lead := agents.Target{Provider: "claude", Accounts: []string{"personal"}}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, lead, []agents.Target{{Provider: "claude"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range scope {
		if target.Provider == "codex" {
			t.Fatal("optional provider would require unsigned Claude peer default")
		}
	}
	signInCred(t, cfg, "claude", "default")
	scope, err = a.acpNetworkScope(t.Context(), cfg.RepoOverride, lead, []agents.Target{{Provider: "claude"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, target := range scope {
		found = found || target.Provider == "codex"
	}
	if !found {
		t.Fatal("complete optional provider closure was omitted")
	}
}

func TestACPNetworkScopeSkipsOptionalLeadWithIneligiblePeerAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	// Unlike a signed-in Grok account, a Grok API key cannot be used with filtered networking.
	if err := os.WriteFile(cfg.EnvFile(), []byte("XAI_API_KEY=unqualified-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signInCred(t, cfg, "codex", "default")
	signInCred(t, cfg, "grok", "portable")
	if !box.ProfileAuthed(cfg, "grok", "default") {
		t.Fatal("fixture lacks ordinary peer account")
	}
	if _, err := box.NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "grok", Accounts: []string{"default"}}, egress.ClientACP); err == nil {
		t.Fatal("fixture peer must be authenticated but network-ineligible")
	}
	a := &app{cfg: cfg}
	lead := agents.Target{Provider: "grok", Accounts: []string{"portable"}}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, lead, []agents.Target{{Provider: "grok"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range scope {
		if target.Provider == "codex" {
			t.Fatal("offered optional lead with ineligible peer account")
		}
	}
}

func TestACPFilteredPresetSpawnBindsSelectedAccounts(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	for _, provider := range []string{"claude", "codex"} {
		for _, account := range []string{"default", "work", "other"} {
			signInCred(t, cfg, provider, account)
		}
	}
	cfg.SetActiveProfile("codex", "work")
	dir := filepath.Join(cfg.RepoOverride, ".agent", "presets", "scoped")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: claude@work}\nroles:\n  same: {mode: consult, agent: claude:fast}\n  other: {mode: consult, agent: codex:review}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lead := agents.Target{Provider: "claude", Accounts: []string{"work"}}
	if _, _, err := (&app{cfg: cfg}).acpFilteredSpawnScope(lead, "scoped"); err == nil || !strings.Contains(err.Error(), "coop approve") {
		t.Fatalf("unapproved account: %v", err)
	}
	approveTestProjectAccounts(t, cfg, cfg.RepoOverride)
	for _, peerAccount := range []string{"", "work", "other"} {
		a := &app{cfg: cfg}
		if peerAccount != "" {
			a.acpPeers = []agents.Target{{Provider: "codex", Accounts: []string{peerAccount}}}
		}
		targets, bindings, err := a.acpFilteredSpawnScope(lead, "scoped")
		if peerAccount == "other" {
			if err == nil || targets != nil || bindings != nil {
				t.Fatalf("conflicting account scope: %v %v %v", targets, bindings, err)
			}
			continue
		}
		if err != nil || len(bindings) != 2 || bindings["claude"].Account != "work" || bindings["codex"].Account != "work" || bindings["claude"].Default != "default" || bindings["codex"].Default != "default" {
			t.Fatalf("preset binding: %v %v", bindings, err)
		}
		found := map[string]bool{}
		for _, target := range targets {
			found[target.Provider+"@"+target.Account()] = true
		}
		for _, name := range []string{"claude@work", "codex@work"} {
			if !found[name] {
				t.Fatalf("qualification closure omits %s: %v", name, targets)
			}
		}
	}
}

func TestACPFilteredPresetBindsAdditionalCodexAccounts(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	for _, account := range []string{"work", "personal"} {
		signInCred(t, cfg, "codex", account)
	}
	dir := filepath.Join(cfg.RepoOverride, ".agent", "presets", "scoped")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lead := agents.Target{Provider: "codex", Accounts: []string{"work"}}
	a := &app{cfg: cfg}
	for _, rungs := range []string{"personal, codex@work", "work, codex@personal"} {
		body := "lead: {agent: codex@work}\nroles:\n  other: {mode: consult, agent: [codex@" + rungs + "]}\n"
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(rungs, "personal") {
			if _, _, err := a.acpFilteredSpawnScope(lead, "scoped"); err == nil {
				t.Fatal("unapproved pins accepted")
			}
		}
		approveTestProjectAccounts(t, cfg, cfg.RepoOverride)
		_, bindings, err := a.acpFilteredSpawnScope(lead, "scoped")
		if err != nil {
			t.Fatal(err)
		}
		if b := bindings["codex"]; b.Account != "work" || len(b.Helpers) != 1 || b.Helpers[0] != "personal" {
			t.Fatalf("bindings: %+v", b)
		}
		p, err := preset.Load(cfg.RepoOverride, "", "scoped")
		if err != nil {
			t.Fatal(err)
		}
		child := cfg.Clone()
		raw, err := json.Marshal(bindings)
		if err != nil {
			t.Fatal(err)
		}
		got, err := applyACPAccountBindings(child, string(raw))
		if err != nil {
			t.Fatal(err)
		}
		spec := box.RunSpec{Agent: "codex", Preset: p}
		if err := validateACPAccountBindings(child, spec, got); err != nil {
			t.Fatal(err)
		}
		p.Roles[0].Targets[0].Accounts = []string{"new"}
		if err := validateACPAccountBindings(child, spec, got); err == nil {
			t.Fatal("changed pin accepted")
		}
	}
}
