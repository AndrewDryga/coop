// Package mcp turns one shared mcp.json (the standard {"mcpServers": {...}}
// shape) into each agent's native MCP configuration:
//
//   - Antigravity: emit its mcp_config.json (serverUrl/command), headers filled at launch.
//   - Codex/Grok: emit their provider-specific [mcp_servers.*] tables in config.toml.
//   - ACP:    pass the servers to session/new, which takes them as a parameter.
//
// An ACP adapter takes no flags, so a file it could be pointed at is no use to it. The claude
// CLI needs no translation at all — it reads mcp.json directly via --mcp-config.
//
// The generated files are written on top of the user's existing config (never mutating it).
// When shared MCP is active, native MCP declarations are removed or refused so mcp.json remains
// the only server authority. The same generated files carry the managed-client defaults a box
// forces — no self-update check, no analytics or telemetry export — so they exist for every
// codex box, with or without shared MCP. Output is deterministic (servers sorted by
// name) so it is stable across runs and easy to test.
package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

const maxMCPConfigBytes int64 = 4 << 20

const (
	// ControllerToolsServer is reserved for the controller-owned tools
	// binding. Operator MCP configuration cannot shadow it.
	ControllerToolsServer = "controller-tools"
	// ControllerToolsTokenEnv is projected only into the session-private
	// credential environment. The shared MCP file never contains the token.
	ControllerToolsTokenEnv = "COOP_CONTROLLER_TOOLS_TOKEN"
	// TaskToolsServer is reserved for coop's own task-tools binding (internal/taskmcp): the
	// stdio server a loop box reaches its task queue through. Operator MCP configuration cannot
	// shadow it either.
	TaskToolsServer = "coop-tasks"
)

// server is the typed view of one entry, sufficient to emit native TOML and the ACP parameter.
// Headers is the canonical HTTP-auth field every client reads, each in its own spelling: Claude
// and Grok expand the values themselves, Antigravity gets them filled at launch, and Codex splits them into a literal table and a
// variable-name table (writeTOMLRemoteAuth). Type distinguishes "sse" from the "http" default; it
// is absent on a stdio server and must stay absent in the ACP shape (see acpServer).
type server struct {
	Type              string         `json:"type"`
	Command           string         `json:"command"`
	Args              []string       `json:"args"`
	Env               map[string]any `json:"env"`
	URL               string         `json:"url"`
	Headers           map[string]any `json:"headers"`
	BearerTokenEnvVar string         `json:"bearer_token_env_var"`
}

// CodexManagedDefaults opens every generated config.toml: the managed client never checks for
// its own update and exports no analytics, metrics, logs or traces. The keys are codex 0.153.4's
// (developers.openai.com/codex/config-reference: the update check "set to false only when updates
// are centrally managed", the metrics exporter otherwise defaulting to statsig). Leading, because
// a bare top-level key has to precede every table header; dotted, so one block covers all three.
const CodexManagedDefaults = `# co:op box defaults: a managed client neither self-updates nor exports analytics or telemetry.
check_for_update_on_startup = false
analytics.enabled = false
otel.exporter = "none"
otel.metrics_exporter = "none"
otel.trace_exporter = "none"
`

// managedTOML is one client's box-only defaults: the block that defines them and the top-level
// keys it owns. The host's own value for any of those keys is removed from the box copy — TOML
// allows one definition — and never rewritten.
type managedTOML struct {
	block            string
	keys             []string
	featureOverrides map[string]any
}

var codexManaged = managedTOML{block: CodexManagedDefaults, keys: []string{"analytics", "check_for_update_on_startup", "otel"}}

// GenerateCodex builds the config.toml mounted inside a codex box: the managed defaults, then the
// user's existing config kept byte for byte minus what the box owns — the managed keys, and its
// own [mcp_servers.*] tables when shared MCP is active (mcp.json is authoritative then) — then the
// shared servers. An empty mcpFile means no shared MCP: the native servers stay.
func GenerateCodex(mcpFile, existing string) (string, []string, error) {
	return generateTOML(mcpFile, existing, nil, codexManaged, codexHeaders)
}

// A controller job's Codex syncs nothing at start that its first prompt would list. The curated
// plugin store (plugins, remote plugins, apps and their suggestions) is synced when Codex starts,
// and a session's first prompt listed whichever plugins had arrived by then, so no two of a
// controller's sessions shared a prompt prefix the provider could cache: every routing call cached
// Codex's own instructions and none of the caller's. A headless job has no use for them anyway.
var codexControllerJobManaged = managedTOML{
	block: CodexManagedDefaults,
	keys:  append(append([]string{}, codexManaged.keys...), "features"),
	featureOverrides: map[string]any{
		"plugins": false, "remote_plugin": false, "recommended_plugins": false,
		"apps": false, "tool_suggest": false,
	},
}

// GenerateCodexControllerJob is GenerateCodex for a controller job's box: the same config with
// the plugin features off. Unrelated host features keep their values in the box copy.
func GenerateCodexControllerJob(mcpFile, existing string) (string, []string, error) {
	return generateTOML(mcpFile, existing, nil, codexControllerJobManaged, codexHeaders)
}

// GenerateGrokSnapshot renders the selected settings without reopening
// the history home while project servers are being composed.
func GenerateGrokSnapshot(mcpFile, existing, body string) (string, []string, error) {
	return generateTOML(mcpFile, existing, &body, managedTOML{}, grokHeaders)
}

func ValidateGrokSettings(path string, shared bool) error {
	_, _, err := keepNative(path, nil, shared, nil)
	return err
}

// GenerateGrok emits the shared servers in Grok's [mcp_servers.*] shape. Grok reads HTTP headers
// directly and expands ${VAR} references in them, so bearer_token_env_var becomes an Authorization
// header while its value stays in the captured runtime environment. No managed block: Grok's
// update and telemetry controls are unverified, and an unknown key could refuse the whole file.
func GenerateGrok(mcpFile, existing string) (string, []string, error) {
	return generateTOML(mcpFile, existing, nil, managedTOML{}, grokHeaders)
}

