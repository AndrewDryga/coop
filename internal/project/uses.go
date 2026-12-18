package project

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// One Coop project using another's dev server. A producer names its serve ports (ServePort) and may
// offer non-secret values (provides:); a consumer declares uses:, each a dependency on another
// checkout with the environment it takes from it. Both are requests in a file an agent can edit:
// this file only checks their shape. Which checkout a dependency is, and whether it may be started,
// is decided on the host (internal/cli uses).

// ServePort is one serve.ports entry: a container port, the name other projects use it by, what
// "ready" means for them and how long it may take, and the scheme of its URL. The integer form has
// no name; other projects address it by its number.
type ServePort struct {
	Port         int
	Name         string
	Ready        string        // "tcp" (also when empty) or an HTTP path that answers 2xx or 3xx
	ReadyTimeout time.Duration // 0: the consumer's choice, or the default
	Scheme       string        // http (also when empty), https, ws or wss
}

// URLScheme is the scheme of the port's URL.
func (p ServePort) URLScheme() string {
	if p.Scheme == "" {
		return "http"
	}
	return p.Scheme
}

// Use is one uses: entry, a dependency on another Coop project's dev server.
type Use struct {
	Repo     string            `yaml:"repo"`     // identity, matched against the checkout's remotes
	Path     string            `yaml:"path"`     // the first place to look on this machine
	Start    string            `yaml:"start"`    // auto or never (the default)
	Optional bool              `yaml:"optional"` // a missing checkout leaves the variables unset
	InLoops  string            `yaml:"in_loops"` // shared (the default) or private
	Env      map[string]string `yaml:"env"`      // variable → a port or provides name, or a template
	// ReadyTimeout is how long coop up gives a producer it started to be ready. It wins over the
	// producer's serve.ports ready_timeout: the consumer is the one waiting. 0: that one, or the default.
	ReadyTimeout time.Duration `yaml:"ready_timeout"`
}

// Start policies and loop modes.
const (
	StartAuto     = "auto"
	StartNever    = "never"
	LoopsShared   = "shared"
	LoopsPrivate  = "private"
	maxUses       = 16
	maxUseEnv     = 64
	maxProvides   = 32
	maxValueBytes = 1024
	maxReadyBytes = 256
	maxNameBytes  = 32
	// A ready_timeout is a wait a person sits through, so it is seconds to an hour.
	minReadyTimeout = time.Second
	maxReadyTimeout = time.Hour
)

