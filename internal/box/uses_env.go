package box

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// UsesEnvironment is what one consumer's boxes and services get from its dependencies.
type UsesEnvironment struct {
	// Env is every variable: each env: entry, and its COOP_USES_<NAME>_<VARIABLE> twin.
	Env map[string]string
	// Ports are the producers' host ports the variables name, which an open box forwards from its own
	// localhost.
	Ports []int
	// Down names each dependency whose dev server is not running, for the run to be told.
	Down []string
	// Private names each in_loops: private dependency a loop or editor session left out.
	Private []string
}

// ResolveUsesEnvironment is the environment the consumer at repo gets from its approved uses: for a
// run of this kind ("" for coop up). A dependency that does not resolve, or dependencies nobody
// approved, give nothing, with a warning on stderr: the run starts without them rather than not at
// all.
func ResolveUsesEnvironment(ctx context.Context, repo string, p *project.Project, kind forkspace.ExecutionKind) UsesEnvironment {
	if len(p.Uses) == 0 {
		return UsesEnvironment{}
	}
	review, err := ReviewUses(ctx, repo, p)
	switch {
	case err != nil:
		ui.Warn("uses: %s; this run starts without its variables", ui.SafeInline(firstErrorLine(err)))
		return UsesEnvironment{}
	case review.Pending():
		ui.Warn("uses: the dependencies have not been approved; this run starts without their variables. Review them: coop approve")
		return UsesEnvironment{}
	}
	return usesEnvironment(review.Uses, loopOrSession(kind))
}

// loopOrSession is whether a run is a loop's, a review's or an editor session's, which in_loops:
// governs, rather than one a person started: coop up, coop run or an agent in a terminal.
func loopOrSession(kind forkspace.ExecutionKind) bool {
	return !slices.Contains([]forkspace.ExecutionKind{"", forkspace.ExecutionInteractive, forkspace.ExecutionForkInteractive}, kind)
}

// usesEnvironment is the uses: environment. A loop or editor session shares the dev server you run
// (in_loops: shared) and never starts one. One that asks for its own (in_loops: private) gets no
// variables for that dependency: Coop does not start a dev server per run, and pointing the run at
// yours would share what it asked to keep apart.
func usesEnvironment(uses []ResolvedUse, isolated bool) UsesEnvironment {
	out := UsesEnvironment{Env: map[string]string{}}
	for _, use := range uses {
		if use.Missing() {
			continue
		}
		if isolated && use.InLoops == project.LoopsPrivate {
			out.Private = append(out.Private, use.Name)
			continue
		}
		for variable, value := range use.Env {
			out.Env[variable] = value
			out.Env["COOP_USES_"+strings.ToUpper(use.Name)+"_"+variable] = value
		}
		for _, port := range use.Ports {
			if !slices.Contains(out.Ports, port.HostPort) {
				out.Ports = append(out.Ports, port.HostPort)
			}
		}
		if use.URL == "" && !use.Running() {
			out.Down = append(out.Down, use.Name)
		}
	}
	slices.Sort(out.Ports)
	return out
}

func firstErrorLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}

// usesHostAlias is the name an open box reaches this computer by, which coop-entry's forwarders
// connect to: Docker Desktop and OrbStack route it to the host's loopback, where the producer's
// ports listen.
const usesHostAlias = "host.docker.internal"

// usesRunArgs are the docker run arguments for an open or filtered box: each variable, and in an
// open box the host alias its forwarders connect through. forwards are COOP_FORWARD entries, which
// the caller joins with the services' own, so localhost:<port> in the box reaches the producer at
// the URL the host browser uses.
func usesRunArgs(env UsesEnvironment, open bool) (args, forwards []string) {
	for _, name := range slices.Sorted(maps.Keys(env.Env)) {
		args = append(args, "-e", name+"="+env.Env[name])
	}
	if !open || len(env.Ports) == 0 {
		return args, nil
	}
	args = append(args, "--add-host", usesHostAlias+":host-gateway")
	for _, port := range env.Ports {
		forwards = append(forwards, fmt.Sprintf("%d:%s:%d", port, usesHostAlias, port))
	}
	return args, forwards
}

// usesNote tells the agent which dependencies are down, and that a filtered box can't reach them.
func usesNote(env UsesEnvironment, open bool) string {
	var b strings.Builder
	if len(env.Down) > 0 {
		fmt.Fprintf(&b, "\nThese projects' dev servers, from uses: in .agent/project.yaml, are not running: %s. "+
			"Their variables are set, but their URLs will not answer until someone starts them on the host.\n", strings.Join(env.Down, ", "))
	}
	if len(env.Private) > 0 {
		fmt.Fprintf(&b, "\nThese projects in uses: ask for a dev server of their own for each loop or editor session (in_loops: private), "+
			"which Coop does not start, so their variables are not set: %s.\n", strings.Join(env.Private, ", "))
	}
	if !open && len(env.Ports) > 0 {
		b.WriteString("\nThis box has filtered networking, so it can't reach the other projects' dev servers that uses: names. Their variables are set.\n")
	}
	return b.String()
}

type usesEnvKey struct{}

// WithUsesEnvironment hands a service start the environment its services get from uses:.
func WithUsesEnvironment(ctx context.Context, env UsesEnvironment) context.Context {
	if len(env.Env) == 0 {
		return ctx
	}
	return context.WithValue(ctx, usesEnvKey{}, env)
}

// writeUsesServiceOverride writes a Compose override giving every service the uses: variables. A
// service that sets one itself keeps its own value, and the person is told once.
func writeUsesServiceOverride(ctx context.Context, data []byte, services []string, workspace string, exposedRoots ...string) (path string, cleanup func(), err error) {
	env, _ := ctx.Value(usesEnvKey{}).(UsesEnvironment)
	if len(env.Env) == 0 || len(services) == 0 {
		return "", func() {}, nil
	}
	own := serviceEnvironmentNames(data)
	var b strings.Builder
	b.WriteString("services:\n")
	for _, service := range services {
		fmt.Fprintf(&b, "  %s:\n    environment:\n", strconv.Quote(service))
		for _, name := range slices.Sorted(maps.Keys(env.Env)) {
			if slices.Contains(own[service], name) {
				ui.Warn("Service %s sets %s itself, so it keeps its own value instead of the one from uses:", ui.SafeInline(service), name)
				continue
			}
			// Compose expands $ in a file's values; these are literal.
			fmt.Fprintf(&b, "      %s: %s\n", name, strconv.Quote(strings.ReplaceAll(env.Env[name], "$", "$$")))
		}
	}
	dir, err := privateWorkspaceTempDir(workspace, "coop-compose-", exposedRoots...)
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "coop-compose-override-uses.yml")
	if err := os.WriteFile(path, []byte(b.String()), 0o400); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// serviceEnvironmentNames is the variables each service's environment: sets, in either of the
// forms Compose takes: a mapping, or a list of NAME=value or NAME.
func serviceEnvironmentNames(data []byte) map[string][]string {
	var doc struct {
		Services map[string]struct {
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	names := map[string][]string{}
	for service, def := range doc.Services {
		node := def.Environment
		switch node.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				names[service] = append(names[service], node.Content[i].Value)
			}
		case yaml.SequenceNode:
			for _, item := range node.Content {
				name, _, _ := strings.Cut(item.Value, "=")
				names[service] = append(names[service], name)
			}
		}
	}
	return names
}
