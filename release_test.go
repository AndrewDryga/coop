package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"go.yaml.in/yaml/v3"
)

type releaseWorkflow struct {
	Env         map[string]string `yaml:"env"`
	On          map[string]any    `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		Uses        string `yaml:"uses"`
		Needs       any    `yaml:"needs"`
		Name        string `yaml:"name"`
		If          string `yaml:"if"`
		Timeout     int    `yaml:"timeout-minutes"`
		Concurrency any    `yaml:"concurrency"`
		Environment any    `yaml:"environment"` // a name, or a map with a name and a url
		Strategy    struct {
			FailFast    *bool               `yaml:"fail-fast"`
			MaxParallel int                 `yaml:"max-parallel"`
			Matrix      map[string][]string `yaml:"matrix"`
		} `yaml:"strategy"`
		ContinueOnError any               `yaml:"continue-on-error"`
		Secrets         any               `yaml:"secrets"`
		Env             map[string]string `yaml:"env"`
		Permissions     map[string]string `yaml:"permissions"`
		Steps           []releaseStep     `yaml:"steps"`
	} `yaml:"jobs"`
}

type releaseStep struct {
	Shell           string            `yaml:"shell"`
	Name            string            `yaml:"name"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	With            map[string]string `yaml:"with"`
	Env             map[string]string `yaml:"env"`
}

