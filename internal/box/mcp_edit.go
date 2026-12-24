package box

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/mcp"
)

// The desktop app's edits of the person's shared MCP file: one server, its token and its projects.
// The token goes to the env file, where every MCP token is read from, and never into mcp.json.

// ErrMCPChanged says mcp.json is not the file the form was drawn from.
var ErrMCPChanged = errors.New("mcp.json changed since you opened this")

// MCPServerInfo is one server of the shared file with who gets it. It never holds a token.
type MCPServerInfo struct {
	mcp.SharedServer
	All      bool
	Projects []string
	HasToken bool // its variable has a value
	Counted  bool // its requests go through co:op, which counts them
}

// MCPServerInfos reads the shared file's servers, and the digest a later change must name.
func MCPServerInfos(cfg *config.Config) ([]MCPServerInfo, string, error) {
	data, err := readMCPFile(cfg)
	if err != nil {
		return nil, "", err
	}
	servers, err := mcp.SharedServers(data)
	if err != nil {
		return nil, "", err
	}
	limited, err := readMCPProjects(cfg)
	if err != nil {
		return nil, "", err
	}
	values := EnvFileValues(cfg.EnvFile())
	secrets, _, err := mcp.SecretServers(data)
	if err != nil {
		return nil, "", err
	}
	out := make([]MCPServerInfo, 0, len(servers))
	for _, server := range servers {
		projects, some := limited[server.Name]
		info := MCPServerInfo{SharedServer: server, All: !some, Projects: append([]string{}, projects...),
			HasToken: server.TokenEnv != "" && strings.TrimSpace(values[server.TokenEnv]) != ""}
		for _, secret := range secrets {
			if secret.Name == server.Name {
				route, reason, err := mcpRouteFor(secret, values, cfg.EnvFile())
				info.Counted = route != nil && reason == "" && err == nil
			}
		}
		out = append(out, info)
	}
	return out, mcpDigest(data, limited), nil
}

// mcpDigest covers the servers and the projects each goes to: a form drawn before either changed must
// not write the old list back.
func mcpDigest(data []byte, limited map[string][]string) string {
	projects, _ := json.Marshal(limited) // strings only: it cannot fail
	sum := sha256.Sum256(data)
	limits := sha256.Sum256(projects)
	return hex.EncodeToString(sum[:]) + hex.EncodeToString(limits[:])
}