// GenerateAntigravity builds agy's mcp_config.json from the shared servers: serverUrl for a remote
// server (agy speaks streamable HTTP, not legacy SSE), command/args/env for a local one. agy sends a
// header value exactly as written — it expands no ${VAR} — so headers keep their references here and
// the box fills them at launch (ResolveHeaderReferences); the names come back as required env.
func GenerateAntigravity(mcpFile string) (string, []string, error) {
	servers, err := loadServersTyped(mcpFile)
	if err != nil {
		return "", nil, err
	}
	out := map[string]any{}
	var requiredEnv []string
	for _, name := range sortedKeys(servers) {
		s := servers[name]
		switch {
		case s.URL != "":
			if s.Type == "sse" {
				return "", nil, fmt.Errorf("MCP server %q is declared SSE, which Antigravity CLI does not speak — give it a streamable HTTP url, or remove it from the shared configuration when only Antigravity reads it", name)
			}
			def := map[string]any{"serverUrl": s.URL}
			headers := maps.Clone(s.Headers)
			if s.BearerTokenEnvVar != "" {
				if headers == nil {
					headers = map[string]any{}
				}
				headers["Authorization"] = "Bearer ${" + s.BearerTokenEnvVar + "}"
			}
			if len(headers) > 0 {
				names, err := headerEnvNames(name, headers)
				if err != nil {
					return "", nil, err
				}
				requiredEnv = append(requiredEnv, names...)
				rendered := map[string]any{}
				for key, value := range headers {
					rendered[key] = envValueString(value)
				}
				def["headers"] = rendered
			}
			out[name] = def
		case s.Command != "":
			def := map[string]any{"command": s.Command}
			if len(s.Args) > 0 {
				def["args"] = s.Args
			}
			if len(s.Env) > 0 {
				env := map[string]any{}
				for key, value := range s.Env {
					env[key] = envValueString(value)
				}
				def["env"] = env
			}
			out[name] = def
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"mcpServers": out}); err != nil {
		return "", nil, err
	}
	sort.Strings(requiredEnv)
	return buf.String(), slices.Compact(requiredEnv), nil
}

