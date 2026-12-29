package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

// servicesNeedRules refuses a filtered box in a project that has services but
// no approved service grant. An open box joins the services' network; a
// filtered one never does, so each service it uses is a rule the person asks
// for and approves. The refusal drafts those rules from the Compose file, whole,
// so they can be pasted as they are wherever the file declares a service's port. review is the command
// that reviews them (see servicesReviewCommand).
func servicesNeedRules(cfg *config.Config, spec RunSpec, composeFile, review string) error {
	refusal := &ServicesNeedRules{name: networkLaunchName(spec), review: review}
	if composeFile != "" {
		var empty bool
		refusal.Services, refusal.digests, empty = serviceRuleDrafts(composeFile, spec)
		if empty {
			if cfg.ServicesNet == "" {
				return nil
			}
			composeFile = ""
		}
	}
	if composeFile == "" {
		refusal.Reason = "a filtered box does not join the network COOP_SERVICES_NET names"
		refusal.TurnOff = "Unset COOP_SERVICES_NET, or set box.network: false in " + project.File
		return refusal
	}
	refusal.Reason = "filtered boxes reach project services only through approved network rules"
	refusal.Ask = "Ask for each service it uses under box.egress_rules in " + project.File + ":"
	refusal.TurnOff = "To start without project services, set box.network: false."
	drafts := refusal.Services
	if len(drafts) == 0 { // a Compose file coop cannot read still gets the rule's whole shape
		drafts = []ServiceDraft{{Name: "<service>"}}
	}
	rules := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		if len(draft.Ports) == 0 {
			refusal.Fill = "Replace <port> with the port the service listens on."
		}
		rules = append(rules, draft.RuleText())
	}
	refusal.Rules = strings.Join(rules, "\n")
	return refusal
}

// forHandshake applies HandshakeOnly: nothing runs in that box to use a port or join a service network,
// or to change the project, so it sees the project read-only.
func (spec RunSpec) forHandshake() RunSpec {
	if spec.HandshakeOnly {
		spec.Network, spec.Serve, spec.servePorts, spec.RepoReadOnly = false, false, nil, true
	}
	return spec
}

// checkServicesHaveRules is the refusal itself, shared by the launch and an editor session asking early.
func checkServicesHaveRules(cfg *config.Config, spec RunSpec, composeFile string, approved []egress.Grant) error {
	if len(approved) == 0 && spec.Network && (composeFile != "" || cfg.ServicesNet != "") {
		return servicesNeedRules(cfg, spec, composeFile, servicesReviewCommand(cfg, spec))
	}
	return nil
}

// checkServiceFilesExist is the *ServiceFilesMissing a start of the granted services would refuse with,
// asked before anything is built, published or started, and shared by the launch and an editor session
// asking early. It answers only that: a file it cannot read or that a start refuses for another reason
// is left to the start, which words those refusals and checks the sources again. No grant starts no
// service, so such a launch needs no source.
func checkServiceFilesExist(spec RunSpec, composeFile string, approved []egress.Grant) error {
	if len(approved) == 0 || composeFile == "" || spec.HandshakeOnly {
		return nil
	}
	data, err := spec.stackDefinition(composeFile)
	if err != nil {
		return nil
	}
	var missing *ServiceFilesMissing
	if errors.As(checkServiceBindSources(spec.Repo, composeFile, data, grantedServices(approved)), &missing) {
		return missing
	}
	return nil
}

// servicesReviewCommand is the command that reviews the rules of the project this run's policy comes
// from, for the person running coop here: plain `coop approve` for their own project, else the same
// after a cd to the checkout, as the refusal of unapproved network access says it. A fork loop
// started from its parent is such a run, and the parent's approvals never reach the fork.
func servicesReviewCommand(cfg *config.Config, spec RunSpec) string {
	folder := projectPolicyRepo(spec)
	if canonical, err := canonicalProjectDir(folder); err == nil {
		folder = canonical
	}
	return ApproveCommand(approvingProject(cfg), folder)
}

// ServicesNeedRules is a filtered box that cannot start until a person gives the project's services
// network rules or turns them off. An editor session waits for that instead of exiting. The refusal
// comes in parts because a thread and `coop approve` each show it their own way. Every part names only
// Coop's words and validated service names and ports (serviceRuleDrafts).
type ServicesNeedRules struct {
	name     string            // who cannot start
	review   string            // the command that reviews the rules; "" means plain coop approve
	Reason   string            // why, as a clause that reads after "cannot start because"
	Ask      string            // where the rules go; "" when there are none
	Rules    string            // the drafted rules, indented to paste under box.egress_rules; "" with no Compose file
	Fill     string            // what to replace in Rules before the file accepts them; "" when nothing
	TurnOff  string            // how to start without the services instead
	Services []ServiceDraft    // the services Rules drafts, without the placeholder an unreadable file gets
	digests  map[string]string // the definitions behind the ports shown; nil when they could not be pinned
}

func (e *ServicesNeedRules) Error() string { return e.Headline() + "\n\n  " + e.TerminalRemedy() }

// Headline says who cannot start and why, as a terminal's first line.
func (e *ServicesNeedRules) Headline() string { return e.name + " cannot start because " + e.Reason }

// TerminalRemedy is everything a person can do about it, as a terminal shows it below Headline: the
// lines carry their own indent, except the first, which is the caller's.
func (e *ServicesNeedRules) TerminalRemedy() string {
	if e.Rules == "" {
		return e.TurnOff
	}
	remedy := e.pasteRules() + "  Then review it: " + e.reviewCommand() + "\n"
	if len(e.Offer()) > 0 {
		remedy += "  Or run " + e.reviewCommand() + " in a terminal, which offers to add them for you.\n"
	}
	return remedy + "  " + e.TurnOff
}

