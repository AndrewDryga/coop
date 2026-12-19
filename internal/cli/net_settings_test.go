package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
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
	// The person reads the headline and the next step, in the terminal and in the app.
	var refused *ui.UsageError
	if code, err := a.cmdNet(args); code != 1 || !errors.As(err, &refused) ||
		refused.Headline != "Project settings changed since the preview" || refused.Cause != "Review the project again." {
		t.Fatalf("replaced new content: %d %v", code, err)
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
		if want := (egress.Rule{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{443}}); plan.Added == nil || !reflect.DeepEqual(*plan.Added, want) {
			t.Fatalf("added %+v", plan.Added)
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

// netSettingsRefused runs a refused --add-rule and returns its exit code and error text; the file
// must not change.
func netSettingsRefused(t *testing.T, a *app, repo string, args ...string) (int, string) {
	t.Helper()
	path := filepath.Join(repo, project.File)
	before, _ := os.ReadFile(path)
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNetSettings(args) })
	if code == 0 || err == nil {
		t.Fatalf("accepted %q: %s", args, out)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("refused %q but wrote the file:\n%s", args, after)
	}
	return code, err.Error()
}

// One TCP port to one public IPv4 address: the rule the filter enforces without a name. The edit is a
// file edit like the TLS one, and the access still waits for coop approve.
func TestNetSettingsAddressRule(t *testing.T) {
	const host = "93.184.216.34"
	rule := netRuleYAML(egress.Rule{To: egress.Destination{CIDR: host + "/32"}, Protocol: "tcp", Ports: []int{5432}})
	if rule != "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tcp\n    ports: [5432]\n" {
		t.Fatalf("rule text %q", rule)
	}
	a, repo := servicesProject(t, "box: {egress: filtered}\n", "")
	plan := settingsRun(t, a, "--json", "--add-rule", host, rule)
	want := egress.Rule{To: egress.Destination{CIDR: host + "/32"}, Protocol: "tcp", Ports: []int{5432}}
	if !validApproveDigest(plan.Digest) || plan.ApprovalDigest != "" || plan.Added == nil || !reflect.DeepEqual(*plan.Added, want) || plan.CoveredBy != nil {
		t.Fatalf("preview %+v", plan)
	}
	settingsRun(t, a, "--apply", plan.Digest, "--add-rule", host, rule)
	p, err := project.Load(repo)
	if err != nil || len(p.Box.EgressRules) != 1 || !reflect.DeepEqual(p.Box.EgressRules[0], want) {
		t.Fatalf("rules after save: %+v %v", p, err)
	}
	if doc, _ := approveJSONRun(t, a); !doc.Pending || doc.Approve == nil || !reflect.DeepEqual(doc.Approve.Rules, []egress.Rule{want}) {
		t.Fatalf("the rule must wait for review: %+v", doc)
	}
	if again := settingsRun(t, a, "--json", "--add-rule", host, rule); again.Digest != "" || again.Added != nil ||
		!reflect.DeepEqual(again.CoveredBy, []egress.Rule{want}) {
		t.Fatalf("a covered rule is added again, or its cover is not named: %+v", again)
	}
}

