package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/shellword"
)

// pinToolsProject sets up a Go project whose box lacks Go with --pin-tools, which adds the
// golang line to .tool-versions. It returns what apply printed.
func pinToolsProject(t *testing.T, a *app) initApplyJSON {
	t.Helper()
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json", "--pin-tools"}, &plan)
	if slices.Contains(plan.Git.Uncommitted, ".tool-versions") {
		t.Fatalf("the plan lists .tool-versions before setup pinned it: %v", plan.Git.Uncommitted)
	}
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json", "--pin-tools"}, &applied); code != 0 || !applied.Applied {
		t.Fatalf("apply = exit %d, %+v", code, applied)
	}
	return applied
}

// --pin-tools edits the project's own .tool-versions, and the box Dockerfile setup writes is
// built from it. So the pinned file is listed and committed with the setup files, by apply, by
// the plan and by --commit alike, and a first fork gets the pins.
func TestInitCommitHoldsAToolVersionsSetupPinned(t *testing.T) {
	for _, tc := range []struct {
		name string
		// committed is whether the last commit has the project's .tool-versions.
		committed bool
		before    string
	}{
		{"a committed file", true, "nodejs 26.0.0\n"},
		{"a committed file with no last line end", true, "nodejs 26.0.0"},
		{"a file that was never committed", false, "nodejs 26.0.0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": tc.before}}.build(t)
			projectGit(t, repo, "add", "go.mod")
			if tc.committed {
				projectGit(t, repo, "add", ".tool-versions")
			}
			projectGit(t, repo, "commit", "-qm", "Start")
			applied := pinToolsProject(t, a)
			want := strings.TrimRight(tc.before, "\n") + "\ngolang 1.26.5\n"
			if data, _ := os.ReadFile(filepath.Join(repo, ".tool-versions")); string(data) != want {
				t.Fatalf(".tool-versions = %q, want %q", data, want)
			}
			if !slices.Contains(applied.Uncommitted, ".tool-versions") {
				t.Fatalf("apply does not list the .tool-versions it pinned: %v", applied.Uncommitted)
			}
			// The plan asked later, without the option, lists the same files under the same digest.
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			if !slices.Equal(plan.Git.Uncommitted, applied.Uncommitted) || plan.Git.UncommittedDigest != applied.UncommittedDigest {
				t.Fatalf("the plan lists %v (%s), apply listed %v (%s)", plan.Git.Uncommitted, plan.Git.UncommittedDigest, applied.Uncommitted, applied.UncommittedDigest)
			}
			var done initCommitJSON
			if code := runInitJSON(t, a, []string{"--commit", plan.Git.UncommittedDigest, "--json"}, &done); code != 0 || !done.Committed || !slices.Contains(done.Paths, ".tool-versions") {
				t.Fatalf("commit = exit %d, %+v", code, done)
			}
			if got := projectGit(t, repo, "show", "HEAD:.tool-versions"); got+"\n" != want {
				t.Errorf("the commit holds .tool-versions %q, want %q", got, want)
			}
			if status := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); status != "" {
				t.Errorf("status after the commit:\n%s", status)
			}
			// Committed, the file is the project's own again: an edit to it is not a setup file.
			writeSetupFile(t, repo, ".tool-versions", want+"ruby 3.4.0\n")
			var after initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &after)
			if len(after.Git.Uncommitted) != 0 {
				t.Errorf("an edit the person made is listed as a setup file: %v", after.Git.Uncommitted)
			}
		})
	}
}

// A .tool-versions setup did not pin is the project's own file, whatever the person did to it: it
// is never listed, and the commit leaves it as it was.
func TestInitCommitLeavesAToolVersionsSetupDidNotPin(t *testing.T) {
	for _, tc := range []struct {
		name, edited string
	}{
		{"another line edited", "nodejs 27.0.0\ngolang 1.26.5\n"},
		{"another version of the tool added", "nodejs 26.0.0\ngolang 1.25.0\n"},
		{"a line added after the pin", "nodejs 26.0.0\ngolang 1.26.5\nruby 3.4.0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "nodejs 26.0.0\n"}}.build(t)
			projectGit(t, repo, "add", "go.mod", ".tool-versions")
			projectGit(t, repo, "commit", "-qm", "Start")
			writeSetupFile(t, repo, ".tool-versions", tc.edited)
			applied := setUpProject(t, a)
			if len(applied.Uncommitted) == 0 || slices.Contains(applied.Uncommitted, ".tool-versions") {
				t.Fatalf("apply lists %v", applied.Uncommitted)
			}
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			if slices.Contains(plan.Git.Uncommitted, ".tool-versions") {
				t.Fatalf("the plan lists a .tool-versions setup did not pin: %v", plan.Git.Uncommitted)
			}
			var done initCommitJSON
			if code := runInitJSON(t, a, []string{"--commit", plan.Git.UncommittedDigest, "--json"}, &done); code != 0 || slices.Contains(done.Paths, ".tool-versions") {
				t.Fatalf("commit = exit %d, %+v", code, done)
			}
			if status := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); status != " M .tool-versions" {
				t.Errorf("status after the commit = %q, want only the person's edit", status)
			}
		})
	}
}

