package box

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/runtime"
	"go.yaml.in/yaml/v3"
)

const appleStackLabel = "coop.apple.definition"
const appleProtectionLabel = "coop.apple.protection"
const appleStackLaunch = "coop.apple.launch"

type appleStack struct {
	view                                           *serviceView
	checkout                                       serviceCheckout
	review                                         *ServiceStartReview
	scope                                          *appleServiceScope
	controller                                     bool
	grants, opened                                 map[string][]string
	approval                                       ServiceApproval
	shadows                                        map[string][]serviceDecoy
	policyCopies                                   map[string][]byte
	pins                                           map[string]string
	rt                                             runtime.Runtime
	project, network, dir, file, workspace, launch string
	config                                         *config.Config
	doc                                            composeDoc
	labels, hosts, instances                       map[string]string
	ports                                          []ServicePort
	stderr                                         io.Writer
	filtered                                       bool
	rules                                          string
}

type appleServiceExit int

func (code appleServiceExit) Error() string {
	return fmt.Sprintf("service exited with status %d", int(code))
}

func (a *appleStack) command(ctx context.Context, args ...string) error {
	code, err := a.rt.RunInterruptible(ctx, nil, io.Discard, a.stderr, args...)
	if err != nil {
		return err
	}
	if code != 0 {
		if args[0] == "run" {
			return appleServiceExit(code)
		}
		return fmt.Errorf("the Apple Container %s command exited %d", args[0], code)
	}
	return nil
}

func (a *appleStack) resource(ctx context.Context, kind, id string) (runtime.AppleResource, error) {
	list := func() (runtime.AppleResource, bool, error) {
		rows, err := a.rt.AppleResources(ctx, kind, true, nil)
		for _, r := range rows {
			if r.ID != id {
				continue
			}
			if r.Configuration.Labels[composeProjectLabel] != a.project || a.scope != nil && (kind == "network" || a.scope.disposable) && r.Configuration.Labels[appleStackLaunch] != a.launch {
				return r, false, fmt.Errorf("%s %s is not owned by this project", kind, id)
			}
			return r, true, nil
		}
		return runtime.AppleResource{}, false, err
	}
	r, ok, err := list()
	if ok || err != nil {
		return r, err
	}
	args := []string{kind, "create", "--label", composeProjectLabel + "=" + a.project}
	if a.scope != nil && (kind == "network" || a.scope.disposable) {
		args = append(args, "--label", appleStackLaunch+"="+a.launch)
	}
	if kind == "network" && a.filtered {
		args = append(args, "--internal")
	}
	if err = a.command(ctx, append(args, id)...); err != nil {
		return r, err
	}
	r, ok, err = list()
	if !ok {
		return r, errors.Join(errors.New("new Apple resource missing"), err)
	}
	return r, err
}

