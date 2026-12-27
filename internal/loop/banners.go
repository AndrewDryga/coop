package loop

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// loopExitCode is the machine-readable companion to the closing report so cron/CI can branch on
// the loop's outcome without parsing stderr prose: 1 when a final review left work actionable, 3
// when work is blocked on a human decision and nothing else is actionable, and 0 only when the
// queue is verified done. A task that cannot start yet (early) is not actionable work. Other
// failures (1) and usage errors (2) surface from their own call sites.
func loopExitCode(cf tasks.TaskCounts, early notYetDue) int {
	if early.unfinished(cf) > 0 {
		return 1
	}
	if cf.Blocked > 0 {
		return 3
	}
	return 0
}

// loopExitCodeAfterVerification preserves the queue's existing actionable/decision outcomes,
// while refusing success for a clean queue whose explicitly enabled final verification failed.
func loopExitCodeAfterVerification(cf tasks.TaskCounts, early notYetDue, verificationFailed bool) int {
	if code := loopExitCode(cf, early); code != 0 {
		return code
	}
	if verificationFailed {
		return 1
	}
	return 0
}

// maxReportedTasks bounds every closing list. A run that reopened forty tasks is not made clearer
// by forty lines; the queue commands have the rest.
const maxReportedTasks = 5

// printFinalVerdict is the loop's LAST word, and the only place that may say the queue passed.
// Reopened work and work parked on a human decision are not "done": each gets its own report,
// naming the tasks and the one command that moves them forward. reviewed says a final review or
// verification returned a verdict this run; without one (a custom work.command, or only no-change
// completions) the line must not claim a review passed. actionable is the work left to finish, and
// early the tasks that cannot start yet. Those are not left over: with nothing else unfinished the
// run passed, one line under the verdict says when the next of them can start, and there is no
// Continue command, since running it now would do nothing.
func printFinalVerdict(cf tasks.TaskCounts, actionable, blocked []taskLine, early notYetDue, continueCmd string, reviewed bool) {
	switch left := early.unfinished(cf); {
	case left > 0:
		if hostOnly(actionable) {
			ui.Alert("Waiting for a host session", actionableCause(actionable), hostResumeRows(actionable)...)
			printCannotStartYet(early)
			if len(blocked) > 0 {
				ui.Note("Other tasks still need a human decision:")
				printTaskList(blocked)
				ui.Note("  %s %s", decisionsLabel(len(blocked)), "coop tasks decisions -i")
			}
			return
		}
		headline := fmt.Sprintf("%s left to finish", ui.Count(left, "task"))
		if reviewed {
			headline = fmt.Sprintf("Final review left %s to finish", ui.Count(left, "task"))
		}
		cause := actionableCause(actionable)
		if line := early.line(time.Now()); line != "" {
			cause = strings.TrimPrefix(cause+"\n"+line, "\n")
		}
		ui.Alert(headline, cause, [2]string{"Continue:", continueCmd})
	case cf.Blocked > 0:
		ui.Note("")
		ui.Note("Stopped for your decision · %d/%d tasks done", cf.Done, cf.Total())
		printCannotStartYet(early)
		printTaskList(blocked)
		ui.Note("")
		ui.Note("  %s %s", decisionsLabel(len(blocked)), "coop tasks decisions -i")
	case reviewed:
		ui.Note("")
		ui.OK("All tasks passed final review · %d/%d done", cf.Done, cf.Total())
		printCannotStartYet(early)
	default:
		ui.Note("")
		ui.OK("All tasks done · %d/%d · no final review ran", cf.Done, cf.Total())
		printCannotStartYet(early)
	}
}

// printFailedVerificationVerdict is the terminal result for a completed queue whose enabled final
// verification could not produce an accepted verdict. The detailed cause is printed at the failed
// verification boundary; this last line keeps the run's machine and human conclusions aligned.
func printFailedVerificationVerdict(cf tasks.TaskCounts, early notYetDue) {
	ui.Note("")
	ui.Error("Final verification failed · %d/%d done · completed work is unverified", cf.Done, cf.Total())
	printCannotStartYet(early)
}