// ResolveHeaderReferences fills every ${NAME} in a generated config's header values from lookup, for
// a client that sends header values as written. A name lookup cannot answer refuses the config: a
// server must not start with a half-written credential.
func ResolveHeaderReferences(content string, lookup func(string) (string, bool)) (string, error) {
	var doc map[string]map[string]map[string]any
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		return "", fmt.Errorf("parse generated MCP config: %w", err)
	}
	for _, name := range sortedKeys(doc["mcpServers"]) {
		headers, _ := doc["mcpServers"][name]["headers"].(map[string]any)
		for _, key := range sortedKeys(headers) {
			value, _ := headers[key].(string)
			var replacements []string
			for _, reference := range headerReferences(value) {
				resolved, ok := lookup(reference)
				if !ok || resolved == "" {
					return "", fmt.Errorf("MCP server %q header %q needs %s, which this box does not carry", name, key, reference)
				}
				replacements = append(replacements, "${"+reference+"}", resolved)
			}
			// One pass over the original: a value may itself contain reference syntax.
			headers[key] = strings.NewReplacer(replacements...).Replace(value)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// headerDialect is how one client's config expresses a remote server's HTTP authentication. The
// shared mcp.json says it one way; each client accepts its own, and the difference is not cosmetic:
// Grok expands ${VAR} inside a header value, while Codex wants the variable NAME in a separate
// table so no value ever reaches the file.
type headerDialect int

const (
	// grokHeaders: [mcp_servers.<name>.headers] with ${VAR} expansion, and `type` carried through
	// so a legacy SSE server stays SSE (`grok mcp add -t sse` writes exactly that).
	grokHeaders headerDialect = iota
	// codexHeaders: [mcp_servers.<name>.http_headers] for literal values and
	// [mcp_servers.<name>.env_http_headers] for variable names, both accepted by the pinned client
	// alongside bearer_token_env_var. Qualified against codex-cli 0.153.4 with `codex mcp get`.
	codexHeaders
)

// GenerateCodexSnapshot renders the same settings as the file-based callers
// from one already captured input, including the explicitly empty case.
func GenerateCodexSnapshot(mcpFile, existing, body string, controller bool) (string, []string, error) {
	managed := codexManaged
	if controller {
		managed = codexControllerJobManaged
	}
	return generateTOML(mcpFile, existing, &body, managed, codexHeaders)
}

// ValidateCodexSettings retains the existing errors for malformed native
// configuration without copying the candidate into a launch.
func ValidateCodexSettings(path string, shared bool) error {
	_, _, err := keepNative(path, nil, shared, codexManaged.keys)
	return err
}

func generateTOML(mcpFile, existing string, snapshot *string, managed managedTOML, dialect headerDialect) (string, []string, error) {
	var servers map[string]server
	if mcpFile != "" {
		var err error
		if servers, err = loadServersTyped(mcpFile); err != nil {
			return "", nil, err
		}
	}
	native, removed, err := keepNative(existing, snapshot, mcpFile != "", managed.keys)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	var requiredEnv []string
	b.WriteString(managed.block)
	if native != "" {
		separateTOMLBlock(&b)
		b.WriteString(native)
	}
	if managed.featureOverrides != nil {
		features, _ := removed["features"].(map[string]any)
		if features == nil {
			features = map[string]any{}
		}
		for key, value := range managed.featureOverrides {
			features[key] = value
		}
		featureBlock, err := toml.Marshal(map[string]any{"features": features})
		if err != nil {
			return "", nil, fmt.Errorf("encode controller features: %w", err)
		}
		separateTOMLBlock(&b)
		b.Write(featureBlock)
	}
	for _, name := range sortedKeys(servers) {
		server := servers[name]
		if server.URL == "" && server.Command == "" {
			continue
		}
		separateTOMLBlock(&b)
		required, err := writeTOMLServer(&b, name, server, dialect)
		if err != nil {
			return "", nil, err
		}
		requiredEnv = append(requiredEnv, required...)
	}
	sort.Strings(requiredEnv)
	return b.String(), slices.Compact(requiredEnv), nil
}

func separateTOMLBlock(b *strings.Builder) {
	if b.Len() == 0 {
		return
	}
	s := b.String()
	switch {
	case strings.HasSuffix(s, "\n\n"):
	case strings.HasSuffix(s, "\n"):
		b.WriteByte('\n')
	default:
		b.WriteString("\n\n")
	}
}

// SessionServers describes the child's two sources of MCP tools. Only Forwarded
// travels over ACP. Native names prevent an editor from forwarding a second
// definition for a server the adapter already reads from its mounted config.
type SessionServers struct {
	Forwarded            []map[string]any `json:"mcpServers"`
	NativeNames          []string         `json:"nativeMCPServerNames,omitempty"`
	UnderscoreWhitespace bool             `json:"underscoreWhitespace,omitempty"`
	// ProjectNames are the forwarded or native servers that came from the project's mcp:. The
	// editor's own server of the same name wins against one of them, since a repository never
	// replaces a server the person configured.
	ProjectNames []string `json:"projectMCPServerNames,omitempty"`
	// Omitted are the shared servers this session does without, for the editor to say so.
	Omitted []OmittedServer `json:"omittedMCPServers,omitempty"`
}

// OmittedServer is a shared server left out because a variable it authenticates with has no value.
type OmittedServer struct {
	Name     string `json:"name"`
	Variable string `json:"variable"`
}

// WireName matches an editor definition with the identity its adapter will use.
func (s SessionServers) WireName(name string) string {
	if !s.UnderscoreWhitespace {
		return name
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, name)
}

// ACPServers renders the shared servers as the list an ACP session/new (and the identical
// session/load) carries in its "mcpServers" parameter. The adapter is the only consumer, and it
// wants name/value PAIR LISTS where mcp.json has objects, so this is a translation, not a
// passthrough (verified against @agentclientprotocol/claude-agent-acp 0.101.0 / SDK 2.4.0's v1 schema):
//
//	http/sse: {"type":"http"|"sse","name":…,"url":…,"headers":[{"name":…,"value":…}]}
//	stdio:    {"name":…,"command":…,"args":[…],"env":[{"name":…,"value":…}]}
//
// These arrays are required even when empty: the v1 wire schema silently drops a server that
// omits them, before it reaches the adapter.
//
// lookupEnv resolves bearer_token_env_var, which the adapter has no equivalent for — it accepts
// inline headers only — so the token is read here and sent as Authorization. A server whose token
// does not resolve is DROPPED, and returned as omitted: the adapter would otherwise hold an unauthenticated tool the model
// spends its turn getting 401s from. A missing mcpFile, or one with no servers, is an empty list
// and no error, unlike the file generators: an agent that gets no MCP still runs.
func ACPServers(mcpFile string, lookupEnv func(string) (string, bool)) (out []map[string]any, omitted []OmittedServer, err error) {
	out = []map[string]any{}
	if mcpFile == "" {
		return out, nil, nil
	}
	_, servers, present, err := loadServerViewsOptional(mcpFile)
	if err != nil {
		return nil, nil, err
	}
	if !present {
		return out, nil, nil
	}
	for _, name := range sortedKeys(servers) {
		rendered, unset := acpServer(name, servers[name], lookupEnv)
		if rendered != nil {
			out = append(out, rendered)
		} else if unset != "" {
			omitted = append(omitted, OmittedServer{Name: name, Variable: unset})
		}
	}
	return out, omitted, nil
}

// acpServer renders one entry, or nil for one the adapter must not be given, with the variable that
// has no value when that is why.
func acpServer(name string, s server, lookupEnv func(string) (string, bool)) (rendered map[string]any, unset string) {
	switch {
	case s.URL != "":
		headers := make([]map[string]any, 0, len(s.Headers)+1)
		for _, key := range sortedKeys(s.Headers) {
			// An adapter takes inline headers only: it hands the value on as written, so a
			// `${VAR}` left in one travels upstream as those characters. Resolve it here, from
			// the same environment the bearer token below is read from, and drop a server whose
			// variable has no value rather than authenticate it with the reference itself.
			value, unset, ok := resolveHeaderReferences(envValueString(s.Headers[key]), lookupEnv)
			if !ok {
				return nil, unset // unauthenticatable — see ACPServers
			}
			headers = append(headers, map[string]any{"name": key, "value": value})
		}
		if s.BearerTokenEnvVar != "" {
			token := ""
			if lookupEnv != nil {
				token, _ = lookupEnv(s.BearerTokenEnvVar)
			}
			if strings.TrimSpace(token) == "" {
				return nil, s.BearerTokenEnvVar // unauthenticatable — see ACPServers
			}
			headers = append(headers, map[string]any{"name": "Authorization", "value": "Bearer " + token})
		}
		// "type" is what tells the adapter this is a remote server at all; without it the entry
		// falls through to its stdio arm and becomes a server with no command.
		transport := "http"
		if s.Type == "sse" {
			transport = "sse"
		}
		return map[string]any{"type": transport, "name": name, "url": s.URL, "headers": headers}, ""
	case s.Command != "":
		// No "type" key: the adapter reads a stdio server by the ABSENCE of one, so declaring
		// the "stdio" that mcp.json is entitled to write would drop the server silently.
		args := s.Args
		if args == nil {
			args = []string{}
		}
		env := make([]map[string]any, 0, len(s.Env))
		for _, key := range sortedKeys(s.Env) {
			env = append(env, map[string]any{"name": key, "value": envValueString(s.Env[key])})
		}
		return map[string]any{"name": name, "command": s.Command, "args": args, "env": env}, ""
	}
	// No transport — skip this malformed/empty entry, as the native TOML writer does.
	return nil, ""
}

// envValueString renders an MCP env value as the string Codex (and the shell) will see. MCP env is
// string→string, but JSON numbers decode to float64, and fmt.Sprint gives a float64 scientific
// notation (12345 → fine, but a big value → "1.23e+19"). Format floats with 'f' so a numeric env
// value renders as plain digits (a port "8080", not "8080" via "8.08e+03"). Non-numbers pass through.
func envValueString(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func writeTOMLServer(b *strings.Builder, name string, s server, dialect headerDialect) ([]string, error) {
	if s.URL == "" && s.Command == "" {
		// No transport — skip this malformed/empty entry rather than emit a bodyless
		// [mcp_servers.<name>] table, which Codex may reject and so break ALL its MCP servers.
		return nil, nil
	}
	if s.URL != "" && dialect == codexHeaders && s.Type == "sse" {
		// The pinned client accepts `transport = "sse"` and then reports the server as
		// streamable_http, with no warning — verified with `codex mcp get` on codex-cli 0.153.4.
		// A server that speaks only SSE would fail every call for a reason nobody could see, so the
		// refusal has to be Coop's; the client will not make it.
		return nil, fmt.Errorf("MCP server %q is declared SSE, which Codex silently treats as streamable HTTP — give it a streamable HTTP url, or remove it from the shared configuration when only Codex is affected", name)
	}
	fmt.Fprintf(b, "[mcp_servers.%s]\n", tomlKey(name))
	switch {
	case s.URL != "": // remote server
		fmt.Fprintf(b, "url = %s\n", tomlString(s.URL))
		if dialect == codexHeaders && name == ControllerToolsServer {
			// Controller calls can wait 75s for downstream recovery; Codex defaults to 60s.
			b.WriteString("tool_timeout_sec = 90\n")
		}
		if dialect == grokHeaders && s.Type == "sse" {
			// Grok speaks SSE for real: `grok mcp add <url> -t sse` writes this exact key. Dropping
			// it would quietly downgrade the server to streamable HTTP.
			fmt.Fprintf(b, "type = %s\n", tomlString(s.Type))
		}
		return writeTOMLRemoteAuth(b, name, s, dialect)
	case s.Command != "": // stdio server
		fmt.Fprintf(b, "command = %s\n", tomlString(s.Command))
		if len(s.Args) > 0 {
			fmt.Fprintf(b, "args = %s\n", tomlStringArray(s.Args))
		}
		if len(s.Env) > 0 {
			b.WriteString("\n")
			fmt.Fprintf(b, "[mcp_servers.%s.env]\n", tomlKey(name))
			for _, k := range sortedKeys(s.Env) {
				fmt.Fprintf(b, "%s = %s\n", tomlKey(k), tomlString(envValueString(s.Env[k])))
			}
		}
	}
	return nil, nil
}

// writeTOMLRemoteAuth renders one remote server's authentication in the client's own dialect, and
// returns the environment variable names the box must carry for it to work.
func writeTOMLRemoteAuth(b *strings.Builder, name string, s server, dialect headerDialect) ([]string, error) {
	if dialect == grokHeaders {
		headers := maps.Clone(s.Headers)
		if s.BearerTokenEnvVar != "" {
			if headers == nil {
				headers = map[string]any{}
			}
			headers["Authorization"] = "Bearer ${" + s.BearerTokenEnvVar + "}"
		}
		if len(headers) > 0 {
			b.WriteByte('\n')
			fmt.Fprintf(b, "[mcp_servers.%s.headers]\n", tomlKey(name))
			for _, key := range sortedKeys(headers) {
				fmt.Fprintf(b, "%s = %s\n", tomlKey(key), tomlString(envValueString(headers[key])))
			}
		}
		// Every header variable is required, as for Codex: an unset one would be sent as the
		// literal text, and the launch freezes each value between start and use.
		return headerEnvNames(name, headers)
	}

	// Codex. Its two header tables are exclusive per header: a literal value goes in http_headers,
	// and a value that is EXACTLY one ${VAR} goes in env_http_headers as the variable's name, so the
	// secret never enters the generated file. It has no way to compose the two, so a value that
	// mixes literal text with a reference is refused rather than flattened into a literal that would
	// send the characters "${TOKEN}" upstream as if they were the token.
	var required []string
	literal := map[string]string{}
	fromEnv := map[string]string{}
	for _, key := range sortedKeys(s.Headers) {
		value := envValueString(s.Headers[key])
		reference, shape := envReference(value)
		switch shape {
		case referenceExact:
			fromEnv[key] = reference
			required = append(required, reference)
		case referenceBadName:
			return nil, fmt.Errorf("MCP server %q header %q refers to %q, which is not a usable variable name — use upper-case letters, digits and underscores, starting with a letter or underscore", name, key, reference)
		case referenceMixed:
			return nil, fmt.Errorf("MCP server %q header %q mixes text with an environment reference, which Codex cannot express; use bearer_token_env_var, or make the whole value one ${VARIABLE}", name, key)
		default:
			literal[key] = value
		}
	}
	if s.BearerTokenEnvVar != "" {
		fmt.Fprintf(b, "bearer_token_env_var = %s\n", tomlString(s.BearerTokenEnvVar))
		required = append(required, s.BearerTokenEnvVar)
	}
	writeTOMLHeaderTable(b, name, "http_headers", literal)
	writeTOMLHeaderTable(b, name, "env_http_headers", fromEnv)
	return required, nil
}

func writeTOMLHeaderTable(b *strings.Builder, server, table string, values map[string]string) {
	if len(values) == 0 {
		return
	}
	b.WriteByte('\n')
	fmt.Fprintf(b, "[mcp_servers.%s.%s]\n", tomlKey(server), table)
	for _, key := range sortedKeys(values) {
		fmt.Fprintf(b, "%s = %s\n", tomlKey(key), tomlString(values[key]))
	}
}

// referenceShape is what a header value turned out to be. The three failures are different
// mistakes and deserve different sentences: somebody who wrote "${token}" already made the value one
// reference, and telling them to "make the whole value one ${VARIABLE}" answers a question they did
// not ask.
type referenceShape int

const (
	referenceNone    referenceShape = iota // a plain literal
	referenceExact                         // exactly one ${VARIABLE}, usable as a variable name
	referenceBadName                       // exactly one ${...}, but not a usable variable name
	referenceMixed                         // literal text around a reference
)

// resolveHeaderReferences replaces every ${VAR} in a header value with what lookupEnv answers,
// keeping the literal text around it. ok is false when a reference, unset, has no usable value: the caller
// must then drop that server, because sending the reference itself authenticates nothing and looks
// to the server like a malformed credential.
func resolveHeaderReferences(value string, lookupEnv func(string) (string, bool)) (resolved, unset string, ok bool) {
	var replacements []string
	for _, name := range headerReferences(value) {
		resolved := ""
		if lookupEnv != nil {
			resolved, _ = lookupEnv(name)
		}
		if strings.TrimSpace(resolved) == "" {
			return "", name, false
		}
		replacements = append(replacements, "${"+name+"}", resolved)
	}
	// Replace only the original template: a secret may itself contain reference syntax.
	return strings.NewReplacer(replacements...).Replace(value), "", true
}

// headerEnvNames lists every ${VARIABLE} one server's headers name, so a launch refuses an
// unset one and freezes its value instead of the client sending the literal characters upstream
// (Antigravity, which expands nothing) or dropping the header (Codex). A reference that is not a usable variable name is
// refused, as Codex refuses it.
func headerEnvNames(server string, headers map[string]any) ([]string, error) {
	var names []string
	for _, key := range sortedKeys(headers) {
		for _, name := range headerReferences(envValueString(headers[key])) {
			if !validBearerReference(name) {
				return nil, fmt.Errorf("MCP server %q header %q refers to %q, which is not a usable variable name — use upper-case letters, digits and underscores, starting with a letter or underscore", server, key, name)
			}
			names = append(names, name)
		}
	}
	return names, nil
}

// envReference classifies a header value, returning the referenced name when there is one.
// "${TOKEN}" is a reference Codex can resolve itself; "Bearer ${TOKEN}" is not.
func envReference(value string) (string, referenceShape) {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "${") || !strings.HasSuffix(trimmed, "}") {
		if strings.Contains(trimmed, "${") {
			return "", referenceMixed
		}
		return "", referenceNone
	}
	name := trimmed[2 : len(trimmed)-1]
	if strings.Contains(name, "${") || strings.Contains(name, "}") {
		return "", referenceMixed // two references, or a reference inside other text
	}
	if !validBearerReference(name) {
		return name, referenceBadName
	}
	return name, referenceExact
}

// keepNative returns the user's native TOML minus the managed keys and, when stripMCP, its
// canonical bare [mcp_servers.*] tables. Every retained byte stays verbatim, and the removal is
// proven by re-parsing: exactly those keys are gone and nothing else changed. A spelling the
// textual strip cannot remove (a quoted or dotted table name, an array table) fails closed instead
// of surviving beside the generated authority. Only an initially absent path is an empty config.
func keepNative(path string, snapshot *string, stripMCP bool, managedKeys []string) (string, map[string]any, error) {
	if path == "" {
		return "", nil, nil
	}
	var data []byte
	if snapshot != nil {
		data = []byte(*snapshot)
	} else {
		var err error
		data, err = readNativeConfig(path)
		if err != nil || data == nil {
			return "", nil, err
		}
	}
	original, err := parseTOML(path, data)
	if err != nil {
		return "", nil, err
	}
	var managed []string
	removed := map[string]any{}
	for _, key := range managedKeys {
		if value, present := original[key]; present {
			managed = append(managed, key)
			removed[key] = value
			delete(original, key)
		}
	}
	_, hasMCP := original["mcp_servers"]
	stripMCP = stripMCP && hasMCP
	if stripMCP {
		delete(original, "mcp_servers")
	}
	if len(managed) == 0 && !stripMCP {
		return string(data), removed, nil
	}
	kept := data
	if stripMCP {
		kept = stripCanonicalMCP(kept)
	}
	if len(managed) > 0 {
		kept = stripManagedKeys(kept, managed)
	}
	remaining, err := parseTOML(path, kept)
	if err != nil {
		if stripMCP {
			return "", nil, unsupportedNativeMCP(path)
		}
		return "", nil, unsupportedManagedKey(path, strings.Join(managed, ", "))
	}
	if _, stillPresent := remaining["mcp_servers"]; stripMCP && stillPresent {
		return "", nil, unsupportedNativeMCP(path)
	}
	for _, key := range managed {
		if _, stillPresent := remaining[key]; stillPresent {
			return "", nil, unsupportedManagedKey(path, key)
		}
	}
	if !tomlSemanticEqual(original, remaining) {
		if stripMCP {
			return "", nil, unsupportedNativeMCP(path)
		}
		return "", nil, unsupportedManagedKey(path, strings.Join(managed, ", "))
	}
	return string(kept), removed, nil
}

func readNativeConfig(path string) ([]byte, error) {
	data, _, err := readConfigFile(path, "native MCP config")
	return data, err
}

// readConfigFile is the one host-file boundary for shared MCP and native adapter configuration.
// It does not follow the final symlink, never blocks on a special file, and bounds the exact bytes
// captured from the descriptor it validated. Only a path missing at the initial observation is
// inert; every other inspection, open, or read failure must stop projection.
func readConfigFile(path, kind string) ([]byte, bool, error) {
	return readConfigFileWith(path, kind, func(path string) (*os.File, error) {
		return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	}, io.ReadAll)
}

func readConfigFileWith(path, kind string, open func(string) (*os.File, error), read func(io.Reader) ([]byte, error)) ([]byte, bool, error) {
	initial, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("inspect %s %s: %w", kind, path, err)
	}
	if initial.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%s %s is a symbolic link", kind, path)
	}
	if !initial.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s %s is not a regular file", kind, path)
	}
	f, err := open(path)
	if err != nil {
		return nil, false, fmt.Errorf("open %s %s: %w", kind, path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("inspect opened %s %s: %w", kind, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s %s is not a regular file", kind, path)
	}
	if info.Size() > maxMCPConfigBytes {
		return nil, false, fmt.Errorf("%s %s exceeds the %d-byte limit", kind, path, maxMCPConfigBytes)
	}
	data, err := read(io.LimitReader(f, maxMCPConfigBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s %s: %w", kind, path, err)
	}
	if int64(len(data)) > maxMCPConfigBytes {
		return nil, false, fmt.Errorf("%s %s exceeds the %d-byte limit", kind, path, maxMCPConfigBytes)
	}
	return data, true, nil
}

func parseTOML(path string, data []byte) (map[string]any, error) {
	root := map[string]any{}
	if err := toml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("existing %s is not valid TOML: %w", path, err)
	}
	return root, nil
}

func stripCanonicalMCP(data []byte) []byte {
	var kept bytes.Buffer
	skip := false
	for len(data) > 0 {
		n := bytes.IndexByte(data, '\n')
		if n < 0 {
			n = len(data)
		} else {
			n++
		}
		line := data[:n]
		data = data[n:]
		if s := strings.TrimSpace(string(line)); strings.HasPrefix(s, "[") {
			skip = strings.HasPrefix(s, "[mcp_servers.") || strings.HasPrefix(s, "[mcp_servers]")
		}
		if !skip {
			kept.Write(line)
		}
	}
	return kept.Bytes()
}

// stripManagedKeys drops the bare spellings of the keys named: their table blocks (`[key]`,
// `[key.…]`, up to the next header) and, before the first header, their top-level lines
// (`key = …`, `key.x = …`). Textual, like stripCanonicalMCP; keepNative proves the result.
func stripManagedKeys(data []byte, keys []string) []byte {
	var kept bytes.Buffer
	skip, inTable := false, false
	for len(data) > 0 {
		n := bytes.IndexByte(data, '\n')
		if n < 0 {
			n = len(data)
		} else {
			n++
		}
		line := data[:n]
		data = data[n:]
		s := strings.TrimSpace(string(line))
		if strings.HasPrefix(s, "[") {
			inTable, skip = true, false
			for _, key := range keys {
				if strings.HasPrefix(s, "["+key+"]") || strings.HasPrefix(s, "["+key+".") {
					skip = true
				}
			}
		} else if !inTable && topLevelLineOf(s, keys) {
			continue
		}
		if !skip {
			kept.Write(line)
		}
	}
	return kept.Bytes()
}

// topLevelLineOf reports whether a top-level line assigns one of keys, bare (`key = …`) or dotted
// (`key.x = …`); a longer key sharing the prefix (`key_backup = …`) is not it.
func topLevelLineOf(s string, keys []string) bool {
	for _, key := range keys {
		rest, ok := strings.CutPrefix(s, key)
		if ok && (strings.HasPrefix(rest, ".") || strings.HasPrefix(strings.TrimLeft(rest, " \t"), "=")) {
			return true
		}
	}
	return false
}

func unsupportedNativeMCP(path string) error {
	return fmt.Errorf("native MCP config %s uses an mcp_servers form co:op cannot safely remove — move those servers to the active shared MCP file (COOP_MCP_FILE) and remove the native declaration", path)
}

func unsupportedManagedKey(path, key string) error {
	return fmt.Errorf("native codex config %s sets %s in a form co:op cannot safely replace — a co:op box sets its own update, analytics and telemetry values; spell it as a bare key or [table] on the host, or remove it", path, key)
}

func tomlSemanticEqual(a, b any) bool {
	return tomlValueEqual(reflect.ValueOf(a), reflect.ValueOf(b))
}

func tomlValueEqual(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() {
		return a.IsValid() == b.IsValid()
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface:
		return tomlValueEqual(a.Elem(), b.Elem())
	case reflect.Map:
		if a.Len() != b.Len() {
			return false
		}
		for _, key := range a.MapKeys() {
			if other := b.MapIndex(key); !other.IsValid() || !tomlValueEqual(a.MapIndex(key), other) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		for i := 0; i < a.Len(); i++ {
			if !tomlValueEqual(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Float32, reflect.Float64:
		return a.Float() == b.Float() || (math.IsNaN(a.Float()) && math.IsNaN(b.Float()))
	default:
		return reflect.DeepEqual(a.Interface(), b.Interface())
	}
}

func loadServersTyped(path string) (map[string]server, error) {
	_, servers, err := loadServerViews(path)
	return servers, err
}

// ReadValidatedSnapshot captures the exact shared mcp.json bytes and validates the server views
// every adapter relies on. Missing files and files with no servers are inert; a present malformed
// or ambiguous authority fails closed before a box can mount or render it.
func ReadValidatedSnapshot(path string) ([]byte, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	data, present, err := readConfigFile(path, "shared MCP config")
	if err != nil {
		return nil, false, err
	}
	if !present {
		return nil, false, nil
	}
	_, servers, err := loadServerViewsData(path, data)
	if err != nil {
		return nil, false, err
	}
	if len(servers) == 0 {
		return nil, false, nil
	}
	// Coop's broker hands a box its stand-ins under this prefix; an operator's reference to one
	// could read a substitute as its token, or collide with a route's.
	for _, name := range sortedKeys(servers) {
		references := []string{servers[name].BearerTokenEnvVar}
		for _, value := range servers[name].Headers {
			references = append(references, headerReferences(envValueString(value))...)
		}
		for _, reference := range references {
			if strings.HasPrefix(reference, BrokerTokenPrefix) {
				return nil, false, fmt.Errorf("MCP server %q refers to %s, but co:op reserves the %s prefix", name, reference, BrokerTokenPrefix)
			}
		}
	}
	return data, true, nil
}

// BindControllerTools merges the controller-owned tools server
// into an already validated shared MCP snapshot. It preserves unrelated root
// fields, rejects an operator-owned collision, and returns canonical bytes so
// every provider projection sees the same immutable server authority.
func BindControllerTools(snapshot []byte, endpoint string) ([]byte, error) {
	return bindCoopServer(snapshot, ControllerToolsServer, map[string]any{
		"type": "http", "url": endpoint,
		"bearer_token_env_var": ControllerToolsTokenEnv,
	})
}

// BindTaskTools merges coop's task-tools server into an already validated shared MCP snapshot:
// a stdio server the box reaches with `socat STDIO UNIX-CONNECT:<socketPath>` — socat ships in
// the image and needs no network, so the binding works under --network none. No token: the
// socket is mounted only into this run's box, so the mount is the authority (see the
// in-box-task-channel KB card). Same merge rules as BindControllerTools.
func BindTaskTools(snapshot []byte, socketPath string) ([]byte, error) {
	if socketPath == "" {
		return nil, errors.New("task tools binding needs the box-side socket path")
	}
	return bindCoopServer(snapshot, TaskToolsServer, map[string]any{
		"command": "socat", "args": []string{"STDIO", "UNIX-CONNECT:" + socketPath},
	})
}

// bindCoopServer adds one coop-owned server under a reserved name to the snapshot, preserving
// unrelated root fields, refusing an operator-owned collision, and returning canonical bytes so
// every provider projection sees the same immutable server authority.
func bindCoopServer(snapshot []byte, name string, server map[string]any) ([]byte, error) {
	merged, _, err := mergeServers(snapshot, map[string]any{name: server}, func(name string) error {
		return fmt.Errorf("shared MCP config reserves server %q", name)
	})
	return merged, err
}

// AddProjectServers merges a project's approved command servers into a validated shared snapshot.
// A server whose name matches one in the snapshot or in personal (the person's servers in their
// agents' own config), as ClientName compares them, is left out: the repository proposes, and a
// server the person configured is never replaced by one. skipped names those servers.
func AddProjectServers(snapshot []byte, servers map[string]any, personal []string) (merged []byte, skipped []string, err error) {
	if len(servers) == 0 {
		return snapshot, nil, nil
	}
	taken := slices.Clone(personal)
	if len(bytes.TrimSpace(snapshot)) > 0 {
		_, shared, err := loadServerViewsData("session MCP snapshot", snapshot)
		if err != nil {
			return nil, nil, err
		}
		taken = append(taken, sortedKeys(shared)...)
	}
	kept := map[string]any{}
	for _, name := range sortedKeys(servers) {
		if slices.ContainsFunc(taken, func(other string) bool { return ClientName(other) == ClientName(name) }) {
			skipped = append(skipped, name)
			continue
		}
		kept[name] = servers[name]
	}
	if len(kept) == 0 {
		return snapshot, skipped, nil
	}
	merged, _, err = mergeServers(snapshot, kept, nil)
	return merged, skipped, err
}

// ClientName is the form two server names share when a client would treat them as one: clients
// rewrite characters a tool name cannot carry, and some compare without case. Every character
// outside a-z, 0-9, _ and - becomes _.
func ClientName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '_'
	}, name)
}

// ServerNames is the names of the servers the shared file at path defines; none when it is absent.
func ServerNames(path string) ([]string, error) {
	_, servers, _, err := loadServerViewsOptional(path)
	if err != nil {
		return nil, err
	}
	return sortedKeys(servers), nil
}

// NativeServerNames is the server names an agent's own config defines: [mcp_servers.*] in a .toml
// file, mcpServers in a JSON one. Only the names are read; a file that is absent, unreadable or
// does not parse names none, since a launch reads it again under its own rules.
func NativeServerNames(path string) []string {
	data, present, err := readConfigFile(path, "native MCP config")
	if err != nil || !present {
		return nil
	}
	return NativeServerNamesFromBytes(path, data)
}

// NativeServerNamesFromBytes checks the same settings snapshot the client will read.
func NativeServerNamesFromBytes(path string, data []byte) []string {
	if strings.HasSuffix(path, ".toml") {
		var doc struct {
			Servers map[string]any `toml:"mcp_servers"`
		}
		if toml.Unmarshal(data, &doc) != nil {
			return nil
		}
		return sortedKeys(doc.Servers)
	}
	var doc struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	return sortedKeys(doc.Servers)
}

// mergeServers adds servers to the snapshot, preserving unrelated root fields. A name the snapshot
// already has is refused through clash, or skipped and returned when clash is nil.
func mergeServers(snapshot []byte, servers map[string]any, clash func(string) error) ([]byte, []string, error) {
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(snapshot)) > 0 {
		if _, _, err := loadServerViewsData("session MCP snapshot", snapshot); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(snapshot, &root); err != nil {
			return nil, nil, fmt.Errorf("parsing session MCP snapshot: %w", err)
		}
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}

	definitions := map[string]json.RawMessage{}
	if raw := root["mcpServers"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &definitions); err != nil {
			return nil, nil, fmt.Errorf("parsing session MCP snapshot mcpServers: %w", err)
		}
	}
	if definitions == nil {
		definitions = map[string]json.RawMessage{}
	}
	var skipped []string
	for _, name := range sortedKeys(servers) {
		if _, exists := definitions[name]; exists {
			if clash != nil {
				return nil, nil, clash(name)
			}
			skipped = append(skipped, name)
			continue
		}
		definition, err := json.Marshal(servers[name])
		if err != nil {
			return nil, nil, err
		}
		definitions[name] = definition
	}
	encodedDefinitions, err := json.Marshal(definitions)
	if err != nil {
		return nil, nil, err
	}
	root["mcpServers"] = encodedDefinitions
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, nil, err
	}
	if int64(len(encoded)) > maxMCPConfigBytes {
		return nil, nil, fmt.Errorf("session MCP snapshot exceeds %d bytes", maxMCPConfigBytes)
	}
	if _, _, err := loadServerViewsData("session MCP snapshot", encoded); err != nil {
		return nil, nil, err
	}
	return append(encoded, '\n'), skipped, nil
}