// buildReleaseNotes compiles the release workflow's preflight command, tools/releasenotes.
func buildReleaseNotes(t *testing.T) string {
	t.Helper()
	// Go's test cache cannot observe the sources the go build child reads, so read them here.
	sources, err := filepath.Glob("tools/releasenotes/*.go")
	if err != nil || len(sources) == 0 {
		t.Fatalf("tools/releasenotes has no Go sources: %v", err)
	}
	for _, source := range sources {
		if _, err := os.ReadFile(source); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(t.TempDir(), "releasenotes")
	if out, err := exec.Command("go", "build", "-o", tool, "./tools/releasenotes").CombinedOutput(); err != nil {
		t.Fatalf("build tools/releasenotes: %v\n%s", err, out)
	}
	return tool
}

func runReleaseNotes(tool, repo, command, tag string, env ...string) (string, string, error) {
	cmd := exec.Command(tool, command, tag)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_CONFIG_COUNT=0", "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestReleaseNotesPreflight(t *testing.T) {
	tool := buildReleaseNotes(t)
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "fixture")
	for _, tag := range []string{"v1.2.3", "v1.2.3-rc.1+build.007", "v0.0.0", "v1.2.3-0"} {
		git("tag", tag)
	}
	for _, tc := range []struct {
		name, tag, text, want string
		multi                 bool // valid as a changelog, refused as the one-section summary
	}{
		{name: "normal", text: "# Changelog\n\n## 1.2.3\n\n- Fixed it.\n\n## 1.2.2\n- Old.\n", want: "- Fixed it.\n", multi: true},
		{name: "H2 subheading", text: "## 1.2.3\nIntro.\n## Highlights\n- Point.\n", want: "Intro.\n", multi: true},
		{name: "prerelease build", tag: "v1.2.3-rc.1+build.007", text: "## 1.2.3-rc.1+build.007\nPreview.\n", want: "Preview.\n"},
		{name: "zero", tag: "v0.0.0", text: "## 0.0.0\nFirst.\n", want: "First.\n"},
		{name: "numeric prerelease zero", tag: "v1.2.3-0", text: "## 1.2.3-0\nFirst.\n", want: "First.\n"},
		{name: "CRLF Unicode", text: "## 1.2.3\r\n\r\n- 修正: café.\r\n", want: "- 修正: café.\n"},
		{name: "indented ATX", text: "   ## 1.2.3 ###\n### Fixed\n- Result.\n", want: "### Fixed\n- Result.\n"},
		{name: "comments", text: "<!--\n## Unreleased\n-->\n## 1.2.3\n<!-- private\n## hidden\n-->\n- A <!-- hidden --> B.\n", want: "- A  B.\n"},
		{name: "inline code", text: "## 1.2.3\nUse `<!-- literal -->`, `` `<!-- example -->` ``.\n", want: "Use `<!-- literal -->`, `` `<!-- example -->` ``.\n"},
		{name: "multiline inline code", text: "## 1.2.3\nUse `<!--\nliteral -->`.\n", want: "Use `<!--\nliteral -->`.\n"},
		{name: "multiline long inline code", text: "## 1.2.3\nUse `` `<!--\nliteral -->` `` <!-- remove -->.\n", want: "Use `` `<!--\nliteral -->` `` .\n"},
		{name: "unmatched span before H2", text: "## 1.2.3\nLiteral `.\n## 1.2.2\nOlder `.\n", want: "Literal `.\n", multi: true},
		{name: "span cannot cross H3", text: "## 1.2.3\nLiteral ` <!-- remove -->.\n### Example\nOther `.\n", want: "Literal ` .\n### Example\nOther `.\n"},
		{name: "span cannot cross blank", text: "## 1.2.3\nLiteral ` <!-- remove -->.\n\nOther `.\n", want: "Literal ` .\n\nOther `.\n"},
		{name: "span cannot cross fence", text: "## 1.2.3\nLiteral ` <!-- remove -->.\n~~~\nOther `.\n~~~\n", want: "Literal ` .\n~~~\nOther `.\n~~~\n"},
		{name: "escaped backticks", text: "## 1.2.3\nUse \\` <!-- hidden --> \\`.\n", want: "Use \\`  \\`.\n"},
		{name: "list and thematic break", text: "## 1.2.3\n- Fixed it.\n---\n", want: "- Fixed it.\n---\n"},
		{name: "Unicode within line", text: "## 1.2.3\n- A\u2028B\u0085C\vD.\n", want: "- A\u2028B\u0085C\vD.\n"},
		{name: "fenced heading", text: "## 1.2.3\n```md\n## example\n<!-- literal -->\n```\n## old\nIgnored.\n", want: "```md\n## example\n<!-- literal -->\n```\n", multi: true},
		{name: "fenced HTML", text: "## 1.2.3\n```html\n<pre>\n## example\n</pre>\n```\n", want: "```html\n<pre>\n## example\n</pre>\n```\n"},
		{name: "inline HTML", text: "## 1.2.3\nUse <code>example</code>.\n", want: "Use <code>example</code>.\n"},
		{name: "autolink", text: "## 1.2.3\n<https://example.invalid/>\n", want: "<https://example.invalid/>\n"},
		{name: "indented fenced notes", text: "## 1.2.3\n \n   ```md\n   literal\n   ```\n \n", want: "   ```md\n   literal\n   ```\n"},
		{name: "long fence", text: "## 1.2.3\n````\n```\n## example\n`````\n", want: "````\n```\n## example\n`````\n"},
		{name: "tilde fence", text: "## 1.2.3\n~~~text\n```\n## example\n~~~~\n", want: "~~~text\n```\n## example\n~~~~\n"},
		{name: "unreleased", text: "## Unreleased\nChanges.\n## 1.2.3\nOlder.\n"},
		{name: "wrong version", text: "## 1.2.4\nChanges.\n## 1.2.3\nOlder.\n"},
		{name: "missing heading", text: "# Changelog\nChanges.\n"},
		{name: "comment-made heading", text: "<!-- hidden -->## 1.2.3\nChanges.\n"},
		{name: "comment-closure heading", text: "<!-- hidden\n-->## 1.2.3\nChanges.\n"},
		{name: "HTML pre heading", text: "<pre>\n## 1.2.3\nExample only.\n</pre>\n"},
		{name: "HTML script heading", text: "<script>\n## 1.2.3\nExample only.\n</script>\n"},
		{name: "HTML div heading", text: "<div>\n## 1.2.3\nExample only.\n</div>\n"},
		{name: "HTML custom heading", text: "<release-notes>\n## 1.2.3\nExample only.\n</release-notes>\n"},
		{name: "HTML CDATA heading", text: "<![CDATA[\n## 1.2.3\nExample only.\n]]>\n"},
		{name: "HTML processing instruction heading", text: "<?--\n## 1.2.3\nExample only.\n?>\n"},
		{name: "Unicode-made heading", text: "prefix\u2028## 1.2.3\nChanges.\n"},
		{name: "NEL-made heading", text: "prefix\u0085## 1.2.3\nChanges.\n"},
		{name: "VT-made heading", text: "prefix\v## 1.2.3\nChanges.\n"},
		{name: "prefixed heading", text: "## v1.2.3\nChanges.\n"},
		{name: "heading date", text: "## 1.2.3 - 2026-09-05\nChanges.\n"},
		{name: "empty", text: "## 1.2.3\n\n## 1.2.2\nOlder.\n"},
		{name: "Unicode whitespace only", text: "## 1.2.3\n\u00a0\u2003\n"},
		{name: "comment only", text: "## 1.2.3\n<!-- invisible\nbut nonempty\n-->\n"},
		{name: "comment-only bullet", text: "## 1.2.3\n- <!-- TODO -->\n"},
		{name: "empty numbered item", text: "## 1.2.3\n1. <!-- TODO -->\n"},
		{name: "empty quote and task item", text: "## 1.2.3\n> - [ ] <!-- TODO -->\n"},
		{name: "quoted heading only", text: "## 1.2.3\n> ### Changes\n"},
		{name: "quoted separator only", text: "## 1.2.3\n> ---\n"},
		{name: "nested quoted separator only", text: "## 1.2.3\n> > ___\n"},
		{name: "link definition only", text: "## 1.2.3\n[reference]: https://example.invalid/\n"},
		{name: "headings only", text: "## 1.2.3\n### Changes\n"},
		{name: "empty code only", text: "## 1.2.3\n```go\n\n```\n"},
		{name: "separators only", text: "## 1.2.3\n\n---\n\n***\n"},
		{name: "Setext first", text: "Unreleased\n----------\nChanges.\n## 1.2.3\nOlder.\n"},
		{name: "Setext selected", text: "## 1.2.3\nChanges.\n\n1.2.2\n-----\nOlder.\n"},
		{name: "unclosed comment", text: "## 1.2.3\nChanges.\n<!--\n## 1.2.2\nOlder.\n"},
		{name: "unclosed fence", text: "## 1.2.3\nChanges.\n```\n## 1.2.2\nOlder.\n"},
		{name: "wrong closer", text: "## 1.2.3\n~~~\nChanges.\n```\n"},
		{name: "short closer", text: "## 1.2.3\n````\nChanges.\n```\n"},
		{name: "no v", tag: "1.2.3", text: "## 1.2.3\nChanges.\n"},
		{name: "missing patch", tag: "v1.2", text: "## 1.2\nChanges.\n"},
		{name: "leading major zero", tag: "v01.2.3", text: "## 01.2.3\nChanges.\n"},
		{name: "leading minor zero", tag: "v1.02.3", text: "## 1.02.3\nChanges.\n"},
		{name: "leading patch zero", tag: "v1.2.03", text: "## 1.2.03\nChanges.\n"},
		{name: "leading prerelease zero", tag: "v1.2.3-01", text: "## 1.2.3-01\nChanges.\n"},
		{name: "empty prerelease", tag: "v1.2.3-", text: "## 1.2.3-\nChanges.\n"},
		{name: "empty build", tag: "v1.2.3+", text: "## 1.2.3+\nChanges.\n"},
		{name: "empty identifier", tag: "v1.2.3-rc..1", text: "## 1.2.3-rc..1\nChanges.\n"},
		{name: "shell metacharacters", tag: "v1.2.3;touch injected", text: "## 1.2.3;touch injected\nChanges.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tag := tc.tag
			if tag == "" {
				tag = "v1.2.3"
			}
			// Each text is tried as the changelog beside a valid summary, and as the summary
			// beside a valid changelog: the summary is what publishes, and both must parse.
			valid := "## " + strings.TrimPrefix(tag, "v") + "\n"
			summaryWant := tc.want
			if tc.multi {
				summaryWant = ""
			}
			for _, files := range []struct{ changelog, summary, want, refuser string }{
				{tc.text, valid + "Summary.\n", "Summary.\n", "CHANGELOG.md"},
				{valid + "- Change.\n", tc.text, summaryWant, ".github/release-notes.md"},
			} {
				writeReleaseFiles(t, repo, files.changelog, files.summary)
				out, diagnostic, err := runReleaseNotes(tool, repo, "notes", tag)
				if tc.want != "" && files.want != "" {
					if err != nil || diagnostic != "" || out != files.want {
						t.Fatalf("out=%q stderr=%q err=%v; want %q", out, diagnostic, err, files.want)
					}
				} else if err == nil || out != "" || !strings.Contains(diagnostic, "refusing to publish") {
					t.Fatalf("must refuse without partial notes: out=%q stderr=%q err=%v", out, diagnostic, err)
				} else if tc.tag == "" && !strings.Contains(diagnostic, files.refuser+":") {
					t.Fatalf("the refusal must name %s: stderr=%q", files.refuser, diagnostic)
				}
			}
		})
	}
	t.Run("missing summary", func(t *testing.T) {
		writeReleaseFiles(t, repo, "## 1.2.3\n- Change.\n", "")
		if err := os.Remove(filepath.Join(repo, ".github", "release-notes.md")); err != nil {
			t.Fatal(err)
		}
		out, diagnostic, err := runReleaseNotes(tool, repo, "notes", "v1.2.3")
		if err == nil || out != "" || !strings.Contains(diagnostic, "release-notes.md") {
			t.Fatalf("must refuse without a summary: out=%q stderr=%q err=%v", out, diagnostic, err)
		}
	})
}

