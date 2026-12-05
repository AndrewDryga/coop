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
const pinnedNetworkBundleVersion = "2026-12-05.1"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "738b95f429d9d64e86b11bf3b9b0be5939f25abae5c9e7150bbc79763dd295bf",
	"antigravity/acp": "86a3239658aa673598c9ce5eae91f51c572d11c1f843c78063e5a7e231f5483b",
	"claude/cli":      "dcef0e44f54924c355d5cc8ff0c9bdb79cc8831f61448e2710f0ed7882ef31f5",
	"claude/acp":      "a525713dc090ea4691bace1b443c84c5865e4a3a2aacb8ef10360750d9def583",
	"codex/cli":       "623df89979ff77606e6affb5e335ce178c26f6744420a1516d06d85428bf5481",
	"codex/acp":       "7113799040c576d2743494d41d71d238a577912fb0d0d3ab051ca64527d4d95b",
	"grok/cli":        "940de2db4e6b1996cbb5ef90449d3ea4d1abbb5faa3344fbe721f17193da4cf7",
	"grok/acp":        "9adf078803a3545d45ba29dd209b1d6ba08eb7a0fbec2eda74f1a6f577329863",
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
