package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
)

func saveBackendFixture(t *testing.T, cfg *config.Config, account, kind, endpoint, key string, models map[string]string) {
	t.Helper()
	file, err := agents.CodexBackendCredential(kind, endpoint, key, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveBackendAccount(t.Context(), cfg, "codex", account, map[string][]byte{"auth.json": file}); err != nil {
		t.Fatal(err)
	}
}

// A OpenRouter account's run serves OpenRouter and nothing else. The box gets public settings and a public
// marker; the key is only in the guard's snapshot. An OpenAI key in the environment file belongs to
// the default account's own sign-in and never rides a backend account, whichever account is default.
func TestBackendAccountRunsOnlyOnItsOwnServer(t *testing.T) {
	for _, account := range []string{"openrouter", config.DefaultProfile} {
		t.Run(account, func(t *testing.T) {
			cfg, spec := brokerFixture(t, "OPENAI_API_KEY=openai-env-secret\n")
			spec.Agent = "codex"
			saveBackendFixture(t, cfg, account, agents.CodexOpenRouter, "", "openrouter-secret", map[string]string{"coder": "org/coder:8b"})
			cfg.SetActiveProfile("codex", account)

			backend := AccountBackend(cfg, "codex", account)
			if backend == nil || backend.Kind != agents.CodexOpenRouter || backend.Host != "openrouter.ai" || backend.Models["coder"] != "org/coder:8b" {
				t.Fatalf("AccountBackend = %+v", backend)
			}
			run := nativeBrokerPlanFixture(t, cfg, spec)
			if len(run.accounts) != 1 {
				t.Fatalf("accounts = %d", len(run.accounts))
			}
			selected := run.accounts[0]
			if selected.accessOverride != "" || selected.ephemeral != nil {
				t.Fatal("the environment file's OpenAI key was laid over a backend account")
			}
			if len(selected.routes) != 1 || selected.routes[0].Host != "openrouter.ai" || selected.routes[0].Path != "/api/v1/responses" || selected.routes[0].Models["coder"] != "org/coder:8b" {
				t.Fatalf("routes = %+v", selected.routes)
			}
			assertNativePublicSeed(t, selected.seed, "openrouter-secret", "openai-env-secret")
			for _, file := range selected.files {
				if strings.Contains(file.Content, "openrouter-secret") || strings.Contains(file.Content, "openai-env-secret") {
					t.Errorf("%s holds a key", file.Path)
				}
			}
			var binds []string
			args, err := run.agentArgs(compositionArtifactOps{parent: t.TempDir(), writeFile: func(parent, content string) (string, error) {
				file, err := os.CreateTemp(parent, "public-")
				if err != nil {
					return "", err
				}
				defer file.Close()
				_, err = file.WriteString(content)
				return file.Name(), err
			}, chmod: os.Chmod}, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, arg := range args {
				if strings.Contains(arg, "/etc/codex/") {
					binds = append(binds, arg)
				}
			}
			if len(binds) != 2 || !strings.Contains(binds[0], "target=/etc/codex/managed_config.toml") || !strings.Contains(binds[0], "readonly") ||
				!strings.Contains(binds[1], "target=/etc/codex/coop-models.json") {
				t.Errorf("settings binds = %q", binds)
			}
			if joined := strings.Join(args, "\n"); strings.Contains(joined, "openrouter-secret") || strings.Contains(joined, "openai-env-secret") {
				t.Error("the box's arguments hold a key")
			}

			guard, snapshots := nativeBrokerPreparedFixture(t, run)
			if snapshots["codex"].Credential != "openrouter-secret" {
				t.Fatalf("guard credential = %q", snapshots["codex"].Credential)
			}
			if len(guard.Accounts) != 1 || len(guard.Accounts[0].Origins) != 1 {
				t.Fatalf("guard accounts = %+v", guard.Accounts)
			}
			origin := guard.Accounts[0].Origins[0]
			if origin.Host != "openrouter.ai" || len(origin.Requests) != 1 || origin.Requests[0].Models["coder"] != "org/coder:8b" ||
				origin.Requests[0].ClientMarker != selected.seed.Marker || origin.Requests[0].CredentialFree {
				t.Errorf("guard origin = %+v", origin)
			}

			rules, err := ProviderAccessRules(t.Context(), cfg, "codex", egress.ClientCLI)
			if err != nil || len(rules) != 1 || rules[0].To.Domain != "openrouter.ai" {
				t.Errorf("filtered rules = %+v, %v", rules, err)
			}
		})
	}
}

// Another account of the same agent is untouched by a backend account beside it.
func TestBackendAccountLeavesOtherAccountsAlone(t *testing.T) {
	cfg, spec := brokerFixture(t, "OPENAI_API_KEY=openai-env-secret\n")
	spec.Agent = "codex"
	saveBackendFixture(t, cfg, "local", agents.CodexSelfHosted, "https://gpu.example.com/v1", "", map[string]string{"big": "big"})
	if AccountBackend(cfg, "codex", config.DefaultProfile) != nil || AccountBackend(cfg, "codex", "missing") != nil {
		t.Fatal("an account that is not a backend reads as one")
	}
	run := nativeBrokerPlanFixture(t, cfg, spec)
	if run.accounts[0].ephemeral == nil || len(run.accounts[0].files) != 0 {
		t.Fatal("the default account no longer runs on its environment key")
	}
	for _, route := range run.accounts[0].routes {
		if route.Host == "gpu.example.com" || len(route.Models) != 0 {
			t.Errorf("the default account serves %+v", route)
		}
	}
	// A record that is not a backend cannot be saved as one.
	plain, err := agents.Get("codex")
	if !err {
		t.Fatal("no codex agent")
	}
	files, saveErr := plain.NativeCredentials().APIKeyFiles("sk-openai")
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	if err := SaveBackendAccount(t.Context(), cfg, "codex", "sneaky", files); err == nil {
		t.Error("an OpenAI key was saved through the backend path")
	}
}

// Only coop login openrouter/codex, local/codex or --server binds an account to another server. A sign-in box that
// writes such a record itself is refused, so an ordinary sign-in can never yield one.
func TestSignInCannotBindABackendAccount(t *testing.T) {
	cfg, _ := brokerFixture(t, "")
	file, err := agents.CodexBackendCredential(agents.CodexSelfHosted, "https://gpu.example.com/v1", "", map[string]string{"big": "big"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := os.Chmod(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "auth.json"), file, 0o600); err != nil {
		t.Fatal(err)
	}
	err = ImportNativeSignIn(t.Context(), cfg, "codex", "work", stage)
	if err == nil || !strings.Contains(err.Error(), "another inference server") {
		t.Fatalf("ImportNativeSignIn = %v, want a refusal", err)
	}
	if AccountBackend(cfg, "codex", "work") != nil {
		t.Fatal("the sign-in saved a backend account")
	}
}

func TestHelperServerBoundBeforeNetworkAndWrapper(t *testing.T) {
	cfg, spec := brokerFixture(t, "")
	spec.Agent, spec.ConsultLead = "claude", "claude"
	tgt := agents.Target{Provider: "codex", Model: "coder", Accounts: []string{"openrouter"}}
	spec.Preset = &preset.Preset{Name: "team", Roles: []preset.Role{
		{Name: "reader", Mode: preset.ModeConsult, Targets: []agents.Target{tgt}},
		{Name: "writer", Mode: preset.ModeDelegate, Targets: []agents.Target{tgt}},
	}}
	if _, err := helperConfig(cfg, spec); err == nil {
		t.Fatal("missing server fell back to a regular account")
	}
	saveBackendFixture(t, cfg, "openrouter", agents.CodexOpenRouter, "", "fixture", map[string]string{"coder": "org/coder:8b"})
	selected, err := helperConfig(cfg, spec)
	if err != nil || selected.ActiveProfile("codex") != "openrouter" || cfg.ActiveProfile("codex") == "openrouter" {
		t.Fatalf("server selection did not stay local to this run: %v", err)
	}
	if got := credentialScope(selected, spec); len(got) != 2 || got[1] != "codex" {
		t.Fatalf("scope = %v", got)
	}
	for _, role := range spec.Preset.Roles {
		if got := resolvedRoleTargetList(selected, &role); got != "codex:coder" {
			t.Fatalf("wrapper = %q", got)
		}
	}
	spec.Peers = []agents.Target{{Provider: "codex"}}
	if _, err := helperConfig(cfg, spec); err == nil {
		t.Fatal("changed a peer's account")
	}
	spec.Peers[0].Model = "coder"
	if _, err := helperConfig(selected, spec); err != nil {
		t.Fatalf("rejected a peer already using the selected server: %v", err)
	}
	spec.NetworkAdmission = true
	spec.Peers = append(spec.Peers, tgt)
	if _, err := helperConfig(cfg, spec); err != nil {
		t.Fatalf("supervisor scope mistaken for one launch: %v", err)
	}
	spec.NetworkAdmission = false
	spec.Peers = nil
	spec.Preset.Roles[1].Targets[0].Model = "missing"
	if _, err := NetworkProviderBundles(t.Context(), cfg, spec); err == nil || !strings.Contains(err.Error(), "writer") {
		t.Fatalf("unknown model got %v", err)
	}
}
