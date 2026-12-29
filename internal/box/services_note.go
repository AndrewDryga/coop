package box

import (
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
)

// servePublication is one serve port's outcome, decided once so the note the agent reads and the
// publish arguments the runtime gets cannot disagree about whether a port reached the host.
type servePublication struct {
	Port, Host int
	Bind       int // the host port this box binds when it is not Host: an editor session forwards Host to it
	Published  bool
	HostTaken  bool // an editor session could not take Host, so a browser does not reach this box there yet
	Beside     bool // this box is not the project's dev server, so it leaves Host to that one and is reached at Bind
	Unassigned bool // added after the editor session started, so the session gave it no port to bind
}

// servePublicationFor decides one port. In an editor session (ServeBinds set) only the supervisor
// holds the stable port, so a port it gave this box no private one for, because it was added after the
// session started, stays unpublished rather than racing the session's other boxes.
func (spec RunSpec) servePublicationFor(port int, free func(int) bool) servePublication {
	s := servePublication{Port: port, Host: project.HostPort(spec.serveWorkspace(), port), Bind: spec.ServeBinds[port], HostTaken: spec.ServeTaken[port], Beside: spec.serveBeside}
	if spec.ServeBinds == nil || s.Bind != 0 {
		s.Published = free(s.bound())
	} else {
		s.Unassigned = true
	}
	return s
}

// bound is the host port this box actually publishes on.
func (s servePublication) bound() int {
	if s.Bind != 0 {
		return s.Bind
	}
	return s.Host
}

// browser is the host port a browser reaches this box at.
func (s servePublication) browser() int {
	if s.Beside {
		return s.bound()
	}
	return s.Host
}

// besideDevServer reports whether this box leaves the project's stable host ports to its dev server.
// A project with a serve.command has one, coop up --serve, and any other box holding those ports, such
// as a coop run left in the background, would keep it from getting them. A box that runs the same
// command is that dev server however it was started. An editor session decides its own boxes' ports.
func (spec RunSpec) besideDevServer(serve project.Serve) bool {
	if !spec.Serve || len(spec.servePorts) == 0 || spec.ServeBinds != nil || serve.Command == "" {
		return false
	}
	return !spec.isDevServer() && !slices.Equal(spec.Cmd, config.ShellSplit(serve.Command))
}

// privateServeBinds picks a private host port for each serve port of a box beside the dev server.
// Docker binds it when the box starts; a port lost before that is the skipped port any publish can meet.
func privateServeBinds(repo string, ports []int) (map[int]int, error) {
	stable := make(map[int]bool, len(ports))
	for _, port := range ports {
		stable[project.HostPort(repo, port)] = true
	}
	binds := make(map[int]int, len(ports))
	// Held together until all are picked, so no two ports of this box get the same one.
	for _, port := range ports {
		listener, err := PickPrivatePort(ListenLoopback, stable)
		if err != nil {
			return nil, fmt.Errorf("pick a private host port: %w", err)
		}
		defer listener.Close()
		binds[port] = listener.Addr().(*net.TCPAddr).Port
	}
	return binds, nil
}

// ListenLoopback asks the kernel for any free loopback port.
func ListenLoopback() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }

// PickPrivatePort returns a listener from listen on a free port that is none of the stable ports. A
// stable port nothing holds yet is free, and the kernel may hand it out; a box published on it would
// keep its owner from ever taking it. A rejected pick stays open until a good one comes back, so the
// kernel cannot offer it again.
func PickPrivatePort(listen func() (net.Listener, error), stable map[int]bool) (net.Listener, error) {
	var rejected []net.Listener
	defer func() {
		for _, l := range rejected {
			_ = l.Close()
		}
	}()
	for {
		listener, err := listen()
		if err != nil {
			return nil, err
		}
		if !stable[listener.Addr().(*net.TCPAddr).Port] {
			return listener, nil
		}
		rejected = append(rejected, listener)
	}
}

type serviceLaunchState int

const (
	servicesNotConfigured serviceLaunchState = iota
	servicesRunning
	servicesObserved
	servicesFailed
	servicesUnknown
)

type serviceLaunchOutcome struct {
	state serviceLaunchState
	err   error
}