// PasteRemedy is TerminalRemedy for a place that has already failed to add the rules itself.
func (e *ServicesNeedRules) PasteRemedy() string {
	return e.pasteRules() + "  Then review it: " + e.reviewCommand() + "\n  " + e.TurnOff
}

// reviewCommand is the command that reviews the rules: coop approve, after a cd to the
// checkout when the person's own is another one (servicesReviewCommand).
func (e *ServicesNeedRules) reviewCommand() string {
	if e.review == "" {
		return "coop approve"
	}
	return e.review
}

func (e *ServicesNeedRules) pasteRules() string {
	remedy := e.Ask + "\n" + e.Rules + "\n"
	if e.Fill != "" {
		remedy += "  " + e.Fill + "\n"
	}
	return remedy
}

// Offer is what `coop approve` may offer to add: the services whose ports the Compose file states,
// with their definitions pinned so that what gets approved is what was shown. A service with no
// stated port is never given a guessed one, so it stays the person's (NoPort).
func (e *ServicesNeedRules) Offer() []ServiceDraft {
	if e.digests == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(e.Services), func(draft ServiceDraft) bool { return len(draft.Ports) == 0 })
}

// OfferedDefinitions is the digest of each Compose service definition Offer pins, as an approval of
// the offered rules saves it; nil when there is no offer.
func (e *ServicesNeedRules) OfferedDefinitions() map[string]string {
	if len(e.Offer()) == 0 {
		return nil
	}
	return maps.Clone(e.digests)
}

// NoPort is the services Offer leaves out, whose rules only a person can finish.
func (e *ServicesNeedRules) NoPort() []ServiceDraft {
	return slices.DeleteFunc(slices.Clone(e.Services), func(draft ServiceDraft) bool { return len(draft.Ports) != 0 })
}

// ServiceDraft is one Compose service a filtered box could ask for, with the TCP ports its definition
// declares (none when it declares none).
type ServiceDraft struct {
	Name  string
	Ports []int
}

// RuleText is the draft as a rule to paste, with a placeholder for a port nobody stated.
func (d ServiceDraft) RuleText() string {
	ports := make([]string, 0, len(d.Ports))
	for _, port := range d.Ports {
		ports = append(ports, strconv.Itoa(port))
	}
	if len(ports) == 0 {
		ports = []string{"<port>"}
	}
	return fmt.Sprintf("    - to: {service: %q}\n      protocol: tcp\n      ports: [%s]", d.Name, strings.Join(ports, ", "))
}

// serviceRuleDrafts lists the services of a Compose file in name order, and pins from those same bytes
// the definitions of the ones with stated ports. A name no rule can carry, which is anything but one
// lowercase DNS label, is left out, and a file coop cannot read or validate drafts nothing.
func serviceRuleDrafts(composeFile string, spec RunSpec) ([]ServiceDraft, map[string]string, bool) {
	data, err := spec.stackDefinition(composeFile)
	if err != nil {
		return nil, nil, false
	}
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, false
	}
	// Only an explicitly empty, validated map means there is nothing to request.
	if doc.Services != nil && len(doc.Services) == 0 {
		return nil, nil, true
	}
	var drafts []ServiceDraft
	var known []string
	for name, service := range doc.Services {
		if label, err := egress.NormalizeLabel(name); err == nil && label == name {
			ports := declaredPorts(service)
			drafts = append(drafts, ServiceDraft{Name: name, Ports: ports})
			if len(ports) != 0 {
				known = append(known, name)
			}
		}
	}
	slices.SortFunc(drafts, func(a, b ServiceDraft) int { return strings.Compare(a.Name, b.Name) })
	digests, err := composeServiceDigestsData(data, known)
	if err != nil {
		return drafts, nil, false
	}
	return drafts, digests, false
}

// declaredPorts are the TCP container ports a Compose service declares: its
// expose entries and the container side of its ports. A range, a variable or
// a UDP port names no single TCP port the rule could carry.
func declaredPorts(service serviceSpec) []int {
	expose, _ := service.Expose.([]any)
	ports := containerPorts(append(slices.Clone(expose), service.Ports...))
	slices.Sort(ports)
	return ports
}

