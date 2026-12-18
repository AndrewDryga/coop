package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const neverCommittedHeadline = "A fork's box cannot be built until .tool-versions is committed"

// planNotice is the plan's notice with that headline, or nil.
func planNotice(plan initPlanJSON, headline string) *initNoticeJSON {
	for _, n := range plan.Notices {
		if n.Headline == headline {
			return &n
		}
	}
	return nil
}

// runNoticeCommand runs the command a notice's action carries, as printed, in the project. The
// project's commit hooks are turned off: setup points Git at .githooks, and this test is not
// about them.
func runNoticeCommand(t *testing.T, repo, action string) {
	t.Helper()
	command, found := strings.CutPrefix(action, "Commit it: ")
	if !found {
		t.Fatalf("action = %q, want a command after \"Commit it: \"", action)
	}
	run := exec.Command("sh", "-c", command)
	run.Dir = repo
	run.Env = append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null")
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
}

// The box Dockerfile setup writes copies .tool-versions, and a fork starts from the last commit.
// A .tool-versions the person wrote and never committed is their own file, so coop init --commit
// leaves it out, and the plan says so with the command that commits that one file.
func TestInitPlanSaysAToolVersionsWasNeverCommitted(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"README.md": "# x\n", ".tool-versions": "nodejs 26.0.0\n"}}.build(t)
	projectGit(t, repo, "add", "README.md")
	projectGit(t, repo, "commit", "-qm", "Start")
	want := initNoticeJSON{
		Headline: neverCommittedHeadline,
		Reason:   "The box Dockerfile copies .tool-versions, and a fork starts from the last commit, which does not have the file.",
		Action:   `Commit it: git add .tool-versions && git commit -m "Add .tool-versions" -- .tool-versions`,
	}
	// Before setup, the plan creates the Dockerfile that copies the file.
	var before initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &before)
	if got := planNotice(before, neverCommittedHeadline); got == nil || *got != want {
		t.Fatalf("the plan before setup: notices %+v, want %+v", before.Notices, want)
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", before.Digest, "--json"}, &applied); code != 0 || !applied.Applied {
		t.Fatalf("apply = exit %d, %+v", code, applied)
	}
	// The file is not setup's: no list holds it, and the commit of the setup files leaves it out.
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if slices.Contains(applied.Uncommitted, ".tool-versions") || slices.Contains(plan.Git.Uncommitted, ".tool-versions") {
		t.Fatalf("the person's own .tool-versions is listed as a setup file: %v, %v", applied.Uncommitted, plan.Git.Uncommitted)
	}
	if got := planNotice(plan, neverCommittedHeadline); got == nil || *got != want {
		t.Fatalf("the plan after setup: notices %+v, want %+v", plan.Notices, want)
	}
	var done initCommitJSON
	if code := runInitJSON(t, a, []string{"--commit", plan.Git.UncommittedDigest, "--json"}, &done); code != 0 || !done.Committed || slices.Contains(done.Paths, ".tool-versions") {
		t.Fatalf("commit = exit %d, %+v", code, done)
	}
	if status := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); status != "?? .tool-versions" {
		t.Fatalf("status after the setup commit = %q, want the person's file left untracked", status)
	}
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if got := planNotice(plan, neverCommittedHeadline); got == nil || *got != want {
		t.Fatalf("the plan after the setup commit: notices %+v, want %+v", plan.Notices, want)
	}
	// The command, run as printed, commits that file and nothing else that is staged.
	writeSetupFile(t, repo, "staged.go", "package x\n")
	projectGit(t, repo, "add", "staged.go")
	runNoticeCommand(t, repo, want.Action)
	if got := projectGit(t, repo, "show", "--name-only", "--format=", "HEAD"); got != ".tool-versions" {
		t.Fatalf("the command committed %q, want only .tool-versions", got)
	}
	if status := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); status != "A  staged.go" {
		t.Fatalf("status after the command = %q, want only the staged file", status)
	}
	var after initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &after)
	if got := planNotice(after, neverCommittedHeadline); got != nil {
		t.Fatalf("the notice stays after the file is committed: %+v", got)
	}
	// A later edit changes the versions a fork builds, and the fork's box still builds.
	writeSetupFile(t, repo, ".tool-versions", "nodejs 27.0.0\n")
	runInitJSON(t, a, []string{"--plan", "--json"}, &after)
	if got := planNotice(after, neverCommittedHeadline); got != nil {
		t.Fatalf("an edit to a committed file gets the notice: %+v", got)
	}
}

// A file the project ignores is added only when forced, so the command says -f.
func TestInitPlanToolVersionsNoticeForcesAnIgnoredFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{".gitignore": ".tool-versions\n", ".tool-versions": "nodejs 26.0.0\n"}}.build(t)
	projectGit(t, repo, "add", ".gitignore")
	projectGit(t, repo, "commit", "-qm", "Start")
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	got := planNotice(plan, neverCommittedHeadline)
	if want := `Commit it: git add -f .tool-versions && git commit -m "Add .tool-versions" -- .tool-versions`; got == nil || got.Action != want {
		t.Fatalf("notices %+v, want the action %q", plan.Notices, want)
	}
	runNoticeCommand(t, repo, got.Action)
	if held := projectGit(t, repo, "show", "HEAD:.tool-versions"); held != "nodejs 26.0.0" {
		t.Fatalf("the commit holds .tool-versions %q", held)
	}
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if got := planNotice(plan, neverCommittedHeadline); got != nil {
		t.Fatalf("the notice stays after the file is committed: %+v", got)
	}
}