func readMCPFile(cfg *config.Config) ([]byte, error) {
	data, err := os.ReadFile(cfg.MCPFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// MCPServerChange is what the app's form saves.
type MCPServerChange struct {
	Digest   string // of the file the form was drawn from
	New      bool   // the server must not exist yet
	Name     string
	URL      string // a web address, or a program and its arguments
	Command  string
	Args     []string
	Token    string // "" keeps the saved one
	All      bool
	Projects []string
}

// SaveMCPServer adds a server or changes one, in an order a crash or a run that starts in between
// cannot turn into more access: first the narrower list of projects, then no variable a server no longer
// reads, since a box gets every variable that belongs to no server, then the server itself, and last
// its projects and its token. A server whose token is missing does not start.
func SaveMCPServer(cfg *config.Config, change MCPServerChange) error {
	projects := []string{}
	if !change.All {
		for _, folder := range change.Projects {
			project, err := secretProject(folder)
			if err != nil {
				return fmt.Errorf("%s is not a folder on this computer", folder)
			}
			projects = append(projects, project)
		}
		slices.Sort(projects)
		projects = slices.Compact(projects)
		if len(projects) > maxMCPProjects {
			return fmt.Errorf("an MCP server can be given to at most %d projects by name", maxMCPProjects)
		}
	}
	token := strings.TrimSpace(change.Token)
	if strings.ContainsFunc(token, unicode.IsControl) || len(token) > 16<<10 {
		return errors.New("the token must be one line of at most 16 KiB")
	}
	if token != "" && change.URL == "" {
		return errors.New("only a server with a web address takes a token")
	}
	return changeMCPFile(cfg, change.Digest, func(data []byte) ([]byte, func() error, error) {
		servers, err := mcp.SharedServers(data)
		if err != nil {
			return nil, nil, err
		}
		want := mcp.SharedServer{Name: change.Name, URL: change.URL, Command: change.Command, Args: change.Args}
		at := slices.IndexFunc(servers, func(s mcp.SharedServer) bool { return s.Name == change.Name })
		switch {
		case change.New && at >= 0:
			return nil, nil, fmt.Errorf("an MCP server named %s already exists", change.Name)
		case !change.New && at < 0:
			return nil, nil, ErrMCPChanged
		}
		its, others, err := mcp.SharedServerReferences(data, change.Name)
		if err != nil {
			return nil, nil, err
		}
		moved := at >= 0 && servers[at].URL != "" && change.URL != "" && !mcp.SameSite(servers[at].URL, change.URL)
		if at >= 0 && change.URL != "" {
			want.TokenEnv = servers[at].TokenEnv
		}
		values := EnvFileValues(cfg.EnvFile())
		switch {
		case token == "" && moved && want.TokenEnv != "" && values[want.TokenEnv] != "":
			return nil, nil, errMCPTokenMoved
		case token != "" && want.TokenEnv == "":
			if want.TokenEnv, err = newMCPTokenVariable(cfg, data, change.Name); err != nil {
				return nil, nil, err
			}
		case token != "" && slices.Contains(others, want.TokenEnv):
			return nil, nil, fmt.Errorf("another MCP server reads the same token, %s; change it in %s", want.TokenEnv, cfg.EnvFile())
		}
		next, err := mcp.SetSharedServer(data, want)
		if err != nil {
			return nil, nil, err
		}
		if err := changeMCPProjects(cfg, func(limits map[string][]string) {
			before, some := limits[change.Name]
			switch {
			case at < 0:
				limits[change.Name] = projects
			case !change.All && !some:
				limits[change.Name] = projects
			case !change.All:
				limits[change.Name] = append([]string{}, slices.DeleteFunc(slices.Clone(before), func(p string) bool { return !slices.Contains(projects, p) })...)
			}
		}); err != nil {
			return nil, nil, err
		}
		if err := forgetMCPTokens(cfg, its, next, moved); err != nil {
			return nil, nil, err
		}
		return next, func() error {
			if err := changeMCPProjects(cfg, func(limits map[string][]string) {
				if change.All {
					delete(limits, change.Name)
				} else {
					limits[change.Name] = projects
				}
			}); err != nil || token == "" {
				return err
			}
			return setEnvFileKey(cfg.EnvFile(), want.TokenEnv, token)
		}, nil
	})
}

var errMCPTokenMoved = errors.New("the address is on another site; enter the token for it")

// forgetMCPTokens takes the variables in names out of the env file that the file next no longer reads,
// or with all every one of them. No other server may read what is removed.
func forgetMCPTokens(cfg *config.Config, names []string, next []byte, all bool) error {
	var still []string
	for _, file := range mcpTokenFiles(cfg) {
		if file == cfg.MCPFile {
			continue
		}
		read, err := mcp.ReferencedCredentialNames(file)
		if err != nil {
			return err
		}
		still = append(still, read...)
	}
	if !all {
		read, err := mcp.CredentialReferences(next)
		if err != nil {
			return err
		}
		still = append(still, read...)
	}
	present := envFileLineKeys(cfg.EnvFile())
	gone := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(still, name) || !present[name] })
	if len(gone) == 0 {
		return nil
	}
	return RemoveEnvFileKeys(cfg.EnvFile(), gone)
}

// DeleteMCPServer takes a server out of the file, and first the variables only it reads out of the env
// file: once no server reads one, every box would get it. Its projects stay recorded, so a run starting
// at that moment gives it to no other project.
func DeleteMCPServer(cfg *config.Config, name, digest string) error {
	return changeMCPFile(cfg, digest, func(data []byte) ([]byte, func() error, error) {
		next, err := mcp.RemoveSharedServer(data, name)
		if err != nil {
			return nil, nil, err
		}
		its, _, err := mcp.SharedServerReferences(data, name)
		if err != nil {
			return nil, nil, err
		}
		return next, nil, forgetMCPTokens(cfg, its, next, false)
	})
}

