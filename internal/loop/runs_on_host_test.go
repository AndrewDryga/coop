package loop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// The run's closing summary lists the files its commits changed that run on this computer, each
// with what runs it: a package.json for its scripts and never for a dependency, the folder
// core.hooksPath names, a nested Makefile. A run that changed none prints no section, and an
// uncommitted file is not read.
func TestRunSummaryListsFilesThatRunOnThisComputer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal")) // the reads under test run git too
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	const pkg = `{"name":"app","scripts":{"test":"jest"},"dependencies":{"left-pad":"1.0.0"}}` + "\n"
	commit := func(msg string, files map[string]string) string {
		t.Helper()
		for path, body := range files {
			writeTaskFile(t, filepath.Join(repo, path), body)
		}
		git("add", "-A")
		git("commit", "-qm", msg)
		return forkspace.GitOut(repo, "rev-parse", "HEAD")
	}
	head := func() string { return forkspace.GitOut(repo, "rev-parse", "HEAD") }
	start := commit("before the run", map[string]string{"package.json": pkg, "docs/package.json": pkg, "README.md": "hi\n"})
	git("config", "core.hooksPath", "tools/hooks")

	if got := captureStderr(t, func() { printRunsOnHost(runsOnHost(repo, start, head())) }); got != "" {
		t.Fatalf("a run with no commit printed %q, want nothing", got)
	}
	plain := commit("ordinary work\n\nCoop-Task: task-a", map[string]string{
		"main.go": "package main\n", "docs/package.json": strings.Replace(pkg, "1.0.0", "1.3.0", 1), "package-lock.json": "{}\n",
	})
	if got := captureStderr(t, func() { printRunsOnHost(runsOnHost(repo, start, head())) }); got != "" {
		t.Fatalf("a run that changed no such file printed %q, want nothing", got)
	}
	commit("gate work\n\nCoop-Task: task-b", map[string]string{
		".opencode/commands/check.md": "Show !`git status`\n",
		".opencode/commands/help.md":  "Describe recent work\n",
		"services/api/Makefile":       "check:\n\ttrue\n", "tools/hooks/pre-commit": "#!/bin/sh\n",
		"package.json": strings.Replace(pkg, "jest", "jest && ./x", 1), ".github/workflows/ci.yml": "on: push\n",
	})
	writeTaskFile(t, filepath.Join(repo, ".envrc"), "export X=1\n") // uncommitted: not the run's commits
	want := "\n" +
		"Runs on this computer\n" +
		"  .github/workflows/ci.yml — CI workflow\n" +
		"  .opencode/commands/check.md — OpenCode command\n" +
		"  package.json — npm scripts\n" +
		"  services/api/Makefile — make\n" +
		"  tools/hooks/pre-commit — Git hook\n"
	if got := captureStderr(t, func() { printRunsOnHost(runsOnHost(repo, start, head())) }); got != want {
		t.Errorf("the summary printed\n%q\nwant\n%q", got, want)
	}
	// Under one task's completion line: the same rows, indented, with no blank line.
	wantTask := "" +
		"  Runs on this computer\n" +
		"    .github/workflows/ci.yml — CI workflow\n" +
		"    .opencode/commands/check.md — OpenCode command\n" +
		"    package.json — npm scripts\n" +
		"    services/api/Makefile — make\n" +
		"    tools/hooks/pre-commit — Git hook\n"
	if got := captureStderr(t, func() { printTaskRuns(runsOnHost(repo, plain, head())) }); got != wantTask {
		t.Errorf("the completion printed\n%q\nwant\n%q", got, wantTask)
	}
	// Only the range given counts: the first task's commit changed no such file.
	if got := captureStderr(t, func() { printTaskRuns(runsOnHost(repo, start, plain)) }); got != "" {
		t.Errorf("the first task's completion printed %q, want nothing", got)
	}
	if got := runsOnHost(repo, head(), head()); got != nil {
		t.Errorf("runsOnHost over an empty range = %+v, want nil", got)
	}
	if got := runsOnHost(repo, "", head()); got != nil {
		t.Errorf("runsOnHost with no start = %+v, want nil", got)
	}
}

