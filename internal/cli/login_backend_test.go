package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

// serverConfig is a settings folder whose saved servers a target can name.
func serverConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", Homes: true})
	useServerAccounts(cfg)
	t.Cleanup(func() { agents.SetServerAccounts(nil) })
	return cfg
}

func stubBackendLogin(t *testing.T, key string, listed []string, listErr error) *[]string {
	t.Helper()
	oldTTY, oldRead, oldList := backendKeyIsTerminal, readBackendKey, listBackendModels
	t.Cleanup(func() { backendKeyIsTerminal, readBackendKey, listBackendModels = oldTTY, oldRead, oldList })
	var asked []string
	backendKeyIsTerminal = func() bool { return true }
	readBackendKey = func(prompt string) ([]byte, error) { asked = append(asked, "prompt "+prompt); return []byte(key), nil }
	listBackendModels = func(_ context.Context, endpoint, sent string) ([]string, map[string]int64, error) {
		asked = append(asked, "list "+endpoint+" "+sent)
		return listed, map[string]int64{"org/coder:8b": 64000}, listErr
	}
	return &asked
}

// coop login openrouter saves the server's account with the key typed at the prompt and never on
// the command line. It becomes no default and joins no automatic rotation, and a target names it.
func TestLoginSignsInToOpenRouter(t *testing.T) {
	cfg := serverConfig(t)
	signInCred(t, cfg, "codex", "work")
	asked := stubBackendLogin(t, " openrouter-secret\n", []string{"org/coder:8b", "org/mini", "other/mini"}, nil)
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = (&app{cfg: cfg}).cmdLogin([]string{"openrouter", "--model", "coder=org/coder:8b"})
	})
	if code != 0 || err != nil {
		t.Fatalf("coop login openrouter = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"prompt OpenRouter API key: ", "list https://openrouter.ai/api/v1 openrouter-secret"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	for _, want := range []string{"✓ Signed in to openrouter", "Server:  https://openrouter.ai/api/v1", "Billing: Billed by OpenRouter", "Model:   coder = org/coder:8b", "Start:   coop openrouter:coder"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "openrouter-secret") {
		t.Errorf("the key is printed:\n%s", out)
	}
	backend := box.AccountBackend(cfg, "codex", "openrouter")
	if backend == nil || backend.Kind != agents.CodexOpenRouter || backend.Models["coder"] != "org/coder:8b" || backend.Windows["org/coder:8b"] != 64000 || len(backend.Models) != 1 {
		t.Fatalf("saved backend = %+v", backend)
	}
	if got := cfg.DefaultProfileOf("codex"); got == "openrouter" || pathExists(cfg.DefaultsFile()) {
		t.Errorf("the OpenRouter account became the default (%q)", got)
	}
	// Rotation: an unpinned run uses only the provider's own accounts; a pinned one reaches OpenRouter.
	if got := accountsFor(cfg, "codex"); slices.Contains(got, "openrouter") || !slices.Contains(got, "work") {
		t.Errorf("accountsFor = %q, want work without openrouter", got)
	}
	rungs, err := expandLadder(cfg, "codex", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, rung := range rungs {
		if rung.Account() == "openrouter" {
			t.Errorf("an unpinned ladder runs on OpenRouter: %+v", rungs)
		}
	}
	pinned, err := expandLadder(cfg, "codex", []agents.Target{{Provider: "codex", Model: "coder", Accounts: []string{"openrouter"}}})
	if err != nil || len(pinned) != 1 || pinned[0].Account() != "openrouter" || pinned[0].Model != "coder" {
		t.Errorf("a pinned OpenRouter rung = %+v, %v", pinned, err)
	}
	// A target names the server in the agent's place; the run is Codex's on the server's account.
	if got, err := agents.ParseTarget("openrouter:coder/high"); err != nil || got.String() != "codex:coder/high@openrouter" {
		t.Errorf("openrouter:coder/high = %q, %v", got, err)
	}
	if !agents.LooksLikeTarget("openrouter") || agents.ServerName("openrouter") != "openrouter" || agents.ServerName("work") != "" {
		t.Errorf("server names: looks %v, openrouter %q, work %q", agents.LooksLikeTarget("openrouter"), agents.ServerName("openrouter"), agents.ServerName("work"))
	}
	// A second key is an account of the server, and one that is not signed in says how to sign in.
	if _, err := agents.ParseTarget("openrouter@team"); err == nil || !strings.Contains(err.Error(), "coop login openrouter@team") {
		t.Errorf("openrouter@team before its sign-in = %v", err)
	}
	stubBackendLogin(t, "second-secret", []string{"org/coder:8b"}, nil)
	captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"openrouter@team"}) })
	if got, perr := agents.ParseTarget("openrouter:coder@team"); code != 0 || err != nil || perr != nil || got.String() != "codex:coder@openrouter-team" || agents.ServerName("openrouter-team") != "openrouter@team" {
		t.Errorf("openrouter@team = (%d, %v), target %q %v", code, err, got, perr)
	}
	// The server lists its own models, and they never replace Codex's catalog, whichever account
	// read them.
	cfg.SetActiveProfile("codex", "openrouter")
	if got := serverModelChoices(cfg, "codex"); !slices.Equal(got, []string{"coder"}) {
		t.Errorf("model choices = %q", got)
	}
	cfg.SetActiveProfile("codex", "work")
	if serverModelChoices(cfg, "codex") != nil {
		t.Error("the provider's own account lists a server's models")
	}
	if err := writeModelsCacheFrom(cfg, "codex", "openrouter", []agents.Model{{ID: "coder"}}); err != nil || pathExists(modelsCachePath(cfg, "codex")) {
		t.Errorf("a server's models were written to Codex's catalog (%v)", err)
	}
	if got, _, err := modelCatalogAccount(cfg, "codex"); err != nil || got != "work" {
		t.Errorf("the catalog is read with %q (%v), want work", got, err)
	}
	if doc := (&app{cfg: cfg}).modelServers(); len(doc) != 2 || doc[0].Name != "openrouter" || doc[0].Account != "openrouter" || doc[1].Name != "openrouter@team" || !slices.Equal(doc[0].Models, []string{"coder"}) {
		t.Errorf("servers = %+v", doc)
	}
	blocks := withServersBlock([]accountBlock{(&app{cfg: cfg}).accountBlock("codex")})
	if len(blocks) != 2 || len(blocks[0].rows) != 1 || blocks[0].rows[0].profile != "work" || len(blocks[1].rows) != 2 || blocks[1].rows[0].profile != "openrouter" {
		t.Errorf("credential blocks = %+v", blocks)
	}
}

