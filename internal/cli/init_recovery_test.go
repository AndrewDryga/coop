package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/shellword"
)

// Only the post-publication two-tree merge fails. The prepublication
// dry run and signed ref update both succeed.
func interruptSetupMerge(t *testing.T, touch string) func() {
	t.Helper()
	path := os.Getenv("PATH")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	run := shellword.Join([]string{git}) + ` "$@"`
	attempt := ""
	if touch != "" {
		// The owner replaced the index with the same entries between
		// publication and private merge. Let the merge itself succeed.
		attempt = "touch -t 202001010000 " + shellword.Join([]string{touch}) + " && exec " + run
	}
	script := `#!/bin/sh
case " $* " in
  *" read-tree --no-sparse-checkout --no-recurse-submodules -i -m "*)
    ` + attempt + `
    exit 1 ;;
esac
exec ` + run + "\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+path)
	return func() { t.Setenv("PATH", path) }
}

func TestInitRecoversPublishedSetup(t *testing.T) {
	for _, scenario := range []string{"before index", "after index", "restaged", "split", "staged", "branch", "apply unborn"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("GIT_CONFIG_GLOBAL", hostSigningConfig(t))
			t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
			a, repo := planFixture{agent: "codex", files: map[string]string{"go.mod": "module x\n"}}.build(t)
			apply := scenario == "apply unborn"
			if !apply {
				projectGit(t, repo, "add", "go.mod")
				projectGit(t, repo, "commit", "-qm", "Start")
				setUpProject(t, a)
			}
			writeSetupFile(t, repo, "other", "staged\n")
			projectGit(t, repo, "add", "other")
			writeSetupFile(t, repo, "other", "working\n")
			var shared, touch string
			if scenario == "split" {
				projectGit(t, repo, "update-index", "--split-index")
				shared = projectGit(t, repo, "rev-parse", "--shared-index-path")
				if shared == "" {
					t.Fatal("missing shared base")
				}
			}
			if scenario == "restaged" {
				touch = filepath.Join(repo, ".git/index")
			}
			var preview initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &preview)
			args := []string{"--commit", preview.Git.UncommittedDigest, "--sign", "--json"}
			restore := interruptSetupMerge(t, touch)
			if apply {
				args = []string{"--apply", preview.Digest, "--commit-changes", "--sign", "--json"}
				var out initApplyJSON
				if runInitJSON(t, a, args, &out) != 0 || !out.Applied || out.Committed == "" || out.CommitError == "" || len(out.Commit) != 0 {
					t.Fatalf("expected partial publication: %+v", out)
				}
			} else if _, refusal := initRefusal(t, a, args...); !strings.Contains(refusal.Headline, "could not update the index") {
				t.Fatalf("expected index failure: %v", refusal)
			}
			restore()
			if scenario == "after index" {
				// Finish the real install, then simulate a crash between
				// installing the index and deleting the receipt.
				root, err := forkspace.OpenStateRoot(repo, "setup", false)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				files, err := filepath.Glob(filepath.Join(root.Name(), "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("pending setup: %v, %v", files, err)
				}
				body, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				var installed initCommitJSON
				if runInitJSON(t, a, args, &installed) != 0 || !installed.Committed {
					t.Fatal("did not install the index")
				}
				if err := os.WriteFile(files[0], body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			tip := projectGit(t, repo, "rev-parse", "HEAD")
			if !hasSignature(repo, tip) {
				t.Fatal("setup was not signed")
			}
			// Recovery needs no access to the old key and mustn't change files.
			projectGit(t, repo, "config", "--global", "user.signingkey", filepath.Join(t.TempDir(), "gone"))
			writeSetupFile(t, repo, ".agent/project.yaml", "# owner edit\n")
			switch scenario {
			case "staged":
				projectGit(t, repo, "add", ".agent/project.yaml")
			case "branch":
				projectGit(t, repo, "branch", "another")
				projectGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/another")
			}
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			if scenario == "staged" || scenario == "branch" || scenario == "restaged" {
				staged := projectGit(t, repo, "ls-files", "--stage")
				if code, _ := initRefusal(t, a, args...); code == 0 || projectGit(t, repo, "ls-files", "--stage") != staged || projectGit(t, repo, "rev-parse", "HEAD") != tip {
					t.Fatal("replayed across a conflict")
				}
				return
			}
			if apply {
				var out initApplyJSON
				if runInitJSON(t, a, args, &out) != 0 || !out.Applied || out.Committed != tip || out.CommitError != "" || out.Stale {
					t.Fatalf("apply retry did not recover %s: %s %q stale=%v", tip, out.Committed, out.CommitError, out.Stale)
				}
			} else {
				var out initCommitJSON
				if runInitJSON(t, a, args, &out) != 0 || !out.Committed || out.Commit != tip || len(out.Paths) == 0 {
					t.Fatalf("retry did not recover %s: %+v", tip, out)
				}
			}
			if shared != "" && projectGit(t, repo, "rev-parse", "--shared-index-path") != shared {
				t.Fatal("recovery changed the split base")
			}
			if projectGit(t, repo, "rev-parse", "HEAD") != tip || projectGit(t, repo, "diff", "--cached", "--name-only") != "other" ||
				projectGit(t, repo, "show", ":other") != "staged" || projectGit(t, repo, "status", "--short", "--", "other") != "AM other" {
				t.Fatal("recovery changed the commit or other staging")
			}
			if data, err := os.ReadFile(filepath.Join(repo, ".agent/project.yaml")); err != nil || string(data) != "# owner edit\n" {
				t.Fatalf("working file was changed: %q, %v", data, err)
			}
		})
	}
}