var (
	valueName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	envName   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	repoIdent = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(:[0-9]+)?(/[A-Za-z0-9._~-]+){2,}$`)
	readyPath = regexp.MustCompile(`^/[\x21-\x7e]*$`)
	portRef   = regexp.MustCompile(`^[0-9]+$`)
)

// URLFields are the parts of a port a template may name: {api.url}, {api.host}, {api.port},
// {api.scheme}. A bare {api} is {api.url}.
var URLFields = []string{"url", "host", "port", "scheme"}

// TemplatePart is one piece of a value: literal text, or a reference to a name and maybe a field.
type TemplatePart struct {
	Literal     string
	Name, Field string
}

// ParseValue reads a provides or env value. A value that is only a name (`api`, `5173`) refers to
// it; anything else is literal text with {name} or {name.field} references. A `$` is refused: Coop
// expands no variables, so a value cannot pull a secret in from the environment.
func ParseValue(value string) ([]TemplatePart, error) {
	if value == "" || len(value) > maxValueBytes || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, fmt.Errorf("must be one line of 1 to %d bytes", maxValueBytes)
	}
	if strings.Contains(value, "$") {
		return nil, fmt.Errorf("must not contain $: co:op expands no variables here")
	}
	if valueName.MatchString(value) || portRef.MatchString(value) {
		return []TemplatePart{{Name: value}}, nil
	}
	var parts []TemplatePart
	rest := value
	for rest != "" {
		open := strings.IndexAny(rest, "{}")
		if open < 0 {
			parts = append(parts, TemplatePart{Literal: rest})
			break
		}
		if rest[open] == '}' {
			return nil, fmt.Errorf("has a } without a {")
		}
		if open > 0 {
			parts = append(parts, TemplatePart{Literal: rest[:open]})
		}
		end := strings.IndexByte(rest[open:], '}')
		if end < 0 {
			return nil, fmt.Errorf("has a { without a }")
		}
		ref := rest[open+1 : open+end]
		name, field, _ := strings.Cut(ref, ".")
		if !valueName.MatchString(name) && !portRef.MatchString(name) || field != "" && !slices.Contains(URLFields, field) {
			return nil, fmt.Errorf("refers to {%s}; use {name} or {name.url}, {name.host}, {name.port} or {name.scheme}", ref)
		}
		parts = append(parts, TemplatePart{Name: name, Field: field})
		rest = rest[open+end+1:]
	}
	return parts, nil
}

// ExpandValue fills a parsed value in. lookup answers one reference; a reference it cannot answer
// is an error naming it.
func ExpandValue(parts []TemplatePart, lookup func(name, field string) (string, bool)) (string, error) {
	var b strings.Builder
	for _, part := range parts {
		if part.Name == "" {
			b.WriteString(part.Literal)
			continue
		}
		value, ok := lookup(part.Name, part.Field)
		if !ok {
			ref := part.Name
			if part.Field != "" {
				ref += "." + part.Field
			}
			return "", fmt.Errorf("{%s} names no port or provides value", ref)
		}
		b.WriteString(value)
	}
	return b.String(), nil
}

// UnmarshalYAML reads serve:, whose ports may be integers or mappings. A custom decoder sees no
// KnownFields, so it refuses an unknown or repeated key itself.
func (s *Serve) UnmarshalYAML(node *yaml.Node) error {
	refuse := func(line int, format string, a ...any) error {
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: ", line) + fmt.Sprintf(format, a...)}}
	}
	if node.Kind != yaml.MappingNode {
		if node.ShortTag() == "!!null" {
			return nil
		}
		return refuse(node.Line, "serve should be a mapping of ports, command and watch")
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if seen[key.Value] {
			return refuse(key.Line, "serve.%s is listed twice", key.Value)
		}
		seen[key.Value] = true
		var err error
		switch key.Value {
		case "ports":
			err = s.decodePorts(value, refuse)
		case "command":
			err = value.Decode(&s.Command)
		case "watch":
			err = value.Decode(&s.Watch)
		default:
			return refuse(key.Line, "field %s not found in type project.Serve", key.Value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Serve) decodePorts(node *yaml.Node, refuse func(int, string, ...any) error) error {
	if node.ShortTag() == "!!null" {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return refuse(node.Line, "serve.ports should be a list of ports")
	}
	for _, item := range node.Content {
		var port ServePort
		switch item.Kind {
		case yaml.ScalarNode:
			n, err := strconv.Atoi(item.Value)
			if err != nil || item.ShortTag() != "!!int" {
				return refuse(item.Line, "%q should be a number, or a mapping such as {port: 5173, name: api}", item.Value)
			}
			port.Port = n
		case yaml.MappingNode:
			for i := 0; i+1 < len(item.Content); i += 2 {
				key, value := item.Content[i], item.Content[i+1]
				if value.Kind != yaml.ScalarNode {
					return refuse(value.Line, "serve.ports %s should be one value", key.Value)
				}
				switch key.Value {
				case "port":
					n, err := strconv.Atoi(value.Value)
					if err != nil || value.ShortTag() != "!!int" {
						return refuse(value.Line, "serve.ports port %q should be a number", value.Value)
					}
					port.Port = n
				case "name":
					port.Name = value.Value
				case "ready":
					port.Ready = value.Value
				case "ready_timeout":
					d, err := time.ParseDuration(value.Value)
					if err != nil {
						return refuse(value.Line, "serve.ports ready_timeout %q should be a duration such as 5m", value.Value)
					}
					port.ReadyTimeout = d
				case "scheme":
					port.Scheme = value.Value
				default:
					return refuse(key.Line, "serve.ports takes port, name, ready, ready_timeout and scheme, not %q", key.Value)
				}
			}
			if port.Port == 0 {
				return refuse(item.Line, "serve.ports entry needs port:")
			}
		default:
			return refuse(item.Line, "serve.ports entry should be a port number or {port: 5173, name: api}")
		}
		s.Named = append(s.Named, port)
		s.Ports = append(s.Ports, port.Port)
	}
	return nil
}

// validatePorts checks the named form of serve.ports.
func (s *Serve) validatePorts() error {
	names := map[string]bool{}
	ports := map[int]bool{}
	for _, port := range s.Entries() {
		if port.Port < 1 || port.Port > 65535 {
			return fmt.Errorf("%s: serve port %d out of range (1-65535)", File, port.Port)
		}
		if ports[port.Port] {
			return fmt.Errorf("%s: serve port %d is listed twice", File, port.Port)
		}
		ports[port.Port] = true
		if port.Name != "" {
			if !valueName.MatchString(port.Name) || len(port.Name) > maxNameBytes {
				return fmt.Errorf("%s: serve port name %q must be 1 to %d of a-z, 0-9 and _, starting with a letter", File, port.Name, maxNameBytes)
			}
			if names[port.Name] {
				return fmt.Errorf("%s: serve port name %q is used twice", File, port.Name)
			}
			names[port.Name] = true
		}
		if port.Ready != "" && port.Ready != "tcp" && (!readyPath.MatchString(port.Ready) || len(port.Ready) > maxReadyBytes) {
			return fmt.Errorf("%s: serve port %d ready: %q must be tcp or an HTTP path such as /health", File, port.Port, port.Ready)
		}
		if port.ReadyTimeout != 0 && !validReadyTimeout(port.ReadyTimeout) {
			return fmt.Errorf("%s: serve port %d ready_timeout: %s must be from 1s to 1h", File, port.Port, port.ReadyTimeout)
		}
		switch port.Scheme {
		case "", "http", "https", "ws", "wss":
		default:
			return fmt.Errorf("%s: serve port %d scheme: %q must be http, https, ws or wss", File, port.Port, port.Scheme)
		}
	}
	return nil
}

// Entries is every serve port with its name, readiness and scheme.
func (s Serve) Entries() []ServePort {
	if len(s.Named) == len(s.Ports) {
		return s.Named
	}
	entries := make([]ServePort, len(s.Ports))
	for i, port := range s.Ports {
		entries[i] = ServePort{Port: port}
	}
	return entries
}

// Port is the serve port a name or number refers to.
func (s Serve) Port(ref string) (ServePort, bool) {
	for _, port := range s.Entries() {
		if port.Name == ref || strconv.Itoa(port.Port) == ref {
			return port, true
		}
	}
	return ServePort{}, false
}

// validateProvides checks provides: names, and that each value refers only to this project's ports.
func (p *Project) validateProvides() error {
	if len(p.Provides) > maxProvides {
		return fmt.Errorf("%s: provides lists more than %d values", File, maxProvides)
	}
	for _, key := range slices.Sorted(maps.Keys(p.Provides)) {
		if !valueName.MatchString(key) || len(key) > maxNameBytes {
			return fmt.Errorf("%s: provides name %q must be 1 to %d of a-z, 0-9 and _, starting with a letter", File, key, maxNameBytes)
		}
		if _, ok := p.Serve.Port(key); ok {
			return fmt.Errorf("%s: provides.%s has the name of a serve port; give it another name", File, key)
		}
		parts, err := ParseValue(p.Provides[key])
		if err != nil {
			return fmt.Errorf("%s: provides.%s %w", File, key, err)
		}
		literal := len(parts) == 1 && parts[0].Name != "" && !strings.Contains(p.Provides[key], "{")
		for _, part := range parts {
			if part.Name == "" || literal {
				continue
			}
			if _, ok := p.Serve.Port(part.Name); !ok {
				return fmt.Errorf("%s: provides.%s refers to {%s}, which is not one of this project's serve ports", File, key, part.Name)
			}
		}
	}
	return nil
}

// ProvidesParts is a provides value parsed. A value that is a bare word is literal text there:
// provides refers to ports only inside braces.
func ProvidesParts(value string) []TemplatePart {
	if !strings.Contains(value, "{") {
		return []TemplatePart{{Literal: value}}
	}
	parts, _ := ParseValue(value)
	return parts
}

// validateUses checks uses: entries and fills in their defaults.
func (p *Project) validateUses() error {
	if len(p.Uses) > maxUses {
		return fmt.Errorf("%s: uses lists more than %d projects", File, maxUses)
	}
	for _, name := range slices.Sorted(maps.Keys(p.Uses)) {
		use := p.Uses[name]
		where := "uses." + name
		if !valueName.MatchString(name) || len(name) > maxNameBytes {
			return fmt.Errorf("%s: uses name %q must be 1 to %d of a-z, 0-9 and _, starting with a letter", File, name, maxNameBytes)
		}
		use.Repo = strings.TrimSuffix(strings.TrimSpace(use.Repo), ".git")
		if !repoIdent.MatchString(use.Repo) {
			return fmt.Errorf("%s: %s.repo %q must name the repository as host/owner/name, such as github.com/acme/api", File, where, use.Repo)
		}
		if strings.ContainsAny(use.Path, "\x00\r\n") || len(use.Path) > 4096 {
			return fmt.Errorf("%s: %s.path must be one line", File, where)
		}
		switch use.Start {
		case "":
			use.Start = StartNever
		case StartAuto, StartNever:
		default:
			return fmt.Errorf("%s: %s.start %q must be auto or never", File, where, use.Start)
		}
		switch use.InLoops {
		case "":
			use.InLoops = LoopsShared
		case LoopsShared, LoopsPrivate:
		default:
			return fmt.Errorf("%s: %s.in_loops %q must be shared or private", File, where, use.InLoops)
		}
		if use.ReadyTimeout != 0 && !validReadyTimeout(use.ReadyTimeout) {
			return fmt.Errorf("%s: %s.ready_timeout: %s must be from 1s to 1h", File, where, use.ReadyTimeout)
		}
		if len(use.Env) > maxUseEnv {
			return fmt.Errorf("%s: %s.env lists more than %d variables", File, where, maxUseEnv)
		}
		for _, variable := range slices.Sorted(maps.Keys(use.Env)) {
			if !envName.MatchString(variable) || strings.HasPrefix(variable, "COOP_") {
				return fmt.Errorf("%s: %s.env %q must be a variable name in capitals, outside COOP_", File, where, variable)
			}
			if _, err := ParseValue(use.Env[variable]); err != nil {
				return fmt.Errorf("%s: %s.env.%s %w", File, where, variable, err)
			}
		}
		p.Uses[name] = use
	}
	return nil
}

func validReadyTimeout(d time.Duration) bool { return d >= minReadyTimeout && d <= maxReadyTimeout }
