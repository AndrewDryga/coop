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
const pinnedNetworkBundleVersion = "2026-12-05.2"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "1e41bba32330e744d4f0970abde9eb728cc9a0fa8bd1a56be084ad29db9a5f7d",
	"antigravity/acp": "508d61052a425bf5db555b0aa2e894b7e65cf8a59dde2146f09d85aa5b00dafb",
	"claude/cli":      "da5d8d4918625bfee7803c55f59323be2d2b6b22a3db7750fa6d65515207f7ba",
	"claude/acp":      "bf73db6b2c25678b9b538a8684fb507c53bf6459afee46d76a9c33258e42d662",
	"codex/cli":       "c20cafd4b10a689624c913190b2c3409a7916a4b7907d272ac54dcf8b87fad98",
	"codex/acp":       "c196edab0b4de4bb94fcc96dd6753a5f47c7a4bc7a5d7db2cdebf98f587ae084",
	"grok/cli":        "44a9a4f2ff3682db7e28d54dd6fdcd770beea993f13c53cf2fedc70915f70ccf",
	"grok/acp":        "842d1ab68040f1d067506550dd78428b9a20308d881195e33ef8e1b31c0684e4",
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
