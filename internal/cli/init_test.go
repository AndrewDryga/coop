package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
)

// A project in a language co:op recognizes and writes no format check for is asked about the others,
// not told that nothing was detected.
func TestPromptGateLangsNamesDetectedLanguages(t *testing.T) {
	repo := t.TempDir()
	for _, name := range []string{"Gemfile", "package.json"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := captureStderr(t, func() {
		promptGateLangs(bufio.NewScanner(strings.NewReader("\n")), scaffold.ToolProbes(repo))
	})
	if !strings.Contains(out, "co:op found JavaScript and Ruby, which it has no format check for.") || strings.Contains(out, "couldn't detect") {
		t.Errorf("the prompt does not name the languages found:\n%s", out)
	}
}

// The first-run menus offer the exact tokens they accept, and refuse to guess at anything else:
// an unknown answer is named and the question comes back, so half an answer is never silently
// applied as if it were the whole one.
func TestPromptExactTokens(t *testing.T) {
	ask := func(input string) (string, []string, []string) {
		t.Helper()
		sc := bufio.NewScanner(strings.NewReader(input))
		var langs, services []string
		out := captureStderr(t, func() {
			langs = promptGateLangs(sc, nil)
			services = promptServices(sc)
		})
		return out, langs, services
	}
	// One prompt's menu holds only the accepted tokens — never the formatter a language implies,
	// which would read as a fifth choice the parser rejects.
	out, langs, services := ask("terraform go go\npostgres\n")
	if !slices.Equal(langs, []string{"terraform", "go"}) || !slices.Equal(services, []string{"postgres"}) {
		t.Errorf("answers = %v / %v, want [terraform go] / [postgres]", langs, services)
	}
	for _, absent := range []string{"gofmt", "terraform fmt", "mix format", "rustfmt"} {
		if strings.Contains(out, absent) {
			t.Errorf("the menu offered %q, which is not an accepted answer:\n%s", absent, out)
		}
	}
	for _, want := range []string{"  go\n", "  terraform\n", "  elixir\n", "  rust\n", "  postgres\n", "  redis\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the menu is missing the accepted token %q:\n%s", want, out)
		}
	}
	// An unknown token is named and the SAME question repeats; the retry's answer is what counts.
	out, langs, _ = ask("rustfmt\ngo rust\n\n")
	if !slices.Equal(langs, []string{"go", "rust"}) {
		t.Errorf("re-prompt answer = %v, want [go rust]", langs)
	}
	if !strings.Contains(out, "\n✗ Unknown language “rustfmt”.\n  Choose from: go, terraform, elixir, rust\n") {
		t.Errorf("an unknown token was not named with its choices:\n%s", out)
	}
	if n := strings.Count(out, "\nLanguages (space-separated, or press Enter for none): "); n != 2 {
		t.Errorf("the question with its hint was asked %d times, want 2:\n%s", n, out)
	}
	// Blank means none. So does a closed stdin — a prompt with nothing left to read stops asking
	// instead of spinning on its own error.
	for _, in := range []string{"\n\n", ""} {
		if _, langs, services := ask(in); langs != nil || services != nil {
			t.Errorf("%q → %v / %v, want no selection", in, langs, services)
		}
	}
}

// Git is created only on an explicit yes, before the hooks that need it. Any other answer or a
// closed stdin creates nothing at all and returns the refusal a run without a terminal gets —
// coop never invents consent to touch a directory this way.
func TestAskGitInit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "none"))
	refusal := notAGitRepository().Error()
	for _, c := range []struct {
		answer string
		want   bool
	}{{"y\n", true}, {"yes\n", true}, {"\n", true}, {"n\n", false}, {"no\n", false}, {"later\n", false}, {"", false}} {
		repo := t.TempDir()
		var err error
		out := captureStderr(t, func() { err = askGitInit(bufio.NewScanner(strings.NewReader(c.answer)), repo) })
		if got := pathExists(filepath.Join(repo, ".git")); got != c.want {
			t.Errorf("answer %q → .git exists = %v, want %v", c.answer, got, c.want)
		}
		if c.want && err != nil {
			t.Errorf("answer %q → %v, want Git created", c.answer, err)
		}
		if !c.want && (err == nil || err.Error() != refusal) {
			t.Errorf("answer %q → %v, want the refusal %q", c.answer, err, refusal)
		}
		for _, want := range []string{"This folder is not a Git repository.", "co:op uses Git for tasks, forks, and commit checks.", "Initialize Git here? [Y/n]"} {
			if !strings.Contains(out, want) {
				t.Errorf("the Git question is missing %q:\n%s", want, out)
			}
		}
	}
}

// The Git question depends on Git alone. A folder an earlier run filled without a repository is
// asked again at a terminal: a no leaves every file as it was, and a yes creates the repository and
// finishes what the earlier run could not, the commit hooks included.
func TestInitAsksForGitAgainInAFolderAnEarlierRunFilled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	repo := t.TempDir()
	// What a declined first run used to leave: the whole project and no repository.
	if _, err := scaffold.Init(repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !scaffold.Initialized(repo) || pathExists(filepath.Join(repo, ".git")) {
		t.Fatal("the fixture is not a set-up folder outside Git")
	}
	a, _ := initApp(t, repo)
	before := snapshotInitTree(t, repo)
	typedAnswers(t, "n")
	var code int
	out := captureTerminal(t, func() { code = reportExit(a.cmdInit(nil)) })
	if code != 1 || !strings.Contains(out, "Initialize Git here? [Y/n]: n\n\n✗ This folder is not a Git repository\n") {
		t.Fatalf("a declined rerun outside Git = %d, want the Git question, then the refusal:\n%s", code, out)
	}
	if changed := initTreeChange(before, snapshotInitTree(t, repo)); changed != "" {
		t.Errorf("a declined rerun changed %s", changed)
	}
	typedAnswers(t, "y")
	out = captureTerminal(t, func() { code = reportExit(a.cmdInit(nil)) })
	if code != 0 || !strings.Contains(out, "Initialize Git here? [Y/n]: y\n\n✓ co:op project updated\n") {
		t.Fatalf("an accepted rerun = %d, want Git created and the project updated:\n%s", code, out)
	}
	hooks, err := exec.Command("git", "-C", repo, "config", "core.hooksPath").Output()
	if err != nil || strings.TrimSpace(string(hooks)) != ".githooks" {
		t.Errorf("core.hooksPath after the accepted rerun = %q, %v; want .githooks", hooks, err)
	}
}

