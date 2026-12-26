package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// Coop's own committed .agent/ configs (loop.yaml, project.yaml, the frontier preset) are
// dogfood: coop runs its own loop against them. Pin that they always LOAD — a typo'd key, a
// malformed target, or a preset rung naming a preset that doesn't exist would otherwise only
// surface when the next unattended loop starts. Tests run from the repo root, so "." is the repo.

func TestOwnLoopYAMLLoads(t *testing.T) {
	c, err := loopcfg.Load(".")
	if err != nil {
		t.Fatalf(".agent/loop.yaml must load: %v", err)
	}
	// The steps this repo turned on stay on — losing one in an edit should be a conscious act.
	if !c.Preflight.Enabled {
		t.Error("preflight.enabled should be true (the queue tidy is part of this repo's loop)")
	}
	if !c.Between.Enabled || c.Between.Prompt == "" {
		t.Error("between should be enabled with its audit prompt set")
	}
	if len(c.Work.Agent) == 0 || len(c.Signoff.Agent) == 0 {
		t.Error("work and signoff should carry model ladders")
	}
	// Every preset rung in every ladder must name a preset that actually exists in-repo.
	for name, ladder := range map[string][]string{
		"work.agent": c.Work.Agent, "between.agent": c.Between.Agent, "signoff.agent": c.Signoff.Agent,
	} {
		rungs, err := loopcfg.Rungs(ladder)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, r := range rungs {
			if r.Preset == "" {
				continue
			}
			if _, err := preset.Load(".", "", r.Preset); err != nil {
				t.Errorf("%s names preset %q which does not load: %v", name, r.Preset, err)
			}
		}
	}
}

func TestOwnProjectYAMLLoads(t *testing.T) {
	p, err := project.Load(".")
	if err != nil {
		t.Fatalf(".agent/project.yaml must load: %v", err)
	}
	if p.Gate.Command == "" && len(p.Gate.Checks) == 0 {
		t.Error("gate: should be set — fork merges in this repo revalidate with make check")
	}
}

// This repository's gate runs in its own box, and Coop's box images carry no Go analyzers, so
// .agent/Dockerfile installs them at the Makefile's pins: Staticcheck and deadcode from Staticcheck's
// module file, which pins the importer too, and govulncheck at its version. A bump on one side alone would otherwise
// surface only when the gate next ran in a box.
func TestOwnDockerfileInstallsTheGatePins(t *testing.T) {
	data, err := os.ReadFile(".agent/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	modfile := makeVariable(t, "STATICCHECK_MODFILE")
	for _, want := range []string{
		"RUN test \"$(npm --version)\" = " + makeVariable(t, "NPM_VERSION") + " || npm install --global --ignore-scripts --no-audit --no-fund npm@" + makeVariable(t, "NPM_VERSION") + "\n",
		"COPY --chown=node:node " + modfile + " /tmp/staticcheck/go.mod\n",
		"COPY --chown=node:node " + strings.TrimSuffix(modfile, ".mod") + ".sum /tmp/staticcheck/go.sum\n",
		"go -C /tmp/staticcheck install -mod=readonly honnef.co/go/tools/cmd/staticcheck golang.org/x/tools/cmd/deadcode",
		"go install golang.org/x/vuln/cmd/govulncheck@" + makeVariable(t, "GOVULNCHECK_VERSION") + "\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf(".agent/Dockerfile must install the gate's pinned analyzers: missing %q", want)
		}
	}
}

