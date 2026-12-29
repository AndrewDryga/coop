package forkctl

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// hiddenByMerge commits the task's feature, then a change E on a side branch, and merges that branch
// with a resolution that drops E: the candidate's tree, the one a review reads, has no E, while a
// rebase that flattens the merge replays E onto the parent.
func hiddenByMerge(t *testing.T, ws, id string) {
	t.Helper()
	name := forkspace.GitOut(ws, "symbolic-ref", "--short", "HEAD")
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "feature.txt")
	git(t, ws, "commit", "-qm", "implement canonical task\n\nCoop-Task: "+id)
	git(t, ws, "checkout", "-q", "-b", "side")
	if err := os.WriteFile(filepath.Join(ws, "e.txt"), []byte("hidden from the review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "e.txt")
	git(t, ws, "commit", "-qm", "add e")
	git(t, ws, "checkout", "-q", name)
	git(t, ws, "merge", "-q", "--no-ff", "--no-commit", "side")
	git(t, ws, "rm", "-q", "-f", "e.txt")
	git(t, ws, "commit", "-qm", "merge side, keeping nothing of it")
	git(t, ws, "branch", "-q", "-D", "side")
	if _, err := os.Stat(filepath.Join(ws, "e.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the reviewed tree has e.txt: %v", err)
	}
}

// A candidate reviewed with a merge commit in it (as before Coop refused them at review) is not
// landed: the merge's flattening rebase would land E, which no review saw. The refusal records a
// rebase request, so the fork's loop straightens the history and the result is reviewed in full; a
// rebase that still leaves the merge is not finished, so that loop never takes the merge for done.
func TestReviewedCandidateWithAMergeCommitIsNotLanded(t *testing.T) {
	repo, ws, _, identity, c := prepareForkTaskCandidateHistory(t, "task-merge-hidden", false, hiddenByMerge, nil)
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git(t, repo, "tag", "parent-only", parent)
	fetchHead := filepath.Join(ws, ".git", "FETCH_HEAD")
	if err := os.WriteFile(fetchHead, []byte("pending fetch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkTransfer := func() {
		t.Helper()
		if data, err := os.ReadFile(fetchHead); err != nil || string(data) != "pending fetch\n" {
			t.Errorf("overwrote fork FETCH_HEAD: %q, %v", data, err)
		}
		if got := forkspace.GitOut(ws, "tag", "-l", "parent-only"); got != "" {
			t.Errorf("imported parent tag %s", got)
		}
	}
	var block *ui.UsageError
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if landed || !errors.As(err, &block) || block.Headline != "Fork "+identity.Name+"'s commits include a merge commit" ||
		!strings.Contains(err.Error(), " rebase "+parent+" && coop fork "+identity.Name+" --loop") || !strings.Contains(err.Error(), "Nothing was merged.") {
		t.Fatalf("merge of a candidate with a merge commit = (%v, %v); want the git rebase a person runs", landed, err)
	}
	checkTransfer()
	// No agent straightens a merge, so ls names the same rebase rather than a conflict for the loop.
	if s := c.gatherForkStatus(repo, identity.Name, tasks.ReadProjectSnapshot(repo, nil)); s.stateCell() != "changed" ||
		s.driftLine() != "Changed: its commits include a merge commit; coop fork merge "+identity.Name+" names the git rebase that straightens them" {
		t.Fatalf("fork after the refusal: state %q, %q", s.stateCell(), s.driftLine())
	}
	if _, err := os.Stat(filepath.Join(repo, "e.txt")); !errors.Is(err, os.ErrNotExist) || forkspace.GitOut(repo, "rev-parse", "HEAD") != parent {
		t.Fatalf("content no review saw reached the parent (e.txt: %v)", err)
	}
	if pending, err := ForkHasPendingLand(repo, identity); err != nil || pending {
		t.Fatalf("land journal after the refusal = %v, %v", pending, err)
	}
	rebase, ok, err := tasks.ReadForkCandidateRebase(repo, identity)
	if err != nil || !ok || rebase.Onto != parent || rebase.Cause != tasks.RebaseCauseMerges {
		t.Fatalf("rebase request = %+v, %v, %v; want a merge commit's onto %s", rebase, ok, err, parent)
	}
	// The parent did not move, so onto is already in the candidate's history: only the merge makes
	// the rebase unfinished, and a loop that took it as finished would merge, be refused, and repeat.
	if got := CheckRebase(ws, identity.Name, rebase.Onto); got != RebaseMerges {
		t.Fatalf("rebase of a history with a merge = %v, want it named as keeping a merge", got)
	}
	if err := RefuseCandidateMergeCommits(repo, identity, forkspace.GitOut(ws, "rev-parse", "HEAD")); err == nil {
		t.Fatal("a review round could be frozen over the merge commit")
	}
	checkTransfer()
	git(t, ws, "rebase", "-q", rebase.Onto)
	if got := CheckRebase(ws, identity.Name, rebase.Onto); got != RebaseFinished {
		t.Fatalf("straightened history = %v, want finished", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "e.txt")); err != nil {
		t.Fatalf("the straightened history the next review reads lacks E: %v", err)
	}
	if err := RefuseCandidateMergeCommits(repo, identity, forkspace.GitOut(ws, "rev-parse", "HEAD")); err != nil {
		t.Fatalf("a straight line of commits was refused: %v", err)
	}
}

// The land journal replays without the pre-land checks, so the land itself makes sure a rebase onto
// a parent with nothing new lands the reviewed tree: anything else is content no review saw.
func TestLandRefusesATreeTheRebaseChangedWhenTheParentDidNotMove(t *testing.T) {
	repo, ws, _, identity, c := prepareForkTaskCandidateHistory(t, "task-merge-tree", false, hiddenByMerge, nil)
	candidate, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok {
		t.Fatalf("candidate = %v, %v", ok, err)
	}
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	intent := landIntent{Version: landIntentVersion, Candidate: candidate, ParentBefore: parent, Phase: landPreparing, CreatedAt: time.Now().UTC()}
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := writeLandIntent(repo, intent); err != nil {
		t.Fatal(err)
	}
	_, landed, err := c.advanceTaskLand(repo, ws, identity.Name, gatePlan{}, intent)
	if landed || err == nil || !strings.Contains(err.Error(), "changed the reviewed tree") {
		t.Fatalf("land of a flattened merge = (%v, %v)", landed, err)
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != parent {
		t.Fatal("the parent moved")
	}
	if forkspace.GitOut(ws, "rev-parse", "HEAD") != candidate.Head {
		t.Fatal("the fork is not back on its reviewed commit")
	}
	if _, ok, err := readLandIntent(repo, identity); err != nil || ok {
		t.Fatalf("land journal after the refusal = %v, %v", ok, err)
	}
}

// An isolated fork's reviewed candidate with a merge commit is refused too; no rebase pass can
// straighten an isolated source, so the way on is to discard it.
func TestIsolatedCandidateWithAMergeCommitIsNotLanded(t *testing.T) {
	repo, _, _, identity, c := prepareForkTaskCandidateHistory(t, "task-merge-isolated", true, hiddenByMerge, nil)
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if landed || err == nil || !strings.Contains(err.Error(), "include a merge commit") || !strings.Contains(err.Error(), "coop fork rm "+identity.Name+" --force") {
		t.Fatalf("isolated merge of a candidate with a merge commit = (%v, %v)", landed, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "e.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("content no review saw reached the parent: %v", err)
	}
}

// An isolated fork whose reviewed commits conflict with the branch: the merge names the two ways
// out a person has, ls shows it as conflicting with those ways rather than a loop, and the record
// admits no rebase. Once the branch changes so the commits apply, the next merge lands them.
func TestIsolatedConflictNamesTheWaysOutAndShowsInLs(t *testing.T) {
	edit := func(t *testing.T, ws, id string) {
		if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("fork\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, ws, "commit", "-qam", "fork edits the readme\n\nCoop-Task: "+id)
	}
	repo, ws, _, identity, c := prepareForkTaskCandidateHistory(t, "task-isolated-conflict", true, edit, nil)
	name := identity.Name
	if isolated, err := forkspace.IsolatedGeneration(repo, identity); err != nil || !isolated {
		t.Fatalf("the fixture is not an isolated fork (%v, %v), so this proves nothing", isolated, err)
	}
	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("parent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "commit", "-qam", "parent edits the readme")
	landed, err := mergeOneForTest(t, c, repo, "", name, false)
	if landed || err == nil || !strings.Contains(err.Error(), "conflict with main") || !strings.Contains(err.Error(), "isolated fork") ||
		!strings.Contains(err.Error(), "coop fork rm "+name+" --force") || strings.Contains(err.Error(), "--loop") {
		t.Fatalf("isolated conflicting merge = (%v, %v)", landed, err)
	}
	if rebase, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || rebase.Cause != tasks.RebaseCauseIsolatedConflict {
		t.Fatalf("record after the conflict = %+v, %v, %v", rebase, ok, err)
	}
	s := c.gatherForkStatus(repo, name, tasks.ReadProjectSnapshot(repo, nil))
	if s.stateCell() != "conflict" || !strings.Contains(s.driftLine(), "start a new isolated fork") || strings.Contains(s.driftLine(), "--loop") {
		t.Fatalf("isolated fork after a conflict: state %q, %q", s.stateCell(), s.driftLine())
	}
	// The record is no rebase request: no agent may rebase an isolated fork, so a loop start on the
	// reviewed commit is refused in the terminal with the same ways out as merge, and the person's
	// own commands to discard and start again; one on a branch rewritten off it is refused as without
	// the record, not after "Started".
	var loopBlock *ui.UsageError
	if err := RefuseDivergedFork(repo, identity); !errors.As(err, &loopBlock) ||
		loopBlock.Headline != "Fork "+name+"'s reviewed commits conflict with main" ||
		!strings.Contains(loopBlock.Cause, "No agent ran") ||
		!slices.Contains(loopBlock.Rows, [2]string{"Change main until the fork's commits apply, then merge again:", "coop fork merge " + name}) ||
		!slices.Contains(loopBlock.Rows, [2]string{"Or, if you choose to discard its work, remove the fork:", "coop fork rm " + name + " --force"}) ||
		!slices.ContainsFunc(loopBlock.Rows, func(row [2]string) bool {
			return row[0] == "Then start a new isolated fork from main:" && strings.HasPrefix(row[1], "coop fork "+name+" ") && strings.HasSuffix(row[1], " --isolated")
		}) {
		t.Fatalf("loop start on a conflicted isolated fork = %v; want the isolated conflict refusal", err)
	}
	reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, ws, "reset", "-q", "--hard", "HEAD~1")
	if err := os.WriteFile(filepath.Join(ws, "other.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "other.txt")
	git(t, ws, "commit", "-qm", "a rewrite off the reviewed commit")
	if err := RefuseDivergedFork(repo, identity); err == nil || !strings.Contains(err.Error(), "changed after its final review") {
		t.Fatalf("loop start on a rewritten isolated fork = %v; want the up-front refusal", err)
	}
	git(t, ws, "reset", "-q", "--hard", reviewed)
	conflicting := forkspace.GitOut(repo, "rev-parse", "HEAD")
	holdsNothingLater(t, ws, "after a conflicting merge", conflicting)
	git(t, repo, "reset", "-q", "--hard", before)
	if err := os.WriteFile(filepath.Join(repo, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "later.txt")
	git(t, repo, "commit", "-qm", "the parent moves on without a conflict")
	later := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := RefuseDivergedFork(repo, identity); err == nil || !strings.Contains(err.Error(), "conflicted with main at its last merge, and main has changed since") ||
		!strings.Contains(err.Error(), "coop fork merge "+name) || !strings.Contains(err.Error(), "No agent ran") {
		t.Fatalf("loop start once the branch changed = %v; want the changed-since answer naming the merge", err)
	}
	if landed, err := mergeOneForTest(t, c, repo, "", name, false); !landed || err != nil {
		t.Fatalf("merge once the branch no longer conflicts = (%v, %v)", landed, err)
	}
	holdsNothingLater(t, ws, "after a land", conflicting, later, forkspace.GitOut(repo, "rev-parse", "HEAD"))
}

// holdsNothingLater fails unless the isolated workspace ws holds none of the parent's commits shas and
// borrows no objects through alternates: nothing of the parent enters it after creation.
func holdsNothingLater(t *testing.T, ws, step string, shas ...string) {
	t.Helper()
	for _, sha := range shas {
		if _, err := forkspace.GitOutErr(ws, "cat-file", "-e", sha+"^{commit}"); err == nil {
			t.Errorf("%s: the isolated workspace holds the parent's later commit %s", step, sha)
		}
	}
	if info, err := os.Stat(filepath.Join(ws, ".git", "objects")); err != nil || !info.IsDir() {
		t.Fatalf("%s: the isolated workspace has no object directory of its own: %v", step, err)
	}
	alternates := filepath.Join(ws, ".git", "objects", "info", "alternates")
	if _, err := os.Stat(alternates); err == nil {
		t.Errorf("%s: the isolated workspace borrows objects through %s", step, alternates)
	}
}

// The freeze check counts only the fork's own commits: a merge commit the parent's history already
// holds is not the fork's to answer for.
func TestFreezeCheckIgnoresMergesTheParentAlreadyHas(t *testing.T) {
	repo, ws, _, identity, _ := prepareForkTaskCandidate(t, "task-merge-parent")
	git(t, repo, "checkout", "-q", "-b", "topic")
	if err := os.WriteFile(filepath.Join(repo, "topic.txt"), []byte("topic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "topic.txt")
	git(t, repo, "commit", "-qm", "topic")
	git(t, repo, "checkout", "-q", "main")
	git(t, repo, "merge", "-q", "--no-ff", "-m", "merge topic", "topic")
	git(t, ws, "fetch", "-q", repo, "HEAD")
	git(t, ws, "rebase", "-q", "FETCH_HEAD")
	if err := RefuseCandidateMergeCommits(repo, identity, forkspace.GitOut(ws, "rev-parse", "HEAD")); err != nil {
		t.Fatalf("a fork on top of the parent's own merge was refused: %v", err)
	}
}

// An ordinary fork may merge the parent, or a branch of its own, and still lands as a line of
// commits. An edit made in the merge itself is in none of them, so that land would drop it.
func TestOrdinaryForkMergeCommitNeverLosesItsOwnChange(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	for _, edited := range []bool{false, true} {
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "api")
		if err != nil {
			t.Fatal(err)
		}
		commit(t, ws, "own.txt")
		commit(t, repo, "parent.txt")
		git(t, ws, "fetch", "-q", "origin")
		git(t, ws, "merge", "-q", "--no-commit", "origin/main")
		if edited {
			writeFile(t, filepath.Join(ws, "fixup.txt"), "made in the merge\n")
			git(t, ws, "add", "fixup.txt")
		}
		git(t, ws, "commit", "-qm", "merge the parent")
		commit(t, repo, "later.txt")
		tip, parent := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")

		c := &Control{cfg: &config.Config{}}
		landed, err := mergeOneForTest(t, c, repo, "", "api", false)
		if !edited {
			if err != nil || !landed || !pathExists(filepath.Join(repo, "own.txt")) {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			continue
		}
		var refusal *ui.UsageError
		if landed || !errors.As(err, &refusal) || !strings.Contains(refusal.Headline, "would be lost") {
			t.Fatalf("merge = %v, %v", landed, err)
		}
		if now := forkspace.GitOut(repo, "rev-parse", "HEAD"); now != parent {
			t.Fatalf("the refused merge moved the parent to %s", now)
		}
		if now := forkspace.GitOut(ws, "rev-parse", "refs/heads/api"); now != tip || !pathExists(filepath.Join(ws, "fixup.txt")) || gitDirty(ws) {
			t.Fatalf("the refused merge left the fork at %s, was %s", now, tip)
		}
		// The way out the refusal names keeps the change.
		git(t, ws, "reset", "-q", "--soft", forkspace.GitOut(ws, "merge-base", parent, tip))
		git(t, ws, "commit", "-qm", "one commit")
		if landed, err := mergeOneForTest(t, c, repo, "", "api", false); err != nil || !landed || !pathExists(filepath.Join(repo, "fixup.txt")) {
			t.Fatalf("merge of the straightened fork = %v, %v", landed, err)
		}
	}
}

// A co:op killed between its rebase and its check leaves a straight line without the edit. The next
// merge still finds the commit the branch had, and gives the work back.
func TestMergeKilledAfterItsRebaseStillFindsTheLostMergeEdit(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	for _, test := range []struct {
		name    string
		since   func(t *testing.T, ws, tip string) // what happened to the fork after the kill
		edited  bool
		refusal string // "" when the merge lands
	}{
		{name: "nothing", edited: true, refusal: "would be lost"},
		{name: "a merge with no edit"},
		{name: "a commit on top", edited: true, refusal: "lost changes in an interrupted merge",
			since: func(t *testing.T, ws, _ string) { commit(t, ws, "more.txt") }},
		{name: "a straight line made by hand", edited: true,
			since: func(t *testing.T, ws, tip string) {
				git(t, ws, "reset", "-q", "--hard", tip)
				git(t, ws, "reset", "-q", "--soft", "origin/main")
				git(t, ws, "commit", "-qm", "one commit")
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := initRepo(t)
			ws, err := forkspace.Setup(repo, "api")
			if err != nil {
				t.Fatal(err)
			}
			commit(t, ws, "own.txt")
			commit(t, repo, "parent.txt")
			git(t, ws, "fetch", "-q", "origin")
			git(t, ws, "merge", "-q", "--no-commit", "origin/main")
			if test.edited {
				writeFile(t, filepath.Join(ws, "fixup.txt"), "made in the merge\n")
				git(t, ws, "add", "fixup.txt")
			}
			git(t, ws, "commit", "-qm", "merge the parent")
			commit(t, repo, "later.txt")
			tip, parent := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")

			// What the killed merge had done.
			if err := forkspace.WriteUncheckedRebase(repo, "api", forkspace.UncheckedRebase{Tip: tip, Onto: parent}); err != nil {
				t.Fatal(err)
			}
			c := &Control{cfg: &config.Config{}}
			if err := c.rebaseForkOntoParent(repo, ws, "api", parent, nil); err != nil {
				t.Fatal(err)
			}
			if test.since != nil {
				test.since(t, ws, tip)
			}
			before := forkspace.GitOut(ws, "rev-parse", "HEAD")
			commit(t, repo, "latest.txt") // the parent moves on before the next merge
			parent = forkspace.GitOut(repo, "rev-parse", "HEAD")

			landed, err := mergeOneForTest(t, c, repo, "", "api", false)
			if test.refusal == "" {
				if err != nil || !landed || pathExists(filepath.Join(repo, "fixup.txt")) != test.edited {
					t.Fatalf("merge = %v, %v", landed, err)
				}
				return
			}
			var refusal *ui.UsageError
			if landed || !errors.As(err, &refusal) || !strings.Contains(refusal.Headline, test.refusal) {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			if now := forkspace.GitOut(repo, "rev-parse", "HEAD"); now != parent {
				t.Fatalf("the refused merge moved the parent to %s", now)
			}
			want := tip
			if test.since != nil {
				want = before // later commits are never dropped
			}
			if now := forkspace.GitOut(ws, "rev-parse", "refs/heads/api"); now != want || gitDirty(ws) {
				t.Fatalf("the refused merge left the fork at %s, want %s", now, want)
			}
		})
	}
}

// A conflict refuses the merge and names the rebase to run by hand. The next merge lands that rebase
// with its resolution, and never takes it for one of co:op's that was interrupted, also when the merge
// was killed in its rebase and left its record.
func TestMergeLandsAMergeCommitForkRebasedByHandAfterAConflict(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed=%t", killed), func(t *testing.T) { mergeAfterRebaseByHand(t, killed) })
	}
}

func mergeAfterRebaseByHand(t *testing.T, killed bool) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(dir, file, body string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), body)
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	git(t, ws, "checkout", "-qb", "side")
	commit(ws, "side.txt", "side\n")
	git(t, ws, "checkout", "-q", "api")
	commit(ws, "shared.txt", "the fork's\n")
	git(t, ws, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	commit(repo, "shared.txt", "the project's\n")
	tip, parent := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")

	c := &Control{cfg: &config.Config{}}
	if killed {
		git(t, ws, "fetch", "-q", "origin") // the merge has the parent's commit there before it rebases
		if err := forkspace.WriteUncheckedRebase(repo, "api", forkspace.UncheckedRebase{Tip: tip, Onto: parent, Named: true}); err != nil {
			t.Fatal(err)
		}
	} else {
		landed, err := mergeOneForTest(t, c, repo, "", "api", false)
		var failed *rebaseFailedError
		if landed || !errors.As(err, &failed) || len(failed.conflicts) != 1 || forkspace.GitOut(ws, "rev-parse", "HEAD") != tip {
			t.Fatalf("merge = %v, %v", landed, err)
		}
	}

	// The commands the refusal prints, as the person runs them.
	run := func(args ...string) error {
		cmd := exec.Command("git", forkspace.PersonGitArgs(ws, args...)[1:]...)
		cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		return err
	}
	if run("rebase", parent, "api") == nil {
		t.Fatal("the rebase by hand did not conflict")
	}
	const resolved = "the project's and the fork's\n"
	writeFile(t, filepath.Join(ws, "shared.txt"), resolved)
	if err := errors.Join(run("add", "-u"), run("rebase", "--continue")); err != nil {
		t.Fatal(err)
	}

	landed, err := mergeOneForTest(t, c, repo, "", "api", false)
	got, _ := os.ReadFile(filepath.Join(repo, "shared.txt"))
	if err != nil || !landed || string(got) != resolved || !pathExists(filepath.Join(repo, "side.txt")) {
		t.Fatalf("merge after the rebase by hand = %v, %v; shared.txt = %q", landed, err, got)
	}
}

// A co:op from before mergeRebaseAction was killed right after its rebase, so the reflog has Git's own
// words, as for a rebase by hand. The next merge says once what the rebase left out and moves nothing.
func TestMergeChecksTheRebaseOfAKilledOlderCoop(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%t", edited), func(t *testing.T) {
			repo := initRepo(t)
			ws, err := forkspace.Setup(repo, "api")
			if err != nil {
				t.Fatal(err)
			}
			commit := func(dir, file string) {
				t.Helper()
				writeFile(t, filepath.Join(dir, file), file+"\n")
				git(t, dir, "add", file)
				git(t, dir, "commit", "-qm", file)
			}
			commit(ws, "own.txt")
			commit(repo, "parent.txt")
			git(t, ws, "fetch", "-q", "origin")
			git(t, ws, "merge", "-q", "--no-commit", "origin/main")
			if edited {
				writeFile(t, filepath.Join(ws, "fixup.txt"), "made in the merge\n")
				git(t, ws, "add", "fixup.txt")
			}
			git(t, ws, "commit", "-qm", "merge the parent")
			commit(repo, "later.txt")
			tip, parent := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")
			if err := forkspace.WriteUncheckedRebase(repo, "api", forkspace.UncheckedRebase{Tip: tip, Onto: parent}); err != nil {
				t.Fatal(err)
			}
			git(t, ws, "fetch", "-q", "origin")
			git(t, ws, "rebase", "-q", parent, "api")
			rebased := forkspace.GitOut(ws, "rev-parse", "HEAD")

			c := &Control{cfg: &config.Config{}}
			landed, err := mergeOneForTest(t, c, repo, "", "api", false)
			if edited {
				var refusal *ui.UsageError
				if landed || !errors.As(err, &refusal) || !strings.Contains(refusal.Headline, "lost changes in an interrupted merge") {
					t.Fatalf("merge = %v, %v", landed, err)
				}
				if forkspace.GitOut(repo, "rev-parse", "HEAD") != parent || forkspace.GitOut(ws, "rev-parse", "refs/heads/api") != rebased {
					t.Fatal("the refusal moved a branch, which can hold a rebase by hand")
				}
				landed, err = mergeOneForTest(t, c, repo, "", "api", false)
			}
			if err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
		})
	}
}

// The parent already has one of the fork's commits as a cherry-pick, so the rebase drops it. Nothing
// is lost, unless the merge commit held an edit too.
func TestMergeCommitForkLandsWhenTheParentPickedItsCommit(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	for _, isolated := range []bool{false, true} {
		for _, edited := range []bool{false, true} {
			name, c := "api", &Control{cfg: &config.Config{}}
			var repo, ws string
			if isolated {
				var identity forkspace.Identity
				repo, ws, identity, c = isolatedTestFork(t)
				name = identity.Name
			} else {
				var err error
				repo = initRepo(t)
				if ws, err = forkspace.Setup(repo, name); err != nil {
					t.Fatal(err)
				}
			}
			git(t, ws, "checkout", "-qb", "side")
			commit(t, ws, "side.txt")
			git(t, ws, "checkout", "-q", name)
			commit(t, ws, "own.txt")
			picked := forkspace.GitOut(ws, "rev-parse", "HEAD")
			git(t, ws, "merge", "-q", "--no-commit", "side")
			if edited {
				writeFile(t, filepath.Join(ws, "fixup.txt"), "made in the merge\n")
				git(t, ws, "add", "fixup.txt")
			}
			git(t, ws, "commit", "-qm", "merge side")
			commit(t, repo, "parent.txt")
			git(t, repo, "fetch", "-q", ws, picked)
			git(t, repo, "cherry-pick", picked)

			landed, err := mergeOneForTest(t, c, repo, "", name, false)
			if edited {
				if landed || err == nil || !strings.Contains(err.Error(), "would be lost") {
					t.Fatalf("isolated %v: merge = %v, %v", isolated, landed, err)
				}
			} else if err != nil || !landed || !pathExists(filepath.Join(repo, "side.txt")) {
				t.Fatalf("isolated %v: merge = %v, %v", isolated, landed, err)
			}
		}
	}
}

func TestIsolatedForkMergeCommitNeverLosesItsOwnChange(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	for _, edited := range []bool{false, true} {
		repo, ws, identity, c := isolatedTestFork(t)
		base := forkspace.GitOut(ws, "rev-parse", "HEAD")
		git(t, ws, "checkout", "-qb", "side")
		commit(t, ws, "side.txt")
		git(t, ws, "checkout", "-q", identity.Name)
		commit(t, ws, "own.txt")
		git(t, ws, "merge", "-q", "--no-commit", "side")
		if edited {
			writeFile(t, filepath.Join(ws, "fixup.txt"), "made in the merge\n")
			git(t, ws, "add", "fixup.txt")
		}
		git(t, ws, "commit", "-qm", "merge side")
		commit(t, repo, "parent.txt")
		tip, parent := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")

		landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
		if !edited {
			if err != nil || !landed || !pathExists(filepath.Join(repo, "side.txt")) {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			continue
		}
		if landed || err == nil || !strings.Contains(err.Error(), "merge commit holds changes that would be lost") {
			t.Fatalf("merge = %v, %v", landed, err)
		}
		if forkspace.GitOut(repo, "rev-parse", "HEAD") != parent || forkspace.GitOut(ws, "rev-parse", "HEAD") != tip {
			t.Fatal("the refused merge moved a branch")
		}
		// What the refusal suggests keeps the edit and merges.
		git(t, ws, "reset", "-q", "--soft", base)
		git(t, ws, "commit", "-qm", "one commit")
		if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); err != nil || !landed {
			t.Fatalf("merge of the single commit = %v, %v", landed, err)
		}
		if !pathExists(filepath.Join(repo, "fixup.txt")) {
			t.Fatal("the edit made in the merge did not land")
		}
	}
}
