package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/project"
)

func settingsRun(t *testing.T, a *app, args ...string) networkSettingsJSON {
	t.Helper()
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNet(append([]string{"settings"}, args...)) })
	if err != nil || code != 0 {
		t.Fatalf("net settings %v: %d %v", args, code, err)
	}
	var doc networkSettingsJSON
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
			if cur.Mode != "filtered" || !cur.Services || cur.Digest != "" || cur.ApprovalDigest != "" {
				t.Fatalf("initial %+v", cur)
			}
			plan := settingsRun(t, a, "--json", tc.mode, tc.services)
			if !validApproveDigest(plan.Digest) || len(plan.Removed) != tc.removed || read() != body {
				t.Fatalf("preview %+v", plan)
			}
			if code, err := a.cmdNet([]string{"settings", "--apply", plan.Digest, "open", "off"}); code == 0 || err == nil || read() != body {
				t.Fatalf("changed choice %d %v", code, err)
			}
			if saved := settingsRun(t, a, "--apply", plan.Digest, tc.mode, tc.services); saved.ApprovalDigest != "" {
				t.Fatal("the save must not issue a new approval offer")
			}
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
				if !doc.Pending || doc.Approve == nil || doc.Approve.Mode != egress.Open || doc.Digest != plan.ApprovalDigest {
					t.Fatal("edit must leave open access pending")
				}
			} else if plan.ApprovalDigest != "" {
				t.Fatal("offered approval without a pending mode change")
			}
		})
	}
}

func TestNetSettingsModeApproval(t *testing.T) {
	a, repo := servicesProject(t, "box: {egress: filtered}\n", "")
	for _, mode := range []string{"open", "offline", "filtered"} {
		plan := settingsRun(t, a, "--json", mode, "on")
		if !validApproveDigest(plan.ApprovalDigest) {
			t.Fatalf("missing approval for %s", mode)
		}
		if current, _ := approveJSONRun(t, a); current.Pending {
			t.Fatal("the preview changed the project")
		}
		settingsRun(t, a, "--apply", plan.Digest, mode, "on")
		if code, _, err := approveYes(t, a, plan.ApprovalDigest); code != 0 || err != nil {
			t.Fatalf("approve previewed %s: %d %v", mode, code, err)
		}
	}
	plan := settingsRun(t, a, "--json", "open", "on")
	settingsRun(t, a, "--apply", plan.Digest, "open", "on")
	writeProjectFile(t, repo, "box: {egress: offline}\n")
	if fresh, _ := approveJSONRun(t, a); !fresh.Pending || fresh.Digest == plan.ApprovalDigest || fresh.Approve.Mode != egress.None {
		t.Fatal("expected a different, valid Offline review")
	}
	if code, _, err := approveYes(t, a, plan.ApprovalDigest); code != 1 || err == nil || !strings.Contains(usageBlock(t, err), approveOtherDigest) {
		t.Fatalf("expected a stale approval refusal, got %d %v", code, err)
	}
}

