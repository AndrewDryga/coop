package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/scaffold"
)

func TestInitHookReviewCoversKeptHooks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	const hook = ".githooks/pre-push"
	a, repo := planFixture{agent: "claude", files: map[string]string{hook: "one\n"}}.build(t)
	if err := os.Chmod(filepath.Join(repo, hook), 0755); err != nil {
		t.Fatal(err)
	}
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if !slices.ContainsFunc(plan.Effects, func(e initEffectJSON) bool { return e.Kind == "git_hook" && strings.Contains(e.Detail, hook) }) {
		t.Fatal("existing executable was omitted from review")
	}
	writeSetupFile(t, repo, hook, "two\n")
	var apply initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json"}, &apply); code != 1 || !apply.Stale || apply.Applied || apply.Plan == nil || apply.Plan.Digest == plan.Digest {
		t.Fatal("same-size edit did not retire approval")
	}
	if _, set, err := scaffold.ReadHooksPath(repo); err != nil || set {
		t.Fatal("applied stale Git config")
	}
}

func TestInitHookActivationRechecksFiles(t *testing.T) {
	hermeticGit(t)
	for _, change := range []string{"add", "remove", "replace", "mode", "link", "target", "folder link", "config", "empty config", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			const hook = ".githooks/prepare-commit-msg"
			a, repo := planFixture{agent: "claude", files: map[string]string{
				".githooks/": "", "tools/one/sub/": "", "tools/two/sub/": "", "tools/one/gate": "one", "tools/two/gate": "one",
			}, links: map[string]string{hook: "../tools/current/../gate", "tools/current": "one/sub"}}.build(t)
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			if !slices.ContainsFunc(plan.Effects, func(e initEffectJSON) bool { return e.Hooks != nil }) {
				t.Fatal("valid linked hook was not planned")
			}
			if _, err := a.scaffoldProject(repo, initChoices{langs: plan.Detected.Stacks, deferHooks: true}); err != nil {
				t.Fatal(err)
			}
			if _, set, err := scaffold.ReadHooksPath(repo); err != nil || set {
				t.Fatal("enabled hooks before verification")
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			link := func(name, target string) {
				file := filepath.Join(repo, name)
				must(os.Remove(file))
				must(os.Symlink(target, file))
			}
			pre := filepath.Join(repo, ".githooks/pre-commit")
			switch change {
			case "add":
				writeSetupFile(t, repo, ".githooks/post-checkout", "extra")
			case "remove":
				must(os.Remove(pre))
			case "replace":
				writeSetupFile(t, repo, ".githooks/pre-commit", "another")
			case "mode":
				must(os.Chmod(pre, 0644))
			case "link":
				link(hook, "../tools/one/gate")
			case "target":
				writeSetupFile(t, repo, "tools/one/gate", "two")
			case "folder link":
				link("tools/current", "two/sub")
			case "config":
				projectGit(t, repo, "config", "core.hooksPath", "my-hooks")
			case "empty config":
				projectGit(t, repo, "config", "core.hooksPath", "")
			}
			err := plan.activateHooks(repo)
			if (err == nil) != (change == "unchanged") {
				t.Fatalf("unexpected activation: %v", err)
			}
			value, set, err := scaffold.ReadHooksPath(repo)
			if err != nil || set != (change == "unchanged" || change == "config" || change == "empty config") || change == "config" && value != "my-hooks" || change == "empty config" && value != "" || change == "unchanged" && value != ".githooks" {
				t.Fatalf("unexpected hooks path %q, set %t: %v", value, set, err)
			}
		})
	}
}

func TestInitHookReviewIncludesLinkedWorktrees(t *testing.T) {
	hermeticGit(t)
	_, repo := planFixture{}.build(t)
	projectGit(t, repo, "-c", "user.name=fixture", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "base")
	tree := filepath.Join(filepath.Dir(repo), "linked")
	projectGit(t, repo, "worktree", "add", "--detach", tree)
	t.Cleanup(func() { os.RemoveAll(tree) })
	writeSetupFile(t, tree, ".githooks/pre-commit", "before")
	var p initPlanJSON
	p.reviewHooks(repo)
	if len(p.Effects) == 0 {
		t.Fatal("no hook review")
	}
	writeSetupFile(t, tree, ".githooks/pre-commit", "after!")
	if p.activateHooks(repo) == nil {
		t.Fatal("ignored a changed sibling hook")
	}
	var linked initPlanJSON
	linked.reviewHooks(tree)
	if len(linked.Effects) == 0 || linked.activateHooks(tree) != nil {
		t.Fatal("unchanged linked worktree could not apply")
	}
}

