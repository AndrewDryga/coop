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
const pinnedNetworkBundleVersion = "2026-12-19.1"

var pinnedNetworkBundles = map[string]string{
	"antigravity/cli": "5437ec6efb6be5afd7d0d41afcff78168caf33b34e2b827734e1dd979cc49d07",
	"antigravity/acp": "143d45ca2e875d1cc6267b263fbd9cb3e439793f47d68e8036b232590bf6e82a",
	"claude/cli":      "57e4d4fa94e95d279d2491ca085f31a82d0e4a8e035ae692254153af8e04c8ac",
	"claude/acp":      "4616b62ac9ed812484a9cf69ac0213a753cc4a96296b9f6813dac8eb9b04600c",
	"codex/cli":       "bc9b309ebed8c1b9cf1605fe44c9f6503285409b1926496310f24a3db7fc2090",
	"codex/acp":       "d0eb3f9729df8e8421e481f069d0adc8d144bc81100b312377892ab47dd444be",
	"grok/cli":        "5aa8427ba8494a8a3ffdcc6697d80dc50462d0ad6bc1be5a9999bbab83bab205",
	"grok/acp":        "459fcae34e614e60b7d866d7e37af0fda24119b810d59e9c7425d51efa91c875",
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
