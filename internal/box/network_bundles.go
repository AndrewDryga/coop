package box

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/ui"
)

// networkClient is the client kind a run launches. The zero value is the
// ordinary CLI, so an ACP or session path must name its variant deliberately.
func (s RunSpec) networkClient() egress.Client {
	if s.NetworkClient == "" {
		return egress.ClientCLI
	}
	return s.NetworkClient
}

// No worker session exists at admission. Validate the full ladder and roles
// without issuing a grant or adding a provider destination to the workload.
// The reserved child will verify its selected accounts through the relay.
func validateControllerModelScope(cfg *config.Config, spec RunSpec) error {
	if cfg == nil || !spec.ControllerJob || !spec.Homes || spec.Login || spec.NetworkClient != egress.ClientACP ||
		len(spec.Peers) == 0 || spec.Peers[0].Provider != spec.Agent || extraProviderCredential(cfg.ExtraRunArgs, spec.ExtraArgs) != "" {
		return errors.New("invalid controller model scope")
	}
	targets := slices.Clone(spec.Peers)
	if spec.Preset != nil {
		for _, role := range spec.Preset.Roles {
			targets = append(targets, role.Targets...)
		}
	}
	for _, target := range targets {
		ag, ok := agents.Get(target.Provider)
		if !ok || len(target.Accounts) != 1 || target.Account() == "" {
			return errors.New("controller models require one explicit account per target")
		}
		if key := ag.CredentialBroker().BaseURLEnv; key != "" && (extraEnvAssigns(cfg.ExtraRunArgs, key) || extraEnvAssigns(spec.ExtraArgs, key)) {
			return errors.New("controller model broker requires original provider origins")
		}
		broker := ag.NativeCredentials().Broker
		if broker.Seed == nil || broker.Routes == nil {
			return errors.New("provider has no native proxy contract")
		}
	}
	return nil
}

// NetworkProviderBundles derives the release-owned core endpoints for the
// providers this run actually mounts credentials for — the lead plus the exact
// peers and preset roles it may invoke, never every installed provider. A raw
// run mounts no credentials and therefore gets no provider endpoints.
//
// An unsupported provider fails admission here. Launching it under a policy
// that cannot reach its API would only produce a confusing mid-session denial.
func NetworkProviderBundles(ctx context.Context, cfg *config.Config, spec RunSpec) ([]egress.Bundle, error) {
	if spec.ControllerModels {
		return nil, validateControllerModelScope(cfg, spec)
	}
	cfg, err := helperConfig(cfg, spec)
	if err != nil {
		return nil, err
	}
	if !spec.NetworkAdmission {
		// A run's own plan refuses first what no policy can serve: a command that is not the
		// agent.
		if _, err := selectCredentialPlan(ctx, cfg, spec); err != nil {
			return nil, err
		}
	}
	brokered, err := brokeredProviders(ctx, cfg, spec)
	if err != nil {
		return nil, err
	}
	var bundles []egress.Bundle
	seenBundles := map[string]bool{}
	for _, name := range networkCredentialScope(cfg, spec) {
		if brokered[name] {
			continue // broker helper authority is distinct from the agent's captured policy
		}
		ag, ok := agents.Get(name)
		if !ok {
			return nil, errors.New("unknown provider in the filtered run's credential scope")
		}
		targets := networkTargetsForProvider(cfg, spec, name)
		for _, target := range targets {
			var bundle egress.Bundle
			var err error
			if spec.Login {
				// Login creates the credential, so it cannot require that credential first.
				bundle, err = ag.NetworkBundle(agents.NetworkBundleInput{Client: spec.networkClient()})
			} else {
				bundle, err = NetworkTargetBundle(ctx, cfg, target, spec.networkClient())
			}
			if err != nil {
				return nil, err
			}
			identity := strings.Join([]string{bundle.Provider, string(bundle.Client), bundle.Backend, bundle.AuthMode, bundle.Version}, "\x00")
			if seenBundles[identity] {
				continue
			}
			seenBundles[identity] = true
			bundles = append(bundles, bundle)
		}
	}
	return egress.SelectedBundles(bundles)
}

