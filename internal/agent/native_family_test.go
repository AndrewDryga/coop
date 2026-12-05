package agent

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestNativeFamiliesKeepOneSharedHomeSeed(t *testing.T) {
	for _, pair := range []struct{ provider, a, b string }{{"codex", "chatgpt", "apikey"}, {"antigravity", "oauth-personal", "gemini-api-key"}} {
		ag, _ := Get(pair.provider)
		native := ag.NativeCredentials()
		a, err := native.Broker.Seed(pair.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := native.Broker.Seed(pair.b)
		if err != nil {
			t.Fatal(err)
		}
		left, _ := json.Marshal(a.Files)
		right, _ := json.Marshal(b.Files)
		if !bytes.Equal(left, right) {
			t.Fatalf("%s rewrites shared native home on family switch", pair.provider)
		}
		if err := native.Broker.Check(a.Files, b); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCodexNativeFamilySetup(t *testing.T) {
	controls := (codexAgent{}).UpdateControls()
	for _, file := range controls.Files {
		if file.Path != codexNativeCLISetup && file.Path != codexNativeACPSetup {
			continue
		}
		for _, family := range []string{"chatgpt", "apikey"} {
			// Source the exact embedded setup text, then observe argv/env without
			// starting a provider or authenticating a real account.
			script := "set -eu\nset -- app-server\n" + file.Content + "printf '%s\\n' \"$@\" \"${CODEX_PATH:-}\" \"${DEFAULT_AUTH_REQUEST:-}\"\n"
			command := exec.Command("sh", "-c", script)
			command.Env = []string{"PATH=/usr/bin:/bin", "COOP_NATIVE_CODEX_FAMILY=" + family}
			out, err := command.CombinedOutput()
			if err != nil {
				t.Fatal(err, string(out))
			}
			if family == "apikey" {
				want := "cli_auth_credentials_store=\"ephemeral\""
				if file.Path == codexNativeACPSetup {
					want = "/opt/coop/bin/codex\n{\"methodId\":\"api-key\"}"
				}
				if !strings.Contains(string(out), want) {
					t.Fatal("missing per-process family selector", string(out))
				}
			} else if strings.Contains(string(out), "ephemeral") || strings.Contains(string(out), "api-key") {
				t.Fatal("ChatGPT process switched family", string(out))
			}
		}
	}
}
