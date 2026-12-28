package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// BrokerTokenPrefix names the variables that carry a broker substitute into a box. Coop owns it: a
// shared file cannot reference one, so a stand-in is never mistaken for an operator's token.
const BrokerTokenPrefix = "COOP_MCP_TOKEN_"

// BrokeredServer is where a secret-bearing server is reached from inside a box once Coop brokers
// it: the listener's URL, the Coop-owned variable holding that listener's substitute, and — for a
// header secret — the header key as the file spells it and the literal text before the secret. A
// bearer server leaves HeaderKey empty.
type BrokeredServer struct{ URL, TokenEnv, HeaderKey, Prefix string }

// SecretServer is one remote server that authenticates with a secret its box must not hold: the
// header that carries it (lower-case, as the broker names it) and its key as the file spells it,
// the literal text before the secret, the variable the secret is read from, and whether that is a
// bearer_token_env_var (an Authorization header written out reads the same on the wire, but is
// rewritten where it is written).
type SecretServer struct {
	Name, URL, Transport                string
	Header, HeaderKey, Prefix, Variable string
	Bearer                              bool
}

// UnbrokerableServer is a remote server whose secret takes a shape no single brokered header could
// carry — two secrets, text after the reference, two references in one value — with the sentence
// that says so and every variable it reads a secret from.
type UnbrokerableServer struct {
	Name, Reason string
	Variables    []string
}

// SecretServers lists a validated snapshot's remote servers that carry a secret, sorted by name: a
// bearer_token_env_var (the Authorization header after "Bearer "), or one header whose whole value
// is literal text followed by one ${VARIABLE}. A literal header is not a secret and stays as
// written. A server whose secret takes any other shape comes back in unbrokerable instead, for the
// caller to refuse or leave as it is.
func SecretServers(snapshot []byte) (servers []SecretServer, unbrokerable []UnbrokerableServer, err error) {
	if len(bytes.TrimSpace(snapshot)) == 0 {
		return nil, nil, nil
	}
	_, definitions, err := loadServerViewsData("MCP snapshot", snapshot)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(definitions)) {
		s := definitions[name]
		if s.URL == "" {
			continue
		}
		var secrets []SecretServer
		var variables []string
		reason := ""
		if s.BearerTokenEnvVar != "" {
			secrets = append(secrets, SecretServer{Header: "authorization", HeaderKey: "Authorization", Prefix: "Bearer ", Variable: s.BearerTokenEnvVar, Bearer: true})
			variables = append(variables, s.BearerTokenEnvVar)
		}
		for _, key := range slices.Sorted(maps.Keys(s.Headers)) {
			value := envValueString(s.Headers[key])
			references := headerReferences(value)
			if len(references) == 0 {
				continue
			}
			variables = append(variables, references...)
			prefix, _, _ := strings.Cut(value, "${")
			if len(references) != 1 || value != prefix+"${"+references[0]+"}" {
				reason = fmt.Sprintf("MCP server %q's %s header must be literal text then one ${VARIABLE}, so co:op can keep the secret outside the box", name, key)
				continue
			}
			secrets = append(secrets, SecretServer{Header: strings.ToLower(key), HeaderKey: key, Prefix: prefix, Variable: references[0]})
		}
		if reason == "" && len(secrets) > 1 {
			reason = fmt.Sprintf("MCP server %q carries %d secrets; co:op can keep one per server outside the box", name, len(secrets))
		}
		if reason != "" {
			slices.Sort(variables)
			unbrokerable = append(unbrokerable, UnbrokerableServer{Name: name, Reason: reason, Variables: slices.Compact(variables)})
			continue
		}
		if len(secrets) == 0 {
			continue
		}
		transport := s.Type
		if transport == "" {
			transport = "http"
		}
		secret := secrets[0]
		secret.Name, secret.URL, secret.Transport = name, s.URL, transport
		servers = append(servers, secret)
	}
	return servers, unbrokerable, nil
}

// CredentialReferences names every variable a snapshot reads a secret from — each
// bearer_token_env_var and each ${VAR} a header value refers to — sorted, once each. These are
// the values a box that keeps MCP credentials outside must never receive.
func CredentialReferences(snapshot []byte) ([]string, error) {
	if len(bytes.TrimSpace(snapshot)) == 0 {
		return nil, nil
	}
	_, servers, err := loadServerViewsData("shared MCP snapshot", snapshot)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range servers {
		if s.BearerTokenEnvVar != "" {
			names = append(names, s.BearerTokenEnvVar)
		}
		for _, value := range s.Headers {
			names = append(names, headerReferences(envValueString(value))...)
		}
	}
	sort.Strings(names)
	return slices.Compact(names), nil
}