// servePublicationPlan decides each serve port once. The host port is stable workspace discovery
// (project.HostPort hashes the workspace path), so its URL is announced even when another process
// from this workspace already holds it; only this box's publish mapping is conditional.
func servePublicationPlan(cfg *config.Config, spec RunSpec, free func(int) bool) []servePublication {
	if len(spec.servePorts) == 0 || cfg.Egress != "open" {
		return nil
	}
	plan := make([]servePublication, 0, len(spec.servePorts))
	for _, port := range spec.servePorts {
		plan = append(plan, spec.servePublicationFor(port, free))
	}
	return plan
}

// requestedServePublicationPlan is the Run boundary: callers may use servePublicationPlan to
// assemble an explicitly requested publication, but a launch that did not opt into Serve must not
// probe host ports or write host-facing URLs into the agent's instructions.
func requestedServePublicationPlan(cfg *config.Config, spec RunSpec, free func(int) bool) []servePublication {
	if !spec.Serve {
		return nil
	}
	return servePublicationPlan(cfg, spec, free)
}

// launchServePlan is the one publish decision the agent's note reads and the runtime applies. A
// filtered box made it already, for its gateway controller's arguments (filteredPublish), so
// asking here would probe the host a second time and could tell the agent something else.
func launchServePlan(cfg *config.Config, spec RunSpec, filtered *filteredExecution, free func(int) bool) []servePublication {
	if filtered != nil {
		return filtered.servePlan
	}
	return requestedServePublicationPlan(cfg, spec, free)
}

// claimedLaunchServePlan is launchServePlan for a launch that binds its own host ports, with the
// release of the workspace's publish claim it took (claimedPortFree). A filtered launch decided its
// plan, and took its claim, when it was prepared. An open box binds its ports when its container
// starts, well after this probe, so without the claim two open boxes started together both find a
// port free and Docker refuses to start the second. A box that publishes nothing keeps no claim.
func claimedLaunchServePlan(cfg *config.Config, spec RunSpec, filtered *filteredExecution, free func(int) bool,
	claim func(repo string) (func(), bool, error),
) (plan []servePublication, release func()) {
	if filtered != nil {
		return filtered.servePlan, func() {}
	}
	free, release = claimedPortFree(spec, free, claim)
	plan = requestedServePublicationPlan(cfg, spec, free)
	if len(publishedServePorts(plan)) == 0 {
		release()
	}
	return plan, release
}

// publishedServePorts are the box ports a plan actually bound on the host.
func publishedServePorts(plan []servePublication) []int {
	var ports []int
	for _, s := range plan {
		if s.Published {
			ports = append(ports, s.Port)
		}
	}
	return ports
}

// stableServePorts are the box ports a plan bound on their stable host ports itself, not on an
// editor session's private ones: the dev server the host browser, and a project that uses this
// one, reach.
func stableServePorts(plan []servePublication) []int {
	var ports []int
	for _, s := range plan {
		if s.Published && s.Bind == 0 {
			ports = append(ports, s.Port)
		}
	}
	return ports
}

// servicesNote is the few lines an agent reads once so it never burns a turn diagnosing a host
// condition it cannot see: whether sidecar startup was proved, where each proved service answers
// from INSIDE the box, which
// serve ports reached the host, and — the case that matters most — that the run continued without
// its services, and why. Everything here is known before the box starts. It is empty when there is
// nothing to say (no configured services and nothing to publish), so a plain project pays nothing.
func servicesNote(services serviceLaunchOutcome, ports []ServicePort, joined bool, serve []servePublication) string {
	var lines []string
	switch {
	case services.state == servicesNotConfigured:
	case services.state == servicesFailed && len(ports) == 0:
		detail := "service startup failed"
		if services.err != nil {
			detail = strings.TrimSpace(services.err.Error())
		}
		lines = append(lines,
			"- Sibling service startup failed: "+detail+".",
			"  co:op could not confirm any available sibling service, so it injected no service URL or forwarder.",
			"  A human retries them with `coop up`.")
	case services.state == servicesFailed:
		detail := "service startup failed"
		if services.err != nil {
			detail = strings.TrimSpace(services.err.Error())
		}
		lines = append(lines,
			"- Sibling service startup was partial: "+detail+".",
			"  Only the services observed below are available; a human retries the full set with `coop up`.")
		lines = append(lines, servicePortAvailabilityLines(ports, joined)...)
	case services.state == servicesObserved:
		detail := "Sibling service startup was not requested"
		if services.err != nil {
			detail += ": " + strings.TrimSpace(services.err.Error())
		}
		lines = append(lines, "- "+detail+"; co:op observed these existing services:")
		lines = append(lines, servicePortAvailabilityLines(ports, joined)...)
	case services.state == servicesUnknown:
		detail := "startup was not requested"
		if services.err != nil {
			detail = strings.TrimSpace(services.err.Error())
		}
		lines = append(lines, "- Sibling service availability was not checked: "+detail+".")
	case len(ports) == 0:
		lines = append(lines, "- Sibling services started, but none exposes a port, so there is nothing to connect to.")
	case !joined:
		lines = append(lines, "- Sibling services are running, but this box is not on their network (networking is off), so it cannot reach them.")
	default:
		lines = append(lines, servicePortAvailabilityLines(ports, joined)...)
	}
	return noteSection(append(lines, serveLines(serve)...))
}