// printCannotStartYet adds, under a closing headline, the tasks the run left because their time has
// not come. It prints nothing when there is none.
func printCannotStartYet(early notYetDue) {
	if line := early.line(time.Now()); line != "" {
		ui.Note("  %s", line)
	}
}

// printReviewOnlyVerdict is the last word of a review-only run, and returns its exit status. It
// speaks for the review alone, by the loop's own rules: 1 while a task the review reopened is
// unfinished, its final checks failed or completed tasks still wait for it, 3 when one of its tasks
// waits for a decision, and 0 otherwise. Only a review that returned a verdict may say it passed.
func printReviewOnlyVerdict(unfinished, parked []taskLine, waiting int, verificationFailed, reviewed bool, continueCmd string) int {
	switch {
	case len(unfinished) > 0:
		if hostOnly(unfinished) {
			ui.Alert("Waiting for a host session", actionableCause(unfinished), hostResumeRows(unfinished)...)
			return 1
		}
		ui.Alert(fmt.Sprintf("Final review left %s to finish", ui.Count(len(unfinished), "task")),
			actionableCause(unfinished), [2]string{"Continue:", continueCmd})
		return 1
	case verificationFailed:
		ui.Note("")
		ui.Error("Final verification failed · completed work is unverified")
		return 1
	case len(parked) > 0:
		ui.Note("")
		ui.Note("Stopped for your decision")
		printTaskList(parked)
		ui.Note("")
		ui.Note("  %s %s", decisionsLabel(len(parked)), "coop tasks decisions -i")
		return 3
	case waiting > 0:
		verb := "wait"
		if waiting == 1 {
			verb = "waits"
		}
		ui.Alert("Final review did not finish", fmt.Sprintf("%s still %s for it.", ui.Count(waiting, "completed task"), verb),
			[2]string{"Continue:", continueCmd})
		return 1
	case reviewed:
		ui.Note("")
		ui.OK("Final review passed")
	default:
		PrintNoReviewPending()
	}
	return 0
}

// PrintNoReviewPending is a review-only run's whole report when it has no final review to settle.
// coop loop prints it before preparing a box when the queues alone show that.
func PrintNoReviewPending() { ui.Note("No final review is pending.") }

// actionableCause says, in the task's own words, what the review left to do — using the state the
// task is actually in, never forcing every reopen to read as "todo". Only a task a review reopened
// is "back"; queue work no review touched is counted, not described as sent back.
func actionableCause(actionable []taskLine) string {
	var lines []string
	width := ui.TermWidth(os.Stderr) - 6
	var reopened []taskLine
	hostCount := 0
	for _, t := range actionable {
		if t.needsHost != "" {
			hostCount++
			if hostCount <= maxReportedTasks {
				lines = append(lines, ui.WrapLines(fmt.Sprintf("%s needs a host session: %s.", cleanDiagnosticLine(t.title), cleanDiagnosticLine(t.needsHost)), width)...)
			}
			continue
		}
		if t.reopened {
			reopened = append(reopened, t)
		}
	}
	if hostCount > maxReportedTasks {
		lines = append(lines, fmt.Sprintf("… and %d more tasks need a host session: coop tasks ls", hostCount-maxReportedTasks))
	}
	for i, t := range reopened {
		if i == maxReportedTasks {
			lines = append(lines, fmt.Sprintf("… and %d more.", len(reopened)-maxReportedTasks))
			break
		}
		where := "in " + t.state
		if strings.HasPrefix(t.state, "in ") {
			where = t.state
		}
		lines = append(lines, ui.WrapLines(fmt.Sprintf("%s is back %s.", cleanDiagnosticLine(t.title), cleanDiagnosticLine(where)), width)...)
	}
	ordinary := len(actionable)
	for _, t := range actionable {
		if t.needsHost != "" {
			ordinary--
		}
	}
	if rest := ordinary - len(reopened); rest > 0 {
		noun := ui.Count(rest, "task")
		if len(reopened) > 0 {
			noun = ui.Count(rest, "other task")
		}
		verb := "are"
		if rest == 1 {
			verb = "is"
		}
		lines = append(lines, fmt.Sprintf("%s %s still in the queue.", noun, verb))
	}
	return strings.Join(lines, "\n")
}

