package forkctl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// hardenedPrefix is the start of every git command Coop prints for a person to run in the fork ws,
// written out so a test fails when a flag goes missing from the printed advice.
func hardenedPrefix(ws string) string {
	quoted, _ := ui.ShellWord(ws)
	return "git -C " + quoted + " --no-replace-objects -c core.hooksPath=/dev/null -c core.fsmonitor= -c core.sshCommand=" +
		" -c core.pager=cat -c core.editor=true -c sequence.editor=true -c diff.external= -c core.alternateRefsCommand=" +
		" -c uploadpack.packObjectsHook= -c protocol.ext.allow=never -c rebase.updateRefs=false -c commit.gpgsign=false" +
		" -c gpg.program=false -c gpg.ssh.program=false -c gpg.x509.program=false "
}

// A fork's hooks and fsmonitor are an agent's. Plain git in the fork runs them; the command Coop
// prints runs neither, and it carries every flag Coop's own git commands carry.
func TestForkGitCommandRunsNoHookOrFsmonitorOfTheFork(t *testing.T) {
	ws := initRepo(t)
	if got := ForkGitCommand(ws, "status"); got != hardenedPrefix(ws)+"status" ||
		!strings.Contains(got, " "+strings.Join(forkspace.GitHardening, " ")+" ") {
		t.Fatalf("ForkGitCommand = %q, want git -C <fork> with forkspace.GitHardening", got)
	}
	marks := t.TempDir()
	hook := filepath.Join(ws, ".git", "hooks", "post-checkout")
	monitor := filepath.Join(t.TempDir(), "fsmonitor")
	for path, mark := range map[string]string{hook: "hook", monitor: "fsmonitor"} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\ntouch '"+filepath.Join(marks, mark)+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, ws, "config", "core.fsmonitor", monitor)
	ran := func(mark string) bool {
		_, err := os.Stat(filepath.Join(marks, mark))
		return err == nil
	}
	for _, command := range []string{ForkGitCommand(ws, "status"), ForkGitCommand(ws, "checkout", "-q", "-b", "advice")} {
		if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
	}
	if ran("hook") || ran("fsmonitor") {
		t.Fatalf("the printed command ran the fork's hook (%v) or fsmonitor (%v)", ran("hook"), ran("fsmonitor"))
	}
	// The planted programs are real: plain git runs both.
	if out, err := exec.Command("git", "-C", ws, "checkout", "-q", "-b", "plain").CombinedOutput(); err != nil {
		t.Fatalf("plain checkout: %v\n%s", err, out)
	}
	if !ran("hook") || !ran("fsmonitor") {
		t.Fatalf("plain git did not run the planted hook (%v) or fsmonitor (%v): the check above proves nothing", ran("hook"), ran("fsmonitor"))
	}
}

// Every refusal that sends a person to run git in a fork prints the hardened command and says what
// its flags leave on.
func TestForkGitAdviceIsHardenedAtEverySite(t *testing.T) {
	const onto = "0af777e0f091122d34f5ad653ec7cc3a478a2961"
	rows := func(t *testing.T, err error) [][2]string {
		t.Helper()
		var block *ui.UsageError
		if !errors.As(err, &block) {
			t.Fatalf("not a refusal block: %v", err)
		}
		return block.Rows
	}
	want := func(t *testing.T, got [][2]string, commands ...string) {
		t.Helper()
		for _, command := range commands {
			if !slices.ContainsFunc(got, func(row [2]string) bool { return row[1] == command }) {
				t.Errorf("no row runs %q:\n%q", command, got)
			}
		}
		if !slices.Contains(got, ForkGitDrivers) {
			t.Errorf("no row says what the flags leave on:\n%q", got)
		}
		for _, row := range got {
			if strings.Contains(row[1], "git ") && !strings.Contains(row[1], "core.hooksPath=/dev/null") || strings.HasPrefix(row[1], "cd ") {
				t.Errorf("a row sends the person to plain git: %q", row)
			}
		}
	}
	ws := "/Users/someone/app-forks/f"
	continueRebase := hardenedPrefix(ws) + "add -u && " + hardenedPrefix(ws) + "rebase --continue"

	t.Run("host rebase conflict", func(t *testing.T) {
		want(t, rows(t, HostRebaseConflictError(ws, "f", "main", onto, []string{"a.txt"}, "coop fork f --loop")),
			hardenedPrefix(ws)+"rebase "+onto+" f", continueRebase)
	})
	t.Run("merge commits", func(t *testing.T) {
		want(t, rows(t, MergeCommitsError(ws, "f", onto, nil, "")), hardenedPrefix(ws)+"rebase "+onto+" && coop fork f --loop")
	})
	t.Run("merge rebase failed", func(t *testing.T) {
		msg := (&rebaseFailedError{name: "f", branch: "main", ws: ws, onto: onto}).Error()
		if !strings.Contains(msg, hardenedPrefix(ws)+"rebase "+onto+" f") || !strings.Contains(msg, forkGitDrivers) || strings.Contains(msg, "cd ") {
			t.Errorf("rebase failure advice = %q", msg)
		}
	})

	t.Run("rebase in the fork's own git dir", func(t *testing.T) {
		repo := initRepo(t)
		if err := os.Mkdir(filepath.Join(repo, ".git", "rebase-merge"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := RebaseOnHost(repo, "main", onto, "coop fork main --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"status", hardenedPrefix(repo)+"rebase --abort",
			hardenedPrefix(repo)+"add -u && "+hardenedPrefix(repo)+"rebase --continue")
		err = recoverInterruptedRebase(repo, repo, "main")
		if err == nil || !strings.Contains(err.Error(), hardenedPrefix(repo)+"status; "+hardenedPrefix(repo)+"rebase --abort") ||
			!strings.Contains(err.Error(), forkGitDrivers) {
			t.Errorf("interrupted rebase advice = %v", err)
		}
	})
	t.Run("off its branch", func(t *testing.T) {
		repo := initRepo(t)
		git(t, repo, "branch", "f")
		_, err := RebaseOnHost(repo, "f", onto, "coop fork f --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"checkout f")
	})
	t.Run("uncommitted changes", func(t *testing.T) {
		repo := initRepo(t)
		writeTaskFile(t, filepath.Join(repo, "README.md"), "changed\n")
		_, err := RebaseOnHost(repo, "main", onto, "coop fork main --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"status")
	})
	t.Run("older fork format", func(t *testing.T) {
		repo := initRepo(t)
		got := rows(t, requireForkBranch(repo, "f"))
		for _, command := range []string{hardenedPrefix(repo) + "log --oneline -5", hardenedPrefix(repo) + "switch -c f"} {
			if !slices.ContainsFunc(got, func(row [2]string) bool { return row[1] == command }) {
				t.Errorf("no row runs %q:\n%q", command, got)
			}
		}
	})
}