// changeMCPFile writes the file edit returns, unless the person's is not the one digest names, and then
// runs what edit wants done after.
func changeMCPFile(cfg *config.Config, digest string, edit func([]byte) (next []byte, after func() error, err error)) error {
	path := cfg.MCPFile
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // a person who keeps the file elsewhere keeps the link
	}
	if err := config.EnsurePrivateDir(cfg.ConfigDir); err != nil {
		return err
	}
	return config.WithLock(cfg.MCPFile, func() error {
		data, err := readMCPFile(cfg)
		if err != nil {
			return err
		}
		limited, err := readMCPProjects(cfg)
		if err != nil {
			return err
		}
		if mcpDigest(data, limited) != digest {
			return ErrMCPChanged
		}
		next, after, err := edit(data)
		if err != nil {
			return err
		}
		if !bytes.Equal(next, data) {
			if err := config.WriteFileAtomicMode(path, next, 0o600); err != nil {
				return err
			}
		}
		if after != nil {
			return after()
		}
		return nil
	})
}

// mcpTokenVariable is what co:op calls the variable that holds a server's token.
func mcpTokenVariable(name string) string {
	return "MCP_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_TOKEN"
}

func newMCPTokenVariable(cfg *config.Config, data []byte, name string) (string, error) {
	taken, err := mcp.CredentialReferences(data)
	if err != nil {
		return "", err
	}
	taken = slices.AppendSeq(taken, maps.Keys(envFileLineKeys(cfg.EnvFile())))
	variable := mcpTokenVariable(name)
	for n := 2; slices.Contains(taken, variable); n++ {
		variable = fmt.Sprintf("%s_%d", mcpTokenVariable(name), n)
	}
	return variable, nil
}

// setEnvFileKey gives key one value in the env file at path and changes no other line.
func setEnvFileKey(path, key, value string) error {
	return config.WithLock(path, func() error {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		var kept []string
		for line := range strings.Lines(string(data)) {
			name, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, envFileBOM)), "=")
			if strings.TrimSpace(name) != key {
				kept = append(kept, line)
			}
		}
		text := strings.Join(kept, "")
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return config.WriteFileAtomicMode(path, []byte(text+key+"="+value+"\n"), 0o600)
	})
}

// MCPTool is one tool a server says it offers. Its text is the server's own.
type MCPTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

const (
	mcpTestTimeout = 15 * time.Second
	mcpTestBody    = 4 << 20
	mcpTestTools   = 500
)

var mcpTestTransport http.RoundTripper // tests replace it; nil is Go's own

// TestMCPServer asks a web server for its tools the way an agent would: with the token the form holds,
// or the saved one. A program is never started here, on the person's own computer.
func TestMCPServer(ctx context.Context, cfg *config.Config, name, address, token string) ([]MCPTool, error) {
	if _, err := mcp.SetSharedServer(nil, mcp.SharedServer{Name: "test", URL: address}); err != nil {
		return nil, err
	}
	headers := http.Header{}
	data, err := readMCPFile(cfg)
	if err != nil {
		return nil, err
	}
	servers, err := mcp.SharedServers(data)
	if err != nil {
		return nil, err
	}
	header, prefix := "Authorization", "Bearer "
	if i := slices.IndexFunc(servers, func(s mcp.SharedServer) bool { return s.Name == name }); i >= 0 && servers[i].URL != "" {
		switch {
		case servers[i].OwnAuth:
			return nil, errors.New("this server signs in in a way co:op cannot test")
		case servers[i].Transport != "http":
			return nil, errors.New("co:op tests only servers of type http")
		}
		secrets, _, err := mcp.SecretServers(data)
		if err != nil {
			return nil, err
		}
		for _, secret := range secrets {
			if secret.Name == name {
				header, prefix = secret.HeaderKey, secret.Prefix
				if saved := EnvFileValues(cfg.EnvFile())[secret.Variable]; token == "" && saved != "" {
					if !mcp.SameSite(servers[i].URL, address) {
						return nil, errMCPTokenMoved
					}
					token = saved
				}
			}
		}
	}
	if token = strings.TrimSpace(token); token != "" {
		headers.Set(header, prefix+token)
	}
	ctx, cancel := context.WithTimeout(ctx, mcpTestTimeout)
	defer cancel()
	session := mcpTestSession{client: &http.Client{Transport: mcpTestTransport,
		// A redirect could take the token to another site.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, address: address, headers: headers, token: token}
	var hello struct {
		Version string `json:"protocolVersion"`
	}
	if err := session.call(ctx, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "coop", "version": "1"}}, &hello); err != nil {
		return nil, err
	}
	if hello.Version == "" {
		return nil, errors.New("the address did not answer as an MCP server")
	}
	headers.Set("MCP-Protocol-Version", hello.Version)
	if err := session.call(ctx, 0, "notifications/initialized", nil, nil); err != nil {
		return nil, err
	}
	tools := []MCPTool{}
	cursor := ""
	for id := 2; ; id++ {
		var page struct {
			Tools []MCPTool `json:"tools"`
			Next  string    `json:"nextCursor"`
		}
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := session.call(ctx, id, "tools/list", params, &page); err != nil {
			return nil, err
		}
		for _, tool := range page.Tools {
			tools = append(tools, MCPTool{Name: session.text(tool.Name, 128), Description: session.text(tool.Description, 200)})
		}
		if cursor = page.Next; cursor == "" || len(page.Tools) == 0 || len(tools) >= mcpTestTools {
			return tools[:min(len(tools), mcpTestTools)], nil
		}
	}
}