func hostOnly(items []taskLine) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if item.needsHost == "" {
			return false
		}
	}
	return true
}

// hostResumeRows are the rows under a host wait: where the work continues, then for each waiting
// task its task.md and the command that removes its needs_host line. A fork's run names no file
// here: its task has two, and coop fork names both after the run.
func hostResumeRows(items []taskLine) [][2]string {
	rows := [][2]string{{"Host session:", "Continue the task there, then resume it"}}
	for i, item := range items {
		if i == maxReportedTasks {
			break
		}
		if item.taskFile != "" {
			rows = append(rows, [2]string{"Task file:", item.taskFile})
		}
		rows = append(rows, [2]string{"Resume:", "coop tasks resume " + cleanDiagnosticLine(item.id)})
	}
	return rows
}

// printTaskList is the closing report's task block: a title a person recognizes, with its full id
// (and scope) under it, so the task can be found in the queue without guessing.
func printTaskList(items []taskLine) {
	width := ui.TermWidth(os.Stderr) - 2
	for i, t := range items {
		if i == maxReportedTasks {
			ui.Note("  … and %d more", len(items)-maxReportedTasks)
			return
		}
		ui.Note("")
		for _, line := range ui.WrapLines(cleanDiagnosticLine(t.title), width) {
			ui.Note("  %s", line)
		}
		ui.Note("    %s", taskIdentity(t.id, t.scope))
	}
}

func decisionsLabel(n int) string {
	if n == 1 {
		return "Answer it:"
	}
	return "Answer them:"
}

// LoopInterruptedExitCode is the conventional SIGINT status a Ctrl-C'd run exits with, so a
// cron/CI caller can tell "you stopped it" from the queue verdicts loopExitCode reports.
const LoopInterruptedExitCode = 130

// printInterrupted closes a run the user stopped. It never claims a verdict: the final review
// either had not started, or was cut short — and the report says which.
func printInterrupted(cf tasks.TaskCounts, continueCmd string, duringReview bool) {
	headline := "Stopped before final review"
	if duringReview {
		headline = "Stopped before final review completed"
	}
	ui.Note("")
	ui.Note("%s · %d/%d tasks done", headline, cf.Done, cf.Total())
	ui.Note("")
	ui.Note("  Continue: %s", continueCmd)
}

// printStoppedBeforeFinalVerdict covers the narrow race where the first Ctrl-C arrives while the
// final verifier is running, but that verifier still returns an accepted receipt. The check did
// finish; the operator nevertheless stopped the command before it could issue a success verdict.
func printStoppedBeforeFinalVerdict(cf tasks.TaskCounts) {
	ui.Note("")
	ui.Note("Stopped before the final verdict · %d/%d tasks done", cf.Done, cf.Total())
}

// printNoActionableTasks is the honest empty result: nothing to work on. It is not a review
// verdict, so it never carries a checkmark — and when the queue is parked on decisions it says so.
// Tasks that cannot start yet are not work to do now, so it says when the next can start.
func printNoActionableTasks(cf tasks.TaskCounts, early notYetDue) {
	ui.Note("%s", noActionableTasks(cf))
	printCannotStartYet(early)
	if cf.Blocked > 0 {
		ui.Note("")
		ui.Note("  %s coop tasks decisions -i", decisionsLabel(cf.Blocked))
	}
}

// noActionableTasks is the sentence that says nothing is ready: the same for coop loop, and for a fork
// loop that finds no task to take.
func noActionableTasks(cf tasks.TaskCounts) string {
	if cf.Blocked == 0 {
		return "No tasks ready to work on."
	}
	verb := "need"
	if cf.Blocked == 1 {
		verb = "needs"
	}
	return fmt.Sprintf("No tasks ready to work on. %s %s your decision.", ui.Count(cf.Blocked, "task"), verb)
}

