package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// ServicePort is a sidecar service port coop publishes per-workspace: a service's `expose`d
// container port, mapped to a stable host port (project.HostPort of the workspace's canonical
// path). The SAME host port feeds the compose publish (on the host), the in-box forwarder, and the
// COOP_SERVICE_<NAME>_URL env — so one URL, localhost:<HostPort>, works identically both sides.
type ServicePort struct {
	Service       string
	ContainerPort int
	HostPort      int
	Scheme        string // its `coop.service.scheme` label, else its image's, else "http" (serviceScheme)
	// URL marks the one port COOP_SERVICE_<NAME>_URL names: the `coop.service.port` label's, else
	// the first one listed. Every port is still published and forwarded.
	URL bool
}

// ServicePorts returns the per-workspace host-port mapping for a repo's sidecars: it asks the
// runtime for the resolved compose config and reads each service's `expose` ports. Best-effort —
// no compose file, no docker, or a parse error yields nothing (sidecars just aren't published).
// `expose` (not `ports`) is the opt-in marker: it publishes nothing on its own, so coop's override
// adds the only host mapping (no double-publish).
func ServicePorts(rt runtime.Runtime, workspacePath, composeFile string, exposedRoots ...string) []ServicePort {
	return SessionServicePorts(rt, workspacePath, composeFile, "", exposedRoots...)
}

// SessionServicePorts is ServicePorts for the services one owner starts as its own Compose project
// (runServiceOwner: a coop acp session's boxes use the supervisor's id), whose host ports are keyed
// by that owner as well as the workspace (servicePortScope). The empty owner is the workspace's own.
func SessionServicePorts(rt runtime.Runtime, workspacePath, composeFile, owner string, exposedRoots ...string) []ServicePort {
	if composeFile == "" {
		return nil
	}
	args, cleanup, _, err := snapshotComposeArgs(workspacePath, composeFile, false, exposedRoots...)
	if err != nil {
		return nil
	}
	defer cleanup()
	ports, _ := servicePortsWithArgs(context.Background(), rt, servicePortScope(workspacePath, owner), args)
	return ports
}

// servicePortsWithArgs is the ports to publish and the names of the services the same resolved
// configuration holds, sorted. A configuration that cannot be read yields neither.
func servicePortsWithArgs(ctx context.Context, rt runtime.Runtime, workspacePath string, args []string) ([]ServicePort, []string) {
	var buf bytes.Buffer
	configArgs := append(append([]string(nil), args...), "config", "--format", "json")
	if err := runCompose(ctx, rt, &buf, io.Discard, "config --format json", configArgs); err != nil {
		return nil, nil
	}
	return parseServicePorts(buf.Bytes(), workspacePath), resolvedServiceNames(buf.Bytes())
}

// resolvedServiceNames is what `compose config --services` prints, sorted, read from the JSON form
// of the same configuration: both leave out services behind an inactive profile.
func resolvedServiceNames(configJSON []byte) []string {
	var cfg struct {
		Services map[string]json.RawMessage `json:"services"`
	}
	if json.Unmarshal(configJSON, &cfg) != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(cfg.Services))
}

const maxResolvedServiceConfigBytes = 4 << 20

type boundedServiceConfig struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedServiceConfig) Write(p []byte) (int, error) {
	written := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining < 0 {
		remaining = 0
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.overflow = true
	}
	_, _ = b.buf.Write(p)
	return written, nil
}

func (b *boundedServiceConfig) Bytes() []byte { return b.buf.Bytes() }

// servicePortsWithArgsContext is the strict discovery form: it is bounded, cancellable and
// distinguishes a valid empty Compose config from an unavailable or malformed observation.
func servicePortsWithArgsContext(ctx context.Context, rt runtime.Runtime, workspacePath string, args []string) ([]ServicePort, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	config, err := resolvedServiceConfig(ctx, rt, args)
	if err != nil {
		return nil, err
	}
	return parseServicePortsChecked(config, workspacePath)
}

