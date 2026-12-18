package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// One project using another's dev server (uses: in .agent/project.yaml). The consumer's file is a
// request an agent can edit, so this file decides on the host which checkout each dependency is,
// what values the consumer gets from it, and whether that answer is the one a person approved.

// Where a dependency resolved.
const (
	UseFromOverride = "coop uses set"
	UseFromPath     = "path"
	UseFromKnown    = "known checkout"
)

// ResolvedUse is one uses: entry resolved on this machine.
type ResolvedUse struct {
	Name string
	project.Use
	From string // UseFrom*, or "" when nothing was found (an optional dependency)
	Path string // the producer's checkout, when it is one on this machine
	URL  string // the remote dev server coop uses set named, when it is one
	// Producer is the producer's project.yaml; nil for a missing dependency, and for a remote one
	// with no checkout on this computer.
	Producer *project.Project
	Ports    []UsePort         // the producer's ports the variables name, in the order they appear
	Env      map[string]string // variable → value; a variable that does not resolve is left out
	Warnings []string          // a variable left unset, and why
}

// UsePort is one producer port a consumer's variables name.
type UsePort struct {
	project.ServePort
	HostPort int
}

// URL is the port's address on this computer.
func (p UsePort) URL() string {
	return p.URLScheme() + "://localhost:" + strconv.Itoa(p.HostPort)
}

// Missing is whether nothing was found for an optional dependency.
func (r ResolvedUse) Missing() bool { return r.From == "" }

// Location is where the dependency resolved: its checkout or its URL.
func (r ResolvedUse) Location() string {
	if r.URL != "" {
		return r.URL
	}
	return r.Path
}

// UsesOverride is this machine's answer for one dependency, from coop uses set: a checkout or a
// URL, and values that answer names the producer offers.
type UsesOverride struct {
	Target string            `json:"target,omitempty"`
	Values map[string]string `json:"values,omitempty"`
}

// UseGrant is what coop approve shows and records for one dependency: a change to any of it is
// reviewed again.
type UseGrant struct {
	Name     string `json:"name"`
	Repo     string `json:"repo"`
	Location string `json:"location,omitempty"`
	Start    string `json:"start"`
	InLoops  string `json:"in_loops"`
	Ports    []int  `json:"ports,omitempty"` // host ports, sorted
	// ServePorts are the producer's own ports behind them, sorted: two of its ports can share a host
	// port, so a producer that moves a variable to another port is reviewed again.
	ServePorts []int `json:"serve_ports,omitempty"`
}

// usesState is this machine's record for one consumer checkout, kept with Coop's private state.
type usesState struct {
	Path      string                  `json:"path"`
	Overrides map[string]UsesOverride `json:"overrides,omitempty"`
	Approved  *[]UseGrant             `json:"approved,omitempty"` // nil: never reviewed
	// PortsApproved is when coop approve last changed each dependency's ports: a producer that was
	// already running joins the networks and routes for them only when it starts again.
	PortsApproved map[string]time.Time `json:"ports_approved,omitempty"`
	Started       []StartedProducer    `json:"started,omitempty"`
	// MCP is the digest of the mcp: servers a person approved (project_mcp.go), "" when none.
	MCP string `json:"mcp,omitempty"`
}

// StartedProducer is a producer `coop up` started for this consumer, which `coop down --with-deps`
// stops.
type StartedProducer struct {
	Name string `json:"name"`
	Path string `json:"path"`
	PID  int    `json:"pid"`
	// Start is the process's start token, so a PID the system reused is never signalled.
	Start     string    `json:"start"`
	StartedAt time.Time `json:"started_at"`
}

// PortsApprovedAt is when coop approve last changed the ports consumer uses from dependency name,
// or the zero time when it never recorded one.
func PortsApprovedAt(consumer, name string) (time.Time, error) {
	state, err := loadUsesState(consumer)
	return state.PortsApproved[name], err
}

func usesStateFile(consumer string) (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(consumer))
	return filepath.Join(state, "coop", "uses", hex.EncodeToString(sum[:])+".json"), nil
}

