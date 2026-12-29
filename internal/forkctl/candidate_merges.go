package forkctl

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork candidate is reviewed as its diff, but `git rebase` lands it as the commits beneath that
// diff: it flattens a merge commit and replays every commit under it. A change a merge resolution
// dropped is not in the reviewed diff and comes back at merge, so a candidate holding a merge commit
// is refused when its round is frozen for review and again before it lands.

// mergeCommitsSubject names a fork's merge commits as the start of a sentence: "Commit a merges".
func mergeCommitsSubject(merges []string) string {
	shown := make([]string, 0, 3)
	for _, sha := range merges {
		if len(shown) == 3 {
			break
		}
		shown = append(shown, sha[:12])
	}
	more := ""
	if len(merges) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(merges)-len(shown))
	}
	subject := "Commit " + shown[0] + " merges"
	if len(merges) > 1 {
		subject = "Commits " + strings.Join(shown, ", ") + more + " merge"
	}
	return subject
}

// mergeCommitsCause says which merge commits a fork's candidate holds, and why that stops it.
func mergeCommitsCause(merges []string) string {
	return mergeCommitsSubject(merges) + " two lines of history. A merge lands the fork as a straight line of " +
		"its commits, which can bring back changes that the merge's own diff, the one a review reads, does not show. " +
		"co:op reviews and merges only a straight line of commits."
}

// refuseReviewedMergeCommits stops the land of an ordinary fork's reviewed candidate that holds a
// merge commit the parent's HEAD does not have, a round reviewed before Coop refused them at review.
// It records a rebase request with the merges cause: no agent pass straightens a merge (one that
// keeps it only ends in the same refusal), so the refusal names the git rebase onto the branch's
// commit that a person runs, and the fork's loop then checks and reviews the straight line in full,
// as after any rebase made by hand. The caller holds the lifecycle lock and has fetched the fork's
// commits into the parent; the parent's commit is fetched into the fork here so the rebase it names
// can run.
func (c *Control) refuseReviewedMergeCommits(repo, name string, candidate tasks.ForkCandidate) error {
	branch := gitBranch(repo)
	onto, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("%s: read the parent commit: %w", name, err)
	}
	merges, err := tasks.MergeCommitsOutside(repo, onto, candidate.Head)
	if err != nil {
		return fmt.Errorf("%s: check its reviewed commits for merge commits: %w", name, err)
	}
	if len(merges) == 0 {
		return nil
	}
	ws := forkspace.Workspace(repo, name)
	if err := forkspace.GitFetchPinnedContext(context.Background(), repo, ws, onto); err != nil {
		return fmt.Errorf("%s: fetching the parent into the fork: %w", name, err)
	}
	if branch == "" || gitBranch(repo) != branch || forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}") != onto {
		return fmt.Errorf("%s: the parent changed while checking merge commits, retry the merge", name)
	}
	if err := tasks.RequestForkCandidateRebaseLocked(repo, candidate, onto, branch, tasks.RebaseCauseMerges); err != nil {
		return err
	}
	return MergeCommitsError(ws, name, onto, merges, " Nothing was merged.")
}

// isolatedUnpublishedBase is the source commit above which an isolated fork's work is not published
// yet: the last publication's source head, or the creation base before any.
func isolatedUnpublishedBase(repo string, identity forkspace.Identity) (string, error) {
	var record isolatedSourceRecord
	ok, err := readIsolatedRecord(isolatedSourcePath(repo, identity), &record)
	if err != nil {
		return "", err
	}
	if !ok {
		return forkspace.IsolatedCreationBase(repo, identity)
	}
	if err := validateIsolatedSource(record, identity); err != nil {
		return "", errors.New("invalid isolated published source boundary")
	}
	return record.Head, nil
}

// RefuseCandidateMergeCommits refuses to freeze a review round at head when the fork's own commits,
// those its parent branch does not have, include a merge commit. An ordinary fork's are the ones the
// parent's HEAD does not reach, which the host fetches into the fork to tell; an isolated fork's are
// the ones above its published source boundary.
func RefuseCandidateMergeCommits(repo string, identity forkspace.Identity, head string) error {
	ws := forkspace.Workspace(repo, identity.Name)
	name := identity.Name
	var base string
	if _, isolated, err := isolatedForkIdentity(repo, name); err != nil {
		return err
	} else if isolated {
		if base, err = isolatedUnpublishedBase(repo, identity); err != nil {
			return err
		}
	} else {
		if base = forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}"); base == "" {
			return nil // a parent with no commit yet has nothing a merge could hide below
		}
		if err := forkspace.GitFetchPinnedContext(context.Background(), repo, ws, base); err != nil {
			return fmt.Errorf("fork %s: fetching the parent into the fork to check its commits: %w", name, err)
		}
	}
	merges, err := tasks.MergeCommitsOutside(ws, base, head)
	if err != nil {
		return fmt.Errorf("fork %s: check its commits for merge commits: %w", name, err)
	}
	if len(merges) == 0 {
		return nil
	}
	// A later round must keep the last reviewed round's commits, so the straight line starts there
	// when that round has no merge of its own.
	if reviewed, ok, err := tasks.LastReviewedForkHead(repo, identity); err == nil && ok {
		if below, err := tasks.MergeCommitsOutside(ws, base, reviewed); err == nil && len(below) == 0 {
			base = reviewed
		}
	}
	return MergeCommitsError(ws, name, base, merges, " Nothing was reviewed.")
}