// When the commit is made and the person's index cannot take its entries, the advice names the
// committed paths only: `git reset -- .` would also unstage everything else the person staged.
func TestInitCommitIndexAdviceKeepsOtherStagedChanges(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	projectGit(t, repo, "add", "go.mod")
	projectGit(t, repo, "commit", "-qm", "Start")
	setUpProject(t, a)
	writeSetupFile(t, repo, "staged.go", "package x\n")
	projectGit(t, repo, "add", "staged.go")
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	head := projectGit(t, repo, "rev-parse", "HEAD")
	// A lock visible before publication stops the commit altogether.
	lock := filepath.Join(repo, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, refused := initRefusal(t, a, "--commit", plan.Git.UncommittedDigest, "--json")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if code != 1 || refused.Cause != "The Git index is locked." || projectGit(t, repo, "rev-parse", "HEAD") != head ||
		projectGit(t, repo, "diff", "--cached", "--name-only") != "staged.go" {
		t.Fatalf("locked index = exit %d, %+v", code, refused)
	}
	// A transient failure only on the live read-tree comes after the
	// commit. The dry-run must still work to justify the printed advice.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := `#!/bin/sh
case " $* " in
  *" read-tree --no-sparse-checkout --no-recurse-submodules -i -m "*) exit 1 ;;
esac
exec ` + shellword.Join([]string{realGit}) + ` "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	code, refused = initRefusal(t, a, "--commit", plan.Git.UncommittedDigest, "--json")
	if code != 1 || refused.Headline != "Committed the setup files, and could not update the index" || projectGit(t, repo, "rev-parse", "HEAD") == head {
		t.Fatalf("commit = exit %d, %+v", code, refused)
	}
	advice := ""
	for _, row := range refused.Rows {
		if strings.HasPrefix(row[1], "Update the index: ") {
			advice = strings.TrimPrefix(row[1], "Update the index: ")
		}
	}
	want := "git reset -- " + shellword.Join(plan.Git.Uncommitted)
	if advice != want || !strings.Contains(advice, " AGENTS.md") || strings.Contains(advice, "staged.go") || strings.HasSuffix(advice, " .") {
		t.Fatalf("advice = %q, want %q", advice, want)
	}
	// The advice, run as printed, records the setup files as committed and keeps what was staged.
	run := exec.Command("sh", "-c", advice)
	run.Dir = repo
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", advice, err, out)
	}
	if status := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); status != "A  staged.go" {
		t.Errorf("status after the advice = %q, want only the staged file", status)
	}
}

func TestInitCommitPreservesConcurrentStagedSetup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	projectGit(t, repo, "add", "go.mod")
	projectGit(t, repo, "commit", "-qm", "Start")
	setUpProject(t, a)
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	head := projectGit(t, repo, "rev-parse", "HEAD")
	beforeSetupStore = func() {
		writeSetupFile(t, repo, "AGENTS.md", "other staged\n")
		projectGit(t, repo, "add", "AGENTS.md")
		writeSetupFile(t, repo, "AGENTS.md", "editor save\n")
	}
	t.Cleanup(func() { beforeSetupStore = nil })
	code, refused := initRefusal(t, a, "--commit", plan.Git.UncommittedDigest, "--json")
	if code != 1 || projectGit(t, repo, "rev-parse", "HEAD") != head {
		t.Fatalf("commit = exit %d, %+v", code, refused)
	}
	if staged := projectGit(t, repo, "show", ":AGENTS.md"); staged != "other staged" {
		t.Fatalf("staged = %q", staged)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "AGENTS.md")); err != nil || string(b) != "editor save\n" {
		t.Fatalf("working copy = %q, %v", b, err)
	}
	for _, row := range refused.Rows {
		if strings.Contains(row[1], "git reset") {
			t.Fatalf("advice could discard newer staging: %v", row)
		}
	}
}

func TestInitCommitPreservesStagingWhenWorktreeMatchesHead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	setUpProject(t, a)
	projectGit(t, repo, "add", ".")
	projectGit(t, repo, "commit", "-qm", "Start")
	head := projectGit(t, repo, "rev-parse", "HEAD")
	writeSetupFile(t, repo, "AGENTS.md", "staged only\n")
	projectGit(t, repo, "add", "AGENTS.md")
	projectGit(t, repo, "restore", "--source=HEAD", "--worktree", "AGENTS.md")
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if code, refusal := initRefusal(t, a, "--commit", plan.Git.UncommittedDigest, "--json"); code != 1 || refusal.Headline != "No setup files to commit" || projectGit(t, repo, "rev-parse", "HEAD") != head {
		t.Fatalf("expected no empty commit: %d %+v", code, refusal)
	}
	writeSetupFile(t, repo, ".agent/project.yaml", "name: next\n")
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	var done initCommitJSON
	if code := runInitJSON(t, a, []string{"--commit", plan.Git.UncommittedDigest, "--json"}, &done); code != 0 || !slices.Equal(done.Paths, []string{".agent/project.yaml"}) {
		t.Fatalf("commit = %d, %+v", code, done)
	}
	if projectGit(t, repo, "show", ":AGENTS.md") != "staged only" || projectGit(t, repo, "diff", "--cached", "--name-only") != "AGENTS.md" {
		t.Fatal("staged edit lost")
	}
}

func TestInitCommitBindsBranchAtPrompt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := planFixture{agent: "claude", files: map[string]string{"go.mod": "module x\n"}}.build(t)
	projectGit(t, repo, "add", "go.mod")
	projectGit(t, repo, "commit", "-qm", "Start")
	setUpProject(t, a)
	before := currentSetupBase(repo)
	setup, err := a.uncommittedSetupFiles(repo)
	if err != nil || len(setup.paths) == 0 {
		t.Fatalf("setup preview: %v %v", setup.paths, err)
	}
	projectGit(t, repo, "switch", "-qc", "other")
	if _, err := a.commitPaths(repo, initPreview{}, &setup, setupCommitMessage, before); err != errSetupCheckoutChanged || projectGit(t, repo, "rev-parse", "HEAD") != before.head {
		t.Fatalf("expected refusal on switched branch: %v", err)
	}
}
