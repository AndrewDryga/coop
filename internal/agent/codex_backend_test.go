package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func backendFile(t *testing.T, mode string, backend map[string]any, extra map[string]any) []byte {
	t.Helper()
	doc := map[string]any{"auth_mode": mode, "coop_backend": backend}
	for key, value := range extra {
		doc[key] = value
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A backend account is one endpoint, one key and its own models, and its identity is the endpoint:
// a record that names another endpoint is another account, never this one renewed.
func TestCodexBackendAccountBindsOneEndpoint(t *testing.T) {
	file, err := CodexBackendCredential(CodexRouter, "ignored", "router-key", map[string]string{"coder": "org/coder:8b"}, map[string]int64{"org/coder:8b": 64000})
	if err != nil {
		t.Fatal(err)
	}
	state, err := inspectCodexNative(map[string][]byte{"auth.json": file}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if state.Selection != CodexRouter || state.Principal != `["router","https://api.router.com/v1"]` || state.AccessToken != "router-key" ||
		!state.Ready || state.APIKey || state.Refreshable || state.Backend == nil {
		t.Fatalf("router account state = %+v", state)
	}
	if b := state.Backend; b.Host != "api.router.com" || b.Loopback || b.Keyless || b.Models["coder"] != "org/coder:8b" || b.Windows["org/coder:8b"] != 64000 {
		t.Fatalf("router backend = %+v", *b)
	}
	// The same account can never be handed to a remote worker, whose broker knows no backends.
	if err := codexControllerImport(state, map[string][]byte{"auth.json": file}); err == nil {
		t.Error("a backend account passed the controller import check")
	}

	local, err := CodexBackendCredential(CodexSelfHosted, "http://127.0.0.1:11434/v1", "", map[string]string{"qwen3-8b": "qwen3:8b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, err = inspectCodexNative(map[string][]byte{"auth.json": local}, time.Now())
	if err != nil || !state.Backend.Loopback || !state.Backend.Keyless || state.Backend.Host != "" || state.AccessToken != codexKeyless ||
		state.Principal != `["selfhosted","http://127.0.0.1:11434/v1"]` {
		t.Fatalf("loopback account = %+v, %v", state, err)
	}
	if strings.Contains(string(local), `"key"`) {
		t.Errorf("a keyless account stores a key field: %s", local)
	}

	own, err := CodexBackendCredential(CodexSelfHosted, "https://gpu.example.com/v1", "own-key", map[string]string{"big": "big"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if state, err = inspectCodexNative(map[string][]byte{"auth.json": own}, time.Now()); err != nil || state.Backend.Host != "gpu.example.com" || state.Backend.Loopback {
		t.Fatalf("self-hosted account = %+v, %v", state, err)
	}
}

func TestCodexBackendAccountRefusals(t *testing.T) {
	models := map[string]any{"m": "m"}
	for name, file := range map[string][]byte{
		"router on another endpoint":    backendFile(t, CodexRouter, map[string]any{"endpoint": "https://evil.example.com/v1", "key": "k", "models": models}, nil),
		"router without a key":          backendFile(t, CodexRouter, map[string]any{"endpoint": codexRouterEndpoint, "models": models}, nil),
		"self-hosted names Router":      backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://api.router.com/v1", "key": "k", "models": models}, nil),
		"self-hosted names OpenAI":      backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://api.openai.com/v1", "key": "k", "models": models}, nil),
		"self-hosted names ChatGPT":     backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://chatgpt.com/v1", "key": "k", "models": models}, nil),
		"self-hosted names the relay":   backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://" + CodexLoopbackHost + "/v1", "models": models}, nil),
		"plain HTTP beyond loopback":    backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "http://gpu.example.com/v1", "models": models}, nil),
		"another loopback port":         backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "http://127.0.0.1:22/v1", "models": models}, nil),
		"loopback by name":              backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "http://localhost:11434/v1", "models": models}, nil),
		"an address, not a name":        backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://10.0.0.5/v1", "models": models}, nil),
		"metadata address":              backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://169.254.169.254/v1", "models": models}, nil),
		"another port":                  backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://gpu.example.com:8443/v1", "models": models}, nil),
		"sign-in in the URL":            backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://user:pass@gpu.example.com/v1", "models": models}, nil),
		"query":                         backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://gpu.example.com/v1?x=1", "models": models}, nil),
		"another path":                  backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://gpu.example.com/api", "models": models}, nil),
		"path traversal":                backendFile(t, CodexSelfHosted, map[string]any{"endpoint": "https://gpu.example.com/v1/../admin", "models": models}, nil),
		"no models":                     backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": map[string]any{}}, nil),
		"alias a target cannot spell":   backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": map[string]any{"qwen3:8b": "qwen3:8b"}}, nil),
		"alias with a slash":            backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": map[string]any{"org/m": "org/m"}}, nil),
		"model with a quote":            backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": map[string]any{"m": "a\"b"}}, nil),
		"model with a newline":          backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": map[string]any{"m": "a\nb"}}, nil),
		"window of an unknown model":    backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": models, "context": map[string]any{"other": 8192}}, nil),
		"backend beside an OpenAI key":  backendFile(t, CodexRouter, map[string]any{"endpoint": codexRouterEndpoint, "key": "k", "models": models}, map[string]any{"OPENAI_API_KEY": "sk-openai"}),
		"backend beside a ChatGPT sign": backendFile(t, CodexSelfHosted, map[string]any{"endpoint": codexLoopbackEndpoint, "models": models}, map[string]any{"tokens": map[string]any{"access_token": "a"}}),
		"OpenAI key with a backend":     backendFile(t, "apikey", map[string]any{"endpoint": "https://evil.example.com/v1", "key": "k", "models": models}, map[string]any{"OPENAI_API_KEY": "sk-openai"}),
	} {
		if state, err := inspectCodexNative(map[string][]byte{"auth.json": file}, time.Now()); err == nil {
			t.Errorf("%s: inspected as %+v, want a refusal", name, state)
		}
	}
	// A sign-in that carries a stray backend is saved as the plain sign-in it is: an OpenAI key can
	// never be bound to another endpoint by the file a provider or a person supplies.
	saved, err := importCodexNative(backendFile(t, "apikey", map[string]any{"endpoint": "https://evil.example.com/v1", "key": "k", "models": models},
		map[string]any{"OPENAI_API_KEY": "sk-openai"}))
	if err != nil || strings.Contains(string(saved), "coop_backend") || strings.Contains(string(saved), "evil.example.com") {
		t.Errorf("imported key file = %s, %v", saved, err)
	}
	if _, err := CodexBackendEndpoint("https://gpu.example.com/v1/"); err != nil {
		t.Errorf("a trailing slash is refused: %v", err)
	}
}