// bearerReferenceText finds a bearer_token_env_var's value in text that no longer parses as JSON.
var bearerReferenceText = regexp.MustCompile(`"bearer_token_env_var"\s*:\s*"([^"\\]+)"`)

// ReferencedCredentialNames is CredentialReferences for a box that never loads the file: read the
// same bounded, no-follow way, names taken from whatever still parses — a broken file must not stop
// a sign-in, and a name it still spells is still kept out. One odd server entry hides no other's
// names, and from a file that is not JSON at all every name its text spells is taken. A missing
// file names nothing, but one that is there and cannot be read is an error: the names it holds
// would otherwise get through.
func ReferencedCredentialNames(path string) ([]string, error) {
	names, others, err := SplitCredentialNames(path, func(string) bool { return true })
	names = append(names, others...)
	sort.Strings(names)
	return slices.Compact(names), err
}

// SplitCredentialNames is ReferencedCredentialNames in two lists: what the servers match picks read,
// and what the others read. A name both read is in both. The names of a file that is not JSON belong
// to no server, so they all count as picked.
func SplitCredentialNames(path string, match func(server string) bool) (picked, others []string, err error) {
	data, present, err := readConfigFile(path, "shared MCP config")
	if err != nil || !present {
		return nil, nil, err
	}
	var root struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &root) != nil {
		for _, found := range bearerReferenceText.FindAllSubmatch(data, -1) {
			picked = append(picked, string(found[1]))
		}
		return append(picked, headerReferences(string(data))...), nil, nil
	}
	for server, raw := range root.MCPServers {
		var definition map[string]any
		if json.Unmarshal(raw, &definition) != nil {
			continue
		}
		var names []string
		if reference, ok := definition["bearer_token_env_var"].(string); ok && reference != "" {
			names = append(names, reference)
		}
		headers, _ := definition["headers"].(map[string]any)
		for _, value := range headers {
			if text, ok := value.(string); ok {
				names = append(names, headerReferences(text)...)
			}
		}
		if match(server) {
			picked = append(picked, names...)
		} else {
			others = append(others, names...)
		}
	}
	return picked, others, nil
}

// headerReferences returns the ${NAME} references inside one header value.
func headerReferences(value string) []string {
	var names []string
	for {
		start := strings.Index(value, "${")
		if start < 0 {
			return names
		}
		end := strings.IndexByte(value[start:], '}')
		if end < 0 {
			return names
		}
		if name := value[start+2 : start+end]; name != "" {
			names = append(names, name)
		}
		value = value[start+end+1:]
	}
}

// RouteThroughBroker points the named secret-bearing servers of a validated snapshot at Coop's
// broker: a server's url becomes its listener's, and its secret the variable holding that
// listener's substitute — the bearer_token_env_var itself, or the secret header's ${…} with its
// prefix kept. Every other field, and every other server, is kept byte for byte.
func RouteThroughBroker(snapshot []byte, routes map[string]BrokeredServer) ([]byte, error) {
	if len(routes) == 0 {
		return snapshot, nil
	}
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(snapshot, &root); err != nil {
		return nil, fmt.Errorf("parsing MCP snapshot: %w", err)
	}
	definitions := map[string]json.RawMessage{}
	if err := json.Unmarshal(root["mcpServers"], &definitions); err != nil {
		return nil, fmt.Errorf("parsing MCP snapshot mcpServers: %w", err)
	}
	for name, route := range routes {
		fields := map[string]json.RawMessage{}
		if raw, ok := definitions[name]; !ok || json.Unmarshal(raw, &fields) != nil {
			return nil, fmt.Errorf("MCP snapshot has no server %q to route", name)
		}
		fields["url"], _ = json.Marshal(route.URL)
		if route.HeaderKey == "" {
			if _, bearer := fields["bearer_token_env_var"]; !bearer {
				return nil, fmt.Errorf("MCP server %q has no bearer token to route", name)
			}
			fields["bearer_token_env_var"], _ = json.Marshal(route.TokenEnv)
		} else {
			headers := map[string]json.RawMessage{}
			if raw, ok := fields["headers"]; !ok || json.Unmarshal(raw, &headers) != nil || headers[route.HeaderKey] == nil {
				return nil, fmt.Errorf("MCP server %q has no %s header to route", name, route.HeaderKey)
			}
			headers[route.HeaderKey], _ = json.Marshal(route.Prefix + "${" + route.TokenEnv + "}")
			fields["headers"], _ = json.Marshal(headers)
		}
		definitions[name], _ = json.Marshal(fields)
	}
	return encodeSnapshot(root, definitions)
}