// containerPorts are the TCP container ports Compose port entries name, in their order, once each.
func containerPorts(entries []any) []int {
	var ports []int
	add := func(entry any) {
		var spec string
		switch value := entry.(type) {
		case int:
			spec = strconv.Itoa(value)
		case string:
			spec = value
		case map[string]any: // the long form: {target: 5432, published: …, protocol: tcp}
			if protocol, _ := value["protocol"].(string); protocol != "" && protocol != "tcp" {
				return
			}
			spec = fmt.Sprint(value["target"])
		}
		spec, protocol, _ := strings.Cut(spec, "/")
		if protocol != "" && protocol != "tcp" {
			return
		}
		// The short form is [host_ip:][host_port:]container_port; the container side is last.
		spec = spec[strings.LastIndex(spec, ":")+1:]
		if port, err := strconv.Atoi(spec); err == nil && port > 0 && port <= 65535 && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	for _, entry := range entries {
		add(entry)
	}
	return ports
}

// filteredServiceEnv sets COOP_SERVICE_<NAME>_URL in a filtered box for one `expose`d port of each
// approved service that the service's rule allows. The box reaches a service only through its rule,
// at its Compose name, never at the localhost port an open box forwards, so the URL names the
// service and its own port. Like the open box's, the URLs are best-effort: a file Coop cannot read
// gives none, and the box's rules decide what it can reach either way.
func filteredServiceEnv(composeFile string, spec RunSpec, grants []egress.Grant) []string {
	data, err := spec.stackDefinition(composeFile)
	if err != nil {
		return nil
	}
	var doc composeDoc
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	var env []string
	for _, name := range grantedServices(grants) {
		service, ok := doc.Services[name]
		if !ok {
			continue
		}
		expose, _ := service.Expose.([]any)
		// One variable names one port: the coop.service.port label's, else the first one the rule
		// allows. A labelled port the rule does not allow gets no variable, never another port's.
		var allowed []int
		for _, port := range containerPorts(expose) {
			if slices.ContainsFunc(grants, func(grant egress.Grant) bool {
				rule := grant.Rule
				return rule.To.Service == name && rule.Protocol == "tcp" && slices.Contains(rule.Ports, port)
			}) {
				allowed = append(allowed, port)
			}
		}
		label := composeLabel(service.Labels, servicePortLabel)
		port, err := serviceURLPort(name, label, allowed)
		if err != nil || port == 0 {
			continue
		}
		env = append(env, "-e", fmt.Sprintf("COOP_SERVICE_%s_URL=%s://%s:%d", serviceEnvName(name), serviceScheme(composeSchemeLabel(service.Labels), service.Image, port), name, port))
	}
	return env
}

// checkFilteredAutoUp refuses a filtered box whose approved rules name services when the person
// turned off starting them. The gateway grants a service only at the address Coop gives it when it
// starts the service, so such a box cannot use services started any other way, and launching it
// without them would run a policy other than the approved one.
func checkFilteredAutoUp(cfg *config.Config, grants []egress.Grant) error {
	if cfg.AutoUp || len(grants) == 0 {
		return nil
	}
	setting, fix := "box.auto_up: false in "+project.File, "remove box.auto_up"
	if cfg.Explicit("COOP_AUTO_UP") {
		setting, fix = "COOP_AUTO_UP=0", "unset COOP_AUTO_UP"
	}
	return fmt.Errorf("a filtered box starts the project services its approved network rules name, and %s says not to start them — %s, or drop the service rules from box.egress_rules and run coop approve", setting, fix)
}

// serviceGrants lists the sidecars this policy actually approved. A Compose
// file is a request; only an approved `service:` grant is authority.
func serviceGrants(policy egress.Snapshot) []egress.Grant {
	var out []egress.Grant
	for _, grant := range policy.Grants {
		if grant.Rule.To.Service != "" {
			out = append(out, grant)
		}
	}
	return out
}

const (
	filteredServiceNetworkKey = "coop_filtered"
	filteredServiceProxyAlias = "coop-gateway"
)

type preparedFilteredServices struct {
	definition string
	checkout   serviceCheckout
	runtime    runtime.Runtime
	repo       string
	file       string
	data       []byte
	owner      string
	mountScope gateMountScope
	readOnly   bool
	override   string
	roots      []string
	selected   []string
	names      []string
	sections   *launchSections
	addresses  map[string]netip.Addr
	cleanup    func()
	allowCases bool
	joinedIDs  map[string]string // already running services belong to an earlier box of this session
}

func (s *preparedFilteredServices) check(ctx context.Context, docker filteredDocker, network, project string) error {
	if s == nil {
		return nil
	}
	if err := s.checkout.check(s.repo); err != nil {
		return err
	}
	if s.joinedIDs != nil && s.definition != "" {
		current, err := s.checkout.dockerDefinition(&shadowPlans{shares: s.mountScope.shares}, s.repo, s.file, s.data, slices.Collect(maps.Keys(s.addresses)))
		if err != nil {
			return err
		}
		if current != s.definition {
			current, err = privateGitDefinition(ctx, current, s.repo, s.file, s.data, slices.Collect(maps.Keys(s.addresses)))
			if err != nil {
				return err
			}
		}
		if current != s.definition {
			return errors.New("service file access changed while joining the session. Start the box again")
		}
	}
	members, err := docker.NetworkMembers(ctx, network)
	if err != nil {
		return err
	}
	for name, expected := range s.addresses {
		id, err := docker.ComposeServiceID(ctx, project, name)
		if err != nil {
			return fmt.Errorf("prepared service %q: %w", name, err)
		}
		if s.joinedIDs != nil && s.joinedIDs[name] != id {
			return fmt.Errorf("service %q changed while joining the session. Start the box again", name)
		}
		if members[id] != expected {
			return fmt.Errorf("prepared service %q did not start at its restricted address", name)
		}
	}
	return s.checkout.check(s.repo)
}

func (s *preparedFilteredServices) start(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return runServiceStart(ctx, s.runtime, s.repo, ComposeProjectFor(s.repo, s.owner), s.startOnce)
}

func (s *preparedFilteredServices) startOnce(ctx context.Context) (result error) {
	if err := s.checkout.check(s.repo); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, isolatedServiceParentKey{}, s.mountScope)
	ctx = context.WithValue(ctx, boxLaunchStartKey{}, true)
	ctx = context.WithValue(ctx, deferServiceShadowsKey{}, s.runtime.IsDocker() && filesystemProfileCandidate(s.repo))
	ctx = withShadowPlans(ctx)
	if err := refuseRunningServiceWriters(ctx, s.runtime, s.repo); err != nil {
		return err
	}
	// Preparation releases the repository launch lock while the gateway starts. Recheck bind
	// paths and rebuild shadows under the final lock: a box may have changed a symlink or
	// introduced a new secret beneath a directory bind in the meantime.
	if err := validateComposeData(s.data, s.file, s.repo, s.readOnly); err != nil {
		return fmt.Errorf("service bind sources changed before launch: %w", err)
	}
	args, cleanup, _, err := snapshotComposeArgsForStartPinned(ctx, s.runtime, s.repo, s.file, s.owner, s.data, s.selected, false, s.roots...)
	if err != nil {
		return err
	}
	defer cleanup()
	if s.override != "" {
		args = append(args, "-f", s.override)
	}
	// A fresh start rebuilds its mounts after gateway preparation. Label
	// that final plan, including a private file that appeared meanwhile.
	if s.definition != "" {
		names := slices.Sorted(maps.Keys(s.addresses))
		current, err := s.checkout.dockerDefinition(shadowPlansFrom(ctx), s.repo, s.file, s.data, names)
		if err != nil {
			return err
		}
		if current != s.definition {
			path, cleanupLabels, err := writeServiceLabelOverride(names, map[string]string{serviceDefinitionLabel: current}, s.repo, s.roots...)
			if err != nil {
				return err
			}
			defer cleanupLabels()
			args = append(args, "-f", path)
		}
	}
	var stderr bytes.Buffer
	filesystem, err := prepareServiceFilesystemStart(ctx, s.runtime, s.repo, s.file, s.data, args, s.selected, s.allowCases, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, filesystem.abort()) }()
	args = filesystem.args
	if err := s.checkout.check(s.repo); err != nil {
		return err
	}
	// Prep and launch are separated by network setup. Replace the stopped candidates immediately
	// before starting so no stale daemon mount survives from the earlier preparation phase.
	create := append(append([]string(nil), args...), "up", "--no-start", "--force-recreate")
	create = append(create, s.selected...)
	if len(filesystem.admissions) > 0 {
		if err := filesystem.create(ctx, s.runtime, s.selected, true, io.Discard, &stderr); err != nil {
			return err
		}
	} else {
		if err := runCompose(ctx, s.runtime, io.Discard, &stderr, "up --no-start", create); err != nil {
			return composeFailure("prepare filtered services at launch", err, stderr.String())
		}
	}
	upArgs := append(append([]string(nil), args...), "up", "-d", "--wait")
	upArgs = append(upArgs, s.selected...)
	names := slices.Sorted(maps.Keys(s.addresses)) // with what the granted services depend on
	stderr.Reset()
	if err := s.checkout.check(s.repo); err != nil {
		return err
	}
	if err := shadowPlansFrom(ctx).checkOpened(s.repo, s.file, s.data); err != nil {
		return err
	}
	if failed, err := upAndWait(ctx, s.runtime, ComposeProjectFor(s.repo, s.owner), names, upArgs, io.Discard, &stderr); err != nil {
		err = composeFailure("a filtered box needs this project's approved sidecars running, and starting them failed", err, stderr.String())
		if s.owner == "" { // coop up starts these same services; a loop's or editor session's own stack it does not
			err = fmt.Errorf("%w (run 'coop up' to retry)", err)
		}
		return &ServicesNotStarted{Err: err, Failed: failed}
	}
	if err := shadowPlansFrom(ctx).checkOpened(s.repo, s.file, s.data); err != nil {
		return err
	}
	if err := filesystem.retain(); err != nil {
		return err
	}
	if len(filesystem.admissions) > 0 {
		if _, err := RecoverFilesystemAdmissions(ctx, s.runtime, s.repo); err != nil {
			return err
		}
	}
	if s.sections != nil && s.sections.loop {
		s.sections.services(s.names)
	}
	return nil
}

