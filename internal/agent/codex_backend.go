package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/pelletier/go-toml/v2"
)

// A Codex account can be bound on the host to an inference server that is not OpenAI's:
// OpenRouter, or a server the person runs. The binding lives in the account's own auth.json, so one
// record holds the endpoint, its key and its models, and the account's identity is the endpoint.
// Nothing a project, an environment file or a box supplies can change any of them.
const (
	CodexOpenRouter = "openrouter"
	CodexSelfHosted = "selfhosted"

	codexOpenRouterEndpoint = "https://openrouter.ai/api/v1"
	codexLoopbackEndpoint   = "http://127.0.0.1:11434/v1"
	// CodexLoopbackHost is the name a box uses for the host's own inference server. It is not a
	// DNS name: the run's broker terminates it and a host relay reaches the fixed loopback port.
	CodexLoopbackHost = "inference.coop.internal"
	codexKeyless      = "keyless"

	codexBackendProvider  = "coop-backend"
	codexModelCatalog     = "/etc/codex/coop-models.json"
	MaxCodexBackendModels = 1024 // OpenRouter lists several hundred, and an account can hold them all
)

type codexBackend struct {
	Endpoint string            `json:"endpoint"`
	Key      string            `json:"key,omitempty"`
	Models   map[string]string `json:"models"`
	// Windows is each exact model's context window in tokens, where the server reported one.
	Windows map[string]int64 `json:"context,omitempty"`
}

// codexHostedBackends are the hosted servers an account can be bound to by name. Each has one fixed
// endpoint and needs its own key.
var codexHostedBackends = map[string]struct{ endpoint, name string }{
	CodexOpenRouter: {codexOpenRouterEndpoint, "OpenRouter"},
}

// CodexBackendKind reports whether an account selection binds the account to another inference server.
func CodexBackendKind(selection string) bool {
	_, hosted := codexHostedBackends[selection]
	return hosted || selection == CodexSelfHosted
}

// CodexHostedEndpoint is the fixed endpoint and the name of a hosted server kind.
func CodexHostedEndpoint(kind string) (endpoint, name string, ok bool) {
	hosted, ok := codexHostedBackends[kind]
	return hosted.endpoint, hosted.name, ok
}

// CodexBackendCredential is the canonical account file for a backend account. kind is
// CodexOpenRouter or CodexSelfHosted; endpoint is ignored for a hosted kind, whose endpoint is fixed.
func CodexBackendCredential(kind, endpoint, key string, models map[string]string, windows map[string]int64) ([]byte, error) {
	if hosted, ok := codexHostedBackends[kind]; ok {
		endpoint = hosted.endpoint
	}
	return canonicalCodexCredential(codexSourceCredential{AuthMode: kind,
		Backend: &codexBackend{Endpoint: endpoint, Key: key, Models: models, Windows: windows}})
}

func mustJSON(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

// CodexBackendEndpoint is the canonical form of a self-hosted endpoint a person typed, or why it
// cannot be used.
func CodexBackendEndpoint(raw string) (string, error) {
	backend, err := codexBackendOf(CodexSelfHosted, &codexBackend{Endpoint: strings.TrimSuffix(strings.TrimSpace(raw), "/"), Models: map[string]string{"m": "m"}})
	return backend.Endpoint, err
}

// CodexBackendAlias is the alias a target can spell for an exact model ID: its last path segment,
// with every character an alias cannot hold replaced. "org/qwen3:8b" becomes "qwen3-8b".
func CodexBackendAlias(id string) string {
	name := id[strings.LastIndex(id, "/")+1:]
	return strings.Trim(strings.Map(func(r rune) rune {
		if !codexAliasRune(r) {
			return '-'
		}
		return r
	}, name), "-.")
}

// An alias is printed in commands to copy and typed in targets, so it holds only letters, digits,
// ".", "_" and "-": nothing a shell or a target reads as syntax, whatever a server lists.
func codexAliasRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
}

// CodexBackendModelOK reports whether a server's model can be saved under alias.
func CodexBackendModelOK(alias, id string) bool {
	return validCodexBackendAlias(alias) && validCodexBackendModel(id)
}

func validCodexBackendAlias(alias string) bool {
	if alias == "" || len(alias) > 128 || strings.HasPrefix(alias, "-") || strings.HasPrefix(alias, ".") {
		return false
	}
	return strings.IndexFunc(alias, func(r rune) bool { return !codexAliasRune(r) }) < 0
}

func validCodexBackendModel(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool {
		return r > unicode.MaxASCII || !unicode.IsPrint(r) || unicode.IsSpace(r) || r == '"' || r == '\\' || r == '\''
	}) < 0
}