// loadServerViews decodes the shared authority once into both shapes its consumers need: the native
// JSON object and the projected servers, but every adapter
// crosses the same validation boundary before provider-specific rendering can interpret auth.
func loadServerViews(path string) (map[string]any, map[string]server, error) {
	raw, typed, present, err := loadServerViewsOptional(path)
	if err != nil {
		return nil, nil, err
	}
	if !present {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
	}
	return raw, typed, nil
}

func loadServerViewsOptional(path string) (map[string]any, map[string]server, bool, error) {
	data, present, err := readConfigFile(path, "shared MCP config")
	if err != nil {
		return nil, nil, false, err
	}
	if !present {
		return nil, nil, false, nil
	}
	raw, typed, err := loadServerViewsData(path, data)
	return raw, typed, true, err
}

func loadServerViewsData(path string, data []byte) (map[string]any, map[string]server, error) {
	if !utf8.Valid(data) {
		return nil, nil, fmt.Errorf("parsing %s: invalid UTF-8", path)
	}
	if err := RejectDuplicateJSONKeys(data); err != nil {
		return nil, nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	for _, key := range sortedKeys(root) {
		if strings.EqualFold(key, "mcpServers") && key != "mcpServers" {
			return nil, nil, fmt.Errorf("parsing %s: MCP root key %q must use canonical spelling %q", path, key, "mcpServers")
		}
	}
	var definitions map[string]json.RawMessage
	if raw := root["mcpServers"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &definitions); err != nil {
			return nil, nil, fmt.Errorf("parsing %s mcpServers: %w", path, err)
		}
	}
	raw := make(map[string]any, len(definitions))
	typed := make(map[string]server, len(definitions))
	for _, name := range sortedKeys(definitions) {
		definition := definitions[name]
		if err := validateCanonicalServerFields(name, definition); err != nil {
			return nil, nil, fmt.Errorf("parsing %s: %w", path, err)
		}
		var native any
		if err := json.Unmarshal(definition, &native); err != nil {
			return nil, nil, fmt.Errorf("parsing %s MCP server %q: %w", path, name, err)
		}
		var projected server
		if err := json.Unmarshal(definition, &projected); err != nil {
			return nil, nil, fmt.Errorf("parsing %s MCP server %q: %w", path, name, err)
		}
		raw[name] = native
		typed[name] = projected
	}
	if err := validateServers(typed); err != nil {
		return nil, nil, err
	}
	return raw, typed, nil
}

