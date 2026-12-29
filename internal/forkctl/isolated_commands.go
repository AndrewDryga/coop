package forkctl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func (c *Control) forkMergeIsolatedCommand(repo, name string, identity forkspace.Identity, force, yes, skipEmpty bool, gate selectGate) (int, error) {
	declined := false
	result, err := func() (mergeOutcome, error) {
		unlock, err := lockForkForMerge(repo, name)
		if err != nil {
			return mergeOutcome{}, err
		}
		defer unlock()
		current, isolated, err := isolatedForkIdentity(repo, name)
		if err != nil || !isolated || current != identity {
			return mergeOutcome{}, errors.Join(errors.New("isolated fork generation changed before merge"), err)
		}
		_, pending, err := readIsolatedIntent(repo, identity)
		if err != nil {
			return mergeOutcome{}, err
		}
		var plan gatePlan
		if !pending {
			if !yes && !ui.CanAsk() {
				return mergeOutcome{}, mergeNeedsConfirmation()
			}
			// Before the gate image: --force is refused anyway, so it must not build or pull one first.
			if force {
				return mergeOutcome{}, isolatedForceRefusal()
			}
			plan, err = gate()
			if err != nil {
				return mergeOutcome{}, err
			}
		}
		return c.mergeIsolatedLocked(repo, plan, name, identity, force, skipEmpty, func(candidate isolatedCandidate) bool {
			count, _ := observed(candidate.dir, "rev-list", "--count", candidate.parent.Head+".."+candidate.head)
			n, _ := strconv.Atoi(count)
			branch := strings.TrimPrefix(candidate.parent.Target, "refs/heads/")
			ui.Note("Publish isolated fork %s into %s", name, branch)
			// The fork's own commit is the one its review read; what publishes is that work rebased
			// onto the branch, a new commit, so the header names both.
			if candidate.head == candidate.sourceHead {
				ui.Note("  %s · fork commit %s", ui.Count(n, "commit"), candidate.head)
			} else {
				ui.Note("  %s · fork commit %s, rebased onto %s as %s", ui.Count(n, "commit"), candidate.sourceHead[:12], branch, candidate.head[:12])
			}
			// [Y/n], as merge's land step: see approve for why a land may default to Yes.
			if !approve("Publish these commits?", yes) {
				ui.Note("Cancelled. Parent source, index and refs are unchanged.")
				declined = true
				return false
			}
			return true
		})
	}()
	defer result.approval.close()
	if err != nil {
		if result.landed {
			ui.Note("The isolated fork's commits are in the parent repository. Remaining steps are recorded for recovery.")
		}
		// A publication nothing could confirm is refused before anything lands, as rejected input.
		var refused *ui.UsageError
		if errors.As(err, &refused) && refused.ExitCode == 0 {
			return 2, err
		}
		if errors.As(err, &refused) && refused.ExitCode == ExitCheckoutChanged {
			return ExitCheckoutChanged, err
		}
		return 1, err
	}
	if declined {
		return 1, nil // nothing changed, as after any declined confirmation
	}
	if result.skipped {
		if skipEmpty {
			ui.Note("Skipped %s — no new commits or active task bookkeeping.", name)
		}
		return 0, nil
	}
	if !result.landed {
		return 1, errors.New("isolated publication did not land")
	}
	ui.Note("") // a section of its own, after the landing's gate output and any warning
	ui.OK("Published isolated fork %s", name)
	if err := result.approval.validateRemoval(repo, name); err != nil {
		ui.Note("Kept fork %s — %v", name, err)
		return 0, nil
	}
	if forkHasServices(repo, name) {
		ui.Note("Deletion also removes this fork's service containers, volumes and stored data.")
	}
	if ui.DestroyGate("Delete the merged fork", yes) != nil {
		ui.Note("Kept fork %s; future publication starts after its exact published source boundary.", name)
		return 0, nil
	}
	if err := c.destroyLanded(repo, name, result.approval); err != nil {
		return 1, err
	}
	ui.OK("Deleted fork %s", name)
	return 0, nil
}

func (c *Control) forkMergeIsolatedBatch(repo string, names []string, force, yes bool, gate selectGate) (int, error) {
	ref, err := mergeParentRef(repo)
	if err != nil {
		return 1, err
	}
	batchGate := func() (gatePlan, error) {
		plan, err := gate()
		plan.parentRef = ref
		return plan, err
	}
	if err := ui.DestroyGate("Merge and delete forks that land", yes); err != nil {
		return ui.DeclineExit(err), ForkCancelled(err, "coop fork merge", "No fork was merged or deleted.")
	}
	for _, name := range names {
		if err := checkMergeParentRef(repo, ref); err != nil {
			return 1, err
		}
		if forkspace.NeedsStop(repo, name) {
			ui.Note("Kept fork %s — stop its active worker or finish cleanup first.", name)
			continue
		}
		identity, isolated, err := isolatedForkIdentity(repo, name)
		if err != nil {
			return 1, err
		}
		if isolated {
			if code, err := c.forkMergeIsolatedCommand(repo, name, identity, force, true, true, batchGate); code != 0 || err != nil {
				return code, err
			}
		} else {
			// The single merge gives an empty fork a no-op landing and deletes it; a batch keeps it,
			// as forkMergeAll does and the docs promise.
			if empty, err := ordinaryForkHasNothingToLand(repo, name); err != nil {
				return 1, err
			} else if empty {
				ui.Note("Skipped %s — no new commits or pending landing.", name)
				continue
			}
			if code, err := c.mergeSelected(repo, name, false, force, true, batchGate); code != 0 || err != nil {
				return code, err
			}
		}
	}
	return 0, nil
}