// codexBackendOf validates one stored binding. Every refusal here holds at setup, at each read of
// the account and before each launch, because all three inspect the same record.
func codexBackendOf(kind string, stored *codexBackend) (NativeBackend, error) {
	if stored == nil {
		return NativeBackend{}, errors.New("invalid Codex backend account")
	}
	out := NativeBackend{Kind: kind, Endpoint: stored.Endpoint, Keyless: stored.Key == ""}
	hosted, isHosted := codexHostedBackends[kind]
	parsed, err := url.Parse(stored.Endpoint)
	// Only a hosted kind's own fixed endpoint may have a path other than /v1.
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" ||
		(parsed.Path != "/v1" && !(isHosted && stored.Endpoint == hosted.endpoint)) || parsed.RawPath != "" || parsed.String() != stored.Endpoint {
		return out, errors.New("a backend endpoint is a base URL that ends in /v1, with no sign-in, query or fragment")
	}
	switch {
	case isHosted:
		if stored.Endpoint != hosted.endpoint || !validNativeGrant(stored.Key) {
			return out, errors.New(hosted.name + " accounts use " + hosted.endpoint + " and their own key")
		}
		out.Host = parsed.Host
	case kind != CodexSelfHosted:
		return out, errors.New("unsupported Codex backend")
	case stored.Endpoint == codexLoopbackEndpoint:
		out.Loopback = true
	default:
		host, err := egress.NormalizeDomain(parsed.Host, false)
		if parsed.Scheme != "https" || err != nil || host != parsed.Host || codexProviderHost(host) {
			return out, errors.New("a self-hosted endpoint is " + codexLoopbackEndpoint + " or an https:// URL of your own server's name on port 443")
		}
		out.Host = host
	}
	if stored.Key != "" && (!validNativeGrant(stored.Key) || stored.Key == codexKeyless) {
		return out, errors.New("invalid backend key")
	}
	if len(stored.Models) == 0 || len(stored.Models) > MaxCodexBackendModels {
		return out, fmt.Errorf("a backend account names 1 to %d models", MaxCodexBackendModels)
	}
	out.Models = make(map[string]string, len(stored.Models))
	ids := make(map[string]bool, len(stored.Models))
	for alias, id := range stored.Models {
		if !validCodexBackendAlias(alias) || !validCodexBackendModel(id) {
			return out, fmt.Errorf("invalid backend model %q", alias)
		}
		out.Models[alias] = id
		ids[id] = true
	}
	for alias, id := range stored.Models {
		// The trusted hop looks a request's model up as an alias first, so an alias that is also
		// another entry's ID would send a request for that ID to the wrong model.
		if other, taken := stored.Models[id]; taken && id != alias && other != id {
			return out, fmt.Errorf("the alias %q is also the model ID of %q", id, alias)
		}
	}
	out.Windows = stored.Windows
	for id, window := range stored.Windows {
		if window < 1024 || window > 1<<31 || !ids[id] {
			return out, errors.New("invalid backend model context window")
		}
	}
	return out, nil
}

// codexProviderHost reports a host another sign-in method owns. A self-hosted account can never
// name one, so its key cannot reach OpenAI or OpenRouter and theirs cannot be re-bound here.
func codexProviderHost(host string) bool {
	for _, owned := range []string{"openai.com", "chatgpt.com", "openrouter.ai", "coop.internal"} {
		if host == owned || strings.HasSuffix(host, "."+owned) {
			return true
		}
	}
	return false
}

func codexBackendState(kind string, stored *codexBackend) (NativeCredentialState, error) {
	backend, err := codexBackendOf(kind, stored)
	if err != nil {
		return NativeCredentialState{}, err
	}
	access := stored.Key
	if access == "" {
		// The trusted hop still needs something to put where the box's marker was. The person's
		// own server ignores it.
		access = codexKeyless
	}
	return NativeCredentialState{Selection: kind, Principal: nativeTuple(kind, backend.Endpoint), AccessToken: access,
		Ready: true, Backend: &backend}, nil
}

// codexBackendPlan is one run's routes and public settings for a backend account. The only
// request it serves is the Responses call, and only for the account's own models: a model the
// client picks by itself, such as the editor adapter's title model, is refused at the trusted hop.
func codexBackendPlan(backend NativeBackend) (NativeBackendPlan, error) {
	host := backend.Host
	if backend.Loopback {
		host = CodexLoopbackHost
	}
	if host == "" || len(backend.Models) == 0 {
		return NativeBackendPlan{}, errors.New("invalid Codex backend account")
	}
	// The box calls the server's own base path, so the trusted hop forwards the path it matched.
	base := "/v1"
	if hosted, ok := codexHostedBackends[backend.Kind]; ok {
		parsed, err := url.Parse(hosted.endpoint)
		if err != nil || backend.Endpoint != hosted.endpoint {
			return NativeBackendPlan{}, errors.New("invalid Codex backend account")
		}
		base = parsed.Path
	}
	return NativeBackendPlan{
		Routes: []NativeBrokerRoute{{Host: host, Method: "POST", Path: base + "/responses", Header: "Authorization", HeaderPrefix: "Bearer ", Models: backend.Models}},
		Files: []SystemFile{
			{Path: codexManagedConfig, Content: codexNoUpdateChecks +
				"model_provider = \"" + codexBackendProvider + "\"\n" +
				"model_catalog_json = \"" + codexModelCatalog + "\"\n" +
				// OpenAI's hosted search tool means nothing to another server, and some refuse a
				// request that lists it.
				"web_search = \"disabled\"\n\n" +
				"[model_providers." + codexBackendProvider + "]\n" +
				"name = \"co:op backend\"\n" +
				"base_url = \"https://" + host + base + "\"\n" +
				"env_key = \"CODEX_API_KEY\"\n" +
				"wire_api = \"responses\"\n" +
				"supports_websockets = false\n\n" +
				codexManagedFeatures},
			{Path: codexModelCatalog, Content: codexBackendCatalog(backend.Models, backend.Windows)},
		},
	}, nil
}