// resolvedServiceConfig is `compose config --format json`, bounded and cancellable.
func resolvedServiceConfig(ctx context.Context, rt runtime.Runtime, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if rt.AppleReady() {
		return appleResolvedConfig(ctx, args)
	}
	var out boundedServiceConfig
	out.limit = maxResolvedServiceConfigBytes
	configArgs := append(append([]string(nil), args...), "config", "--format", "json")
	code, err := rt.RunInterruptible(ctx, nil, &out, io.Discard, configArgs...)
	if err != nil {
		return nil, fmt.Errorf("inspect resolved service configuration: %w", err)
	}
	if out.overflow {
		return nil, errors.New("resolved service configuration exceeds 4 MiB")
	}
	if code != 0 {
		return nil, fmt.Errorf("compose config --format json exited with status %d", code)
	}
	return out.Bytes(), nil
}

// parseServicePorts is the pure core of ServicePorts: given `docker compose config --format json`
// output and a workspace path, it returns the expose→host-port mapping, in a deterministic order
// (services sorted, ports as listed). Only plain integer container ports are handled in v1.
func parseServicePorts(configJSON []byte, workspacePath string) []ServicePort {
	ports, _ := parseServicePortsChecked(configJSON, workspacePath)
	return ports
}

func parseServicePortsChecked(configJSON []byte, workspacePath string) ([]ServicePort, error) {
	var cfg struct {
		Services map[string]struct {
			Image  string            `json:"image"`
			Expose []string          `json:"expose"`
			Labels map[string]string `json:"labels"`
		} `json:"services"`
	}
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse resolved service configuration: %w", err)
	}
	if cfg.Services == nil {
		return nil, errors.New("parse resolved service configuration: missing services object")
	}
	canon := canonicalWorkspace(workspacePath)
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []ServicePort
	for _, name := range names {
		svc := cfg.Services[name]
		label := svc.Labels["coop.service.scheme"] // coop.service.scheme: https
		if label != "" && !validServiceScheme(label) {
			return nil, fmt.Errorf("service %q: coop.service.scheme must be a plain URI scheme", name)
		}
		first := len(out)
		for _, e := range svc.Expose {
			port, err := strconv.Atoi(strings.TrimSpace(e))
			if err != nil || port < 1 || port > 65535 {
				continue
			}
			out = append(out, ServicePort{
				Service:       name,
				ContainerPort: port,
				// Key on service+port, so two services sharing a container port — or a sidecar port
				// equal to a serve.port — never collide on one host port.
				HostPort: project.HostPortFor(canon, name+":"+strconv.Itoa(port)),
				Scheme:   serviceScheme(label, svc.Image, port),
			})
		}
		exposed := make([]int, 0, len(out)-first)
		for _, port := range out[first:] {
			exposed = append(exposed, port.ContainerPort)
		}
		chosen, err := serviceURLPort(name, svc.Labels[servicePortLabel], exposed)
		if err != nil {
			return nil, err
		}
		for i := first; i < len(out); i++ {
			if out[i].ContainerPort == chosen {
				out[i].URL = true
				break
			}
		}
	}
	return out, nil
}

// serviceURLEnv is the open box's COOP_SERVICE_<NAME>_URL arguments: one per service, for the port
// marked URL. Every port is still forwarded (forwardEnv); only the variable names a single one.
func serviceURLEnv(ports []ServicePort) []string {
	var env []string
	for _, p := range ports {
		if p.URL {
			env = append(env, "-e", fmt.Sprintf("COOP_SERVICE_%s_URL=%s://localhost:%d", serviceEnvName(p.Service), p.Scheme, p.HostPort))
		}
	}
	return env
}

// servicePortLabel picks the port a service's COOP_SERVICE_<NAME>_URL names when it exposes more
// than one, such as a database beside its admin page.
const servicePortLabel = "coop.service.port"

// serviceURLPort is the one port a service's COOP_SERVICE_<NAME>_URL names: the label's when it is
// set, else the first exposed. A variable holds one value, so it names one chosen port rather than
// the last one listed. A label naming a port the service does not expose is
// refused, since the variable would otherwise silently name a different port. Zero means none.
func serviceURLPort(service, label string, exposed []int) (int, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		if len(exposed) == 0 {
			return 0, nil
		}
		return exposed[0], nil
	}
	port, err := strconv.Atoi(label)
	if err != nil || !slices.Contains(exposed, port) {
		return 0, fmt.Errorf("service %q: %s must be one of its expose ports", service, servicePortLabel)
	}
	return port, nil
}