func (a *appleStack) mounts(ctx context.Context, p appleStep, entries *[]runtime.AppleSubpath) ([]string, []Mount, error) {
	var args []string
	var binds []Mount
	for i, v := range p.service.Volumes {
		var source, target string
		var ro bool
		switch x := v.(type) {
		case string:
			parts := strings.SplitN(x, ":", 3)
			if len(parts) == 1 {
				target = x
			} else {
				source, target = parts[0], parts[1]
			}
			if len(parts) == 3 {
				ro = slices.Contains(strings.Split(parts[2], ","), "ro")
			}
		case map[string]any:
			source, _ = x["source"].(string)
			target, _ = x["target"].(string)
			ro, _ = x["read_only"].(bool)
		default:
			return nil, nil, errors.New("invalid service mount")
		}
		if !filepath.IsAbs(target) || strings.ContainsAny(target, ":\x00") || filepath.Clean(target) != target || appleReservedTarget(target) {
			return nil, nil, errors.New("invalid service mount target")
		}
		if source != "" && serviceVolumeIsBind(v, source) {
			source = serviceBindPath(a.file, source)
			st, err := os.Lstat(source)
			if err != nil {
				return nil, nil, err
			}

			original := source
			for _, d := range a.shadows[p.name] {
				if d.target != target {
					continue
				}
				file, dir, err := serviceDecoyPaths()
				if err != nil {
					return nil, nil, err
				}
				switch {
				case d.bindSource != "":
					body, e := a.policyCopy(d)
					if e != nil {
						return nil, nil, e
					}
					source, err = d.policyFile(body)
					if err != nil {
						return nil, nil, err
					}
				case d.dir:
					source = dir
				default:
					source = file
				}
				ro = true
			}
			if original == source {
				if !st.IsDir() && !st.Mode().IsRegular() {
					return nil, nil, errors.New("service path escapes its workspace or changed type")
				}
				spelled, root, e := workspaceRoots(a.workspace)
				if e != nil {
					return nil, nil, e
				}
				rel, ok := workspaceSubpath(source, spelled, root)
				if !ok || !filepath.IsLocal(rel) || target == runtime.AppleWorkspace {
					return nil, nil, errors.New("service path escapes workspace")
				}
				private := a.view != nil && !ro && !slices.Contains(a.opened[p.name], filepath.ToSlash(rel))
				*entries = append(*entries, runtime.AppleSubpath{Path: rel, Target: target, ReadOnly: ro, Private: private})
				destination := runtime.AppleWorkspace
				if private {
					root, destination = a.view.workspace(), runtime.AppleServiceSource
				}
				if !slices.ContainsFunc(binds, func(m Mount) bool { return m.Target == destination }) {
					binds = append(binds, Mount{Kind: Bind, Source: root, Target: destination})
				}
				continue
			}
		} else {
			decl, declared := a.doc.Volumes[source]
			if source == "" {
				source = fmt.Sprintf("%s-anonymous-%d", p.name, i)
			} else if !declared {
				return nil, nil, fmt.Errorf("unknown service volume %q", source)
			}
			if decl.External || decl.Name != "" {
				if decl.Name != "" {
					source = decl.Name
				}
				if a.review == nil || a.pins[p.name] == "" {
					return nil, nil, fmt.Errorf("service volume %q needs reviewed ownership", source)
				}
				identity, ok := a.review.VolumeIdentity(source)
				actual, present, err := a.rt.InspectAppleVolume(ctx, source)
				if !ok || err != nil || !present || identity != actual {
					return nil, nil, errors.Join(errors.New("reviewed service volume changed"), err)
				}
			} else {
				source = a.project + "_" + source
				if _, err := a.resource(ctx, "volume", source); err != nil {
					return nil, nil, err
				}
			}
		}
		value := source + ":" + target
		if ro {
			value += ":ro"
		}
		args = append(args, "-v", value)
	}
	if len(binds) > 0 {
		data, err := json.Marshal(*entries)
		if err != nil {
			return nil, nil, err
		}
		for _, bind := range binds {
			value := bind.Source + ":" + bind.Target
			if bind.Target == runtime.AppleWorkspace && !slices.ContainsFunc(*entries, func(e runtime.AppleSubpath) bool { return !e.Private && !e.ReadOnly }) {
				value += ":ro"
			}
			args = append(args, "-v", value)
		}
		args = append(args, "--label", runtime.AppleSubpathLabel+"="+string(data))
	}
	return args, binds, nil
}

type appleHealthFailure string

func (name appleHealthFailure) Error() string { return string(name) + " failed its health check" }

func (p appleStep) delay(elapsed time.Duration) time.Duration {
	if elapsed < p.grace {
		return min(p.startup, p.grace-elapsed)
	}
	return p.interval
}

func (p appleStep) wait(ctx context.Context, a *appleStack, id, instance string, reuse bool) (result error) {
	if len(p.check) == 0 {
		return nil
	}
	if parent := ctx; boxLaunchStart(ctx) {
		limited, cancel := context.WithTimeout(ctx, serviceReadyLimit)
		defer cancel()
		ctx = limited
		defer func() {
			if result != nil && parent.Err() == nil && limited.Err() != nil {
				result = servicesNotReady(p.name)
			}
		}()
	}
	// A reused VM is already past startup. Check immediately without
	// granting it another grace period on every up.
	start := time.Now()
	delay := p.delay(0)
	if reuse {
		p.grace, delay = 0, 0
	}
	for failures := 0; ; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		inGrace := time.Since(start) < p.grace
		probe, cancel := context.WithTimeout(ctx, p.timeout)
		code, err := a.rt.RunInterruptible(probe, nil, io.Discard, io.Discard, append([]string{"exec", id}, p.check...)...)
		timedOut := errors.Is(probe.Err(), context.DeadlineExceeded)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !timedOut {
			return err
		}
		if err == nil && code == 0 && !timedOut {
			return nil
		}
		if !inGrace {
			failures++
		}
		if failures >= p.retries {
			return appleHealthFailure(p.name)
		}
		// A failed exec can also mean the VM has exited. Only retry
		// while the same instance is still running under this name.
		rows, err := a.rt.AppleResources(ctx, "container", false, map[string]string{runtime.AppleInstance: instance})
		if err != nil {
			return err
		}
		if instance == "" || len(rows) != 1 || rows[0].ID != id {
			return appleHealthFailure(p.name)
		}
		delay = p.delay(time.Since(start))
	}
}

