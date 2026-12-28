package loop

import (
	"fmt"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func shouldRunBetweenAudit(iterationSucceeded, auditAvailable, protected bool) bool {
	return protected || (iterationSucceeded && auditAvailable)
}

// doneTaskDirs maps every done task's id → its folder across the queue(s). The final review diffs
// it against its baseline to name exactly which tasks entered done/ since the last accepted round.
func doneTaskDirs(hosts []string) (map[string]string, error) {
	out := map[string]string{}
	for _, h := range hosts {
		items, err := tasks.ReadOpenTaskTree(h)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			if t.State == tasks.StateDone {
				out[t.ID] = t.Dir
			}
		}
	}
	return out, nil
}

// completedReviewSubjects returns only tasks this controller accepted during the current run and
// that are still archived. Commit trailers describe their changes but never grant review authority.
func completedReviewSubjects(hosts []string, completed map[string]bool) ([]string, error) {
	states, err := tasks.QueueSnapshot(hosts)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id := range completed {
		if states[id] == tasks.StateDone {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// newlyFinished returns "id — dir" lines (sorted by id) for tasks done now but not before — the
// final review round's subjects.
func newlyFinished(before, now map[string]string) []string {
	var out []string
	for id, dir := range now {
		if _, ok := before[id]; !ok {
			out = append(out, id+" — "+dir)
		}
	}
	slices.Sort(out)
	return out
}

// reviewBaselineAfterVerdict advances the signoff baseline past a receipt-consistent round without
// rescanning done/. A completion landing during the audit-to-re-anchor handoff must remain outside
// the baseline so the next subject diff reviews it instead of silently absorbing it.
func reviewBaselineAfterVerdict(prior map[string]string, subjects, reopened, concurrent []string) map[string]string {
	baseline := make(map[string]string, len(prior)+len(subjects))
	for id, dir := range prior {
		baseline[id] = dir
	}
	for _, subject := range subjects {
		id, dir, _ := strings.Cut(subject, " — ")
		baseline[id] = dir
	}
	for _, id := range reopened {
		delete(baseline, id)
	}
	for _, id := range concurrent {
		delete(baseline, id)
	}
	return baseline
}

// taskIDsOf strips the " — dir" suffix off newlyFinished lines — the bare ids, for the banner.
func taskIDsOf(finished []string) []string {
	out := make([]string, len(finished))
	for i, f := range finished {
		out[i], _, _ = strings.Cut(f, " — ")
	}
	return out
}

// defaultSignoffRounds is the built-in work→signoff round ceiling when .agent/loop.yaml
// signoff.rounds is unset.
const defaultSignoffRounds = 5

// signoffRounds is the work→signoff round ceiling: .agent/loop.yaml signoff.rounds when set (loopcfg
// refuses one below 1), else the built-in default of 5. signoffRoundCap scales it by the batch.
func signoffRounds(lc *loopcfg.Config) int {
	if lc.Signoff.Rounds != nil {
		return *lc.Signoff.Rounds
	}
	return defaultSignoffRounds
}

// parkCappedReview blocks the tasks the final review kept reopening past its round cap, then says
// so. Only after the host transition succeeded may the report say the work is blocked: a failed
// block parked nothing, so the caller fails the run (1) instead of stopping for a decision (3).
func parkCappedReview(hosts, reopened []string, rounds int) error {
	stuck := titlesOf(hosts, reopened)
	if err := blockReopenedTasks(hosts, reopened, rounds); err != nil {
		return err
	}
	printReviewLimit(stuck, rounds)
	ui.Note("%s coop tasks decisions -i", decisionsLabel(len(reopened)))
	return nil
}

// blockReopenedTasks parks the exact tasks reopened by the capped review round into 50_blocked/
// with a decision.md; unrelated actionable work is left untouched, and the capped loop exits 3
// (blocked on a human) instead of spinning or claiming a false "done".
// The loop runs on the host, where coop's own task helpers are available, so it moves the folders
// directly, all or none: a move or write that fails is returned and fails the run.
func blockReopenedTasks(hosts, reopened []string, rounds int) error {
	states, err := tasks.QueueSnapshot(hosts)
	if err != nil {
		return err
	}
	others := 0
	for id, state := range states {
		if (state == tasks.StateTodo || state == tasks.StateInProgress) && !slices.Contains(reopened, id) {
			others++
		}
	}
	moves := make([]tasks.TrustedTaskMove, 0, len(reopened))
	for _, id := range reopened {
		task, err := lifecycleTaskSubject(hosts, id)
		if err != nil {
			return fmt.Errorf("capped review task %s %w", id, err)
		}
		title := task.Item.Title
		moves = append(moves, tasks.TrustedTaskMove{
			Root: task.Root, Task: tasks.Item{ID: id}, NewState: tasks.StateBlocked,
			SourceStates:  []string{tasks.StateTodo, tasks.StateInProgress, tasks.StateDone, tasks.StateBlocked},
			MetadataNames: []string{"decision.md", "log.md"},
			AfterMove: func(dir string) error {
				return writeReviewBlockDecision(dir, id, title, rounds, others)
			},
		})
	}
	if err := tasks.MoveTrustedTasksFromDoneWith(moves); err != nil {
		return fmt.Errorf("authoritatively block capped review tasks: %w", err)
	}
	return nil
}

// writeReviewBlockDecision writes a decision.md explaining that the review kept reopening this task
// past the round cap. decision.md carries the current open question, so an older one is replaced,
// but never lost: ReplaceDecision files it, with any human answer, in log.md first, and writes
// through the task-folder helpers a box cannot redirect with a link. others counts the actionable
// tasks left beside it: a resumed review parks a task while unrelated work still waits, so the
// text never claims the queue drained.
func writeReviewBlockDecision(dir, id, title string, rounds, others int) error {
	queue := "No other task was left in the queue."
	if others > 0 {
		queue = fmt.Sprintf("The loop parked it here with %s still in the queue.", ui.Count(others, "other task"))
	}
	err := tasks.ReplaceDecision(dir, id, title, tasks.Decision{
		Question: tasks.EscapeDecisionMarkup(fmt.Sprintf("the review keeps reopening %q after %s", title, ui.Count(rounds, "round"))),
		Why: fmt.Sprintf("The final review reopened this task %s without it converging — "+
			"the work loop can't get it to a state the review accepts. %s A human needs to look at why "+
			"(a gate it can't make green, a spec gap, a flaky test) before it goes back in the queue.",
			ui.Count(rounds, "time"), queue),
		Options: []string{
			"Fix the underlying issue, then unblock the task.",
			"Split or redefine the task, then unblock it.",
		},
		Recommendation: "A. Read the review's reopen notes in this task's log.md and fix the underlying " +
			fmt.Sprintf("issue, or choose B when the task itself needs to be split or redefined. Then `coop tasks unblock %s`.", id),
	})
	return err
}
