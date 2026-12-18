package loop

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

var errCompletionBinding = errors.New("implementation completion needs a task-bound commit")

// errAuditReworkOutcome names the call that re-closes review rework: workers whose finding proved
// false sent outcome already_satisfied first, because "already satisfied" is what the tool's
// description offers, and were refused.
var errAuditReworkOutcome = errors.New("audit rework already has a task binding, so outcome is refused: re-close it with a normal completion, calling tasks_complete without outcome; a verification-only re-close needs zero new commits")

const maxWorkerTerminalCorrections = 2

func workerTerminalCorrectionPrompt(id string, correction int, refusal taskmcp.AssignedTerminalRefusal) string {
	detail := refusal.Detail
	if detail == "" {
		detail = fmt.Sprintf("task %s is still in progress: finish it with tasks_complete, record needs_host through tasks_update_state for host-only access, or use tasks_block only when a human decision is genuinely required", id)
	}
	action := refusal.Action
	if action == "" {
		action = "terminal task action"
	}
	return fmt.Sprintf("TERMINAL TASK CORRECTION ONLY (%d of %d). Do not inspect or re-analyze source, invoke delegates or reviewers, rerun tests, or restart services. Keep the work and context already in this session. Repair only the rejected %s action described below, update the task record only if that repair requires it, then call tasks_complete, tasks_update_state with needs_host for host-only access, or tasks_block for a human decision.\n\nValidation error:\n%s",
		correction, maxWorkerTerminalCorrections, action, boundedCorrectionDetail(detail))
}

// maxStopRefusal bounds the refused close a terminal-correction stop quotes. The task tool's refusal
// opens with what it refused and goes on with repair steps for the worker, which can run to 1 KB.
const maxStopRefusal = 400

// terminalCorrectionStop is why the terminal corrections stopped the loop, for its stop message and
// the task's log.md: err, then the worker's last refused close, when it made one, on one line.
func terminalCorrectionStop(err error, refusal taskmcp.AssignedTerminalRefusal) string {
	stop := capitalize(strings.Join(diagnosticLines(err.Error()), " ")) + "."
	if detail := strings.Join(diagnosticLines(refusal.Detail), " "); detail != "" {
		stop += fmt.Sprintf(" The worker's last %s call was refused: %s", refusal.Action, truncate(detail, maxStopRefusal))
	}
	return stop
}

func boundedCorrectionDetail(detail string) string {
	const maxRunes = 2048
	detail = strings.TrimSpace(detail)
	if len([]rune(detail)) <= maxRunes {
		return detail
	}
	return truncate(detail, maxRunes)
}

// checkAssignedCompletion is early feedback, not completion authority. The box is still running,
// so the full post-exit ref/lease/window audit must recheck everything before accepting the move.
func checkAssignedCompletion(repo, base, id string, reopen *tasks.AuditReopenRecord, baseline map[string]string) error {
	head, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read completion HEAD: %w", err)
	}
	done := map[string]bool{}
	for taskID, state := range baseline {
		if state == tasks.StateDone {
			done[taskID] = true
		}
	}
	touched := touchedTasks(id, nil, nil, done, nil)
	missing, _ := tasks.CompletionUnbindableTasks(repo, base, head, []string{id}, reopen, touched)
	if len(missing) == 0 {
		return nil
	}
	if reopen != nil {
		return fmt.Errorf("host-authorized audit rework needs zero new commits for verification-only completion, or exactly one real repair commit without a Coop-Task trailer preserving the reviewed history")
	}
	// Counted in HEAD's history, not base's: an earlier attempt refused for two bound commits whose
	// follow-up this attempt made unbound, as that refusal said, has one left, and the fold is the way on.
	if bound := tasks.CommitsForTask(repo, head, id); len(bound) == 1 && len(tasks.CommitsForTask(repo, base+".."+head, id)) == 0 {
		return fmt.Errorf("%w: %s", errCompletionBinding, boundReworkRecovery(repo, id, bound[0], base == head))
	}
	cause := ""
	if problems := tasks.UnbindableTaskProblems(repo, base, head, missing, touched); len(problems) > 0 {
		cause = " (" + strings.Join(problems, "; ") + ")"
	}
	return fmt.Errorf("%w%s: exactly one new and reachable Coop-Task: %s binding is required; commit the verified implementation work, or repair its missing trailer without including unrelated staged work; never add a second binding or rewrite an older task commit. If existing implementation already satisfies the task, retry tasks_complete with outcome already_satisfied; an investigation may use could_not_reproduce or wont_fix. Include concrete reason and evidence after required verification. No-change completion requires unchanged uncommitted content, no task binding made in this attempt or at HEAD, and only independently accepted other-task commits since its first attempt. Do not create an empty commit; human decisions use tasks_block", errCompletionBinding, cause, id)
}

