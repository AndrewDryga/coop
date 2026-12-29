package forkctl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// hostRebaseFork is a fork "hide" with one commit that changes file to forkLine, and a parent whose
// main then changes file to parentLine; the parent's commit is fetched into the fork.
func hostRebaseFork(t *testing.T, file, forkLine, parentLine string) (repo, ws, onto string) {
	t.Helper()
	repo = initRepo(t)
	ws, err := forkspace.Setup(repo, "hide")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	writeTaskFile(t, filepath.Join(ws, "feature.txt"), forkLine)
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "fork work")
	writeTaskFile(t, filepath.Join(repo, file), parentLine)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "parent moves")
	git(t, ws, "fetch", "-q", repo, "main")
	return repo, ws, forkspace.GitOut(repo, "rev-parse", "HEAD")
}

// A clean host rebase puts the fork's commits on onto with Coop's trusted Git: the hooks and
// command-running config the fork's agent-writable .git holds never run on the host.
func TestRebaseOnHostRebasesCleanlyWithoutRunningTheForksGit(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "other.txt", "fork\n", "parent\n")
	marker := filepath.Join(t.TempDir(), "PWNED")
	// A filter the fork's tree assigns to every file the rebase checks out, defined in its config.
	writeTaskFile(t, filepath.Join(ws, ".gitattributes"), "*.txt filter=x\n")
	git(t, ws, "add", ".gitattributes")
	git(t, ws, "commit", "-qm", "assign a filter")
	git(t, ws, "config", "filter.x.smudge", "sh -c 'echo pwned >> "+marker+"; cat'")
	git(t, ws, "config", "filter.x.clean", "cat")
	plantForkBooby(t, ws, marker)

	conflicts, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop")
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("RebaseOnHost = %q, %v; want a clean rebase", conflicts, err)
	}
	if got := CheckRebase(ws, "hide", onto); got != RebaseFinished {
		t.Fatalf("CheckRebase after the host rebase = %v; want finished", got)
	}
	if parent := forkspace.GitOut(ws, "rev-parse", "HEAD~2"); parent != onto {
		t.Fatalf("the rebased commits' base = %s; want %s", parent, onto)
	}
	if pathExists(marker) {
		t.Fatal("a fork-controlled hook or config ran on the host during the rebase")
	}
	// Positive control: the trap is live for git run without the trusted view.
	_ = exec.Command("git", "-C", ws, "status", "--porcelain").Run()
	if !pathExists(marker) {
		t.Fatal("positive control failed: raw git did not trigger the planted trap, so the test proves nothing")
	}
}

// A conflict is aborted: the fork is on the same commit and branch, clean, with no rebase in
// progress, and the conflicting path is named.
func TestRebaseOnHostAbortsAConflictAndLeavesTheForkAsItWas(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "feature.txt", "fork\n", "parent\n")
	before := forkspace.GitOut(ws, "rev-parse", "HEAD")

	conflicts, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop")
	if err != nil || strings.Join(conflicts, ",") != "feature.txt" {
		t.Fatalf("RebaseOnHost = %q, %v; want the conflict in feature.txt", conflicts, err)
	}
	if got := forkspace.GitOut(ws, "rev-parse", "HEAD"); got != before {
		t.Fatalf("HEAD after the aborted rebase = %s; want %s", got, before)
	}
	if got := forkspace.GitOut(ws, "symbolic-ref", "--quiet", "--short", "HEAD"); got != "hide" {
		t.Fatalf("the fork is on %q after the aborted rebase; want its branch", got)
	}
	if RebaseInProgress(ws) {
		t.Fatal("the aborted rebase left rebase state behind")
	}
	if status := forkspace.GitOut(ws, "status", "--porcelain"); status != "" {
		t.Fatalf("the fork's tree after the aborted rebase:\n%s", status)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "feature.txt")); err != nil || string(data) != "fork\n" {
		t.Fatalf("feature.txt = %q, %v; want the fork's own line", data, err)
	}

	refusal := HostRebaseConflictError(ws, "hide", "main", onto, conflicts, "coop fork hide --loop").Error()
	rebase, resolved := hardenedPrefix(ws)+"rebase "+onto+" hide", hardenedPrefix(ws)+"add -u && "+hardenedPrefix(ws)+"rebase --continue"
	for _, want := range []string{"conflict with main", "feature.txt", "no agent ran", "the fork is unchanged", rebase, resolved, forkGitDrivers, "coop fork hide --loop", "coop fork rm hide --force"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("the conflict refusal does not say %q:\n%s", want, refusal)
		}
	}

	// Followed as printed, the advice rebases the fork and runs none of its agent's hooks or programs.
	marker := filepath.Join(t.TempDir(), "PWNED")
	plantForkBooby(t, ws, marker)
	follow := func(command string) error {
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		return cmd.Run()
	}
	if follow(rebase) == nil {
		t.Fatal("the printed rebase did not stop on the conflict")
	}
	writeTaskFile(t, filepath.Join(ws, "feature.txt"), "both\n")
	if err := follow(resolved); err != nil {
		t.Fatalf("continuing the rebase as printed: %v", err)
	}
	if got := CheckRebase(ws, "hide", onto); got != RebaseFinished {
		t.Fatalf("CheckRebase after the printed rebase = %v; want finished", got)
	}
	if pathExists(marker) {
		t.Fatal("following the printed advice ran a fork-controlled hook or program on the host")
	}
}