var canonicalServerFields = []string{
	"type", "command", "args", "env", "url", "headers", "bearer_token_env_var",
}

func validateCanonicalServerFields(name string, definition json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(definition, &fields); err != nil {
		return fmt.Errorf("MCP server %q: %w", name, err)
	}
	if fields == nil {
		return fmt.Errorf("MCP server %q must be an object", name)
	}
	for _, key := range sortedKeys(fields) {
		for _, canonical := range canonicalServerFields {
			if strings.EqualFold(key, canonical) && key != canonical {
				return fmt.Errorf("MCP server %q field %q must use canonical spelling %q", name, key, canonical)
			}
		}
	}
	return nil
}

// RejectDuplicateJSONKeys refuses an ambiguity encoding/json would otherwise resolve by silently
// keeping the last value. Direct and translated consumers must see one authority, including inside
// nested header and environment objects.
func RejectDuplicateJSONKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := walkUniqueJSONValue(decoder, "root"); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func walkUniqueJSONValue(decoder *json.Decoder, location string) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("non-string JSON object key at %s", location)
			}
			if seen[key] {
				return fmt.Errorf("duplicate JSON object key %q at %s", key, location)
			}
			seen[key] = true
			if err := walkUniqueJSONValue(decoder, location+"."+key); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case '[':
		for index := 0; decoder.More(); index++ {
			if err := walkUniqueJSONValue(decoder, fmt.Sprintf("%s[%d]", location, index)); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q at %s", delim, location)
	}
}