// resolveServiceBindings creates the approved service closure without starting
// it, then binds the exact addresses the gateway and Compose will use.
func resolveServiceBindings(ctx context.Context, docker filteredDocker, rt runtime.Runtime, spec RunSpec, composeFile string,
	approval *networkstate.Approval, grants []egress.Grant, sections *launchSections, exposedRoots []string) (string, []networkgateway.ServiceBinding, []networkgateway.ServiceProxyClient, *preparedFilteredServices, error) {
	ctx = context.WithValue(ctx, isolatedServiceParentKey{}, spec.gateMounts())
	ctx = withShadowPlans(ctx)
	if sections != nil {
		sections.servicesPreparing()
	}
	if composeFile == "" {
		names := make([]string, 0, len(grants))
		for _, grant := range grants {
			names = append(names, grant.Rule.To.Service)
		}
		slices.Sort(names)
		err := fmt.Errorf("the approved rules name the Compose service(s) %v, but this project has no %s",
			names, project.DefaultCompose)
		if sections != nil && sections.loop {
			sections.servicesRefused(err.Error())
			return "", nil, nil, nil, ui.Reported(err)
		}
		return "", nil, nil, nil, err
	}
	projectRepo := spec.ActivityRepo
	if projectRepo == "" {
		projectRepo = spec.Repo
	}
	if joined := joinSessionServices(ctx, docker, rt, spec, projectRepo, composeFile, approval, grants, sections); joined != nil {
		bindings, clients, err := filteredServiceGrants(grants, joined.closure, joined.addresses, joined.network)
		if err != nil {
			return "", nil, nil, nil, err
		}
		return joined.network, bindings, clients, &preparedFilteredServices{
			mountScope: spec.gateMounts(), joinedIDs: joined.ids, repo: spec.Repo, checkout: joined.checkout, addresses: joined.addresses,
			file: composeFile, data: joined.data, definition: joined.definition,
		}, nil
	}
	ctx, unlockLaunch, err := beginServiceStart(ctx, rt, serviceStartRepo(spec, projectRepo), ComposeProjectFor(spec.Repo, runServiceOwner(spec)), spec, sections)
	if err != nil {
		return "", nil, nil, nil, err
	}
	defer unlockLaunch()
	checkout, err := identifyServiceCheckout(spec.Repo)
	if err != nil {
		return "", nil, nil, nil, err
	}
	// Review the exact validated bytes that every Compose invocation below uses, before anything
	// reaches the daemon: a service changed since its approval is refused without binding, querying
	// or starting anything.
	data, err := serviceComposeDefinition(ctx, composeFile, spec.Repo, spec.RepoReadOnly)
	if err != nil {
		return "", nil, nil, nil, err
	}
	if err := checkApprovedServicesData(approval, data); err != nil {
		if sections != nil && sections.loop {
			sections.servicesRefused(err.Error())
			return "", nil, nil, nil, ui.Reported(err)
		}
		return "", nil, nil, nil, err
	}
	bound, err := rt.FreezeCompose(ctx)
	if err != nil {
		return "", nil, nil, nil, fmt.Errorf("bind filtered services to Docker daemon: %w", err)
	}
	if live, ok := docker.(interface {
		Endpoint() string
		Info() runtime.DockerInfo
	}); ok {
		endpoint, daemon := bound.ComposeBinding()
		if endpoint != live.Endpoint() || daemon != live.Info().ID {
			return "", nil, nil, nil, errors.New("filtered service Docker daemon differs from the gateway daemon")
		}
		if err := filteredServicesDocker(live.Info().ServerVersion); err != nil {
			if sections != nil && sections.loop {
				sections.servicesRefused(err.Error())
				return "", nil, nil, nil, ui.Reported(err)
			}
			return "", nil, nil, nil, err
		}
	}
	rt = bound
	selected := grantedServices(grants)
	if err := refuseRunningServiceWriters(ctx, rt, spec.Repo); err != nil {
		return "", nil, nil, nil, err
	}
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", nil, nil, nil, err
	}
	closure, err := activeServiceNames(doc, selected)
	if err != nil {
		return "", nil, nil, nil, err
	}
	noticeHidden := sections == nil || !sections.loop
	owner := runServiceOwner(spec)
	if err := spec.gateCheckout.bindServices(rt, spec.Repo, owner); err != nil {
		return "", nil, nil, nil, err
	}
	args, cleanupSnapshot, hidden, err := snapshotComposeArgsForStartPinned(ctx, rt, spec.Repo, composeFile, owner, data, selected, false, exposedRoots...)
	if err != nil {
		var refused *ComposeRefused
		if sections != nil && sections.loop && errors.As(err, &refused) {
			sections.servicesRefused(err.Error())
			return "", nil, nil, nil, ui.Reported(fmt.Errorf("a filtered box needs this project's approved sidecars running: %w", err))
		}
		return "", nil, nil, nil, err
	}
	if sections != nil {
		sections.serviceSecrets(hidden, composeFile)
	}
	if len(hidden) > 0 && noticeHidden {
		ui.Note("")
		ui.Warn("Services cannot read %s because it looks like a secret. Run `coop up` in a terminal to review eligible read-only files; secret directories and writable binds remain hidden",
			safeServicePaths(hidden))
	}
	keepSnapshot := false
	defer func() {
		if !keepSnapshot {
			cleanupSnapshot()
		}
	}()
	if owner == "" && noticeHidden {
		warnPublishedServicesMove(ctx, rt, spec.Repo, composeFile, doc.Services, closure, args)
	}
	network := ComposeProjectFor(spec.Repo, owner) + "_filtered"
	serviceNetwork := func() (runtime.DockerNetwork, error) {
		networks, err := docker.Networks(ctx)
		if err != nil {
			return runtime.DockerNetwork{}, err
		}
		for _, candidate := range networks {
			if candidate.Name == network {
				return candidate, nil
			}
		}
		return runtime.DockerNetwork{}, nil
	}
	// Once the network exists, the seed declares the subnet the final override pins. Declared
	// differently, Compose recreates the network and first disconnects the services from it, which
	// fails for one `coop up` moved to the plain network ("container ... is not connected to the
	// network ..._filtered"). Declared alike, Compose recreates only the containers, and a recreated
	// container keeps its anonymous volumes. A first launch leaves the subnet to Docker.
	existing, err := serviceNetwork()
	if err != nil {
		return "", nil, nil, nil, err
	}
	labels := runServiceLabels(spec, owner)
	var definition string
	if labels != nil {
		definition, err = checkout.dockerDefinition(shadowPlansFrom(ctx), spec.Repo, composeFile, data, closure)
		if err != nil {
			return "", nil, nil, nil, err
		}
		labels[serviceDefinitionLabel] = definition
	}
	var composeErr bytes.Buffer
	// The addresses come from the network alone, so an internal, isolated network that already
	// exists answers them without the seed run: Compose leaves a network declared alike untouched
	// (checked on Docker 29.8 with Compose 5.5), and the run below recreates the containers anyway.
	subnet, addresses, err := filteredServiceAddresses(existing, closure)
	if err != nil || !existing.IsolatedGateway {
		seedSubnet, _, _ := filteredServiceAddresses(existing, closure)
		seed, err := filteredServiceOverride(network, closure, seedSubnet, nil, labels)
		if err != nil {
			return "", nil, nil, nil, err
		}
		seedPath, cleanupSeed, err := writeFilteredServiceOverride(spec.Repo, seed, exposedRoots...)
		if err != nil {
			return "", nil, nil, nil, err
		}
		seedArgs := append(append([]string(nil), args...), "-f", seedPath, "up", "--no-start", "--force-recreate")
		seedArgs = append(seedArgs, selected...)
		err = runCompose(ctx, rt, io.Discard, &composeErr, "up --no-start", seedArgs)
		cleanupSeed()
		if err != nil {
			return "", nil, nil, nil, composeFailure("prepare filtered services", err, composeErr.String())
		}
		seeded, err := serviceNetwork()
		if err != nil {
			return "", nil, nil, nil, err
		}
		subnet, addresses, err = filteredServiceAddresses(seeded, closure)
		if err == nil && !seeded.IsolatedGateway {
			err = errFilteredServicesReachHost
		}
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	final, err := filteredServiceOverride(network, closure, subnet, addresses, labels)
	if err != nil {
		return "", nil, nil, nil, err
	}
	finalPath, cleanupFinal, err := writeFilteredServiceOverride(spec.Repo, final, exposedRoots...)
	if err != nil {
		return "", nil, nil, nil, err
	}
	finalArgs := append(append([]string(nil), args...), "-f", finalPath)
	createArgs := append(append([]string(nil), finalArgs...), "up", "--no-start", "--force-recreate")
	createArgs = append(createArgs, selected...)
	composeErr.Reset() // a failure here reports this run's output, not the seed run's
	if err := runCompose(ctx, rt, io.Discard, &composeErr, "up --no-start", createArgs); err != nil {
		cleanupFinal()
		return "", nil, nil, nil, composeFailure("prepare filtered services", err, composeErr.String())
	}
	bindings, clients, err := filteredServiceGrants(grants, closure, addresses, network)
	if err != nil {
		cleanupFinal()
		return "", nil, nil, nil, err
	}
	keepSnapshot = true
	prepared := &preparedFilteredServices{definition: definition, checkout: checkout, runtime: rt, repo: spec.Repo, file: composeFile, data: data, owner: owner,
		mountScope: spec.gateMounts(),
		allowCases: spec.allowCaseExposed,
		readOnly:   spec.RepoReadOnly, override: finalPath, roots: slices.Clone(exposedRoots), selected: selected, names: selected, sections: sections, addresses: addresses,
		cleanup: func() { cleanupFinal(); cleanupSnapshot() }}
	return network, bindings, clients, prepared, nil
}