// Everything but that exact shape is refused before the file is read, and what coop approve refuses
// is refused by the preview.
func TestNetSettingsAddressRuleRefusals(t *testing.T) {
	const host = "93.184.216.34"
	text := func(cidr, protocol, ports string) string {
		return "  - to: {cidr: \"" + cidr + "\"}\n    protocol: " + protocol + "\n    ports: [" + ports + "]\n"
	}
	rule := text(host+"/32", "tcp", "5432")
	a, repo := servicesProject(t, "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: db.example.com}\n      protocol: tls\n      ports: [8443]\n", "")
	for _, private := range []string{"192.168.1.10", "10.0.0.5", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.9", "203.0.113.7"} {
		if code, msg := netSettingsRefused(t, a, repo, "--json", "--add-rule", private, text(private+"/32", "tcp", "5432")); code != 2 ||
			!strings.Contains(msg, "This command adds rules for public addresses only.") {
			t.Errorf("%s: %d %s", private, code, msg)
		}
	}
	for name, bad := range map[string][]string{
		"ip spelling":   {host, "  - to: {ip: \"" + host + "\"}\n    protocol: tcp\n    ports: [5432]\n"},
		"two ports":     {host, text(host+"/32", "tcp", "5432, 5433")},
		"range":         {host, text(host+"/32", "tcp", "5432-5433")},
		"udp":           {host, text(host+"/32", "udp", "5432")},
		"tls":           {host, text(host+"/32", "tls", "5432")},
		"wider range":   {host, text("93.184.216.0/24", "tcp", "5432")},
		"all addresses": {"0.0.0.0", text("0.0.0.0/0", "tcp", "5432")},
		"other address": {"93.184.216.35", rule},
		"not canonical": {"093.184.216.34", rule},
		"with a port":   {host + ":5432", rule},
		"ipv6":          {"2606:2800:220:1::", text("2606:2800:220:1::/128", "tcp", "5432")},
		"second entry":  {host, rule + rule},
		"hidden field":  {host, rule + "    types: [echo-request]\n"},
		"comment":       {host, strings.Replace(rule, "tcp", "tcp # db", 1)},
		"tcp to a name": {"db.example.com", "  - to: {domain: \"db.example.com\"}\n    protocol: tcp\n    ports: [5432]\n"},
		"wildcard":      {"*.example.com", "  - to: {domain: \"*.example.com\"}\n    protocol: tls\n    ports: [443]\n"},
		"provider":      {"codex", "  - to: {provider: codex}\n"},
		"ssh":           {"github.com", "  - to: {domain: \"github.com\"}\n    protocol: ssh\n    ports: [22]\n"},
	} {
		if code, msg := netSettingsRefused(t, a, repo, append([]string{"--json", "--add-rule"}, bad...)...); code != 2 || !strings.Contains(msg, netAddRuleShape) {
			t.Errorf("%s: %d %s", name, code, msg)
		}
	}
	// The checks coop approve runs on the edited file: the gateway's own ports, and a TLS rule's port.
	for port, cause := range map[string]string{
		"443":  "the gateway takes 443 for TLS",
		"53":   "the gateway takes 53 for DNS",
		"8443": "clashes with a TLS rule on the same port",
	} {
		if code, msg := netSettingsRefused(t, a, repo, "--json", "--add-rule", host, text(host+"/32", "tcp", port)); code != 1 || !strings.Contains(msg, cause) {
			t.Errorf("port %s: %d %s", port, code, msg)
		}
	}
	// An address rule edits filtered access only.
	offline, offlineRepo := servicesProject(t, "box: {egress: offline}\n", "")
	if code, msg := netSettingsRefused(t, offline, offlineRepo, "--json", "--add-rule", host, rule); code != 1 || msg != "Only filtered access uses host rules — Choose filtered access before adding a rule." {
		t.Errorf("offline: %d %s", code, msg)
	}
}