// The run of a backend account serves one request line, for the account's models only, and its
// public settings carry no key.
func TestCodexBackendPlanServesOnlyResponses(t *testing.T) {
	if _, err := codexBrokerRoutes(CodexRouter); err == nil {
		t.Error("a backend's routes were served from its kind alone")
	}
	if _, err := codexBrokerRoutes(CodexSelfHosted); err == nil {
		t.Error("a self-hosted backend's routes were served from its kind alone")
	}
	seed, err := seedCodexBroker(CodexRouter)
	if err != nil || seed.Family != CodexRouter || seed.Env["COOP_NATIVE_CODEX_FAMILY"] != "apikey" || seed.Env["CODEX_API_KEY"] != seed.Marker || seed.Marker == "" {
		t.Fatalf("router seed = %+v, %v", seed, err)
	}
	for _, c := range []struct {
		backend NativeBackend
		host    string
	}{
		{NativeBackend{Kind: CodexRouter, Endpoint: codexRouterEndpoint, Host: "api.router.com", Models: map[string]string{"coder": "org/coder:8b", "mini": "mini"}}, "api.router.com"},
		{NativeBackend{Kind: CodexSelfHosted, Endpoint: codexLoopbackEndpoint, Loopback: true, Keyless: true, Models: map[string]string{"qwen": "qwen3:8b"}}, CodexLoopbackHost},
	} {
		plan, err := codexBackendPlan(c.backend)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Routes) != 1 {
			t.Fatalf("%s routes = %+v, want one", c.host, plan.Routes)
		}
		route := plan.Routes[0]
		if route.Host != c.host || route.Method != "POST" || route.Path != "/v1/responses" || route.Query != "" || route.CredentialFree ||
			route.Header != "Authorization" || route.HeaderPrefix != "Bearer " || len(route.Models) != len(c.backend.Models) {
			t.Errorf("%s route = %+v", c.host, route)
		}
		if len(plan.Files) != 2 || plan.Files[0].Path != codexManagedConfig || plan.Files[1].Path != codexModelCatalog {
			t.Fatalf("%s files = %+v", c.host, plan.Files)
		}
		settings := plan.Files[0].Content
		for _, want := range []string{`model_provider = "coop-backend"`, `base_url = "https://` + c.host + `/v1"`, `env_key = "CODEX_API_KEY"`,
			`wire_api = "responses"`, `supports_websockets = false`, `model_catalog_json = "` + codexModelCatalog + `"`, "daemon_auto_start = false", "check_for_update_on_startup = false"} {
			if !strings.Contains(settings, want) {
				t.Errorf("%s settings lack %q:\n%s", c.host, want, settings)
			}
		}
		var doc struct {
			Models []map[string]any `json:"models"`
		}
		if err := json.Unmarshal([]byte(plan.Files[1].Content), &doc); err != nil || len(doc.Models) != len(c.backend.Models) {
			t.Fatalf("%s catalog = %s, %v", c.host, plan.Files[1].Content, err)
		}
		for _, model := range doc.Models {
			alias, _ := model["slug"].(string)
			if c.backend.Models[alias] == "" || model["display_name"] != c.backend.Models[alias] {
				t.Errorf("%s catalog entry = %v", c.host, model)
			}
		}
	}
	if got := CodexBackendAlias("org/qwen3:8b"); got != "qwen3-8b" {
		t.Errorf("alias = %q, want qwen3-8b", got)
	}
}

// The trusted hop reads a request's model as an alias first, so an alias that is also another
// entry's model ID would answer a request for that ID with the wrong model.
func TestCodexBackendRefusesAnAliasThatIsAnotherModelsID(t *testing.T) {
	if _, err := CodexBackendCredential(CodexSelfHosted, "https://gpu.example.com/v1", "", map[string]string{"a": "b", "b": "c"}, nil); err == nil {
		t.Fatal("an alias equal to another entry's model ID was accepted")
	}
	if _, err := CodexBackendCredential(CodexSelfHosted, "https://gpu.example.com/v1", "", map[string]string{"a": "b", "b": "b"}, nil); err != nil {
		t.Fatalf("a model reachable by alias and by its own ID is refused: %v", err)
	}
}