// warnPublishedServicesMove says which `coop up` URLs a direct filtered run is about to take away. That
// run recreates the development stack's services on the project's private network, which gives the
// host no address, so a service `coop up` published loses its host port until `coop up` runs again.
// Reading the ports costs a Compose call, so it is made only when a service the run recreates
// declares an `expose` port. Failing to read them only skips the warning.
func warnPublishedServicesMove(ctx context.Context, rt runtime.Runtime, repo, composeFile string, services map[string]serviceSpec, closure, args []string) {
	if !slices.ContainsFunc(closure, func(name string) bool { return services[name].Expose != nil }) {
		return
	}
	candidates, err := servicePortsWithArgsContext(ctx, rt, servicePortScope(repo, ""), args)
	if err != nil {
		return
	}
	candidates = slices.DeleteFunc(candidates, func(port ServicePort) bool { return !slices.Contains(closure, port.Service) })
	published, err := observedServicePorts(ctx, rt, repo, composeFile, "", "", candidates)
	if err != nil || len(published) == 0 {
		return
	}
	var names, urls []string
	for _, port := range published {
		if !slices.Contains(names, port.Service) {
			names = append(names, port.Service)
		}
		urls = append(urls, fmt.Sprintf("%s://localhost:%d", port.Scheme, port.HostPort))
	}
	it := "it"
	if len(urls) > 1 {
		it = "them"
	}
	ui.Note("")
	ui.Warning(fmt.Sprintf("This filtered run turns off %s until you run coop up again", strings.Join(urls, ", ")),
		fmt.Sprintf("A filtered box reaches %s on a private network that gives your computer no address.", safeServicePaths(names)),
		fmt.Sprintf("Run coop up after the run to publish %s again, or run with --egress open to keep %s.", it, it))
	ui.Note("")
}

