package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
)

// pinnedNetworkBundles is each release-owned bundle's canonical content under one
// NetworkBundleVersion: the sha256 of its JSON after egress.SelectedBundles, by provider/client.
const pinnedNetworkBundleVersion = "2026-12-26.1"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "b4a4fe9b3e48bee554ce9c8e2174c24c438da17de260ff8fa7fdc042b86f3cf9",
	"antigravity/acp": "27dadec04a308a8a0f8988ddb1f9b3e8aae1e34a209460ec8fdc27579a96f2f6",
	"claude/cli":      "ccbe83c2384d5ea73dc56364e3c9e3183e6808528a9ccc790abc8b099974b6f6",
	"claude/acp":      "c26b2ee3b2824563b61050717163bebbd0603589382abd59c6e46e3f6837c781",
	"codex/cli":       "4bcd5e92000aa71f532c2562a1182efa35ecbdeb76ede3792e8f35ed47b711d8",
	"codex/acp":       "bfa7d0057c445de5c8fcc94f9d2c67d224668142c31d3323722f047ae1e952f4",
	"grok/cli":        "30f9b7533ac494ae3dd8b678dc866dbd7f5e9a55bcab5ea30c24208b6e632b68",
	"grok/acp":        "959bb0c1d3b3831fcaa60f62e2a713e85088b41ad6843288bb5f4f6e4e4c1bb4",
}

// A bundle's content under its version never changes: a new endpoint set needs a new
// NetworkBundleVersion, so a host never meets two contents under one release identity. This pins
// what each host once pinned on first admission.
func TestNetworkBundlesChangeOnlyWithANewVersion(t *testing.T) {
	bumped := NetworkBundleVersion != pinnedNetworkBundleVersion
	if bumped {
		t.Errorf("NetworkBundleVersion is %s: set pinnedNetworkBundleVersion to it and each digest to the one reported below", NetworkBundleVersion)
	}
	seen := map[string]bool{}
	for _, name := range Names() {
		ag, _ := Get(name)
		for _, client := range []egress.Client{egress.ClientCLI, egress.ClientACP} {
			key := name + "/" + string(client)
			bundle, err := ag.NetworkBundle(NetworkBundleInput{Client: client})
			if err != nil {
				t.Fatalf("%s: %v", key, err)
			}
			selected, err := egress.SelectedBundles([]egress.Bundle{bundle})
			if err != nil {
				t.Fatalf("%s: %v", key, err)
			}
			data, err := json.Marshal(selected[0])
			if err != nil {
				t.Fatal(err)
			}
			got := fmt.Sprintf("%x", sha256.Sum256(data))
			switch want, ok := pinnedNetworkBundles[key]; {
			case bumped:
				t.Logf("%q: %q,", key, got)
			case !ok || got != want:
				t.Errorf("%s bundle is %s under NetworkBundleVersion %s, pinned %q: changed endpoints need a new NetworkBundleVersion",
					key, got, NetworkBundleVersion, want)
			}
			seen[key] = true
		}
	}
	for key := range pinnedNetworkBundles {
		if !seen[key] {
			t.Errorf("%s is pinned but no adapter builds it any more: remove its digest", key)
		}
	}
}
