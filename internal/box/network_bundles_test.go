package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/preset"
)

// Core dependencies follow the credential scope this run actually mounts, not
// every installed provider. A raw run mounts none and therefore gets none.
func TestNetworkProviderBundlesFollowTheMountedCredentialScope(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "filtered"}
	seedCanonicalFixture(t, cfg, "claude", "default")
	seedCanonicalFixture(t, cfg, "codex", "default")
	for _, client := range []egress.Client{egress.ClientCLI, egress.ClientACP} {
		for _, peers := range [][]agents.Target{nil, {{Provider: "codex"}}} {
			spec := RunSpec{Repo: t.TempDir(), Agent: "claude", Homes: true, Peers: peers, NetworkClient: client}
			bundles, err := NetworkProviderBundles(t.Context(), cfg, spec)
			if err != nil || len(bundles) != 0 {
				t.Fatal("protected origins entered workload policy", bundles, err)
			}
			protected, err := brokeredProviders(t.Context(), cfg, spec)
			if err != nil || len(protected) != 1+len(peers) || !protected["claude"] || len(peers) > 0 && !protected["codex"] {
				t.Fatal("guard scope lost", protected, err)
			}
			bundle, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "claude"}, client)
			if err != nil || bundle.Client != client || bundle.Backend != "native-broker" || len(bundle.Core) != 0 {
				t.Fatal("native descriptor incorrect", bundle, err)
			}
		}
	}
	for _, spec := range []RunSpec{{Repo: t.TempDir()}, {Agent: "claude"}} {
		if bundles, err := NetworkProviderBundles(t.Context(), cfg, spec); err != nil || len(bundles) != 0 {
			t.Fatal("raw/homes-off derived endpoints", bundles, err)
		}
	}
	if _, err := NetworkProviderBundles(t.Context(), cfg, RunSpec{Agent: "claude", Homes: true, Peers: []agents.Target{{Provider: "antigravity"}}}); err == nil {
		t.Fatal("missing peer account admitted")
	}
}

func TestNetworkProviderBundlesRefusesMissingRequiredPresetRole(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), Egress: "filtered"}
	seedCanonicalFixture(t, cfg, "codex", "default")
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "codex"}}, Roles: []preset.Role{{
		Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "antigravity"}},
	}}}
	if _, err := NetworkProviderBundles(t.Context(), cfg, RunSpec{
		Agent: "codex", Homes: true, Preset: p, NetworkClient: egress.ClientACP,
	}); err == nil || !strings.Contains(err.Error(), "Antigravity CLI needs you to sign in") {
		t.Fatal("missing required role was silently removed from network validation", err)
	}
}