// serviceDefinitionLabel marks a session's service container with what it was started from.
const serviceDefinitionLabel = "coop.service-definition"

// serviceDefinition names the approved file's exact bytes and the services started from it.
func serviceDefinition(data []byte, closure []string) string {
	sum := sha256.Sum256(append(append(slices.Clone(data), 0), strings.Join(closure, "\x00")...))
	return hex.EncodeToString(sum[:])
}

func grantedServices(grants []egress.Grant) []string {
	selected := make([]string, 0, len(grants))
	for _, grant := range grants {
		if name := grant.Rule.To.Service; !slices.Contains(selected, name) {
			selected = append(selected, name)
		}
	}
	slices.Sort(selected)
	return selected
}

func filteredServiceGrants(grants []egress.Grant, closure []string, addresses map[string]netip.Addr, network string) ([]networkgateway.ServiceBinding, []networkgateway.ServiceProxyClient, error) {
	var bindings []networkgateway.ServiceBinding
	for _, grant := range grants {
		name := grant.Rule.To.Service
		address, ok := addresses[name]
		if !ok {
			return nil, nil, fmt.Errorf("the approved service %q has no prepared address on %s", name, network)
		}
		bindings = append(bindings, networkgateway.ServiceBinding{Name: name, RuleID: grant.ID, Address: address})
	}
	clients := make([]networkgateway.ServiceProxyClient, 0, len(closure))
	for _, name := range closure {
		clients = append(clients, networkgateway.ServiceProxyClient{Name: name, Address: addresses[name]})
	}
	return bindings, clients, nil
}

type joinedServices struct {
	definition string
	data       []byte
	ids        map[string]string
	checkout   serviceCheckout
	network    string
	closure    []string
	addresses  map[string]netip.Addr
}