func TestInitHookExternalLinkKeepsSetupAvailable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{".githooks/": ""}, links: map[string]string{".githooks/prepare-commit-msg": filepath.Join(t.TempDir(), "outside")}}.build(t)
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	var apply initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json"}, &apply); code != 0 || !apply.Applied || len(apply.Notices) == 0 {
		t.Fatalf("cannot apply remaining files: %d", code)
	}
	if _, set, err := scaffold.ReadHooksPath(repo); err != nil || set {
		t.Fatal("unverified link was activated")
	}
	var next initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &next)
	if len(next.Effects) != 0 || len(next.Changes) != 0 {
		t.Fatal("repeat setup still asks to enable unverifiable hooks")
	}
}

func TestInitHookPathAlreadySet(t *testing.T) {
	for _, path := range []string{"", "  ", ".githooks", "tools/hooks"} {
		t.Run("inherited "+path, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := planFixture{agent: "claude", noGit: true}.build(t)
			projectGit(t, repo, "config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "core.hooksPath", path)
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json", "--git-init"}, &plan)
			if slices.ContainsFunc(plan.Effects, func(e initEffectJSON) bool { return e.Kind == "git_config" }) {
				t.Fatal("offered to change inherited config")
			}
			var applied initApplyJSON
			if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json", "--git-init"}, &applied); code != 0 || !applied.Applied {
				t.Fatalf("apply exit %d", code)
			}
			if got, set, err := scaffold.ReadHooksPath(repo); err != nil || !set || got != path {
				t.Fatalf("inherited %q became %q (%v, %v)", path, got, set, err)
			}
			if strings.Contains(strings.ToLower(gitConfigText(t, repo)), "hookspath") {
				t.Fatal("pinned an inherited setting in local config")
			}
		})
	}
}

func TestInitHookReviewRoot(t *testing.T) {
	hermeticGit(t)
	_, repo := planFixture{files: map[string]string{"nested/": "", ".githooks/post-commit": "one"}}.build(t)
	sub := filepath.Join(repo, "nested")
	var plan initPlanJSON
	plan.reviewHooks(sub)
	writeSetupFile(t, repo, ".githooks/post-commit", "two")
	if plan.activateHooks(sub) == nil {
		t.Fatal("accepted a changed hook at the enclosing worktree root")
	}
}

func TestInitHookAmbientCheckoutDoesNotRedirectSetup(t *testing.T) {
	hermeticGit(t)
	_, other := planFixture{hooks: "other-hooks"}.build(t)
	_, repo := planFixture{}.build(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_CONFIG", filepath.Join(other, ".git", "config"))
	empty := t.TempDir()
	if out, err := gitInitFolder(empty, "--template=").CombinedOutput(); err != nil || !pathExists(filepath.Join(empty, ".git", "config")) {
		t.Fatalf("redirected init: %s %v", out, err)
	}
	var plan initPlanJSON
	plan.reviewHooks(repo)
	if len(plan.Effects) == 0 || plan.activateHooks(repo) != nil {
		t.Fatal("could not activate in the reviewed checkout")
	}
	if scaffold.HooksPath(repo) != ".githooks" || scaffold.HooksPath(other) != "other-hooks" {
		t.Fatal("changed another checkout's hook setting")
	}
}

func TestInitHookRedirectedWorktreeHoldsActivation(t *testing.T) {
	hermeticGit(t)
	_, repo := planFixture{}.build(t)
	projectGit(t, repo, "config", "core.worktree", t.TempDir())
	var plan initPlanJSON
	plan.reviewHooks(repo)
	if plan.heldHooks == nil || len(plan.Effects) != 0 {
		t.Fatal("did not hold unverified effective worktree")
	}
}