// A project folder inside a repository, one an override names say, is already in Git: init never
// offers to nest a second repository in it.
func TestInitOffersNoGitInsideARepository(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	parent := t.TempDir()
	gitInit(t, parent)
	repo := filepath.Join(parent, "app")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	a, _ := initApp(t, repo)
	typedAnswers(t)
	var code int
	out := captureTerminal(t, func() { code = reportExit(a.cmdInit([]string{"--services", "none"})) })
	if code != 0 || strings.Contains(out, "Initialize Git here?") || pathExists(filepath.Join(repo, ".git")) {
		t.Fatalf("init in a folder inside a repository = %d, want no Git question and no nested .git:\n%s", code, out)
	}
}

// A run with no terminal asks nothing. Outside Git it refuses before it writes a file and creates
// no .git behind the user's back, naming the step that fixes it; in a repository the result is one
// outcome, not the file-by-file ledger.
func TestInitWithoutTerminalAsksNothingAndNamesTheMissingStep(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	dir, cfgDir := t.TempDir(), t.TempDir()
	a := initAppOnDocker(dir, cfgDir)
	args := []string{"--services", "none", "--agents", "claude,codex"}
	if code, err := a.cmdInit(args); code != 1 || err == nil ||
		!strings.Contains(err.Error(), "This folder is not a Git repository") || !strings.Contains(err.Error(), "Run git init, then coop init again.") {
		t.Fatalf("cmdInit outside Git = (%d, %v), want the not-a-repository refusal", code, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("a refused init wrote into the folder, a .git included: %v, %v", entries, err)
	}
	gitInit(t, dir)
	out := captureStderr(t, func() {
		if code, err := a.cmdInit(args); code != 0 || err != nil {
			t.Fatalf("cmdInit = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		"Setting up co:op",
		"✓ co:op project created",
		"Claude and Codex share instructions, skills, and one task queue.",
		"Network access is filtered.",
		"Claude can reach Anthropic and Codex can reach OpenAI.",
		"Other network traffic is blocked until you approve rules allowing it.",
		"Verify the sandbox\n  → coop doctor",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("init result is missing %q:\n%s", want, out)
		}
	}
	for _, absent := range []string{
		"Initialize Git here?", "Languages", "Services (", "Finish setup",
		"wrote AGENTS.md", "linked CLAUDE.md", "added skill", "updated .gitignore", "commit gate:",
		"coop net setup", "kept ",
		dir, // the working directory is not echoed as a header; only actionable paths appear
	} {
		if strings.Contains(out, absent) {
			t.Errorf("init result should not contain %q:\n%s", absent, out)
		}
	}
	// A re-init keeps every file and repeats none of the first-run explanation.
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = captureStderr(t, func() {
		if code, err := a.cmdInit(nil); code != 0 || err != nil {
			t.Fatalf("re-init = (%d, %v)", code, err)
		}
	})
	if data, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")); err != nil || string(data) != "mine\n" {
		t.Errorf("re-init clobbered AGENTS.md: %q, %v", data, err)
	}
	if !strings.Contains(out, "✓ co:op project updated") {
		t.Errorf("re-init did not report the update:\n%s", out)
	}
	for _, absent := range []string{"Setting up co:op for", "Network access is filtered.", "Start working", "co:op project created"} {
		if strings.Contains(out, absent) {
			t.Errorf("re-init repeated first-run output %q:\n%s", absent, out)
		}
	}
}

// With nobody signed in, init sets up no agent: the network line does not say "other" traffic
// after naming nothing, and the sign-in step says init must run again to add the agent.
func TestInitWithNobodySignedInSaysToRunInitAgain(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	dir := t.TempDir()
	gitInit(t, dir)
	a := initAppOnDocker(dir, t.TempDir())
	out := captureStderr(t, func() {
		if code, err := a.cmdInit([]string{"--services", "none"}); code != 0 || err != nil {
			t.Fatalf("cmdInit = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		"Network access is filtered.\nNetwork traffic is blocked until you approve rules allowing it.",
		"Sign in to an agent\n  Sign in, then run init again to set up the agent:\n  → coop login claude\n  → coop init",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("init result is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Other network traffic") {
		t.Errorf("init said \"other\" traffic without naming any allowed first:\n%s", out)
	}
}

// A first init in a repository that already has its own AGENTS.md keeps it and says so, with the
// command that previews adding Coop's instructions; with no --agents it sets up every agent that has any signed-in
// account, not only those whose default account is.
func TestInitOverOwnInstructionsSaysTheyWereKept(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	dir, cfgDir := t.TempDir(), t.TempDir()
	gitInit(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := initAppOnDocker(dir, cfgDir)
	seedNativeFixture(t, a.cfg, "claude", "personal_backup")
	out := captureStderr(t, func() {
		if code, err := a.cmdInit([]string{"--services", "none"}); code != 0 || err != nil {
			t.Fatalf("cmdInit = (%d, %v)", code, err)
		}
	})
	if data, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")); err != nil || string(data) != "mine\n" {
		t.Errorf("init clobbered AGENTS.md: %q, %v", data, err)
	}
	for _, want := range []string{
		"✓ co:op project created",
		"Claude has instructions, skills, and one task queue.",
		"co:op kept your AGENTS.md",
		"run coop init --add-instructions.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("init over an own AGENTS.md is missing %q:\n%s", want, out)
		}
	}
	if !pathExists(filepath.Join(dir, ".claude")) {
		t.Error("init left out Claude, which is signed in on its second account")
	}
	// A re-init over the same file is not news: it was said once.
	out = captureStderr(t, func() {
		if code, err := a.cmdInit(nil); code != 0 || err != nil {
			t.Fatalf("re-init = (%d, %v)", code, err)
		}
	})
	if strings.Contains(out, "co:op kept your AGENTS.md") {
		t.Errorf("re-init repeated the kept-instructions notice:\n%s", out)
	}
}

type initTreeEntry struct {
	info os.FileInfo
	data string
	link string
}

func snapshotInitTree(t *testing.T, root string) map[string]initTreeEntry {
	t.Helper()
	entries := map[string]initTreeEntry{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := initTreeEntry{info: info}
		switch {
		case info.Mode().IsRegular():
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			entry.data = string(data)
		case info.Mode()&os.ModeSymlink != 0:
			entry.link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// cannotFilterWarning is the block init prints when its runtime cannot filter network access.
var cannotFilterWarning = []string{"Apple container isn't ready for filtered networking",
	"This project filters network access.",
	"Start Docker or run container system start on a supported Mac. Then run coop doctor."}

// An unqualified Apple runtime needs attention before the first filtered run.
// The warning must leave the project's network policy intact.
func TestInitWarnsWhenTheRuntimeCannotFilter(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		warns   bool
	}{{"container", true}, {"docker", false}} {
		t.Run(tc.runtime, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			dir, cfgDir := t.TempDir(), t.TempDir()
			gitInit(t, dir)
			a := &app{cfg: &config.Config{RepoOverride: dir, ConfigDir: cfgDir, MCPFile: filepath.Join(cfgDir, "mcp.json")},
				rt: runtime.Runtime{Name: tc.runtime}, rtSet: true}
			out := captureStderr(t, func() {
				if code, err := a.cmdInit([]string{"--services", "none", "--agents", "claude"}); code != 0 || err != nil {
					t.Fatalf("cmdInit = (%d, %v)", code, err)
				}
			})
			for _, line := range cannotFilterWarning {
				if strings.Contains(out, line) != tc.warns {
					t.Errorf("on %s, init output has %q = %t, want %t:\n%s", tc.runtime, line, !tc.warns, tc.warns, out)
				}
			}
			if strings.Contains(out, "--egress open") {
				t.Errorf("init recommends an unsupported runtime workaround:\n%s", out)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".agent", "project.yaml"))
			if err != nil || !strings.Contains(string(data), "\n  egress: filtered\n") {
				t.Errorf("the committed policy must stay filtered on %s: %v\n%s", tc.runtime, err, data)
			}
		})
	}
}

// Only Apple on macOS needs an API version probe to decide whether to warn.
// An absent or stopped API must never be taken as evidence of filtered support.
func TestInitDetectsTheRuntimeWhenNoneIsChosen(t *testing.T) {
	for _, tc := range []struct {
		name, installed string
		warns           bool
	}{{"Apple container alone", "container", true}, {"Docker alone", "docker", false}, {"no runtime", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "runtime-ran")
			if tc.installed != "" {
				stub := "#!/bin/sh\n: > '" + ran + "'\nexit 1\n"
				if err := os.WriteFile(filepath.Join(bin, tc.installed), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The repository is made before PATH loses git; init then finds no git to set hooks with.
			hermeticGit(t)
			dir, cfgDir := t.TempDir(), t.TempDir()
			gitInit(t, dir)
			t.Setenv("PATH", bin)
			a := &app{cfg: &config.Config{RepoOverride: dir, ConfigDir: cfgDir, MCPFile: filepath.Join(cfgDir, "mcp.json")}}
			out := captureStderr(t, func() {
				if code, err := a.cmdInit([]string{"--services", "none", "--agents", "claude"}); code != 0 || err != nil {
					t.Fatalf("cmdInit = (%d, %v)", code, err)
				}
			})
			for _, line := range cannotFilterWarning {
				if strings.Contains(out, line) != tc.warns {
					t.Errorf("init output has %q = %t, want %t:\n%s", line, !tc.warns, tc.warns, out)
				}
			}
			if want := tc.installed == "container" && goruntime.GOOS == "darwin"; pathExists(ran) != want {
				t.Errorf("runtime %s status probe = %t, want %t", tc.installed, !want, want)
			}
		})
	}
}

func TestInitStackPreflightPreservesTree(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "none"))
	for _, api := range []string{"scaffold", "cli"} {
		for _, state := range []string{"fresh", "initialized"} {
			for _, failure := range []string{"unknown", "unknown-with-tools", "asdf-missing-tools"} {
				t.Run(api+"/"+state+"/"+failure, func(t *testing.T) {
					root := t.TempDir()
					repo, cfgDir := filepath.Join(root, "repo"), filepath.Join(root, "config")
					write := func(rel, data string, mode os.FileMode) {
						t.Helper()
						path := filepath.Join(root, rel)
						if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, []byte(data), mode); err != nil {
							t.Fatal(err)
						}
					}
					write("repo/README.md", "project\n", 0o644)
					write("config/keep.conf", "preserve config\n", 0o600)
					write("outside/canary", "outside data\n", 0o600)
					if err := os.Symlink("../outside", filepath.Join(repo, "outside-link")); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
						t.Fatalf("git init: %v, %s", err, out)
					}
					if state == "initialized" {
						if _, err := scaffold.Init(repo, "", nil, []string{"antigravity", "claude", "codex"}); err != nil {
							t.Fatal(err)
						}
						write("repo/AGENTS.md", "custom instructions\n", 0o600)
						write("repo/.githooks/pre-commit", "#!/bin/sh\nexit 0\n", 0o750)
						write("repo/.agent/Dockerfile", "FROM custom\n", 0o640)
					}
					if failure == "unknown-with-tools" {
						write("repo/.tool-versions", "golang 1.26.4\n", 0o644)
					}
					stack := "not-a-stack"
					if failure == "asdf-missing-tools" {
						stack = "asdf"
					}
					a := initAppOnDocker(repo, cfgDir)
					run := func() error {
						if api == "scaffold" {
							_, err := scaffold.Init(repo, stack, []string{"go"}, []string{"antigravity", "claude", "codex"})
							return err
						}
						code, err := a.cmdInit([]string{"--stack", stack, "--services", "postgres", "--agents", "all"})
						reportExit(code, err) // the dispatcher draws a returned failure
						return err
					}
					before := snapshotInitTree(t, root)
					// A file keeps long progress output from filling a pipe if this regression
					// comes back.
					log, err := os.CreateTemp(t.TempDir(), "init-output-")
					if err != nil {
						t.Fatal(err)
					}
					old := os.Stderr
					os.Stderr = log
					defer func() { os.Stderr = old; _ = log.Close() }()
					runErr := run()
					os.Stderr = old
					if err := log.Close(); err != nil {
						t.Fatal(err)
					}
					if runErr == nil {
						t.Fatal("invalid stack was not refused")
					}
					// The refusal itself is the only thing a denied init may print: it names the
					// flag and what to do, and nothing before it claims scaffold work happened.
					data, err := os.ReadFile(log.Name())
					if err != nil {
						t.Fatal(err)
					}
					printed := string(data)
					if api == "scaffold" {
						if len(printed) != 0 {
							t.Errorf("the scaffold package printed %d bytes; the caller owns the refusal: %q", len(printed), printed)
						}
					} else if !strings.Contains(printed, "--stack") {
						t.Errorf("the refusal did not name the flag it refused: %q", printed)
					}
					for _, leaked := range []string{"co:op project created", "co:op project updated", "Setting up co:op"} {
						if strings.Contains(printed, leaked) {
							t.Errorf("a denied init claimed setup work (%q): %q", leaked, printed)
						}
					}
					after := snapshotInitTree(t, root)
					if len(before) != len(after) {
						t.Fatalf("denied init changed tree inventory: %d -> %d entries", len(before), len(after))
					}
					for name, want := range before {
						got, ok := after[name]
						if !ok || !os.SameFile(want.info, got.info) || want.info.Mode() != got.info.Mode() || want.data != got.data || want.link != got.link {
							t.Fatalf("denied init changed %s", name)
						}
					}
					if failure == "asdf-missing-tools" {
						write("repo/.tool-versions", "golang 1.26.4\n", 0o644)
					} else {
						stack = ""
					}
					if err := run(); err != nil {
						t.Fatalf("corrected retry failed: %v", err)
					}
					if !scaffold.Initialized(repo) {
						t.Fatal("corrected retry did not initialize the repo")
					}
					if api == "cli" {
						for _, path := range []string{a.cfg.MCPFile, filepath.Join(repo, ".agent", "compose.yml")} {
							if _, err := os.Stat(path); err != nil {
								t.Fatalf("valid retry did not write %s: %v", path, err)
							}
						}
					}
				})
			}
		}
	}
}

// A fresh init selects filtered access explicitly and, asking for nothing a
// human must approve, prints no network notice at all; once the file asks for a
// website, a re-init adds exactly the two lines that say so — with no Docker
// and no host setup anywhere in the picture.
func TestInitReportsAPendingNetworkRequestOnlyWhenThereIsOne(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "none"))
	repo, cfgDir := t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v, %s", err, out)
	}
	a := initAppOnDocker(repo, cfgDir)
	initOutput := func() string {
		t.Helper()
		return captureStderr(t, func() {
			if code, err := a.cmdInit([]string{"--services", "none", "--agents", "claude"}); code != 0 || err != nil {
				t.Errorf("cmdInit = (%d, %v)", code, err)
			}
		})
	}
	out := initOutput()
	// A fresh project has nothing pending, so init says nothing about approval.
	for _, absent := range []string{"coop approve", netPendingHeadline} {
		if strings.Contains(out, absent) {
			t.Errorf("a fresh init claimed a pending network request (%q):\n%s", absent, out)
		}
	}
	project := filepath.Join(repo, ".agent", "project.yaml")
	data, err := os.ReadFile(project)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\n  egress: filtered\n") {
		t.Errorf("a fresh project does not select filtered access:\n%s", data)
	}
	if err := os.WriteFile(project, []byte("box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: docs.example.com}\n      protocol: tls\n      ports: [443]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Set off by a blank line, like init's other closing blocks.
	want := "\n\n⚠ " + netPendingHeadline + "\n  Network rules are not approved yet.\n  " + netPendingReview + "\n"
	if out := initOutput(); !strings.HasSuffix(out, want) {
		t.Errorf("a pending request did not end init with the approval notice:\n%s\nwant to end with:\n%s", out, want)
	}
	// The file a human edited is not rewritten by the re-init.
	if after, _ := os.ReadFile(project); !strings.Contains(string(after), "docs.example.com") {
		t.Errorf("re-init rewrote project.yaml:\n%s", after)
	}
}

// Services added to a fresh filtered project need one approval and no hand edits: coop init, then
// coop init --services, then coop approve grants each service by name and port. That grant is what
// lets a filtered launch reach the service instead of refusing (box.prepareFilteredExecution);
// reaching it over the gateway needs Docker, so the task's manual check covers that last step.
func TestInitServicesNeedOneApproval(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	hermeticGit(t)
	repo := t.TempDir()
	gitInit(t, repo)
	a := initAppOnDocker(repo, t.TempDir())
	for _, args := range [][]string{nil, {"--services", "postgres,redis"}} {
		captureStderr(t, func() {
			if code, err := a.cmdInit(args); code != 0 || err != nil {
				t.Fatalf("coop init %v = (%d, %v)", args, code, err)
			}
		})
	}
	// Fields only: formatting the access whole would call Error on its nil *PendingApproval.
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending == nil {
		t.Fatalf("adding services asked for no approval (mode %s, err %v)", access.Mode, err)
	}
	review, err := box.ReviewProjectNetworkContext(t.Context(), a.cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(review.Commit(t.Context()), review.Close()); err != nil {
		t.Fatal(err)
	}
	access, err = box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil {
		t.Fatalf("one approval left the project unapproved (pending %v, approved %v, err %v)", access.Pending != nil, access.Approval != nil, err)
	}
	for _, want := range []egress.Rule{
		{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
		{To: egress.Destination{Service: "redis"}, Protocol: "tcp", Ports: []int{6379}},
	} {
		if !slices.ContainsFunc(access.Approval.Envelope, func(got egress.Rule) bool { return reflect.DeepEqual(got, want) }) {
			t.Errorf("the approval does not grant %s: %+v", networkreport.RuleText(want), access.Approval.Envelope)
		}
	}
}

// Coop init edits .gitignore by writing a temporary copy beside it. When .coopignore hides
// .gitignore from the box, init stops before it writes anything, first run or re-run, names the
// file and says to stop hiding it.
func TestInitRefusesAHiddenGitignore(t *testing.T) {
	hermeticGit(t)
	for _, state := range []string{"first init", "re-init"} {
		t.Run(state, func(t *testing.T) {
			repo := t.TempDir()
			if state == "re-init" {
				repo = initializedProject(t)
			}
			for name, body := range map[string]string{".coopignore": ".gitignore\n", ".gitignore": "node_modules/\n"} {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotInitTree(t, repo)
			a, _ := initApp(t, repo)
			var code int
			out := captureTerminal(t, func() { code = reportExit(a.cmdInit(nil)) })
			if code != 1 {
				t.Fatalf("init with a hidden .gitignore exited %d:\n%s", code, out)
			}
			for _, want := range []string{
				"Could not update .gitignore",
				"co:op will not edit .gitignore because it is hidden from the box.",
				"Stop hiding .gitignore in .coopignore, then run coop init again.",
				"No files were changed.",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "Setting up co:op") {
				t.Errorf("the refusal followed setup progress:\n%s", out)
			}
			if changed := initTreeChange(before, snapshotInitTree(t, repo)); changed != "" {
				t.Fatalf("refused init changed %s", changed)
			}
		})
	}
}

// A .coopignore that coop init cannot read stops it, and the refusal names that .coopignore and how
// to fix it, not the file init was editing: .gitignore before anything is written, the Compose file
// for --services, and .agent/project.yaml when a task queue is registered at the end of setup.
func TestInitNamesAnUnreadableCoopignore(t *testing.T) {
	hermeticGit(t)
	for _, tc := range []struct {
		name      string
		args      []string
		plant     func(t *testing.T, repo string)
		unchanged bool // the refusal comes before init writes anything
		want      []string
	}{
		{"coop init with a linked .coopignore", nil, func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "rules"), []byte(".env\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("rules", filepath.Join(repo, ".coopignore")); err != nil {
				t.Fatal(err)
			}
		}, true, []string{
			"Could not read .coopignore",
			"co:op cannot tell what .coopignore hides, because it is a link.",
			"Remove .coopignore if you did not create it; otherwise make it a readable regular file of at most 1 MiB. Then run coop init again.",
			"No files were changed.",
		}},
		{"coop init --services with a FIFO .coopignore", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			if err := os.Mkdir(filepath.Join(repo, "config"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(repo, "config", ".coopignore"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("box:\n  compose: config/compose.yml\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, true, []string{
			"Could not read config/.coopignore",
			"co:op cannot tell what config/.coopignore hides, because it is not a regular file.",
			"Remove config/.coopignore if you did not create it; otherwise make it a readable regular file of at most 1 MiB. Then run coop init --services again.",
			"No services were changed.",
		}},
		{"task queue registration with a .coopignore over 1 MiB", nil, func(t *testing.T, repo string) {
			if err := os.MkdirAll(filepath.Join(repo, "api", ".agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			padding := strings.Repeat("# padding\n", 1<<20/10+1)
			if err := os.WriteFile(filepath.Join(repo, ".agent", ".coopignore"), []byte(padding), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false, []string{
			"Could not read .agent/.coopignore",
			"co:op cannot tell what .agent/.coopignore hides, because it is larger than 1 MiB.",
			"Remove .agent/.coopignore if you did not create it; otherwise make it a readable regular file of at most 1 MiB. Then run coop init again.",
			"Files already created have been kept.",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initializedProject(t)
			tc.plant(t, repo)
			before := snapshotInitTree(t, repo)
			a, _ := initApp(t, repo)
			var code int
			out := captureTerminal(t, func() { code = reportExit(a.cmdInit(tc.args)) })
			if code != 1 {
				t.Fatalf("exited %d:\n%s", code, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q:\n%s", want, out)
				}
			}
			if changed := initTreeChange(before, snapshotInitTree(t, repo)); tc.unchanged && changed != "" {
				t.Fatalf("refused init changed %s", changed)
			}
		})
	}
}

// A box names the folders and files coop init reports, and can write project.yaml and the Git config
// init quotes, so any of them can hold terminal controls: an escape sequence that clears the screen,
// or a newline that starts a fake line of Coop's own. Init shows each one escaped.
func TestInitEscapesNamesABoxChose(t *testing.T) {
	hermeticGit(t)
	// name as a folder holds it, the opening of a YAML double-quoted string that spells it (each use
	// closes it after its own suffix), and name as init shows it.
	const name, yamlName, shown = "evil\x1b[2J\nfake", `"evil\e[2J\nfake`, `evil\u001B[2J\u000Afake`
	write := func(t *testing.T, repo, rel, body string) {
		t.Helper()
		path := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	member := func(t *testing.T, repo string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, name, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		what  string
		args  []string
		plant func(t *testing.T, repo string)
		want  string
	}{
		{"a task queue it registers", nil, member, "Task queues registered: " + shown},
		{"a task queue it cannot register", nil, func(t *testing.T, repo string) {
			member(t, repo)
			write(t, repo, ".agent/project.yaml", "subprojects: [docs]\n") // a flow-style list coop's line edit cannot extend
		}, "Add " + shown + " to subprojects in .agent/project.yaml."},
		{"the project's own Dockerfile", nil, func(t *testing.T, repo string) {
			write(t, repo, name+"/Dockerfile", "FROM alpine\n")
		}, "Dockerfile: " + shown + "/Dockerfile"},
		{"box.dockerfile", nil, func(t *testing.T, repo string) {
			write(t, repo, name+"/Dockerfile", "FROM alpine\n")
			write(t, repo, ".agent/project.yaml", "box:\n  dockerfile: "+yamlName+"/Dockerfile\"\n")
		}, "Review " + shown + "/Dockerfile, then run:"},
		{"core.hooksPath", nil, func(t *testing.T, repo string) {
			gitInit(t, repo)
			if out, err := exec.Command("git", "-C", repo, "config", "core.hooksPath", name).CombinedOutput(); err != nil {
				t.Fatalf("git config: %v\n%s", err, out)
			}
		}, "core.hooksPath points to " + shown + "."},
		{"box.compose", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
		}, "Service added to " + shown + "/compose.yml"},
		{"a box.compose it refuses", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, name+"/compose.yml", "services: {}\n")
			write(t, repo, ".coopignore", "compose.yml\n")
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
		}, "Could not add services to " + shown + "/compose.yml"},
		{"a project.yaml it cannot check network access with", nil, func(t *testing.T, repo string) {
			write(t, repo, ".agent/project.yaml", yamlName+"\": true\n")
		}, `unknown setting "` + shown + `"`},
		{"the project's own Compose file", nil, func(t *testing.T, repo string) {
			write(t, repo, name+"/compose.yml", "services: {}\n")
		}, "Services: " + shown + "/compose.yml"},
		{"the project's own Compose file beside its Dockerfile", nil, func(t *testing.T, repo string) {
			write(t, repo, name+"/Dockerfile", "FROM alpine\n")
			write(t, repo, name+"/compose.yml", "services: {}\n")
		}, "Services:   " + shown + "/compose.yml"},
		{"a box.compose whose service name is taken", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, name+"/compose.yml", "services:\n  db:\n    image: mysql:8\n")
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
		}, "Review " + shown + "/compose.yml before adding"},
		{"a box.compose that already has the service", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
			repoApp, _ := initApp(t, repo)
			if code, err := repoApp.cmdInit([]string{"--services", "postgres"}); code != 0 || err != nil {
				t.Fatalf("first coop init --services = (%d, %v)", code, err)
			}
		}, "Services are already configured in " + shown + "/compose.yml."},
		{"a box.compose it cannot read", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, name+"/compose.yml", "services: [\n")
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
		}, "Fix " + shown + "/compose.yml, then run coop init --services again."},
		// A valid file coop's edit cannot follow is coop's limit: no "Fix" for a file that is fine.
		{"a box.compose it cannot place a service in", []string{"--services", "postgres"}, func(t *testing.T, repo string) {
			write(t, repo, name+"/compose.yml", "services:\n    web:\n        image: nginx:alpine\n")
			write(t, repo, ".agent/project.yaml", "box:\n  compose: "+yamlName+"/compose.yml\"\n")
		}, "Add the services to " + shown + "/compose.yml by hand."},
	} {
		t.Run(tc.what, func(t *testing.T) {
			repo := initializedProject(t)
			tc.plant(t, repo)
			a, _ := initApp(t, repo)
			var code int
			out := captureTerminal(t, func() { code = reportExit(a.cmdInit(tc.args)) })
			if !strings.Contains(out, tc.want) {
				t.Errorf("exited %d without %q:\n%s", code, tc.want, out)
			}
			if strings.Contains(out, "evil\x1b") || strings.Contains(out, "\nfake") {
				t.Errorf("printed the name unescaped:\n%s", out)
			}
		})
	}
}

// A monorepo's first run names the subprojects it found, each with its own task queue, instead of
// claiming the one queue a single project has. A box can name the folders, so they are escaped.
func TestInitNamesTheSubprojectsItFound(t *testing.T) {
	for _, tc := range []struct {
		members []string
		want    string
	}{
		{[]string{"web", "api", "deep/nested"}, "\n  Subprojects, each with its own task queue: api, deep/nested, web\n"},
		{[]string{"api", "evil\x1b[2J\nfake"}, "\n  Subprojects, each with its own task queue: api, evil\\u001B[2J\\u000Afake\n"},
	} {
		t.Run(tc.members[0], func(t *testing.T) {
			hermeticGit(t)
			repo := t.TempDir()
			gitInit(t, repo)
			for _, member := range tc.members {
				if err := os.MkdirAll(filepath.Join(repo, filepath.FromSlash(member), ".agent"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			a, _ := initApp(t, repo)
			signIn(t, a, "codex")
			var code int
			out := captureTerminal(t, func() { code = reportExit(a.cmdInit(nil)) })
			if code != 0 {
				t.Fatalf("cmdInit = %d:\n%s", code, out)
			}
			if !strings.Contains(out, "✓ co:op project created\n  Codex has instructions, skills, and task queues.\n") || !strings.Contains(out, tc.want) {
				t.Errorf("the result does not name the subprojects as %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "one task queue") || strings.Contains(out, "evil\x1b") {
				t.Errorf("the result claims one queue or prints a name unescaped:\n%s", out)
			}
		})
	}
}

// yaml.v3 lists one problem a line. An honest typo in project.yaml keeps its problem on a line of its
// own in init's failure, and a line break inside a key a box chose starts none.
func TestInitKeepsEachYAMLProblemOnItsOwnLine(t *testing.T) {
	hermeticGit(t)
	repo := initializedProject(t)
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("fo: true\n\"a\\nfake\\e[2J\": true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, _ := initApp(t, repo)
	out := captureTerminal(t, func() { _ = reportExit(a.cmdInit(nil)) })
	if !strings.Contains(out, "\n        line 1: unknown setting \"fo\"") || !strings.Contains(out, "\n        line 2: unknown setting ") {
		t.Errorf("each yaml problem is not on a line of its own:\n%s", out)
	}
	if strings.Contains(out, "\nfake") || strings.Contains(out, "\x1b[2J") {
		t.Errorf("a key's own line break or escape reached the terminal:\n%q", out)
	}
}

// initTreeChange names an entry that differs between two snapshots of a tree, or is "" when none does.
func initTreeChange(before, after map[string]initTreeEntry) string {
	for name := range after {
		if _, ok := before[name]; !ok {
			return name
		}
	}
	for name, want := range before {
		got, ok := after[name]
		if !ok || !os.SameFile(want.info, got.info) || want.info.Mode() != got.info.Mode() || want.data != got.data || want.link != got.link {
			return name
		}
	}
	return ""
}

// The remedy follows the refusal: a file .coopignore hides is fixed by no longer hiding it, a path
// that leads to a hidden file or is not a regular file by fixing the path, anything else possibly by
// permissions.
func TestInitFixMatchesTheRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{scaffold.HiddenFile{File: ".agent/project.yaml"}, "Stop hiding .agent/project.yaml in .coopignore, then run coop init again."},
		{scaffold.HiddenFile{File: ".agent/project.yaml", LeadsTo: "secrets/project.yaml"}, "Fix the path, then run coop init again."},
		{fmt.Errorf("create: %w", scaffold.ErrNotRegular), "Fix the path, then run coop init again."},
		{fs.ErrPermission, "Fix the path or permissions, then run coop init again."},
	} {
		if got := initFix(tc.err); got != tc.want {
			t.Errorf("initFix(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// On an initialized project, --services together with --agents or --stack must still add the
// services: the re-init those options ask for writes nothing it would clobber, so it alone could
// never add a service or its network rule.
func TestInitServicesWithOtherOptionsStillAddServices(t *testing.T) {
	for _, extra := range [][]string{{"--agents", "claude"}, {"--stack", "asdf"}} {
		t.Run(extra[0], func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv(box.ServiceStateRootEnv, t.TempDir())
			hermeticGit(t)
			repo := t.TempDir()
			gitInit(t, repo)
			if extra[0] == "--stack" {
				if err := os.WriteFile(filepath.Join(repo, ".tool-versions"), []byte("nodejs 22.11.0\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			a := initAppOnDocker(repo, t.TempDir())
			for _, args := range [][]string{nil, append([]string{"--services", "postgres"}, extra...)} {
				captureStderr(t, func() {
					if code, err := a.cmdInit(args); code != 0 || err != nil {
						t.Fatalf("coop init %v = (%d, %v)", args, code, err)
					}
				})
			}
			compose, err := os.ReadFile(filepath.Join(repo, ".agent", "compose.yml"))
			if err != nil || !strings.Contains(string(compose), "postgres") {
				t.Fatalf("--services postgres %s added no service (err %v):\n%s", extra[0], err, compose)
			}
			access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
			if err != nil || access.Pending == nil {
				t.Fatalf("--services postgres %s asked for no service access (err %v)", extra[0], err)
			}
		})
	}
}

// Without git on PATH, "Run git init" and "Fix the temporary-directory permissions" cannot help:
// init outside a repository and doctor both name the missing program, before any write.
func TestInitAndDoctorNameAMissingGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	repo := t.TempDir()
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: repo}, rt: recordingRuntime(t, filepath.Join(t.TempDir(), "calls")), rtSet: true}
	for command, run := range map[string]func([]string) (int, error){"coop init": a.cmdInit, "coop doctor": a.cmdDoctor} {
		var code int
		var err error
		out := captureStderr(t, func() { code, err = run(nil) })
		if err != nil {
			out += err.Error()
		}
		if code != 1 || err == nil || !strings.Contains(out, "Git is not installed") || !strings.Contains(out, "Install Git, then run "+command+" again.") {
			t.Errorf("%s = %d, %v:\n%s", command, code, err, out)
		}
	}
	if left, err := os.ReadDir(repo); err != nil || len(left) != 0 {
		t.Errorf("init wrote %v, %v", left, err)
	}
}

// Every launch refuses a project file that does not load, so coop init beside one says that and
// fails, whether it set the project up now or before. It still adds the missing files.
func TestInitFailsBesideABrokenProjectFile(t *testing.T) {
	repo := initRepo(t)
	const body = "box:\n  egres: open\n"
	writeTaskFile(t, filepath.Join(repo, project.File), body)
	cfg := freshConfig(t)
	cfg.RepoOverride = repo
	for _, run := range []string{"first", "second"} {
		var code int
		out := captureTerminal(t, func() {
			var err error
			code, err = (&app{cfg: cfg}).cmdInit(nil)
			code = reportExit(code, err)
		})
		if code != 1 || !strings.Contains(out, "No box can start here until "+project.File+" is fixed") || !strings.Contains(out, `unknown setting "egres"`) {
			t.Errorf("%s run: exit %d, want 1 and the broken file named:\n%s", run, code, out)
		}
		for _, wrong := range []string{"project created", "project updated", "Network access is filtered", "coop loop"} {
			if strings.Contains(out, wrong) {
				t.Errorf("%s run says %q beside a broken file:\n%s", run, wrong, out)
			}
		}
	}
	if !pathExists(filepath.Join(repo, ".agent", "tasks", "README.md")) {
		t.Error("the missing project files were not added")
	}
	if got, err := os.ReadFile(filepath.Join(repo, project.File)); err != nil || string(got) != body {
		t.Errorf("the project file changed: %q, %v", got, err)
	}
}

// The offer says where the replaced file stays: in Git, or beside the new one when Git has no copy. A no
// is remembered until the recipe on offer changes.
func TestInitDockerfileOfferKeepsTheOldFileAndRemembersANo(t *testing.T) {
	old, err := os.ReadFile("../scaffold/testdata/oldrecipe/v20.1.0-php")
	if err != nil {
		t.Fatal(err)
	}
	repo := reinitProject(t)
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	state := t.TempDir()
	const question = "Write .agent/Dockerfile again?"
	offer := func(answer string) string {
		t.Helper()
		initInput = strings.NewReader(answer)
		t.Cleanup(func() { initInput = nil })
		a, _ := initApp(t, repo)
		a.cfg.LocalDir = state
		out, code, err := runInit(t, a)
		if code != 0 || err != nil {
			t.Fatalf("init = (%d, %v)\n%s", code, err, out)
		}
		return out
	}
	write(".tool-versions", "php 8.4.1\n")
	write(".agent/Dockerfile", string(old))
	if out := offer(""); !strings.Contains(out, question) {
		t.Fatalf("the first run did not ask:\n%s", out)
	}
	if out := offer("n\n"); !strings.Contains(out, question) {
		t.Fatalf("no answer was remembered as a no:\n%s", out)
	}
	if out := offer("y\n"); strings.Contains(out, question) || !strings.Contains(out, "rm .agent/Dockerfile && coop init") {
		t.Fatalf("a declined offer came back, or its commands are gone:\n%s", out)
	}
	// Another tool changes the recipe on offer.
	write(".tool-versions", "php 8.4.1\nruby 3.3.6\n")
	write(".agent/Dockerfile.old", "mine")
	if out := offer("y\n"); !strings.Contains(out, "co:op keeps it as .agent/Dockerfile.old2.") {
		t.Fatalf("the offer does not name the copy:\n%s", out)
	}
	for rel, want := range map[string]string{".agent/Dockerfile.old": "mine", ".agent/Dockerfile.old2": string(old)} {
		if got, err := os.ReadFile(filepath.Join(repo, rel)); err != nil || string(got) != want {
			t.Errorf("%s = %q (%v)", rel, got, err)
		}
	}
	// A committed file needs no copy.
	write(".agent/Dockerfile", string(old))
	for _, args := range [][]string{{"add", "-f", ".agent/Dockerfile"}, {"commit", "-q", "--no-verify", "-m", "box"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if out := offer("y\n"); !strings.Contains(out, "Your last commit has the current file.") {
		t.Fatalf("the offer does not say the file is committed:\n%s", out)
	}
	if copies, _ := filepath.Glob(filepath.Join(repo, ".agent/Dockerfile.old*")); len(copies) != 2 {
		t.Errorf("copies = %q, want the two from before", copies)
	}
	if !scaffold.Stock(repo, ".agent/Dockerfile") {
		t.Error("the committed file was not replaced")
	}
}

// A project an earlier co:op set up keeps that recipe until its owner says yes to this one's. Any other
// answer, or nobody to ask, leaves the file and gives the commands.
func TestInitOffersToWriteAnEarlierDockerfileAgain(t *testing.T) {
	old, err := os.ReadFile("../scaffold/testdata/oldrecipe/v20.1.0-php")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		answer   string
		terminal bool
		rewrite  bool
	}{
		"yes":         {"y\n", true, true},
		"enter":       {"\n", true, false},
		"no terminal": {"", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := reinitProject(t)
			for rel, body := range map[string]string{".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": string(old)} {
				if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.terminal {
				initInput = strings.NewReader(tc.answer)
				t.Cleanup(func() { initInput = nil })
			}
			a, _ := initApp(t, repo)
			out, code, err := runInit(t, a)
			if code != 0 || err != nil {
				t.Fatalf("init = (%d, %v)\n%s", code, err, out)
			}
			got, err := os.ReadFile(filepath.Join(repo, ".agent/Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if scaffold.Stock(repo, ".agent/Dockerfile") != tc.rewrite || (string(got) == string(old)) == tc.rewrite {
				t.Errorf("rewritten = %v, want %v:\n%s", string(got) != string(old), tc.rewrite, got)
			}
			if want := "run rm .agent/Dockerfile && coop init --stack asdf && coop build."; strings.Contains(out, want) == tc.rewrite {
				t.Errorf("the result names the commands: %v, want %v:\n%s", tc.rewrite, !tc.rewrite, out)
			}
		})
	}
}
