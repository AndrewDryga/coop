package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
)

// Native credentials use guard-only routing. Startup must retain each available concrete
// provider/account closure without handing the workload direct provider grants.
func TestACPNetworkScopeCarriesNativeClientClosureWithoutDirectGrants(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lead   string
		peers  []agents.Target
		preset *preset.Preset
	}{
		{name: "unrelated signed-in providers"},
		{name: "native Antigravity lead", lead: "antigravity"},
		{name: "native Antigravity peer", peers: []agents.Target{{Provider: "antigravity"}}},
		{name: "entire selected ladder", preset: &preset.Preset{LeadTargets: []agents.Target{{Provider: "codex"}, {Provider: "antigravity"}}}},
		{name: "entire selected role", preset: &preset.Preset{LeadTargets: []agents.Target{{Provider: "codex"}}, Roles: []preset.Role{{Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "antigravity"}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
			for _, provider := range agents.Names() {
				signInCred(t, cfg, provider, "default")
			}
			a := &app{cfg: cfg}
			lead := tc.lead
			if lead == "" {
				lead = "codex"
			}
			scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, agents.Target{Provider: lead}, tc.peers, tc.preset)
			if err != nil {
				t.Fatal(err)
			}
			var identities []string
			for _, target := range scope {
				if !slices.Contains(identities, target.String()) {
					identities = append(identities, target.String())
				}
			}
			slices.Sort(identities)
			if !slices.Equal(identities, []string{"antigravity@default", "claude@default", "codex@default", "grok@default"}) {
				t.Fatalf("native ACP scope = %v, want every available concrete default", identities)
			}
			bundles, err := box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{
				Agent: lead, Homes: true, Peers: scope, Preset: tc.preset, NetworkClient: egress.ClientACP,
			})
			if err != nil || len(bundles) != 0 {
				t.Fatalf("supported ACP startup blocked by optional providers: %v, %v", bundles, err)
			}
		})
	}
}

// An editor session saves its scope for its whole life, so an account another box is renewing
// while the session starts must be waited for, not dropped as unqualified: picking it later would
// fail until the editor reconnects.
func TestACPNetworkScopeWaitsForABusyAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "default")
	signInCred(t, cfg, "claude", "work")
	lock, err := os.OpenFile(filepath.Join(cfg.ConfigDir, "claude", "credentials", "work", ".authority.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	// Longer than the old one-second reads of this account (three of them) put together.
	held := time.AfterFunc(5*time.Second, func() { _ = lock.Close() })
	defer held.Stop()
	a := &app{cfg: cfg}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, agents.Target{Provider: "codex"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(scope, func(target agents.Target) bool {
		return target.Provider == "claude" && target.Account() == "work"
	}) {
		t.Fatalf("an account another process was renewing was left out of the session: %v", scope)
	}
}

// A key and a sign-in of one provider need opposite grants, and one policy serves every box a
// filtered session may start, so the session offers a provider's accounts of one kind: that of the
// account it names, or else of its active one. Its policy then brokers the key or grants the
// sign-in's API, and switching accounts never meets a denial mid-session.
func TestACPNetworkScopeOffersBothNativeCredentialFamilies(t *testing.T) {
	for provider, keyEnv := range map[string]string{"claude": "ANTHROPIC_API_KEY", "antigravity": "GEMINI_API_KEY"} {
		t.Run(provider, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
			if err := os.WriteFile(cfg.EnvFile(), []byte(keyEnv+"=fixture-key\n"), 0600); err != nil {
				t.Fatal(err)
			}
			signInCred(t, cfg, provider, "work")
			a := &app{cfg: cfg}
			for _, initial := range []agents.Target{{Provider: provider}, {Provider: provider, Accounts: []string{"work"}}} {
				scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, initial, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				var accounts []string
				for _, target := range scope {
					if target.Provider != provider {
						continue
					}
					if !slices.Contains(accounts, target.Account()) {
						accounts = append(accounts, target.Account())
					}
					bundle, err := box.NetworkTargetBundle(t.Context(), cfg, target, egress.ClientACP)
					if err != nil || bundle.Backend != "native-broker" || len(bundle.Core) != 0 {
						t.Fatal("account lost guard-only native routing", err)
					}
				}
				slices.Sort(accounts)
				if !slices.Equal(accounts, []string{"default", "work"}) {
					t.Fatal("ACP credential family switch omitted account", accounts)
				}
				bundles, err := box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{Agent: provider, Homes: true, Peers: scope, NetworkClient: egress.ClientACP})
				if err != nil || len(bundles) != 0 {
					t.Fatal("native accounts got direct workload grants", err)
				}
			}
		})
	}
}

