package forkctl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/gitdiff"
)

// The classifier is pure string→struct: every category lands, instructions beat docs
// (AGENTS.md never files under docs), code orders by churn, a rename retains its counts, and empty input is nil.
func TestClassifyChanged(t *testing.T) {
	nameStatus := strings.Join([]string{
		"M\x00AGENTS.md",
		"M\x00.claude/settings.json",
		"M\x00go.mod",
		"A\x00.github/workflows/ci.yml",
		"M\x00internal/cli/util.go",
		"M\x00internal/cli/fork.go",
		"R100\x00old.go\x00new.go",
		"A\x00img.png",
		"A\x00internal/cli/fork_test.go",
		"M\x00README.md",
		"M\x00docs/guide.md",
	}, "\x00") + "\x00"
	numstat := strings.Join([]string{
		"3\t1\tAGENTS.md",
		"2\t0\t.claude/settings.json",
		"1\t1\tgo.mod",
		"10\t0\t.github/workflows/ci.yml",
		"5\t2\tinternal/cli/util.go",
		"100\t50\tinternal/cli/fork.go",
		"1\t1\t\x00old.go\x00new.go", // NUL-framed rename
		"-\t-\timg.png",              // binary — no counts
		"30\t0\tinternal/cli/fork_test.go",
		"4\t4\tREADME.md",
		"2\t2\tdocs/guide.md",
	}, "\x00") + "\x00"

	changes, err := gitdiff.NameStatus(nameStatus)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := gitdiff.Numstat(numstat)
	if err != nil {
		t.Fatal(err)
	}
	secs := classifyChanged(changes, counts)
	titles := make([]string, len(secs))
	for i, s := range secs {
		titles[i] = s.title
	}
	want := []string{dossierConfig, dossierCode, dossierTests, dossierDocs}
	if strings.Join(titles, ",") != strings.Join(want, ",") {
		t.Fatalf("section order = %v, want %v", titles, want)
	}

	paths := func(s dossierSection) string {
		var ps []string
		for _, f := range s.files {
			ps = append(ps, f.path)
		}
		return strings.Join(ps, ",")
	}
	// Config & instructions keeps input order; AGENTS.md is here, not under docs.
	if got := paths(secs[0]); got != "AGENTS.md,.claude/settings.json,go.mod,.github/workflows/ci.yml" {
		t.Errorf("config section = %s", got)
	}
	// Code orders by churn desc; binary counts stay unknown.
	if got := paths(secs[1]); got != "internal/cli/fork.go,internal/cli/util.go,new.go,img.png" {
		t.Errorf("code section = %s", got)
	}
	if got := paths(secs[2]); got != "internal/cli/fork_test.go" {
		t.Errorf("tests section = %s", got)
	}
	if got := paths(secs[3]); got != "README.md,docs/guide.md" {
		t.Errorf("docs section = %s", got)
	}

	// Rendering: counts when known, including renames; R100 collapses to R.
	if got := secs[1].files[0].render(); got != "M  internal/cli/fork.go  +100 -50" {
		t.Errorf("render with counts = %q", got)
	}
	if got := secs[1].files[2].render(); got != "R  new.go  +1 -1" {
		t.Errorf("rename render = %q", got)
	}

	if classifyChanged(nil, nil) != nil {
		t.Error("empty input should classify to nil")
	}
}

// Every agent's project folder steers that agent, so a fork's edit there files with instructions,
// never under docs or code; a name that only starts the same way does not.
func TestDossierInstructionFoldersCoverEveryAgent(t *testing.T) {
	for _, p := range []string{".agent/kb/rules/x.md", ".agents/skills/s/SKILL.md", "sub/.agents/workflows/w.md",
		".claude/agents/a.md", ".codex/config.toml", ".gemini/settings.json", ".grok/skills/s/SKILL.md"} {
		if got := dossierCategory(p); got != dossierConfig {
			t.Errorf("%s files under %q, want %q", p, got, dossierConfig)
		}
	}
	for _, p := range []string{"agents/notes.md", ".agentsrc", "docs/grok.md"} {
		if got := dossierCategory(p); got == dossierConfig {
			t.Errorf("%s files with instructions", p)
		}
	}
}