// NoActionableTasks closes a run with nothing to work on the way coop loop does: it prints the report
// and returns the sentence at its head, for a note that outlives the terminal, and the exit status
// coop loop gives such a run (3 when only decisions are left, else 0).
func NoActionableTasks(cf tasks.TaskCounts) (string, int) {
	printNoActionableTasks(cf, notYetDue{})
	return noActionableTasks(cf), loopExitCode(cf, notYetDue{})
}

// CannotStartYetLine reads the todo tasks in hosts that only their not_before time holds back and
// says how many cannot start yet and when the next one can, as a loop's closing report says it. It
// returns "" and 0 when there is none.
func CannotStartYetLine(hosts []string) (line string, count int, err error) {
	early, err := readNotYetDue(hosts)
	if err != nil {
		return "", 0, err
	}
	return early.line(time.Now()), len(early.dirs), nil
}

// printChosenUnstarted closes a --task run in which no chosen task could start.
func printChosenUnstarted(limit loopTaskLimit) {
	ui.Failure("None of the requested tasks could start", "",
		[2]string{"Not started:", strings.Join(limit.unstarted, ", ")},
		[2]string{"See the tasks:", "coop tasks"})
}

// printChosenHandedOff closes a --task run whose worked tasks all wait for a host session, with the
// same report as a queue left with host work only.
func printChosenHandedOff(limit loopTaskLimit) {
	ui.Alert("Waiting for a host session", actionableCause(limit.handedOff), chosenHostRows(limit)...)
}

// chosenHostRows are the resume rows of a --task run's host waits, then the chosen tasks it never
// started.
func chosenHostRows(limit loopTaskLimit) [][2]string {
	rows := hostResumeRows(limit.handedOff)
	if len(limit.unstarted) > 0 {
		rows = append(rows, [2]string{"Not started:", strings.Join(limit.unstarted, ", ")})
	}
	return rows
}

// printTaskLimitReached closes an intentional --max-tasks pause. It is a success, not a
// verification: the final review has not run, and the report says exactly that. A chosen task
// handed to a host session is reported under it, as unfinished work.
func printTaskLimitReached(limit loopTaskLimit, continueCmd string) {
	if len(limit.handedOff) > 0 {
		defer ui.Alert("Waiting for a host session", actionableCause(limit.handedOff), hostResumeRows(limit.handedOff)...)
	}
	ui.Note("")
	if limit.settled >= limit.max {
		ui.Note("Paused after %d of %d requested %s", limit.settled, limit.max, taskNoun(limit.max))
	} else if limit.only {
		ui.Note("Paused after %d of %d requested %s", limit.settled, limit.max, taskNoun(limit.max))
		if len(limit.unstarted) > 0 {
			ui.Note("  Not started: %s", strings.Join(limit.unstarted, ", "))
		}
	} else {
		ui.Note("Paused after %s — no more tasks are ready", ui.Count(limit.settled, "task"))
	}
	if limit.lastState == tasks.StateBlocked {
		ui.Note("  Blocked: %s", cleanDiagnosticLine(limit.lastTitle))
		ui.Note("")
		ui.Note("  Final review has not run.")
		ui.Note("  Answer it: coop tasks decisions -i")
		return
	}
	ui.Note("  Completed: %s", cleanDiagnosticLine(limit.lastTitle))
	ui.Note("")
	ui.Note("  Final review has not run.")
	ui.Note("  Continue: %s", continueCmd)
}

func printHostHandoff(task taskLine) {
	ui.Note("%s needs a host session: %s.", cleanDiagnosticLine(task.title), cleanDiagnosticLine(task.needsHost))
	ui.Note("  Continue it in a host session.")
	if task.taskFile != "" {
		ui.Note("  Task file: %s", task.taskFile)
	}
	ui.Note("  Resume:    coop tasks resume %s", cleanDiagnosticLine(task.id))
}

func taskNoun(n int) string {
	if n == 1 {
		return "task"
	}
	return "tasks"
}

// printSettledWaits reports each wait the host ended before choosing the next task.
func printSettledWaits(settled []tasks.SettledWait) {
	for _, wait := range settled {
		if wait.Reason == "" {
			ui.Note("%s no longer waits: %s is done.", wait.Task.Item.ID, ui.SafeInline(wait.WaitsOn))
			continue
		}
		ui.Note("%s is blocked for your decision: it waits for %s, but %s. Answer it: coop tasks decisions -i",
			wait.Task.Item.ID, ui.SafeInline(wait.WaitsOn), wait.Reason)
	}
}