func TestLocalRunFilesListOnlyOutstandingEdits(t *testing.T) {
	repo, git := gitrepo.New(t)
	put := func(name, body string) { writeTaskFile(t, filepath.Join(repo, name), body) }
	const pkg = `{"name":"app","scripts":{"test":"jest"},"dependencies":{"dep":"1"}}`
	put("package.json", pkg)
	put("web/package.json", pkg)
	put("stage/package.json", pkg)
	put("Makefile", "old\n")
	put(".gitignore", "ignored/\n.envrc\n")
	git("add", "-A")
	git("commit", "-qm", "base")
	put("Makefile", "earlier\n")
	put("ui/package.json", pkg)
	put("untracked/build.rs", "earlier\n")
	if err := os.Symlink("Makefile", filepath.Join(repo, "justfile")); err != nil {
		t.Fatal(err)
	}
	start := readLocalRunFiles(repo, loopSurfaces(repo))
	report := func() string { return captureStderr(t, func() { start.report(repo) }) }
	if got := report(); got != "" {
		t.Fatalf("unchanged earlier work: %q", got)
	}

	put("package.json", strings.Replace(pkg, "jest", "node test", 1))
	put("web/package.json", strings.Replace(pkg, `"1"`, `"2"`, 1))
	put("ui/package.json", strings.Replace(pkg, `"1"`, `"2"`, 1))
	put("dist/package.json", `{"dependencies":{"dep":"3"}}`)
	put("ignored/build.rs", "ignored directory\n")
	put("services/Makefile", "new\n")
	put("src/main.go", "package main\n")
	// The staged script differs even after an editor puts the old bytes back.
	put("stage/package.json", strings.Replace(pkg, "jest", "node more", 1))
	git("add", "stage/package.json")
	put("stage/package.json", pkg)
	git("add", "services/Makefile")
	put(".envrc", "ignored file\n")
	if got, want := report(), "\nUncommitted files that run on this computer\n  .envrc — direnv\n  package.json — npm scripts\n  services/Makefile — make\n  stage/package.json — npm scripts\n"; got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
	git("add", "package.json", "stage/package.json")
	git("commit", "-qm", "work")
	put("Makefile", "changed again\n")
	put(".envrc", "")
	if got := report(); !strings.Contains(got, "Makefile — make") || strings.Contains(got, "package.json") || strings.Contains(got, "services/") {
		t.Fatalf("after commit: %q", got)
	}
}

func TestLocalRunFilesBoundTheReport(t *testing.T) {
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, "README"), "hello")
	git("add", "-A")
	git("commit", "-qm", "base")
	start := readLocalRunFiles(repo, loopSurfaces(repo))
	for i := range localFilesLimit + 1 {
		writeTaskFile(t, filepath.Join(repo, fmt.Sprint(i), "Makefile"), "check:\n")
	}
	got := captureStderr(t, func() { start.report(repo) })
	if strings.Count(got, " — make") != localFilesLimit || !strings.Contains(got, "may be incomplete") {
		t.Fatalf("unexpected report: %q", got)
	}
}

func TestLocalRunFilesCompareHookModeAndLinkText(t *testing.T) {
	repo, git := gitrepo.New(t)
	const hook = ".githooks/pre-commit"
	writeTaskFile(t, filepath.Join(repo, hook), "original\n")
	git("add", hook)
	git("update-index", "--chmod=-x", hook)
	git("commit", "-qm", "base")
	writeTaskFile(t, filepath.Join(repo, hook), "earlier staged edit\n")
	git("add", hook)
	git("update-index", "--chmod=-x", hook)
	link := filepath.Join(repo, "go.mod")
	if err := os.Symlink("one", link); err != nil {
		t.Fatal(err)
	}
	start := readLocalRunFiles(repo, loopSurfaces(repo))
	if got := captureStderr(t, func() { start.report(repo) }); got != "" {
		t.Fatalf("untouched: %q", got)
	}
	git("update-index", "--chmod=+x", hook)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("two", link); err != nil {
		t.Fatal(err)
	}
	got := captureStderr(t, func() { start.report(repo) })
	if !strings.Contains(got, "go.mod — go toolchain") || !strings.Contains(got, hook+" — Git hook") {
		t.Fatalf("report: %q", got)
	}
}

func TestLocalRunFilesReviewAnAssumedHook(t *testing.T) {
	repo, git := gitrepo.New(t)
	const hook = ".githooks/pre-commit"
	writeTaskFile(t, filepath.Join(repo, hook), "before")
	git("add", hook)
	git("commit", "-qm", "base")
	git("update-index", "--assume-unchanged", hook)
	start := readLocalRunFiles(repo, loopSurfaces(repo))
	writeTaskFile(t, filepath.Join(repo, hook), "pending change")
	if got := captureStderr(t, func() { start.report(repo) }); !strings.Contains(got, hook) {
		t.Fatalf("missing hook: %q", got)
	}
}