// ShellCheck is pinned like the other analyzers: `make shellcheck` refuses any other version, CI
// installs it with tools/installshellcheck, and this repository's box installs the same release
// with the same reviewed digests. A bump in one place alone fails here, not as a red gate on one
// host and a green one on another.
func TestShellCheckPinMatchesEverywhere(t *testing.T) {
	version := makeVariable(t, "SHELLCHECK_VERSION")
	sums, err := os.ReadFile("tools/installshellcheck/checksums.txt")
	if err != nil {
		t.Fatal(err)
	}
	digest := map[string]string{}
	for line := range strings.Lines(string(sums)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("checksums.txt line %q is not <sha256>  <asset>", line)
		}
		digest[fields[1]] = fields[0]
	}
	assets := map[string]string{}
	for _, platform := range []string{"linux.x86_64", "linux.aarch64", "darwin.x86_64", "darwin.aarch64"} {
		asset := "shellcheck-v" + version + "." + platform + ".tar.gz"
		if digest[asset] == "" {
			t.Errorf("tools/installshellcheck/checksums.txt has no digest for %s", asset)
		}
		assets[platform] = digest[asset]
	}
	if len(digest) != len(assets) {
		t.Errorf("tools/installshellcheck/checksums.txt lists assets of another version: %v", digest)
	}
	dockerfile, err := os.ReadFile(".agent/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"x86_64) sum=" + assets["linux.x86_64"] + " ;;",
		"aarch64) sum=" + assets["linux.aarch64"] + " ;;",
		`"https://github.com/koalaman/shellcheck/releases/download/v` + version + "/shellcheck-v" + version + `.linux.$arch.tar.gz"`,
		"sha256sum -c -",
		"install -m 0755 /tmp/shellcheck-v" + version + "/shellcheck /usr/local/bin/shellcheck",
	} {
		if !strings.Contains(string(dockerfile), want) {
			t.Errorf(".agent/Dockerfile must install the pinned ShellCheck: missing %q", want)
		}
	}
	ci, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ci), "make install-shellcheck\n          echo \"$HOME/.local/bin\" >> \"$GITHUB_PATH\"\n") {
		t.Error("CI must install the pinned ShellCheck and put it ahead of the runner's copy")
	}
	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"go run ./tools/installshellcheck --version $(SHELLCHECK_VERSION)",
		`[ "$$version" = "$(SHELLCHECK_VERSION)" ]`,
	} {
		if !strings.Contains(string(makefile), want) {
			t.Errorf("the Makefile must install and require the pinned ShellCheck: missing %q", want)
		}
	}
}

func TestImageNPMPinMatchesTheGate(t *testing.T) {
	df, err := box.BaseDockerfile("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(df, "https://registry.npmjs.org/npm/-/npm-"+makeVariable(t, "NPM_VERSION")+".tgz") {
		t.Fatal("bundled npm and the gate must use the same reviewed npm release")
	}
	dev, err := os.ReadFile(".agent/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range []string{"https://registry.npmjs.org/tar/-/tar-7.5.24.tgz", "c6720e7bb10839d1bc01261741b12ec0e5f46d16f15f5e5691ce6bae561d85f6"} {
		if !strings.Contains(df, pin) || !bytes.Contains(dev, []byte(pin)) {
			t.Errorf("development and worker images must both pin %s", pin)
		}
	}
}

// The toolchain image's build context is its ignore file's allowlist, so a COPY input the list
// leaves out fails only when someone builds the image.
func TestOwnDockerfileContextKeepsEveryCopyInput(t *testing.T) {
	dockerfile, err := os.ReadFile(".agent/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	ignore, err := os.ReadFile(".agent/Dockerfile.dockerignore")
	if err != nil {
		t.Fatal(err)
	}
	patterns, err := ignorefile.ReadAll(bytes.NewReader(ignore))
	if err != nil {
		t.Fatal(err)
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		t.Fatal(err)
	}
	var sources []string
	for line := range strings.Lines(string(dockerfile)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "COPY" && fields[0] != "ADD" {
			continue
		}
		var paths []string
		for _, field := range fields[1:] {
			if strings.HasPrefix(field, "--from=") {
				paths = nil
				break
			}
			if !strings.HasPrefix(field, "--") {
				paths = append(paths, field)
			}
		}
		if len(paths) > 1 {
			sources = append(sources, paths[:len(paths)-1]...)
		}
	}
	if len(sources) == 0 {
		t.Fatal(".agent/Dockerfile copies nothing from its context; this test reads COPY lines")
	}
	for _, source := range sources {
		if excluded, err := matcher.MatchesOrParentMatches(source); err != nil || excluded {
			t.Errorf(".agent/Dockerfile.dockerignore must keep the COPY input %s (excluded: %t, %v)", source, excluded, err)
		}
	}
}

func TestOwnFrontierPresetLoads(t *testing.T) {
	p, err := preset.Load(".", "", "frontier")
	if err != nil {
		t.Fatalf("the frontier preset must load: %v", err)
	}
	// The three documented roles stay wired (AGENTS.md's orchestration section names them).
	have := make(map[string]bool, len(p.Roles))
	for _, r := range p.Roles {
		have[r.Name] = true
	}
	for _, role := range []string{"thinker", "critic", "fast"} {
		if !have[role] {
			t.Errorf("frontier preset lost its %q role — AGENTS.md documents it", role)
		}
	}
	for _, r := range p.Roles {
		if r.Name == "thinker" {
			if got, want := r.Primary().String(), "codex:gpt-6.3-astra"; got != want {
				t.Errorf("thinker target = %q, want %q with the model's default effort", got, want)
			}
		}
	}
}
