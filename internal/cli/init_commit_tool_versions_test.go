package cli

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// toolVersionsPlan is the plan with its git.tool_versions, which must be there.
func toolVersionsPlan(t *testing.T, a *app) initPlanJSON {
	t.Helper()
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	if plan.Git.ToolVersions == nil || planNotice(plan, neverCommittedHeadline) == nil {
		t.Fatalf("the plan has no .tool-versions to commit: %+v, notices %+v", plan.Git, plan.Notices)
	}
	return plan
}

// neverCommittedProject is a set-up project whose own .tool-versions the last commit lacks, with
// the setup files committed, so the file is the one thing a fork's box still needs.
func neverCommittedProject(t *testing.T, files map[string]string) (*app, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	if files == nil {
		files = map[string]string{}
	}
	files["README.md"] = "# x\n"
	if _, ok := files[".tool-versions"]; !ok {
		files[".tool-versions"] = "nodejs 26.0.0\n"
	}
	a, repo := planFixture{agent: "claude", files: files}.build(t)
	projectGit(t, repo, "add", "README.md")
	projectGit(t, repo, "commit", "-qm", "Start")
	setUpProject(t, a)
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	var done initCommitJSON
	if code := runInitJSON(t, a, []string{"--commit", plan.Git.UncommittedDigest, "--json"}, &done); code != 0 || !done.Committed {
		t.Fatalf("setup commit = exit %d, %+v", code, done)
	}
	return a, repo
}

// The plan carries the file a program shows before it commits it, and the commit holds that one
// file: what else is staged stays staged, a changed and an untracked file stay as they are, and
// no hook runs. Then the notice is gone and a second commit is refused.
func TestInitCommitToolVersionsCommitsOnlyThatFile(t *testing.T) {
	a, repo := neverCommittedProject(t, nil)
	plan := toolVersionsPlan(t, a)
	if got := *plan.Git.ToolVersions; got.Path != ".tool-versions" || got.Text != "nodejs 26.0.0\n" || got.Digest == "" {
		t.Fatalf("git.tool_versions = %+v", got)
	}
	marks := t.TempDir()
	hook := "#!/bin/sh\ntouch '" + filepath.Join(marks, "ran") + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(repo, ".githooks", "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSetupFile(t, repo, "staged.go", "package x\n")
	projectGit(t, repo, "add", "staged.go")
	writeSetupFile(t, repo, "README.md", "# x\n\nedited\n")
	writeSetupFile(t, repo, "notes.txt", "mine\n")
	before := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all")
	var done initCommitJSON
	done.HooksRun = true
	args := []string{"--commit", plan.Git.ToolVersions.Digest, "--tool-versions", "--json"}
	if code := runInitJSON(t, a, args, &done); code != 0 || !done.Committed || done.HooksRun {
		t.Fatalf("commit = exit %d, %+v", code, done)
	}
	if !slices.Equal(done.Paths, []string{".tool-versions"}) || done.Commit != projectGit(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("commit reported %s with %v", done.Commit, done.Paths)
	}
	if got := projectGit(t, repo, "show", "--name-only", "--format=%s", "HEAD"); got != "Add .tool-versions\n\n.tool-versions" {
		t.Fatalf("the commit is %q, want only .tool-versions as \"Add .tool-versions\"", got)
	}
	if got := projectGit(t, repo, "show", "HEAD:.tool-versions"); got != "nodejs 26.0.0" {
		t.Fatalf("the commit holds %q", got)
	}
	want := strings.Replace(before, "?? .tool-versions\n", "", 1)
	if after := projectGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); after != want {
		t.Fatalf("status after the commit:\n%s\nwant:\n%s", after, want)
	}
	if ran, _ := os.ReadDir(marks); len(ran) != 0 {
		t.Fatal("the commit ran the project's hook")
	}
	var after initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &after)
	if after.Git.ToolVersions != nil || planNotice(after, neverCommittedHeadline) != nil {
		t.Fatalf("after the commit the plan still offers it: %+v", after.Git.ToolVersions)
	}
	state := projectState(t, repo)
	code, refused := initRefusal(t, a, "--commit", plan.Git.ToolVersions.Digest, "--tool-versions", "--json")
	if code != 1 || refused.Headline != toolVersionsCommitFailed || refused.Cause != "The last commit already has .tool-versions." {
		t.Fatalf("a second commit = exit %d, %+v", code, refused)
	}
	if projectState(t, repo) != state {
		t.Fatal("a refused commit changed the project")
	}
}