func appleHosts(dir string, hosts map[string]string) (string, error) {
	name := filepath.Join(dir, "hosts-"+newAppleLaunchID())
	var b strings.Builder
	b.WriteString("127.0.0.1 localhost\n::1 localhost\n")
	seen := map[string]bool{"localhost": true}
	for _, host := range slices.Sorted(maps.Keys(hosts)) {
		key := strings.TrimRight(strings.ToLower(host), ".")
		if key == "" || seen[key] {
			return "", errors.New("conflicting Apple service or credential hostname")
		}
		seen[key] = true
		if strings.ContainsAny(host, " \f\v\x00\t\r\n#") || host == "" {
			return "", errors.New("invalid host alias")
		}
		fmt.Fprintf(&b, "%s %s\n", hosts[host], host)
	}
	return name, os.WriteFile(name, []byte(b.String()), 0644)
}

func (a *appleStack) launchStep(ctx context.Context, p appleStep, id string) (result error) {
	if expected := a.pins[p.name]; expected != "" {
		alias := "coop-apple-service:" + newAppleLaunchID()
		release, err := pinAppleTag(ctx, a.rt, p.service.Image, alias, expected)
		if err != nil {
			return err
		}
		defer func() {
			if err := release(); err != nil {
				result = errors.Join(result, err)
			}
		}()
		p.service.Image = alias
	}
	var entries []runtime.AppleSubpath
	volumes, binds, err := a.mounts(ctx, p, &entries)
	if err != nil {
		return err
	}
	args := []string{"run", "--progress", "none", "--name", id, "--network", a.network, "--cap-drop", "NET_RAW"}
	if !p.complete {
		args = append(args, "-d")
	}
	if a.filtered && len(a.scope.policy.TLSPorts()) > 0 {
		args = append(args, "--dns", "127.0.0.53")
	} else if a.filtered {
		args = append(args, "--no-dns")
	}
	if a.filtered && a.rules == "" {
		return errors.New("missing private service firewall")
	}
	cfg := a.config.Clone()
	if p.service.MemLimit != nil {
		cfg.Memory = fmt.Sprint(p.service.MemLimit)
	}
	if p.service.Cpus != nil {
		cfg.CPUs = fmt.Sprint(p.service.Cpus)
	}
	args = append(args, appleVMResources(cfg.Memory, cfg.CPUs)...)
	if p.service.Restart != "" || a.controller || cfg.CPUs != "" || cfg.Memory != "" || len(volumes) > 0 || a.filtered || len(p.service.Ports) > 0 || len(a.ports) > 0 {
		guard, err := prepareAppleGuest(ctx, a.rt, cfg, a.dir, binds, func(string) {}, a.rules, snapshotScope{service: true, opened: a.opened[p.name]}, a.grants[p.name])
		if err != nil {
			return err
		}

		defer func() {
			if err := guard.release(); err != nil {
				result = errors.Join(result, err)
			}
		}()
		if folders := a.opened[p.name]; len(folders) != 0 {
			guard.checkFolders = func() error {
				return checkOpenedFolders(a.workspace, map[string][]string{p.name: folders}, a.approval)
			}
		}
		if a.review != nil && len(a.review.Volumes) > 0 {
			guard.reviewVolumes = func(ctx context.Context) error {
				return a.review.verify(ctx, a.rt, a.workspace, a.file, a.review.data)
			}
		}
		guard.policy.Restart = p.service.Restart
		guard.policy.Subpaths = entries
		return a.startContainer(ctx, p, id, append(args, volumes...), guard)
	}
	return a.startContainer(ctx, p, id, append(args, volumes...), nil)
}