// refuseLostMergeWork refuses to land an ordinary fork, one with no reviewed candidate, whose merge
// commit held a change the rebase left out or undid. tip is the fork's branch before the rebase onto
// parent and rebased after it, which is checked out. A refusal puts the branch back on tip, the only
// commit that has the work.
func refuseLostMergeWork(repo, ws, name, parent, tip, rebased string) error {
	base, merges, err := lostMergeWork(ws, name, parent, tip, rebased)
	if err == nil && len(merges) == 0 {
		return nil
	}
	if resetErr := resetFork(repo, ws, parent, rebased, tip); resetErr != nil {
		return errors.Join(fmt.Errorf("%s: the rebase changed what its merge commit holds, and its branch could not go back to %s: %w", name, tip, resetErr), err)
	}
	if err != nil {
		return err
	}
	return lostMergeWorkError(name, base, merges)
}

// lostMergeWork is the fork's own merge commits when they held a change the rebase left out or undid,
// and none otherwise: a resolution, or an edit made as part of the merge, is in no commit the rebase
// replays. A merge that only joined two lines lands the same change. base is the commit the fork's
// change starts from.
func lostMergeWork(ws, name, parent, tip, rebased string) (base string, merges []string, err error) {
	if tip == rebased {
		return "", nil, nil
	}
	if merges, err = ownMergeCommits(ws, parent, tip); err != nil {
		return "", nil, fmt.Errorf("%s: check its commits for merge commits: %w", name, err)
	}
	if len(merges) == 0 {
		return "", nil, nil
	}
	base, err = forkspace.GitOutErr(ws, "merge-base", parent, tip)
	var before, after string
	if err == nil {
		before, err = lineEdits(ws, base, tip)
	}
	if err == nil {
		after, err = lineEdits(ws, parent, rebased)
	}
	if err != nil {
		return "", nil, fmt.Errorf("%s: compare the fork's change before and after the rebase: %w", name, err)
	}
	if before == after || landsWholeChange(ws, parent, tip, rebased) {
		return "", nil, nil
	}
	return base, merges, nil
}

// landsWholeChange reports whether the rebased commits hold what merging tip into parent gives. Line
// edits alone tell too little: a rebase drops a commit the parent already has under another name, such
// as a cherry-pick, so its lines are missing from the change and lost nowhere. A merge that conflicts
// or cannot run says nothing, and the refusal stands.
func landsWholeChange(dir, parent, tip, rebased string) bool {
	tree, _, err := forkspace.MergeTrees(context.Background(), dir, parent, tip)
	return err == nil && tree != "" && tree == forkspace.GitOut(dir, "rev-parse", "--verify", rebased+"^{tree}")
}

// checkInterruptedRebase does what a merge killed right after its rebase did not get to:
// refuseLostMergeWork, against the commit the branch had before. A fork with commits on top of that
// rebase keeps them: its refusal moves nothing and is given once, as only the person can put the
// change back. So does a rebase that only looks like co:op's own (interruptedRebaseResult).
func checkInterruptedRebase(repo, ws, name string) error {
	started, ok, err := forkspace.ReadUncheckedRebase(repo, name)
	if err != nil {
		return fmt.Errorf("%s: read the record of its interrupted merge: %w", name, err)
	}
	if !ok {
		return nil
	}
	branch, rebased, own, err := interruptedRebaseResult(ws, name, started)
	if err != nil {
		return fmt.Errorf("%s: find what its interrupted merge did: %w", name, err)
	}
	if rebased != "" {
		if own && branch == rebased && forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD") == "refs/heads/"+name {
			if err := refuseLostMergeWork(repo, ws, name, started.Onto, started.Tip, rebased); err != nil {
				return err
			}
		} else if _, merges, lostErr := lostMergeWork(ws, name, started.Onto, started.Tip, rebased); lostErr != nil {
			return lostErr
		} else if len(merges) > 0 {
			after := "The interrupted merge rebased the fork without them, and the fork has changed since."
			if !own {
				after = "The fork was rebased without them, by the interrupted merge or by hand."
			}
			err = ui.CommandFailed("Fork "+name+" lost changes in an interrupted merge",
				mergeCommitsSubject(merges)+" two lines of history and held changes of its own. "+after+" Nothing was merged.",
				[2]string{"Open the fork:", "coop fork open " + name},
				[2]string{"See those changes and commit what is missing:", "git show " + strings.Join(merges, " ")},
				[2]string{"Then merge it:", "coop fork merge " + name})
		}
	}
	return errors.Join(err, forkspace.RemoveUncheckedRebase(repo, name))
}