// CodexSlotConfig keeps the common managed layer in force. Its precedence
// is higher than every home, so in a mixed run the account-specific settings
// and catalog must go in each client's read-only generated config instead.
func CodexSlotConfig(base, home string, files []SystemFile, secondary bool) ([]MCPMount, error) {
	var cfg map[string]any
	if err := toml.Unmarshal([]byte(base), &cfg); err != nil {
		return nil, err
	}
	if secondary {
		// The lead's route, defaults and priority billing are not transferable.
		for _, key := range []string{"model", "model_reasoning_effort", "service_tier", "model_provider", "model_providers", "model_catalog_json", "profile", "profiles"} {
			delete(cfg, key)
		}
	}
	var out []MCPMount
	for _, file := range files {
		switch file.Path {
		case codexManagedConfig:
			var overlay map[string]any
			if err := toml.Unmarshal([]byte(file.Content), &overlay); err != nil {
				return nil, err
			}
			for _, key := range []string{"model_provider", "model_providers", "web_search"} {
				cfg[key] = overlay[key]
			}
			cfg["model_catalog_json"] = home + "/coop-models.json"
		case codexModelCatalog:
			out = append(out, MCPMount{BoxPath: home + "/coop-models.json", Content: file.Content})
		default:
			return nil, errors.New("unexpected Codex backend file")
		}
	}
	raw, err := toml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return append([]MCPMount{{BoxPath: home + "/config.toml", Content: string(raw)}}, out...), nil
}

// codexBackendCatalog is the model catalog the box's client reads in place of OpenAI's, so each of
// the account's models has metadata and none of OpenAI's models is offered on this endpoint. A
// model goes by its alias, the one name a target, a preset and the editor's menu can all spell;
// the trusted hop sends the server the exact ID.
func codexBackendCatalog(models map[string]string, windows map[string]int64) string {
	type level struct {
		Effort      string `json:"effort"`
		Description string `json:"description"`
	}
	type entry struct {
		Slug                     string          `json:"slug"`
		DisplayName              string          `json:"display_name"`
		Description              string          `json:"description"`
		DefaultReasoningLevel    string          `json:"default_reasoning_level"`
		SupportedReasoningLevels []level         `json:"supported_reasoning_levels"`
		ShellType                string          `json:"shell_type"`
		Visibility               string          `json:"visibility"`
		SupportedInAPI           bool            `json:"supported_in_api"`
		Priority                 int             `json:"priority"`
		BaseInstructions         string          `json:"base_instructions"`
		SupportsReasoningSummary bool            `json:"supports_reasoning_summaries"`
		SupportVerbosity         bool            `json:"support_verbosity"`
		TruncationPolicy         json.RawMessage `json:"truncation_policy"`
		SupportsParallelTools    bool            `json:"supports_parallel_tool_calls"`
		ContextWindow            int64           `json:"context_window,omitempty"`
		ExperimentalTools        []string        `json:"experimental_supported_tools"`
		InputModalities          []string        `json:"input_modalities"`
	}
	var doc struct {
		Models []entry `json:"models"`
	}
	aliases := make([]string, 0, len(models))
	for alias := range models {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	if len(aliases) > 0 {
		doc.Models = make([]entry, 0, len(aliases))
	}
	levels := []level{{"low", "Lighter reasoning"}, {"medium", "Balanced reasoning"}, {"high", "Deeper reasoning"}}
	policy := json.RawMessage(`{"limit":10000,"mode":"tokens"}`)
	modalities := []string{"text"}
	for index, alias := range aliases {
		id := models[alias]
		doc.Models = append(doc.Models, entry{Slug: alias, DisplayName: id, DefaultReasoningLevel: "medium",
			SupportedReasoningLevels: levels,
			ShellType:                "shell_command", Visibility: "list", SupportedInAPI: true, Priority: index + 1,
			TruncationPolicy: policy, ContextWindow: windows[id],
			ExperimentalTools: []string{}, InputModalities: modalities})
	}
	return string(mustJSON(doc)) + "\n"
}