// oneLine is a server's text for a list: its first line, printable, at most limit characters.
func oneLine(text string, limit int) string {
	text, _, _ = strings.Cut(strings.TrimSpace(text), "\n")
	out := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, text))
	if len(out) > limit {
		out = append(out[:limit-1], '…')
	}
	return string(out)
}

type mcpTestSession struct {
	client  *http.Client
	address string
	headers http.Header
	token   string
}

// text is what the server said, for a list or a message, without the token should it repeat it.
func (s *mcpTestSession) text(said string, limit int) string {
	if s.token != "" {
		said = strings.ReplaceAll(said, s.token, "…")
	}
	return oneLine(said, limit)
}

// call sends one JSON-RPC message; id 0 is a notification, which has no answer.
func (s *mcpTestSession) call(ctx context.Context, id int, method string, params, result any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	if id != 0 {
		message["id"] = id
	}
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header = s.headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := s.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("the server did not answer in time")
		}
		return errors.New("co:op could not reach the server")
	}
	defer response.Body.Close()
	switch code := response.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		if s.token != "" {
			return errors.New("the server refused the token")
		}
		return errors.New("the server asks for a token")
	case code >= 300 && code < 400:
		return errors.New("the server sends requests to another address; use that one")
	case code < 200 || code > 299:
		return fmt.Errorf("the server answered with HTTP %d", code)
	}
	if session := response.Header.Get("Mcp-Session-Id"); session != "" {
		s.headers.Set("Mcp-Session-Id", session)
	}
	if id == 0 {
		return nil
	}
	answer, err := mcpAnswer(response, id)
	if err != nil {
		return err
	}
	if answer.Error != nil {
		return fmt.Errorf("the server answered: %s", s.text(answer.Error.Message, 200))
	}
	if json.Unmarshal(answer.Result, result) != nil {
		return errors.New("the address did not answer as an MCP server")
	}
	return nil
}

type mcpReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// mcpAnswer reads the answer to message id, sent as JSON or as an event stream.
func mcpAnswer(response *http.Response, id int) (mcpReply, error) {
	body := io.LimitReader(response.Body, mcpTestBody)
	bad := errors.New("the address did not answer as an MCP server")
	matches := func(reply mcpReply) bool { return string(reply.ID) == fmt.Sprint(id) }
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		var reply mcpReply
		if json.NewDecoder(body).Decode(&reply) != nil || !matches(reply) {
			return mcpReply{}, bad
		}
		return reply, nil
	}
	lines := bufio.NewScanner(body)
	lines.Buffer(make([]byte, 0, 64<<10), mcpTestBody)
	var event strings.Builder
	for lines.Scan() {
		line := lines.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			event.WriteString(strings.TrimPrefix(data, " "))
			continue
		}
		if line == "" && event.Len() != 0 {
			var reply mcpReply
			if json.Unmarshal([]byte(event.String()), &reply) == nil && matches(reply) {
				return reply, nil
			}
			event.Reset()
		}
	}
	return mcpReply{}, bad
}
