package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/loopcfg"
)

func approveTestProjectAccounts(t *testing.T, cfg *config.Config, repo string) {
	t.Helper()
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	r, err := reviewAccountRequests(cfg, repo)
	if err != nil || r == nil {
		t.Fatalf("account request: %+v %v", r, err)
	}
	if err := r.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestApproveProjectAccountPins(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	put := func(name, body string) {
		t.Helper()
		path := filepath.Join(repo, ".agent", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	signInCred(t, a.cfg, "codex", "work")
	signInCred(t, a.cfg, "codex", "other")
	signInCred(t, a.cfg, "claude", "reviewer")
	const file = "presets/team/preset.yaml"
	put(file, "lead:\n  agent: [claude, codex@work]\n")
	if _, err := a.loadRunPreset(loopCommand, "team"); err == nil || !strings.Contains(err.Error(), "coop approve") {
		t.Fatalf("unapproved preset: %v", err)
	}
	doc, _ := approveJSONRun(t, a)
	if !doc.Pending || doc.Accounts == nil || len(doc.Accounts.Pending) != 1 || doc.Accounts.Pending[0].Account != "work" {
		t.Fatal(doc.Accounts)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code == 0 || err == nil || !strings.Contains(err.Error(), useAccountsFlag) {
		t.Fatalf("old client: %d %v", code, err)
	}
	put(file, "lead:\n  agent: [claude, codex@other]\n")
	if code, _, err := approveYes(t, a, doc.Digest, useAccountsFlag); code == 0 || err == nil {
		t.Fatal("stale approval accepted")
	}
	var text strings.Builder
	code, err := approveAccountRequests(t.Context(), &text, a.cfg, repo, func(string) bool { return false })
	if code != 1 || err != nil || !strings.Contains(text.String(), "preset team  codex@other") {
		t.Fatalf("decline: %d %v %s", code, err, text.String())
	}
	doc, _ = approveJSONRun(t, a)
	if code, _, err := approveYes(t, a, doc.Digest, useAccountsFlag); err != nil || code != 0 {
		t.Fatalf("approve: %d %v", code, err)
	}
	put(file, "lead:\n  agent: [claude:opus, codex@other]\n")
	if _, err := a.loadRunPreset(loopCommand, "team"); err != nil {
		t.Fatal(err)
	}
	if again, _ := approveJSONRun(t, a); again.Pending {
		t.Fatal("model-only edit asked again")
	}
	put("loop.yaml", "work:\n  agent: [team]\nsignoff:\n  agent: [claude@reviewer]\n")
	if _, _, _, err := a.resolveWorkAgent([]string{"team"}); err == nil || !strings.Contains(err.Error(), "loop work") {
		t.Fatalf("unapproved loop: %v", err)
	}
	lc, err := loopcfg.Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.CheckReviewLadders(a.cfg, repo, lc); err == nil || !strings.Contains(err.Error(), "signoff") {
		t.Fatalf("reviewer: %v", err)
	}
	doc, _ = approveJSONRun(t, a)
	if doc.Accounts == nil || len(doc.Accounts.Pending) != 2 {
		t.Fatalf("new stage requests: %+v", doc.Accounts)
	}
	if code, _, err := approveYes(t, a, doc.Digest, useAccountsFlag); code != 0 || err != nil {
		t.Fatal(err)
	}
	if err := loop.CheckReviewLadders(a.cfg, repo, lc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.resolveWorkAgent([]string{"team"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.resolveWorkAgent([]string{"codex"}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectAccountFallbackAndEditorNotice(t *testing.T) {
	t.Setenv("COOP_PRESETS_DIR", t.TempDir())
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	dir := filepath.Join(repo, ".agent", "presets", "team")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(lead string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: "+lead+"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	notice := func(command string) {
		t.Helper()
		_, skipped := a.acpPresetNames(repo)
		for _, problem := range editorStartProblems(a.cfg, skipped, time.Now()) {
			if strings.Contains(problem.Title, "team") && problem.Command == command {
				return
			}
		}
		t.Fatalf("missing remedy %q: %v", command, skipped)
	}
	write("codex@elsewhere")
	notice("coop login codex@elsewhere")
	if r, err := reviewAccountRequests(a.cfg, repo); err != nil || r != nil {
		t.Fatalf("asked for an absent account: %+v %v", r, err)
	}
	lead, _, rungs, err := a.resolveWorkAgent([]string{"team", "claude"})
	if err != nil || lead != "claude" || len(rungs) != 1 || rungs[0].String() != "claude" {
		t.Fatalf("fallback: %s %v %v", lead, rungs, err)
	}
	write("[codex@elsewhere, claude]")
	single, found, err := a.presetNamed("team")
	if err != nil || !found {
		t.Fatalf("preset discovery: %t %v", found, err)
	}
	if code, err := a.launchPreset(single, nil); code != 2 || err == nil || !strings.Contains(err.Error(), "coop login") {
		t.Fatalf("single launch substituted another account: %d %v", code, err)
	}
	p, err := a.loadRunPreset(loopCommand, "team")
	if err != nil {
		t.Fatal(err)
	}
	signInCred(t, a.cfg, "codex", "elsewhere")
	if len(p.LeadTargets) != 1 || p.Lead().Provider != "claude" {
		t.Fatalf("missing pin survived into rotation: %+v", p.LeadTargets)
	}
	notice("coop approve")
	if _, err := a.loadRunPreset(loopCommand, "team"); err == nil {
		t.Fatal("signing in granted the project access")
	}
	write("[claude, codex@elsewhere]")
	single, _, err = a.presetNamed("team")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.applyPinnedPreset(single, "claude"); err != nil {
		t.Fatalf("unused fallback interrupted single run: %v", err)
	}
	if err := os.MkdirAll(a.cfg.GlobalPresetsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(a.cfg.GlobalPresetsDir(), "team")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.loadRunPreset(loopCommand, "team"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.resolveWorkAgent([]string{"team"}); err == nil || !strings.Contains(err.Error(), "loop work") {
		t.Fatalf("project did not ask when selecting a global preset: %v", err)
	}
}

func TestTrialProjectAccountsCarryOnlyTheCheckedPreset(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	signInCred(t, a.cfg, "codex", "work")
	signInCred(t, a.cfg, "codex", "other")
	writePresetFile(t, a.cfg.RepoOverride, "team", "lead: {agent: codex@work}\n")
	approveTestProjectAccounts(t, a.cfg, repo)
	p, err := a.loadRunPreset("coop eval run", "team")
	if err != nil {
		t.Fatal(err)
	}
	pins := box.ProjectAccounts(a.cfg, "preset team", p.LeadTargets)
	workspace := t.TempDir()
	a.cfg.RepoOverride = workspace
	writePresetFile(t, workspace, "team", "lead: {agent: codex@work}\n")
	retire, err := box.TrialProjectAccounts(a.cfg, workspace, pins)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.loadRunPreset(loopCommand, "team"); err != nil {
		t.Fatal(err)
	}
	writePresetFile(t, workspace, "team", "lead: {agent: codex@other}\n")
	if _, err := a.loadRunPreset(loopCommand, "team"); err == nil {
		t.Fatal("trial granted a different account")
	}
	if err := retire(); err != nil {
		t.Fatal(err)
	}
	writePresetFile(t, workspace, "team", "lead: {agent: codex@work}\n")
	if _, err := a.loadRunPreset(loopCommand, "team"); err == nil {
		t.Fatal("trial retained its approval")
	}
}

func TestTerminalPresetRequiresApprovalInTheSelectedProject(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	signInCred(t, a.cfg, "codex", "work")
	writePresetFile(t, repo, "team", "lead: {agent: [codex@work, claude]}\n")
	p, ok, err := a.presetNamed("team")
	if err != nil || !ok {
		t.Fatalf("preset discovery: %v, %v", ok, err)
	}
	before := a.cfg.ActiveProfile("codex")
	for _, step := range []struct{ root, reason string }{
		{repo, "coop approve"},
		{t.TempDir(), "preset location changed"},
	} {
		a.cfg.RepoOverride = step.root
		if _, err := a.launchPreset(p, nil); err == nil || !strings.Contains(err.Error(), step.reason) {
			t.Fatalf("expected %q, got %v", step.reason, err)
		}
		if a.preset != nil || a.cfg.ActiveProfile("codex") != before {
			t.Fatal("refused preset changed the selected account")
		}
	}
	a.cfg.RepoOverride = repo
	approveTestProjectAccounts(t, a.cfg, repo)
	if err := a.applyPinnedPreset(p, "codex"); err != nil || a.cfg.ActiveProfile("codex") != "work" {
		t.Fatalf("approved account was not selected: %v", err)
	}
}
