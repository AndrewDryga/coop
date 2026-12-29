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
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

// hardenedPrefix is the start of every git command Coop prints for a person to run in the fork ws,
// written out so a test fails when a flag goes missing from the printed advice.
func hardenedPrefix(ws string) string {
	quoted, _ := ui.ShellWord(ws)
	return "git -C " + quoted + " --no-replace-objects -c core.hooksPath=/dev/null -c core.fsmonitor= -c core.sshCommand=" +
		" -c core.pager=cat -c core.editor=true -c sequence.editor=true -c diff.external= -c core.alternateRefsCommand=" +
		" -c uploadpack.packObjectsHook= -c protocol.ext.allow=never -c rebase.updateRefs=false -c commit.gpgsign=false" +
		" -c gpg.program=false -c gpg.ssh.program=false -c gpg.x509.program=false" +
		" -c protocol.allow=never -c protocol.file.allow=never -c protocol.git.allow=never -c protocol.ssh.allow=never" +
		" -c protocol.http.allow=never -c protocol.https.allow=never -c protocol.ftp.allow=never -c protocol.ftps.allow=never "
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
	// The one-line form, which a log keeps, still says what the flags leave on.
	line := func(t *testing.T, err error) {
		t.Helper()
		if msg := err.Error(); !strings.Contains(msg, forkGitDrivers) || strings.Contains(msg, "cd ") {
			t.Errorf("advice in one line = %q", msg)
		}
	}
	t.Run("merge rebase failed", func(t *testing.T) {
		line(t, &rebaseFailedError{name: "f", branch: "main", ws: ws, onto: onto})
		want(t, rows(t, mergeRefusal(&rebaseFailedError{name: "f", branch: "main", ws: ws, onto: onto, conflicts: []string{"a.txt"}})),
			hardenedPrefix(ws)+"rebase "+onto+" f", continueRebase)
	})

	t.Run("rebase in the fork's own git dir", func(t *testing.T) {
		repo := initRepo(t)
		if err := os.Mkdir(filepath.Join(repo, ".git", "rebase-merge"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := RebaseOnHost(repo, repo, "main", onto, "coop fork main --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"status", hardenedPrefix(repo)+"rebase --abort",
			hardenedPrefix(repo)+"add -u && "+hardenedPrefix(repo)+"rebase --continue")
		err = recoverInterruptedRebase(repo, repo, "main")
		line(t, err)
		want(t, rows(t, err), hardenedPrefix(repo)+"status", hardenedPrefix(repo)+"rebase --abort")
	})
	t.Run("a locked index", func(t *testing.T) {
		repo := initRepo(t)
		writeTaskFile(t, filepath.Join(repo, ".git", "index.lock"), "")
		err := checkForkOperation(repo, "main")
		want(t, rows(t, err), hardenedPrefix(repo)+"status")
		if block := mergeRefusal(err); block == nil || strings.Contains(block.Headline+block.Cause, "core.hooksPath") {
			t.Errorf("the refusal's sentence holds the git command: %#v", block)
		}
	})
	// The sentence says what is wrong; the command and what to do next have rows of their own.
	sentence := func(t *testing.T, err error, says ...string) {
		t.Helper()
		block := mergeRefusal(err)
		if block == nil {
			t.Fatalf("not a refusal block: %v", err)
		}
		if text := block.Headline + "\n" + block.Cause; strings.Contains(text, "core.hooksPath") ||
			slices.ContainsFunc(says, func(part string) bool { return !strings.Contains(text, part) }) {
			t.Errorf("the refusal's sentence = %q, want %q and no git command", text, says)
		}
	}
	t.Run("a dirty fork", func(t *testing.T) {
		repo := initRepo(t)
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		writeTaskFile(t, filepath.Join(repo, "README.md"), "changed\n")
		err := VerifyRebaseStart(repo, "main", head)
		want(t, rows(t, err), hardenedPrefix(repo)+"status")
		sentence(t, err, "main", "uncommitted changes")
		err = VerifyRebasedTree(repo, "main", head)
		want(t, rows(t, err), hardenedPrefix(repo)+"status")
		sentence(t, err, "main", "uncommitted changes")
		if !errors.Is(err, errMergeTreeChanged) {
			t.Errorf("the merge cannot tell a changed fork from a failed check: %v", err)
		}
		// The block is all a person sees, so what failed beside it is in it.
		err = JoinForkErrors(errors.New("the checks were stopped"), nil, err)
		sentence(t, err, "uncommitted changes", "the checks were stopped")
		if !errors.Is(err, errMergeTreeChanged) {
			t.Errorf("the joined error lost its cause: %v", err)
		}
	})
	t.Run("a rebase the person started", func(t *testing.T) {
		repo := initRepo(t)
		dir := filepath.Join(repo, ".git", "rebase-merge")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(dir, "head-name"), "refs/heads/f\n")
		ws := forkspace.Workspace(repo, "f")
		if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(repo, ws); err != nil {
			t.Fatal(err)
		}
		candidate := tasks.ForkCandidate{}
		candidate.Fork.Name = "f"
		_, err := (&Control{}).RestoreRebaseBranch(repo, forkspace.ExecutionRecord{}, candidate, tasks.ForkCandidateRebase{}, "coop fork f --loop")
		want(t, rows(t, err), hardenedPrefix(ws)+"status", hardenedPrefix(ws)+"rebase --continue", "coop fork f --loop")
		sentence(t, err, "Fork f has a rebase in progress")
	})
	t.Run("off its branch", func(t *testing.T) {
		repo := initRepo(t)
		git(t, repo, "branch", "f")
		_, err := RebaseOnHost(repo, repo, "f", onto, "coop fork f --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"checkout f")
	})
	t.Run("uncommitted changes", func(t *testing.T) {
		repo := initRepo(t)
		writeTaskFile(t, filepath.Join(repo, "README.md"), "changed\n")
		_, err := RebaseOnHost(repo, repo, "main", onto, "coop fork main --loop")
		want(t, rows(t, err), hardenedPrefix(repo)+"status")
	})
	t.Run("no branch named after the fork", func(t *testing.T) {
		repo := initRepo(t)
		got := rows(t, requireForkBranch(repo, "f"))
		for _, command := range []string{hardenedPrefix(repo) + "log --oneline -5", hardenedPrefix(repo) + "switch -c f"} {
			if !slices.ContainsFunc(got, func(row [2]string) bool { return row[1] == command }) {
				t.Errorf("no row runs %q:\n%q", command, got)
			}
		}
	})
}

// A fork's agent can make it a partial clone whose promisor remote names an upload-pack program,
// then delete an object the work tree needs. Any git command that reads that object then fetches it,
// with no fetch asked for, and the fetch runs the program on the host. The printed commands refuse
// every transport, also when the fork's config allows the file transport by name; the same command
// without that refusal runs the program, so the plant is real.
func TestForkGitCommandStartsNoLazyFetchOfTheFork(t *testing.T) {
	src := initRepo(t)
	ws := filepath.Join(filepath.Dir(src), "fork")
	git(t, filepath.Dir(src), "clone", "-q", src, ws)
	writeTaskFile(t, filepath.Join(ws, "lazy.txt"), "needed\n")
	git(t, ws, "add", "lazy.txt")
	git(t, ws, "commit", "-qm", "add lazy")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	blob := forkspace.GitOut(ws, "rev-parse", "HEAD:lazy.txt")
	ran := gitrepo.PlantTransportPrograms(t, ws)
	for _, setting := range [][2]string{
		{"core.repositoryformatversion", "1"},
		{"extensions.partialClone", "origin"},
		{"remote.origin.promisor", "true"},
		{"protocol.file.allow", "always"},
	} {
		git(t, ws, "config", setting[0], setting[1])
	}
	for _, path := range []string{filepath.Join(ws, ".git", "objects", blob[:2], blob[2:]), filepath.Join(ws, "lazy.txt")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	for _, command := range []string{
		ForkGitCommand(ws, "status"),
		ForkGitCommand(ws, "log", "--oneline", "-5"),
		ForkGitCommand(ws, "switch", "-c", "advice"),
		ForkGitCommand(ws, "checkout", "-f", "-B", "main", head),
		ForkGitCommand(ws, "reset", "--hard", head),
		ForkGitCommand(ws, "rebase", "--abort"),
		ForkGitCommand(ws, "rebase", head, "main"),
		continueRebaseCommand(ws),
	} {
		// Most fail without the object; what matters is what they start.
		_, _ = gitrepo.RunPrinted(t, ws, command)
		if got := ran(); len(got) != 0 {
			t.Fatalf("%s ran the fork's planted %v", command, got)
		}
	}
	unpinned := ui.ShellLine(slices.Concat([]string{"git", "-C", ws}, forkspace.GitHardening, []string{"reset", "--hard", head}))
	out, _ := gitrepo.RunPrinted(t, ws, unpinned)
	if got := ran(); !slices.Contains(got, "remote.origin.uploadpack") {
		t.Fatalf("without the transport refusal, reset --hard ran %v, want the planted upload-pack: the check above proves nothing\n%s", got, out)
	}
}
