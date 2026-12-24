package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// The app edits one server of the shared file at a time. The file is the person's, so an edit replaces
// that server's own bytes and leaves every other one, and every other setting, as they are written.

// SharedServer is one server of the shared file as the app's form shows it.
type SharedServer struct {
	Name      string
	URL       string // a web server's address; empty for a program in the box
	Transport string // http or sse, of a web server
	Command   string
	Args      []string
	// TokenEnv is the variable its one secret is read from, empty without one.
	TokenEnv string
	// OwnAuth says its sign-in takes a shape the form does not have, so only the file can change it.
	OwnAuth bool
}

// SharedServers lists the servers of a shared file, by name.
func SharedServers(data []byte) ([]SharedServer, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	raw, definitions, err := loadServerViewsData("mcp.json", data)
	if err != nil {
		return nil, err
	}
	secrets, own, err := SecretServers(data)
	if err != nil {
		return nil, err
	}
	out := make([]SharedServer, 0, len(definitions))
	for _, name := range slices.Sorted(maps.Keys(definitions)) {
		s := definitions[name]
		view := SharedServer{Name: name, URL: s.URL, Command: s.Command, Args: s.Args}
		if s.URL != "" {
			view.Transport = s.Type
			if view.Transport == "" {
				view.Transport = "http"
			}
			view.OwnAuth = slices.ContainsFunc(own, func(u UnbrokerableServer) bool { return u.Name == name })
			if i := slices.IndexFunc(secrets, func(secret SecretServer) bool { return secret.Name == name }); i >= 0 {
				view.TokenEnv = secrets[i].Variable
			} else if fields, _ := raw[name].(map[string]any); fields["headersHelper"] != nil || fields["oauth"] != nil || hasAuthorization(s.Headers) {
				view.OwnAuth = true
			}
		}
		out = append(out, view)
	}
	return out, nil
}

// SameSite says two addresses name one host and port, so a token kept for one may go to the other.
func SameSite(a, b string) bool {
	first, err := url.Parse(a)
	if err != nil {
		return false
	}
	second, err := url.Parse(b)
	if err != nil || first.Host == "" {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() == "" && strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return u.Port()
	}
	return strings.EqualFold(first.Scheme, second.Scheme) && strings.EqualFold(first.Hostname(), second.Hostname()) && port(first) == port(second)
}

func hasHeaders(data []byte, name string) bool {
	var s server
	return json.Unmarshal(serverDefinition(data, name), &s) == nil && len(s.Headers) != 0
}

// SharedServerReferences names the variables the server name reads secrets from, and the ones every
// other server of the file does.
func SharedServerReferences(data []byte, name string) (its, others []string, err error) {
	definition := serverDefinition(data, name)
	if definition == nil {
		others, err = CredentialReferences(data)
		return nil, others, err
	}
	alone, err := json.Marshal(map[string]any{"mcpServers": map[string]json.RawMessage{name: definition}})
	if err != nil {
		return nil, nil, err
	}
	if its, err = CredentialReferences(alone); err != nil {
		return nil, nil, err
	}
	rest, err := RemoveSharedServer(data, name)
	if err != nil {
		return nil, nil, err
	}
	others, err = CredentialReferences(rest)
	return its, others, err
}

func hasAuthorization(headers map[string]any) bool {
	for name := range headers {
		if strings.EqualFold(name, "Authorization") {
			return true
		}
	}
	return false
}

var sharedServerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// SetSharedServer returns data with the server want in it: a new one, or the one of that name with its
// address or its program changed. An address or a program must be one a filtered run takes, since one
// server it refuses stops the whole run. TokenEnv adds a token to a server that has none.
func SetSharedServer(data []byte, want SharedServer) ([]byte, error) {
	servers, err := SharedServers(data)
	if err != nil {
		return nil, err
	}
	var was *SharedServer
	for i := range servers {
		if servers[i].Name == want.Name {
			was = &servers[i]
		}
	}
	if was == nil {
		if !sharedServerName.MatchString(want.Name) {
			return nil, errors.New("use letters, digits, - and _ in the name, up to 64 of them")
		}
		if want.Name == ControllerToolsServer || want.Name == TaskToolsServer {
			return nil, fmt.Errorf("%s is a name co:op uses itself", want.Name)
		}
		for _, server := range servers {
			if ClientName(server.Name) == ClientName(want.Name) {
				return nil, fmt.Errorf("agents would not tell %s from %s; choose another name", want.Name, server.Name)
			}
		}
	}
	fields := map[string]json.RawMessage{}
	web := want.URL != ""
	if was != nil && web && was.URL != "" && !SameSite(was.URL, want.URL) && (was.OwnAuth || hasHeaders(data, want.Name)) {
		return nil, errors.New("the server sends headers of its own; change its address in mcp.json")
	}
	if web == (want.Command != "") {
		return nil, errors.New("give the server an address or a program")
	}
	if was != nil && (was.URL != "") == web {
		// Its other settings stay, such as a header or a variable of its program.
		if err := json.Unmarshal(serverDefinition(data, want.Name), &fields); err != nil {
			return nil, err
		}
	}
	set := func(key string, value any) {
		body, _ := json.Marshal(value) // strings and lists of them only
		fields[key] = body
	}
	changed := was == nil || was.URL != want.URL || was.Command != want.Command || !slices.Equal(was.Args, want.Args)
	if web {
		if was == nil || was.URL == "" {
			set("type", "http")
		}
		set("url", want.URL)
		if want.TokenEnv != "" && (was == nil || was.TokenEnv != want.TokenEnv) {
			if was != nil && was.URL != "" && (was.TokenEnv != "" || was.OwnAuth) {
				return nil, errors.New("the server already signs in another way; change it in mcp.json")
			}
			set("bearer_token_env_var", want.TokenEnv)
			changed = true
		}
	} else {
		set("command", want.Command)
		delete(fields, "args")
		if len(want.Args) != 0 {
			set("args", want.Args)
		}
	}
	if !changed {
		return data, nil
	}
	definition, err := encodeDefinition(fields)
	if err != nil {
		return nil, err
	}
	var typed server
	if err := json.Unmarshal(definition, &typed); err != nil {
		return nil, err
	}
	if _, err := networkServer(want.Name, typed, definition); err != nil {
		return nil, err
	}
	next, err := replaceServer(data, want.Name, definition)
	if err != nil {
		return nil, err
	}
	return next, onlyServerChanged(data, next, want.Name, definition)
}

// RemoveSharedServer returns data without the server name.
func RemoveSharedServer(data []byte, name string) ([]byte, error) {
	if serverDefinition(data, name) == nil {
		return nil, fmt.Errorf("mcp.json has no server named %s", name)
	}
	next, err := replaceServer(data, name, nil)
	if err != nil {
		return nil, err
	}
	return next, onlyServerChanged(data, next, name, nil)
}