// writeReleaseFiles writes the two files the release preflight reads.
func writeReleaseFiles(t *testing.T, repo, changelog, summary string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, ".github"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"CHANGELOG.md": changelog, ".github/release-notes.md": summary} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReleaseRemoteLookupFailsClosed(t *testing.T) {
	tool := buildReleaseNotes(t)
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "fixture")
	git("tag", "v1.2.3")
	oid, err := os.ReadFile(filepath.Join(repo, ".git", "refs", "tags", "v1.2.3"))
	if err != nil {
		t.Fatal(err)
	}
	refLine := strings.TrimSpace(string(oid)) + "\trefs/tags/v1.2.3"
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := `#!/bin/sh
for arg in "$@"; do
if [ "$arg" = ls-remote ]; then
  printf '%s\n' "$COOP_TEST_REMOTE_OUTPUT"
  exit "$COOP_TEST_REMOTE_STATUS"
fi
done
exec "$COOP_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, output, status string
		ok                   bool
	}{
		{"valid control", refLine, "0", true},
		{"empty success", "", "0", false},
		{"transport failure with plausible output", refLine, "1", false},
		{"duplicate ref", refLine + "\n" + refLine, "0", false},
		{"unexpected ref", refLine + "\n" + strings.ReplaceAll(refLine, "v1.2.3", "v1.2.4"), "0", false},
		{"invalid object", "not-an-oid\trefs/tags/v1.2.3", "0", false},
		{"malformed delimiter", strings.ReplaceAll(refLine, "\t", " "), "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, diagnostic, err := runReleaseNotes(tool, repo, "verify-remote", "v1.2.3",
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"COOP_TEST_REAL_GIT="+realGit, "COOP_TEST_REMOTE_OUTPUT="+tc.output,
				"COOP_TEST_REMOTE_STATUS="+tc.status, "RELEASE_REMOTE_URL=https://example.invalid/release.git")
			if out != "" || (tc.ok && (err != nil || diagnostic != "")) ||
				(!tc.ok && (err == nil || !strings.Contains(diagnostic, "refusing to publish"))) {
				t.Fatalf("ok=%v out=%q stderr=%q err=%v", tc.ok, out, diagnostic, err)
			}
		})
	}
}

func TestReleaseRemoteIgnoresCheckoutConfig(t *testing.T) {
	tool := buildReleaseNotes(t)
	repo, git := gitrepo.New(t)
	remote, _ := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "fixture")
	git("tag", "v1.2.3")
	git("push", remote, "refs/tags/v1.2.3")
	marker := filepath.Join(t.TempDir(), "transport-ran")
	helper := filepath.Join(t.TempDir(), "hostile-ssh")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nprintf ran > \""+marker+"\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	git("config", "remote.origin.url", "ssh://untrusted.invalid/release.git")
	git("config", "core.sshCommand", helper)
	git("config", "url.ssh://untrusted.invalid/rewritten.insteadOf", remote)
	out, diagnostic, err := runReleaseNotes(tool, repo, "verify-remote", "v1.2.3", "RELEASE_REMOTE_URL="+remote)
	if err != nil || out != "" || diagnostic != "" {
		t.Fatalf("explicit remote: %q %q %v", out, diagnostic, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkout transport used: %v", err)
	}
	_, diagnostic, err = runReleaseNotes(tool, repo, "verify-remote", "v1.2.3", "RELEASE_REMOTE_URL=")
	if err == nil || !strings.Contains(diagnostic, "requires RELEASE_REMOTE_URL") {
		t.Fatalf("missing remote authority: %q %v", diagnostic, err)
	}
}

func TestReleaseTagIdentity(t *testing.T) {
	tool := buildReleaseNotes(t)
	for _, annotated := range []bool{false, true} {
		name := "lightweight"
		if annotated {
			name = "annotated"
		}
		t.Run(name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			remote, remoteGit := gitrepo.New(t)
			git("commit", "--allow-empty", "-qm", "fixture")
			if annotated {
				git("tag", "-a", "v1.2.3", "-m", "release")
			} else {
				git("tag", "v1.2.3")
			}
			git("remote", "add", "origin", remote)
			git("push", "origin", "refs/tags/v1.2.3") // only a hermetic filesystem remote
			writeReleaseFiles(t, repo, "## 1.2.3\nChanges.\n", "## 1.2.3\nSummary.\n")
			check := func(command string, success bool) {
				t.Helper()
				out, diagnostic, err := runReleaseNotes(tool, repo, command, "v1.2.3", "RELEASE_REMOTE_URL="+remote)
				if success {
					if err != nil || diagnostic != "" || (command == "verify-remote" && out != "") {
						t.Fatalf("%s: out=%q stderr=%q err=%v", command, out, diagnostic, err)
					}
				} else if err == nil || out != "" || !strings.Contains(diagnostic, "refusing to publish") {
					t.Fatalf("%s must refuse with no stdout: out=%q stderr=%q err=%v", command, out, diagnostic, err)
				}
			}
			check("notes", true)
			check("verify-remote", true)
			if annotated {
				remoteGit("tag", "-fa", "v1.2.3", "v1.2.3^{commit}", "-m", "replacement annotation")
				check("verify-remote", false)
			}
			remoteGit("tag", "-d", "v1.2.3")
			check("verify-remote", false)
			remoteGit("commit", "--allow-empty", "-qm", "different commit")
			remoteGit("tag", "v1.2.3")
			check("verify-remote", false)
			remote = filepath.Join(t.TempDir(), "absent")
			check("verify-remote", false)
			git("commit", "--allow-empty", "-qm", "HEAD changed")
			check("notes", false)
			check("verify-remote", false)
			git("tag", "-d", "v1.2.3")
			check("notes", false)
		})
	}
}

func TestReleaseModuleHygiene(t *testing.T) {
	data, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "\nCI_OWNERS := check-static ") || !strings.Contains(text, "\nfull-gate: trim-gate-cache check-static\n") ||
		!strings.Contains(text, "\ncheck-static: mod-check gateway-sources-check ") {
		t.Error("canonical union must begin with static module/freshness checks before behavioral owners")
	}
	if !strings.Contains(text, "\nmod-check: ## Verify module metadata is tidy without changing qualified sources\n\t@go mod tidy -diff\n") {
		t.Error("module check must refuse drift without rewriting qualified sources")
	}
	if !strings.Contains(text, "\n.PHONY: mod-check\n") {
		t.Error("a same-named file must not skip module hygiene")
	}
	if !strings.Contains(text, "\t@go test ./internal/gatewayimage -run '^TestEmbeddedGatewaySourcesExactlyMatchCheckout$$' -count=1\n") ||
		!strings.Contains(text, "\n.PHONY: gateway-sources-check\n") {
		t.Error("canonical gate must verify embedded source freshness without regenerating during qualification")
	}
}

// No Makefile target names a file it builds, so a same-named file in the checkout must never
// make one look up to date and skip it.
func TestMakefileTargetsArePhony(t *testing.T) {
	data, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	phony := map[string]bool{}
	var targets []string
	for _, line := range strings.Split(string(data), "\n") {
		if names, ok := strings.CutPrefix(line, ".PHONY:"); ok {
			for _, name := range strings.Fields(names) {
				phony[name] = true
			}
			continue
		}
		if m := regexp.MustCompile(`^([a-z][a-z0-9-]*):([^=]|$)`).FindStringSubmatch(line); m != nil {
			targets = append(targets, m[1])
		}
	}
	if len(targets) == 0 {
		t.Fatal("found no Makefile targets")
	}
	for _, target := range targets {
		if !phony[target] {
			t.Errorf("Makefile target %q is missing from .PHONY", target)
		}
	}
}

const (
	ciCacheRestore = "restore this owner's Go modules and compiled objects"
	ciCacheSave    = "save this owner's Go modules and compiled objects"
	// Only reviewed Go inputs and the owner or job name the cache; the commit makes each main push's
	// objects the newest, and the prefix lets every later run start from them.
	ciCacheKey    = "go-${{ runner.os }}-${{ matrix.target || github.job }}-${{ hashFiles('go.mod', 'go.sum', 'tools/staticcheck.mod', 'tools/staticcheck.sum') }}-"
	ciCachePaths  = "~/go/pkg/mod\n~/.cache/go-build\n"
	ciCachePinned = "@55cc8345863c7cc4c66a329aec7e433d2d1c52a9"
)

// makeVariable reads one `NAME := value` line of the Makefile, such as CI_OWNERS, the owners CI
// runs one per runner.
func makeVariable(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, name+" := "); ok {
			return value
		}
	}
	t.Fatalf("the Makefile must set %s", name)
	return ""
}

// TestReleaseLocalGateRunsEveryCIOwner holds what lets `make check` leave check-unit to CI: the
// gate runs every other CI owner, and the race owners run check-unit's tests only while no Go file
// builds differently under the race detector. check-unit's minimal-PATH run has no local stand-in
// (on Linux -race needs cgo, and the race owners keep the full PATH); the Makefile comment on check
// says so.
func TestReleaseLocalGateRunsEveryCIOwner(t *testing.T) {
	raceConstraint := regexp.MustCompile(`(?m)^(//go:build|// \+build) .*\brace\b`)
	ci := strings.Fields(makeVariable(t, "CI_OWNERS"))
	local := append([]string{"check-static", "check-unit"}, strings.Fields(makeVariable(t, "GATE_TEST_OWNERS"))...)
	slices.Sort(ci)
	slices.Sort(local)
	if !slices.Equal(ci, local) {
		t.Errorf("CI_OWNERS %v must be check-static, check-unit and GATE_TEST_OWNERS %v", ci, local)
	}
	// The variables only matter if the check recipe runs them, rather than a list kept by hand.
	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"\t@$(GATE_SLOT) $(MAKE) --no-print-directory full-gate\n", "\nfull-gate: trim-gate-cache check-static\n", "$(addprefix gate-,$(GATE_TEST_OWNERS))"} {
		if !strings.Contains(string(makefile), step) {
			t.Errorf("make check must take a gate slot, then run check-static and every GATE_TEST_OWNERS owner: %q is gone", step)
		}
	}
	out, err := exec.Command("git", "ls-files", "-z", "*.go").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	files := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if !slices.Contains(files, "release_test.go") {
		t.Fatalf("git ls-files must list the tracked Go files, got %d entries", len(files))
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted and not yet staged: it builds nothing
		} else if err != nil {
			t.Fatal(err)
		}
		if raceConstraint.Match(data) {
			t.Errorf("%s has a race build constraint, so make check would skip tests only check-unit runs", file)
		}
	}
}