func (a *appleStack) planProtection(ctx context.Context, data []byte) (hidden []string, err error) {
	plans := shadowPlansFrom(ctx)
	if plans == nil {
		plans = &shadowPlans{}
	}
	a.shadows, hidden, _, err = plans.plan(a.workspace, a.file, data)
	if err != nil {
		return nil, err
	}
	found := plans.lookup(a.workspace, a.file, data)
	defer func() {
		if err == nil {
			warnServiceFolders(a.workspace, found.unreadable, found.unlinked, a.opened)
		}
	}()
	if grant, ok := ApprovedServiceSecrets(a.workspace, a.file, data); ok {
		names, e := activeElevatedServiceNames(plans, a.workspace, a.file, data, grant)
		if e != nil {
			return nil, e
		}
		a.pins = map[string]string{}
		for _, name := range names {
			if grant.Images[name] == "" {
				return nil, fmt.Errorf("missing approved image for %s", name)
			}
			a.pins[name] = grant.Images[name]
		}
		decoys := a.shadows
		a.shadows, hidden = keepDecoysOutside(decoys, grant)
		a.grants = grantedFilesystemPaths(decoys, a.shadows)
		a.opened, a.approval = openedFolders(decoys, grant), grant
	}
	return hidden, nil
}

func serviceWorkspaceBound(s serviceSpec) bool {
	for _, volume := range s.Volumes {
		source, _ := bindSourceTarget(volume)
		if serviceVolumeIsBind(volume, source) {
			return true
		}
	}
	return false
}

// Use the exact same bytes for the mounted policy copy and its reuse label.
func (a *appleStack) policyCopy(d serviceDecoy) ([]byte, error) {
	path := d.bindSource
	if b, ok := a.policyCopies[path]; ok {
		return b, nil
	}
	body, err := readServicePolicy(a.workspace, d)
	if err != nil {
		return nil, err
	}
	if a.policyCopies == nil {
		a.policyCopies = make(map[string][]byte)
	}
	a.policyCopies[path] = body
	return body, nil
}

// Exact decoys need no workspace admission. Keep the remaining roots
// in first-mount order to compare a new admission with a running VM.
func (a *appleStack) protection(name string, guard *appleAdmission) (string, error) {
	var privateRoots []bool
	parts := []string{a.pins[name]}
	spelled, host, err := workspaceRoots(a.workspace)
	if err != nil {
		return "", err
	}
volumes:
	for _, v := range a.doc.Services[name].Volumes {
		source, target := bindSourceTarget(v)
		if !serviceVolumeIsBind(v, source) {
			continue
		}
		for _, d := range a.shadows[name] {
			if d.target != target {
				continue
			}
			kind := "file"
			if d.dir {
				kind = "directory"
			}
			if d.bindSource != "" {
				body, err := a.policyCopy(d)
				if err != nil {
					return "", err
				}
				kind = fmt.Sprintf("policy:%x", sha256.Sum256(body))
				if d.pointer != (worktreeMount{}) {
					kind += fmt.Sprintf(":%o", d.pointer.mode)
				}
			}
			parts = append(parts, target, kind)
			continue volumes
		}
		_, write := serviceVolumeTargetAccess(v)
		rel, _ := workspaceSubpath(serviceBindPath(a.file, source), spelled, host)
		private := a.view != nil && write && !slices.Contains(a.opened[name], filepath.ToSlash(rel))
		if !slices.Contains(privateRoots, private) {
			privateRoots = append(privateRoots, private)
		}
	}
	if len(privateRoots) == 0 {
		return serviceDefinition([]byte("decoys"), parts), nil
	}
	if guard != nil && len(guard.snapshots) != len(privateRoots) {
		return "", errors.New("missing service workspace admission")
	}
	var snapshots []*filesystemSnapshot
	for i, private := range privateRoots {
		root, grants := host, a.grants[name]
		var shares *checkShares
		if private {
			root, grants, shares = a.view.workspace(), nil, &a.view.shares
			parts = append(parts, "service-source:"+a.view.key())
		}
		if guard != nil {
			if guard.snapshots[i].root != root {
				return "", errors.New("wrong service workspace admission")
			}
			snapshots = append(snapshots, guard.snapshots[i])
			continue
		}
		profile, err := filesystemVolumeProfile(root, a.dir)
		if err != nil {
			return "", err
		}
		snapshot, err := snapshotScope{service: true, shares: shares, opened: a.opened[name]}.capture(root, profile, grants, nil)
		if err != nil {
			return "", err
		}
		snapshots = append(snapshots, snapshot)
	}
	digest, err := serviceProtectionDigest(snapshots)
	if err != nil {
		return "", err
	}
	return serviceDefinition([]byte(digest), parts), nil
}