// UsesApprovalFile is the file that records what a person approved for consumer's uses: and mcp:,
// "" when Coop has no state folder.
func UsesApprovalFile(consumer string) string {
	file, _ := usesStateFile(consumer)
	return file
}

func loadUsesState(consumer string) (usesState, error) {
	file, err := usesStateFile(consumer)
	if err != nil {
		return usesState{}, err
	}
	body, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return usesState{Path: consumer}, nil
	}
	if err != nil {
		return usesState{}, err
	}
	var state usesState
	if err := json.Unmarshal(body, &state); err != nil || state.Path != consumer {
		return usesState{}, fmt.Errorf("coop's record of %s's dependencies (%s) can't be read; remove it and run coop approve", consumer, file)
	}
	return state, nil
}

func saveUsesState(state usesState) error {
	file, err := usesStateFile(state.Path)
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return config.WriteFileAtomicMode(file, append(body, '\n'), 0o600)
}

// SetUsesOverride records coop uses set <name> <target>, or <name>.<key> <value> when key is set.
// An empty target and value removes the dependency's override (coop uses unset).
func SetUsesOverride(consumer, name, key, value string) error {
	state, err := loadUsesState(consumer)
	if err != nil {
		return err
	}
	if state.Overrides == nil {
		state.Overrides = map[string]UsesOverride{}
	}
	override := state.Overrides[name]
	switch {
	case key == "" && value == "":
		delete(state.Overrides, name)
		return saveUsesState(state)
	case key == "":
		override.Target = value
	default:
		if override.Values == nil {
			override.Values = map[string]string{}
		}
		override.Values[key] = value
	}
	state.Overrides[name] = override
	return saveUsesState(state)
}

// UsesTarget checks a coop uses set target: an http(s) or ws(s) URL, or a folder that is a Git
// checkout, returned as its canonical path.
func UsesTarget(target string) (string, error) {
	if strings.Contains(target, "://") {
		u, err := url.Parse(target)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			!slices.Contains([]string{"http", "https", "ws", "wss"}, u.Scheme) {
			return "", fmt.Errorf("%q is not a URL such as https://api.example.com", target)
		}
		return strings.TrimSuffix(u.String(), "/"), nil
	}
	path, err := ResolveRepo(target)
	if err != nil {
		return "", err
	}
	if root, ok, err := forkspace.RepositoryRoot(path); err != nil || !ok || root != path {
		return "", fmt.Errorf("%s is not the top folder of a Git checkout", path)
	}
	return path, nil
}

// ResolveUses resolves every uses: entry of the consumer at repo, in name order. A dependency that
// is not on this machine and not optional, or a variable naming something the producer does not
// offer, is an error that says how to fix it.
func ResolveUses(ctx context.Context, repo string, p *project.Project) ([]ResolvedUse, error) {
	if len(p.Uses) == 0 {
		return nil, nil
	}
	state, err := loadUsesState(repo)
	if err != nil {
		return nil, err
	}
	var known []string
	var resolved []ResolvedUse
	for _, name := range slices.Sorted(maps.Keys(p.Uses)) {
		use := ResolvedUse{Name: name, Use: p.Uses[name]}
		override := state.Overrides[name]
		switch {
		case strings.Contains(override.Target, "://"):
			use.From, use.URL = UseFromOverride, override.Target
			// A checkout of the producer, when there is one, only says which names are ports.
			if known == nil {
				known = KnownProjectPaths()
			}
			local := ResolvedUse{Name: name, Use: use.Use}
			if local.find(ctx, repo, known) == nil && local.Path != "" {
				use.Producer, _ = project.Load(local.Path)
			}
		case override.Target != "":
			use.From, use.Path = UseFromOverride, override.Target
		default:
			if known == nil {
				known = KnownProjectPaths()
			}
			if err := use.find(ctx, repo, known); err != nil {
				return nil, err
			}
		}
		if use.Path != "" {
			producer, err := project.Load(use.Path)
			if err != nil {
				return nil, fmt.Errorf("uses.%s: %w", name, err)
			}
			use.Producer = producer
		}
		if !use.Missing() {
			if err := use.values(override.Values); err != nil {
				return nil, err
			}
		}
		resolved = append(resolved, use)
	}
	return resolved, nil
}

