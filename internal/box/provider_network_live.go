//go:build providerlivee2e

package box

import (
	"context"
	"errors"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

// ProviderBrokerHosts freezes the active account's broker origins before a live
// test. Include the client's brokered downloads without granting them to the agent.
func ProviderBrokerHosts(ctx context.Context, cfg *config.Config, provider string) ([]string, error) {
	ag, ok := agents.Get(provider)
	if !ok {
		return nil, errors.New("unknown provider")
	}
	selection, native, err := previewNativeAuthority(ctx, cfg.NativeAuthorityConfig(), ag, cfg.ActiveProfile(provider))
	if err != nil {
		return nil, err
	}
	if native && ag.NativeCredentials().Broker.Routes != nil {
		routes, _, err := nativeAccountRoutes(cfg, ag.NativeCredentials(), selection.state, selection.state.Selection)
		if err != nil {
			return nil, err
		}
		run := nativeRun{filtered: true, accounts: []*nativeRunAccount{{agent: ag, routes: routes}}}
		return run.origins(), nil
	}
	route, err := credentialBrokerCandidateFor(cfg, RunSpec{Homes: true}, provider, cfg.ActiveProfile(provider), nil)
	if err != nil || route == nil {
		return nil, err
	}
	hosts := []string{route.spec.Upstream}
	for _, d := range route.spec.Downloads {
		hosts = append(hosts, d.Upstream)
	}
	return hosts, nil
}
