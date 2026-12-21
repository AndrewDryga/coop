package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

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

// coop login router/codex saves the account router, bound to Router, with the key typed at the
// prompt and never on the command line. It becomes no default and joins no automatic rotation.
func TestLoginBindsACodexAccountToRouter(t *testing.T) {
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", Homes: true})
	signInCred(t, cfg, "codex", "work")
	asked := stubBackendLogin(t, " router-secret\n", []string{"org/coder:8b", "org/mini", "other/mini"}, nil)
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = (&app{cfg: cfg}).cmdLogin([]string{"router/codex", "--model", "coder=org/coder:8b"})
	})
	if code != 0 || err != nil {
		t.Fatalf("coop login router/codex = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"prompt Router API key: ", "list https://api.router.com/v1 router-secret"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	for _, want := range []string{"✓ Saved codex@router", "Server:  https://api.router.com/v1", "Billing: Billed by Router", "Model:   coder = org/coder:8b", "Start:   coop codex:coder@router"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "router-secret") {
		t.Errorf("the key is printed:\n%s", out)
	}
	backend := box.AccountBackend(cfg, "codex", "router")
	if backend == nil || backend.Kind != agents.CodexRouter || backend.Models["coder"] != "org/coder:8b" || backend.Windows["org/coder:8b"] != 64000 || len(backend.Models) != 1 {
		t.Fatalf("saved backend = %+v", backend)
	}
	if got := cfg.DefaultProfileOf("codex"); got == "router" || pathExists(cfg.DefaultsFile()) {
		t.Errorf("the Router account became the default (%q)", got)
	}
	// Rotation: an unpinned run uses only the provider's own accounts; a pinned one reaches Router.
	if got := accountsFor(cfg, "codex"); slices.Contains(got, "router") || !slices.Contains(got, "work") {
		t.Errorf("accountsFor = %q, want work without router", got)
	}
	rungs, err := expandLadder(cfg, "codex", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, rung := range rungs {
		if rung.Account() == "router" {
			t.Errorf("an unpinned ladder runs on Router: %+v", rungs)
		}
	}
	pinned, err := expandLadder(cfg, "codex", []agents.Target{{Provider: "codex", Model: "coder", Accounts: []string{"router"}}})
	if err != nil || len(pinned) != 1 || pinned[0].Account() != "router" || pinned[0].Model != "coder" {
		t.Errorf("a pinned Router rung = %+v, %v", pinned, err)
	}
	// The account lists its own models, and they never replace Codex's catalog.
	cfg.SetActiveProfile("codex", "router")
	if got := backendModelChoices(cfg, "codex"); !slices.Equal(got, []string{"coder"}) {
		t.Errorf("model choices = %q", got)
	}
	if err := writeModelsCache(cfg, "codex", []agents.Model{{ID: "coder"}}); err != nil || pathExists(modelsCachePath(cfg, "codex")) {
		t.Errorf("a backend account's models were written to Codex's catalog (%v)", err)
	}
	cfg.SetActiveProfile("codex", "work")
	if backendModelChoices(cfg, "codex") != nil {
		t.Error("the provider's own account lists backend models")
	}
}

// A server the person runs: keyless by default, every listed model aliased, and as the default
// account it is the only rung, so nothing moves a local run to a hosted model.
func TestLoginBindsACodexAccountToALocalServer(t *testing.T) {
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", Homes: true})
	signInCred(t, cfg, "codex", "work")
	asked := stubBackendLogin(t, "unused", []string{"library/qwen3:8b", "qwen3:8b", "llama4"}, nil)
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = (&app{cfg: cfg}).cmdLogin([]string{"codex@local", "--server=http://127.0.0.1:11434/v1/"})
	})
	if code != 0 || err != nil {
		t.Fatalf("coop login --server = (%d, %v)\n%s", code, err, out)
	}
	if want := []string{"list http://127.0.0.1:11434/v1 "}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q (no key prompt)", *asked, want)
	}
	backend := box.AccountBackend(cfg, "codex", "local")
	if backend == nil || !backend.Loopback || !backend.Keyless || backend.Models["llama4"] != "llama4" || backend.Models["qwen3-8b"] != "library/qwen3:8b" || len(backend.Models) != 2 {
		t.Fatalf("saved backend = %+v", backend)
	}
	if !strings.Contains(out, "Billing: Your own server") || !strings.Contains(out, "Start:   coop codex:llama4@local") {
		t.Errorf("output:\n%s", out)
	}
	if err := cfg.SetDefaultProfile("codex", "local"); err != nil {
		t.Fatal(err)
	}
	if got := accountsFor(cfg, "codex"); !slices.Equal(got, []string{"local"}) {
		t.Errorf("accountsFor with a local default = %q, want only local", got)
	}
}