// boundReworkRecovery answers a task that was bound before this attempt and gained no binding in it:
// reopened work, usually committed as a follow-up. Both retries workers reached for fail — a normal
// completion needs a binding in this attempt's range, and an outcome is refused for a bound task —
// and two forks stopped for a person this way, so it names the shape that passes: the rework folded
// into the bound commit, while nothing but that rework sits after it. The fold rewrites that commit,
// so for one a remote-tracking or parent branch may already have, it says to block for a person.
func boundReworkRecovery(repo, id, bound string, unchanged bool) string {
	// A no-change outcome closes the task when this attempt committed nothing and the bound commit
	// is below HEAD (tasks.NoChangeCompletionAllowed). At HEAD it is refused, and so is any attempt
	// that committed.
	atHead := forkspace.GitOut(repo, "rev-parse", "--verify", bound+"^{commit}") == forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if unchanged && !atHead {
		return fmt.Sprintf("task %[1]s already has its bound commit %[2]s from before this attempt, below HEAD, so no new commit binds it and %[2]s must never be amended or rebased. This attempt committed nothing: when the work in %[2]s is verified, retry tasks_complete with outcome already_satisfied, naming that commit in reason and evidence. If it needs a change, block the task with tasks_block", id, bound)
	}
	if tasks.BoundCommitPublished(repo, bound) {
		return fmt.Sprintf("task %[1]s already has its bound commit %[2]s from before this attempt, so outcome is refused and a commit after it does not bind. That commit is already on a remote-tracking or parent branch, or co:op could not tell, so it is shared history: never reset, amend or rebase it. Block the task with tasks_block, saying its rework needs a person to decide how to bind it", id, bound)
	}
	return fmt.Sprintf("task %[1]s already has its bound commit %[2]s from before this attempt, so outcome is refused and a commit after it does not bind: put this task's rework into that commit. If `git log %[2]s..HEAD` shows only this task's own rework, run `git reset --soft %[2]s` (your changes stay in the checkout), then `git commit --amend --no-edit --only -- <changed paths>`; when nothing needed changing, run `git commit --amend --only --no-edit --trailer \"Coop-Recovery: <current UTC timestamp>\"` instead. Then retry tasks_complete without outcome. If another task's commit sits after %[2]s, never rewrite it: block with tasks_block", id, bound)
}

// touchedTasks maps every task id a binding check must refuse a foreign trailer for to why it
// counts: the leased task, the task held under review-reopen authority, each archive the completion
// window saw change, and each task already done when the window opened. All of it is host-side
// knowledge the box cannot write. Proven concurrent host arrivals are excluded, but never a
// baseline archive or the leased/reopened task. Later entries win, naming the most specific reason.
func touchedTasks(leased string, reopen *tasks.AuditReopenRecord, changed []tasks.QueuedTask, alreadyDone map[string]bool, concurrent []string) map[string]string {
	touched := map[string]string{}
	for id := range alreadyDone {
		touched[id] = "was already done before this attempt started"
	}
	for _, t := range changed {
		if touched[t.Item.ID] != "" {
			touched[t.Item.ID] = "was already done, and its archived folder changed during this attempt"
		} else if !slices.Contains(concurrent, t.Item.ID) {
			touched[t.Item.ID] = "moved to done during this attempt"
		}
	}
	if reopen != nil {
		touched[reopen.TaskID] = "is under review rework in this attempt"
	}
	touched[leased] = "is the task this attempt works on"
	return touched
}

// An archive restored by AuditDoneCandidates also appears to have departed. Only those
// host restorations can be discounted; a direct reopening still rejects the attempt.
func unrestoredCompletionDepartures(hosts, departed, restored []string) ([]string, error) {
	duplicates, err := tasks.NonArchivedDuplicateTaskIDs(hosts)
	if err != nil {
		return nil, err
	}
	for _, id := range duplicates {
		if slices.Contains(restored, id) {
			return nil, fmt.Errorf("restored task %s is ambiguous across task queues", id)
		}
	}
	return slices.DeleteFunc(slices.Clone(departed), func(id string) bool { return slices.Contains(restored, id) }), nil
}