func validateServers(servers map[string]server) error {
	for _, name := range sortedKeys(servers) {
		s := servers[name]
		seen := make(map[string]string, len(s.Headers))
		for _, header := range sortedKeys(s.Headers) {
			folded := strings.ToLower(header)
			if prior, ok := seen[folded]; ok {
				return fmt.Errorf("MCP server %q declares duplicate case-insensitive headers %q and %q", name, prior, header)
			}
			seen[folded] = header
			if s.BearerTokenEnvVar != "" && strings.EqualFold(header, "Authorization") {
				return fmt.Errorf("MCP server %q declares both %q and bearer_token_env_var; choose one Authorization source", name, header)
			}
			if err := scalarValue(name, "header", header, s.Headers[header]); err != nil {
				return err
			}
		}
		for _, key := range sortedKeys(s.Env) {
			if err := scalarValue(name, "env", key, s.Env[key]); err != nil {
				return err
			}
		}
	}
	return nil
}

// scalarValue refuses a header or env value that is not a string, number or boolean. Rendered as
// text, null becomes "<nil>" and an object or list becomes Go syntax, which the server receives
// as the credential or setting and fails on far from the cause.
func scalarValue(server, kind, key string, value any) error {
	switch value.(type) {
	case string, float64, bool:
		return nil
	case nil:
		return fmt.Errorf("MCP server %q %s %q is null; give it a string value or remove it", server, kind, key)
	default:
		return fmt.Errorf("MCP server %q %s %q is an object or a list; give it a string value", server, kind, key)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func tomlString(s string) string {
	// Escape the control characters a TOML basic string forbids (a raw \n/\t in an env value would
	// otherwise produce invalid TOML and break the whole config), plus \ and ". Every OTHER control
	// character is escaped too: one raw \u0001 in a header name makes Codex refuse the entire
	// bootstrap configuration, so the client does not start at all — one bad character in one server
	// taking down every server is not a failure worth preserving.
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlKey renders a TOML table-name segment / bare key, quoting it when it isn't a bare key
// (^[A-Za-z0-9_-]+$). A server name with a dot would otherwise NEST the table (my.server →
// mcp_servers.my.server, a server named "server" under "my"), and one with a space would be
// invalid TOML and break every server — so coop quotes them.
func tomlKey(s string) string {
	bare := s != ""
	for _, r := range s {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
			bare = false
			break
		}
	}
	if bare {
		return s
	}
	return tomlString(s)
}

func tomlStringArray(a []string) string {
	parts := make([]string, len(a))
	for i, x := range a {
		parts[i] = tomlString(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