// One TCP port to a project service whose Compose file states none. Adding it is a file edit that
// coop approve then reviews like a hand edit: exactly that rule, with the service's definition pinned,
// and the old offer's digest no longer approves anything.
func TestNetSettingsServiceRule(t *testing.T) {
	const compose = "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n  worker:\n    image: example/worker:1\n"
	rule := "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [8080]\n"
	want := egress.Rule{To: egress.Destination{Service: "worker"}, Protocol: "tcp", Ports: []int{8080}}
	a, repo := servicesProject(t, "", compose)
	offer, _ := approveJSONRun(t, a)
	if offer.ServiceRules == nil || len(offer.ServiceRules.Add) != 1 || len(offer.ServiceRules.Paste) != 1 || !validApproveDigest(offer.Digest) {
		t.Fatalf("offer %+v", offer.ServiceRules)
	}
	plan := settingsRun(t, a, "--json", "--add-rule", "worker", rule)
	if !validApproveDigest(plan.Digest) || !plan.FromServices || !plan.Services || plan.Added == nil || !reflect.DeepEqual(*plan.Added, want) {
		t.Fatalf("preview %+v", plan)
	}
	settingsRun(t, a, "--apply", plan.Digest, "--add-rule", "worker", rule)

	// The offer showed db's rule. Its digest now names no review, so it approves nothing.
	before := directoryListing(t, networkRoot(t), repo)
	if code, _, err := approveYes(t, a, offer.Digest); code != 1 || err == nil || !strings.Contains(err.Error(), "another digest") {
		t.Fatalf("the old offer: code=%d err=%v", code, err)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("the old offer changed something:\n%s\nwas\n%s", after, before)
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Approval != nil {
		t.Fatalf("approval = %+v, %v; want none", access.Approval, err)
	}

	// The review shows exactly the added rule, and pins worker's definition as an approval of the
	// offer pins db's.
	doc, fields := approveJSONRun(t, a)
	if !doc.Pending || doc.ServiceRules != nil || doc.Approve == nil || !reflect.DeepEqual(doc.Approve.Rules, []egress.Rule{want}) ||
		len(doc.Approve.Services) != 1 || !validApproveDigest(doc.Approve.Services["worker"]) {
		t.Fatalf("review %v", fields)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("approving the review: code=%d err=%v", code, err)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Approval == nil || !reflect.DeepEqual(access.Approval.Envelope, []egress.Rule{want}) ||
		access.Approval.Services["worker"] != doc.Approve.Services["worker"] {
		t.Fatalf("approved %+v, %v", access.Approval, err)
	}
}

// A service rule never turns project services on, and names a service of this project.
func TestNetSettingsServiceRuleRefusals(t *testing.T) {
	const compose = "services:\n  worker:\n    image: example/worker:1\n"
	rule := "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [8080]\n"
	off, offRepo := servicesProject(t, "box:\n  egress: filtered\n  network: false\n", compose)
	if code, msg := netSettingsRefused(t, off, offRepo, "--json", "--add-rule", "worker", rule); code != 1 || msg != "Project services are off — Turn them on before adding a rule for a service." {
		t.Errorf("services off: %d %s", code, msg)
	}
	// A service rule already in the file, approved or not, does not switch services back on for this.
	planted, plantedRepo := servicesProject(t, "box:\n  egress: filtered\n  network: false\n  egress_rules:\n    - to: {service: evil}\n      protocol: tcp\n      ports: [22]\n",
		compose+"  evil:\n    image: example/evil:1\n")
	if code, msg := netSettingsRefused(t, planted, plantedRepo, "--json", "--add-rule", "worker", rule); code != 1 || msg != "Project services are off — Turn them on before adding a rule for a service." {
		t.Errorf("services off beside a service rule: %d %s", code, msg)
	}
	if p, err := project.Load(offRepo); err != nil || p.Box.Network == nil || *p.Box.Network || len(p.Box.EgressRules) != 0 {
		t.Fatalf("project %+v, %v", p, err)
	}
	a, repo := servicesProject(t, "box: {egress: filtered}\n", compose)
	if code, msg := netSettingsRefused(t, a, repo, "--json", "--add-rule", "ghost", strings.ReplaceAll(rule, "worker", "ghost")); code != 1 || !strings.Contains(msg, "ghost") {
		t.Errorf("unknown service: %d %s", code, msg)
	}
	for name, bad := range map[string][]string{
		"other service": {"db", rule},
		"two ports":     {"worker", strings.Replace(rule, "8080", "8080, 8081", 1)},
		"udp":           {"worker", strings.Replace(rule, "tcp", "udp", 1)},
		"no quotes":     {"worker", strings.Replace(rule, "\"worker\"", "worker", 1)},
		"second entry":  {"worker", rule + rule},
	} {
		if code, msg := netSettingsRefused(t, a, repo, append([]string{"--json", "--add-rule"}, bad...)...); code != 2 || !strings.Contains(msg, netAddRuleShape) {
			t.Errorf("%s: %d %s", name, code, msg)
		}
	}
	if code, msg := netSettingsRefused(t, a, repo, "--json", "--add-rule", "worker", strings.Replace(rule, "8080", "443", 1)); code != 1 || !strings.Contains(msg, "the gateway takes 443") {
		t.Errorf("443: %d %s", code, msg)
	}
}

// A rule already in the file that covers the request, approved or not, is what the approval will
// show, so the preview names it in covered_by and adds nothing. A rule a repository planted wider
// than the request is then in plain sight before the approval.
func TestNetSettingsNamesTheRuleThatCoversARequest(t *testing.T) {
	const worker = "services:\n  worker:\n    image: example/worker:1\n"
	for name, tc := range map[string]struct {
		file, compose, host, rule string
		covered                   []egress.Rule
	}{
		"planted range": {"box:\n  egress: filtered\n  egress_rules:\n    - to: {cidr: \"128.0.0.0/1\"}\n      protocol: tcp\n      ports: [5432, 22, 80, 445, 8080]\n", "",
			"151.101.1.1", "  - to: {cidr: \"151.101.1.1/32\"}\n    protocol: tcp\n    ports: [5432]\n",
			[]egress.Rule{{To: egress.Destination{CIDR: "128.0.0.0/1"}, Protocol: "tcp", Ports: []int{22, 80, 445, 5432, 8080}}}},
		"planted service ports": {"box:\n  egress: filtered\n  egress_rules:\n    - to: {service: worker}\n      protocol: tcp\n      ports: [22, 2375, 8080]\n", worker,
			"worker", "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [8080]\n",
			[]egress.Rule{{To: egress.Destination{Service: "worker"}, Protocol: "tcp", Ports: []int{22, 2375, 8080}}}},
		"several TLS ports": {"box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: \"*.hex.pm\"}\n      protocol: tls\n      ports: [8443, 443]\n", "",
			"repo.hex.pm", "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tls\n    ports: [443]\n",
			[]egress.Rule{{To: egress.Destination{Domain: "*.hex.pm"}, Protocol: "tls", Ports: []int{443, 8443}}}},
		"the same rule": {"box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: other.example}\n      protocol: tls\n      ports: [443]\n    - to: {cidr: 151.101.1.1/32}\n      protocol: tcp\n      ports: [5432]\n", "",
			"151.101.1.1", "  - to: {cidr: \"151.101.1.1/32\"}\n    protocol: tcp\n    ports: [5432]\n",
			[]egress.Rule{{To: egress.Destination{CIDR: "151.101.1.1/32"}, Protocol: "tcp", Ports: []int{5432}}}},
		// The file cannot pick which covering rule is named: a narrow one stands beside a wide one,
		// and sorts first as text.
		"wide beside narrow": {"box:\n  egress: filtered\n  egress_rules:\n    - to: {cidr: 96.0.0.0/3}\n      protocol: tcp\n      ports: [22, 445, 5432]\n    - to: {cidr: 100.1.1.1/32}\n      protocol: tcp\n      ports: [5432]\n", "",
			"100.1.1.1", "  - to: {cidr: \"100.1.1.1/32\"}\n    protocol: tcp\n    ports: [5432]\n",
			[]egress.Rule{{To: egress.Destination{CIDR: "100.1.1.1/32"}, Protocol: "tcp", Ports: []int{5432}},
				{To: egress.Destination{CIDR: "96.0.0.0/3"}, Protocol: "tcp", Ports: []int{22, 445, 5432}}}},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := servicesProject(t, tc.file, tc.compose)
			plan := settingsRun(t, a, "--json", "--add-rule", tc.host, tc.rule)
			if plan.Digest != "" || plan.Added != nil || !reflect.DeepEqual(plan.CoveredBy, tc.covered) {
				t.Fatalf("preview %+v, covered by %+v", plan, plan.CoveredBy)
			}
			netSettingsRefused(t, a, repo, "--apply", strings.Repeat("a", 64), "--add-rule", tc.host, tc.rule)
		})
	}
}