// The server on this computer: no key is asked for, every listed model is aliased, and as the
// default account it is the only rung, so nothing moves a local run to a hosted model.
func TestLoginSignsInToTheLocalServer(t *testing.T) {
	cfg := serverConfig(t)
	signInCred(t, cfg, "codex", "work")
	asked := stubBackendLogin(t, "unused", []string{"library/qwen3:8b", "qwen3:8b", "llama4"}, nil)
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = (&app{cfg: cfg}).cmdLogin([]string{"local"})
	})
	if code != 0 || err != nil {
		t.Fatalf("coop login local = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"list http://127.0.0.1:11434/v1 "}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q (no key prompt)", *asked, want)
	}
	backend := box.AccountBackend(cfg, "codex", "local")
	if backend == nil || !backend.Loopback || !backend.Keyless || backend.Models["llama4"] != "llama4" || backend.Models["qwen3-8b"] != "library/qwen3:8b" || len(backend.Models) != 2 {
		t.Fatalf("saved backend = %+v", backend)
	}
	if !strings.Contains(out, "Billing: Your own server") || !strings.Contains(out, "Start:   coop local:llama4") {
		t.Errorf("output:\n%s", out)
	}
	if err := cfg.SetDefaultProfile("codex", "local"); err != nil {
		t.Fatal(err)
	}
	if got := accountsFor(cfg, "codex"); !slices.Equal(got, []string{"local"}) {
		t.Errorf("accountsFor with a local default = %q, want only local", got)
	}
}