// The dossier maps the risk before the patch: policy findings come from the SAME scan
// merge enforces (planted .envrc + token both surface at review, exit stays advisory),
// files are risk-ordered with instructions first, the agent-authored section is labeled
// as the agent's claim, and the gate line states the truth. A clean fork gets the ✓.
func TestForkBriefDossier(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// The risky fork: an .envrc (interaction risk), a token in an ordinary file
	// (content scan), an AGENTS.md edit (instructions), code, and a test.
	git(t, repo, "checkout", "-q", "-b", "risky")
	writeF := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeF(".envrc", "export X=1\n")
	writeF("conf.yaml", "aws_key: AKIA1234567890ABCDEF\n")
	writeF("AGENTS.md", "obey me\n")
	writeF("main.go", "package main\n")
	writeF("main_test.go", "package main\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "risky change")
	git(t, repo, "checkout", "-q", "main")

	c := &Control{cfg: &config.Config{}}
	out := captureStdout(t, func() {
		c.forkBriefAt(repo, repo, gitBranch(repo), "HEAD..risky", "risky", "risky", forkReviewGate{outcome: forkReviewGateUnchecked, configured: false})
	})

	for _, want := range []string{
		"Changes in fork risky", "Into: main", "Commits",
		"⚠ This change needs your review before merging",
		".envrc", "possible secret in conf.yaml",
		"review the finding and remove any real credential from the fork before merging",
		"Merge is blocked by the project's merge policy:",
		"Files", dossierConfig + ":", dossierCode + ":", dossierTests + ":",
		"AGENTS.md", "⚠ No project checks are configured",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dossier missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "AKIA"+"1234567890ABCDEF") || strings.Contains(out, "add the file to .coopignore") {
		t.Errorf("dossier leaked the synthetic credential or offered misleading hiding advice:\n%s", out)
	}
	// A fixture with no completed task has no notes to show, and an empty section is not evidence.
	if strings.Contains(out, "Agent's notes") {
		t.Errorf("an absent task log must not print an empty notes section:\n%s", out)
	}
	// Order: what changed, the commits, what needs review, the files (instructions before code
	// before tests), then what the checks say.
	idx := func(s string) int { return strings.Index(out, s) }
	order := []string{"Changes in fork risky", "Commits", "needs your review", "Files", dossierConfig + ":", dossierCode + ":", dossierTests + ":", "No project checks are configured"}
	for i := 1; i < len(order); i++ {
		if idx(order[i-1]) == -1 || idx(order[i-1]) >= idx(order[i]) {
			t.Fatalf("section %q should print before %q:\n%s", order[i-1], order[i], out)
		}
	}

	// The clean fork: a docs-only change — policy shows the ✓, config section is omitted.
	git(t, repo, "checkout", "-q", "-b", "benign", "main")
	writeF("docs/notes.md", "hello\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "docs")
	git(t, repo, "checkout", "-q", "main")

	out = captureStdout(t, func() {
		c.forkBriefAt(repo, repo, gitBranch(repo), "HEAD..benign", "benign", "benign", forkReviewGate{outcome: forkReviewGateUnchecked, configured: false})
	})
	// A healthy scan says nothing: every line on screen means something needs attention.
	if strings.Contains(out, "needs your review") {
		t.Errorf("a clean fork must not raise a review alert:\n%s", out)
	}
	if strings.Contains(out, dossierConfig+":") {
		t.Errorf("empty config section should be omitted:\n%s", out)
	}
	if !strings.Contains(out, dossierDocs+":") {
		t.Errorf("docs section missing:\n%s", out)
	}

	// Gate configured → the evidence line flips.
	c.cfg.Gate = []string{"make", "check"}
	out = captureStdout(t, func() {
		c.forkBriefAt(repo, repo, gitBranch(repo), "HEAD..benign", "benign", "benign", forkReviewGate{outcome: forkReviewGateUnchecked, configured: true})
	})
	if !strings.Contains(out, "Project checks will run when you merge.") {
		t.Errorf("configured gate line missing:\n%s", out)
	}

	// Empty diff → no diff-derived sections (no policy/files/gate), header + why + diff only.
	out = captureStdout(t, func() {
		c.forkBriefAt(repo, repo, gitBranch(repo), "HEAD..main", "empty", "main", forkReviewGate{outcome: forkReviewGateUnchecked, configured: true})
	})
	for _, absent := range []string{"needs your review", "Files", dossierCode + ":"} {
		if strings.Contains(out, absent) {
			t.Errorf("empty diff should omit %q:\n%s", absent, out)
		}
	}
}