// serviceScheme is the scheme of a service's COOP_SERVICE_<NAME>_URL on port, in an open box and a
// filtered one alike: the one its coop.service.scheme label names, else the one its image speaks on
// that port when Coop knows it, else http. Coop never wraps a service's traffic in TLS, so https is
// only ever the label's word for a service that serves TLS itself. The known images are the ones
// `coop init --services` writes whose clients take a URL of another scheme; OpenSearch, and
// RabbitMQ's management API, answer http.
func serviceScheme(label, image string, port int) string {
	if label != "" {
		return label
	}
	name, _, _ := strings.Cut(image, "@")        // a digest follows the name
	name = name[strings.LastIndex(name, "/")+1:] // a registry and a namespace come before it
	name, _, _ = strings.Cut(name, ":")          // a tag follows it
	if scheme, ok := imageSchemes[name+":"+strconv.Itoa(port)]; ok {
		return scheme
	}
	if scheme, ok := imageSchemes[name]; ok {
		return scheme
	}
	return "http"
}

// imageSchemes maps an image's name, or its name and a port, to the scheme its clients' URLs use.
// Valkey speaks Redis's protocol and MariaDB MySQL's, and their clients take those URLs.
var imageSchemes = map[string]string{
	"postgres":       "postgres",
	"redis":          "redis",
	"valkey":         "redis",
	"mysql":          "mysql",
	"mariadb":        "mysql",
	"mongo":          "mongodb",
	"memcached":      "memcached",
	"rabbitmq":       "amqp",
	"rabbitmq:15672": "http",
	"mailpit:1025":   "smtp",
}

func validServiceScheme(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	first := value[0]
	if !(first >= 'A' && first <= 'Z' || first >= 'a' && first <= 'z') {
		return false
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// writeServiceOverride writes a temp compose override publishing each ServicePort to
// 127.0.0.1:<HostPort>:<ContainerPort>, and returns its path + a cleanup func. Merged as a second
// `-f`, it adds the loopback host mapping the base file's `expose` deliberately left off.
func writeServiceOverride(sp []ServicePort, workspace string, exposedRoots ...string) (path string, cleanup func(), err error) {
	bySvc := map[string][]ServicePort{}
	var order []string
	for _, p := range sp {
		if _, ok := bySvc[p.Service]; !ok {
			order = append(order, p.Service)
		}
		bySvc[p.Service] = append(bySvc[p.Service], p)
	}
	var b strings.Builder
	b.WriteString("services:\n")
	for _, svc := range order {
		fmt.Fprintf(&b, "  %s:\n    ports:\n", strconv.Quote(svc))
		for _, p := range bySvc[svc] {
			fmt.Fprintf(&b, "      - \"127.0.0.1:%d:%d\"\n", p.HostPort, p.ContainerPort)
		}
	}
	dir, err := privateWorkspaceTempDir(workspace, "coop-compose-", exposedRoots...)
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "coop-compose-override-ports.yml")
	if err := os.WriteFile(path, []byte(b.String()), 0o400); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// forwardEnv renders the COOP_FORWARD value coop-entry consumes: "<hostPort>:<service>:<containerPort>"
// entries, comma-joined — one in-box loopback forwarder per sidecar port. Empty when there are none.
func forwardEnv(sp []ServicePort) string {
	parts := make([]string, 0, len(sp))
	for _, p := range sp {
		parts = append(parts, fmt.Sprintf("%d:%s:%d", p.HostPort, p.Service, p.ContainerPort))
	}
	return strings.Join(parts, ",")
}

// serviceEnvName upcases a service name into the COOP_SERVICE_<NAME>_URL env slot (non-alphanumerics
// → underscore), e.g. "keycloak" → "KEYCLOAK", "auth-db" → "AUTH_DB".
func serviceEnvName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
