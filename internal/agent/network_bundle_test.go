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
const pinnedNetworkBundleVersion = "2026-12-12.2"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "3ed9e9f4854451a9e8036e2b8d9bf00736796ed0a842900011b80b82374408a5",
	"antigravity/acp": "b525c32a58e4154b945767cec11ca9459e507f2e555f9b08ec975ea3b9b68071",
	"claude/cli":      "8620828714a8a7c204aee9d1de85ab700004dc8483871601911b30ee2c08b89d",
	"claude/acp":      "9431ce3cf6be392e82472a95aa2ac46c801190db06dcc8cf6162ac839e72acf1",
	"codex/cli":       "e7fff56abdda1ae2d7dd351727c1a986c3cb969d6e236863aca7a5d6146afb2d",
	"codex/acp":       "015fb487f4229a1f46ffde535354d480af26234cf2aabd42bd5a1669a0ebfd3b",
	"grok/cli":        "0c2a71fd49c6f4e4c48fc50a75b982abe0ceed33976d897fd48c28d2ab689e0a",
	"grok/acp":        "8b097128b24d5d9ac6fcd06479f75761ac21ae5052b64080d1eb9f95e60d4e51",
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
