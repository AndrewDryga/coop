package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/pelletier/go-toml/v2"
)

func TestLockedClientsAreCompletePinnedAndFresh(t *testing.T) {
	var previous string
	for _, arch := range []string{"amd64", "arm64"} {
		p := ClientPlatform{"linux", arch, "glibc"}
		closure, err := LockedClientClosure(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(closure.Clients) != 8 || len(closure.Files) != 12 || closure.ClientRoot != "/opt/coop/clients" || len(closure.Digest) != 64 || closure.Digest == previous {
			t.Fatal("incomplete or platform-ambiguous closure", closure.Digest)
		}
		previous = closure.Digest
		// Every box runs the qualified client, so each updater is off in the image itself. A control
		// file the client cannot parse would stop it outright (Codex refuses a bad managed config).
		if want := []string{"DISABLE_UPDATES=1", "GROK_DISABLE_AUTOUPDATER=1"}; !slices.Equal(closure.Env, want) {
			t.Fatalf("update-control env = %v, want %v", closure.Env, want)
		}
		var codex struct {
			CheckForUpdateOnStartup *bool `toml:"check_for_update_on_startup"`
		}
		if err := toml.Unmarshal(closure.Files["system/etc/codex/managed_config.toml"], &codex); err != nil || codex.CheckForUpdateOnStartup == nil || *codex.CheckForUpdateOnStartup {
			t.Fatalf("codex managed config does not switch the update check off: %v", err)
		}
		// agy has no updater switch: its binary is installed where its updater cannot write.
		for name := range closure.Files {
			if strings.HasPrefix(name, "system/etc/gemini") {
				t.Fatalf("the removed Gemini CLI's files are still in the image: %s", name)
			}
		}
		for _, client := range closure.Clients {
			script := string(closure.Files["launchers/"+client.Binary])
			if !strings.Contains(script, "unset NODE_OPTIONS NODE_PATH") || !strings.Contains(script, "exec '") || !strings.HasSuffix(script, " \"$@\"\n") {
				t.Fatal("uncontrolled launcher", script)
			}
			cmd := exec.Command("sh", "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(string(out), err)
			}
			for _, key := range client.UnsetEnv {
				unset, _, _ := strings.Cut(strings.TrimPrefix(script, "#!/bin/sh\nset -eu\nunset "), "\n")
				if !slices.Contains(strings.Fields(unset), key) {
					t.Fatal("override survives", key)
				}
			}
		}
		want := closure.Digest
		closure.Files["package.json"][0] = '!'
		closure.Clients[0].Exec[0] = "/repo/shim"
		again, err := LockedClientClosure(p)
		if err != nil || again.Digest != want {
			t.Fatal("caller mutated shared closure", err)
		}
	}
	for _, p := range []ClientPlatform{{"darwin", "arm64", "glibc"}, {"linux", "arm64", "musl"}, {"linux", "386", "glibc"}, {}} {
		if _, err := LockedClientClosure(p); err == nil {
			t.Fatal("unsupported platform", p)
		}
		for _, name := range Names() {
			if a, _ := Get(name); len(a.LockedClients(p)) != 0 {
				t.Fatal("adapter declared unsupported platform", name, p)
			}
		}
	}
}

func TestLockedClosureRejectsMutableOrInconsistentInputs(t *testing.T) {
	for _, change := range []string{"floating-root", "lock-root-drift", "missing-root", "missing-integrity", "untrusted-registry", "git-url", "link", "bad-path", "bad-exec", "bad-env", "duplicate-binary", "duplicate-variant", "conflicting-shared-binary", "conflicting-shared-package", "bad-native-digest", "bad-native-url", "wrong-native-platform", "native-member-on-gz", "native-tar-without-member", "clobber-node", "missing-native-lock"} {
		t.Run(change, func(t *testing.T) {
			c, err := LockedClientClosure(ClientPlatform{"linux", "arm64", "glibc"})
			if err != nil {
				t.Fatal(err)
			}
			var lock map[string]any
			if err := json.Unmarshal(c.Files["package-lock.json"], &lock); err != nil {
				t.Fatal(err)
			}
			packages := lock["packages"].(map[string]any)
			// The registry sorts antigravity (a native client) first; the npm cases change the first npm
			// client and the ACP variant beside it.
			npm := slices.IndexFunc(c.Clients, func(client LockedClient) bool { return client.Package != "" })
			if npm < 0 || c.Clients[npm+1].Package == "" || c.Clients[npm].Provider != c.Clients[npm+1].Provider {
				t.Fatalf("no npm client pair in the closure: %+v", c.Clients)
			}
			name := "node_modules/" + c.Clients[npm].Package
			item := packages[name].(map[string]any)
			switch change {
			case "floating-root":
				c.Files["package.json"] = bytes.ReplaceAll(c.Files["package.json"], []byte(c.Clients[npm].Version), []byte("latest"))
			case "lock-root-drift":
				item["version"] = "999.0.0"
			case "missing-root":
				delete(packages, name)
			case "missing-integrity":
				delete(item, "integrity")
			case "untrusted-registry":
				item["resolved"] = "https://unreviewed.invalid/package.tgz"
			case "git-url":
				item["resolved"] = "git+https://registry.npmjs.org/package.tgz"
			case "link":
				item["link"] = true
			case "bad-path":
				packages["node_modules/../../escape"] = item
			case "bad-exec":
				c.Clients[npm].Exec = []string{"/workspace/claude"}
			case "bad-env":
				c.Clients[npm].UnsetEnv = []string{"KEY; exit 0"}
			case "duplicate-binary":
				c.Clients[npm+1].Binary = c.Clients[npm].Binary
			case "duplicate-variant":
				c.Clients[npm+1].Client = c.Clients[npm].Client
			case "conflicting-shared-binary":
				c.Clients[len(c.Clients)-1].Exec = []string{"/opt/coop/clients/native/other"}
			case "conflicting-shared-package":
				// No pinned client shares an npm package between its variants now, so declare a second,
				// different user of one; the lock lists its binary, so only the shared-package rule can refuse it.
				shadow := c.Clients[npm]
				shadow.Provider, shadow.Binary = "shadow", "shadow-claude"
				item["bin"].(map[string]any)["shadow-claude"] = "bin/claude.exe"
				c.Clients = append(c.Clients, shadow)
			case "bad-native-digest":
				c.Clients[len(c.Clients)-1].NativeArtifact.SHA256 = strings.Repeat("0", 63)
			case "bad-native-url":
				c.Clients[len(c.Clients)-1].NativeArtifact.URL = "https://example.com/grok.gz"
			case "wrong-native-platform":
				c.Clients[len(c.Clients)-1].NativeArtifact.URL = strings.ReplaceAll(c.Clients[len(c.Clients)-1].NativeArtifact.URL, "aarch64", "x86_64")
			case "native-member-on-gz":
				c.Clients[len(c.Clients)-1].NativeArtifact.Member = "grok"
			case "native-tar-without-member":
				c.Clients[len(c.Clients)-1].NativeArtifact.URL = strings.TrimSuffix(c.Clients[len(c.Clients)-1].NativeArtifact.URL, ".gz") + ".tar.gz"
			case "clobber-node":
				c.Clients[npm].Binary = "node"
			case "missing-native-lock":
				delete(packages, "node_modules/@anthropic-ai/claude-code-linux-arm64")
			}
			c.Files["package-lock.json"], err = json.Marshal(lock)
			if err != nil {
				t.Fatal(err)
			}
			if validateClientClosure(c.Platform, c.Files, c.Clients) == nil {
				t.Fatal("accepted mutable/inconsistent closure")
			}
		})
	}
}

func TestLockedClaudeNativeAndAdapterExecutablesStayDistinct(t *testing.T) {
	p := ClientPlatform{"linux", "amd64", "glibc"}
	claude := claudeAgent{}.LockedClients(p)
	if !slices.Equal(claude[0].Exec, []string{"/opt/coop/clients/node_modules/@anthropic-ai/claude-code-linux-x64/claude"}) {
		t.Fatal("native CLI regressed to sync Node wrapper", claude[0].Exec)
	}
	if !slices.Contains(claude[1].UnsetEnv, "CLAUDE_CODE_EXECUTABLE") || !strings.HasSuffix(claude[1].Exec[1], "/claude-agent-acp/dist/index.js") {
		t.Fatal("ACP silently changed SDK/native client", claude[1])
	}
	codex := codexAgent{}.LockedClients(p)
	if !slices.Contains(codex[1].UnsetEnv, "CODEX_PATH") {
		t.Fatal("ACP executable override retained")
	}
}

// TestProviderBundlesCarryFunctionNotChatter is the check of the provider-bundle rule: a core
// bundle holds what the client needs to FUNCTION on the selected login — the API, the token
// endpoint, claude.ai's connector proxy — and never the client's own release feed, package
// registry or telemetry intake. Those are switched off in the box (BoxEnv, the generated
// overlays); a later request to one is a real refusal, recorded and explainable, never granted
// in advance and never hidden. The exact set is pinned beside its version: a changed set ships
// under a new NetworkBundleVersion or not at all.
func TestProviderBundlesCarryFunctionNotChatter(t *testing.T) {
	chatter := []string{
		"raw.githubusercontent.com", "objects.githubusercontent.com", "api.github.com", // release feeds, announcements
		"registry.npmjs.org", "downloads.claude.ai", "storage.googleapis.com", "formulae.brew.sh", // installs and updates
		"datadoghq.com", "datadoghq.eu", "sentry.io", "ab.chatgpt.com", "statsig.com", "mixpanel.com", // telemetry and error intakes
	}
	for _, name := range Names() {
		ag, _ := Get(name)
		for _, client := range []egress.Client{egress.ClientCLI, egress.ClientACP} {
			bundle, err := ag.NetworkBundle(NetworkBundleInput{Client: client})
			if err != nil {
				continue
			}
			for _, rule := range bundle.Core {
				for _, host := range chatter {
					if rule.To.Domain == host || strings.HasSuffix(rule.To.Domain, "."+host) {
						t.Errorf("%s core bundle grants %s: switch the client's chatter off in the box instead of widening egress", name, rule.To.Domain)
					}
				}
			}
			for feature, rules := range bundle.Features {
				for _, rule := range rules {
					for _, host := range chatter {
						if rule.To.Domain == host || strings.HasSuffix(rule.To.Domain, "."+host) {
							t.Errorf("%s feature %s grants %s", name, feature, rule.To.Domain)
						}
					}
				}
			}
		}
	}
	// The brokers carry the same rule on paths: a route that forwards a client's analytics or
	// telemetry would send it with the user's real credential.
	for _, selection := range []string{"chatgpt", "apikey"} {
		routes, err := codexBrokerRoutes(selection)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range routes {
			for _, word := range []string{"analytics", "telemetry", "events", "metrics", "logs", "statsig"} {
				if strings.Contains(strings.ToLower(route.Path), word) {
					t.Errorf("codex %s broker grants %s %s%s: refuse the client's chatter instead of forwarding it", selection, route.Method, route.Host, route.Path)
				}
			}
		}
	}
	claude, err := claudeAgent{}.NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI})
	if err != nil {
		t.Fatal(err)
	}
	var domains []string
	for _, rule := range claude.Core {
		domains = append(domains, rule.To.Domain)
	}
	if want := []string{"api.anthropic.com", "platform.claude.com", "mcp-proxy.anthropic.com"}; !slices.Equal(domains, want) || claude.Version != NetworkBundleVersion {
		t.Fatalf("claude core = %v under %s; want %v under %s (a different set needs its own NetworkBundleVersion)", domains, claude.Version, want, NetworkBundleVersion)
	}
	grok, err := grokAgent{}.NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI})
	if err != nil {
		t.Fatal(err)
	}
	domains = domains[:0]
	for _, rule := range grok.Core {
		domains = append(domains, rule.To.Domain)
	}
	if want := []string{"auth.x.ai", "cli-chat-proxy.grok.com", "code.grok.com"}; !slices.Equal(domains, want) || grok.Version != NetworkBundleVersion {
		t.Fatalf("grok core = %v under %s; want %v under %s (a different set needs its own NetworkBundleVersion)", domains, grok.Version, want, NetworkBundleVersion)
	}
	// agy's sign-in reaches Code Assist and Google's user info; its API key, the Gemini API alone. Its
	// download host, update host and telemetry intake are refused either way.
	for mode, want := range map[string][]string{"": {"daily-cloudcode-pa.googleapis.com", "oauth2.googleapis.com", "www.googleapis.com"}, "api-key": {"generativelanguage.googleapis.com"}} {
		antigravity, err := antigravityAgent{}.NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI, AuthMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		domains = domains[:0]
		for _, rule := range antigravity.Core {
			domains = append(domains, rule.To.Domain)
		}
		if !slices.Equal(domains, want) || antigravity.Version != NetworkBundleVersion {
			t.Fatalf("antigravity %q core = %v (%s) under %s; want %v under %s", mode, domains, antigravity.AuthMode, antigravity.Version, want, NetworkBundleVersion)
		}
	}
	if _, err := (antigravityAgent{}).NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI, AuthMode: antigravityOAuth}); err == nil {
		t.Fatal("antigravity served a filtered bundle for an auth mode it does not name")
	}
}