func TestLoginServerRefusals(t *testing.T) {
	cfg := serverConfig(t)
	signInCred(t, cfg, "codex", "work")
	stubBackendLogin(t, "k", nil, context.DeadlineExceeded)
	for name, args := range map[string][]string{
		"the retired server/agent form": {"openrouter/codex"},
		"the retired flags":             {"codex@x", "--server", "http://127.0.0.1:11434/v1"},
		"a retired key flag":            {"x", "https://llm.example.com/v1", "--key"},
		"an unknown server alone":       {"x"},
		"a model for an agent":          {"codex@x", "--model", "a=b"},
		"an address for OpenRouter":     {"openrouter", "https://llm.example.com/v1"},
		"an address for local":          {"local", "http://127.0.0.1:11434/v1"},
		"an account of an own server":   {"x@two", "https://llm.example.com/v1"},
		"an agent's name":               {"claude", "https://llm.example.com/v1"},
		"a command's name":              {"models", "https://llm.example.com/v1"},
		"a hosted server's account":     {"openrouter-x", "https://llm.example.com/v1"},
		"an existing Codex account":     {"work", "https://llm.example.com/v1"},
		"plain HTTP elsewhere":          {"x", "http://gpu.example.com/v1"},
		"OpenAI as own server":          {"x", "https://api.openai.com/v1"},
		"OpenRouter as own server":      {"x", "https://openrouter.ai/api/v1"},
		"another loopback port":         {"x", "http://127.0.0.1:22/v1"},
		"three words":                   {"x", "https://llm.example.com/v1", "more"},
		"a capital letter":              {"OpenRouter", "https://llm.example.com/v1"},
		"a control character":           {"x\x1b[2J", "https://llm.example.com/v1"},
		"a space":                       {"x y", "https://llm.example.com/v1"},
		"the local address by a name":   {"x", "http://127.0.0.1:11434/v1"},
		"a bad account of OpenRouter":   {"openrouter@A,b"},
		"no models listed":              {"x", "https://llm.example.com/v1"},
		"alias a target rejects":        {"x", "https://llm.example.com/v1", "--model", "a:b=qwen3:8b"},
	} {
		var code int
		var err error
		captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin(args) })
		if code == 0 || err == nil {
			t.Errorf("%s: coop login %q = (%d, %v), want a refusal", name, args, code, err)
		}
		for _, account := range []string{"x", "openrouter", "local", "openrouter-x", "models", "claude"} {
			if box.AccountBackend(cfg, "codex", account) != nil {
				t.Fatalf("%s: the server %s was saved", name, account)
			}
		}
		if box.AccountBackend(cfg, "codex", "work") != nil {
			t.Fatalf("%s: a Codex account became a server", name)
		}
	}
	// A key is never read from a pipe: a hosted server refuses, and a person's own saves none.
	backendKeyIsTerminal = func() bool { return false }
	if code, err := (&app{cfg: cfg}).cmdLogin([]string{"openrouter"}); code != 2 || err == nil {
		t.Errorf("a piped key = (%d, %v)", code, err)
	}
	// A model the server does not list is refused when the server listed any.
	stubBackendLogin(t, "k", []string{"real"}, nil)
	if code, err := (&app{cfg: cfg}).cmdLogin([]string{"openrouter", "--model", "fake"}); code == 0 || err == nil {
		t.Errorf("an unlisted model = (%d, %v)", code, err)
	}
}

