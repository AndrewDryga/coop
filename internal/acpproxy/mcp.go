package acpproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

var errSessionMCPHandoff = errors.New("could not configure this session's shared tools; reconnect the co:op editor connection")

// sessionMCP is projectSessionMCP, and tells the owner which shared servers child does without.
func (p *proxy) sessionMCP(child *Child, line []byte) ([]byte, error) {
	projected, err := projectSessionMCP(child, line)
	if err != nil || child == nil || child.MCPServers == nil || p.hooks == nil || p.hooks.MCPOmitted == nil || !isSessionSetup(parse(line).Method) {
		return projected, err
	}
	if shared, err := child.MCPServers(); err == nil {
		for _, server := range shared.Omitted {
			p.hooks.MCPOmitted(server.Name, server.Variable)
		}
	}
	return projected, nil
}

// projectSessionMCP combines editor-owned servers with the current child's shared projection.
// Stored editor params stay unchanged so a replacement cannot inherit old broker stand-ins.
func projectSessionMCP(child *Child, line []byte) ([]byte, error) {
	h := parse(line)
	if child == nil || child.MCPServers == nil || !h.isRequest() {
		return line, nil
	}
	if !isSessionSetup(h.Method) {
		return line, nil
	}
	shared, err := child.MCPServers()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSessionMCPHandoff, err)
	}
	if len(shared.Forwarded) == 0 && len(shared.NativeNames) == 0 {
		return line, nil
	}
	var frame, params map[string]json.RawMessage
	if json.Unmarshal(line, &frame) != nil || json.Unmarshal(h.Params, &params) != nil || params == nil {
		return nil, errors.New("shared tools require session setup parameters")
	}
	var servers []json.RawMessage
	if raw, ok := params["mcpServers"]; ok {
		if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &servers) != nil {
			return nil, errors.New("session mcpServers must be an array")
		}
	}
	editorCount := len(servers)
	for _, server := range shared.Forwarded {
		raw, err := json.Marshal(server)
		if err != nil {
			return nil, errors.New("the shared tool projection is invalid")
		}
		servers = append(servers, raw)
	}
	nativeNames := make(map[string]bool, len(shared.NativeNames))
	for _, name := range shared.NativeNames {
		nativeNames[name] = true
	}
	projectNames := make(map[string]bool, len(shared.ProjectNames))
	for _, name := range shared.ProjectNames {
		projectNames[shared.WireName(name)] = true
	}
	seen := map[string][]byte{}
	positions := map[string]int{}
	sharedNames := map[string]bool{}
	merged := make([]json.RawMessage, 0, len(servers))
	for i, raw := range servers {
		var server map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&server) != nil {
			return nil, errors.New("a session MCP server is not an object")
		}
		name, _ := server["name"].(string)
		if name == "" {
			return nil, errors.New("a session MCP server has no name")
		}
		canonical, err := json.Marshal(server)
		if err != nil {
			return nil, errors.New("a session MCP server is invalid")
		}
		isShared := i >= editorCount
		wireName := shared.WireName(name)
		if prior, ok := seen[wireName]; ok {
			if !bytes.Equal(prior, canonical) {
				if !isShared || sharedNames[wireName] {
					return nil, fmt.Errorf("MCP server %q has conflicting definitions; use unique names in editor and co:op shared configuration, then reconnect", name)
				}
				if projectNames[wireName] {
					// A server from the project's mcp: never replaces one the person configured.
					fmt.Fprintf(warnOut, "co:op is using the editor's MCP server %q instead of the project's.\n", name)
					Trace("editor MCP server %q replaces the project definition", name)
					continue
				}
				// Shared tools carry the child's broker endpoints and credential stand-ins.
				// An editor's host command must not replace that authority or block startup.
				merged[positions[wireName]] = raw
				seen[wireName] = canonical
				fmt.Fprintf(warnOut, "co:op is using its shared MCP server %q instead of the editor's definition.\n", name)
				Trace("shared MCP server %q replaces the editor definition", name)
			}
			sharedNames[wireName] = sharedNames[wireName] || isShared
			continue
		}
		seen[wireName] = canonical
		positions[wireName] = len(merged)
		sharedNames[wireName] = isShared
		if !isShared && nativeNames[wireName] {
			fmt.Fprintf(warnOut, "co:op is using its native MCP server instead of the editor definition %q.\n", name)
			Trace("native MCP server replaces editor definition %q", name)
			raw = nil
		}
		merged = append(merged, raw)
	}
	merged = slices.DeleteFunc(merged, func(server json.RawMessage) bool { return server == nil })
	params["mcpServers"], err = json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	frame["params"], err = json.Marshal(params)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	Trace("shared MCP projection for %s: %d server(s)", h.Method, len(merged))
	return append(out, '\n'), nil
}

func isSessionSetup(method string) bool {
	return method == "session/new" || method == "session/load" || method == "session/resume"
}

func sessionMCPErrorResponse(id json.RawMessage, err error) []byte {
	code := -32602 // invalid editor setup parameters
	if errors.Is(err, errSessionMCPHandoff) {
		code = -32603 // the child could not supply its validated tool configuration
	}
	line, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": err.Error()},
	})
	return append(line, '\n')
}