// TestReleaseLocalChecksTakeAGateSlot keeps check-local's 20-minute suites under the host's gate
// slots, as make check is: several agents' local checks at once overloaded the host until suites
// timed out. Every go test line of the scoped recipe runs through LOCAL_SLOT, the slots make check
// takes, with its temp files in a box's memory folder.
func TestReleaseLocalChecksTakeAGateSlot(t *testing.T) {
	if slot := makeVariable(t, "GATE_SLOT"); slot != `go run ./tools/gateslot -tmp `+box.GateTmpPath+` -tmp-min 4096 "$(HOME)/.cache/coop-gate/slots" env PATH="$$PATH"` {
		t.Errorf("GATE_SLOT = %q; want tools/gateslot on the slots in ~/.cache/coop-gate/slots, with -tmp %s -tmp-min 4096", slot, box.GateTmpPath)
	}
	if slot := makeVariable(t, "LOCAL_SLOT"); slot != `go run ./tools/gateslot -tmp `+box.GateTmpPath+` -tmp-min 2048 "$(HOME)/.cache/coop-gate/slots" env PATH="$$PATH"` {
		t.Errorf("LOCAL_SLOT = %q; want tools/gateslot on the same slots, with -tmp %s", slot, box.GateTmpPath)
	}
	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	_, recipe, ok := strings.Cut(string(makefile), "\ncheck-local: require-git-lfs fmt-check ")
	recipe, _, _ = strings.Cut(recipe, "\nelse ")
	tests := 0
	for _, line := range strings.Split(recipe, "\n") {
		if strings.Contains(line, "go test") || strings.Contains(line, "tools/testshard") {
			tests++
			if !strings.HasPrefix(line, "\t@$(LOCAL_SLOT) go test ") && !strings.HasPrefix(line, "\t@$(LOCAL_SLOT) go run ./tools/testshard ") {
				t.Errorf("check-local runs tests without a gate slot: %q", line)
			}
		}
	}
	if !ok || tests == 0 {
		t.Error("the Makefile's scoped check-local recipe is gone or runs no tests")
	}
}