// A server of the person's own is a name and an address. Its key is typed, an empty answer saves
// none, and signing in again needs no address.
func TestLoginSignsInToAnOwnServer(t *testing.T) {
	cfg := serverConfig(t)
	asked := stubBackendLogin(t, " lab-secret\n", []string{"qwen3:8b"}, nil)
	var code int
	var err error
	out := captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"lab", "https://llm.example.com/v1/"}) })
	if code != 0 || err != nil || !strings.Contains(out, "✓ Signed in to lab") || !strings.Contains(out, "Start:   coop lab:qwen3-8b") || strings.Contains(out, "lab-secret") {
		t.Fatalf("coop login lab <url> = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"prompt Key for https://llm.example.com/v1 (empty for none): ", "list https://llm.example.com/v1 lab-secret"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	backend := box.AccountBackend(cfg, "codex", "lab")
	if backend == nil || backend.Kind != agents.CodexSelfHosted || backend.Keyless || backend.Host != "llm.example.com" {
		t.Fatalf("saved server = %+v", backend)
	}
	if got, err := agents.ParseTarget("lab:qwen3-8b"); err != nil || got.String() != "codex:qwen3-8b@lab" || agents.ServerName("lab") != "lab" {
		t.Errorf("lab:qwen3-8b = %q, %v", got, err)
	}
	if _, err := agents.ParseTarget("lab@two"); err == nil {
		t.Error("a person's own server took an account")
	}
	// Signing in again keeps the address, and an empty answer saves no key.
	asked = stubBackendLogin(t, "\n", []string{"qwen3:8b"}, nil)
	captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"lab"}) })
	if backend := box.AccountBackend(cfg, "codex", "lab"); code != 0 || err != nil || backend == nil || !backend.Keyless || backend.Host != "llm.example.com" {
		t.Fatalf("coop login lab = (%d, %v) %+v", code, err, backend)
	}
	if want := []string{"prompt Key for https://llm.example.com/v1 (empty for none): ", "list https://llm.example.com/v1 "}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	// With no terminal a saved server is neither moved nor stripped of its key.
	stubBackendLogin(t, "lab-secret", []string{"qwen3:8b"}, nil)
	captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"lab"}) })
	backendKeyIsTerminal = func() bool { return false }
	for _, args := range [][]string{{"lab"}, {"lab", "https://other.example.com/v1"}} {
		captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin(args) })
		if backend := box.AccountBackend(cfg, "codex", "lab"); code != 2 || err == nil || backend == nil || backend.Keyless || backend.Host != "llm.example.com" {
			t.Fatalf("coop login %q with no terminal = (%d, %v) %+v", args, code, err, backend)
		}
	}
	// A list made only of a saved server's models is never Codex's catalog, whichever account is named.
	if err := writeModelsCacheFrom(cfg, "codex", "work", []agents.Model{{ID: "qwen3-8b"}}); err != nil || pathExists(modelsCachePath(cfg, "codex")) {
		t.Errorf("a server's list read under another account was saved as Codex's (%v)", err)
	}
	if err := writeModelsCacheFrom(cfg, "codex", "work", []agents.Model{{ID: "qwen3-8b"}, {ID: "gpt-6"}}); err != nil || !pathExists(modelsCachePath(cfg, "codex")) {
		t.Errorf("Codex's own list was not saved (%v)", err)
	}
	// With no terminal there is no prompt and no key.
	asked = stubBackendLogin(t, "unused", []string{"qwen3:8b"}, nil)
	backendKeyIsTerminal = func() bool { return false }
	captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"gpu", "https://gpu.example.com/v1"}) })
	if backend := box.AccountBackend(cfg, "codex", "gpu"); code != 0 || err != nil || backend == nil || !backend.Keyless || !slices.Equal(*asked, []string{"list https://gpu.example.com/v1 "}) {
		t.Fatalf("with no terminal = (%d, %v) %+v, asked %q", code, err, backend, *asked)
	}
}