func TestNetworkBundleAndLockedClientSupportAgree(t *testing.T) {
	for _, name := range Names() {
		ag, _ := Get(name)
		supported := len(ag.LockedClients(ClientPlatform{"linux", "arm64", "glibc"})) != 0
		for _, client := range []egress.Client{egress.ClientCLI, egress.ClientACP} {
			bundle, err := ag.NetworkBundle(NetworkBundleInput{Client: client})
			if supported != (err == nil) {
				t.Fatalf("%s: locked client and endpoint bundle support disagree for %s: %v", name, client, err)
			}
			if !supported {
				continue
			}
			if bundle.Provider != name || bundle.Client != client || bundle.Backend != "direct" ||
				bundle.AuthMode == "" || bundle.Version != NetworkBundleVersion || len(bundle.Core) == 0 || len(bundle.Sources) == 0 {
				t.Fatalf("%s: bundle is not an identified release-owned selection: %+v", name, bundle)
			}
			for _, rule := range bundle.Core {
				if rule.To.Domain == "" || rule.Protocol != "tls" || !slices.Equal(rule.Ports, []int{443}) {
					t.Fatalf("%s: core endpoint is outside the qualified TLS443 subset: %+v", name, rule)
				}
			}
			// Selection is the operator's; an override the adapter cannot serve
			// must refuse instead of silently returning the default tuple.
			for _, override := range []NetworkBundleInput{{Client: client, Backend: "gateway"}, {Client: client, AuthMode: "unsupported"}, {Client: "console"}} {
				if _, err := ag.NetworkBundle(override); err == nil {
					t.Fatalf("%s: unqualified selection %+v was served", name, override)
				}
			}
		}
	}
}

