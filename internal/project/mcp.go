package project

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/secretscan"
)

// MCPServer is one mcp: entry, a command server in the mcpServers shape that this project's boxes
// run next to the person's own servers. The file is the repository's, so an agent can edit it: a
// box runs these only after coop approve, and they carry no credentials.
type MCPServer struct {
	Command string            `yaml:"command" json:"command"`
	Args    []string          `yaml:"args" json:"args,omitempty"`
	Env     map[string]string `yaml:"env" json:"env,omitempty"`
	// URL, Type and Headers are read only to refuse a URL server by name; a project runs none.
	URL     string         `yaml:"url" json:"-"`
	Type    string         `yaml:"type" json:"-"`
	Headers map[string]any `yaml:"headers" json:"-"`
}

const (
	maxMCPServers   = 16
	maxMCPArgs      = 64
	maxMCPEnv       = 64
	maxMCPNameBytes = 64
)

var mcpName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// validateMCP checks mcp: entries. Like provides:, a value cannot pull a secret in: Coop expands no
// $, and a value the secret scanner flags is refused.
func (p *Project) validateMCP() error {
	if len(p.MCP) > maxMCPServers {
		return fmt.Errorf("%s: mcp lists more than %d servers", File, maxMCPServers)
	}
	seen := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(p.MCP)) {
		server := p.MCP[name]
		where := "mcp." + name
		if !mcpName.MatchString(name) || len(name) > maxMCPNameBytes {
			return fmt.Errorf("%s: mcp name %q must be 1 to %d of A-Z, a-z, 0-9, _ and -, starting with a letter or digit", File, name, maxMCPNameBytes)
		}
		client := mcp.ClientName(name)
		if client == mcp.ClientName(mcp.TaskToolsServer) || client == mcp.ClientName(mcp.ControllerToolsServer) {
			return fmt.Errorf("%s: mcp name %q is Coop's own server; give it another name", File, name)
		}
		if other, ok := seen[client]; ok {
			return fmt.Errorf("%s: mcp names %q and %q are one name to an agent; give one another name", File, other, name)
		}
		seen[client] = name
		if server.URL != "" || len(server.Headers) > 0 || server.Type != "" && server.Type != "stdio" {
			return fmt.Errorf("%s: %s is a URL server; a project runs only command servers in its box: give it command:", File, where)
		}
		if server.Command == "" {
			return fmt.Errorf("%s: %s needs command:", File, where)
		}
		if err := mcpValue(where+".command", server.Command); err != nil {
			return err
		}
		if len(server.Args) > maxMCPArgs {
			return fmt.Errorf("%s: %s.args lists more than %d arguments", File, where, maxMCPArgs)
		}
		for i, arg := range server.Args {
			if err := mcpValue(fmt.Sprintf("%s.args[%d]", where, i), arg); err != nil {
				return err
			}
			// The scanner judges a value by the key it is assigned to, so an option and its value read
			// as one assignment: `--api-key <token>` in two arguments or in one.
			assigned := ""
			if option, value, ok := strings.Cut(arg, " "); ok && strings.HasPrefix(option, "-") {
				assigned = option + "=" + value
			} else if i > 0 && strings.HasPrefix(server.Args[i-1], "-") {
				assigned = server.Args[i-1] + "=" + arg
			}
			if err := mcpCredential(fmt.Sprintf("%s.args[%d]", where, i), assigned); err != nil {
				return err
			}
		}
		if len(server.Env) > maxMCPEnv {
			return fmt.Errorf("%s: %s.env lists more than %d variables", File, where, maxMCPEnv)
		}
		for _, variable := range slices.Sorted(maps.Keys(server.Env)) {
			if !validEnvName(variable) || strings.HasPrefix(variable, "COOP_") {
				return fmt.Errorf("%s: %s.env %q must be a POSIX environment name outside COOP_", File, where, variable)
			}
			// The scanner reads an assignment, so a credential-named variable's value is judged as one.
			if err := mcpValue(where+".env."+variable, variable+"="+server.Env[variable]); err != nil {
				return err
			}
		}
	}
	return nil
}

func mcpValue(where, value string) error {
	if len(value) > maxValueBytes || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("%s: %s must be one line of at most %d bytes", File, where, maxValueBytes)
	}
	if strings.Contains(value, "$") {
		return fmt.Errorf("%s: %s must not contain $: Coop expands no variables here", File, where)
	}
	return mcpCredential(where, value)
}

func mcpCredential(where, value string) error {
	if found := secretscan.ScanSecrets(value); len(found) > 0 {
		return fmt.Errorf("%s: %s holds what looks like a credential (%s); a project's files must hold none", File, where, found[0].Label())
	}
	return nil
}
