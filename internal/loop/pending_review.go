package loop

import (
	"fmt"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func pendingReviewIDs(cohort tasks.PendingReviewCohort, phases ...tasks.PendingReviewPhase) []string {
	wanted := map[tasks.PendingReviewPhase]bool{}
	for _, phase := range phases {
		wanted[phase] = true
	}
	var ids []string
	for _, subject := range cohort.Subjects {
		if len(wanted) == 0 || wanted[subject.Phase] {
			ids = append(ids, subject.Task.Ref.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// A host can complete a deferred cohort's rework during this review. Its existing contract
// still owns that completion; it must not enter this run's folder-diff subject list.
func deferredReviewIDs(cohort tasks.PendingReviewCohort) []string {
	return pendingReviewIDs(tasks.PendingReviewCohort{Subjects: cohort.Deferred})
}

func otherReviewIDs(cohort tasks.PendingReviewCohort) []string {
	records := slices.Clone(cohort.Deferred)
	for _, record := range cohort.Parked {
		// A parked task may be unblocked and completed after this snapshot was loaded.
		if record.Plan.CohortID != cohort.Plan.CohortID {
			records = append(records, record)
		}
	}
	return pendingReviewIDs(tasks.PendingReviewCohort{Subjects: records})
}

func hasOtherPendingReviews(cohort tasks.PendingReviewCohort) bool {
	// With no active plan selected, parked debt must not stop ordinary queue work.
	return cohort.Plan.CohortID != "" && len(otherReviewIDs(cohort)) > 0
}

func newlyFinishedForReview(before, now map[string]string, cohort tasks.PendingReviewCohort) []string {
	other := otherReviewIDs(cohort)
	return slices.DeleteFunc(newlyFinished(before, now), func(subject string) bool {
		id, _, _ := strings.Cut(subject, " — ")
		return slices.Contains(other, id)
	})
}

func noteDeferredFinalReviews(cohort tasks.PendingReviewCohort) {
	if len(cohort.Deferred) > 0 {
		// The loader orders deferred contracts by creation time, then cohort ID.
		ui.Note("Final review deferred to the next run for %s: %s. Continue with: %s",
			ui.Count(len(cohort.Deferred), "task"), strings.Join(deferredReviewIDs(cohort), ", "),
			cohort.Deferred[0].Plan.ReviewOnlyCommand())
	}
	if cohort.Plan.CohortID != "" {
		parked := withoutReviewIDs(otherReviewIDs(cohort), deferredReviewIDs(cohort))
		if len(parked) > 0 {
			ui.Note("Final review deferred for %s blocked in other cohorts: %s. Answer with: coop tasks decisions -i",
				ui.Count(len(parked), "task"), strings.Join(parked, ", "))
		}
	}
}

func pendingReviewRecordsForIDs(cohort tasks.PendingReviewCohort, ids []string) ([]tasks.PendingReviewRecord, error) {
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	records := make([]tasks.PendingReviewRecord, 0, len(wanted))
	for _, record := range cohort.Subjects {
		if wanted[record.Task.Ref.ID] {
			records = append(records, record)
			delete(wanted, record.Task.Ref.ID)
		}
	}
	if len(wanted) > 0 {
		missing := make([]string, 0, len(wanted))
		for id := range wanted {
			missing = append(missing, id)
		}
		slices.Sort(missing)
		return nil, fmt.Errorf("pending final-review record(s) missing for %s", strings.Join(missing, ", "))
	}
	return records, nil
}

func pendingReviewAdditionalImports(cohort tasks.PendingReviewCohort, requested []string) []string {
	existing := map[string]bool{}
	for _, id := range pendingReviewIDs(cohort) {
		existing[id] = true
	}
	var additional []string
	for _, id := range slices.Compact(slices.Sorted(slices.Values(requested))) {
		if !existing[id] {
			additional = append(additional, id)
		}
	}
	return additional
}

// requeueChangedReviews finds the accepted tasks the host sent back to signoff because their commit
// changed after the review that accepted them, and drops them from baseline so the next round
// reviews them again. An accepted task is in baseline; every other task waiting for signoff is not.
func requeueChangedReviews(baseline map[string]string, cohort tasks.PendingReviewCohort) []string {
	var changed []string
	for _, id := range pendingReviewIDs(cohort, tasks.PendingReviewSignoff) {
		if _, accepted := baseline[id]; accepted {
			delete(baseline, id)
			changed = append(changed, id)
		}
	}
	if len(changed) > 0 {
		ui.Note("%s changed after review. Reviewing again before finishing.", ui.Count(len(changed), "accepted task"))
	}
	return changed
}

// nextRoundAfterPending is the signoff round that reviews tasks still pending after a review. A
// completion another session landed starts a new count at round 1. A task only sent back because
// its commits changed keeps counting, so a rework that keeps changing what was accepted reaches the
// round cap instead of looping forever.
func nextRoundAfterPending(round int, pending, requeued []string) int {
	if len(withoutReviewIDs(pending, requeued)) > 0 {
		return 1
	}
	return round + 1
}

// noteConcurrentCompletions says another session completed the pending tasks that are not requeued.
// The review stage already announced the completions it observed itself (announced), and saying so
// twice for one completion reads as two.
func noteConcurrentCompletions(pending, requeued, announced []string) {
	if others := withoutReviewIDs(withoutReviewIDs(pending, requeued), announced); len(others) > 0 {
		ui.Note("Another session completed %s during this review. Reviewing it before finishing.", ui.Count(len(others), "task"))
	}
}

// pendingSignoffStartRound is the signoff round a resumed review starts in, and whether an earlier
// run started that round: a subject still waits for its signoff in it. A round in parts marks every
// subject it has not reviewed yet as started before each part, so a run that stopped between parts
// resumes the same round.
func pendingSignoffStartRound(cohort tasks.PendingReviewCohort) (int, bool) {
	round, startedAtRound := 0, false
	for _, subject := range cohort.Subjects {
		if subject.Phase != tasks.PendingReviewSignoff && subject.Phase != tasks.PendingReviewReopened {
			continue
		}
		if subject.Round > round {
			round = subject.Round
			startedAtRound = subject.Phase == tasks.PendingReviewSignoff && subject.RoundStarted
		} else if subject.Round == round && subject.Phase == tasks.PendingReviewSignoff && subject.RoundStarted {
			startedAtRound = true
		}
	}
	if !startedAtRound {
		round++
	}
	return max(round, 1), startedAtRound
}

// pendingReopenedInRound names the subjects that round reopened. For the round a resumed review
// finishes, they are what its earlier parts reopened, and they count in the round's outcome with
// what its remaining parts reopen.
func pendingReopenedInRound(cohort tasks.PendingReviewCohort, round int) []string {
	var ids []string
	for _, subject := range cohort.Subjects {
		if subject.Phase == tasks.PendingReviewReopened && subject.Round == round {
			ids = append(ids, subject.Task.Ref.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func applyStoredReviewPlan(lc *loopcfg.Config, plan tasks.PendingReviewPlan) restoredReviewers {
	var restored restoredReviewers
	// A restart may deliberately replace an unavailable or unwanted reviewer. Keep
	// the original acceptance contract, but honor explicitly configured models.
	if len(lc.Signoff.Agent) == 0 {
		lc.Signoff.Agent = slices.Clone(plan.Signoff.Targets)
		restored.signoff = true
	}
	lc.Signoff.Prompt = plan.Signoff.Prompt
	lc.Signoff.Writes = loopcfg.ReviewWrites(plan.Signoff.Writes)
	rounds := plan.SignoffRounds // a stored plan holds at least 1
	lc.Signoff.Rounds = &rounds
	lc.Verify.Enabled = plan.VerifyEnabled
	if len(lc.Verify.Agent) == 0 {
		lc.Verify.Agent = slices.Clone(plan.Verify.Targets)
		restored.verify = true
	}
	lc.Verify.Prompt = plan.Verify.Prompt
	lc.Verify.Writes = loopcfg.ReviewWrites(plan.Verify.Writes)
	return restored
}

func pendingReviewPlanForRun(repo string, hosts []string, baseHead, configDigest, continueCommand string, lc *loopcfg.Config, signoffRot, verifyRot *ladder.Rotation, mcpDisabled bool) (tasks.PendingReviewPlan, error) {
	return tasks.NewPendingReviewPlan(
		repo, hosts, baseHead, configDigest, continueCommand,
		tasks.PendingReviewStage{Targets: signoffRot.Members(), Prompt: lc.Signoff.Prompt, Writes: string(lc.Signoff.Writes)},
		signoffRounds(lc),
		lc.Verify.Enabled,
		tasks.PendingReviewStage{Targets: verifyRot.Members(), Prompt: lc.Verify.Prompt, Writes: string(lc.Verify.Writes)},
		mcpDisabled,
	)
}

func withoutReviewIDs(all, excluded []string) []string {
	remove := map[string]bool{}
	for _, id := range excluded {
		remove[id] = true
	}
	var out []string
	for _, id := range all {
		if !remove[id] {
			out = append(out, id)
		}
	}
	return out
}

// refuseReviewOutsideChosen refuses a --task run while a pending final review covers a task the run
// does not name: that review runs first, so the run would work the task.
func refuseReviewOutsideChosen(pending, chosen []string, continueCmd string) error {
	other := slices.DeleteFunc(slices.Clone(pending), func(id string) bool { return slices.Contains(chosen, id) })
	if len(other) == 0 {
		return nil
	}
	return ui.CommandFailed("A final review from an earlier loop is still pending",
		fmt.Sprintf("It covers %s, which --task does not name, and it runs before the named tasks.", strings.Join(other, ", ")),
		[2]string{"Finish the review:", strings.TrimSpace(continueCmd)})
}

func announcePendingFinalReview(ids []string, continueCommand string) {
	if len(ids) == 0 {
		return
	}
	ui.Note("Resuming final review for %s completed in an earlier loop.", ui.Count(len(ids), "task"))
	if continueCommand != "" {
		ui.Note("If this run stops, continue with: %s", strings.TrimSpace(continueCommand))
	}
}

// noteDroppedFinalReviews names the tasks whose earlier final review could not resume because
// they left 99_done/ without host review authority. Loading already dropped that review and
// returned each task to the queue, so they are worked and reviewed like any other task.
func noteDroppedFinalReviews(ids []string) {
	if len(ids) == 0 {
		return
	}
	cause := "This task left 99_done/ before its review finished. co:op dropped that review and returned it to the queue to be worked and reviewed again."
	if len(ids) > 1 {
		cause = "These tasks left 99_done/ before their review finished. co:op dropped those reviews and returned them to the queue to be worked and reviewed again."
	}
	rows := make([][2]string, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, [2]string{"Task:", cleanDiagnosticLine(id)})
	}
	ui.Alert(fmt.Sprintf("Final review could not resume for %s", ui.Count(len(ids), "task")), cause, rows...)
}

// noteHandedOverReviews names the subjects whose final review met a merge commit it cannot review,
// which tasks.HandOverUnreadableReviews blocked for a person, dropping that review.
func (c *Control) noteHandedOverReviews(ids []string) {
	if len(ids) == 0 {
		return
	}
	c.markLog("")
	cause := "A merge commit is in the history its final review covers, and co:op reviews only a straight line of commits. co:op dropped that review and blocked the task for your decision."
	if len(ids) > 1 {
		cause = "A merge commit is in the history their final review covers, and co:op reviews only a straight line of commits. co:op dropped that review and blocked the tasks for your decision."
	}
	rows := make([][2]string, 0, len(ids)+1)
	for _, id := range ids {
		rows = append(rows, [2]string{"Task:", cleanDiagnosticLine(id)})
	}
	rows = append(rows, [2]string{decisionsLabel(len(ids)), "coop tasks decisions -i"})
	ui.Alert(fmt.Sprintf("Final review could not run for %s", ui.Count(len(ids), "task")), cause, rows...)
}

func (c *Control) notePendingFinalReview(ids []string) {
	if len(ids) > 0 {
		c.markLog("")
		ui.Note("Final review remains pending for %s; the next loop will resume it.", ui.Count(len(ids), "accepted task"))
	}
}

// checkpointReviewRecords carries only the host's endpoint update into the expected verdict
// records. Generation, receipt, phase and content still have to match the original snapshots.
func checkpointReviewRecords(records []tasks.PendingReviewRecord, run reviewRunResult) {
	if run.reviewEnd != "" {
		for i := range records {
			if run.forkUpdate != nil {
				if records[i].Task.Ref.ID != run.forkUpdate.Subject {
					continue
				}
				records[i].ForkUpdate = run.forkUpdate
			}
			records[i].EndHead = run.reviewEnd
		}
	}
}