// appleServiceTempDir is privateWorkspaceTempDir for a folder that names this process as its owner, so
// ReapAppleFolders takes what a killed one left.
func appleServiceTempDir(workspace, prefix string, exposed ...string) (string, error) {
	dir, err := privateWorkspaceTempDir(workspace, prefix, exposed...)
	if err == nil {
		recordRunOwner(dir, tempDirOwner(dir, os.Getpid()))
	}
	return dir, err
}

// Compute expectations separately from observation. A shared-lock join
// may decline a stale VM but only an exclusive start may replace it.
func (a *appleStack) joinProtections(ctx context.Context, data []byte, services, exposed []string) (map[string]string, error) {
	if err := yaml.Unmarshal(data, &a.doc); err != nil {
		return nil, err
	}
	want := map[string]string{}
	for _, name := range services {
		service, ok := a.doc.Services[name]
		if !ok {
			return nil, errors.New("unknown Apple service")
		}
		if !serviceWorkspaceBound(service) {
			continue
		}
		if a.dir == "" {
			dir, err := appleServiceTempDir(a.workspace, appleJoinDirPrefix, exposed...)
			if err != nil {
				return nil, err
			}
			a.dir = dir
			defer os.RemoveAll(dir)
			if _, err := a.planProtection(ctx, data); err != nil {
				return nil, err
			}
		}
		digest, err := a.protection(name, nil)
		if err != nil {
			return nil, err
		}
		want[name] = digest
	}
	return want, nil
}

func (a *appleStack) startContainer(ctx context.Context, p appleStep, id string, args []string, guard *appleAdmission) error {
	labels := maps.Clone(a.labels)
	if serviceWorkspaceBound(p.service) {
		protection, err := a.protection(p.name, guard)
		if err != nil {
			return err
		}
		labels[appleProtectionLabel] = protection
	}
	labels[composeServiceLabel] = p.name
	labels[runtime.AppleStopSeconds] = fmt.Sprint(p.stopSeconds)
	labels[appleStackLaunch] = a.launch
	labels["coop.apple.aliases"] = strings.Join(appleAliases(p.service), ",")
	labels[runtime.AppleInstance] = newAppleLaunchID() + newAppleLaunchID()
	if len(p.check) > 0 {
		labels[appleCheckLabel] = p.checkDigest()
	}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", k+"="+labels[k])
	}
	if len(a.hosts) > 0 {
		name, err := appleHosts(a.dir, a.hosts)
		if err != nil {
			return err
		}
		args = append(args, "-v", name+":/etc/hosts:ro")
	}
	env := slices.Clone(p.env)
	uses, _ := ctx.Value(usesEnvKey{}).(UsesEnvironment)
	own, _ := appleValues(p.service.Environment)
	for k, v := range uses.Env {
		if _, set := own[k]; !set {
			env = append(env, k+"="+v)
		}
	}
	if a.scope != nil {
		var err error
		env, err = a.scope.attach(ctx, p.name, guard, env, slices.Sorted(maps.Keys(a.doc.Services)))
		if err != nil {
			return err
		}
	}
	if len(env) > 0 {
		name := filepath.Join(a.dir, "env-"+newAppleLaunchID())
		if err := os.WriteFile(name, []byte(strings.Join(env, "\n")+"\n"), 0600); err != nil {
			return err
		}
		args = append(args, "--env-file", name)
	}
	var publisher *applePublisher
	if !a.filtered {
		mappings, e := serviceMappings(p, a.ports)
		if e != nil {
			return e
		}
		if len(mappings) > 0 {
			publisher, e = guard.publisher(mappings)
			if e != nil {
				return e
			}
			defer publisher.close()
		}
	}
	if guard != nil {
		options, err := guard.launchOptions()
		if err != nil {
			return err
		}
		args = append(args, options...)
	}
	args = append(args, p.args...)
	args = append(args, p.service.Image)
	args = append(args, p.cmd...)
	_, err := guard.run(ctx, func(child context.Context) (int, error) { return 0, a.command(child, args...) })
	// A stopped VM alone says nothing about its exit code. A later
	// service can attest only the specific migration we waited for.
	if err == nil {
		a.instances[p.name] = labels[runtime.AppleInstance]
	}
	if err == nil && p.complete {
		a.labels[runtime.AppleCompleted+labels[runtime.AppleInstance]] = "true"
	}
	if err == nil && !p.complete && publisher != nil {
		return publisher.detach()
	}
	return err
}