func TestACPNetworkScopePreservesPresetRoleAccountIdentity(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "codex", "default")
	signInCred(t, cfg, "antigravity", "portable")
	// The role's account holds a sign-in no filtered box can carry: it needs a new one.
	signInDeadCred(t, cfg, "antigravity", "default")
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "codex"}}, Roles: []preset.Role{{
		Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "antigravity"}},
	}}}
	a := &app{cfg: cfg}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, agents.Target{Provider: "codex"}, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	var sawDefault bool
	for _, target := range scope {
		sawDefault = sawDefault || target.Provider == "antigravity" && target.Account() == "default"
	}
	if !sawDefault {
		t.Fatalf("preset's concrete OAuth role account was collapsed into a sibling: %v", scope)
	}
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{
		Agent: "codex", Homes: true, Peers: scope, Preset: p, NetworkClient: egress.ClientACP,
	}); err == nil || !strings.Contains(err.Error(), "coop login antigravity@default") {
		t.Fatal("portable Antigravity sibling qualified the preset's role account", err)
	}
	// The inner child revalidates this actual scope without the admission-only peers too.
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{
		Agent: "codex", Homes: true, Preset: p, NetworkClient: egress.ClientACP,
	}); err == nil || !strings.Contains(err.Error(), "coop login antigravity@default") {
		t.Fatal("filtered inner launch accepted the preset's role account", err)
	}
}

func TestACPNetworkScopeKeepsResumeForSupervisor(t *testing.T) {
	state := acpctl.ResumeState{
		Proxy: acpproxy.Snapshot{Initialize: []byte(`{"method":"initialize"}`)},
		Ctrl:  acpctl.Snapshot{Lead: "antigravity", Target: agents.Target{Provider: "antigravity"}},
	}
	path, err := acpctl.WriteResumeState(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	t.Setenv("COOP_ACP_RESUME_STATE", path)
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "codex", "default")
	a := &app{cfg: cfg}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, agents.Target{Provider: "codex"}, nil, nil)
	if err != nil || a.acpResume == nil || a.acpResume.Ctrl.Lead != "antigravity" {
		t.Fatalf("admission consumed the supervisor's resume state: %v, %v", a.acpResume, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("resume handoff was not consumed exactly once: %v", err)
	}
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{Agent: "codex", Homes: true, Peers: scope, NetworkClient: egress.ClientACP}); err == nil {
		t.Fatal("open Antigravity resume could be restored into an incompatible filtered session")
	}
}