// joinSessionServices lets a box of an editor session use the services an earlier box of that session
// started, if they still run what this box would start. Starting them again would recreate them under
// those boxes, and where starts still wait for boxes (serviceStartsNeedBarrier) it would wait for them
// too. The shared side of the launch lock keeps a start out while this checks the current
// file covers and running containers. Anything else returns nil, and the full launch path
// decides and reports.
func joinSessionServices(ctx context.Context, docker filteredDocker, rt runtime.Runtime, spec RunSpec, projectRepo, composeFile string, approval *networkstate.Approval, grants []egress.Grant, sections *launchSections) *joinedServices {
	if !sessionMayJoinServices(spec) {
		return nil
	}
	unlock, err := lockServiceJoin(ctx, serviceStartRepo(spec, projectRepo), ComposeProjectFor(spec.Repo, runServiceOwner(spec)), sections)
	if err != nil {
		return nil
	}
	defer unlock()
	return sessionServicesRunning(ctx, docker, rt, spec, composeFile, approval, grants)
}

func sessionMayJoinServices(spec RunSpec) bool {
	return spec.SupervisorID != "" && runServiceOwner(spec) != "" && spec.IsolatedParent == ""
}

// sessionServicesRunning is the check joinSessionServices makes, for a caller that holds the shared side of
// the lock. A session asks it before it starts a box too, so a box that would join does not wait.
func sessionServicesRunning(ctx context.Context, docker filteredDocker, rt runtime.Runtime, spec RunSpec, composeFile string, approval *networkstate.Approval, grants []egress.Grant) *joinedServices {
	if !sessionMayJoinServices(spec) {
		return nil
	}
	owner := runServiceOwner(spec)
	checkout, err := identifyServiceCheckout(spec.Repo)
	if err != nil {
		return nil
	}
	data, err := serviceComposeDefinition(ctx, composeFile, spec.Repo, spec.RepoReadOnly)
	if err != nil || checkApprovedServicesData(approval, data) != nil || refuseRunningServiceWriters(ctx, rt, spec.Repo) != nil {
		return nil
	}
	var doc composeDoc
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	closure, err := activeServiceNames(doc, grantedServices(grants))
	if err != nil {
		return nil
	}
	composeProject := ComposeProjectFor(spec.Repo, owner)
	// A failed join releases the shared lock. Do not cache this walk for
	// the subsequent exclusive start.
	definition, err := checkout.dockerDefinition(&shadowPlans{shares: spec.gateMounts().shares}, spec.Repo, composeFile, data, closure)
	if err != nil {
		return nil
	}
	ids := make(map[string]string, len(closure))
	for i, name := range closure {
		id, err := docker.LabeledComposeServiceID(ctx, composeProject, name, serviceDefinitionLabel, definition)
		if i == 0 && id == "" {
			definition, err = privateGitDefinition(ctx, definition, spec.Repo, composeFile, data, closure)
			if err != nil || definition == "" {
				return nil
			}
			id, err = docker.LabeledComposeServiceID(ctx, composeProject, name, serviceDefinitionLabel, definition)
		}
		if err != nil || id == "" {
			return nil
		}
		ids[name] = id
	}
	networks, err := docker.Networks(ctx)
	if err != nil {
		return nil
	}
	name := composeProject + "_filtered"
	for _, candidate := range networks {
		if candidate.Name != name {
			continue
		}
		// The launch's own check proves each service sits at the address worked out here.
		if _, addresses, err := filteredServiceAddresses(candidate, closure); err == nil && candidate.IsolatedGateway {
			return &joinedServices{definition: definition, data: data, ids: ids, checkout: checkout, network: name, closure: closure, addresses: addresses}
		}
	}
	return nil
}

