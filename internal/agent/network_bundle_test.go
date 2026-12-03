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
const pinnedNetworkBundleVersion = "2026-12-03.1"

var pinnedNetworkBundles = map[string]string{
	"claude/cli": "98be907af4338b0d6ddd6dd7e5a17d3402f2a224f3b97153dd9aedc0db65a462",
	"claude/acp": "f2b1db58882ee3a09e4bb8531358a6df8f1fee4e4f99037ea3c65e2e58a6bdf3",
	"codex/cli":  "e9270ee29d4fd7da0efa681de6bf27223e666c14b7812d4a5844a8c860aff603",
	"codex/acp":  "d61bbafa75849f0e35baf9fa782b395ab63bcc859cb2c8c87ed74e9e372264f1",
	"gemini/cli": "8c15ac6a8db220a020303637549d477b1bff8d345d8cce59a573f49cfd51b0ca",
	"gemini/acp": "dbd70a8cebc56611cbe6d9a51c35f341ca22792008e31e6e22f5d658bf14b77b",
	"grok/cli":   "570ee688a1b76fd4801075834b19b73945874e503f5b57bb754493ef7fc4e4fb",
	"grok/acp":   "93ad87719a3b6a24ca65bd039fe7d811b2b66c6e5dbe1f71fda8824b5eaf39fc",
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