// filteredServicesNote is servicesNote for a filtered box. Its approved services start with the
// box, and a failed start stops the launch, so a running box has them; it reaches each by its
// Compose name through its network rules, never at a forwarded localhost port.
func filteredServicesNote(services *preparedFilteredServices, serve []servePublication) string {
	var lines []string
	if services != nil && len(services.names) > 0 {
		lines = append(lines, "- Sibling services "+strings.Join(services.names, ", ")+" run with this box. Reach each by its name, at the URL in its COOP_SERVICE_<NAME>_URL variable, as far as your network rules allow.")
	}
	return noteSection(append(lines, serveLines(serve)...))
}

func serveLines(serve []servePublication) []string {
	var lines []string
	for _, s := range serve {
		if s.Published {
			if s.Beside {
				lines = append(lines, fmt.Sprintf("- your port %d is published: a browser on the host reaches it at http://localhost:%d. COOP_SERVE_URL_%d is the URL of this project's dev server, which `coop up --serve` runs in another box", s.Port, s.browser(), s.Port))
				continue
			}
			if s.HostTaken {
				lines = append(lines, fmt.Sprintf("- your port %d is published, but a browser on the host does not reach it yet: host port %d is in use by another program", s.Port, s.Host))
				continue
			}
			lines = append(lines, fmt.Sprintf("- your port %d is published: a browser on the host reaches it at http://localhost:%d", s.Port, s.Host))
		} else if s.Unassigned {
			lines = append(lines, fmt.Sprintf("- your port %d is NOT published: it was added after this editor session started; a human restarts the session to publish it", s.Port))
		} else {
			lines = append(lines, fmt.Sprintf("- your port %d is NOT published: host port %d is already in use by another process", s.Port, s.bound()))
		}
	}
	return lines
}

func noteSection(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "\n# Services and ports (coop) — what this box actually got\n" + strings.Join(lines, "\n") + "\n"
}

func servicePortAvailabilityLines(ports []ServicePort, joined bool) []string {
	if !joined {
		return []string{"- Sibling services are running, but this box is not on their network (networking is off), so it cannot reach them."}
	}
	sorted := append([]ServicePort(nil), ports...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Service != sorted[j].Service {
			return sorted[i].Service < sorted[j].Service
		}
		return sorted[i].ContainerPort < sorted[j].ContainerPort
	})
	lines := make([]string, 0, len(sorted))
	for _, p := range sorted {
		lines = append(lines, fmt.Sprintf("- sidecar %s: %s://localhost:%d from this box (its own port %d; also %s:%d by name on the services network)",
			p.Service, p.Scheme, p.HostPort, p.ContainerPort, p.Service, p.ContainerPort))
	}
	return lines
}

// appendInstructionNote adds a launch-time section to every agent's already written instruction
// file. The files are generated under this run's private parent and are not mounted yet, so
// rewriting them is the same act as writing them; the facts simply became known after the
// instructions were assembled, because sidecars start after the box's files are laid out.
func appendInstructionNote(mounts []extraMount, note string) error {
	if note == "" {
		return nil
	}
	for _, m := range mounts {
		f, err := os.OpenFile(m.host, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("append services note to %s: %w", m.host, err)
		}
		_, err = f.WriteString(note)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("append services note to %s: %w", m.host, err)
		}
	}
	return nil
}