// find looks for the producer: at path when its remotes match repo, then among the checkouts Coop
// knows on this machine.
func (r *ResolvedUse) find(ctx context.Context, consumer string, known []string) error {
	setRows := [][2]string{{"Or point at one:", "coop uses set " + r.Name + " <folder|URL>"}}
	var mismatch *ui.UsageError
	if r.Use.Path != "" {
		at := r.Use.Path
		if !filepath.IsAbs(at) {
			at = filepath.Join(consumer, at)
		}
		if path, err := UsesTarget(at); err == nil {
			remotes := checkoutRemotes(ctx, path)
			if slices.ContainsFunc(remotes, sameRepo(r.Repo)) {
				r.From, r.Path = UseFromPath, path
				return nil
			}
			cause := "It has no remote."
			if len(remotes) > 0 {
				cause = "Its remotes are " + strings.Join(remotes, ", ") + "."
			}
			mismatch = &ui.UsageError{ExitCode: 1,
				Headline: fmt.Sprintf("uses.%s: %s is not a checkout of %s", r.Name, path, r.Repo),
				Cause:    cause,
				Rows:     append([][2]string{{"Fix uses." + r.Name + ".path in", project.File}}, setRows...)}
		}
	}
	var matches []string
	for _, k := range known {
		if k != consumer && slices.ContainsFunc(checkoutRemotes(ctx, k), sameRepo(r.Repo)) {
			matches = append(matches, k)
		}
	}
	switch {
	case len(matches) == 1:
		r.From, r.Path = UseFromKnown, matches[0]
		return nil
	case len(matches) > 1:
		return &ui.UsageError{ExitCode: 1,
			Headline: fmt.Sprintf("uses.%s: co:op knows %d checkouts of %s", r.Name, len(matches), r.Repo),
			Choices:  matches,
			Rows:     [][2]string{{"Choose one:", "coop uses set " + r.Name + " <folder>"}}}
	case r.Optional:
		return nil
	case mismatch != nil:
		return mismatch
	}
	where := "../" + r.Repo[strings.LastIndexByte(r.Repo, '/')+1:]
	if r.Use.Path != "" {
		where = r.Use.Path
	}
	return &ui.UsageError{ExitCode: 1,
		Headline: fmt.Sprintf("uses.%s: no checkout of %s on this computer", r.Name, r.Repo),
		Rows:     append([][2]string{{"Clone it:", "git clone https://" + r.Repo + " " + where}}, setRows...)}
}

// values fills the variables in from the producer's ports and provides:, or from the remote URL
// and the values coop uses set recorded.
func (r *ResolvedUse) values(overrides map[string]string) error {
	r.Env = map[string]string{}
	for _, variable := range slices.Sorted(maps.Keys(r.Use.Env)) {
		parts, err := project.ParseValue(r.Use.Env[variable])
		if err != nil {
			return fmt.Errorf("%s: uses.%s.env.%s %w", project.File, r.Name, variable, err)
		}
		value, err := project.ExpandValue(parts, func(name, field string) (string, bool) {
			return r.lookup(name, field, overrides)
		})
		switch {
		case err == nil:
			r.Env[variable] = value
		case r.URL != "":
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s is not set: %v at %s; set it with coop uses set %s.<name> <value>", variable, err, r.URL, r.Name))
		case r.Optional:
			// The checkout may be on a branch that doesn't offer the name yet, as during a rollout
			// across both repositories: an optional dependency must not stop the consumer then.
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s is not set: %v in %s; names it offers: %s", variable, err, r.Path, strings.Join(r.offered(), ", ")))
		default:
			return &ui.UsageError{ExitCode: 1,
				Headline: fmt.Sprintf("uses.%s.env.%s: %v in %s", r.Name, variable, err, r.Path),
				Cause:    "Names it offers: " + strings.Join(r.offered(), ", ") + ".",
				Rows:     [][2]string{{"Fix it in:", project.File}}}
		}
	}
	return nil
}