// ordinaryForkHasNothingToLand is mergeOneMode's skipEmpty test for an ordinary fork: no commit
// the parent lacks, no interrupted land, and no task records left to finish.
func ordinaryForkHasNothingToLand(repo, name string) (bool, error) {
	if merged, _, _ := forkWork(repo, forkspace.Workspace(repo, name)); !merged {
		return false, nil
	}
	identity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !hasGeneration {
		return err == nil, err
	}
	if pending, err := ForkHasPendingLand(repo, identity); err != nil || pending {
		return false, err
	}
	summary, err := tasks.ReadForkTaskStateSummary(repo, identity)
	if err != nil {
		return false, err
	}
	return !summary.Active(), nil
}

// asJSON prints the review as JSON (printReviewJSON) instead of the dossier.
func (c *Control) forkReviewIsolated(repo, ws, name string, identity forkspace.Identity, stat, tool, open, gate, asJSON bool) (int, error) {
	unlock, err := lockForkForMerge(repo, name)
	if err != nil {
		return 1, err
	}
	defer unlock()
	if pending, err := ForkHasPendingLand(repo, identity); err != nil {
		return 1, err
	} else if pending {
		return 1, fmt.Errorf("%s has a pending isolated publication; reconcile it with coop fork merge %s", name, name)
	}
	candidate, err := captureIsolatedCandidate(repo, name, identity, false, true)
	if err != nil {
		return 1, err
	}
	defer func() { candidate.cleanup() }()
	conflict := len(candidate.conflict) > 0
	if conflict {
		recordIsolatedReviewConflict(repo, candidate)
		// The editor would get the files as they will merge, and a conflict has none.
		if open {
			return 1, &isolatedConflictError{name: name, branch: gitBranch(repo), files: candidate.conflict}
		}
	} else {
		closeIsolatedReviewedConflict(repo, candidate)
	}
	checks, err := c.gateFor(repo)
	if err != nil {
		return 1, err
	}
	outcome := forkReviewGateUnchecked
	var results []checkResult
	// The dossier is the diff HEAD...ref in the copy: the rebased commits against the parent's commit,
	// or, when the rebase conflicted, the fork's own commits against where its published work ends.
	base, tip := candidate.parent.Head, candidate.head
	if conflict {
		outcome = forkReviewGateConflict
		if gate {
			recordConflictRun(repo, candidate.parent.Head, checkSubject{fork: name, commit: candidate.sourceHead}, checks, candidate.conflict)
		}
		base, tip = candidate.upstream, candidate.sourceHead
	} else if gate {
		plan, err := c.prepareGate(repo, checks)
		if err != nil {
			return 1, err
		}
		if plan.image == "" {
			outcome = forkReviewGateNone
		} else if run, err := c.gateIsolatedCandidate(repo, plan, candidate, true); errors.Is(err, errIsolatedGateRed) && asJSON {
			results = run.results
			outcome = forkReviewGateRed // the review reports red checks; it is the checks that could not run that fail it
		} else if err != nil {
			return 1, err
		} else {
			results = run.results
			outcome = forkReviewGateGreen
		}
	}
	ref := "refs/heads/" + name
	// The rebased commits have ids that exist only in the copy, so the dossier lists the fork's own,
	// as an ordinary fork's review does.
	commits := candidate.upstream + ".." + candidate.sourceHead
	if err := forkspace.GitRefCommand(context.Background(), candidate.dir, "update-ref", ref, tip).Run(); err != nil {
		return 1, err
	}
	if err := forkspace.CheckoutIndependent(context.Background(), candidate.dir, base, ""); err != nil {
		return 1, err
	}
	ui.Note("The review uses a private copy of the committed files in %s. Your project's Git refs and the agent's workspace are unchanged.", candidate.dir)
	into := strings.TrimPrefix(candidate.parent.Target, "refs/heads/")
	if into == "" {
		into = "detached parent " + candidate.parent.Head
	}
	gateState := forkReviewGate{outcome: outcome, configured: len(checks) > 0, checks: checks, results: results, isolated: true, conflictFiles: candidate.conflict}
	local, err := reviewLocalFiles(repo, ws, true)
	if err != nil {
		return 1, err
	}
	if asJSON {
		brief, err := readForkBrief(candidate.dir, repo, into, commits, name, ref, gateState)
		if err != nil {
			return 1, err
		}
		cost, _, _ := c.host.forkCost(ws)
		out := reviewJSONOut{isolated: true, local: local, cost: cost, ref: ref}
		if !stat {
			out.diffRepo = candidate.dir
		}
		if err := printReviewJSON(brief, out); err != nil {
			return 1, err
		}
		return outcome.exitCode(), nil
	}
	if err := c.forkBriefAt(candidate.dir, repo, into, commits, name, ref, gateState); err != nil {
		return 1, err
	}
	local.report()
	if len(local.files) > 0 {
		ui.Note("Uncommitted source changes are not in this review; commit intended work in the fork first.")
	}
	switch {
	case open:
		if err := forkspace.CheckoutIndependent(context.Background(), candidate.dir, candidate.head, ""); err != nil {
			return 1, err
		}
		if err := forkspace.HydrateLFS(context.Background(), candidate.dir, candidate.head, forkspace.ProjectLFS(repo)); err != nil {
			return 1, err
		}
		preview := candidate.dir
		candidate.dir = "" // GUI tools may return before their window closes.
		ui.Note("The editor opens that copy, not the agent's workspace. Edits there are never merged.")
		ui.Note("Deleting the fork removes the copy.%s", removeSooner("it", preview))
		return c.openInEditor(preview, name)
	case tool:
		if t := gitGlobalOut("diff.tool"); t != "" {
			if err := gitInteractive(candidate.dir, "-c", "diff.tool="+t, "-c", "difftool."+t+".cmd="+gitGlobalOut("difftool."+t+".cmd"), "difftool", "HEAD..."+ref); err != nil {
				return 0, err
			}
			return outcome.exitCode(), nil
		}
		ui.Note("No global Git diff tool is configured. Showing the diff here.")
	case stat:
		return outcome.exitCode(), nil
	case conflict:
		// A review command gets the files as they will merge, and a conflict has none: the diff below.
	case c.cfg.ReviewCmd != "":
		preview, err := candidate.committedPreview(repo)
		if err != nil {
			return 1, err
		}
		comparison := candidate.dir
		candidate.dir = ""
		ui.Note("Your review command runs in that copy. The fork's committed files, as they will merge, are in %s.", preview)
		ui.Note("Neither copy is ever merged. Deleting the fork removes both.%s", removeSooner("both", preview, comparison))
		return c.runReviewCmd(comparison, preview, name, ref)
	}
	if err := gitInteractive(candidate.dir, "diff", "--no-ext-diff", "HEAD..."+ref); err != nil {
		return 0, err
	}
	return outcome.exitCode(), nil
}