func TestLoginBackendRefusals(t *testing.T) {
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", Homes: true})
	stubBackendLogin(t, "k", nil, context.DeadlineExceeded)
	for name, args := range map[string][]string{
		"another agent":          {"router/claude"},
		"no account":             {"codex", "--server", "http://127.0.0.1:11434/v1"},
		"both servers":           {"router/codex@x", "--server", "http://127.0.0.1:11434/v1"},
		"the retired flag":       {"codex@x", "--router"},
		"an unknown server":      {"groq/codex@x"},
		"a model alone":          {"codex@x", "--model", "a=b"},
		"a key alone":            {"codex@x", "--key"},
		"plain HTTP elsewhere":   {"codex@x", "--server", "http://gpu.example.com/v1"},
		"OpenAI as own server":   {"codex@x", "--server", "https://api.openai.com/v1"},
		"another loopback port":  {"codex@x", "--server", "http://127.0.0.1:22/v1"},
		"no value":               {"codex@x", "--server"},
		"no models listed":       {"codex@x", "--server", "http://127.0.0.1:11434/v1"},
		"alias a target rejects": {"codex@x", "--server", "http://127.0.0.1:11434/v1", "--model", "a:b=qwen3:8b"},
	} {
		var code int
		var err error
		captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin(args) })
		if code == 0 || err == nil {
			t.Errorf("%s: coop login %q = (%d, %v), want a refusal", name, args, code, err)
		}
		if box.AccountBackend(cfg, "codex", "x") != nil {
			t.Fatalf("%s: an account was saved", name)
		}
	}
	// A key is never read from a pipe.
	backendKeyIsTerminal = func() bool { return false }
	if code, err := (&app{cfg: cfg}).cmdLogin([]string{"router/codex@x"}); code != 2 || err == nil {
		t.Errorf("a piped key = (%d, %v)", code, err)
	}
	// A model the server does not list is refused when the server listed any.
	stubBackendLogin(t, "k", []string{"real"}, nil)
	if code, err := (&app{cfg: cfg}).cmdLogin([]string{"router/codex@x", "--model", "fake"}); code == 0 || err == nil {
		t.Errorf("an unlisted model = (%d, %v)", code, err)
	}
}

func TestFetchBackendModels(t *testing.T) {
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			auth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"data":[{"id":"b","context_length":32000},{"id":"a"},{"id":"a"},{"id":""}]}`))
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

// Completion offers the inference-server options only for an agent that can use one, and nothing
// where the person types a value.
func TestLoginCompletionOffersBackendOptions(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	if got := a.completionCandidates([]string{"login", "codex@local"}); !slices.Equal(got, backendLoginOptions) {
		t.Errorf("codex: %v, want %v", got, backendLoginOptions)
	}
	for _, prev := range [][]string{{"login", "claude@work"}, {"login", "codex@local", "--server"}, {"login", "codex@local", "--model"}} {
		if got := a.completionCandidates(prev); len(got) != 0 {
			t.Errorf("%v: completion offers %v, want nothing", prev, got)
		}
	}
}

// After "--" nothing is an inference-server option.
func TestSplitBackendLoginStopsAtDoubleDash(t *testing.T) {
	opts, rest, bound, err := splitBackendLogin([]string{"codex@x", "--", "--key"})
	if err != nil || bound || opts.key || !slices.Equal(rest, []string{"codex@x", "--", "--key"}) {
		t.Fatalf("split = %+v, %v, %v, %v", opts, rest, bound, err)
	}
}

// local/codex needs no address: a server on this computer is reached at one address only, and the
// account is named after the server unless the target names another.
func TestLoginBindsALocalServerByName(t *testing.T) {
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", Homes: true})
	asked := stubBackendLogin(t, "", []string{"qwen3:8b"}, nil)
	for target, account := range map[string]string{"local/codex": "local", "local/codex@lab": "lab"} {
		var code int
		var err error
		out := captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdLogin([]string{target}) })
		if code != 0 || err != nil || !strings.Contains(out, "Saved codex@"+account) || !strings.Contains(out, "http://127.0.0.1:11434/v1") {
			t.Fatalf("coop login %s = (%d, %v)\n%s", target, code, err, out)
		}
		if box.AccountBackend(cfg, "codex", account) == nil {
			t.Fatalf("%s saved no account %s", target, account)
		}
	}
	// No key is asked for a server on this computer.
	for _, call := range *asked {
		if strings.HasPrefix(call, "prompt") {
			t.Errorf("asked %q", call)
		}
	}
}