// A concurrent git add can happen after the initial check, even after the
// commit landed. Recreate that instant with the previous tree in the index.
func TestRecordToolVersionsPreservesConcurrentStaging(t *testing.T) {
	_, repo := neverCommittedProject(t, nil)
	base := projectGit(t, repo, "rev-parse", "HEAD")
	projectGit(t, repo, "add", ".tool-versions")
	projectGit(t, repo, "commit", "-qm", "Reviewed version")
	id := projectGit(t, repo, "rev-parse", "HEAD")
	projectGit(t, repo, "read-tree", base)
	writeSetupFile(t, repo, "README.md", "other edit\n")
	writeSetupFile(t, repo, ".tool-versions", "nodejs 25.0.0\n")
	projectGit(t, repo, "add", "README.md", ".tool-versions")
	writeSetupFile(t, repo, ".tool-versions", "nodejs 24.0.0\n")
	before := projectGit(t, repo, "write-tree")
	version, err := forkspace.IndexGeneration(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	update := forkspace.ReviewedIndexUpdate{Before: base, After: id}
	if err := update.Apply(t.Context(), repo, version, func() bool { return true }); err == nil {
		t.Fatal("overwrote a competing staged version")
	}
	if projectGit(t, repo, "write-tree") != before || projectGit(t, repo, "show", ":.tool-versions") != "nodejs 25.0.0" {
		t.Fatal("the staged changes were lost")
	}
	if data, err := os.ReadFile(filepath.Join(repo, ".tool-versions")); err != nil || string(data) != "nodejs 24.0.0\n" {
		t.Fatalf("working file changed: %q, %v", data, err)
	}
}

// What was shown is what is committed: a file edited since, another staged version, a link, a
// folder that is not a repository and a file the project ignores each get their answer, and a
// refusal changes nothing.
func TestInitCommitToolVersionsRefusesWhatWasNotShown(t *testing.T) {
	refuse := func(t *testing.T, a *app, repo, digest, cause string) {
		t.Helper()
		state := projectState(t, repo)
		index, _ := os.ReadFile(filepath.Join(repo, ".git", "index"))
		code, refused := initRefusal(t, a, "--commit", digest, "--tool-versions", "--json")
		if code != 1 || refused.Headline != toolVersionsCommitFailed || refused.Cause != cause {
			t.Fatalf("commit = exit %d, %+v, want the cause %q", code, refused, cause)
		}
		if projectState(t, repo) != state {
			t.Fatal("a refused commit changed the project")
		}
		if now, _ := os.ReadFile(filepath.Join(repo, ".git", "index")); !bytes.Equal(index, now) {
			t.Fatal("a refused commit wrote the index")
		}
	}
	t.Run("edited since it was shown", func(t *testing.T) {
		a, repo := neverCommittedProject(t, nil)
		shown := toolVersionsPlan(t, a).Git.ToolVersions
		writeSetupFile(t, repo, ".tool-versions", "nodejs 27.0.0\n")
		state := projectState(t, repo)
		var stale initCommitJSON
		code := runInitJSON(t, a, []string{"--commit", shown.Digest, "--tool-versions", "--json"}, &stale)
		if code != 1 || stale.Committed || !stale.Stale || stale.ToolVersions == nil || stale.ToolVersions.Digest == shown.Digest ||
			stale.ToolVersions.Text != "nodejs 27.0.0\n" || len(stale.Uncommitted) != 0 || stale.UncommittedDigest != "" {
			t.Fatalf("stale commit = exit %d, %+v", code, stale)
		}
		if projectState(t, repo) != state {
			t.Fatal("a stale commit changed the project")
		}
		if code, block := initRefusal(t, a, "--commit", shown.Digest, "--tool-versions"); code != 1 || block.Cause != ".tool-versions changed since it was shown." {
			t.Fatalf("stale commit in a terminal = exit %d, %+v", code, block)
		}
		if now := toolVersionsPlan(t, a).Git.ToolVersions; *now != *stale.ToolVersions {
			t.Fatalf("the plan shows %+v, and the refusal named %+v", now, stale.ToolVersions)
		}
	})
	t.Run("another version is staged", func(t *testing.T) {
		a, repo := neverCommittedProject(t, nil)
		projectGit(t, repo, "add", ".tool-versions")
		writeSetupFile(t, repo, ".tool-versions", "nodejs 27.0.0\n")
		refuse(t, a, repo, toolVersionsPlan(t, a).Git.ToolVersions.Digest, "Another version of .tool-versions is staged.")
		// The same version staged is the one the commit holds, so it commits.
		projectGit(t, repo, "add", ".tool-versions")
		var done initCommitJSON
		args := []string{"--commit", toolVersionsPlan(t, a).Git.ToolVersions.Digest, "--tool-versions", "--json"}
		if code := runInitJSON(t, a, args, &done); code != 0 || !done.Committed {
			t.Fatalf("commit of the staged version = exit %d, %+v", code, done)
		}
		if status := projectGit(t, repo, "status", "--porcelain=v1", "--", ".tool-versions"); status != "" {
			t.Fatalf("status of the committed file = %q", status)
		}
	})
	t.Run("a link", func(t *testing.T) {
		a, repo := neverCommittedProject(t, map[string]string{"tools/versions": "nodejs 26.0.0\n"})
		if err := os.Remove(filepath.Join(repo, ".tool-versions")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("tools/versions", filepath.Join(repo, ".tool-versions")); err != nil {
			t.Fatal(err)
		}
		var plan initPlanJSON
		runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
		if plan.Git.ToolVersions != nil {
			t.Fatalf("the plan offers to commit a link: %+v", plan.Git.ToolVersions)
		}
		refuse(t, a, repo, strings.Repeat("0", 64), ".tool-versions is a link, and co:op commits only a regular file.")
	})
	t.Run("not a repository", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		hermeticGit(t)
		a, repo := planFixture{noGit: true, files: map[string]string{".tool-versions": "nodejs 26.0.0\n"}}.build(t)
		before := treeText(t, repo)
		code, refused := initRefusal(t, a, "--commit", strings.Repeat("0", 64), "--tool-versions", "--json")
		if code != 1 || refused.Headline != toolVersionsCommitFailed || refused.Cause != "This folder is not a Git repository." {
			t.Fatalf("commit outside a repository = exit %d, %+v", code, refused)
		}
		if diff := initTextChange(before, treeText(t, repo)); diff != "" {
			t.Fatalf("a refused commit wrote to the folder: %s", diff)
		}
	})
	t.Run("a file the project ignores", func(t *testing.T) {
		a, repo := neverCommittedProject(t, map[string]string{".gitignore": ".tool-versions\n"})
		var done initCommitJSON
		args := []string{"--commit", toolVersionsPlan(t, a).Git.ToolVersions.Digest, "--tool-versions", "--json"}
		if code := runInitJSON(t, a, args, &done); code != 0 || !done.Committed {
			t.Fatalf("commit of an ignored file = exit %d, %+v", code, done)
		}
		if held := projectGit(t, repo, "show", "HEAD:.tool-versions"); held != "nodejs 26.0.0" {
			t.Fatalf("the commit holds %q", held)
		}
	})
}

// The commit holds the bytes that were shown, byte for byte: the digest is of the text the plan
// carries, and no .gitattributes conversion of the project's (line endings, ident) changes them.
func TestInitCommitToolVersionsStoresTheBytesShown(t *testing.T) {
	text := "nodejs 26.0.0\n# $Id: kept $\n"
	a, repo := neverCommittedProject(t, map[string]string{".tool-versions": text, ".gitattributes": "* text eol=crlf ident\n"})
	shown := toolVersionsPlan(t, a).Git.ToolVersions
	if shown.Text != text || shown.Digest != readsDigest([]pathRead{toolVersionsRead([]byte(shown.Text))}) {
		t.Fatalf("git.tool_versions = %+v, want the digest of the text it carries", shown)
	}
	var done initCommitJSON
	if code := runInitJSON(t, a, []string{"--commit", shown.Digest, "--tool-versions", "--json"}, &done); code != 0 || !done.Committed {
		t.Fatalf("commit = exit %d, %+v", code, done)
	}
	want := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(text), text)))
	if got := projectGit(t, repo, "rev-parse", "HEAD:.tool-versions"); got != hex.EncodeToString(want[:]) {
		t.Fatalf("the commit stored blob %s, want the shown bytes %x", got, want)
	}
}