// recordIsolatedReviewConflict keeps the conflict a review's private rebase found, as a refused merge
// does, so coop fork ls shows it. It records for the fork's reviewed commit only, with the parent
// still on the commit the copy rebased onto; a fork with no reviewed work, or with commits newer than
// its review, gets no record. The caller holds the fork's lifecycle lock. A record that cannot be
// written leaves the review as it was without one: it still reports the conflict.
func recordIsolatedReviewConflict(repo string, candidate isolatedCandidate) {
	reviewed, ok, err := tasks.ReadForkCandidate(repo, candidate.identity)
	if err != nil || !ok || reviewed.Head != candidate.sourceHead || forkspace.GitOut(repo, "rev-parse", "HEAD") != candidate.parent.Head {
		return
	}
	// The same record again would only change its time.
	open, requested, err := tasks.ReadForkCandidateRebase(repo, candidate.identity)
	if err != nil || requested && open.Cause == tasks.RebaseCauseIsolatedConflict && open.Onto == candidate.parent.Head {
		return
	}
	_ = tasks.RequestForkCandidateRebaseLocked(repo, reviewed, candidate.parent.Head, gitBranch(repo), tasks.RebaseCauseIsolatedConflict)
}

// closeIsolatedReviewedConflict is recordIsolatedReviewConflict's other half: the private rebase had
// no conflict, so the conflict an earlier merge or review recorded for the fork's reviewed commit no
// longer holds on the parent commit the copy rebased onto. A record that the change would land
// changed stays: a clean rebase shows nothing about it. The caller holds the fork's lifecycle lock,
// which it got only with no box of the fork registered.
func closeIsolatedReviewedConflict(repo string, candidate isolatedCandidate) {
	reviewed, ok, err := tasks.ReadForkCandidate(repo, candidate.identity)
	if err != nil || !ok || reviewed.Head != candidate.sourceHead || forkspace.GitOut(repo, "rev-parse", "HEAD") != candidate.parent.Head {
		return
	}
	if open, requested, err := tasks.ReadForkCandidateRebase(repo, candidate.identity); err != nil || !requested || open.Cause != tasks.RebaseCauseIsolatedConflict {
		return
	}
	_ = tasks.CloseForkCandidateRebaseLocked(repo, reviewed)
}

// removeSooner ends a note about private copies a review keeps with the command that removes them
// before the fork is deleted, or with nothing when a path has a character no one could paste.
func removeSooner(what string, folders ...string) string {
	words := []string{"rm", "-r"}
	for _, folder := range folders {
		quoted, ok := ui.ShellWord(folder)
		if !ok {
			return ""
		}
		words = append(words, quoted)
	}
	return " To remove " + what + " sooner, run: " + strings.Join(words, " ")
}