func (a *appleStack) step(ctx, probeCtx context.Context, p appleStep, checks map[string]func() error) error {
	id := a.project + "-" + p.name
	labels := map[string]string{composeProjectLabel: a.project, composeServiceLabel: p.name}
	if a.scope != nil {
		labels[appleStackLaunch] = a.launch
		id += "-" + a.launch[:10]
	}
	rows, err := a.rt.AppleResources(ctx, "container", true, labels)
	if err != nil {
		return err
	}
	if len(rows) > 1 || len(rows) == 1 && rows[0].ID != id {
		return errors.New("conflicting service identity")
	}
	reuse := len(rows) == 1 && !a.filtered && rows[0].Configuration.Labels[appleStackLabel] == a.labels[appleStackLabel] && rows[0].Status.State == "running"
	if reuse && serviceWorkspaceBound(p.service) {
		protection, err := a.protection(p.name, nil)
		if err != nil {
			return err
		}
		reuse = rows[0].Configuration.Labels[appleProtectionLabel] == protection
	}
	if len(rows) == 1 && !reuse {
		if _, err = a.rt.RemoveByLabels(ctx, labels); err != nil {
			return err
		}
		rows = nil
	}
	if len(rows) == 0 {
		if err = a.launchStep(ctx, p, id); err != nil {
			return err
		}
	}
	if p.complete {
		if len(rows) > 0 {
			return errors.New("completion dependency is still running")
		}
		return nil
	}
	if reuse {
		a.instances[p.name] = rows[0].Configuration.Labels[runtime.AppleInstance]
	}
	rows, err = a.rt.AppleResources(ctx, "container", false, labels)
	if err != nil || len(rows) != 1 || rows[0].ID != id {
		return errors.Join(errors.New("service is not running"), err)
	}
	addr, err := rows[0].Address(a.network)
	if err != nil {
		return err
	}
	if a.scope != nil {
		a.scope.addresses[p.name] = addr.String()
	}
	for _, name := range append(appleAliases(p.service), p.name) {
		if ip := a.hosts[name]; ip != "" && ip != addr.String() {
			return errors.New("ambiguous service alias")
		}
		a.hosts[name] = addr.String()
	}
	// Start the probe clock with this VM. Only service_healthy edges
	// wait on it before startup. A service_started dependent can itself make it healthy.
	if len(p.check) > 0 {
		instance := rows[0].Configuration.Labels[runtime.AppleInstance]
		var failure error
		done := make(chan struct{})
		go func() {
			failure = p.wait(probeCtx, a, id, instance, reuse)
			close(done)
		}()
		checks[p.name] = func() error { <-done; return failure }
	}
	return nil
}

// Static host mappings must always match. For restart edges, also bind
// to the dependency VM so a replacement at the same IP is observed.
func (a *appleStack) stepHash(p appleStep, definition string) string {
	parts := []string{definition}
	for _, name := range slices.Sorted(maps.Keys(p.deps)) {
		if p.deps[name].Restart {
			parts = append(parts, name, a.instances[name])
		}
	}
	hosts, _ := json.Marshal(a.hosts)
	return serviceDefinition(hosts, parts)
}

func (a *appleStack) startSteps(ctx context.Context, steps []appleStep, definitions map[string]string) (string, error) {
	// An optional failure allows that dependent to start. Like up --wait,
	// the final result still accounts for every selected service.
	failures := map[string]error{}
	// Service proxies outlive startup. Only the probes share this shorter lifetime.
	probeCtx, cancel := context.WithCancel(ctx)
	checks := map[string]func() error{}
	defer func() {
		cancel()
		for _, check := range checks {
			_ = check()
		}
	}()
	for _, p := range steps {
		if err := ctx.Err(); err != nil {
			return p.name, err
		}
		for _, name := range slices.Sorted(maps.Keys(p.deps)) {
			edge := p.deps[name]
			failure := failures[name]
			if edge.Condition == "service_healthy" && failure == nil {
				if check := checks[name]; check != nil {
					failure = check()
					if _, unhealthy := failure.(appleHealthFailure); failure != nil && !unhealthy {
						return name, failure
					}
				} else {
					failure = fmt.Errorf("%s has no health check", name)
				}
			}
			if failure == nil {
				continue
			}
			if edge.Required {
				return name, failure
			}
			if a.stderr != nil {
				fmt.Fprintf(a.stderr, "Warning: %s is starting without optional dependency %s: %v\n", p.name, name, failure)
			}
		}
		if err := a.checkout.check(a.workspace); err != nil {
			return p.name, err
		}
		a.labels[appleStackLabel] = a.stepHash(p, definitions[p.name])
		if err := a.step(ctx, probeCtx, p, checks); err != nil {
			// Never swallow an admission error joined to a process exit.
			_, exited := err.(appleServiceExit)
			if ctx.Err() != nil || !p.complete || !exited {
				return p.name, err
			}
			failures[p.name] = err
		}
	}
	for name, check := range checks {
		failures[name] = check()
	}
	for _, p := range steps {
		if err := failures[p.name]; err != nil {
			return p.name, err
		}
	}
	return "", nil
}