// networkCredentialScope is stricter than the mount planner: a missing preset
// role credential is a launch refusal, not permission to silently omit that
// role from network validation. Successful runs return the same providers as
// credentialScope; only broken required roles differ.
func networkCredentialScope(cfg *config.Config, spec RunSpec) []string {
	scope := credentialScope(cfg, spec)
	if !spec.Homes || runPrimary(spec) == "" || spec.Preset == nil || spec.Login {
		return scope
	}
	for _, provider := range spec.Preset.RunnableRoleAgents() {
		if !slices.Contains(scope, provider) {
			scope = append(scope, provider)
		}
	}
	return scope
}

func networkTargetsForProvider(cfg *config.Config, spec RunSpec, provider string) []agents.Target {
	var targets []agents.Target
	for _, target := range spec.Peers {
		if target.Provider != provider {
			continue
		}
		if len(target.Accounts) == 0 {
			target.Accounts = []string{cfg.ActiveProfile(provider)}
		}
		for _, account := range target.Accounts {
			t := target
			t.Accounts = []string{account}
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		targets = append(targets, agents.Target{Provider: provider, Accounts: []string{cfg.ActiveProfile(provider)}})
	}
	if provider == agents.ServerProvider && spec.Preset != nil {
		for _, pin := range spec.Preset.HelperPins() {
			if pin.Provider == provider && !slices.ContainsFunc(targets, func(t agents.Target) bool { return t.Account() == pin.Account() }) {
				targets = append(targets, pin)
			}
		}
	}
	return targets
}

// RestrictedCredentialHorizon is how long an account that must bring a portable credential into a
// restricted-networking run has to stay usable without refresh authority in the box. Exported
// because the live suites size their own credential deadlines past it.
const RestrictedCredentialHorizon = time.Hour

// NetworkTargetBundle binds one exact account's selected authentication family
// to its release-owned endpoint bundle without reading credential bytes. It is
// shared by initial admission and ACP's pre-spawn revalidation.
func NetworkTargetBundle(ctx context.Context, cfg *config.Config, target agents.Target, client egress.Client) (egress.Bundle, error) {
	ag, ok := agents.Get(target.Provider)
	if !ok {
		return egress.Bundle{}, errors.New("unknown provider in the filtered run's credential scope")
	}
	if len(target.Accounts) > 1 {
		return egress.Bundle{}, fmt.Errorf("filtered networking requires one concrete %s account", target.Provider)
	}
	account := target.Account()
	if account == "" {
		account = cfg.ActiveProfile(target.Provider)
	}
	if bundle, exists, err := nativeNetworkBundle(ctx, cfg, ag, account, client); exists || err != nil {
		return bundle, err
	}
	if !ProfileCredentialReady(cfg, target.Provider, account, time.Now()) {
		if err := MissingDefaultAccount(cfg, target.Provider, account); err != nil {
			return egress.Bundle{}, err
		}
		login := target.Provider
		if target.Account() != "" && target.Account() != config.DefaultProfile {
			login = agents.LoginTarget(target.Provider, target.Account())
		}
		return egress.Bundle{}, ui.CommandFailed(ag.DisplayName()+" needs you to sign in",
			fmt.Sprintf("Filtered networking needs a usable sign-in for the %s account.", account),
			[2]string{"Sign in:", agents.LoginCommand(login)})
	}
	profileDir := cfg.AgentProfileDir(target.Provider, account)
	markerPresent := ProfileMarkerPresent(cfg, target.Provider, account)
	input := agents.NetworkBundleInput{Client: client}
	if selector, ok := ag.(agents.NetworkAuthSelector); ok {
		selection, err := selector.NetworkAuthSelection(profileDir, markerPresent)
		if err != nil {
			return egress.Bundle{}, err
		}
		if selection.EnvKey != "" {
			available := ProfileHostCredentialPresent(cfg, target.Provider, account)
			if account == cfg.DefaultProfileOf(target.Provider) {
				available = available || envFileKeys(cfg.EnvFile())[selection.EnvKey]
			}
			if !available {
				return egress.Bundle{}, fmt.Errorf("%s account %q has no portable %s credential", target.Provider, account, selection.EnvKey)
			}
		}
		input.AuthMode = strings.TrimSpace(selection.AuthMode)
		if input.AuthMode == "" {
			return egress.Bundle{}, fmt.Errorf("%s account %q uses a sign-in method that filtered networking cannot use", target.Provider, account)
		}
	}
	return ag.NetworkBundle(input)
}

// ProviderAccessRules are the hosts a new filtered run of provider's active account reaches with no
// project rule. A native account reaches only the hosts its broker serves for the account's sign-in
// method; any other account brings the agent's own bundle. It reads no credential bytes.
func ProviderAccessRules(ctx context.Context, cfg *config.Config, provider string, client egress.Client) ([]egress.Rule, error) {
	ag, ok := agents.Get(provider)
	if !ok {
		return nil, errors.New("unknown provider")
	}
	routes := ag.NativeCredentials().Broker.Routes
	selection, native, err := previewNativeAuthority(ctx, cfg.NativeAuthorityConfig(), ag, cfg.ActiveProfile(provider))
	if err != nil || !native || routes == nil {
		bundle, err := ag.NetworkBundle(agents.NetworkBundleInput{Client: client})
		return bundle.Core, err
	}
	served, _, err := nativeAccountRoutes(cfg, ag.NativeCredentials(), selection.state, selection.state.Selection)
	if err != nil {
		return nil, err
	}
	var rules []egress.Rule
	for _, route := range served {
		if !slices.ContainsFunc(rules, func(rule egress.Rule) bool { return rule.To.Domain == route.Host }) {
			rules = append(rules, egress.Rule{To: egress.Destination{Domain: route.Host}, Protocol: "tls", Ports: []int{443}})
		}
	}
	return rules, nil
}

// brokeredProviders classifies every account one policy covers — the same accounts its bundles
// derive from: a loop's every rung, an ACP session's every offered account, else a provider's
// active one — and names the providers whose accounts are API keys the broker serves.
func brokeredProviders(ctx context.Context, cfg *config.Config, spec RunSpec) (map[string]bool, error) {
	result := map[string]bool{}
	if spec.Login {
		return result, nil // sign-in creates a login; its box receives none of the account's keys
	}
	for _, name := range networkCredentialScope(cfg, spec) {
		brokered, plain := false, false
		for _, target := range networkTargetsForProvider(cfg, spec, name) {
			ag, _ := agents.Get(name)
			_, native, err := nativeNetworkBundle(ctx, cfg, ag, target.Account(), spec.networkClient())
			if err != nil {
				return nil, err
			}
			if native {
				brokered = true
				continue
			}
			candidate, err := credentialBrokerCandidateFor(cfg, spec, name, target.Account(), nil)
			if err != nil {
				return nil, err
			}
			if candidate != nil {
				brokered = true
			} else {
				plain = true
			}
		}
		if !brokered {
			continue
		}
		// One policy serves every box it covers. A signed-in account needs its provider's API granted
		// to the agent, which the broker requires withheld, so one provider cannot be both.
		if plain {
			return nil, fmt.Errorf("%s cannot mix API-key and signed-in accounts under one filtered policy; use one kind for this run", credentialBrokerAgentName(name))
		}
		result[name] = true
	}
	return result, nil
}

// AccountBrokersKey reports whether an account uses host brokering. Despite the name, canonical
// subscription credentials use the broker too; this is not an API-key family detector.
func AccountBrokersKey(ctx context.Context, cfg *config.Config, provider, account string) (bool, error) {
	ag, ok := agents.Get(provider)
	if !ok {
		return false, errors.New("unknown credential provider")
	}
	if _, exists, err := nativeNetworkBundle(ctx, cfg, ag, account, egress.ClientCLI); exists || err != nil {
		return exists, err
	}
	route, err := credentialBrokerCandidateFor(cfg, RunSpec{Homes: true}, provider, account, nil)
	return route != nil, err
}

// Preflight previews the same account authority as launch without migrating or
// renewing it. Native protected origins belong only to the guard's policy.
func nativeNetworkBundle(ctx context.Context, cfg *config.Config, ag agents.Agent, account string, client egress.Client) (egress.Bundle, bool, error) {
	if account == "" {
		account = cfg.ActiveProfile(ag.Name())
	}
	cfg = cfg.NativeAuthorityConfig()
	selection, exists, err := previewNativeAuthority(ctx, cfg, ag, account)
	if err != nil || !exists {
		return egress.Bundle{}, exists, err
	}
	native := ag.NativeCredentials()
	seed, err := native.Broker.Seed(selection.state.Selection)
	if err != nil {
		return egress.Bundle{}, true, err
	}
	if _, _, err := nativeAccountRoutes(cfg, native, selection.state, selection.state.Selection); err != nil {
		return egress.Bundle{}, true, err
	}
	return egress.Bundle{Provider: ag.Name(), Client: client, Backend: "native-broker", AuthMode: seed.Family,
		Version: agents.NetworkBundleVersion}, true, nil
}

// networkMCPDependenciesOf derives the destinations from an already validated snapshot. It carries
// the filtered gateway's MCP qualification rules — literal definitions only (an environment
// variable could re-route a destination after approval), a literal HTTPS origin on 443, no
// headersHelper or oauth — so it belongs on the filtered path alone. On an open box those same
// rules would refuse ordinary client features: a ${VARIABLE} header, an http:// dev server.
func networkMCPDependenciesOf(snapshot []byte) ([]egress.Input, error) {
	servers, err := mcp.NetworkServers(snapshot)
	if err != nil {
		return nil, err
	}
	var dependencies []egress.Input
	for _, server := range servers {
		if server.URL == "" {
			continue // a stdio command is not a destination grant
		}
		if server.Auth == "bearer-env" {
			continue // the credential broker reaches it with the token; the agent gets no grant of its own
		}
		parsed, _ := url.Parse(server.URL) // NetworkServers validated the literal URL
		rules, err := egress.NormalizeRules([]egress.Rule{{To: egress.Destination{Domain: parsed.Hostname()}, Protocol: "tls", Ports: []int{443}}})
		if err != nil {
			return nil, err
		}
		dependencies = append(dependencies, egress.Input{Origin: egress.Origin{Kind: "mcp", Name: server.Name}, Rules: rules})
	}
	return dependencies, nil
}

// networkMCPSnapshot reads the same validated shared configuration box.Run
// mounts. A run without agent homes has no MCP at all, so it derives nothing.
func networkMCPSnapshot(cfg *config.Config, spec RunSpec) ([]byte, error) {
	if !spec.Homes || spec.Login || cfg.MCPFile == "" {
		return nil, nil
	}
	source, err := loadedMCPSource(cfg, spec)
	if err != nil {
		return nil, err
	}
	snapshot, _, err := mcp.ReadValidatedSnapshot(source)
	if err != nil {
		return nil, err
	}
	return mcpForProject(cfg, spec, projectPolicyRepo(spec), snapshot)
}

// BrokeredMCPServers names the MCP servers a filtered run of spec reaches through the credential
// broker, sorted: the ones whose secret stays outside the box. The policy holds no grant for them,
// so a caller listing what the box may reach adds them (NetworkAllowedBy). It reads the same
// snapshot and scope as the run's route plan (planMCPRoutes), and never a token.
func BrokeredMCPServers(cfg *config.Config, spec RunSpec) ([]string, error) {
	if len(credentialScope(cfg, spec)) == 0 {
		return nil, nil
	}
	snapshot, err := networkMCPSnapshot(cfg, spec)
	if err != nil {
		return nil, err
	}
	servers, _, err := mcp.SecretServers(snapshot)
	var names []string
	for _, server := range servers {
		names = append(names, server.Name)
	}
	return names, err
}