// A file the preview could not show whole is never offered or committed: a character it would draw
// as nothing or as something else, more than 64 KiB, or more than 500 lines. An executable file is
// committed as a plain one, since the preview shows no mode.
func TestInitCommitToolVersionsRefusesWhatThePreviewCannotShow(t *testing.T) {
	hidden := func(line int) string {
		return fmt.Sprintf(".tool-versions has a control or invisible character on line %d, and co:op commits only plain text.", line)
	}
	for _, tc := range []struct{ name, text, cause string }{
		{"carriage return", "nodejs 26.0.0\r\n", hidden(1)},
		{"bidirectional control", "nodejs 26.0.0\ngolang 1.27.5 \u202e#\n", hidden(2)},
		{"zero-width space", "node\u200bjs 26.0.0\n", hidden(1)},
		{"escape", "nodejs 26.0.0 \x1b[8m\n", hidden(1)},
		{"too large", "# " + strings.Repeat("x", 64<<10) + "\n", ".tool-versions is larger than 64 KiB."},
		{"too many lines", strings.Repeat("# x\n", 501), ".tool-versions has more than 500 lines."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, repo := neverCommittedProject(t, map[string]string{".tool-versions": tc.text})
			var plan initPlanJSON
			runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
			if plan.Git.ToolVersions != nil {
				t.Fatalf("the plan offers to commit it: %+v", plan.Git.ToolVersions)
			}
			state := projectState(t, repo)
			code, refused := initRefusal(t, a, "--commit", strings.Repeat("0", 64), "--tool-versions", "--json")
			if code != 1 || refused.Headline != toolVersionsCommitFailed || refused.Cause != tc.cause {
				t.Fatalf("commit = exit %d, %+v, want the cause %q", code, refused, tc.cause)
			}
			if projectState(t, repo) != state {
				t.Fatal("a refused commit changed the project")
			}
		})
	}
	// 500 lines is still shown whole.
	a, _ := neverCommittedProject(t, map[string]string{".tool-versions": strings.Repeat("# x\n", 500)})
	toolVersionsPlan(t, a)
	t.Run("executable", func(t *testing.T) {
		a, repo := neverCommittedProject(t, nil)
		if err := os.Chmod(filepath.Join(repo, ".tool-versions"), 0o755); err != nil {
			t.Fatal(err)
		}
		var done initCommitJSON
		args := []string{"--commit", toolVersionsPlan(t, a).Git.ToolVersions.Digest, "--tool-versions", "--json"}
		if code := runInitJSON(t, a, args, &done); code != 0 || !done.Committed {
			t.Fatalf("commit = exit %d, %+v", code, done)
		}
		if mode := projectGit(t, repo, "ls-tree", "--format=%(objectmode)", "HEAD", "--", ".tool-versions"); mode != "100644" {
			t.Fatalf("the commit recorded mode %s", mode)
		}
	})
}