func TestNetworkProviderBundlesAllowLoginWithoutAnExistingCredential(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	bundles, err := NetworkProviderBundles(t.Context(), cfg, RunSpec{Agent: "grok", Homes: true, Login: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(bundles) != 1 || bundles[0].Provider != "grok" || bundles[0].AuthMode != "access-file" {
		t.Fatalf("Grok login bundle = %+v", bundles)
	}
	// A key already in the env file is not the login's credential: the sign-in box gets none of it,
	// so its provider's sign-in endpoints stay granted rather than left to a broker it never runs.
	if err := os.WriteFile(cfg.EnvFile(), []byte("ANTHROPIC_API_KEY=env-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bundles, err = NetworkProviderBundles(t.Context(), cfg, RunSpec{Agent: "claude", Homes: true, Login: true})
	if err != nil || len(bundles) != 1 || bundles[0].Provider != "claude" {
		t.Fatalf("Claude login beside an env key = %+v, %v; want its sign-in endpoints granted", bundles, err)
	}
}

// A renewal holds an account's lock across its provider exchange. A filtered launch that starts
// meanwhile waits for it, as the launch itself does, instead of failing after a second; its own
// cancellation still stops the wait.
func TestNetworkTargetBundleWaitsForABusyAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	seedCanonicalFixture(t, cfg, "claude", "default")
	target := agents.Target{Provider: "claude", Accounts: []string{"default"}}
	release := holdAccountLock(t, cfg, "claude", "default")
	held := time.AfterFunc(2*time.Second, release)
	defer held.Stop()
	defer release()
	started := time.Now()
	bundle, err := NetworkTargetBundle(t.Context(), cfg, target, egress.ClientCLI)
	if err != nil || bundle.Backend != "native-broker" {
		t.Fatalf("a launch while another process renews = %+v, %v; want the bundle once the lock is free", bundle, err)
	}
	if time.Since(started) < 2*time.Second {
		t.Fatal("the bundle was read without waiting for the account's lock")
	}

	release = holdAccountLock(t, cfg, "claude", "default")
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	stop := time.AfterFunc(100*time.Millisecond, cancel)
	defer stop.Stop()
	if _, err := NetworkTargetBundle(ctx, cfg, target, egress.ClientCLI); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled launch waiting on a busy account = %v, want the cancellation", err)
	}
}

// A portable key qualifies exactly one authentication family, for the CLI and — through the
// broker, which keeps the key outside the box — for ACP sessions alike.
func TestNetworkTargetBundleBindsAuthenticationAndOffersAPIKeysToACP(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	seedAPIKeyAccount(t, cfg, "antigravity", "key", "portable-key")
	key := agents.Target{Provider: "antigravity", Accounts: []string{"key"}}
	bundle, err := NetworkTargetBundle(t.Context(), cfg, key, egress.ClientCLI)
	if err != nil || bundle.Backend != "native-broker" || bundle.AuthMode != "gemini-api-key" || len(bundle.Core) != 0 {
		t.Fatalf("portable Antigravity key was not qualified exactly: %+v, %v", bundle, err)
	}
	if acp, err := NetworkTargetBundle(t.Context(), cfg, key, egress.ClientACP); err != nil || acp.AuthMode != "gemini-api-key" {
		t.Fatalf("Antigravity API key was not offered to ACP: %+v, %v", acp, err)
	}
	// The client's own sign-in file beside Coop's key is shadowed by the broker, as in a direct
	// run; a credential only that file holds would enter the box.
	writeLegacyToken := func(account string) {
		t.Helper()
		token := filepath.Join(cfg.AgentProfileDir("antigravity", account), "antigravity-cli", "antigravity-oauth-token")
		if err := os.MkdirAll(filepath.Dir(token), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(token, canonicalFixtureFiles(t, "antigravity", account)["antigravity-cli/antigravity-oauth-token"], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeLegacyToken("key")
	if acp, err := NetworkTargetBundle(t.Context(), cfg, key, egress.ClientACP); err != nil || acp.AuthMode != "gemini-api-key" {
		t.Fatalf("Antigravity key beside a native sign-in file was not offered to ACP: %+v, %v", acp, err)
	}
	importCanonicalFixture(t, cfg, "codex", "native", map[string][]byte{"auth.json": []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"inert-native-key"}`)})
	if bundle, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "codex", Accounts: []string{"native"}}, egress.ClientACP); err != nil || bundle.Backend != "native-broker" || bundle.AuthMode != "apikey" || len(bundle.Core) != 0 {
		t.Fatal("canonical Codex key not offered to ACP", bundle, err)
	}

	writeLegacyToken("oauth")
	if _, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "antigravity", Accounts: []string{"oauth"}}, egress.ClientACP); err == nil || !strings.Contains(err.Error(), "coop login antigravity@oauth") {
		t.Fatal("a pre-v11 Antigravity login was admitted", err)
	}

	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=default-only\nOPENAI_API_KEY=first\nCODEX_API_KEY=second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if bundle, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "antigravity", Accounts: []string{"default"}}, egress.ClientACP); err != nil || bundle.Backend != "native-broker" || bundle.AuthMode != "gemini-api-key" {
		t.Fatal("the default account's env key was not brokered", bundle, err)
	}
	if _, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "antigravity", Accounts: []string{"named"}}, egress.ClientACP); err == nil {
		t.Fatal("named Antigravity account borrowed the default env key")
	}
	// Two of one provider's env credentials at once stay ambiguous: neither is picked.
	if _, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "codex", Accounts: []string{"default"}}, egress.ClientACP); err == nil || !strings.Contains(err.Error(), "more than one provider environment credential") {
		t.Fatal("two Codex keys were admitted", err)
	}
}

// A preset role runs its active account, so a policy classifies the role the way its run's plan
// does: a role's key belongs to the broker, never an API granted to the agent that the launch would
// then refuse — whether one run or a whole loop is being admitted.
func TestNetworkProviderBundlesBrokerAPresetRolesKey(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "filtered"}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=gemini-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedCanonicalFixture(t, cfg, "codex", "default")

	p := &preset.Preset{Roles: []preset.Role{{Name: "reviewer", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "antigravity"}}}}}
	for _, admission := range []bool{false, true} {
		spec := RunSpec{Agent: "codex", AgentCommand: true, Homes: true, Preset: p, NetworkAdmission: admission}
		bundles, err := NetworkProviderBundles(t.Context(), cfg, spec)
		if err != nil || len(bundles) != 0 {
			t.Fatalf("admission=%v: bundles = %+v, %v; want protected origins excluded from workload policy", admission, bundles, err)
		}
	}
}

// A filtered box mounts the Grok profile itself, and the pinned client renews its own access token
// through auth.x.ai, which the bundle allows — so a login that carries a refresh token starts however
// little its access token has left, even none. Only a credential with no refresh token, like a
// session's access-only projection, has to outlive the restricted horizon by itself.
func TestNetworkTargetBundleRequiresUsableGrokAuthority(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	seedCanonicalFixture(t, cfg, "grok", "personal")
	ag, _ := agents.Get("grok")
	for _, tc := range []struct {
		name    string
		expiry  time.Duration
		refresh string
		admit   bool
	}{
		{"lasting", 2 * time.Hour, "", true}, {"short", 30 * time.Minute, "", true}, {"expired", -time.Hour, "", false},
		{"renewable", 30 * time.Minute, "refresh", true}, {"expired renewable", -time.Hour, "refresh", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := canonicalFixtureFiles(t, "grok", "personal")
			var doc map[string]map[string]any
			if err := json.Unmarshal(files["auth.json"], &doc); err != nil {
				t.Fatal(err)
			}
			for _, entry := range doc {
				entry["expires_at"] = time.Now().Add(tc.expiry).UTC().Format(time.RFC3339Nano)
				entry["refresh_token"] = tc.refresh
			}
			files["auth.json"] = canonicalFixtureJSON(t, doc)
			state, err := ag.NativeCredentials().Inspect(files, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a published grant aging; fresh sign-in refuses expired access.
			if _, _, err := replaceAccountAuthority(t.Context(), cfg, nativeAccountSpec(ag), "personal", &accountAuthority{Selection: state.Selection, Principal: state.Principal, Artifacts: files}); err != nil {
				t.Fatal(err)
			}
			bundle, err := NetworkTargetBundle(t.Context(), cfg, agents.Target{Provider: "grok", Accounts: []string{"personal"}}, egress.ClientCLI)
			if tc.admit && (err != nil || bundle.Backend != "native-broker" || bundle.AuthMode != "oauth" || len(bundle.Core) != 0) {
				t.Fatal("usable authority refused", bundle, err)
			}
			if !tc.admit && err == nil {
				t.Fatal("expired access-only authority admitted")
			}
		})
	}
}

func mcpDependencyFixture(t *testing.T, snapshot string) (*config.Config, RunSpec) {
	t.Helper()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	if snapshot != "" {
		cfg.MCPFile = filepath.Join(t.TempDir(), "mcp.json")
		if err := os.WriteFile(cfg.MCPFile, []byte(snapshot), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, RunSpec{Repo: t.TempDir(), Agent: "claude", Homes: true}
}

// The operator chooses the servers; their hostnames are derived automatically
// from the trusted shared configuration, and only for HTTP transports.
func TestNetworkMCPDependenciesDeriveTheirHosts(t *testing.T) {
	cfg, spec := mcpDependencyFixture(t, `{"mcpServers":{"local":{"command":"tool"},"remote":{"url":"https://mcp.example.com"}}}`)
	automatic, err := NetworkMCPDependencies(cfg, spec)
	if err != nil || len(automatic) != 1 {
		t.Fatal("HTTP dependency derivation", automatic, err)
	}
	if automatic[0].Origin.Kind != "mcp" || automatic[0].Origin.Name != "remote" ||
		len(automatic[0].Rules) != 1 || automatic[0].Rules[0].To.Domain != "mcp.example.com" {
		t.Fatal("derived dependency is not the exact declared origin", automatic[0])
	}
	if !slices.Equal(automatic[0].Rules[0].Ports, []int{443}) || automatic[0].Rules[0].Protocol != "tls" {
		t.Fatal("derived dependency left the qualified TLS443 subset", automatic[0].Rules[0])
	}
}

func TestNetworkMCPDependenciesAreAbsentWithoutTrustedConfiguration(t *testing.T) {
	cfg, spec := mcpDependencyFixture(t, "")
	automatic, err := NetworkMCPDependencies(cfg, spec)
	if err != nil || automatic != nil {
		t.Fatal("absent MCP configuration derived dependencies", automatic, err)
	}
	// A run without agent homes omits both the configuration and anything derived from it.
	cfg, spec = mcpDependencyFixture(t, `{"mcpServers":{"remote":{"url":"https://mcp.example.com"}}}`)
	spec.Homes = false
	if automatic, err = NetworkMCPDependencies(cfg, spec); err != nil || automatic != nil {
		t.Fatal("a run without homes inherited MCP dependencies", automatic, err)
	}
}

// A destination coop cannot read literally is refused, not guessed at.
func TestNetworkMCPDependenciesRefuseUnqualifiedRouting(t *testing.T) {
	for _, snapshot := range []string{
		`{"mcpServers":{"remote":{"url":"https://${TENANT}.example.com"}}}`,
		`{"mcpServers":{"remote":{"url":"http://mcp.example.com"}}}`,
		`{"mcpServers":{"remote":{"url":"https://mcp.example.com","headersHelper":"helper"}}}`,
	} {
		cfg, spec := mcpDependencyFixture(t, snapshot)
		if _, err := NetworkMCPDependencies(cfg, spec); err == nil {
			t.Fatal("unqualified MCP routing was admitted:", snapshot)
		}
	}
}

// ReviewProjectNetwork prepares the approval a human confirms. The mode and
// the rules come from .agent/project.yaml and nowhere else: to change access,
// edit the file and review it again. It reads the repository ONCE: Commit posts
// back the exact rules that were displayed, never a fresh read of a file an
// agent could have rewritten during the prompt.
//
// A request that is already exactly what was approved — the same check every
// launch makes — returns a review with nothing to decide, before any authority
// state exists: a no-op must not create an owner key or refresh a record.
func ReviewProjectNetwork(cfg *config.Config, repo string) (_ *ProjectNetworkApproval, err error) {
	return ReviewProjectNetworkContext(context.Background(), cfg, repo)
}

// checkApprovedServices recomputes the digest of every approved service from the
// Compose file a launch (or this project's current tree) would actually use.
func checkApprovedServices(approval *networkstate.Approval, composeFile, repoRoot string, repoReadOnly bool) error {
	if approval == nil || len(approval.Services) == 0 {
		return nil
	}
	data, err := readValidatedCompose(composeFile, repoRoot, repoReadOnly)
	if err != nil {
		return err
	}
	return checkApprovedServicesData(approval, data)
}

// NetworkMCPDependencies returns the automatic HTTP destinations of the trusted
// shared MCP configuration. They are Admission.Automatic, never operator
// requests: the operator chose the servers, not their hostnames.
//
// Only what admission froze is enforced, so editing the MCP file after a launch
// was admitted can produce a visible denial — never a wider policy.
func NetworkMCPDependencies(cfg *config.Config, spec RunSpec) ([]egress.Input, error) {
	snapshot, err := networkMCPSnapshot(cfg, spec)
	if err != nil {
		return nil, err
	}
	return networkMCPDependenciesOf(snapshot)
}

// A filtered launch with nobody signed in names the sign-in, for the default account and a named one.
func TestNetworkTargetBundleNamesTheMissingSignIn(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "filtered"}
	for _, tc := range []struct {
		target agents.Target
		login  string
	}{
		{agents.Target{Provider: "claude"}, "coop login claude"},
		{agents.Target{Provider: "claude", Accounts: []string{"work"}}, "coop login claude@work"},
	} {
		_, err := NetworkTargetBundle(t.Context(), cfg, tc.target, egress.ClientCLI)
		if err == nil || !strings.Contains(err.Error(), tc.login) || strings.Contains(err.Error(), "not ready") {
			t.Errorf("%+v = %v, want the remedy %q", tc.target, err, tc.login)
		}
	}
}

// A COOP_EGRESS that a saved approval outranked is named, so nobody believes a filtered run is offline.
func TestIgnoredHostEgressIsNamed(t *testing.T) {
	offline, filtered := egress.None, egress.Filtered
	if got := ignoredHostEgress(networkstate.Admission{HostPreference: &offline}, filtered); !strings.Contains(got, "COOP_EGRESS=offline does not apply") || !strings.Contains(got, "--egress offline") {
		t.Errorf("notice = %q", got)
	}
	for _, input := range []networkstate.Admission{{}, {HostPreference: &filtered}, {HostPreference: &offline, InvocationMode: &filtered}} {
		if got := ignoredHostEgress(input, filtered); got != "" {
			t.Errorf("%+v said %q", input, got)
		}
	}
}

// The hosts a diagnostic says an agent brings are the ones its account's run reaches: a brokered
// account's served hosts for its sign-in method, and the agent's own bundle for any other account.
func TestProviderAccessRulesFollowTheAccountsSignInMethod(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	domains := func(provider string) []string {
		t.Helper()
		rules, err := ProviderAccessRules(t.Context(), cfg, provider, egress.ClientCLI)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, rule := range rules {
			if rule.Protocol != "tls" || !slices.Equal(rule.Ports, []int{443}) {
				t.Errorf("%s rule %+v is not TLS on 443", provider, rule)
			}
			out = append(out, rule.To.Domain)
		}
		return out
	}
	ag, _ := agents.Get("antigravity")
	bundle, err := ag.NetworkBundle(agents.NetworkBundleInput{Client: egress.ClientCLI})
	if err != nil {
		t.Fatal(err)
	}
	var signIn []string
	for _, rule := range bundle.Core {
		signIn = append(signIn, rule.To.Domain)
	}
	if got := domains("antigravity"); !slices.Equal(got, signIn) {
		t.Errorf("an agent with no account brings %v, want its bundle %v", got, signIn)
	}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=key-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := domains("antigravity"); !slices.Equal(got, []string{"generativelanguage.googleapis.com"}) {
		t.Errorf("an API-key account brings %v, want only the Gemini API", got)
	}
}