// encodeDefinition writes a server's fields one per line, the ones that say what it is first.
func encodeDefinition(fields map[string]json.RawMessage) ([]byte, error) {
	order := slices.Clone(canonicalServerFields)
	for _, key := range sortedKeys(fields) {
		if !slices.Contains(order, key) {
			order = append(order, key)
		}
	}
	var compact bytes.Buffer
	compact.WriteByte('{')
	for _, key := range order {
		value, ok := fields[key]
		if !ok {
			continue
		}
		if compact.Len() > 1 {
			compact.WriteByte(',')
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		compact.Write(name)
		compact.WriteByte(':')
		compact.Write(value)
	}
	compact.WriteByte('}')
	var out bytes.Buffer
	err := json.Indent(&out, compact.Bytes(), "    ", "  ")
	return out.Bytes(), err
}

// member is one key of a JSON object: where its key starts, and where its value starts and ends.
type member struct {
	name            string
	key, value, end int
}

// objectMembers are the members of the object whose { is at start, and where its } is.
func objectMembers(data []byte, start int) ([]member, int, error) {
	if start < 0 {
		return nil, 0, errors.New("mcp.json does not hold an object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data[start:]))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return nil, 0, errors.New("mcp.json does not hold an object where one belongs")
	}
	at := func() int { return start + int(decoder.InputOffset()) }
	next := func(from int, skip string) int {
		for from < len(data) && strings.IndexByte(skip, data[from]) >= 0 {
			from++
		}
		return from
	}
	var out []member
	for decoder.More() {
		m := member{key: next(at(), " \t\r\n,")}
		name, err := decoder.Token()
		if err != nil {
			return nil, 0, err
		}
		m.name, _ = name.(string)
		m.value = next(at(), " \t\r\n:")
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return nil, 0, err
		}
		m.end = at()
		out = append(out, m)
	}
	return out, next(at(), " \t\r\n"), nil
}

func memberNamed(members []member, name string) int {
	return slices.IndexFunc(members, func(m member) bool { return m.name == name })
}

func serverDefinition(data []byte, name string) []byte {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	root, _, err := objectMembers(data, bytes.IndexByte(data, '{'))
	if err != nil {
		return nil
	}
	i := memberNamed(root, "mcpServers")
	if i < 0 || data[root[i].value] != '{' {
		return nil
	}
	servers, _, err := objectMembers(data, root[i].value)
	if err != nil {
		return nil
	}
	if i = memberNamed(servers, name); i < 0 {
		return nil
	}
	return data[servers[i].value:servers[i].end]
}

// replaceServer puts definition in for the server name, adds it, or with nil takes the server out.
func replaceServer(data []byte, name string, definition []byte) ([]byte, error) {
	key, err := json.Marshal(name)
	if err != nil {
		return nil, err
	}
	entry := slices.Concat([]byte("\n    "), key, []byte(": "), definition)
	servers := slices.Concat([]byte("{"), entry, []byte("\n  }"))
	splice := func(from, to int, with []byte) []byte { return slices.Concat(data[:from], with, data[to:]) }
	if len(bytes.TrimSpace(data)) == 0 {
		return slices.Concat([]byte("{\n  \"mcpServers\": "), servers, []byte("\n}\n")), nil
	}
	open := bytes.IndexByte(data, '{')
	root, _, err := objectMembers(data, open)
	if err != nil {
		return nil, err
	}
	i := memberNamed(root, "mcpServers")
	if i < 0 {
		with := slices.Concat([]byte("\n  \"mcpServers\": "), servers)
		if len(root) != 0 {
			with = append(with, ',')
		} else {
			with = append(with, '\n')
		}
		return splice(open+1, open+1, with), nil
	}
	if data[root[i].value] != '{' { // null
		return splice(root[i].value, root[i].end, servers), nil
	}
	members, end, err := objectMembers(data, root[i].value)
	if err != nil {
		return nil, err
	}
	at := memberNamed(members, name)
	switch last := len(members) - 1; {
	case at < 0 && last < 0:
		return splice(root[i].value, end+1, servers), nil
	case at < 0:
		return splice(members[last].end, members[last].end, append([]byte(","), entry...)), nil
	case definition != nil:
		return splice(members[at].value, members[at].end, definition), nil
	case last == 0:
		return splice(root[i].value, end+1, []byte("{}")), nil
	case at == last:
		return splice(members[at-1].end, members[at].end, nil), nil
	default:
		return splice(members[at].key, members[at+1].key, nil), nil
	}
}

// onlyServerChanged checks that next is the file before with this one server changed and nothing else.
func onlyServerChanged(before, next []byte, name string, definition []byte) error {
	read := func(data []byte) (root map[string]any, servers map[string]any, err error) {
		root, servers = map[string]any{}, map[string]any{}
		if len(bytes.TrimSpace(data)) == 0 {
			return root, servers, nil
		}
		if servers, _, err = loadServerViewsData("mcp.json", data); err != nil {
			return nil, nil, err
		}
		if err = json.Unmarshal(data, &root); err != nil {
			return nil, nil, err
		}
		delete(root, "mcpServers")
		return root, servers, nil
	}
	wantRoot, want, err := read(before)
	if err != nil {
		return err
	}
	gotRoot, got, err := read(next)
	if err != nil {
		return err
	}
	delete(want, name)
	if definition != nil {
		var value any
		if err := json.Unmarshal(definition, &value); err != nil {
			return err
		}
		want[name] = value
	}
	if int64(len(next)) > maxMCPConfigBytes || !reflect.DeepEqual(wantRoot, gotRoot) || !reflect.DeepEqual(want, got) {
		return errors.New("could not safely change mcp.json; change the server there yourself")
	}
	return nil
}