// lookup answers one reference: a value coop uses set recorded first, then the producer's port or
// provides: value, or for a remote dependency the parts of its URL.
func (r *ResolvedUse) lookup(name, field string, overrides map[string]string) (string, bool) {
	ref := name
	if field != "" {
		ref += "." + field
	}
	if value, ok := overrides[ref]; ok {
		return value, true
	}
	if r.URL != "" {
		// The URL stands for the producer's first port. With a checkout of the producer to read its
		// names from, every other name needs coop uses set; without one, every name is the URL.
		if r.Producer != nil {
			if entries := r.Producer.Serve.Entries(); len(entries) == 0 || strconv.Itoa(entries[0].Port) != name && entries[0].Name != name {
				return "", false
			}
		}
		u, err := url.Parse(r.URL)
		if err != nil {
			return "", false
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "ws": "80", "https": "443", "wss": "443"}[u.Scheme]
		}
		return map[string]string{"": r.URL, "url": r.URL, "host": u.Hostname(), "port": port, "scheme": u.Scheme}[field], true
	}
	if port, ok := r.Producer.Serve.Port(name); ok {
		mapped := r.addPort(port)
		return map[string]string{"": mapped.URL(), "url": mapped.URL(), "host": "localhost", "port": strconv.Itoa(mapped.HostPort), "scheme": mapped.URLScheme()}[field], true
	}
	value, ok := r.Producer.Provides[name]
	if !ok || field != "" {
		return "", false
	}
	expanded, err := project.ExpandValue(project.ProvidesParts(value), func(name, field string) (string, bool) {
		port, ok := r.Producer.Serve.Port(name)
		if !ok {
			return "", false
		}
		mapped := r.addPort(port)
		return map[string]string{"": mapped.URL(), "url": mapped.URL(), "host": "localhost", "port": strconv.Itoa(mapped.HostPort), "scheme": mapped.URLScheme()}[field], true
	})
	return expanded, err == nil
}

func (r *ResolvedUse) addPort(port project.ServePort) UsePort {
	mapped := UsePort{ServePort: port, HostPort: project.HostPort(r.Path, port.Port)}
	if !slices.ContainsFunc(r.Ports, func(p UsePort) bool { return p.Port == port.Port }) {
		r.Ports = append(r.Ports, mapped)
	}
	return mapped
}

// offered is every name the producer offers, for an error about one it does not.
func (r *ResolvedUse) offered() []string {
	var names []string
	for _, port := range r.Producer.Serve.Entries() {
		if port.Name != "" {
			names = append(names, port.Name)
		} else {
			names = append(names, strconv.Itoa(port.Port))
		}
	}
	names = append(names, slices.Sorted(maps.Keys(r.Producer.Provides))...)
	if len(names) == 0 {
		return []string{"none: it has no serve.ports or provides:"}
	}
	return names
}

// Running is whether every port ReadyPorts names accepts a connection on this computer. A remote
// dependency, or a producer with no serve ports, is not checked and counts as running.
func (r ResolvedUse) Running() bool {
	for _, port := range r.ReadyPorts() {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port.HostPort)), 300*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}

// Grant is what coop approve records for the dependency.
func (r ResolvedUse) Grant() UseGrant {
	grant := UseGrant{Name: r.Name, Repo: r.Repo, Location: r.Location(), Start: r.Start, InLoops: r.InLoops}
	for _, port := range r.Ports {
		grant.Ports = append(grant.Ports, port.HostPort)
		grant.ServePorts = append(grant.ServePorts, port.Port)
	}
	slices.Sort(grant.Ports)
	slices.Sort(grant.ServePorts)
	return grant
}

// UsesReview compares the resolved dependencies with what a person approved.
type UsesReview struct {
	Repo     string
	Uses     []ResolvedUse
	Approved []UseGrant // nil when never reviewed
}

// Pending is whether the dependencies differ from the approved ones. A project with no uses: asks
// for nothing.
func (r UsesReview) Pending() bool {
	if len(r.Uses) == 0 {
		return false
	}
	grants := make([]UseGrant, len(r.Uses))
	for i, use := range r.Uses {
		grants[i] = use.Grant()
	}
	return r.Approved == nil || !sameGrants(grants, r.Approved)
}

func sameGrants(a, b []UseGrant) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