// composeFailure is a failed Compose step with Compose's own last lines: the exit status alone hides
// why (a network it could not leave, a port already taken) from the person and from whoever fixes it.
func composeFailure(what string, err error, stderr string) error {
	if detail := strings.TrimSpace(lastLines(stderr, 2)); detail != "" {
		return fmt.Errorf("%s: %w: %s", what, err, detail)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// errFilteredServicesReachHost refuses a services network where the host holds the gateway address:
// on an ordinary internal network a service reaches every listener on it, the host's own on Linux.
var errFilteredServicesReachHost = errors.New("filtered service network would let services reach this computer; stop this project's services with `coop down`, then start again")

// filteredServicesDocker refuses a Docker that cannot keep services off the host. The isolated gateway
// mode arrived in Docker 28.0: before 27.1 the bridge driver keeps the option without honoring it, and
// 27.x after that knows other modes only.
func filteredServicesDocker(version string) error {
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err == nil && n >= 28 {
		return nil
	}
	return fmt.Errorf("filtered services need Docker 28 or later, which keeps them off this computer's network; this Docker is %s. Update Docker, or start services with --egress open", version)
}

func filteredServiceAddresses(network runtime.DockerNetwork, services []string) (netip.Prefix, map[string]netip.Addr, error) {
	// The lookup leaves the name empty when no network has it: say that, since "not internal" sent a
	// reader looking for a wrong setting on a network that was gone.
	if network.Name == "" {
		return netip.Prefix{}, nil, errors.New("filtered service network is missing")
	}
	if !network.Internal {
		return netip.Prefix{}, nil, errors.New("filtered service network is not internal")
	}
	for _, subnet := range network.Subnets {
		if !subnet.Addr().Is4() {
			continue
		}
		candidate := subnet.Masked().Addr()
		for range 15 {
			candidate = candidate.Next()
		}
		addresses := make(map[string]netip.Addr, len(services))
		for _, service := range services {
			candidate = candidate.Next()
			for slices.Contains(network.Gateways, candidate) {
				candidate = candidate.Next()
			}
			if !subnet.Contains(candidate) || !subnet.Contains(candidate.Next()) {
				addresses = nil
				break
			}
			addresses[service] = candidate
		}
		if len(addresses) == len(services) {
			return subnet, addresses, nil
		}
	}
	return netip.Prefix{}, nil, errors.New("filtered service network has no usable IPv4 address range")
}

func filteredServiceOverride(network string, services []string, subnet netip.Prefix, addresses map[string]netip.Addr, labels map[string]string) ([]byte, error) {
	if network == "" || len(services) == 0 || addresses != nil && len(addresses) != len(services) {
		return nil, errors.New("invalid filtered service network configuration")
	}
	proxy := "http://" + filteredServiceProxyAlias + ":" + strconv.Itoa(networkgateway.ServiceProxyPort)
	noProxy := strings.Join(append([]string{"localhost", "127.0.0.1"}, services...), ",")
	var out strings.Builder
	out.WriteString("services:\n")
	for _, service := range services {
		fmt.Fprintf(&out, "  %s:\n    networks: !override\n      %s:", strconv.Quote(service), filteredServiceNetworkKey)
		if address, ok := addresses[service]; ok {
			if !address.Is4() || !subnet.Contains(address) {
				return nil, errors.New("invalid filtered service address")
			}
			fmt.Fprintf(&out, "\n        ipv4_address: %s", address)
		}
		fmt.Fprintf(&out, "\n    environment:\n      HTTP_PROXY: %s\n      HTTPS_PROXY: %s\n      NO_PROXY: %s\n      http_proxy: %s\n      https_proxy: %s\n      no_proxy: %s\n",
			strconv.Quote(proxy), strconv.Quote(proxy), strconv.Quote(noProxy), strconv.Quote(proxy), strconv.Quote(proxy), strconv.Quote(noProxy))
		if len(labels) > 0 {
			out.WriteString(serviceLabelsYAML(labels))
		}
	}
	// Isolated: the host gets no address on the bridge, so a service cannot reach its listeners.
	fmt.Fprintf(&out, "networks:\n  %s:\n    name: %s\n    internal: true\n    driver_opts:\n      %s: isolated\n",
		filteredServiceNetworkKey, strconv.Quote(network), runtime.IsolatedGatewayOption)
	if subnet.IsValid() {
		fmt.Fprintf(&out, "    ipam:\n      config:\n        - subnet: %s\n", subnet)
	}
	return []byte(out.String()), nil
}

func writeFilteredServiceOverride(workspace string, data []byte, exposedRoots ...string) (string, func(), error) {
	dir, err := privateWorkspaceTempDir(workspace, filteredServicesDirPrefix, exposedRoots...)
	if err != nil {
		return "", nil, err
	}
	recordRunOwner(dir, tempDirOwner(dir, os.Getpid()))
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(path, data, 0o400); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// claimedPortFree is the free-port probe of a box that publishes on its workspace's stable host
// ports, and the release of what the probe took. The first port it is asked about takes the
// workspace's publish claim (forkspace.ClaimServePublish), which the box keeps until its cleanup.
// While another box of the workspace holds the claim no port is free: that box found them free, and
// Docker binds them only when its gateway starts. So of two boxes started together one publishes
// and the other runs without the host link, as it would have had it started a minute later. A port
// probed free is not yet a port Docker bound, which is why the probe alone cannot decide this. An
// editor session's boxes bind private ports the session gave each of them, so they claim nothing.
// A claim that cannot be asked for (no state folder) leaves the plain probe. release is safe to
// call more than once.
func claimedPortFree(spec RunSpec, free func(int) bool, claim func(repo string) (func(), bool, error)) (probe func(int) bool, release func()) {
	if spec.ServeBinds != nil {
		return free, func() {}
	}
	var held func()
	asked, taken := false, false
	probe = func(port int) bool {
		if !asked {
			asked = true
			var claimed bool
			var err error
			held, claimed, err = claim(spec.serveWorkspace())
			taken = err == nil && !claimed
		}
		return !taken && free(port)
	}
	release = func() {
		if held != nil {
			held()
			held = nil
		}
	}
	return probe, release
}

// filteredPublish is the `-p` set for the CONTROLLER container: it owns the
// network namespace the agent runs in, so a published port has to be published
// there. Same host-port allocation and same best-effort skip as an open run —
// a port already taken does not stop the box. The plan is that one decision per
// port, so the agent's note reports what the controller was actually given.
func filteredPublish(cfg *config.Config, spec RunSpec, free func(int) bool) (options []string, plan []servePublication, env []string) {
	if !spec.Serve || len(spec.servePorts) == 0 {
		return nil, nil, nil
	}
	for _, port := range spec.servePorts {
		host := project.HostPort(spec.serveWorkspace(), port)
		env = append(env, "-e", fmt.Sprintf("COOP_SERVE_URL_%d=http://localhost:%d", port, host))
		s := spec.servePublicationFor(port, free)
		plan = append(plan, s)
		if s.Published {
			options = append(options, "-p", fmt.Sprintf("127.0.0.1:%d:%d", s.bound(), port))
		}
	}
	return options, plan, env
}

// checkFilteredServePorts refuses a serve port the gateway itself captures,
// before anything is created: 443 and 53 always belong to the TLS and DNS
// boundary, and so does every port this policy grants TLS on.
func checkFilteredServePorts(ports, captured []int) error {
	for _, port := range ports {
		if port == 443 || port == 53 || slices.Contains(captured, port) {
			return errors.New("port " + strconv.Itoa(port) + " is one the gateway uses for TLS and DNS — serve on another port in filtered mode")
		}
	}
	return nil
}