// On a detached HEAD the commit moves HEAD alone, and no branch.
func TestInitCommitToolVersionsOnADetachedHead(t *testing.T) {
	a, repo := neverCommittedProject(t, nil)
	branch := projectGit(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	tip := projectGit(t, repo, "rev-parse", "HEAD")
	projectGit(t, repo, "checkout", "-q", "--detach")
	var done initCommitJSON
	if code := runInitJSON(t, a, []string{"--commit", toolVersionsPlan(t, a).Git.ToolVersions.Digest, "--tool-versions", "--json"}, &done); code != 0 {
		t.Fatalf("commit = exit %d, %+v", code, done)
	}
	if got := projectGit(t, repo, "rev-parse", "HEAD"); got != done.Commit {
		t.Fatalf("HEAD is %s, want the commit %s", got, done.Commit)
	}
	if got := projectGit(t, repo, "rev-parse", branch); got != tip {
		t.Fatalf("the branch %s moved to %s", branch, got)
	}
}

// Without a digest a person is shown the file and asked; only a yes commits.
func TestInitCommitToolVersionsAsksInATerminal(t *testing.T) {
	a, repo := neverCommittedProject(t, map[string]string{".tool-versions": "nodejs 26.0.0\ngolang 1.27.5\n"})
	state := projectState(t, repo)
	if code, refused := initRefusal(t, a, "--commit", "--tool-versions"); code != 2 || refused.Headline != "Committing .tool-versions requires a terminal" {
		t.Fatalf("commit with nobody to ask = exit %d, %+v", code, refused)
	}
	typedAnswers(t, "")
	var code int
	out := captureTerminal(t, func() { code = reportExit(a.cmdInit([]string{"--commit", "--tool-versions"})) })
	if code != 0 || !strings.Contains(out, "No commit was made.") || !strings.Contains(out, "  nodejs 26.0.0\n  golang 1.27.5\n") {
		t.Fatalf("declined commit = exit %d:\n%s", code, out)
	}
	if projectState(t, repo) != state {
		t.Fatal("a declined commit changed the project")
	}
	typedAnswers(t, "y")
	out = captureTerminal(t, func() { code = reportExit(a.cmdInit([]string{"--commit", "--tool-versions"})) })
	if code != 0 || !strings.Contains(out, "✓ .tool-versions committed") || !strings.Contains(out, "Add .tool-versions") ||
		!strings.Contains(out, "  Hooks:  not run\n") {
		t.Fatalf("accepted commit = exit %d:\n%s", code, out)
	}
	if got := projectGit(t, repo, "show", "--name-only", "--format=", "HEAD"); got != ".tool-versions" {
		t.Fatalf("the commit holds %q", got)
	}
}

func TestInitToolVersionsGoesOnlyWithCommit(t *testing.T) {
	a := initAppOnDocker(t.TempDir(), t.TempDir())
	for _, args := range [][]string{
		{"--tool-versions"},
		{"--plan", "--json", "--tool-versions"},
		{"--commit", "--tool-versions", "--agents", "claude"},
	} {
		if code, err := a.cmdInit(args); code != 2 || err == nil {
			t.Errorf("coop init %v = (%d, %v), want a usage refusal", args, code, err)
		}
	}
}