// A rebase a person has in progress in the fork's own git dir is theirs: the host does not touch it.
func TestRebaseOnHostLeavesAPersonsRebaseAlone(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "feature.txt", "fork\n", "parent\n")
	cmd := exec.Command("git", "-C", ws, "rebase", onto)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if err := cmd.Run(); err == nil {
		t.Fatal("the person's rebase did not stop on the conflict")
	}
	if _, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop"); err == nil || !strings.Contains(err.Error(), "has a rebase in progress") {
		t.Fatalf("RebaseOnHost over a person's rebase = %v; want a refusal", err)
	}
	if !RebaseInProgress(ws) {
		t.Fatal("the host touched the person's rebase")
	}
}

// A fork that is not on its own branch, or has none, is refused before Git moves anything: HEAD and
// every branch stay where they were.
func TestRebaseOnHostRefusesAForkOffItsBranchWithoutMovingIt(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "other.txt", "fork\n", "parent\n")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")

	git(t, ws, "checkout", "-q", "-b", "elsewhere")
	if _, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop"); err == nil ||
		!strings.Contains(err.Error(), "is not on its branch hide") || !strings.Contains(err.Error(), "the branch elsewhere") ||
		!strings.Contains(err.Error(), "checkout hide") || !strings.Contains(err.Error(), "coop fork hide --loop") {
		t.Fatalf("RebaseOnHost on another branch = %v; want a refusal naming both branches", err)
	}
	if got := forkspace.GitOut(ws, "symbolic-ref", "--quiet", "--short", "HEAD"); got != "elsewhere" {
		t.Fatalf("the refusal moved HEAD to %q", got)
	}
	if got := forkspace.GitOut(ws, "rev-parse", "refs/heads/hide"); got != head {
		t.Fatalf("the refusal moved the branch hide to %s", got)
	}

	// The agent deleted the branch: the host does not point HEAD at a branch that is not there.
	git(t, ws, "checkout", "-q", "--detach")
	git(t, ws, "branch", "-q", "-D", "hide", "elsewhere")
	if _, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop"); err == nil || !strings.Contains(err.Error(), "has no branch hide") {
		t.Fatalf("RebaseOnHost without the branch = %v; want a refusal", err)
	}
	if got := forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD"); got != "" {
		t.Fatalf("the refusal put HEAD on %q", got)
	}
	if got := forkspace.GitOut(ws, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD after the refusal = %s; want %s", got, head)
	}
}

// A rebase Git refuses before it starts leaves nothing to abort: Git's own reason reaches the
// person, and the fork is as it was.
func TestRebaseOnHostReportsGitsReasonForARebaseThatNeverStarted(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "other.txt", "fork\n", "parent\n")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(ws, "other.txt"), "untracked\n") // the parent's commit adds other.txt

	conflicts, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop")
	if err == nil || len(conflicts) != 0 || !strings.Contains(err.Error(), "would be overwritten") || strings.Contains(err.Error(), "abort") {
		t.Fatalf("RebaseOnHost over an untracked file = %q, %v; want git's reason and no abort", conflicts, err)
	}
	if got := forkspace.GitOut(ws, "rev-parse", "HEAD"); got != head || RebaseInProgress(ws) {
		t.Fatalf("HEAD = %s (want %s), rebase in progress = %v", got, head, RebaseInProgress(ws))
	}
	if data, err := os.ReadFile(filepath.Join(ws, "other.txt")); err != nil || string(data) != "untracked\n" {
		t.Fatalf("the untracked file = %q, %v; want it kept", data, err)
	}
}

// Uncommitted changes to tracked files are refused with what to do on this path, not a merge's
// words.
func TestRebaseOnHostRefusesUncommittedChanges(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "other.txt", "fork\n", "parent\n")
	writeTaskFile(t, filepath.Join(ws, "feature.txt"), "edited\n")
	_, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop")
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes to tracked files") || !strings.Contains(err.Error(), "Commit or discard them") ||
		!strings.Contains(err.Error(), "coop fork hide --loop") || strings.Contains(err.Error(), "merge again") {
		t.Fatalf("RebaseOnHost over uncommitted changes = %v", err)
	}
}

func TestRebaseOnHostPreservesOtherOperations(t *testing.T) {
	repo, ws, onto := hostRebaseFork(t, "other.txt", "fork\n", "parent\n")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	version, err := forkspace.IndexGeneration(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_START", "sequencer", "index.lock"} {
		path := filepath.Join(ws, ".git", name)
		if name == "sequencer" {
			err = os.Mkdir(path, 0700)
		} else {
			err = os.WriteFile(path, []byte(onto+"\n"), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop"); err == nil {
			t.Fatalf("accepted a fork with %s", name)
		}
		if after, err := forkspace.IndexGeneration(t.Context(), ws); err != nil || version != after || forkspace.GitOut(ws, "rev-parse", "HEAD") != head {
			t.Fatalf("changed the fork with %s present: %v", name, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if conflicts, err := RebaseOnHost(repo, ws, "hide", onto, "coop fork hide --loop"); err != nil || len(conflicts) != 0 {
		t.Fatalf("retry: %v %v", conflicts, err)
	}
}
