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
const pinnedNetworkBundleVersion = "2026-12-12.1"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "ff5023d81329f5238ed0db0dd1af8275b7106b88303c0ca9d32bfb61fcb54a7f",
	"antigravity/acp": "ec2f318ae851817f0b614f68e9ee7997eae0275b42861a0d9ce8829a79aed187",
	"claude/cli":      "3b12b764e8d00fa0c14e776a56e73a383cb44ff1710ed0b5453490eac91357e3",
	"claude/acp":      "de4bbc2176f7bbfe1ab1cee0428ee11022092851b0a981fa86cbca820fd15723",
	"codex/cli":       "75de5ed636d18fb0d575f10fc59446f1194da99f343a7a5c6834b03cbbd650a5",
	"codex/acp":       "0f9619c01064449abcc6b720e7d190bf3874d6a0c2216244284e642feca9112a",
	"grok/cli":        "1c17041f3ec366d1a9509f4d8d232ca0c201fd6150948001d249de95c5e25acb",
	"grok/acp":        "80345991b0dffc7359f37498e94e286caeef758c1ec2cd3385a54596f4106e95",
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
