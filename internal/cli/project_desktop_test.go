package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
)

// The app reads the settings, sends a change back with the digest it drew, and is told when the
// file is no longer that one. A person at a terminal is sent to the file.
func TestDesktopProjectSettings(t *testing.T) {
	a, repo := desktopSecretsApp(t, false)
	run := func(stdin string, args ...string) (int, string) {
		t.Helper()
		var code int
		out := captureStdout(t, func() {
			var err error
			if code, err = a.cmdDesktopProject(args, strings.NewReader(stdin)); err != nil {
				t.Fatal(err)
			}
		})
		return code, out
	}
	_, out := run("", "show")
	var now desktopProjectSettings
	if err := json.Unmarshal([]byte(out), &now); err != nil || now.Digest == "" || now.Checks == nil {
		t.Fatalf("show = %q, %v", out, err)
	}
	if len(now.Secrets) == 0 || now.Secrets[0].Name != "API_KEY" || now.Secrets[0].Value != "" {
		t.Fatalf("a secret nobody saved = %+v", now.Secrets)
	}
	if _, err := box.SaveSecret(a.cfg, repo, "API_KEY", []string{"api.example.com"}, []byte(desktopSecretValue), false); err != nil {
		t.Fatal(err)
	}
	if _, out := run("", "show"); strings.Contains(out, desktopSecretValue) || !strings.Contains(out, `"value":"`+"coop") {
		t.Fatalf("a saved secret = %s", out)
	}
	change := `{"digest":"` + now.Digest + `","checks":[{"name":"lint","command":"make lint"}]}`
	if code, out := run(change, "checks"); code != 0 || !strings.Contains(out, `"saved":true`) {
		t.Fatalf("checks = %d, %q", code, out)
	}
	if code, out := run(change, "checks"); code != 1 || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("a stale form = %d, %q", code, out)
	}
	file, err := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml"))
	if err != nil || !strings.HasSuffix(string(file), "gate:\n  lint: make lint\n") || !strings.Contains(string(file), "API_KEY") {
		t.Fatalf("file = %q, %v", file, err)
	}
	b, _ := desktopSecretsApp(t, true)
	if code, err := b.cmdDesktopProject([]string{"box"}, strings.NewReader("{}")); code != 2 || err == nil {
		t.Fatalf("at a terminal = %d, %v", code, err)
	}
}