func reportConcurrentHostCompletions(assigned tasks.QueuedTask, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	current, ok, err := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
	if err != nil || !ok {
		return errors.Join(err, fmt.Errorf("find task %s to record concurrent host completions", assigned.Item.ID))
	}
	note := "Concurrent task(s) " + strings.Join(ids, ", ") + " completed by another host session; this attempt continues."
	if err := tasks.AppendTaskLogStrict(current.Dir, note); err != nil {
		return err
	}
	ui.Warn("%s", note)
	return nil
}

// unverifiedBinding is failRejectedCompletion's cause for an implementation completion.
const unverifiedBinding = "The new commit range does not verify one unique task binding."

// noChangeRefusal is a no-change claim the host refused, and why. A rejected completion names this
// cause: the commit the binding check misses was never required of it.
type noChangeRefusal struct {
	outcome string
	err     error
}

// stillRefused returns refused, a no-change claim the task tool refused, while latest, the worker's
// latest refused terminal action, is still that refusal. A later tasks_complete refused before its
// claim was judged, as for an open checklist, or a refused tasks_block makes it stale.
func stillRefused(refused *noChangeRefusal, latest taskmcp.AssignedTerminalRefusal) *noChangeRefusal {
	if refused == nil || latest.Action != "tasks_complete" || !strings.Contains(latest.Detail, refused.err.Error()) {
		return nil
	}
	return refused
}

// failRejectedCompletion tells the operator why the run stopped on a completion Coop cannot verify:
// cause says which check refused it, problems name each commit, task or path that broke it, and the
// next row how to retry.
func failRejectedCompletion(active, id, continueCmd, cause string, problems []string) {
	for _, problem := range problems {
		cause += "\n" + capitalize(problem) + "."
	}
	ui.Failure("Task completion rejected",
		cause+fmt.Sprintf("\n%s is still in progress; its work and recovery notes are preserved.\nco:op cannot safely advance to another task.", active),
		[2]string{"Inspect:", "coop tasks path " + id},
		[2]string{"Retry this task:", continueCmd})
}

func checkNoChangeCompletion(repo, base, id string, baseline *tasks.CheckoutSnapshot, authority tasks.NoChangeCompletionAuthority) error {
	head, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read completion HEAD: %w", err)
	}
	return tasks.NoChangeCompletionAllowed(repo, base, head, id, baseline, authority)
}

// checkTaskWait runs after the worker exits, since tasks_wait cannot see a commit made after it
// returns: a wait must not leave committed work behind the next attempt's base. base is the commit
// the wait started from. What was committed before it is the ordinary binding check's to judge,
// since another session can commit in this checkout while the attempt runs. After it, only a commit
// binding a task this attempt never touched is tolerated, as the loop does for any attempt; the
// waiting task must also have no binding at all.
func checkTaskWait(repo, base, head, id string, touched map[string]string) error {
	if base == "" || head == "" {
		return errors.New("could not read the waiting attempt's Git history")
	}
	if base != head {
		if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", base, head); err != nil {
			return fmt.Errorf("history was rewritten after the wait began at %.12s", base)
		}
		commits, err := tasks.TaskTrailerCommits(repo, base+".."+head, false)
		if err != nil {
			return fmt.Errorf("could not read what was committed after the wait: %w", err)
		}
		var late []string
		for _, commit := range commits {
			if commit.Malformed || len(commit.Values) != 1 || touched[commit.Values[0]] != "" {
				late = append(late, commit.Info.SHA)
			}
		}
		switch {
		case len(late) == 1:
			return fmt.Errorf("commit %s was made after the wait began at %.12s", late[0], base)
		case len(late) > 1:
			// A box can make any number of commits, so the refusal names five.
			if len(late) > 5 {
				late = append(late[:5], fmt.Sprintf("%d more", len(late)-5))
			}
			return fmt.Errorf("commits %s were made after the wait began at %.12s", strings.Join(late, ", "), base)
		}
	}
	commits, err := tasks.TaskCommits(repo, head, id)
	if err != nil {
		return fmt.Errorf("could not check the waiting task's commit: %w", err)
	}
	if len(commits) > 0 {
		return fmt.Errorf("the waiting task already has a Coop-Task binding (%s)", strings.Join(commits, ", "))
	}
	return nil
}

// restoreUnauditedWait takes back a wait whose attempt the loop could not audit. The box can make
// the audit fail, so its hand-back does not stand.
func restoreUnauditedWait(task tasks.QueuedTask, cause error) error {
	waiting, err := tasks.WaitsForAnotherTask(task)
	if err != nil || !waiting {
		return err
	}
	return tasks.RestoreRejectedWait(task, "the loop could not audit the attempt that asked to wait: "+cause.Error())
}