type appleFilteredStack struct{}

func startAppleServices(ctx context.Context, rt runtime.Runtime, checkout serviceCheckout, workspace, file, owner, network string, labels map[string]string, stderr io.Writer, review *ServiceStartReview, selected []string, data []byte, exposed ...string) (startedServices, error) {
	var result startedServices
	beforeComposeSnapshot()
	if err := checkServiceBindSources(workspace, file, data, selected); err != nil {
		return result, err
	}
	if err := validateIsolatedServiceVolumes(ctx, rt, workspace, file, owner, data); err != nil {
		return result, err
	}

	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return result, err
	}
	controller, _ := ctx.Value(controllerServicesKey{}).(*config.Config)
	if controller != nil {
		if controller.CPUs == "" || controller.Memory == "" || controller.Pids == "" || controller.Pids == "unlimited" || controller.Pids == "0" {
			return result, errors.New("controller services need finite resource limits")
		}
		for name, svc := range doc.Services {
			svc.Cpus, svc.MemLimit = controller.CPUs, controller.Memory
			svc.Ports = nil
			doc.Services[name] = svc
		}
	}
	steps, err := appleSteps(doc, selected)
	if err != nil {
		return result, err
	}
	if limit, _ := ctx.Value(controllerServiceBudgetKey{}).(int); limit > 0 && len(steps) > limit {
		return result, errors.New("service count exceeds reservation")
	}
	if len(steps) == 0 {
		return result, nil
	}
	for _, p := range steps {
		result.names = append(result.names, p.name)
	}
	defer trackServiceStarts(ctx, rt, workspace, file, result.names)()
	resolved, err := appleServiceConfig(steps)
	if err != nil {
		return result, err
	}
	ports, err := parseServicePortsChecked(resolved, servicePortScope(workspace, owner))
	if err != nil {
		return result, err
	}
	state, err := config.StateHome()
	if err != nil {
		return result, err
	}
	dir, err := appleServiceTempDir(workspace, appleStartDirPrefix, exposed...)
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(dir)
	project := ComposeProjectFor(workspace, owner)
	if network == "" {
		network = project + "_default"
	}
	scope, filtered := ctx.Value(appleFilteredStack{}).(*appleServiceScope)
	if filtered {
		approval := scope.approval
		if approval == nil || len(approval.Services) == 0 {
			return result, errors.New("missing Apple service approval")
		}
		if err := checkApprovedServicesData(approval, data); err != nil {
			return result, err
		}
	}
	if filtered || controller != nil {
		ports = nil
	}
	a := &appleStack{checkout: checkout, review: review, scope: scope, rt: rt, dir: dir, project: project, network: network, workspace: workspace, file: file, launch: newAppleLaunchID(), doc: doc, stderr: stderr, labels: map[string]string{}, hosts: map[string]string{}, instances: map[string]string{}, ports: ports, filtered: filtered, config: &config.Config{LocalDir: filepath.Join(state, "coop"), Pids: "4096"}}
	if filtered {
		a.launch = scope.launch
	}
	result.hidden, err = a.planProtection(ctx, data)
	if err != nil {
		return result, err
	}
	a.view, err = prepareServiceView(ctx, rt, workspace, file, owner, data, selected)
	if err != nil {
		return result, err
	}
	defer a.view.close()
	if a.view != nil {
		if shadowPlansFrom(ctx) == nil {
			ctx = withShadowPlans(ctx)
		}
		shadowPlansFrom(ctx).view = a.view
	}
	maps.Copy(a.labels, labels)
	a.labels[composeProjectLabel] = project
	a.labels[composeWorkingDirLabel] = filepath.Clean(filepath.Dir(file))
	a.labels[composeOneoffLabel] = "False"
	if controller != nil {
		job, _ := ctx.Value(controllerServiceJobKey{}).(string)
		_, daemon := rt.ComposeBinding()
		if job == "" || daemon == "" {
			return result, errors.New("missing controller service identity")
		}
		a.controller = true
		a.config.Pids = controller.Pids
		a.labels[controllerServiceJobLabel] = job
		a.labels[controllerServiceDaemonLabel] = fmt.Sprintf("%x", sha256.Sum256([]byte(daemon)))
	}
	if mark, _ := ctx.Value(markServiceDefinitionKey{}).(bool); mark {
		a.labels[serviceDefinitionLabel] = checkout.definition(data, result.names)
	}
	if err := checkout.check(workspace); err != nil {
		return result, err
	}
	// A checkout can keep a healthy sibling when another definition
	// changes. Session owners still require the entire definition above.
	uses, _ := ctx.Value(usesEnvKey{}).(UsesEnvironment)
	identity, err := json.Marshal([]any{uses.Env, network, filtered, controller != nil, a.labels, a.config.Pids})
	if err != nil {
		return result, err
	}
	definitions := map[string]string{}
	for _, p := range steps {
		one := doc
		one.Services = map[string]serviceSpec{p.name: p.service}
		spec, err := yaml.Marshal(one)
		if err != nil {
			return result, err
		}
		definitions[p.name] = serviceDefinition(spec, []string{string(identity), a.pins[p.name]})
	}
	resource, err := a.resource(ctx, "network", network)
	if err != nil {
		return result, err
	}
	if filtered {
		prefix, err := netip.ParsePrefix(resource.Status.IPv4Subnet)
		gw, e := netip.ParseAddr(resource.Status.IPv4Gateway)
		if err != nil || e != nil || !prefix.Contains(gw) || resource.Configuration.Mode != "hostOnly" {
			return result, errors.New("invalid private Apple service network")
		}
		a.rules, err = appleServiceFirewall(prefix, gw)
		a.rules = networkgateway.AppleRedirect(scope.policy.TLSPorts(), append(slices.Clone(scope.protected), prefix)) + a.rules
		if err != nil {
			return result, err
		}
	}
	if name, err := a.startSteps(ctx, steps, definitions); err != nil {
		clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		failed, _ := rt.AppleServiceFailure(clean, project, name, a.launch, failedServiceTail)
		_, cleanup := rt.RemoveByLabels(clean, map[string]string{composeProjectLabel: project, appleStackLaunch: a.launch})
		if len(failed) > 0 {
			var status appleServiceExit
			if errors.As(err, &status) {
				failed[0].ExitCode = int(status)
			}
			failed[0].Unhealthy = strings.HasSuffix(err.Error(), "failed its health check")
			err = &ServicesNotStarted{Err: err, Failed: failed}
		}
		return result, errors.Join(fmt.Errorf("start %s: %w", name, err), cleanup)
	}
	result.ports = ports
	return result, nil
}

func appleReservedTarget(target string) bool {
	for _, r := range []string{"/run/coop-admission", "/.coop-service-init", "/.coop-direct.sock", "/.coop-filtered.sock", runtime.AppleWorkspace, runtime.AppleServiceSource} {
		if target == "/" || target == r || strings.HasPrefix(target, r+"/") || strings.HasPrefix(r, target+"/") {
			return true
		}
	}
	return false
}

const appleCheckLabel = "coop.apple.health"

func (p appleStep) checkDigest() string {
	body, _ := json.Marshal(p.check)
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

// Only run a check the VM was created with. A modified checkout must
// never get to inject a command into an already running service.
func (p appleStep) healthy(ctx context.Context, rt runtime.Runtime, labels map[string]string, instance string) bool {
	match := maps.Clone(labels)
	match[runtime.AppleInstance] = instance
	match[appleCheckLabel] = p.checkDigest()
	rows, err := rt.AppleResources(ctx, "container", false, match)
	if err != nil || len(rows) != 1 {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	code, err := rt.RunInterruptible(probe, nil, io.Discard, io.Discard, append([]string{"exec", rows[0].ID}, p.check...)...)
	return code == 0 && err == nil
}
