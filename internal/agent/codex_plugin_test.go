package agent

import "testing"

func TestCodexPluginDiscoveryRoutesKeepExactQueriesAndAccount(t *testing.T) {
	// Captured offline from pinned Codex 0.176.1 through a local TLS proxy with a synthetic
	// credential while the app-server ran plugin/list. 0.172.0 also read tooling-state/turtle;
	// 0.176.1 no longer has that path, so its route is gone.
	const tooling = "/backend-api/ps/plugins/tooling-state/turtle"
	const suggested = "/backend-api/ps/plugins/suggested/codex"
	wantQueries := map[string]map[string]bool{
		tooling:   {},
		suggested: {"scope=GLOBAL": true, "scope=GLOBAL&includeInstalled=false": true},
	}
	wantCounts := map[string]int{tooling: 0, suggested: 2}

	routes, err := codexBrokerRoutes("chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, route := range routes {
		allowedQueries, relevant := wantQueries[route.Path]
		if !relevant {
			continue
		}
		counts[route.Path]++
		if !allowedQueries[route.Query] {
			t.Errorf("unexpected %s route query %q", route.Path, route.Query)
		}
		if route.Host != "chatgpt.com" || route.Method != "GET" || route.Header != "Authorization" || route.HeaderPrefix != "Bearer " || route.AccountHeader != "Chatgpt-Account-Id" || route.CredentialFree || len(route.Queries) != 0 || route.Segment != "" || route.Suffix != "" {
			t.Errorf("plugin route widened or changed authentication: %#v", route)
		}
	}
	for path, want := range wantCounts {
		if counts[path] != want {
			t.Errorf("%s route count = %d, want %d", path, counts[path], want)
		}
	}

	apikeyRoutes, err := codexBrokerRoutes("apikey")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range apikeyRoutes {
		if _, relevant := wantQueries[route.Path]; relevant {
			t.Errorf("API-key selection declares ChatGPT plugin route: %#v", route)
		}
	}
}