func TestACPNetworkScopeIncludesOptionalPresetClosure(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "codex", "default")
	for name, body := range map[string]string{
		"supported":   "lead:\n  agent: [codex, claude]\n",
		"unsupported": "lead:\n  agent: [codex, antigravity]\n",
	} {
		dir := filepath.Join(cfg.RepoOverride, ".agent", "presets", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: cfg}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, agents.Target{Provider: "codex"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	providers := map[string]bool{}
	for _, target := range scope {
		providers[target.Provider] = true
	}
	if !providers["codex"] || providers["claude"] || providers["antigravity"] {
		t.Fatalf("optional presets did not contribute whole supported closures: %v", providers)
	}
}

// Open and filtered boxes both publish the serve ports (a filtered one on its gateway), so the editor
// announces them at the host ports box.Run binds. A box with networking off publishes nothing, and an
// announcement would send the user to a link that can never answer.
func TestEditorServePortsFollowTheNetworkMode(t *testing.T) {
	const repo = "/work/emisar"
	want := []acpctl.ServePort{{Box: 4000, Host: project.HostPort(repo, 4000)}, {Box: 9091, Host: project.HostPort(repo, 9091)}}
	for _, mode := range []egress.Mode{egress.Open, egress.Filtered} {
		if got := editorServePorts(mode, repo, []int{4000, 9091}); !slices.Equal(got, want) {
			t.Errorf("%s: announced %v, want %v", mode, got, want)
		}
	}
	if got := editorServePorts(egress.None, repo, []int{4000, 9091}); got != nil {
		t.Errorf("networking off must announce nothing, got %v", got)
	}
	if got := editorServePorts(egress.Open, repo, nil); got != nil {
		t.Errorf("a project without serve ports must announce nothing, got %v", got)
	}
}

func TestHelperServerApprovalAndACPBinding(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	lead := agents.Target{Provider: "claude", Accounts: []string{"default"}}
	p := &preset.Preset{Name: "team", Dir: filepath.Join(cfg.RepoOverride, preset.Dir, "team"), LeadTargets: []agents.Target{lead},
		Roles: []preset.Role{{Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex", Model: "coder", Accounts: []string{"lab"}}}}}}
	pins := box.PresetAccounts(cfg, cfg.RepoOverride, p)
	if len(pins) != 1 || pins[0].Account != "lab" || checkPresetAccounts(cfg, cfg.RepoOverride, p) == nil {
		t.Fatalf("unchecked role-only account selection: %v", pins)
	}
	a := &app{cfg: cfg}
	scope := a.acpPresetNetworkTargets(p)
	if !slices.ContainsFunc(scope, func(t agents.Target) bool { return t.Provider == "codex" && t.Account() == "lab" }) {
		t.Fatalf("missing helper: %v", scope)
	}
	spec := box.RunSpec{Agent: "claude", Preset: p}
	bindings := map[string]acpAccountBinding{"claude": {Account: cfg.ActiveProfile("claude"), Default: cfg.DefaultProfileOf("claude")}, "codex": {Account: "lab", Default: cfg.DefaultProfileOf("codex")}}
	cfg.SetActiveProfile("codex", "lab")
	if err := validateACPAccountBindings(cfg, spec, bindings); err != nil {
		t.Fatal(err)
	}
	p.Roles[0].Targets[0].Accounts = []string{"different"}
	if err := validateACPAccountBindings(cfg, spec, bindings); err == nil {
		t.Fatal("accepted a different helper after approval")
	}
}

func TestHelperServerAdmissionWithAnOrdinarySibling(t *testing.T) {
	cfg := serverConfig(t)
	cfg.RepoOverride = t.TempDir()
	signInCred(t, cfg, "claude", "default")
	signInCred(t, cfg, "codex", "default")
	file, err := agents.CodexBackendCredential(agents.CodexOpenRouter, "", "fixture", map[string]string{"coder": "org/coder:8b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := box.SaveBackendAccount(t.Context(), cfg, "codex", "openrouter", map[string][]byte{"auth.json": file}); err != nil {
		t.Fatal(err)
	}
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{{Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex", Accounts: []string{"openrouter"}, Model: "coder"}}}}}
	a := &app{cfg: cfg}
	scope, err := a.acpNetworkScope(t.Context(), cfg.RepoOverride, p.Lead(), nil, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"openrouter", "default"} {
		if !slices.ContainsFunc(scope, func(target agents.Target) bool { return target.Provider == "codex" && target.Account() == account }) {
			t.Fatalf("missing account %s in %v", account, scope)
		}
	}
	_, err = box.NetworkProviderBundles(t.Context(), cfg, box.RunSpec{Homes: true, Agent: "claude", NetworkAdmission: true, NetworkClient: egress.ClientACP, Peers: scope, Preset: p})
	if err != nil {
		t.Fatal(err)
	}
}
