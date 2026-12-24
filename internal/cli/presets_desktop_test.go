package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestDesktopPresets(t *testing.T) {
	old := secretSaveHasTerminal
	secretSaveHasTerminal = func() bool { return false }
	t.Cleanup(func() { secretSaveHasTerminal = old })
	a := &app{cfg: &config.Config{BoxHome: t.TempDir()}}
	repo := t.TempDir()
	run := func(op, form string) string {
		t.Helper()
		return captureStdout(t, func() { _, _ = a.cmdDesktopPresets([]string{op}, strings.NewReader(form)) })
	}
	if out := run("new", `{"to":"build","lead":{"targets":[{"agent":"claude"}],"prompt":""}}`); !strings.Contains(out, "command") {
		t.Fatalf("took a command's name: %s", out)
	}
	if out := run("new", `{"to":"team","lead":{"targets":[{"agent":"claude","accounts":["work"]}],"prompt":""}}`); !strings.Contains(out, `"saved":true`) {
		t.Fatal(out)
	}
	read := func() (all struct{ Presets []desktopPreset }) {
		t.Helper()
		if err := json.Unmarshal([]byte(run("read", `{"projects":["`+repo+`"]}`)), &all); err != nil {
			t.Fatal(err)
		}
		return all
	}
	p := read().Presets[0]
	form := desktopPresetForm{Name: p.Name, Digest: p.Digest, Lead: p.Lead, Roles: []desktopPresetRole{
		{Name: "critic", Mode: "consult", Targets: []desktopTarget{{Agent: "codex", Effort: "high"}}, When: []string{"Plans"}, Prompt: "Doubt it."}}}
	body, _ := json.Marshal(form)
	if out := run("save", string(body)); !strings.Contains(out, `"saved":true`) {
		t.Fatal(out)
	}
	if out := run("save", string(body)); !strings.Contains(out, `"changed":true`) {
		t.Fatalf("a stale save: %s", out)
	}
	p = read().Presets[0]
	if len(p.Roles) != 1 || p.Roles[0].Prompt != "Doubt it." || p.Lead.Targets[0].Accounts[0] != "work" {
		t.Fatalf("%+v", p)
	}
	if out := run("copy", `{"name":"team","digest":"`+p.Digest+`","to":"team","to_folder":"`+repo+`"}`); !strings.Contains(out, `"saved":true`) {
		t.Fatal(out)
	}
	if all := read().Presets; len(all) != 2 || all[1].Folder != repo {
		t.Fatalf("%+v", all)
	}
	// Bytes that are no text would come back from the app as other bytes.
	prompt := filepath.Join(repo, ".agent/presets/team/roles/critic.md")
	if err := os.WriteFile(prompt, []byte("caf\xe9"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := read().Presets[1]; p.Digest != "" || !strings.Contains(p.Error, "critic") {
		t.Fatalf("offered to edit it: %+v", p)
	}
}