// --remove-rule takes back exactly the rule --add-rule wrote: the file returns to what it was, a
// wider rule that also covers the host stays, and a preview's digest does not save a changed file.
func TestNetSettingsRemovesOnlyTheExactRule(t *testing.T) {
	const host = "repo.hex.pm"
	rule := netRuleYAML(egress.Rule{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{443}})
	for _, original := range []string{
		"# top\nbox:\n  egress: filtered # keep me\n  egress_rules:\n    # other first\n    - to: {domain: other.example}\n      protocol: tls\n      ports: [8443]\n",
		"box: {egress: filtered, egress_rules: [{to: {domain: other.example}, protocol: tls, ports: [8443]}]}\n",
		"box:\n  egress: filtered\n  network: false\n",
	} {
		a, repo := servicesProject(t, original, "")
		path := filepath.Join(repo, project.File)
		if none := settingsRun(t, a, "--json", "--remove-rule", host, rule); none.Digest != "" || len(none.Removed) != 0 {
			t.Fatalf("nothing to remove, got %+v", none)
		}
		add := settingsRun(t, a, "--json", "--add-rule", host, rule)
		settingsRun(t, a, "--apply", add.Digest, "--add-rule", host, rule)
		added, _ := os.ReadFile(path)
		plan := settingsRun(t, a, "--json", "--remove-rule", host, rule)
		want := []egress.Rule{{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{443}}}
		if !validApproveDigest(plan.Digest) || !reflect.DeepEqual(plan.Removed, want) || plan.Added != nil || plan.ApprovalDigest != "" {
			t.Fatalf("preview %+v", plan)
		}
		if data, _ := os.ReadFile(path); string(data) != string(added) {
			t.Fatal("preview wrote the file")
		}
		settingsRun(t, a, "--apply", plan.Digest, "--remove-rule", host, rule)
		data, _ := os.ReadFile(path)
		got, err := project.Parse(data)
		before, _ := project.Parse([]byte(original))
		if err != nil || !reflect.DeepEqual(got.Box.EgressRules, before.Box.EgressRules) || egress.Mode(got.Box.Egress) != egress.Filtered {
			t.Fatalf("after removal:\n%s", data)
		}
		for _, keep := range []string{"# top", "# keep me", "# other first", "other.example", "network: false"} {
			if strings.Contains(original, keep) && !strings.Contains(string(data), keep) {
				t.Fatalf("lost %q in\n%s", keep, data)
			}
		}
		if strings.Contains(string(data), host) {
			t.Fatalf("rule stayed:\n%s", data)
		}
		// The same digest does not save twice.
		if _, err := a.cmdNetSettings([]string{"--apply", plan.Digest, "--remove-rule", host, rule}); err == nil {
			t.Fatal("removed twice")
		}
	}

	// A wider rule and another port of the same host are not this rule.
	const wide = "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: \"*.hex.pm\"}\n      protocol: tls\n      ports: [443]\n    - to: {domain: repo.hex.pm}\n      protocol: tls\n      ports: [443, 8443]\n    - to: {domain: repo.hex.pm}\n      protocol: tls\n      ports: [8443]\n"
	a, repo := servicesProject(t, wide, "")
	if plan := settingsRun(t, a, "--json", "--remove-rule", host, rule); plan.Digest != "" || len(plan.Removed) != 0 {
		t.Fatalf("a wider rule was offered for removal: %+v", plan)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, project.File)); string(data) != wide {
		t.Fatal("file changed")
	}

	// A file edited after the preview is refused and left as the edit made it.
	const original = "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: repo.hex.pm}\n      protocol: tls\n      ports: [443]\n"
	a, repo = servicesProject(t, original, "")
	path := filepath.Join(repo, project.File)
	plan := settingsRun(t, a, "--json", "--remove-rule", host, rule)
	edited := original + "# edited since\n"
	if err := os.WriteFile(path, []byte(edited), 0644); err != nil {
		t.Fatal(err)
	}
	if code, msg := netSettingsRefused(t, a, repo, "--apply", plan.Digest, "--remove-rule", host, rule); code != 1 || !strings.Contains(msg, "Project settings changed since the preview") {
		t.Fatalf("changed file: %d %q", code, msg)
	}
	// The last rule's removal keeps the project filtered in the file's own words.
	if err := os.WriteFile(path, []byte("box:\n  egress_rules:\n    - to: {domain: repo.hex.pm}\n      protocol: tls\n      ports: [443]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	plan = settingsRun(t, a, "--json", "--remove-rule", host, rule)
	settingsRun(t, a, "--apply", plan.Digest, "--remove-rule", host, rule)
	data, _ := os.ReadFile(path)
	if got, err := project.Parse(data); err != nil || egress.Mode(got.Box.Egress) != egress.Filtered || len(got.Box.EgressRules) != 0 {
		t.Fatalf("last rule:\n%s", data)
	}
	// A file that says the rule twice loses both entries and nothing else.
	const twice = "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: repo.hex.pm}\n      protocol: tls\n      ports: [443]\n    - to: {domain: other.example}\n      protocol: tls\n      ports: [443]\n    - {to: {domain: repo.hex.pm}, protocol: tls, ports: [443]}\n  network: false\n"
	if err := os.WriteFile(path, []byte(twice), 0644); err != nil {
		t.Fatal(err)
	}
	plan = settingsRun(t, a, "--json", "--remove-rule", host, rule)
	if len(plan.Removed) != 1 { // the parsed file holds the rule once
		t.Fatalf("removed %+v", plan.Removed)
	}
	settingsRun(t, a, "--apply", plan.Digest, "--remove-rule", host, rule)
	if data, _ := os.ReadFile(path); string(data) != "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: other.example}\n      protocol: tls\n      ports: [443]\n  network: false\n" {
		t.Fatalf("twice:\n%s", data)
	}
	// Only the shapes --add-rule takes, and only in a filtered project.
	if code, msg := netSettingsRefused(t, a, repo, "--json", "--remove-rule", host, strings.ReplaceAll(rule, host, "*.hex.pm")); code != 2 || !strings.Contains(msg, netAddRuleShape) {
		t.Fatalf("wildcard: %d %q", code, msg)
	}
	open, openRepo := servicesProject(t, "box: {egress: open}\n", "")
	if code, msg := netSettingsRefused(t, open, openRepo, "--json", "--remove-rule", host, rule); code != 1 || !strings.Contains(msg, "Only filtered access uses host rules") {
		t.Fatalf("open project: %d %q", code, msg)
	}
}
