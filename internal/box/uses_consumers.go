package box

import (
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A producer's API often has to name its callers, as CORS does, and a caller's URL is its stable
// serve port, which depends on where its checkout is. So a producer's boxes get the URLs of the
// consumers whose approved uses: name its checkout, read from the same approvals its network join
// reads. The producer approves nothing: it learns who already may reach it.

// Consumer is a checkout on this computer whose approved uses: name a producer, with the URLs of
// its own dev server.
type Consumer struct {
	Path  string
	Name  string // the folder's name, as it appears in COOP_CONSUMER_<NAME>_<PORT>_URL
	Ports []UsePort
}

// Consumers are the checkouts whose approved uses: resolve to producer, sorted by path, each with
// its serve ports at their stable host ports. A consumer whose project file no longer loads has no
// URLs: the producer can't fix it, and the consumer's own runs report it.
func Consumers(producer string) ([]Consumer, error) {
	approved, err := usesConsumersOf(producer)
	var out []Consumer
	for _, path := range slices.Sorted(maps.Keys(consumerPaths(approved))) {
		consumer := Consumer{Path: path, Name: consumerName(path)}
		if p, err := project.Load(path); err == nil {
			for _, port := range p.Serve.Entries() {
				consumer.Ports = append(consumer.Ports, UsePort{ServePort: port, HostPort: project.HostPort(path, port.Port)})
			}
		}
		out = append(out, consumer)
	}
	return out, err
}

func consumerPaths(approved []usesConsumer) map[string]bool {
	paths := map[string]bool{}
	for _, c := range approved {
		paths[c.path] = true
	}
	return paths
}

// consumerName is a folder's name as a variable name part: upper case, anything outside A-Z and 0-9
// as an underscore.
func consumerName(path string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, filepath.Base(path))
}

// ConsumerEnvironment is COOP_CONSUMER_URLS, every consumer URL joined by commas as CORS lists take
// them, and COOP_CONSUMER_<NAME>_<PORT>_URL for each consumer port. COOP_CONSUMER_URLS is set when
// there is none, so a dev server can read it unconditionally. Two folders with one name (two
// checkouts of one project) that serve one port give one variable name: the path that sorts first
// keeps it, and both URLs stay in COOP_CONSUMER_URLS.
func ConsumerEnvironment(consumers []Consumer) map[string]string {
	env := map[string]string{}
	var urls []string
	for _, c := range consumers {
		for _, port := range c.Ports {
			if !slices.Contains(urls, port.URL()) {
				urls = append(urls, port.URL())
			}
			name := "COOP_CONSUMER_" + c.Name + "_" + strconv.Itoa(port.Port) + "_URL"
			if _, taken := env[name]; !taken {
				env[name] = port.URL()
			}
		}
	}
	env["COOP_CONSUMER_URLS"] = strings.Join(urls, ",")
	return env
}

// consumerEnvironment is ConsumerEnvironment for a project at repo that declares serve ports, and
// nothing for one that declares none: only a dev server is reached, so only it has consumers. A
// failed read of the approvals is a warning and empty variables: a run is never refused over them.
func consumerEnvironment(repo string, p *project.Project) map[string]string {
	if len(p.Serve.Ports) == 0 {
		return nil
	}
	consumers, err := Consumers(repo)
	if err != nil {
		ui.Warn("uses: the projects that use this one can't be listed, so COOP_CONSUMER_URLS is empty: %s", ui.SafeInline(firstErrorLine(err)))
		return ConsumerEnvironment(nil)
	}
	return ConsumerEnvironment(consumers)
}