func TestInitSetupUncertainBranchUpdate(t *testing.T) {
	for _, mode := range []string{"moved", "unconfirmed", "apply"} {
		t.Run(mode, func(t *testing.T) {
			moved := mode == "moved"
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := planFixture{agent: "codex", files: map[string]string{"go.mod": "module x\n"}}.build(t)
			projectGit(t, repo, "add", "go.mod")
			projectGit(t, repo, "commit", "-qm", "Start")
			base := projectGit(t, repo, "rev-parse", "HEAD")
			var args []string
			if mode == "apply" {
				writeSetupFile(t, repo, "AGENTS.md", "existing work\n")
				var plan initPlanJSON
				runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
				args = []string{"--apply", plan.Digest, "--commit-changes", "--json"}
			} else {
				setup := setUpProject(t, a)
				args = []string{"--commit", setup.UncommittedDigest, "--json"}
			}
			path := os.Getenv("PATH")
			real, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			lock := filepath.Join(repo, ".git", "index.lock")
			action := ""
			run := shellword.Join([]string{real}) + ` "$@"`
			if moved {
				action = run + "\n    echo busy > " + shellword.Join([]string{lock})
			}
			script := `#!/bin/sh
case " $* " in
  *" update-ref -m commit: "*)
    ` + action + `
    exit 1 ;;
esac
exec ` + run + "\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+path)
			if mode == "apply" {
				var out initApplyJSON
				if code := runInitJSON(t, a, args, &out); code != 0 || !out.Applied || out.Committed != "" || len(out.Commit) != 0 || !strings.Contains(out.CommitError, "did not confirm") || projectGit(t, repo, "rev-parse", "HEAD") != base {
					t.Fatalf("uncertain apply offered a new commit: %+v", out)
				}
				return
			}
			_, refusal := initRefusal(t, a, args...)
			t.Setenv("PATH", path)
			tip := projectGit(t, repo, "rev-parse", "HEAD")
			if moved {
				if tip == base || !strings.Contains(refusal.Headline, "checkout changed") {
					t.Fatalf("did not recognize published commit: %s %v", tip, refusal)
				}
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				var retry initCommitJSON
				if runInitJSON(t, a, args, &retry) != 0 || retry.Commit != tip || !retry.Committed {
					t.Fatalf("lost pending commit: %+v", retry)
				}
				return
			}
			if tip != base || !strings.Contains(refusal.Headline, "Could not confirm") {
				t.Fatalf("expected uncertain branch refusal: %s %v", tip, refusal)
			}
			if code, _ := initRefusal(t, a, args...); code != 1 || projectGit(t, repo, "rev-parse", "HEAD") != base {
				t.Fatal("repeated approval moved an unconfirmed branch")
			}
			typedAnswers(t, "y")
			var code int
			out := captureTerminal(t, func() { code = reportExit(a.cmdInit([]string{"--commit"})) })
			if code != 0 || projectGit(t, repo, "rev-parse", "HEAD^") != base {
				t.Fatalf("fresh confirmation failed: %s", out)
			}
		})
	}
}
