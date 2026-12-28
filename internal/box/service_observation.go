package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"go.yaml.in/yaml/v3"
)

const composeServiceLabel = "com.docker.compose.service"
const composeOneoffLabel = "com.docker.compose.oneoff"

// observedServicePorts narrows a frozen requested mapping to ports whose exact Compose-owned
// container is currently running, unpaused and healthy when it has a healthcheck, with the exact
// loopback binding Coop requested. An observation failure withholds only that service and remains
// available to supplement the original startup error.
func observedServicePorts(ctx context.Context, rt runtime.Runtime, workspace, composeFile, owner, network string, candidates []ServicePort) ([]ServicePort, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if len(candidates) > 512 {
		return nil, errors.New("service port observation exceeds its bound")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	abs, err := filepath.Abs(composeFile)
	if err != nil {
		return nil, err
	}
	projectName := ComposeProjectFor(workspace, owner)
	workingDir := filepath.Clean(filepath.Dir(abs))
	byService := make(map[string][]ServicePort)
	var order []string
	for _, candidate := range candidates {
		if _, exists := byService[candidate.Service]; !exists {
			order = append(order, candidate.Service)
		}
		byService[candidate.Service] = append(byService[candidate.Service], candidate)
	}
	var (
		observed []ServicePort
		problems []error
	)
	observe := rt.ServiceObserver(ctx)
	for _, service := range order {
		container, found, err := observe(map[string]string{
			composeProjectLabel:    projectName,
			composeWorkingDirLabel: workingDir,
			composeServiceLabel:    service,
			composeOneoffLabel:     "False",
		})
		if err != nil {
			problems = append(problems, fmt.Errorf("observe service %q: %w", service, err))
			continue
		}
		if !found {
			continue
		}
		observed = append(observed, eligibleObservedServicePorts(container, network, byService[service])...)
	}
	return observed, errors.Join(problems...)
}

func serviceContainerUp(container runtime.ServiceContainerObservation) bool {
	return container.Status == "running" && container.Running && !container.Paused &&
		(!container.Healthcheck || container.Health == "healthy")
}

func eligibleObservedServicePorts(container runtime.ServiceContainerObservation, network string, candidates []ServicePort) []ServicePort {
	if !serviceContainerUp(container) || network != "" && !container.Networks[network] {
		return nil
	}
	var observed []ServicePort
	for _, candidate := range candidates {
		key := strconv.Itoa(candidate.ContainerPort) + "/tcp"
		wantPort := strconv.Itoa(candidate.HostPort)
		for _, binding := range container.Ports[key] {
			if binding.HostIP == "127.0.0.1" && binding.HostPort == wantPort {
				observed = append(observed, candidate)
				break
			}
		}
	}
	return observed
}

func discoverObservedServicePorts(ctx context.Context, rt runtime.Runtime, workspace, composeFile, owner, network string, repoReadOnly bool, exposedRoots ...string) ([]ServicePort, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args, cleanup, _, err := snapshotComposeArgsForInspect(workspace, composeFile, owner, repoReadOnly, exposedRoots...)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	candidates, err := servicePortsWithArgsContext(ctx, rt, servicePortScope(workspace, owner), args)
	if err != nil {
		return nil, err
	}
	return observedServicePorts(ctx, rt, workspace, composeFile, owner, network, candidates)
}

// markServiceDefinitionKey asks a service start to label what it started from. Only a session asks: on
// a loop's services, a comment edited in the file would recreate every one of them at the next `up`.
type markServiceDefinitionKey struct{}

// Compose project names are path based. A session can outlive a checkout
// installed at that path, even when both checkouts have identical files.
type serviceCheckout struct {
	fileIdentity
	generation    uint32
	hasGeneration bool
}

func identifyServiceCheckout(repo string) (serviceCheckout, error) {
	info, err := os.Stat(repo)
	if err != nil {
		return serviceCheckout{}, fmt.Errorf("identify service checkout: %w", err)
	}
	id, ok := identityOf(info)
	if !ok || !info.IsDir() {
		return serviceCheckout{}, errors.New("cannot identify service checkout directory")
	}
	generation, ok := inodeGeneration(repo, info)
	return serviceCheckout{id, generation, ok}, nil
}

func (c serviceCheckout) check(repo string) error {
	current, err := identifyServiceCheckout(repo)
	if err != nil {
		return err
	}
	if c != current {
		return errors.New("service checkout changed during launch. Start the box again")
	}
	return nil
}

func (c serviceCheckout) definition(data []byte, services []string) string {
	// Open sessions resolve all services in whatever order Compose lists them.
	names := slices.Sorted(slices.Values(services))
	return serviceDefinition(data, append(names, fmt.Sprintf("checkout:%x:%x:%x:%t", c.dev, c.ino, c.generation, c.hasGeneration)))
}

// Docker sessions reuse an existing set of mounts. A new ignored file, a
// grant or a revocation can change those mounts without changing Compose.
// Keep file contents and ordinary saves out of the label.
func (c serviceCheckout) dockerDefinition(plans *shadowPlans, repo, file string, data []byte, services []string) (string, error) {
	if plans == nil {
		plans = &shadowPlans{}
	}
	base := c.definition(data, services)
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	approval := plans.approval(repo, file, data)
	bound := slices.ContainsFunc(services, func(name string) bool {
		for _, entry := range doc.Services[name].Volumes {
			source, _ := bindSourceTarget(entry)
			if serviceVolumeIsBind(entry, source) {
				return true
			}
		}
		return false
	})
	if !bound && len(approval.Volumes) == 0 {
		return base, nil
	}
	var pinned []string
	if len(approval.Images) > 0 {
		var err error
		pinned, err = activeElevatedServiceNames(plans, repo, file, data, approval)
		if err != nil {
			return "", err
		}
	}
	plan := plans.lookup(repo, file, data)
	if plan.err != nil {
		return "", plan.err
	}
	covers := plan.decoys
	if len(approval.Paths) > 0 {
		covers, _ = keepDecoysOutside(covers, approval.Paths)
	}
	h := sha256.New()
	fmt.Fprint(h, base)
	if bound {
		h.Write([]byte(serviceVolumeOptions))
		h.Write(plan.rules[:])
		// Fast joins skip the full guard admission. Bind the outside
		// registrations without scanning indexes or Git objects.
		if slices.ContainsFunc(services, func(name string) bool { return plan.gitBinds[name] }) {
			root, err := resolveExisting(repo)
			if err != nil {
				return "", err
			}
			tree := hostFileTree{root: root}
			if tree.mode(".git").IsDir() {
				left := fsfilter.MaxPaths
				for _, dir := range tree.gitChildren(".git/worktrees", &left) {
					if tree.mode(dir).IsDir() && tree.outsideWorktree(dir) {
						fmt.Fprintf(h, "\noutside %q", dir)
					}
				}
				if left < 0 {
					return "", errors.New("cannot verify linked worktrees for service reuse")
				}
			}
		}
	}
	for _, name := range slices.Sorted(slices.Values(services)) {
		if slices.Contains(pinned, name) {
			if approval.Images[name] == "" {
				return "", fmt.Errorf("service %q has no approved image ID — run 'coop up' again", name)
			}
			fmt.Fprintf(h, "\nimage %q %q", name, approval.Images[name])
		}
		if binds := plan.gitMounts[name]; len(binds) > 0 {
			fmt.Fprintf(h, "\nservice-git-v3 %q %v", name, binds)
		}
		for _, d := range covers[name] {
			policy := ""
			if d.bindSource != "" {
				src, err := plans.policySnapshot(repo, d)
				if err != nil {
					return "", err
				}
				policy = filepath.Base(src)
			}
			fmt.Fprintf(h, "\n%q %q %q %t %t %t %q", name, d.source, d.target, d.dir, d.private, d.writable, policy)
		}
	}
	definition := hex.EncodeToString(h.Sum(nil))
	plans.mu.Lock()
	plans.gitBase, plans.gitNames = definition, slices.Clone(services)
	plans.mu.Unlock()
	return definition, nil
}

// joinOpenSessionServices is joinSessionServices for an open session. It has no approval to compare
// with, so it matches what the session itself started: the file's bytes and service list, on the label
// that start wrote. Every service must still be up, with the ports it was given, or be a declared one-shot
// that finished (declaredOneShots), or `up` has work to do and the full launch path does it, with its wait.
// Recompute the covers under the shared side of the launch lock. A mismatch
// follows the regular start path, which takes the exclusive lock.
func joinOpenSessionServices(ctx context.Context, rt runtime.Runtime, spec RunSpec, projectRepo, file, owner string, sections *launchSections, exposedRoots ...string) (startedServices, bool) {
	if spec.SupervisorID == "" || owner == "" || spec.IsolatedParent != "" || spec.Review {
		return startedServices{}, false
	}
	unlock, err := lockServiceJoin(ctx, serviceStartRepo(spec, projectRepo), ComposeProjectFor(spec.Repo, owner), sections)
	if err != nil {
		return startedServices{}, false
	}
	defer unlock()
	return openSessionServicesRunning(ctx, rt, spec, file, owner, exposedRoots...)
}

// openSessionServicesRunning is the check joinOpenSessionServices makes, for a caller that holds the shared
// side of the lock. A session asks it before it starts a box too, so a box that would join does not wait.
func openSessionServicesRunning(ctx context.Context, rt runtime.Runtime, spec RunSpec, file, owner string, exposedRoots ...string) (startedServices, bool) {
	if spec.SupervisorID == "" || owner == "" || spec.IsolatedParent != "" || spec.Review {
		return startedServices{}, false
	}
	ctx = context.WithValue(ctx, isolatedServiceParentKey{}, spec.gateMounts())
	return stackRunning(ctx, rt, spec.Repo, file, owner, spec.RepoReadOnly, exposedRoots...)
}

// stackRunning reports whether owner's Compose project in repo already runs every service file
// declares, so `up` would have nothing to do. A session's own project (owner set) must also carry the
// definition label its start wrote; the checkout's own, which `coop up` starts, has none to match.
func stackRunning(ctx context.Context, rt runtime.Runtime, repo, file, owner string, repoReadOnly bool, exposedRoots ...string) (startedServices, bool) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	bound, err := rt.FreezeCompose(ctx)
	if err != nil {
		return startedServices{}, false
	}
	checkout, err := identifyServiceCheckout(repo)
	if err != nil {
		return startedServices{}, false
	}
	data, err := serviceComposeDefinition(ctx, file, repo, repoReadOnly)
	if err != nil || refuseRunningServiceWriters(ctx, bound, repo) != nil {
		return startedServices{}, false
	}
	// A running container alone does not prove its source watcher is
	// alive or its mounts match the current sharing permissions. Reuse
	// it through the ordinary start path under the exclusive lock.
	scope, _ := ctx.Value(isolatedServiceParentKey{}).(gateMountScope)
	if !scope.disposable && ctx.Value(gateServiceKey{}) == nil {
		sources, err := writableServiceSources(repo, file, data, nil)
		if err != nil || !sources.empty() || len(sources.Sockets) != 0 {
			return startedServices{}, false
		}
	}
	ctx = withShadowPlans(ctx)
	plans := shadowPlansFrom(ctx)
	args, cleanup, _, err := snapshotComposeArgsForStartDataMode(plans, nil, repo, file, owner, data, true, true, false, exposedRoots...)
	if err != nil {
		return startedServices{}, false
	}
	defer cleanup()
	services, err := resolvedComposeServices(ctx, bound, args, data, io.Discard)
	if err != nil {
		return startedServices{}, false
	}
	config, err := resolvedServiceConfig(ctx, bound, args)
	if err != nil {
		return startedServices{}, false
	}
	ports, err := parseServicePortsChecked(config, servicePortScope(repo, owner))
	if err != nil {
		return startedServices{}, false
	}
	oneShots, err := declaredOneShots(config)
	if err != nil {
		return startedServices{}, false
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return startedServices{}, false
	}
	labels := map[string]string{
		composeProjectLabel:    ComposeProjectFor(repo, owner),
		composeWorkingDirLabel: filepath.Clean(filepath.Dir(abs)),
		composeOneoffLabel:     "False",
	}
	if owner != "" {
		if bound.AppleReady() {
			labels[serviceDefinitionLabel] = checkout.definition(data, services)
		} else {
			labels[serviceDefinitionLabel], err = checkout.dockerDefinition(plans, repo, file, data, services)
			if err != nil {
				return startedServices{}, false
			}
		}
	}
	apple := appleStack{workspace: repo, file: file}
	var protections map[string]string
	if bound.AppleReady() {
		protections, err = apple.joinProtections(ctx, data, services, exposedRoots)
		if err != nil {
			return startedServices{}, false
		}
	}
	observe := bound.ServiceObserver(ctx)
	for i, service := range services {
		delete(labels, appleProtectionLabel)
		if protection := protections[service]; protection != "" {
			labels[appleProtectionLabel] = protection
		}
		labels[composeServiceLabel] = service
		container, found, err := observe(labels)
		if i == 0 && !found && err == nil && owner != "" && bound.IsDocker() {
			alternate, err := privateGitDefinition(ctx, labels[serviceDefinitionLabel], repo, file, data, services)
			if err != nil || alternate == "" {
				return startedServices{}, false
			}
			labels[serviceDefinitionLabel] = alternate
			container, found, err = observe(labels)
			if err != nil {
				return startedServices{}, false
			}
		}
		if err != nil || !found {
			return startedServices{}, false
		}
		published := slices.DeleteFunc(slices.Clone(ports), func(port ServicePort) bool { return port.Service != service })
		if container.Completed && oneShots[service] && len(published) == 0 {
			continue // A one-shot step already did its work.
		}
		if bound.AppleReady() {
			var step appleStep
			if step.health(apple.doc.Services[service].Healthcheck) != nil {
				return startedServices{}, false
			}
			if len(step.check) > 0 {
				if !step.healthy(ctx, bound, labels, container.ID) {
					return startedServices{}, false
				}
				// A slow probe may have outlived another service.
				if i+1 < len(services) {
					observe = bound.ServiceObserver(ctx)
				}
			}
		}
		if !serviceContainerUp(container) || len(eligibleObservedServicePorts(container, "", published)) != len(published) {
			return startedServices{}, false
		}
	}
	if checkout.check(repo) != nil {
		return startedServices{}, false
	}
	return startedServices{names: services, ports: ports}, true
}

// declaredOneShots names the services the resolved file says finish by design: another service waits for
// one to complete, or it says it never restarts. Exiting with status 0 cannot tell on its own, since a
// long-running service that is shut down cleanly ends the same way, and `up` has to start that one again.
func declaredOneShots(configJSON []byte) (map[string]bool, error) {
	var cfg struct {
		Services map[string]struct {
			Restart   string `json:"restart"`
			DependsOn map[string]struct {
				Condition string `json:"condition"`
			} `json:"depends_on"`
		} `json:"services"`
	}
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse resolved service configuration: %w", err)
	}
	oneShots := make(map[string]bool)
	for name, service := range cfg.Services {
		if service.Restart == "no" {
			oneShots[name] = true
		}
		for dependency, wait := range service.DependsOn {
			if wait.Condition == "service_completed_successfully" {
				oneShots[dependency] = true
			}
		}
	}
	return oneShots, nil
}

func servicePortNames(ports []ServicePort) []string {
	seen := make(map[string]bool)
	var names []string
	for _, port := range ports {
		if name := strings.TrimSpace(port.Service); name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}