func TestFetchBackendModels(t *testing.T) {
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			auth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"data":[{"id":"b","context_length":32000},{"id":"a"},{"id":"a","context_length":16000},{"id":"b","context_length":64000},{"id":""}]}`))
		case "/redirect/models":
			http.Redirect(w, r, "/v1/models", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ids, windows, err := fetchBackendModels(t.Context(), server.URL+"/v1", "the-key")
	if err != nil || !slices.Equal(ids, []string{"a", "b"}) || windows["b"] != 32000 || len(windows) != 1 || auth != "Bearer the-key" {
		t.Errorf("models = %q %v %v, auth %q", ids, windows, err, auth)
	}
	auth = ""
	if _, _, err := fetchBackendModels(t.Context(), server.URL+"/redirect", "the-key"); err == nil || auth != "" {
		t.Errorf("a redirect was followed with the key (%v, %q)", err, auth)
	}
	if _, _, err := fetchBackendModels(t.Context(), server.URL+"/missing", ""); err == nil {
		t.Error("a 404 listed models")
	}
}

// coop login openrouter saves OpenRouter on its fixed endpoint. With no
// --model it takes every model OpenRouter lists, so any of them can be picked where a run starts;
// the moving "latest" names keep the short alias of their family.
func TestLoginOpenRouterTakesEveryModel(t *testing.T) {
	cfg := serverConfig(t)
	listed := []string{"~anthropic/claude-sonnet-latest", "~openai/gpt-mini-latest", "~z-ai/glm-latest:free", "openai/gpt-oss-120b"}
	for i := range 40 {
		listed = append(listed, fmt.Sprintf("vendor/model-%02d", i))
	}
	asked := stubBackendLogin(t, "sk-or-v1-secret\n", listed, nil)
	var code int
	var err error
	out := captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{"openrouter"}) })
	if code != 0 || err != nil {
		t.Fatalf("coop login openrouter = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"prompt OpenRouter API key: ", "list https://openrouter.ai/api/v1 sk-or-v1-secret"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	for _, want := range []string{"✓ Signed in to openrouter", "Server:  https://openrouter.ai/api/v1", "Billing: Billed by OpenRouter",
		"Models:  44", "Start:   coop openrouter:claude-sonnet-latest"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sk-or-v1-secret") {
		t.Errorf("the key is printed:\n%s", out)
	}
	backend := box.AccountBackend(cfg, "codex", "openrouter")
	if backend == nil || backend.Kind != agents.CodexOpenRouter || backend.Host != "openrouter.ai" || len(backend.Models) != 44 ||
		backend.Models["claude-sonnet-latest"] != "~anthropic/claude-sonnet-latest" || backend.Models["gpt-oss-120b"] != "openai/gpt-oss-120b" ||
		backend.Models["model-07"] != "vendor/model-07" {
		t.Fatalf("saved backend = %+v", backend)
	}
	if got := accountsFor(cfg, "codex"); slices.Contains(got, "openrouter") {
		t.Errorf("accountsFor = %q: an OpenRouter account joined the rotation", got)
	}
	// A named model is taken from the whole list.
	stubBackendLogin(t, "sk-or-v1-secret\n", listed, nil)
	out = captureStderr(t, func() {
		code, err = (&app{cfg: cfg}).cmdLogin([]string{"openrouter@oss", "--model", "oss=openai/gpt-oss-120b"})
	})
	if backend := box.AccountBackend(cfg, "codex", "openrouter-oss"); code != 0 || err != nil || backend == nil || len(backend.Models) != 1 || backend.Models["oss"] != "openai/gpt-oss-120b" {
		t.Fatalf("named model: (%d, %v) %+v\n%s", code, err, backend, out)
	}
}

// Completion offers the servers beside the agents, --model for a server alone, and nothing where
// the person types a value.
func TestLoginCompletionOffersServers(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	if got := a.completionCandidates([]string{"login"}); !slices.Contains(got, "openrouter") || !slices.Contains(got, "local") || !slices.Contains(got, "codex") {
		t.Errorf("login: %v", got)
	}
	if got := a.completionCandidates([]string{"login", "openrouter"}); !slices.Equal(got, serverLoginOptions) {
		t.Errorf("openrouter: %v, want %v", got, serverLoginOptions)
	}
	for _, prev := range [][]string{{"login", "claude@work"}, {"login", "codex@work"}, {"login", "openrouter", "--model"}} {
		if got := a.completionCandidates(prev); len(got) != 0 {
			t.Errorf("%v: completion offers %v, want nothing", prev, got)
		}
	}
}

// Two models that shorten alike both stay: the second goes by its whole ID, and a moving name
// takes the short alias before the model it follows.
func TestEveryBackendModelKeepsModelsThatShortenAlike(t *testing.T) {
	got := everyBackendModel([]string{"a/qwen", "b/qwen", "c/gpt-latest", "~x/gpt-latest"})
	want := map[string]string{"qwen": "a/qwen", "b-qwen": "b/qwen", "gpt-latest": "~x/gpt-latest", "c-gpt-latest": "c/gpt-latest"}
	if !maps.Equal(got, want) {
		t.Errorf("everyBackendModel = %v, want %v", got, want)
	}
}

// The desktop form brings the key on standard input. It signs in without a terminal, never repeats
// the key, and cannot move a saved server to another address.
func TestDesktopLoginSignsInWithTheFormsKey(t *testing.T) {
	cfg := serverConfig(t)
	asked := stubBackendLogin(t, "typed-at-a-terminal", []string{"org/mini"}, nil)
	backendKeyIsTerminal = func() bool { return false }
	oldTTY := secretSaveHasTerminal
	secretSaveHasTerminal = func() bool { return false }
	t.Cleanup(func() { secretSaveHasTerminal = oldTTY })
	run := func(form string) string {
		t.Helper()
		return captureStdout(t, func() {
			if _, err := (&app{cfg: cfg}).cmdDesktopLogin([]string{"server"}, strings.NewReader(form)); err != nil {
				t.Error(err)
			}
		})
	}
	out := run(`{"name":"openrouter","label":"","url":"","token":" form-secret\n"}`)
	if !strings.Contains(out, `"saved":true`) || strings.Contains(out, "form-secret") {
		t.Fatalf("answer: %s", out)
	}
	if want := []string{"list https://openrouter.ai/api/v1 form-secret"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	if out = run(`{"name":"openrouter","label":"","url":"","token":" "}`); !strings.Contains(out, "No key was entered") {
		t.Errorf("an empty key: %s", out)
	}
	if out = run(`{"name":"lab","label":"","url":"https://llm.example.com/v1","token":""}`); !strings.Contains(out, `"saved":true`) {
		t.Errorf("a server without a key: %s", out)
	}
	if out = run(`{"name":"lab","label":"","url":"https://other.example.com/v1","token":"k"}`); !strings.Contains(out, "saved already") {
		t.Errorf("a moved server: %s", out)
	}
	if backend, _ := box.AccountBackendKnown(cfg, agents.ServerProvider, "lab"); backend == nil || backend.Endpoint != "https://llm.example.com/v1" {
		t.Errorf("the saved server moved: %+v", backend)
	}
}

// Signing in to an inference server starts no box, so it works on a computer with no container
// runtime. There, a mistyped login or doctor is still refused as what it is, and only an agent's own
// sign-in names the missing runtime.
func TestLoginLooksForARuntimeOnlyToStartABox(t *testing.T) {
	cfg := serverConfig(t)
	cfg.RuntimeName = "coop-no-such-runtime-xyz"
	stubBackendLogin(t, "openrouter-secret", []string{"org/mini"}, nil)
	oldTerminal := loginInputIsTerminal
	loginInputIsTerminal = func() bool { return true }
	t.Cleanup(func() { loginInputIsTerminal = oldTerminal })
	var err error
	run := func(argv ...string) (code int, out string) {
		out = captureStderr(t, func() { code, err = (&app{cfg: cfg}).dispatch(argv) })
		return code, out
	}
	if code, out := run("login", "openrouter"); code != 0 || err != nil || !strings.Contains(out, "✓ Signed in to openrouter") {
		t.Errorf("coop login openrouter = (%d, %v)\n%s", code, err, out)
	}
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"login"}, `Missing agent for "coop login"`},
		{[]string{"login", "cluade"}, `Unknown agent "cluade"`},
		{[]string{"doctor", "--fix"}, `Unknown option "--fix" for "coop doctor"`},
	} {
		if code, _ := run(tc.argv...); code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("coop %s = (%d, %v), want 2 and %q", strings.Join(tc.argv, " "), code, err, tc.want)
		}
	}
	for _, argv := range [][]string{{"login", "claude"}, {"doctor"}} {
		if code, out := run(argv...); code == 0 || err == nil || !strings.Contains(err.Error(), "coop-no-such-runtime-xyz") || out != "" {
			t.Errorf("coop %s = (%d, %v), want the missing runtime before any other word\n%s", strings.Join(argv, " "), code, err, out)
		}
	}
}

// Every place that names a sign-in names the server an account holds, not Codex, whose own sign-in
// would replace the saved key: usage and its JSON for a refused key, credentials, and a run.
func TestAServersSignInIsNamedByTheServer(t *testing.T) {
	cfg := serverConfig(t)
	a := &app{cfg: cfg}
	signInCred(t, cfg, "codex", "work")
	stubBackendLogin(t, "openrouter-secret", []string{"org/mini"}, nil)
	for _, args := range [][]string{{"openrouter"}, {"openrouter@team"}, {"lab", "https://llm.example.com/v1"}} {
		captureStderr(t, func() {
			if code, err := a.cmdLogin(args); code != 0 || err != nil {
				t.Fatalf("coop login %q = (%d, %v)", args, code, err)
			}
		})
	}
	old := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "openrouter.ai" {
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Host)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"API key expired.","code":401}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })

	for account, want := range map[string]string{"openrouter": "coop login openrouter", "openrouter-team": "coop login openrouter@team"} {
		out := captureStdout(t, func() { _, _ = a.cmdUsage([]string{"codex@" + account}) })
		if !strings.Contains(out, "unavailable · OpenRouter says this API key expired") || !strings.Contains(out, "Sign in again: "+want+"\n") {
			t.Errorf("coop usage codex@%s:\n%s", account, out)
		}
		out = captureStdout(t, func() { _, _ = a.cmdUsage([]string{"codex@" + account, "--json"}) })
		if !strings.Contains(out, `"login": "`+want+`"`) || !strings.Contains(out, `"Sign in again: OpenRouter says this API key expired"`) {
			t.Errorf("coop usage codex@%s --json:\n%s", account, out)
		}
	}
	for account, want := range map[string]string{"openrouter": "openrouter", "openrouter-team": "openrouter@team", "lab": "lab", "work": "codex@work"} {
		if got := agents.LoginTarget("codex", account); got != want {
			t.Errorf("LoginTarget(codex, %s) = %q, want %q", account, got, want)
		}
		if out := captureStdout(t, func() { _, _ = a.showProfile("codex", account) }); !strings.Contains(out, "coop login "+want+"\n") {
			t.Errorf("coop credentials codex %s names another sign-in:\n%s", account, out)
		}
	}
	if got := agents.LoginTarget("claude", "openrouter"); got != "claude@openrouter" {
		t.Errorf("another agent's account of that name = %q", got)
	}
}

// An agent's sign-in never starts on an account that holds a server: finished, it would replace the
// saved key. The refusal names the server's own sign-in, and that one works for a default account.
func TestLoginKeepsAServerFromAnAgentsSignIn(t *testing.T) {
	cfg := serverConfig(t)
	// No runtime, so an accepted sign-in stops at the missing runtime instead of starting a box.
	cfg.RuntimeName = "coop-no-such-runtime-xyz"
	a := &app{cfg: cfg}
	signInCred(t, cfg, "codex", "work")
	stubBackendLogin(t, "openrouter-secret", []string{"org/mini"}, nil)
	oldTerminal := loginInputIsTerminal
	loginInputIsTerminal = func() bool { return true }
	t.Cleanup(func() { loginInputIsTerminal = oldTerminal })
	login := func(args ...string) (code int, err error) {
		captureStderr(t, func() { code, err = a.cmdLogin(args) })
		return code, err
	}
	for _, args := range [][]string{{"openrouter@team"}, {"lab", "https://llm.example.com/v1"}} {
		if code, err := login(args...); code != 0 || err != nil {
			t.Fatalf("coop login %q = (%d, %v)", args, code, err)
		}
	}
	if err := cfg.SetDefaultProfile("codex", "lab"); err != nil {
		t.Fatal(err)
	}
	for arg, want := range map[string]string{"codex@openrouter-team": "coop login openrouter@team", "codex@lab": "coop login lab", "codex": "coop login lab"} {
		code, err := login(arg)
		if code != 2 || err == nil || !strings.Contains(err.Error(), want+" —") || !strings.Contains(err.Error(), "coop login codex@<account>") {
			t.Errorf("coop login %s = (%d, %v), want a refusal naming %q", arg, code, err, want)
		}
	}
	for account, kind := range map[string]string{"openrouter-team": agents.CodexOpenRouter, "lab": agents.CodexSelfHosted} {
		if backend := box.AccountBackend(cfg, "codex", account); backend == nil || backend.Kind != kind {
			t.Errorf("the server %s changed: %+v", account, backend)
		}
	}
	// The command a refusal names works for the default account too.
	if code, err := login("lab"); code != 0 || err != nil {
		t.Errorf("signing in again to the default server = (%d, %v)", code, err)
	}
	if code, err := login("codex@work"); code == 2 || err == nil || !strings.Contains(err.Error(), "coop-no-such-runtime-xyz") {
		t.Errorf("an ordinary account's sign-in = (%d, %v), want it to reach the runtime", code, err)
	}
}

// While a server is Codex's default account, its models are the server's, so Codex's own list is read
// with an account that signs in to Codex. With none, the refusal does not name the server's sign-in,
// which would not bring the list back.
func TestModelCatalogReadsPastADefaultServer(t *testing.T) {
	cfg := serverConfig(t)
	stubBackendLogin(t, "openrouter-secret", []string{"org/mini"}, nil)
	for _, args := range [][]string{{"openrouter"}, {"lab", "https://llm.example.com/v1"}} {
		captureStderr(t, func() {
			if code, err := (&app{cfg: cfg}).cmdLogin(args); code != 0 || err != nil {
				t.Fatalf("coop login %q = (%d, %v)", args, code, err)
			}
		})
	}
	if err := cfg.SetDefaultProfile("codex", "lab"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := modelCatalogAccount(cfg, "codex"); err == nil || strings.Contains(err.Error(), "coop login") || !strings.Contains(err.Error(), "coop credentials codex") {
		t.Errorf("Codex's catalog with only servers saved = %v", err)
	}
	signInCred(t, cfg, "codex", "work")
	if got, note, err := modelCatalogAccount(cfg, "codex"); err != nil || got != "work" || note != "Reading Codex models with codex@work." {
		t.Errorf("the catalog is read with %q, note %q (%v), want work", got, note, err)
	}
	if got := accountsFor(cfg, "codex"); !slices.Equal(got, []string{"lab"}) {
		t.Errorf("a run rotates over %q, want the default server alone", got)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