// No notice where a fork's box does not need the file from a commit: the last commit has it, the
// box Dockerfile does not copy it, the folder has no repository yet, or setup pinned it and
// coop init --commit commits it.
func TestInitPlanToolVersionsNoticeOnlyWhenAForkLacksTheFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	t.Run("the last commit has the file", func(t *testing.T) {
		a, repo := planFixture{agent: "claude", files: map[string]string{".tool-versions": "nodejs 26.0.0\n"}}.build(t)
		projectGit(t, repo, "add", ".tool-versions")
		projectGit(t, repo, "commit", "-qm", "Start")
		var plan initPlanJSON
		runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
		if got := planNotice(plan, neverCommittedHeadline); got != nil {
			t.Fatalf("notice = %+v", got)
		}
	})
	t.Run("the project's own Dockerfile does not copy the file", func(t *testing.T) {
		a, repo := planFixture{agent: "claude", files: map[string]string{
			".tool-versions": "nodejs 26.0.0\n", ".agent/Dockerfile": "FROM coop-box\nRUN true\n", "README.md": "# x\n",
		}}.build(t)
		projectGit(t, repo, "add", "README.md")
		projectGit(t, repo, "commit", "-qm", "Start")
		var plan initPlanJSON
		runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
		if got := planNotice(plan, neverCommittedHeadline); got != nil {
			t.Fatalf("notice = %+v", got)
		}
	})
	t.Run("no repository yet", func(t *testing.T) {
		a, _ := planFixture{agent: "claude", noGit: true, args: []string{"--git-init"}, files: map[string]string{".tool-versions": "nodejs 26.0.0\n"}}.build(t)
		var plan initPlanJSON
		runInitJSON(t, a, []string{"--plan", "--json", "--git-init"}, &plan)
		if got := planNotice(plan, neverCommittedHeadline); got != nil || !plan.Ready {
			t.Fatalf("ready %v, notice = %+v", plan.Ready, got)
		}
	})
	t.Run("setup pinned the file", func(t *testing.T) {
		a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "nodejs 26.0.0\n"}}.build(t)
		projectGit(t, repo, "add", "go.mod")
		projectGit(t, repo, "commit", "-qm", "Start")
		pinToolsProject(t, a)
		var plan initPlanJSON
		runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
		if !slices.Contains(plan.Git.Uncommitted, ".tool-versions") {
			t.Fatalf("the pinned file is not listed: %v", plan.Git.Uncommitted)
		}
		if got := planNotice(plan, neverCommittedHeadline); got != nil {
			t.Fatalf("a file coop init --commit commits gets the notice: %+v", got)
		}
	})
}

// --pin-tools never writes through a linked .tool-versions: the write would change the link's
// target, and Git holds the link. The plan asks nothing, pins nothing, and says which lines to
// add to the target, with the option and without it.
func TestInitPlanRefusesToPinThroughALinkedToolVersions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{
		agent: "claude",
		files: map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", "tools/versions": "nodejs 26.0.0\n"},
		links: map[string]string{".tool-versions": "tools/versions"},
	}.build(t)
	projectGit(t, repo, "add", "go.mod", "tools/versions", ".tool-versions")
	projectGit(t, repo, "commit", "-qm", "Start")
	want := initNoticeJSON{
		Headline: "Agents cannot build Go in this project's box",
		Reason:   "The box has no Go toolchain, and .tool-versions is a link, which co:op does not write through.",
		Action:   "Add `golang 1.26.5` to the file .tool-versions links to, then set the project up again.",
	}
	var pinned initPlanJSON
	for _, args := range [][]string{{"--plan", "--json"}, {"--plan", "--json", "--pin-tools"}} {
		var plan initPlanJSON
		if code := runInitJSON(t, a, args, &plan); code != 0 || !plan.Ready {
			t.Fatalf("%v: exit %d, ready %v", args, code, plan.Ready)
		}
		if got := planNotice(plan, want.Headline); got == nil || *got != want || len(plan.Questions) != 0 {
			t.Fatalf("%v: notices %+v, questions %+v, want the notice %+v and no question", args, plan.Notices, plan.Questions, want)
		}
		for _, ch := range plan.Changes {
			if ch.Path == ".tool-versions" || ch.Path == "tools/versions" {
				t.Fatalf("%v: the plan changes %s", args, ch.Path)
			}
		}
		pinned = plan
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", pinned.Digest, "--json", "--pin-tools"}, &applied); code != 0 || !applied.Applied || len(applied.Differences) != 0 {
		t.Fatalf("apply = exit %d, %+v", code, applied)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, "tools", "versions")); string(data) != "nodejs 26.0.0\n" {
		t.Fatalf("setup wrote through the link: the target holds %q", data)
	}
	if target, err := os.Readlink(filepath.Join(repo, ".tool-versions")); err != nil || target != "tools/versions" {
		t.Fatalf("the link is now %q (%v)", target, err)
	}
	if slices.Contains(applied.Uncommitted, ".tool-versions") || slices.Contains(applied.Uncommitted, "tools/versions") {
		t.Fatalf("apply lists the project's own files: %v", applied.Uncommitted)
	}
}