// ReviewUses resolves repo's dependencies and reads what was approved for it.
func ReviewUses(ctx context.Context, repo string, p *project.Project) (UsesReview, error) {
	uses, err := ResolveUses(ctx, repo, p)
	if err != nil {
		return UsesReview{}, err
	}
	state, err := loadUsesState(repo)
	if err != nil {
		return UsesReview{}, err
	}
	review := UsesReview{Repo: repo, Uses: uses}
	if state.Approved != nil {
		review.Approved = *state.Approved
	}
	return review, nil
}

// Approve records the reviewed dependencies.
func (r UsesReview) Approve() error {
	state, err := loadUsesState(r.Repo)
	if err != nil {
		return err
	}
	var before []UseGrant
	if state.Approved != nil {
		before = *state.Approved
	}
	changed := map[string]time.Time{}
	grants := make([]UseGrant, len(r.Uses))
	for i, use := range r.Uses {
		grants[i] = use.Grant()
		at := state.PortsApproved[use.Name]
		old := slices.IndexFunc(before, func(g UseGrant) bool { return g.Name == use.Name })
		if old < 0 || !slices.Equal(before[old].Ports, grants[i].Ports) || !slices.Equal(before[old].ServePorts, grants[i].ServePorts) {
			at = time.Now()
		}
		if !at.IsZero() {
			changed[use.Name] = at
		}
	}
	state.Approved, state.PortsApproved = &grants, changed
	return saveUsesState(state)
}

// UsesNotApproved is the refusal for dependencies that changed since coop approve.
func UsesNotApproved() error {
	return &ui.UsageError{ExitCode: 1,
		Headline: "This project's uses: dependencies have not been approved",
		Cause:    "co:op starts them and passes their values only after you review them.",
		Rows:     [][2]string{{"Review them:", "coop approve"}, {"See them:", "coop uses"}}}
}

// checkoutRemotes is the normalized identity of each remote of the checkout at dir.
func checkoutRemotes(ctx context.Context, dir string) []string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd, err := forkspace.GitCommand(ctx, dir, "config", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil
	}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var remotes []string
	for line := range strings.Lines(string(out)) {
		_, remote, ok := strings.Cut(strings.TrimSpace(line), " ")
		if identity := RepoIdentity(remote); ok && identity != "" && !slices.Contains(remotes, identity) {
			remotes = append(remotes, identity)
		}
	}
	return remotes
}

// RepoIdentity is a Git remote URL as host/owner/name: https://github.com/acme/api.git,
// git@github.com:acme/api and ssh://git@github.com/acme/api all give github.com/acme/api. A local
// path gives "".
func RepoIdentity(remote string) string {
	remote = strings.TrimSpace(remote)
	if scheme, rest, ok := strings.Cut(remote, "://"); ok {
		if !slices.Contains([]string{"https", "http", "ssh", "git"}, scheme) {
			return ""
		}
		remote = rest
		if _, after, ok := strings.Cut(remote, "@"); ok && strings.Index(remote, "@") < strings.Index(remote+"/", "/") {
			remote = after
		}
		host, path, _ := strings.Cut(remote, "/")
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		remote = host + "/" + path
	} else {
		at := strings.Index(remote, "@")
		colon := strings.Index(remote, ":")
		if colon < 0 || strings.Contains(remote[:colon], "/") {
			return "" // a local path
		}
		if at >= 0 && at < colon {
			remote = remote[at+1:]
			colon -= at + 1
		}
		remote = remote[:colon] + "/" + strings.TrimPrefix(remote[colon+1:], "/")
	}
	remote = strings.TrimSuffix(strings.TrimSuffix(remote, "/"), ".git")
	host, path, ok := strings.Cut(remote, "/")
	if !ok || host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

func sameRepo(repo string) func(string) bool {
	return func(identity string) bool { return strings.EqualFold(identity, repo) }
}

// ReadyPorts are the ports `start: auto` waits for: the ones the variables name, or every serve
// port of the producer when they name none.
func (r ResolvedUse) ReadyPorts() []UsePort {
	if len(r.Ports) > 0 || r.Producer == nil {
		return r.Ports
	}
	ports := make([]UsePort, 0, len(r.Producer.Serve.Entries()))
	for _, port := range r.Producer.Serve.Entries() {
		ports = append(ports, UsePort{ServePort: port, HostPort: project.HostPort(r.Path, port.Port)})
	}
	return ports
}

// UsesLog is the file a producer started for this computer's consumers writes its output to.
func UsesLog(producer string) (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(producer))
	return filepath.Join(state, "coop", "uses", "logs", hex.EncodeToString(sum[:8])+".log"), nil
}