func TestQualifiedClientsAreTheSameOnEveryPlatform(t *testing.T) {
	want := QualifiedClients()
	if len(want) != 6 || !slices.Contains(want, "@anthropic-ai/claude-code 2.1.358") || !slices.Contains(want, "grok 1.0.116") {
		t.Fatalf("qualified clients = %v", want)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		closure, err := LockedClientClosure(ClientPlatform{"linux", arch, "glibc"})
		if err != nil {
			t.Fatal(err)
		}
		for _, client := range closure.Clients {
			name := client.Package
			if name == "" {
				name = client.Binary
			}
			if !slices.Contains(want, name+" "+client.Version) {
				t.Errorf("%s runs %s %s, which the report does not name", arch, name, client.Version)
			}
		}
	}
}

// The own-base Dockerfile examples in docs/box.md pin the clients by hand; they must name exactly the
// npm clients this Coop qualifies, so a bump that forgets them fails here rather than in a user's box.
func TestDocsExamplesPinTheQualifiedClients(t *testing.T) {
	data, err := os.ReadFile("../../docs/box.md")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, client := range QualifiedClients() {
		if name, version, _ := strings.Cut(client, " "); strings.HasPrefix(name, "@") {
			want = append(want, name+"@"+version)
		}
	}
	slices.Sort(want)
	lines := strings.Split(string(data), "\n")
	examples := 0
	for i, line := range lines {
		_, specs, ok := strings.Cut(line, "npm install -g ")
		if !ok {
			continue
		}
		for j := i + 1; j < len(lines) && strings.HasSuffix(strings.TrimSpace(specs), "\\"); j++ {
			specs = strings.TrimSuffix(strings.TrimSpace(specs), "\\") + " " + lines[j]
		}
		var got []string
		for _, field := range strings.Fields(specs) {
			if strings.HasPrefix(field, "@") {
				got = append(got, field)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("docs/box.md:%d installs %v, want the qualified %v", i+1, got, want)
		}
		examples++
	}
	if examples == 0 {
		t.Fatal("found no npm install -g example in docs/box.md")
	}
	// Grok's client is a native download, not an npm package, and every example installs it too.
	var grok string
	for _, client := range QualifiedClients() {
		if name, version, _ := strings.Cut(client, " "); name == "grok" {
			grok = version
		}
	}
	downloads := 0
	for i, line := range lines {
		_, rest, ok := strings.Cut(line, "/cli/grok-")
		if !ok {
			continue
		}
		if version, _, _ := strings.Cut(rest, "-linux-"); grok == "" || version != grok {
			t.Errorf("docs/box.md:%d downloads grok %s, want the qualified %s", i+1, version, grok)
		}
		downloads++
	}
	if downloads != examples {
		t.Errorf("docs/box.md has %d client examples but %d grok downloads", examples, downloads)
	}
	// So is Antigravity's, from the same pinned vendor build the image installs.
	agy := 0
	for i, line := range lines {
		_, rest, ok := strings.Cut(line, "\"$url/")
		if !ok || !strings.Contains(rest, "$agy.tar.gz") {
			continue
		}
		if build, _, _ := strings.Cut(rest, "/"); build != antigravityVersion+"-"+antigravityBuild {
			t.Errorf("docs/box.md:%d downloads agy %s, want the qualified %s-%s", i+1, build, antigravityVersion, antigravityBuild)
		}
		agy++
	}
	if agy != examples {
		t.Errorf("docs/box.md has %d client examples but %d agy downloads", examples, agy)
	}
}
