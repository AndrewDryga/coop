package box

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/ui"
)

// AuthedAgents returns agents whose active account looks authenticated. The active account is the
// configured default unless a concrete run selected another stored profile; a provider-wide env
// token counts only in the default slot. This is a presence heuristic, not a live validity check.
func AuthedAgents(cfg *config.Config) []string {
	keys := envFileKeys(cfg.EnvFile())
	var authed []string
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		active := cfg.ActiveProfile(name)
		if profileCredentialPresent(cfg, ag, name, active, keys, active == cfg.DefaultProfileOf(name)) {
			authed = append(authed, name)
		}
	}
	return authed
}

// SignedInAgents returns agents with any account that looks authenticated, by the same presence
// heuristic as AuthedAgents: an agent whose default account needs a sign-in but whose other
// account is signed in still counts. coop init reads it to pick the agents a project is set up
// for, which is about which agents a person uses, not which account a run would pick.
func SignedInAgents(cfg *config.Config) []string {
	keys := envFileKeys(cfg.EnvFile())
	var out []string
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		def := cfg.DefaultProfileOf(name)
		// A listing error still returns the accounts read before it, and each one checked here is
		// real; a hidden one only leaves the agent out, as before.
		accounts, _ := EffectiveProfiles(cfg, name)
		accounts = append(accounts, cfg.ActiveProfile(name))
		for _, account := range accounts {
			if profileCredentialPresent(cfg, ag, name, account, keys, account == def) {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// runPrimary is the lead agent whose box this is: the consult lead when present, else the
// launched agent. "" for a raw/maintenance run (no agent session).
func runPrimary(spec RunSpec) string {
	switch {
	case spec.ConsultLead != "":
		return spec.ConsultLead
	default:
		return spec.Agent
	}
}

// nestedAgentCommand reports whether name can be launched by an in-box consult/delegate wrapper.
// The outer command is handled separately by AgentCommand; native roles hosted by the lead are
// deliberately absent from RunnableRoleAgents because they do not spawn another provider CLI.
func nestedAgentCommand(spec RunSpec, name string) bool {
	if spec.ConsultLead != "" {
		for _, peer := range spec.Peers {
			if peer.Provider == name {
				return true
			}
		}
	}
	return spec.Preset != nil && slices.Contains(spec.Preset.RunnableRoleAgents(), name)
}

// mountedWritable is a host directory a box gets read-write beyond the repository: an account's
// native provider home. The mount plan and every guard on mount
// sources (the authority allowlist, MCP isolation, the composition, network and filtered exposure
// roots) build from mountedWritables, so a new kind of mount can't skip a guard.
type mountedWritable struct {
	Host, Box string
	Kind      string
}

func mountedWritables(cfg *config.Config, spec RunSpec) []mountedWritable {
	var out []mountedWritable
	scope := credentialScope(cfg, spec)
	for _, name := range scope {
		home, err := cfg.NativeHome(name)
		if err == nil {
			out = append(out, mountedWritable{Host: home, Box: cfg.HomeInBox + "/" + agents.HomeDir(name), Kind: name + " repository native home"})
		}
	}
	return out
}

// credentialScope is the set of agents whose credential home (~/.<name>) and env-file API key a
// run may mount. A plain agent run (spec.Agent set) gets only that agent; a consult lead ALSO gets
// the EXPLICIT peers it was told to invoke (spec.Peers) — never a blanket
// "every authed agent" widening — plus a preset's own role agents; a raw or maintenance run (no
// agent) gets none. Homes off → none. Narrowing to the named peers is the security dividend: an
// agent the run didn't name never has its credentials mounted.
func credentialScope(cfg *config.Config, spec RunSpec) []string {
	if !spec.Homes {
		return nil
	}
	primary := runPrimary(spec)
	if primary == "" {
		return nil // raw/maintenance run — no agent session, no credentials
	}
	scope := []string{primary}
	if spec.Login {
		return scope
	}
	add := func(agent string, gate bool) {
		if agent != "" && agent != primary && !slices.Contains(scope, agent) && gate {
			scope = append(scope, agent)
		}
	}
	// The EXPLICIT peers named by --peer mount as peers (they were validated authed at
	// the CLI; scope them unconditionally — the run asked for them by name).
	for _, p := range spec.Peers {
		add(p.Provider, true)
	}
	// A preset's consult/delegate roles run their own agent CLIs from inside the lead's box, so
	// their (authed) agents join the scope. A native role runs in the lead's own session and adds
	// nothing: a lead that could not host it was refused before this box.
	if spec.Preset != nil {
		for _, agent := range spec.Preset.RunnableRoleAgents() {
			add(agent, ProfileAuthed(cfg, agent, cfg.ActiveProfile(agent)))
		}
	}
	return scope
}

// homesFix is the fix every COOP_HOMES=0 refusal offers.
var homesFix = [2]string{"", "Run it with COOP_HOMES=1, the default."}

// SignInNeedsHomes refuses an agent run that has to sign in while COOP_HOMES=0 keeps agent homes
// out of the box. Coop connects an agent's account through its home (credentialScope), so the
// agent would start signed out, and a filtered box would block its provider as well. An offline
// run reaches no provider and needs no sign-in. Run refuses presets and peers with their own reason.
func SignInNeedsHomes(cfg *config.Config, spec RunSpec) error {
	ag, ok := agents.Get(spec.Agent)
	if !ok || spec.Homes || !spec.AgentCommand || spec.Login || spec.Preset != nil || spec.ConsultLead != "" || len(spec.Peers) > 0 {
		return nil
	}
	if mode := egress.Mode(cfg.Egress); mode != egress.Filtered && mode != egress.Open {
		return nil
	}
	return ui.CommandFailed(ag.DisplayName()+" cannot sign in with COOP_HOMES=0",
		"Coop connects the agent's account through its home in the box, and COOP_HOMES=0 keeps that home out.",
		homesFix)
}

// profileMarkerSnapshot reports, per agent, whether its selected account's auth marker is present.
func profileMarkerSnapshot(cfg *config.Config) map[string]bool {
	markers := make(map[string]bool, len(agents.Names()))
	for _, name := range agents.Names() {
		ag, ok := agents.Get(name)
		if !ok {
			continue
		}
		markers[name] = profileMarkerPresent(ag, cfg.AgentProfileDir(name, cfg.ActiveProfile(name)))
	}
	return markers
}

// envKeysOutsideScopeWithMarkers is the set of adapter token keys to strip for this concrete run. A
// provider keeps its env token only when it is in scope and running the default account that token
// represents; a named file-backed account must not be shadowed by the provider-wide token. Non-agent
// runtime variables are never in this set, so they always pass through.
func envKeysOutsideScopeWithMarkers(cfg *config.Config, scope []string, markers map[string]bool) map[string]bool {
	in := map[string]bool{}
	for _, a := range scope {
		in[a] = true
	}
	drop := map[string]bool{}
	for _, name := range agents.Names() {
		ag, ok := agents.Get(name)
		if !ok {
			continue
		}
		active := cfg.ActiveProfile(name)
		profileDir := cfg.AgentProfileDir(name, active)
		for _, envKey := range ag.CredentialEnvKeys() {
			if envKey != "" {
				drop[envKey] = true
			}
		}
		if !in[name] || active != cfg.DefaultProfileOf(name) {
			continue
		}
		markerPresent := profileMarkerPresent(ag, profileDir)
		if markers != nil {
			markerPresent = markers[name]
		}
		keep := ag.ActiveCredentialEnvKeys(profileDir, markerPresent)
		for _, envKey := range keep {
			delete(drop, envKey)
		}
	}
	return drop
}

// writeFilteredEnvFile copies the env file to a temp file, dropping the given API-key lines
// so peer credentials don't enter a scoped box; comments, blanks, and every other key are
// preserved verbatim. Returns the temp path the caller must clean up. Both `KEY=val` and a
// BARE `KEY` line are stripped: docker --env-file treats a bare key as "import it from the
// current environment", so leaving one in would leak a peer key from coop's own env.
func writeFilteredEnvFile(parent, path string, drop map[string]bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return writeTempFile(parent, filteredEnvContent(data, drop))
}

// writeComposedEnvFile renders project defaults, then the selected account's Coop-owned key,
// then the trusted user env. Provider credentials outside this box's scope are removed from both
// configurable environment layers; project defaults must not bypass the same boundary as the
// user's env file. The selected account's host key is handled separately by the broker.
func writeComposedEnvFile(parent string, projectEnv, profileEnv map[string]string, userPath string, drop map[string]bool) (string, error) {
	keys := make([]string, 0, len(projectEnv))
	for key := range projectEnv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		if drop[key] {
			continue
		}
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(projectEnv[key])
		b.WriteByte('\n')
	}
	keys = keys[:0]
	for key := range profileEnv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(profileEnv[key])
		b.WriteByte('\n')
	}
	if userPath != "" {
		data, err := os.ReadFile(userPath)
		if err != nil {
			return "", err
		}
		b.WriteString(filteredEnvContent(data, drop))
	}
	return writeTempFile(parent, b.String())
}

// scopedHostCredentialEnv loads only adapter-owned credentials for providers this box was
// explicitly authorized to run. A provider-wide key for the effective default account retains
// precedence; named profiles always use their own stored key.
func scopedHostCredentialEnv(cfg *config.Config, spec RunSpec, userEnv map[string]string) (map[string]string, error) {
	values := map[string]string{}
	if spec.Login || cfg.Egress == "none" {
		return values, nil
	}
	for _, name := range credentialScope(cfg, spec) {
		if spec.native.selected(name) {
			continue
		}
		ag, ok := agents.Get(name)
		if !ok {
			continue
		}
		profile := cfg.ActiveProfile(name)
		profileDir := cfg.AgentProfileDir(name, profile)
		if !hostCredentialSelected(ag, profileDir, profileMarkerPresent(ag, profileDir)) {
			continue
		}
		spec := ag.HostCredential()
		if profile == cfg.DefaultProfileOf(name) && strings.TrimSpace(userEnv[spec.EnvKey]) != "" {
			continue
		}
		key, value, found, err := LoadHostCredential(cfg, ag, profile)
		if err != nil {
			return nil, fmt.Errorf("load %s account %q credential: %w", ag.DisplayName(), profile, err)
		}
		if !found {
			continue
		}
		values[key] = value
	}
	return values, nil
}

// envFileBOM is the byte-order mark an editor may write at the start of the env file. Docker drops
// it from the first line, so Coop's parsers do too: the key behind it is still that key, to keep out
// or to read, and a copy of the file keeps no mark that would land mid-file.
const envFileBOM = "\ufeff"

func filteredEnvContent(data []byte, drop map[string]bool) string {
	lines := strings.Split(strings.TrimPrefix(string(data), envFileBOM), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			// strings.Cut returns the whole token as the key when there's no "=", so this
			// catches a bare key too — not only KEY=val.
			if k, _, _ := strings.Cut(t, "="); drop[strings.TrimSpace(k)] {
				continue // strip this peer's API key (KEY=val or a bare imported KEY)
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// peerProviders returns the provider names of a run's explicit peers, order-preserving.
func peerProviders(peers []agents.Target) []string {
	out := make([]string, 0, len(peers))
	for _, p := range peers {
		if !slices.Contains(out, p.Provider) {
			out = append(out, p.Provider)
		}
	}
	return out
}

// consultPeerProviders preserves explicit peers even when they share the lead's one credential
// mount. Unnamed primary providers remain role-only; non-primary role providers stay consultable.
func consultPeerProviders(spec RunSpec, scope []string) []string {
	if spec.Login || len(scope) == 0 {
		return nil
	}
	var out []string
	for _, name := range append(peerProviders(spec.Peers), scope[1:]...) {
		if slices.Contains(scope, name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// EnvFileValues resolves an env file into the KEY→value pairs a box started from it will actually
// see. A bare KEY imports the ambient value (and, when there is none to import, leaves an earlier
// assignment standing rather than clearing it), and later duplicate assignments win, matching the
// runtime env-file contract. Comments, blanks, an empty key, and a missing file contribute nothing.
//
// Exported because a value in here is not only the box's: the host resolves a bearer token from
// this same file when it has to inline one for an agent that cannot read the file itself
// (internal/sessionsvc, ACP mcpServers). One parser, so the two can never disagree about what the
// box has.
func EnvFileValues(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	return envFileValues(data)
}

func envFileValues(data []byte) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimPrefix(string(data), envFileBOM), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			if k = strings.TrimSpace(k); k != "" {
				values[k] = v
			}
			continue
		}
		if value, ok := os.LookupEnv(line); ok {
			values[line] = value
		}
	}
	return values
}

// envFileKeys is EnvFileValues reduced to the keys whose effective value is non-empty — the
// question credential scoping asks, where the value itself is nobody's business.
func envFileKeys(path string) map[string]bool {
	keys := map[string]bool{}
	for key, value := range EnvFileValues(path) {
		if strings.TrimSpace(value) != "" {
			keys[key] = true
		}
	}
	return keys
}
