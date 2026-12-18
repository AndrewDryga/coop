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
	// Consumer is the checkout whose approval this came from: one side of each pair network.
	Consumer string
	// Approved is the exact grant set behind this environment. A reviewed
	// service start compares it again after waiting for its producers.
	Approved []UseGrant
	// Env is every variable: each env: entry, and its COOP_USES_<NAME>_<VARIABLE> twin.
	Env map[string]string
	// Reach is each dependency on this computer whose ports the variables name. A box reaches it over a
	// private network (uses_network.go), at the localhost URL the host browser uses.
	Reach []UsesReach
	// Down names each dependency whose dev server is not running, for the run to be told.
	Down []string
	// Private names each in_loops: private dependency a loop or editor session left out.
	Private []string
}

// UsesReach is one producer a box reaches: its checkout and the ports the variables name.
type UsesReach struct {
	Name     string
	Producer string
	Ports    []UsePort
}

// ResolveUsesEnvironment is the environment the project at repo gets for a run of this kind (""
// for coop up): from its approved uses:, and, when it serves, the URLs of the projects that use it
// (uses_consumers.go). A dependency that does not resolve, or dependencies nobody approved, give
// nothing, with a warning on stderr: the run starts without them rather than not at all.
func ResolveUsesEnvironment(ctx context.Context, repo string, p *project.Project, kind forkspace.ExecutionKind) UsesEnvironment {
	env := resolveDependencies(ctx, repo, p, kind)
	if consumers := consumerEnvironment(repo, p); consumers != nil {
		if env.Env == nil {
			env.Env = map[string]string{}
		}
		maps.Copy(env.Env, consumers)
	}
	return env
}

func resolveDependencies(ctx context.Context, repo string, p *project.Project, kind forkspace.ExecutionKind) UsesEnvironment {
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
	env := usesEnvironment(review.Uses, loopOrSession(kind))
	env.Consumer, env.Approved = repo, review.Approved
	return env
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
		if use.URL != "" {
			continue // a remote dev server: the variables name its URL, which no network of Coop's reaches
		}
		if len(use.Ports) > 0 {
			out.Reach = append(out.Reach, UsesReach{Name: use.Name, Producer: use.Path, Ports: slices.Clone(use.Ports)})
		}
		if !use.Running() {
			out.Down = append(out.Down, use.Name)
		}
	}
	return out
}

func firstErrorLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}

// usesRunArgs are the docker run arguments for a box: each variable, and the URLs of its project's
// own dev server. forwards are the COOP_FORWARD entries for the producers it reaches, which the
// caller joins with the services' own, so localhost:<port> in the box reaches the producer at the
// URL the host browser uses.
func usesRunArgs(env UsesEnvironment, links usesLinks) (args, forwards []string) {
	for _, name := range slices.Sorted(maps.Keys(env.Env)) {
		args = append(args, "-e", name+"="+env.Env[name])
	}
	return append(args, links.own.env()...), links.forwards()
}

// usesNote tells the agent whether its project's own dev server runs, which dependencies are down,
// and which ones this box can't reach.
func usesNote(env UsesEnvironment, links usesLinks) string {
	var b strings.Builder
	b.WriteString(links.ownNote())
	if len(env.Down) > 0 {
		fmt.Fprintf(&b, "\nThese projects' dev servers, from uses: in .agent/project.yaml, are not running: %s. "+
			"Their variables are set, but their URLs will not answer until someone starts them on the host.\n", strings.Join(env.Down, ", "))
	}
	if len(env.Private) > 0 {
		fmt.Fprintf(&b, "\nThese projects in uses: ask for a dev server of their own for each loop or editor session (in_loops: private), "+
			"which co:op does not start, so their variables are not set: %s.\n", strings.Join(env.Private, ", "))
	}
	var unreached []string
	for _, reach := range env.Reach {
		if !slices.Contains(links.reached(), reach.Name) {
			unreached = append(unreached, reach.Name)
		}
	}
	if len(unreached) > 0 {
		fmt.Fprintf(&b, "\nThis box can't reach these projects' dev servers from uses: in .agent/project.yaml: %s. "+
			"Their variables are set, but their URLs will not answer here.\n", strings.Join(unreached, ", "))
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