// WithoutRemoteServers is the snapshot an offline box loads: a server reached by URL cannot answer
// without internet, so it is left out, and a local (command) server stays. It returns the names it
// left out, sorted — the snapshot unchanged when there were none.
func WithoutRemoteServers(snapshot []byte) ([]byte, []string, error) {
	return withoutServers(snapshot, func(_ string, s server) bool { return s.URL != "" })
}

// WithoutServers is the snapshot without the servers hidden names, unchanged when there are none.
func WithoutServers(snapshot []byte, hidden func(name string) bool) ([]byte, error) {
	kept, _, err := withoutServers(snapshot, func(name string, _ server) bool { return hidden(name) })
	return kept, err
}

func withoutServers(snapshot []byte, drop func(string, server) bool) ([]byte, []string, error) {
	if len(bytes.TrimSpace(snapshot)) == 0 {
		return snapshot, nil, nil
	}
	_, servers, err := loadServerViewsData("MCP snapshot", snapshot)
	if err != nil {
		return nil, nil, err
	}
	var dropped []string
	for _, name := range sortedKeys(servers) {
		if drop(name, servers[name]) {
			dropped = append(dropped, name)
		}
	}
	if len(dropped) == 0 {
		return snapshot, nil, nil
	}
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(snapshot, &root); err != nil {
		return nil, nil, fmt.Errorf("parsing MCP snapshot: %w", err)
	}
	definitions := map[string]json.RawMessage{}
	if err := json.Unmarshal(root["mcpServers"], &definitions); err != nil {
		return nil, nil, fmt.Errorf("parsing MCP snapshot mcpServers: %w", err)
	}
	for _, name := range dropped {
		delete(definitions, name)
	}
	encoded, err := encodeSnapshot(root, definitions)
	if err != nil {
		return nil, nil, err
	}
	return encoded, dropped, nil
}

// ClaudeView is the snapshot as the claude CLI reads it through --mcp-config. The pinned claude
// has no bearer_token_env_var (captured: it sends no Authorization at all) but expands ${VAR} in a
// header, so a bearer server carries `Authorization: Bearer ${VAR}` instead — what the grok and
// antigravity renderings already do.
func ClaudeView(snapshot []byte) ([]byte, error) {
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(snapshot, &root); err != nil {
		return nil, fmt.Errorf("parsing MCP snapshot: %w", err)
	}
	definitions := map[string]json.RawMessage{}
	if err := json.Unmarshal(root["mcpServers"], &definitions); err != nil {
		return nil, fmt.Errorf("parsing MCP snapshot mcpServers: %w", err)
	}
	for name, raw := range definitions {
		fields := map[string]json.RawMessage{}
		if json.Unmarshal(raw, &fields) != nil {
			return nil, fmt.Errorf("parsing MCP server %q", name)
		}
		var reference string
		if json.Unmarshal(fields["bearer_token_env_var"], &reference) != nil || reference == "" {
			continue
		}
		headers := map[string]json.RawMessage{}
		if raw, ok := fields["headers"]; ok && json.Unmarshal(raw, &headers) != nil {
			return nil, fmt.Errorf("parsing MCP server %q headers", name)
		}
		if headers == nil { // "headers": null means none
			headers = map[string]json.RawMessage{}
		}
		delete(fields, "bearer_token_env_var")
		headers["Authorization"], _ = json.Marshal("Bearer ${" + reference + "}")
		fields["headers"], _ = json.Marshal(headers)
		definitions[name], _ = json.Marshal(fields)
	}
	return encodeSnapshot(root, definitions)
}

// encodeSnapshot re-encodes a snapshot around its rewritten servers and proves the result still
// crosses the validation every renderer relies on.
func encodeSnapshot(root, definitions map[string]json.RawMessage) ([]byte, error) {
	var err error
	if root["mcpServers"], err = json.Marshal(definitions); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	if int64(len(encoded)) > maxMCPConfigBytes {
		return nil, errors.New("MCP snapshot outgrew its size limit")
	}
	if _, _, err := loadServerViewsData("MCP snapshot", encoded); err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}