// TestReleaseShardPatternsSplitTheirSuites keeps each shard pair worth its runner. One pattern,
// -run in one shard and -skip in the other, keeps every test in exactly one; a pattern that matched
// all of its suite or none of it would leave one shard empty and the other the whole suite.
func TestReleaseShardPatternsSplitTheirSuites(t *testing.T) {
	testFunc := regexp.MustCompile(`(?m)^func (Test\w*)\(\w+ \*testing\.T\)`)
	for _, shard := range []struct{ variable, dir, suite string }{
		{"SESSIONSVC_SHARD", "internal/sessionsvc", "Test"},
		{"PROVIDER_SHARD", "internal/cli", "TestProviderScripted"},
	} {
		pattern, err := regexp.Compile(makeVariable(t, shard.variable))
		if err != nil {
			t.Fatalf("%s: %v", shard.variable, err)
		}
		files, err := filepath.Glob(filepath.Join(shard.dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		tests, matched := 0, 0
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range testFunc.FindAllSubmatch(data, -1) {
				if name := string(m[1]); strings.HasPrefix(name, shard.suite) {
					tests++
					if pattern.MatchString(name) {
						matched++
					}
				}
			}
		}
		if matched == 0 || matched == tests {
			t.Errorf("%s matches %d of the %d %s tests in %s: each shard must run some", shard.variable, matched, tests, shard.suite, shard.dir)
		}
	}
}

// checkCICache holds a CI job, or each owner of the free matrix, to one cache of its own: restored
// in every run, saved only by a main push after its checks pass, never shared with another.
func checkCICache(t *testing.T, id string, steps []releaseStep) {
	t.Helper()
	restore, save, first, last := -1, -1, -1, -1
	for i, step := range steps {
		switch {
		case strings.HasPrefix(step.Uses, "actions/cache/restore"+ciCachePinned):
			restore = i
			if step.Name != ciCacheRestore || step.With["path"] != ciCachePaths ||
				step.With["key"] != ciCacheKey+"${{ github.sha }}" || step.With["restore-keys"] != ciCacheKey+"\n" {
				t.Errorf("%s must restore only its own cache of reviewed Go inputs", id)
			}
		case strings.HasPrefix(step.Uses, "actions/cache/save"+ciCachePinned):
			save = i
			if step.Name != ciCacheSave || step.With["path"] != ciCachePaths || step.With["key"] != ciCacheKey+"${{ github.sha }}" {
				t.Errorf("%s must save only its own cache of reviewed Go inputs", id)
			}
		case strings.HasPrefix(step.Uses, "actions/cache"):
			t.Errorf("%s uses only the pinned cache restore and save, not %s", id, step.Uses)
		case strings.Contains(step.Run, "make "):
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if restore < 0 || !(restore < first && last < save) {
		t.Errorf("%s must restore its cache before its checks and save it only after they pass", id)
	}
}

func readReleaseWorkflow(t *testing.T, path string) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var workflow releaseWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

// A hung job must not hold a runner for GitHub's six-hour default, and no checkout leaves a token
// in .git/config for later steps to read.
func TestEveryWorkflowJobIsBoundedAndCheckoutKeepsNoCredentials(t *testing.T) {
	paths, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, path := range paths {
		for id, job := range readReleaseWorkflow(t, path).Jobs {
			if job.Uses == "" && job.Timeout <= 0 {
				t.Errorf("%s job %s sets no timeout-minutes", path, id)
			}
			for _, step := range job.Steps {
				if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["persist-credentials"] != "false" {
					t.Errorf("%s job %s checks out with persisted credentials", path, id)
				}
			}
		}
	}
}

// A package list or -run pattern kept in a workflow drifts from the one a person runs, so every
// go test line belongs to a Make target.
func TestWorkflowsRunTestsThroughMake(t *testing.T) {
	paths, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, path := range paths {
		for id, job := range readReleaseWorkflow(t, path).Jobs {
			for _, step := range job.Steps {
				if strings.Contains(step.Run, "go test") {
					t.Errorf("%s %s runs go test itself; add a Make target and run that: %s", path, id, step.Run)
				}
			}
		}
	}
}

// Every lock file gets Dependabot's monthly update proposals, except the agent clients': their pins
// move together with each adapter's LockedClients, after the clients are qualified.
func TestDependabotCoversEveryLockFile(t *testing.T) {
	ecosystems := map[string]string{"go.mod": "gomod", "Cargo.lock": "cargo", "package-lock.json": "npm"}
	data, err := os.ReadFile(".github/dependabot.yml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Updates []struct {
			Ecosystem string `yaml:"package-ecosystem"`
			Directory string `yaml:"directory"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{"npm /internal/agent/locked-clients": true}
	for _, update := range config.Updates {
		covered[update.Ecosystem+" "+update.Directory] = true
	}
	out, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	locks := 0
	for _, file := range strings.Split(string(out), "\x00") {
		ecosystem, ok := ecosystems[path.Base(file)]
		if !ok {
			continue
		}
		locks++
		if key := ecosystem + " " + path.Join("/", path.Dir(file)); !covered[key] {
			t.Errorf(".github/dependabot.yml has no entry for %s: want %s", file, key)
		}
	}
	if locks < 3 {
		t.Fatalf("found %d lock files, want go.mod, Cargo.lock and package-lock.json at least", locks)
	}
}

func TestReleaseWorkflowQualification(t *testing.T) {
	ci := readReleaseWorkflow(t, ".github/workflows/ci.yml")
	release := readReleaseWorkflow(t, ".github/workflows/release.yml")
	if len(ci.Jobs) != 6 {
		t.Fatal("CI must contain exactly its free checks, aggregate, three runtime boundaries and image scanning")
	}
	if len(release.Jobs) != 6 || !reflect.DeepEqual(release.On, map[string]any{"push": map[string]any{"tags": []any{"v*"}}}) {
		t.Error("release must have only the six qualified jobs and run only on v* tag pushes")
	}
	if _, ok := ci.On["workflow_call"]; !ok {
		t.Error("canonical CI must be callable by the release workflow")
	}
	readOnly := map[string]string{"contents": "read"}
	for name, workflow := range map[string]releaseWorkflow{"ci": ci, "release": release} {
		if !reflect.DeepEqual(workflow.Permissions, readOnly) {
			t.Errorf("%s workflow must default to contents-read only", name)
		}
		for id, job := range workflow.Jobs {
			expectedIf := ""
			if name == "ci" && id == "check" {
				expectedIf = "always()"
			}
			if name == "release" && id == "cask" {
				expectedIf = "github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')"
			}
			if job.If != expectedIf || job.ContinueOnError != nil || job.Secrets != nil {
				t.Errorf("%s.%s must not skip qualification, ignore failure, or inherit secrets", name, id)
			}
			if name == "ci" && job.Permissions != nil && !reflect.DeepEqual(job.Permissions, readOnly) {
				t.Errorf("CI job %s widens permissions", id)
			}
			checkouts := 0
			for _, step := range job.Steps {
				if step.ContinueOnError != nil {
					t.Errorf("%s.%s ignores a failed step", name, id)
				}
				stepIf := ""
				if name == "ci" && id == "checks" && step.Name == "install Go analyzers at the repo's pins" {
					stepIf = "matrix.target == 'check-static'"
				}
				if name == "ci" && step.Name == ciCacheSave {
					stepIf = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
				}
				if name == "ci" && id == "image-vuln" && step.Name == "Retain image scan evidence" {
					stepIf = "always()"
				}
				if step.If != stepIf {
					t.Errorf("%s.%s unexpectedly skips a step: %s", name, id, step.If)
				}
				if strings.HasPrefix(step.Uses, "actions/checkout@") {
					checkouts++
					if step.With["ref"] != "${{ github.sha }}" || step.With["persist-credentials"] != "false" {
						t.Errorf("%s.%s checkout must use exact event SHA without persisted credentials", name, id)
					}
				}
			}
			statusOnly := name == "ci" && id == "check"
			if statusOnly {
				if checkouts != 0 || job.Uses != "" || job.Name != "check" || job.Timeout != 2 {
					t.Error("literal check aggregate must stay status-only and bounded, with no checkout")
				}
				for _, step := range job.Steps {
					if step.Uses != "" {
						t.Error("status aggregate must not use actions, caches or executable artifacts")
					}
				}
			} else if name == "release" && (id == "cask" || id == "audit-cask") {
				for _, step := range job.Steps {
					if step.Uses != "" || strings.Contains(step.Run, "${{") {
						t.Errorf("%s must use only local commands with inputs passed as data", id)
					}
				}
			} else if name == "release" && id == "publish" {
				// The publisher builds nothing: it runs one command on the release the builders drafted.
				if checkouts != 0 || len(job.Steps) != 1 || job.Steps[0].Uses != "" {
					t.Error("release.publish must only make the draft public, with no checkout or action")
				}
			} else if job.Uses == "" && checkouts != 1 {
				t.Errorf("%s.%s needs one exact checkout", name, id)
			}
		}
	}
	for _, job := range []string{"checks", "check", "doctor", "network-runtime", "review-writes", "image-vuln"} {
		if _, ok := ci.Jobs[job]; !ok {
			t.Errorf("release qualification lost CI job %s", job)
		}
	}
	aggregate := ci.Jobs["check"]
	if !reflect.DeepEqual(aggregate.Needs, []any{"checks", "doctor", "network-runtime", "review-writes", "image-vuln"}) || len(aggregate.Steps) != 1 {
		t.Fatal("required status must account for every free and runtime job")
	}
	if !reflect.DeepEqual(aggregate.Steps[0].Env, map[string]string{"RESULTS": "${{ join(needs.*.result, ' ') }}"}) {
		t.Error("aggregate must receive only its direct dependency results as data")
	}
	checks := ci.Jobs["checks"]
	owners := strings.Fields(makeVariable(t, "CI_OWNERS"))
	if checks.Needs != nil || checks.Strategy.FailFast == nil || *checks.Strategy.FailFast || checks.Strategy.MaxParallel != len(owners) ||
		!slices.Equal(checks.Strategy.Matrix["target"], owners) ||
		checks.Steps[len(checks.Steps)-2].Run != `make "${{ matrix.target }}"` {
		t.Error("free CI matrix must run exactly the Makefile's CI_OWNERS, each on an isolated runner of its own")
	}
	for _, id := range []string{"checks", "doctor", "network-runtime", "review-writes", "image-vuln"} {
		checkCICache(t, id, ci.Jobs[id].Steps)
		setups := 0
		for _, step := range ci.Jobs[id].Steps {
			if strings.HasPrefix(step.Uses, "actions/setup-go@") {
				setups++
				if step.With["cache"] != "false" || step.With["go-version-file"] != "go.mod" {
					t.Errorf("low-privilege %s must use the repo toolchain and leave caching to its own key", id)
				}
			}
		}
		if setups != 1 {
			t.Errorf("low-privilege %s needs exactly one pinned-toolchain setup", id)
		}
	}
	ciGate := release.Jobs["ci"]
	if ciGate.Uses != "./.github/workflows/ci.yml" || !reflect.DeepEqual(ciGate.Permissions, readOnly) {
		t.Error("release must reuse the same-commit CI workflow with read-only permission")
	}
	publish := release.Jobs["goreleaser"]
	if publish.Needs != "ci" {
		t.Error("publication must depend on successful exact-commit CI")
	}
	if !reflect.DeepEqual(publish.Permissions, map[string]string{
		"contents": "write", "id-token": "write", "attestations": "write",
	}) {
		t.Error("publisher permissions must remain explicitly scoped")
	}
	setup, notes, remote, publisher, setups := -1, -1, -1, -1, 0
	attest, undraft := -1, -1
	for i, step := range publish.Steps {
		if strings.HasPrefix(step.Uses, "actions/attest-build-provenance@") {
			attest = i
			if step.With["subject-path"] != "dist/coop_*.tar.gz" {
				t.Error("provenance must cover every published archive")
			}
		}
		if strings.TrimSpace(step.Run) == `gh release edit "$RELEASE_TAG" --draft=false` {
			undraft = i
			if step.Env["RELEASE_TAG"] != "${{ github.ref_name }}" || step.Env["GH_TOKEN"] != "${{ secrets.GITHUB_TOKEN }}" ||
				step.Env["GH_REPO"] != "${{ github.repository }}" {
				t.Error("the undraft step must publish the event tag's release in this repository")
			}
		}
		if strings.HasPrefix(step.Uses, "actions/setup-go@") {
			setup = i
			setups++
			if step.With["cache"] != "false" || step.With["go-version-file"] != "go.mod" {
				t.Error("privileged publisher must use the repo toolchain without the unprivileged CI cache")
			}
		}
		if strings.HasPrefix(step.Uses, "actions/cache") || strings.HasPrefix(step.Uses, "actions/download-artifact@") {
			t.Error("publisher must never consume cached or downloaded executable build artifacts")
		}
		if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["fetch-depth"] != "0" {
			t.Error("publisher needs full tag history")
		}
		switch strings.TrimSpace(step.Run) {
		case `go run ./tools/releasenotes notes "$RELEASE_TAG" > "$RUNNER_TEMP/release-notes.md"`:
			notes = i
		case `go run ./tools/releasenotes verify-remote "$RELEASE_TAG"`:
			remote = i
			if step.Env["RELEASE_REMOTE_URL"] != "${{ github.server_url }}/${{ github.repository }}.git" {
				t.Error("remote authority must come from workflow context, not checkout config")
			}
		}
		if strings.Contains(step.Run, "tools/releasenotes") && step.Env["RELEASE_TAG"] != "${{ github.ref_name }}" {
			t.Error("tag must enter the helper as quoted data, not shell source")
		}
		if strings.HasPrefix(step.Uses, "goreleaser/goreleaser-action@") {
			publisher = i
			if step.Env["GORELEASER_CURRENT_TAG"] != "${{ github.ref_name }}" ||
				step.With["args"] != "release --clean --release-notes ${{ runner.temp }}/release-notes.md" {
				t.Error("GoReleaser must publish the validated event tag and notes, without skipped checks")
			}
		}
	}
	if setups != 1 {
		t.Error("publisher needs exactly one fresh pinned-toolchain setup")
	}
	if setup != 1 || notes != setup+1 || remote < notes || publisher != remote+1 {
		t.Errorf("preflight must follow checkout and Go setup, and remote recheck immediately precede publisher: setup=%d notes=%d remote=%d publisher=%d",
			setup, notes, remote, publisher)
	}
	// A release goes public only after its provenance is attested: GoReleaser publishes a draft
	// and the attestation follows. Attesting before GoReleaser would attest archives that do not
	// exist yet. The draft is made public by the publish job alone, so this job never undrafts.
	if attest < 0 || attest < publisher || attest != len(publish.Steps)-1 || undraft != -1 {
		t.Errorf("the archive builder must end with its attestation and leave the draft: publisher=%d attest=%d undraft=%d",
			publisher, attest, undraft)
	}
	checkReleaseDesktopAndPublish(t, release)
	checkReleaseCask(t, release)
	data, err := os.ReadFile(".goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Before    struct{ Hooks []string } `yaml:"before"`
		Changelog struct{ Disable bool }   `yaml:"changelog"`
		Release   struct {
			Draft                bool `yaml:"draft"`
			ReplaceExistingDraft bool `yaml:"replace_existing_draft"`
		} `yaml:"release"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if !config.Release.Draft || !config.Release.ReplaceExistingDraft {
		t.Error("GoReleaser must create a draft the workflow publishes after attestation, and a rerun must replace a failed draft")
	}
	if config.Changelog.Disable {
		t.Error("GoReleaser must keep changelog enabled to load --release-notes")
	}
	if len(config.Before.Hooks) != 2 || config.Before.Hooks[0] != "go mod tidy -diff" ||
		!strings.Contains(config.Before.Hooks[1], "go run . completion") {
		t.Error("before hooks must verify, not mutate, the qualified module graph and still generate completions")
	}
}

func TestReleaseCIAggregateRejectsFalseGreenDependencyStates(t *testing.T) {
	aggregate := readReleaseWorkflow(t, ".github/workflows/ci.yml").Jobs["check"]
	needs, _ := aggregate.Needs.([]any)
	if aggregate.If != "always()" || len(aggregate.Steps) != 1 || len(needs) == 0 {
		t.Fatal("aggregate must always execute its one status-only check over the jobs it needs")
	}
	// Actions joins one result per needed job, space-separated; run the step's shell on that.
	passes := func(results ...string) bool {
		cmd := exec.Command("sh", "-c", aggregate.Steps[0].Run)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RESULTS=" + strings.Join(results, " ")}
		return cmd.Run() == nil
	}
	succeeded := slices.Repeat([]string{"success"}, len(needs))
	if !passes(succeeded...) {
		t.Fatal("aggregate must pass when every needed job succeeded")
	}
	if passes() || passes(succeeded[1:]...) || passes(append(slices.Clone(succeeded), "success")...) {
		t.Error("aggregate must require exactly one success per needed job")
	}
	for i := range succeeded {
		for _, result := range []string{"failure", "cancelled", "skipped", "", "unknown"} {
			results := slices.Clone(succeeded)
			results[i] = result
			if passes(results...) {
				t.Errorf("aggregate passed on results %q", strings.Join(results, " "))
			}
		}
	}
}

// checkReleaseDesktopAndPublish pins the two jobs that follow the archive builder. The desktop
// job builds the Mac app from the event commit with no cache or imported artifact, attests the
// image and adds it to the draft. The publish job is the only one that makes the draft public,
// and it waits for both builders, so a release without its attested desktop image stays a draft.
func checkReleaseDesktopAndPublish(t *testing.T, release releaseWorkflow) {
	t.Helper()
	tagEnv := map[string]string{
		"GH_TOKEN": "${{ secrets.GITHUB_TOKEN }}", "GH_REPO": "${{ github.repository }}", "RELEASE_TAG": "${{ github.ref_name }}",
	}
	desktop := release.Jobs["desktop"]
	if desktop.Needs != "goreleaser" {
		t.Error("the desktop image must be built after the draft exists")
	}
	if !reflect.DeepEqual(desktop.Permissions, map[string]string{"contents": "write", "id-token": "write", "attestations": "write"}) {
		t.Error("desktop builder permissions must remain explicitly scoped")
	}
	// Only signing, publication and the tap update use the tag-only release environment.
	if desktop.Environment != "release" {
		t.Error("the desktop job must take its signing keys from the release environment")
	}
	for name, job := range release.Jobs {
		if name != "desktop" && name != "publish" && name != "cask" && job.Environment != nil {
			t.Errorf("job %s must not use an environment", name)
		}
	}
	keys, build, attest, upload, setups := -1, -1, -1, -1, 0
	for i, step := range desktop.Steps {
		switch {
		case strings.HasPrefix(step.Uses, "actions/checkout@"):
			if step.With["fetch-depth"] != "0" {
				t.Error("the desktop build number needs full history")
			}
		case strings.HasPrefix(step.Uses, "actions/setup-go@"):
			setups++
			if step.With["cache"] != "false" || step.With["go-version-file"] != "go.mod" {
				t.Error("the desktop builder must use the repo toolchain without a cache")
			}
		case strings.HasPrefix(step.Uses, "actions/cache"), strings.HasPrefix(step.Uses, "actions/download-artifact@"):
			t.Error("the desktop builder must never consume cached or downloaded build artifacts")
		case strings.HasPrefix(step.Uses, "actions/attest-build-provenance@"):
			attest = i
			if step.With["subject-path"] != "gui/target/dist/co-op-*.dmg" {
				t.Error("provenance must cover the published disk image")
			}
		case step.Name == "Load the signing keys":
			keys = i
			if !reflect.DeepEqual(step.Env, map[string]string{
				"MACOS_CERTIFICATE_P12":      "${{ secrets.MACOS_CERTIFICATE_P12 }}",
				"MACOS_CERTIFICATE_PASSWORD": "${{ secrets.MACOS_CERTIFICATE_PASSWORD }}",
				"NOTARY_KEY_P8":              "${{ secrets.NOTARY_KEY_P8 }}",
				"SPARKLE_PRIVATE_KEY":        "${{ secrets.SPARKLE_PRIVATE_KEY }}",
			}) {
				t.Error("the key step must read exactly the certificate, its password, the notary key and the update key")
			}
			if strings.Contains(step.Run, "${{") || strings.Contains(step.Run, "set -x") {
				t.Error("the key step must take secrets from its environment and never trace its commands")
			}
		case strings.TrimSpace(step.Run) == `make desktop-release VERSION="$RELEASE_TAG"`:
			build = i
			if !reflect.DeepEqual(step.Env, map[string]string{
				"RELEASE_TAG":        "${{ github.ref_name }}",
				"CODESIGN_IDENTITY":  "Developer ID Application: CreditPilot LLC (MMWKJ4RYB7)",
				"NOTARY_KEY":         "${{ runner.temp }}/notary.p8",
				"NOTARY_KEY_ID":      "${{ secrets.NOTARY_KEY_ID }}",
				"NOTARY_ISSUER":      "${{ secrets.NOTARY_ISSUER }}",
				"SPARKLE_PUBLIC_KEY": "yZdmdoivBpvCsY/kCSS1crxw5Voe/km/kD82WeNOf7E=",
				"SPARKLE_KEY_FILE":   "${{ runner.temp }}/sparkle.key",
			}) {
				t.Error("the signed build takes the tag as quoted data, the publisher's identity, the notary key and the update key, and nothing else")
			}
		case strings.TrimSpace(step.Run) == `gh release upload "$RELEASE_TAG" gui/target/dist/co-op-*.dmg gui/target/dist/co-op-*.dmg.sha256 gui/target/dist/appcast.xml`:
			upload = i
			if !reflect.DeepEqual(step.Env, tagEnv) {
				t.Error("the upload must target the event tag's release in this repository")
			}
		}
		if i != keys && i != build {
			for name, value := range step.Env {
				if strings.Contains(value, "secrets.") && value != "${{ secrets.GITHUB_TOKEN }}" {
					t.Errorf("step %d reads a signing secret in %s; only the key and build steps may", i, name)
				}
			}
		}
	}
	if setups != 1 || keys < 0 || build != keys+1 || attest != build+1 || upload != attest+1 || upload != len(desktop.Steps)-1 {
		t.Errorf("the desktop job must load the keys, build, attest, then upload as its last step: setups=%d keys=%d build=%d attest=%d upload=%d",
			setups, keys, build, attest, upload)
	}
	publish := release.Jobs["publish"]
	if publish.Environment != "release" {
		t.Error("making the draft public must pass the release environment's deployment rules")
	}
	if !reflect.DeepEqual(publish.Needs, []any{"goreleaser", "desktop"}) {
		t.Error("publication must wait for the attested archives and the attested desktop image")
	}
	if !reflect.DeepEqual(publish.Permissions, map[string]string{"contents": "write"}) {
		t.Error("the publisher needs only to edit the release")
	}
	if len(publish.Steps) != 1 || strings.TrimSpace(publish.Steps[0].Run) != `gh release edit "$RELEASE_TAG" --draft=false` ||
		!reflect.DeepEqual(publish.Steps[0].Env, tagEnv) {
		t.Error("the publisher must make the event tag's draft public in this repository, and do nothing else")
	}
}

func checkReleaseCask(t *testing.T, release releaseWorkflow) {
	t.Helper()
	cask := release.Jobs["cask"]
	if cask.Needs != "publish" || cask.Environment != "release" || cask.Concurrency != "homebrew-cask" ||
		!reflect.DeepEqual(cask.Permissions, map[string]string{"contents": "read"}) || len(cask.Steps) != 3 {
		t.Fatal("cask must follow publication with read-only co:op access and the tag-only environment")
	}
	fetch, prepare, push := cask.Steps[0], cask.Steps[1], cask.Steps[2]
	const endpoint = "repos/ProtectorateHQ/homebrew-tap/contents/Casks/coop-app.rb"
	if !reflect.DeepEqual(fetch.Env, map[string]string{
		"GH_TOKEN": "${{ secrets.GITHUB_TOKEN }}", "GH_REPO": "${{ github.repository }}", "RELEASE_TAG": "${{ github.ref_name }}",
	}) || strings.TrimSpace(fetch.Run) != `gh release download "$RELEASE_TAG" -p "co-op-$RELEASE_TAG-macos-arm64.dmg.sha256" -O checksum
gh api `+endpoint+` > cask.json` {
		t.Error("read the published event tag's checksum and the current cask with read-only access")
	}
	if prepare.Shell != "python" || !reflect.DeepEqual(prepare.Env, map[string]string{"RELEASE_TAG": "${{ github.ref_name }}"}) ||
		!reflect.DeepEqual(push.Env, map[string]string{"GH_TOKEN": "${{ secrets.HOMEBREW_TAP_TOKEN }}"}) ||
		strings.TrimSpace(push.Run) != "if [ -f update.json ]; then\n  gh api --method PUT "+endpoint+" --input update.json --silent\nfi" {
		t.Error("only the final single-file update may use the tap token")
	}
	audit := release.Jobs["audit-cask"]
	if audit.Needs != "cask" || !reflect.DeepEqual(audit.Permissions, map[string]string{"contents": "read"}) ||
		release.Env != nil || audit.Env != nil || len(audit.Steps) != 2 {
		t.Fatal("audit the published cask in a separate read-only job with credentials scoped to steps")
	}
	setup, check := audit.Steps[0], audit.Steps[1]
	if setup.Env != nil || strings.TrimSpace(setup.Run) != `brew tap protectoratehq/tap
brew trust --cask protectoratehq/tap/coop-app` {
		t.Error("set up the tap and trust only the published cask without a token")
	}
	if !reflect.DeepEqual(check.Env, map[string]string{"HOMEBREW_GITHUB_API_TOKEN": "${{ github.token }}"}) ||
		strings.TrimSpace(check.Run) != "brew audit --cask --strict --online protectoratehq/tap/coop-app" {
		t.Error("only the strict online audit should receive the job's GitHub token")
	}
}

func TestReleaseCaskUpdate(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("workflow Python is optional on the minimal host PATH")
	}
	steps := readReleaseWorkflow(t, ".github/workflows/release.yml").Jobs["cask"].Steps
	if len(steps) != 3 {
		t.Fatal("missing cask preparation step")
	}
	digest := strings.Repeat("a", 64)
	checksum := digest + "  co-op-v17.10.0-macos-arm64.dmg\n"
	cask := "cask \"coop-app\" do\n  version \"17.9.0\"\n  sha256 \"" + strings.Repeat("b", 64) + "\"\nend\n"
	want := strings.Replace(strings.Replace(cask, "17.9.0", "17.10.0", 1), strings.Repeat("b", 64), digest, 1)
	for _, tc := range []struct {
		name, input, checksum, output string
		fail                          bool
	}{
		{"advance", cask, checksum, want, false},
		{"current", want, checksum, "", false},
		{"older rerun", strings.Replace(cask, "17.9", "18.0", 1), checksum, "", false},
		{"wrong image", cask, strings.Replace(checksum, "17.10", "17.9", 1), "", true},
		{"short hash", cask, checksum[1:], "", true},
		{"extra line", cask, checksum + checksum, "", true},
		{"missing hash", strings.Replace(cask, "sha256", "other", 1), checksum, "", true},
		{"duplicate fields", cask + cask, checksum, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src, err := json.Marshal(map[string]string{"sha": "old", "content": base64.StdEncoding.EncodeToString([]byte(tc.input))})
			if err != nil {
				t.Fatal(err)
			}
			for name, data := range map[string][]byte{"checksum": []byte(tc.checksum), "cask.json": src} {
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Start in the checkout so version managers see .tool-versions.
			cmd := exec.Command("python3", "-c", "import os, sys\nos.chdir(sys.argv[1])\n"+steps[1].Run, dir)
			cmd.Env = append(os.Environ(), "RELEASE_TAG=v17.10.0")
			if out, err := cmd.CombinedOutput(); (err != nil) != tc.fail {
				t.Fatalf("prepare: %v: %s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(dir, "update.json"))
			if tc.output == "" && errors.Is(err, fs.ErrNotExist) {
				return
			}
			var update struct{ SHA, Content string }
			if tc.output == "" || err != nil || json.Unmarshal(data, &update) != nil || update.SHA != "old" ||
				update.Content != base64.StdEncoding.EncodeToString([]byte(tc.output)) {
				t.Fatalf("unexpected tap update: %s (%v)", data, err)
			}
		})
	}
}