// printBusyQueue reports work another live controller owns, or tasks that wait for unfinished
// ones. A queue somebody else is draining is not a verified-done queue, so this remains a compact
// availability statement rather than a result.
func printBusyQueue(busy tasks.TaskLeaseSummary) {
	if busy.Waiting+busy.Host > 0 && busy.Owned+busy.Busy+busy.Stalled == 0 {
		ui.Note("No task is available to this loop. %s", waitingTasksLine(time.Now(), busy))
		return
	}
	ui.Note("No task is available to this loop. The remaining work is reserved by another agent.")
	if busy.Host > 0 {
		ui.Note("  %s need a host session; see coop tasks ls for the reason.", ui.Count(busy.Host, "task"))
	}
}

// printNotYetDue says why a run stops taking work while todo tasks remain: they cannot start before
// their not_before time, and no one has to act for it to pass. It names when the next one can
// start, which is when running the loop again finds work. It prints nothing for any other queue.
func printNotYetDue(busy tasks.TaskLeaseSummary) {
	if busy.NotYet > 0 {
		ui.Note("%s", waitingTasksLine(time.Now(), busy))
	}
}

// waitingTasksLine words the todo tasks a loop skipped because they wait: the ones that wait for
// another task to finish, then the ones only their start time holds back, with the earliest of those
// times, which is when the next of them can start.
func waitingTasksLine(now time.Time, busy tasks.TaskLeaseSummary) string {
	var waits []string
	if busy.Host > 0 {
		verb := "need"
		if busy.Host == 1 {
			verb = "needs"
		}
		waits = append(waits, fmt.Sprintf("%s %s a host session", ui.Count(busy.Host, "task"), verb))
	}
	if onTask := busy.Waiting - busy.NotYet; onTask > 0 {
		verb := "wait"
		if onTask == 1 {
			verb = "waits"
		}
		waits = append(waits, fmt.Sprintf("%s %s for another task to finish", ui.Count(onTask, "task"), verb))
	}
	if busy.NotYet > 0 {
		waits = append(waits, cannotStartYet(now, busy.NotYet, busy.NextStart))
	}
	return strings.Join(waits, ". ") + ": coop tasks ls"
}

// cannotStartYet says that count tasks cannot start yet and when the next of them can, at next, in
// now's zone. The caller ends the sentence.
func cannotStartYet(now time.Time, count int, next time.Time) string {
	who := "The next one"
	if count == 1 {
		who = "It"
	}
	return fmt.Sprintf("%s cannot start yet. %s can start %s", ui.Count(count, "task"), who, ui.DayAndTime(now, next))
}

func progressState(c tasks.TaskCounts) string {
	s := fmt.Sprintf("%s/%d done", paintCount(c.Done, ui.Green), c.Total())
	if c.Blocked > 0 {
		s += fmt.Sprintf(" · %s blocked", paintCount(c.Blocked, ui.Red))
	}
	return s
}

func progressStateWidth(c tasks.TaskCounts) int {
	s := fmt.Sprintf("%d/%d done", c.Done, c.Total())
	if c.Blocked > 0 {
		s += fmt.Sprintf(" · %d blocked", c.Blocked)
	}
	return ui.DisplayWidth(s)
}

// progressLineWidth is the queue's at-a-glance state for the live bar: done/total (done greened
// when nonzero), a blocked tally only when there is one, and the task being worked, fitted into a
// complete line budget. Structural queue state is never abbreviated; the title is what gives way on
// a narrow row, and on an impossibly narrow one Region remains the final clip guard.
func progressLineWidth(c tasks.TaskCounts, activity string, width int) string {
	s := progressState(c)
	activity = cleanDiagnosticLine(activity)
	const separator = " · "
	activityW := width - progressStateWidth(c) - ui.DisplayWidth(separator)
	if activity == "" || activityW <= 0 {
		return s
	}
	return s + separator + truncate(activity, activityW)
}
