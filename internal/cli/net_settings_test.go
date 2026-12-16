package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
)

func settingsRun(t *testing.T, a *app, args ...string) scaffold.NetworkSettings {
	t.Helper()
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNet(append([]string{"settings"}, args...)) })
	if err != nil || code != 0 {
		t.Fatalf("net settings %v: %d %v", args, code, err)
	}
	var doc scaffold.NetworkSettings
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestNetSettingsPreviewAndSave(t *testing.T) {
	const body = `# keep the project
box:
  egress: filtered # keep this
  egress_rules:
    - to: {service: "db"}
      protocol: tcp
      ports: [5432]
    - to: {domain: "example.org"}
      protocol: tls
      ports: [443]
  # keep the limit
  memory: 2g
`
	for _, tc := range []struct {
		mode, services string
		removed        int
	}{
		{"filtered", "off", 1}, {"open", "on", 2}, {"offline", "off", 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a, repo := servicesProject(t, body, "services:\n  db:\n    image: postgres:17\n")
			path := filepath.Join(repo, project.File)
			read := func() string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			cur := settingsRun(t, a, "--json")
			if cur.Mode != "filtered" || !cur.Services || cur.Digest != "" {
				t.Fatalf("initial %+v", cur)
			}
			plan := settingsRun(t, a, "--json", tc.mode, tc.services)
			if !validApproveDigest(plan.Digest) || len(plan.Removed) != tc.removed || read() != body {
				t.Fatalf("preview %+v", plan)
			}
			if code, err := a.cmdNet([]string{"settings", "--apply", plan.Digest, "open", "off"}); code == 0 || err == nil || read() != body {
				t.Fatalf("changed choice %d %v", code, err)
			}
			settingsRun(t, a, "--apply", plan.Digest, tc.mode, tc.services)
			p, err := project.Load(repo)
			if err != nil {
				t.Fatal(err)
			}
			if egress.Mode(p.Box.Egress).Word() != tc.mode || len(p.Box.EgressRules) != 2-tc.removed || (p.Box.Network == nil || *p.Box.Network) != (tc.services == "on") {
				t.Fatalf("wrong edit: %s", read())
			}
			if strings.Contains(read(), "service:") || !strings.Contains(read(), "# keep the limit\n  memory: 2g") || !strings.Contains(read(), "# keep this") {
				t.Fatalf("unexpected edit %s", read())
			}
			if tc.mode == "filtered" && !strings.Contains(read(), `- to: {domain: "example.org"}`) {
				t.Fatalf("lost nonservice rule: %s", read())
			}
			if tc.mode == "open" {
				doc, _ := approveJSONRun(t, a)
				if !doc.Pending || doc.Approve == nil || doc.Approve.Mode != egress.Open {
					t.Fatal("edit must leave open access pending")
				}
			}
		})
	}
}

func TestNetSettingsRefuseChangedInputs(t *testing.T) {
	const original = "box: {egress: filtered}\n"
	a, repo := servicesProject(t, original, "")
	plan := settingsRun(t, a, "--json", "open", "off")
	other, _ := servicesProject(t, original, "")
	args := []string{"settings", "--apply", plan.Digest, "open", "off"}
	if code, err := other.cmdNet(args); err == nil || code == 0 {
		t.Fatal("used another project's preview")
	}
	path := filepath.Join(repo, project.File)
	if err := os.WriteFile(path, []byte(original+"# new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, err := a.cmdNet(args); err == nil || code == 0 {
		t.Fatal("replaced new content")
	}
	if data, _ := os.ReadFile(path); string(data) != original+"# new\n" {
		t.Fatal("lost edit")
	}
	for _, arg := range [][]string{{"--apply", "", "open", "on"}, {"--json", "none", "on"}, {"--json", "filtered", "yes"}} {
		if code, err := a.cmdNetSettings(arg); code != 2 || err == nil {
			t.Fatal(arg)
		}
	}
}

func TestNetSettingsNoProjectServices(t *testing.T) {
	for _, body := range []string{"", "# comment only\n", "box:\n  egress: filtered\n", "box: {egress: filtered}\n"} {
		a, repo := servicesProject(t, body, "services:\n  postgres:\n    image: postgres:17\n")
		plan := settingsRun(t, a, "--json", "filtered", "off")
		settingsRun(t, a, "--apply", plan.Digest, "filtered", "off")
		doc, _ := approveJSONRun(t, a)
		if doc.Pending || doc.ServiceRules != nil {
			t.Fatal("services still requested")
		}
		p, err := project.Load(repo)
		if err != nil || p.Box.Network == nil || *p.Box.Network {
			t.Fatalf("file %q, project %+v, err %v", body, p, err)
		}
		if !strings.Contains(body, "egress") && p.Box.Egress != "" {
			t.Fatal("pinned inherited mode")
		}
		plan = settingsRun(t, a, "--json", "filtered", "on")
		settingsRun(t, a, "--apply", plan.Digest, "filtered", "on")
		doc, _ = approveJSONRun(t, a)
		if doc.ServiceRules == nil || len(doc.ServiceRules.Paste) != 1 {
			t.Fatal("failed to restore service review")
		}
	}
}

func TestNetSettingsImplicitFilteredServices(t *testing.T) {
	const body = "box: {network: false, egress_rules: [{to: {service: db}, protocol: tcp, ports: [5432]}]}\n"
	for _, mode := range []string{"filtered", "open"} {
		// The service is gone. Editing its stale rule must still be possible.
		a, repo := servicesProject(t, body, "")
		flag := "off"
		if mode == "open" {
			flag = "on"
		}
		edit := settingsRun(t, a, "--json", mode, flag)
		if edit.FromMode != "filtered" || !edit.FromServices || len(edit.Removed) != 1 {
			t.Fatalf("edit %+v", edit)
		}
		settingsRun(t, a, "--apply", edit.Digest, mode, flag)
		p, err := project.Load(repo)
		if err != nil || p.Box.Egress != mode || p.Box.Network == nil || *p.Box.Network != (flag == "on") {
			t.Fatalf("project %+v, error %v", p, err)
		}
	}
}

func TestNetSettingsUnusualNewlines(t *testing.T) {
	a, _ := servicesProject(t, "box:\r  egress: filtered\r", "")
	if code, err := a.cmdNetSettings([]string{"--json", "open", "off"}); code == 0 || err == nil {
		t.Fatal("expected an unsupported layout error")
	}
}
