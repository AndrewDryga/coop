package loop

import (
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
		"services/api/Makefile": "check:\n\ttrue\n", "tools/hooks/pre-commit": "#!/bin/sh\n",
		"package.json": strings.Replace(pkg, "jest", "jest && ./x", 1), ".github/workflows/ci.yml": "on: push\n",
	})
	writeTaskFile(t, filepath.Join(repo, ".envrc"), "export X=1\n") // uncommitted: not the run's commits
	want := "\n" +
		"Runs on this computer\n" +
		"  .github/workflows/ci.yml — CI workflow\n" +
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