func TestNetSettingsLeavesOtherPermissionsForReview(t *testing.T) {
	a, _ := servicesProject(t, "box:\n  egress: filtered\n  secrets:\n    GH_TOKEN:\n      - GET https://api.github.com/user\n", "")
	plan := settingsRun(t, a, "--json", "offline", "on")
	if plan.Digest == "" || plan.ApprovalDigest != "" {
		t.Fatal("a file edit must not answer a secret review")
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

func TestNetSettingsBlockedHostRule(t *testing.T) {
	const host = "repo.hex.pm"
	rule := netRuleYAML(egress.Rule{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{443}})
	for _, original := range []string{
		"box:\n  egress: filtered # keep me\n  network: false\n",
		"box: {egress: filtered, egress_rules: []}\n",
		"box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: other.example}\n      protocol: tls\n      ports: [8443]\n",
	} {
		a, repo := servicesProject(t, original, "")
		path := filepath.Join(repo, project.File)
		plan := settingsRun(t, a, "--json", "--add-rule", host, rule)
		if !validApproveDigest(plan.Digest) || plan.ApprovalDigest != "" {
			t.Fatal("expected a file preview only")
		}
		if data, _ := os.ReadFile(path); string(data) != original {
			t.Fatal("preview wrote the file")
		}
		settingsRun(t, a, "--apply", plan.Digest, "--add-rule", host, rule)
		data, _ := os.ReadFile(path)
		for _, keep := range []string{"# keep me", "network: false", "other.example"} {
			if strings.Contains(original, keep) && !strings.Contains(string(data), keep) {
				t.Fatalf("lost %q", keep)
			}
		}
		if doc, _ := approveJSONRun(t, a); !doc.Pending || doc.Approve == nil || doc.Approve.Mode != egress.Filtered {
			t.Fatal("access must still require review")
		}
		if again := settingsRun(t, a, "--json", "--add-rule", host, rule); again.Digest != "" {
			t.Fatal("duplicate edit")
		}
	}
	const original = "box: {egress: filtered}\n"
	a, repo := servicesProject(t, original, "")
	plan := settingsRun(t, a, "--json", "--add-rule", host, rule)
	apply := []string{"--apply", plan.Digest, "--add-rule", host, rule}
	other, _ := servicesProject(t, original, "")
	if _, err := other.cmdNetSettings(apply); err == nil {
		t.Fatal("cross-checkout write")
	}
	path := filepath.Join(repo, project.File)
	if err := os.WriteFile(path, []byte(original+"# changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.cmdNetSettings(apply); err == nil {
		t.Fatal("stale write")
	}
	for _, covered := range []string{"repo.hex.pm", "*.hex.pm"} {
		existing, _ := servicesProject(t, "box: {egress_rules: [{to: {domain: '"+covered+"'}, protocol: tls, ports: [443, 8443]}]}\n", "")
		if duplicate := settingsRun(t, existing, "--json", "--add-rule", host, rule); duplicate.Digest != "" {
			t.Fatal("already covered by", covered)
		}
	}
	conflict, _ := servicesProject(t, "serve: {ports: [8443]}\nbox: {egress: filtered}\n", "")
	if _, err := conflict.cmdNetSettings([]string{"--json", "--add-rule", host, strings.ReplaceAll(rule, "443", "8443")}); err == nil {
		t.Fatal("accepted conflicting serve port")
	}
	for _, bad := range []string{rule + rule, strings.ReplaceAll(rule, "443", "443, 8443"), strings.Replace(rule, host, "elsewhere.example", 1), strings.Replace(rule, "tls", "tcp", 1), "  - to: {provider: codex}\n"} {
		if _, err := a.cmdNetSettings([]string{"--json", "--add-rule", host, bad}); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if data, _ := os.ReadFile(path); string(data) != original+"# changed\n" {
		t.Fatal("overwrote concurrent edits")
	}
	offline, _ := servicesProject(t, "box: {egress: offline}\n", "")
	if _, err := offline.cmdNetSettings([]string{"--json", "--add-rule", host, rule}); err == nil {
		t.Fatal("changed egress mode")
	}
}

func TestNetSettingsAddsOnlyTheSelectedBlockedPort(t *testing.T) {
	a, repo := servicesProject(t, "box: {egress: filtered}\n", "")
	store := netHostFixture(t)
	const host = "example.com"
	denied := func(id string, seq networkview.Count, port int, peer string) networkview.Denial {
		return networkview.Denial{ID: strings.Repeat(id, 16), Source: "kernel", Basis: "observed-socket-and-captured-policy",
			Sequence: seq, Kind: "direct_tcp_attempt", Reason: "fixed_egress_policy", Name: host, Peer: peer, Port: &port, At: time.Now().UTC()}
	}
	run := netSealRun(t, store, netRecordRun(t, store, repo), denied("e1", 1, 443, "104.20.23.154:443"), denied("e2", 2, 8443, "104.20.23.154:8443"))
	got := captureStdout(t, func() {
		if code, err := a.cmdNet([]string{"blocked", host + ":8443", "--run", run.ID, "--json"}); code != 0 || err != nil {
			t.Fatalf("diagnosis: %d %v", code, err)
		}
	})
	var info netExplanation
	if err := json.Unmarshal([]byte(got), &info); err != nil || info.Fix == nil || info.RunID != run.ID || info.Host != host {
		t.Fatalf("wrong run or host: %v %s", err, got)
	}
	plan := settingsRun(t, a, "--json", "--add-rule", host, info.Fix.YAML)
	if plan.Project != repo || plan.Digest == "" {
		t.Fatal("missing checkout-bound rule preview")
	}
	settingsRun(t, a, "--apply", plan.Digest, "--add-rule", host, info.Fix.YAML)
	p, err := project.Load(repo)
	if err != nil || len(p.Box.EgressRules) != 1 || len(p.Box.EgressRules[0].Ports) != 1 || p.Box.EgressRules[0].Ports[0] != 8443 {
		t.Fatalf("unexpected rules after save: %+v %v", p, err)
	}
}