// RecordStartedProducer remembers a producer coop up started for consumer.
func RecordStartedProducer(consumer string, started StartedProducer) error {
	state, err := loadUsesState(consumer)
	if err != nil {
		return err
	}
	state.Started = append(slices.DeleteFunc(state.Started, func(s StartedProducer) bool { return s.Path == started.Path }), started)
	return saveUsesState(state)
}

// StartedProducers is what coop up started for consumer and coop down --with-deps has not stopped.
func StartedProducers(consumer string) ([]StartedProducer, error) {
	state, err := loadUsesState(consumer)
	return state.Started, err
}

// StartedServe is a producer's coop up --serve that a consumer's coop up started.
type StartedServe struct {
	Consumer string
	StartedProducer
}

// StartedServes are the records, across this computer's consumers, of the coop up --serve that
// their coop up started in producer, so coop down there can stop what Coop started for them.
// A record that can't be read is skipped: it names no process coop down could safely signal.
func StartedServes(producer string) ([]StartedServe, error) {
	state, err := config.StateHome()
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(state, "coop", "uses", "*.json"))
	if err != nil {
		return nil, err
	}
	var out []StartedServe
	for _, file := range files[:min(len(files), 1000)] {
		body, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var record usesState
		if json.Unmarshal(body, &record) != nil || record.Path == "" {
			continue
		}
		for _, started := range record.Started {
			if started.Path == producer {
				out = append(out, StartedServe{Consumer: record.Path, StartedProducer: started})
			}
		}
	}
	return out, nil
}

// ForgetStoppedServe retires only this desktop launch. A later manual or
// automatic start in the same checkout may have replaced its record.
func ForgetStoppedServe(stopped StartedProducer) error {
	serves, err := StartedServes(stopped.Path)
	if err != nil {
		return err
	}
	for _, serve := range serves {
		if serve.PID != stopped.PID || serve.Start != stopped.Start {
			continue
		}
		state, err := loadUsesState(serve.Consumer)
		if err != nil {
			return err
		}
		n := len(state.Started)
		state.Started = slices.DeleteFunc(state.Started, func(s StartedProducer) bool {
			return s.Path == stopped.Path && s.PID == stopped.PID && s.Start == stopped.Start
		})
		if len(state.Started) != n {
			if err := saveUsesState(state); err != nil {
				return err
			}
		}
	}
	return nil
}

// ForgetStartedProducer drops the record once coop down stopped it, in the consumer with
// --with-deps or in the producer.
func ForgetStartedProducer(consumer, path string) error {
	state, err := loadUsesState(consumer)
	if err != nil {
		return err
	}
	state.Started = slices.DeleteFunc(state.Started, func(s StartedProducer) bool { return s.Path == path })
	return saveUsesState(state)
}

// StartCycle is the chain of start: auto dependencies that leads back to one already in it, such
// as "web → api → web", or "" when there is none. A dependency that does not resolve ends its chain
// here; starting it reports why.
func StartCycle(ctx context.Context, repo string, p *project.Project) string {
	return startCycle(ctx, []string{repo}, []string{filepath.Base(repo)}, p)
}

func startCycle(ctx context.Context, chain, names []string, p *project.Project) string {
	uses, err := ResolveUses(ctx, chain[len(chain)-1], p)
	if err != nil {
		return ""
	}
	for _, use := range uses {
		if use.Start != project.StartAuto || use.Path == "" || use.Producer == nil {
			continue
		}
		next := append(slices.Clone(names), use.Name)
		if slices.Contains(chain, use.Path) {
			return strings.Join(next, " → ")
		}
		if cycle := startCycle(ctx, append(slices.Clone(chain), use.Path), next, use.Producer); cycle != "" {
			return cycle
		}
	}
	return ""
}