// mergeRebaseAction starts the reflog lines of a merge's own rebase. A person who rebases the fork by
// hand onto the same commit, after a co:op killed in its rebase, leaves Git's "rebase": that branch holds
// their resolutions, and no merge puts it back.
const mergeRebaseAction = "co:op merge"

// interruptedRebaseResult is the fork's branch, and the commit the recorded rebase left it on while
// the branch still has that commit: "" when the rebase never finished, or the branch was moved off
// its result. Only the branch's reflog has that commit, which later work can cover. own is false when a
// person may have made that rebase: the record of an older co:op, whose rebase left Git's words too.
func interruptedRebaseResult(ws, name string, started forkspace.UncheckedRebase) (branch, rebased string, own bool, err error) {
	ref := "refs/heads/" + name
	if branch, err = forkspace.GitOutErr(ws, "rev-parse", "--verify", ref+"^{commit}"); err != nil {
		return "", "", false, err
	}
	out, err := forkspace.GitOutErr(ws, "log", "--walk-reflogs", "--format=%H %gs", ref, "--")
	if err != nil {
		return "", "", false, err
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines[:len(lines)-1] {
		commit, message, _ := strings.Cut(line, " ")
		before, _, _ := strings.Cut(lines[i+1], " ")
		own = strings.HasPrefix(message, mergeRebaseAction+" ")
		if before != started.Tip || !strings.HasSuffix(message, started.Onto) ||
			!own && (started.Named || !strings.HasPrefix(message, "rebase ")) {
			continue
		}
		gone, err := observed(ws, "rev-list", "--max-count=1", branch+".."+commit)
		if err != nil || gone != "" {
			return branch, "", false, err
		}
		return branch, commit, own, nil
	}
	return branch, "", false, nil
}

// refuseLostIsolatedMergeWork is refuseLostMergeWork for an isolated fork without a reviewed
// candidate. Its rebase ran in the private copy, so the fork itself never moved.
func refuseLostIsolatedMergeWork(name string, candidate isolatedCandidate) error {
	merges, err := ownMergeCommits(candidate.dir, candidate.upstream, candidate.sourceHead)
	if err != nil {
		return fmt.Errorf("%s: check its commits for merge commits: %w", name, err)
	}
	if len(merges) == 0 {
		return nil
	}
	before, err := lineEdits(candidate.dir, candidate.upstream, candidate.sourceHead)
	if err != nil {
		return fmt.Errorf("%s: read the fork's change: %w", name, err)
	}
	after, err := lineEdits(candidate.dir, candidate.parent.Head, candidate.head)
	if err != nil {
		return fmt.Errorf("%s: read the change the merge would make: %w", name, err)
	}
	if before == after || landsWholeChange(candidate.dir, candidate.parent.Head, candidate.sourceHead, candidate.head) {
		return nil
	}
	return lostMergeWorkError(name, candidate.upstream, merges)
}

// ownMergeCommits is the merge commits in head's history that below's lacks, as Git walks it.
// tasks.MergeCommitsOutside reads raw objects and refuses past a limit, which a fork without
// reviewed work must still merge.
func ownMergeCommits(dir, below, head string) ([]string, error) {
	out, err := observed(dir, "rev-list", "--merges", below+".."+head)
	return strings.Fields(out), err
}

// resetFork puts the fork's checked out branch and files back from one commit on another. onto is the
// project's commit the fork was rebased onto.
func resetFork(repo, ws, onto, from, to string) error {
	if _, err := forkGitOut(ws, "reset", "--hard", "--quiet", to); err != nil {
		return err
	}
	return movedFiles(repo, ws, onto, from, to).restore()
}

func lostMergeWorkError(name, base string, merges []string) error {
	return ui.CommandFailed("Fork "+name+"'s merge commit holds changes that would be lost",
		mergeCommitsSubject(merges)+" two lines of history. co:op merges a fork as a straight line of its commits, "+
			"and here that line does not add up to the fork's change: a resolution or an edit made in the merge itself is missing or undone. "+
			"Nothing was merged, and the fork is unchanged.",
		[2]string{"Open the fork:", "coop fork open " + name},
		[2]string{"Turn its commits into one that keeps everything:", "git reset --soft " + base[:12] + " && git commit"},
		[2]string{"Then merge it:", "coop fork merge " + name})
}

// MergeCommitsError is the one refusal of a fork whose commits above base include a merge commit,
// which loop, merge and ls all give: the git rebase onto base that makes them a straight line, then
// the loop. A rebase flattens a merge, so a change a merge resolution dropped comes back, and the
// review of the straight line sees it.
func MergeCommitsError(ws, name, base string, merges []string, tail string) error {
	cause := "They include a merge commit. co:op reviews and merges only a straight line of commits."
	if len(merges) > 0 {
		cause = mergeCommitsCause(merges)
	}
	return ui.CommandFailed("Fork "+name+"'s commits include a merge commit", cause+tail,
		[2]string{"Make its commits a straight line, then review them:", ForkGitCommand(ws, "rebase", base) + " && coop fork " + name + " --loop"}, ForkGitDrivers,
		[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
}
