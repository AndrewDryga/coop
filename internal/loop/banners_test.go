package loop

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The loop's closing report must not claim the work passed when the final review reopened it —
// which it does by moving done tasks back into 10_in_progress/, not 00_todo/. Regression: the
// check looked at 00_todo/ only, so a reopened task in in_progress fell through to the green pass.
func TestFinalVerdict(t *testing.T) {
	reopened := []taskLine{{id: "fix-login", title: "Fix login retries", state: "in progress", reopened: true}}
	got := captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 2, Doing: 3}, reopened, nil, notYetDue{}, "coop loop claude", true)
	})
	for _, want := range []string{"⚠ Final review left 3 tasks to finish", "Fix login retries is back in progress.", "Continue: coop loop claude"} {
		if !strings.Contains(got, want) {
			t.Errorf("reopened report missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "passed final review") {
		t.Errorf("a reopened queue must not read as passed:\n%s", got)
	}

	// Reopened into todo: the sentence uses the state the task is ACTUALLY in.
	todo := []taskLine{{id: "fix-login", title: "Fix login retries", state: "todo", reopened: true}}
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 4, Todo: 1}, todo, nil, notYetDue{}, "coop loop claude", true)
	})
	if !strings.Contains(got, "Final review left 1 task to finish") || !strings.Contains(got, "is back in todo.") {
		t.Errorf("todo reopen report = %q", got)
	}

	// Only a task a review reopened is "back": queue work no review touched is counted instead.
	mixed := []taskLine{
		{id: "fix-login", title: "Fix login retries", state: "todo", reopened: true},
		{id: "add-search", title: "Add search", state: "todo"},
		{id: "add-export", title: "Add export", state: "todo"},
	}
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 4, Todo: 3}, mixed, nil, notYetDue{}, "coop loop claude", true)
	})
	if !strings.Contains(got, "Fix login retries is back in todo.") || !strings.Contains(got, "2 other tasks are still in the queue.") ||
		strings.Contains(got, "Add search") {
		t.Errorf("mixed report = %q", got)
	}
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 4, Todo: 1}, mixed[2:], nil, notYetDue{}, "coop loop claude", true)
	})
	if !strings.Contains(got, "1 task is still in the queue.") || strings.Contains(got, "is back") {
		t.Errorf("untouched-queue report = %q", got)
	}

	// Nothing reopened, work parked on a decision: not a pass, and it names the task.
	blocked := []taskLine{{id: "2026-09-11-choose-session-duration", title: "Choose how long sessions last"}}
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 2, Blocked: 1}, nil, blocked, notYetDue{}, "coop loop claude", true)
	})
	for _, want := range []string{"Stopped for your decision · 2/3 tasks done", "Choose how long sessions last", "2026-09-11-choose-session-duration", "Answer it: coop tasks decisions -i"} {
		if !strings.Contains(got, want) {
			t.Errorf("blocked report missing %q:\n%s", want, got)
		}
	}

	// A clean run is the ONLY case that may claim the review passed.
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 5}, nil, nil, notYetDue{}, "coop loop claude", true)
	})
	if !strings.Contains(got, "✓ All tasks passed final review · 5/5 done") {
		t.Errorf("clean report = %q", got)
	}

	// No review ran (a custom work.command, or only no-change completions): never claim one passed.
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 5}, nil, nil, notYetDue{}, "coop loop claude", false)
	})
	if !strings.Contains(got, "✓ All tasks done · 5/5 · no final review ran") || strings.Contains(got, "final review ·") {
		t.Errorf("unreviewed clean report = %q", got)
	}
	got = captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Done: 4, Todo: 1}, todo, nil, notYetDue{}, "coop loop claude", false)
	})
	if !strings.Contains(got, "⚠ 1 task left to finish") || strings.Contains(got, "Final review") {
		t.Errorf("unreviewed unfinished report = %q", got)
	}
}

// The loop's exit code lets cron/CI branch without parsing stderr: a review-reopened queue is
// a failure, 3 means only human-blocked work remains, and 0 means verified done.
func TestLoopExitCode(t *testing.T) {
	cases := []struct {
		cf   tasks.TaskCounts
		want int
	}{
		{tasks.TaskCounts{Done: 3, Blocked: 2}, 3}, // blocked, nothing actionable → 3
		{tasks.TaskCounts{Done: 5}, 0},             // verified done → 0
		{tasks.TaskCounts{Done: 3, Doing: 1}, 1},   // audit reopened into in_progress → unverified
		{tasks.TaskCounts{Todo: 2, Blocked: 1}, 1}, // actionable work takes precedence over blocked
	}
	for _, c := range cases {
		if got := loopExitCode(c.cf, notYetDue{}); got != c.want {
			t.Errorf("loopExitCode(%+v) = %d, want %d", c.cf, got, c.want)
		}
	}
}

// A todo task that only its not_before time holds back is not work left over: with nothing else
// unfinished the run passed, and its closing lines say when the task can start, with no Continue
// command. Beside unfinished work, or work parked for a decision, the verdict and exit status are
// those of that work, and the task is named too.
func TestATaskThatCannotStartYetIsNotWorkLeft(t *testing.T) {
	start := time.Date(2999, 6, 15, 12, 0, 0, 0, time.UTC)
	early := notYetDue{dirs: []string{"/queue/00_todo/later"}, next: start}
	words := ui.DayAndTime(time.Now(), start)
	for _, tc := range []struct {
		name     string
		cf       tasks.TaskCounts
		left     []taskLine
		blocked  []taskLine
		early    notYetDue
		want     string
		code     int
		verified bool
	}{
		{"only a task that cannot start yet", tasks.TaskCounts{Done: 1, Todo: 1}, nil, nil, early,
			"\n✓ All tasks passed final review · 1/2 done\n  1 task cannot start yet. It can start " + words + ".\n", 0, true},
		{"two of them", tasks.TaskCounts{Done: 1, Todo: 2}, nil, nil, notYetDue{dirs: []string{"a", "b"}, next: start},
			"\n✓ All tasks passed final review · 1/3 done\n  2 tasks cannot start yet. The next one can start " + words + ".\n", 0, true},
		{"beside unfinished work", tasks.TaskCounts{Done: 1, Todo: 2}, []taskLine{{id: "after", title: "After", state: "todo"}}, nil, early,
			"\n⚠ Final review left 1 task to finish\n\n      1 task is still in the queue.\n      1 task cannot start yet. It can start " + words + ".\n\n  Continue: coop loop claude\n", 1, true},
		{"beside a decision", tasks.TaskCounts{Done: 1, Todo: 1, Blocked: 1}, nil, []taskLine{{id: "choose", title: "Choose"}}, early,
			"\nStopped for your decision · 1/3 tasks done\n  1 task cannot start yet. It can start " + words + ".\n\n  Choose\n    choose\n\n  Answer it: coop tasks decisions -i\n", 3, true},
		// A wait for a task that is not done is not one of them: today's report, word for word.
		{"a wait for an unfinished task", tasks.TaskCounts{Done: 1, Todo: 1}, []taskLine{{id: "after", title: "After", state: "todo"}}, nil, notYetDue{},
			"\n⚠ Final review left 1 task to finish\n\n      1 task is still in the queue.\n\n  Continue: coop loop claude\n", 1, true},
		{"failed final checks", tasks.TaskCounts{Done: 1, Todo: 1}, nil, nil, early,
			"\n✗ Final verification failed · 1/2 done · completed work is unverified\n  1 task cannot start yet. It can start " + words + ".\n", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureStderr(t, func() {
				if !tc.verified {
					printFailedVerificationVerdict(tc.cf, tc.early)
					return
				}
				printFinalVerdict(tc.cf, tc.left, tc.blocked, tc.early, "coop loop claude", true)
			})
			if got != tc.want {
				t.Errorf("closing report:\n%q\nwant\n%q", got, tc.want)
			}
			if code := loopExitCodeAfterVerification(tc.cf, tc.early, !tc.verified); code != tc.code {
				t.Errorf("exit = %d, want %d", code, tc.code)
			}
		})
	}
}

// What the run's close reads from the queue: a task only its time holds back is counted apart from
// the work left, and a task that also waits for an unfinished task is work left, whatever its time.
func TestTheCloseCountsOnlyTasksTheirTimeHoldsBack(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, stateTodo, "alpha", "task.md"), "---\nnot_before: 2999-06-15T12:00:00Z\n---\n# Alpha\n")
	writeTaskFile(t, filepath.Join(root, stateTodo, "beta", "task.md"), "---\nnot_before: 2999-01-01T00:00:00Z\n---\n# Beta\n")
	writeTaskFile(t, filepath.Join(root, stateTodo, "gamma", "task.md"), "---\nwaits_on: delta\nnot_before: 2998-01-01T00:00:00Z\n---\n# Gamma\n")
	writeTaskFile(t, filepath.Join(root, stateInProgress, "delta", "task.md"), "---\nnot_before: 2997-01-01T00:00:00Z\n---\n# Delta\n")
	writeTaskFile(t, filepath.Join(root, stateTodo, "epsilon", "task.md"), "---\nnot_before: 2000-01-01T00:00:00Z\n---\n# Epsilon\n")
	hosts := []string{root}
	early, err := readNotYetDue(hosts)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(root, stateTodo, "alpha"), filepath.Join(root, stateTodo, "beta")}; !slices.Equal(early.dirs, want) ||
		!early.next.Equal(time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("not yet due = %+v, want %q and the earlier time", early, want)
	}
	cf, _, err := tasks.QueueProgress(hosts)
	if err != nil {
		t.Fatal(err)
	}
	actionable, _, err := queueTaskLines(hosts, nil, early, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, line := range actionable {
		ids = append(ids, line.id)
	}
	if want := []string{"epsilon", "gamma", "delta"}; !slices.Equal(ids, want) || early.unfinished(cf) != len(want) {
		t.Errorf("work left = %q (%d unfinished), want %q", ids, early.unfinished(cf), want)
	}
}

func TestFailedFinalVerificationCannotReportSuccess(t *testing.T) {
	cf := tasks.TaskCounts{Done: 5}
	got := captureStderr(t, func() { printFailedVerificationVerdict(cf, notYetDue{}) })
	if !strings.Contains(got, "✗ Final verification failed · 5/5 done · completed work is unverified") {
		t.Fatalf("failed verification verdict = %q", got)
	}
	if strings.Contains(got, "passed final review") {
		t.Fatalf("failed verification reported success: %q", got)
	}
	if code := loopExitCodeAfterVerification(cf, notYetDue{}, true); code != 1 {
		t.Fatalf("failed verification exit = %d, want 1", code)
	}
	if code := loopExitCodeAfterVerification(cf, notYetDue{}, false); code != 0 {
		t.Fatalf("successful verification exit = %d, want 0", code)
	}
	if code := loopExitCodeAfterVerification(tasks.TaskCounts{Done: 4, Blocked: 1}, notYetDue{}, true); code != 3 {
		t.Fatalf("blocked queue exit = %d, want existing decision exit 3", code)
	}
}

// A stop the user asked for and a limit the user set are both successes — and neither may read as
// a verdict. Each says the final review has not run, and how to carry on.
func TestLoopIntentionalAndInterruptedStopsAreDistinct(t *testing.T) {
	if LoopInterruptedExitCode != 130 {
		t.Fatalf("loop interrupt exit = %d, want conventional SIGINT status 130", LoopInterruptedExitCode)
	}
	cf := tasks.TaskCounts{Done: 3, Todo: 2}
	got := captureStderr(t, func() { printInterrupted(cf, "coop loop claude", false) })
	if !strings.Contains(got, "Stopped before final review · 3/5 tasks done") || !strings.Contains(got, "Continue: coop loop claude") {
		t.Errorf("interrupt report = %q", got)
	}
	// Interrupted DURING the review says so, rather than implying it never started.
	got = captureStderr(t, func() { printInterrupted(cf, "coop loop claude", true) })
	if !strings.Contains(got, "Stopped before final review completed") {
		t.Errorf("mid-review interrupt report = %q", got)
	}

	limit := loopTaskLimit{max: 1, settled: 1, lastTitle: "Fix login retries", lastState: stateDone}
	got = captureStderr(t, func() { printTaskLimitReached(limit, "coop loop claude") })
	for _, want := range []string{"Paused after 1 of 1 requested task", "Completed: Fix login retries", "Final review has not run.", "Continue: coop loop claude"} {
		if !strings.Contains(got, want) {
			t.Errorf("task-limit report missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "✓") {
		t.Errorf("an intentional pause is not a verified result:\n%s", got)
	}

	// Fewer tasks than requested: the pause says the queue ran out, not that the limit was met.
	partial := loopTaskLimit{max: 3, settled: 1, lastTitle: "Fix login retries", lastState: stateDone}
	got = captureStderr(t, func() { printTaskLimitReached(partial, "coop loop claude") })
	if !strings.Contains(got, "Paused after 1 task — no more tasks are ready") || !strings.Contains(got, "Final review has not run.") {
		t.Errorf("partial task-limit report = %q", got)
	}

	// A blocked last task sends the reader to the decision, not back into the loop.
	blocked := loopTaskLimit{max: 2, settled: 2, lastTitle: "Choose how long sessions last", lastState: stateBlocked}
	got = captureStderr(t, func() { printTaskLimitReached(blocked, "coop loop claude") })
	if !strings.Contains(got, "Blocked: Choose how long sessions last") || !strings.Contains(got, "Answer it: coop tasks decisions -i") {
		t.Errorf("blocked task-limit report = %q", got)
	}
}

// An empty queue is reported as what it is. With work parked on a decision it says how much, and
// where to answer it — never a checkmark.
func TestNoActionableTasksReport(t *testing.T) {
	got := captureStderr(t, func() { printNoActionableTasks(tasks.TaskCounts{Done: 4}, notYetDue{}) })
	if strings.TrimSpace(got) != "No tasks ready to work on." {
		t.Errorf("empty report = %q", got)
	}
	got = captureStderr(t, func() { printNoActionableTasks(tasks.TaskCounts{Done: 4, Blocked: 2}, notYetDue{}) })
	if !strings.Contains(got, "No tasks ready to work on. 2 tasks need your decision.") ||
		!strings.Contains(got, "Answer them: coop tasks decisions -i") {
		t.Errorf("blocked empty report = %q", got)
	}
}

// Work another controller holds is not a drained queue, and the report names what it observed.
func TestBusyQueueReport(t *testing.T) {
	got := captureStderr(t, func() { printBusyQueue(tasks.TaskLeaseSummary{Owned: 1, Busy: 2}) })
	if got != "No task is available to this loop. The remaining work is reserved by another agent.\n" {
		t.Errorf("busy report = %q", got)
	}
	if strings.Contains(got, "done") {
		t.Errorf("a reserved queue must not read as a result:\n%s", got)
	}
	got = captureStderr(t, func() { printBusyQueue(tasks.TaskLeaseSummary{Waiting: 1}) })
	if got != "No task is available to this loop. 1 task waits for another task to finish: coop tasks ls\n" {
		t.Errorf("waiting report = %q", got)
	}
}

// Tasks that only their start time holds back need nobody, so the report says when the next one
// can start, in the reader's zone. Waits for another task keep their own words, beside the start
// time too, and are never counted among the tasks that cannot start yet. A queue with no task that
// waits for its time gets no line about start times.
func TestWaitingTasksReportNamesTheNextStart(t *testing.T) {
	cst := time.FixedZone("CST", -6*60*60)
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, cst)
	start := time.Date(2026, 12, 1, 14, 8, 0, 0, time.UTC)
	for _, tc := range []struct {
		busy tasks.TaskLeaseSummary
		want string
	}{
		{tasks.TaskLeaseSummary{Waiting: 1, NotYet: 1, NextStart: start}, "1 task cannot start yet. It can start Tue Dec 1 at 08:08 CST: coop tasks ls"},
		{tasks.TaskLeaseSummary{Waiting: 2, NotYet: 2, NextStart: start}, "2 tasks cannot start yet. The next one can start Tue Dec 1 at 08:08 CST: coop tasks ls"},
		{tasks.TaskLeaseSummary{Waiting: 3, NotYet: 2, NextStart: start},
			"1 task waits for another task to finish. 2 tasks cannot start yet. The next one can start Tue Dec 1 at 08:08 CST: coop tasks ls"},
		{tasks.TaskLeaseSummary{Waiting: 3, NotYet: 1, NextStart: start},
			"2 tasks wait for another task to finish. 1 task cannot start yet. It can start Tue Dec 1 at 08:08 CST: coop tasks ls"},
		{tasks.TaskLeaseSummary{Waiting: 2}, "2 tasks wait for another task to finish: coop tasks ls"},
	} {
		if got := waitingTasksLine(now, tc.busy); got != tc.want {
			t.Errorf("waitingTasksLine(%+v) = %q, want %q", tc.busy, got, tc.want)
		}
	}
	if got := captureStderr(t, func() { printNotYetDue(tasks.TaskLeaseSummary{Waiting: 2}) }); got != "" {
		t.Errorf("a queue with no start time to wait for printed %q", got)
	}
	if got := captureStderr(t, func() { printNotYetDue(tasks.TaskLeaseSummary{}) }); got != "" {
		t.Errorf("a drained queue printed %q", got)
	}
	got := captureStderr(t, func() { printNotYetDue(tasks.TaskLeaseSummary{Waiting: 1, NotYet: 1, NextStart: start}) })
	if !strings.HasPrefix(got, "1 task cannot start yet. It can start ") || !strings.HasSuffix(got, ": coop tasks ls\n") {
		t.Errorf("not-yet-due report = %q", got)
	}
}

// The task header is the one place a reader learns which task an attempt is working, and with
// which agent. Ordinals are per TASK, so a retry keeps the number already on screen.
func TestTaskHeader(t *testing.T) {
	task := taskLine{id: "2026-09-11-fix-login-retries", title: "Fix login retries", scope: "internal/auth"}
	got := captureStderr(t, func() {
		printTaskHeader(1, 1, task, "claude:opus@personal", false, tasks.TaskCounts{Done: 4, Doing: 1, Todo: 7, Blocked: 2})
	})
	rule := strings.Repeat("━", 64)
	want := "\n" + rule + "\n Task 1 - Attempt 1\n\n Fix login retries\n\n Project  internal/auth\n Agent  claude:opus@personal\n Queue  4 completed · 1 active · 7 pending · 2 blocked\n" + rule + "\n\n"
	if got != want {
		t.Errorf("task header =\n%q\nwant\n%q", got, want)
	}
	// The repo's own queue has no scope to distinguish: the id stands alone.
	root := taskLine{id: "2026-09-11-fix-login-retries", title: "Fix login retries"}
	got = captureStderr(t, func() { printTaskHeader(2, 3, root, "claude", false, tasks.TaskCounts{Doing: 1}) })
	if strings.Contains(got, "Project") || strings.Contains(got, root.id) || !strings.Contains(got, "Task 2 - Attempt 3") {
		t.Errorf("root-queue header = %q", got)
	}
	// A custom work.command runs the command, so the header names the command.
	got = captureStderr(t, func() { printTaskHeader(3, 1, root, "make work", true, tasks.TaskCounts{Doing: 1}) })
	if !strings.Contains(got, " Command  make work") || strings.Contains(got, "Agent  ") {
		t.Errorf("custom-command header = %q", got)
	}

	ordinals := newTaskOrdinals()
	if a, b, c := ordinals.of("one"), ordinals.of("two"), ordinals.of("one"); a != 1 || b != 2 || c != 1 {
		t.Errorf("task ordinals = %d, %d, %d — a retry must keep its task's number", a, b, c)
	}
	if a, b := ordinals.attempt("one"), ordinals.attempt("one"); a != 1 || b != 2 {
		t.Errorf("task attempts = %d, %d — each launch is the next attempt at that task", a, b)
	}
}

func TestTaskBannerColorsOnlyTheStructure(t *testing.T) {
	task := taskLine{title: "Publish model [1m] metadata", scope: "internal/cli"}
	lines := taskBannerLines(ui.Colored(), 64, 1, 2, task, "codex:gpt-5.6-terra/xhigh@work", false, tasks.TaskCounts{Doing: 1})
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "\x1b[2m━") || !strings.Contains(joined, "\x1b[2m Task 1 - Attempt 2") ||
		!strings.Contains(joined, "\x1b[2m Agent  codex:gpt-5.6-terra/xhigh@work") ||
		!strings.Contains(joined, "\x1b[2m Queue  0 completed · 1 active") {
		t.Fatalf("banner structure is not dimmed:\n%q", joined)
	}
	titleLine := " Publish model [1m] metadata"
	if len(lines) < 4 || lines[3] != titleLine || strings.Contains(lines[3], "\x1b") {
		t.Fatalf("title must remain normal foreground and preserve literal model-like text:\n%q", joined)
	}
}

func TestTaskBannerWrapsAndNeutralizesTerminalControls(t *testing.T) {
	lines := taskBannerLines(ui.For(nil), 32, 12, 3,
		taskLine{title: "Publish \x1b[31mthe marketplace\x1b[0m", scope: "a/very/long/subproject/name"},
		"codex:a-very-long-model-name/high@personal", false,
		tasks.TaskCounts{Done: 28, Doing: 1, Todo: 74, Blocked: 2})
	for _, line := range lines {
		if strings.Contains(line, "\x1b") {
			t.Fatalf("banner retained injected terminal control: %q", line)
		}
		if width := len([]rune(line)); width > 32 {
			t.Fatalf("banner line width = %d, want at most 32: %q", width, line)
		}
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"Publish the marketplace", " Agent\n   codex:a-very-long-model-name/", "Queue  28 completed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("wrapped banner missing %q:\n%s", want, joined)
		}
	}
}

func TestNarrowTaskBannerKeepsCanonicalTargetIntactWhenItFits(t *testing.T) {
	lines := taskBannerLines(ui.For(nil), 41, 19, 2,
		taskLine{title: "Make the settings page keyboard accessible"},
		"codex:gpt-5.6-terra/xhigh@personal", false,
		tasks.TaskCounts{Done: 17, Doing: 1, Todo: 56, Blocked: 1})
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, " Agent\n   codex:gpt-5.6-terra/xhigh@personal") {
		t.Fatalf("narrow banner split a target that fits on its own row:\n%s", joined)
	}
	for _, line := range lines {
		if len([]rune(line)) > 41 {
			t.Fatalf("narrow banner line is too wide: %q", line)
		}
	}
}

// The loop recognizes the stale-image nudge by its prefix, so it reads the nudge box really writes.
func TestLoopReadsTheStaleImageNudgeBoxWrites(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{BoxHome: t.TempDir()}
	dockerfile := filepath.Join(repo, ".agent", "Dockerfile")
	writeTaskFile(t, dockerfile, "FROM x\n")
	box.StampImageInputs(cfg, repo, "coop-test")
	writeTaskFile(t, dockerfile, "FROM y\n")
	nudges := box.StalenessNudges(cfg, repo, "coop-test")
	if len(nudges) != 1 {
		t.Fatalf("want the stale nudge, got %q", nudges)
	}
	got := captureStderr(t, func() { printLoopStaleness(nudges[0]) })
	if want := "\n  ⚠ Box image is out of date\n" +
		"    The box Dockerfile or .tool-versions changed since it was built.\n" +
		"    To rebuild: coop build --egress open\n"; got != want {
		t.Fatalf("loop staleness = %q, want %q", got, want)
	}
}

func TestLoopPreparationAndPreflightUseTheApprovedHierarchy(t *testing.T) {
	if got := loopConfigLine(true); got != "Using .agent/loop.yaml" {
		t.Fatalf("configured intro = %q", got)
	}
	if got := loopConfigLine(false); got != "Using built-in defaults" {
		t.Fatalf("default intro = %q", got)
	}

	got := captureStderr(t, func() {
		printLoopPreparation(Preparation{RecoveredFilteredRuns: 4}, []string{
			"box image is stale — the box Dockerfile/.tool-versions changed since it was built; run 'coop build --egress open'",
		}, true)
	})
	want := "\nPreparing loop\n" +
		"  ⚠ Recovered 4 interrupted filtered network runs\n" +
		"    Their co:op processes are no longer running.\n" +
		"    Details: coop net runs --all-projects\n" +
		"\n  ⚠ Box image is out of date\n" +
		"    The box Dockerfile or .tool-versions changed since it was built.\n" +
		"    To rebuild: coop build --egress open\n" +
		"\n" +
		"  ✓ Keeping this Mac awake using caffeinate\n"
	if got != want {
		t.Fatalf("loop preparation = %q, want %q", got, want)
	}

	root := filepath.Join(t.TempDir(), tasksRoot)
	const id = "2026-09-12-publish-plugin"
	writeTaskFile(t, filepath.Join(root, stateTodo, id, "task.md"), "# Publish the Emisar Cursor Marketplace plugin\n")
	got = captureStderr(t, func() { printPreflight([]string{root}, preflightResult{unblocked: []string{id}}) })
	want = "\nRunning pre-flight checks\n" +
		"  Resolving answered blockers\n" +
		"  ✓ Unblocked “Publish the Emisar Cursor Marketplace plugin” - resolution filled in\n"
	if got != want {
		t.Fatalf("preflight = %q, want %q", got, want)
	}
}

func TestReviewBannersAreCompactBoundedAndGrammatical(t *testing.T) {
	got := captureStderr(t, func() {
		printReviewBanner("Reviewing project checks", "codex:a-very-long-model-name/high@work",
			reviewField{label: "Files", values: []string{strings.Repeat("a", 80)}})
	})
	for _, line := range strings.Split(got, "\n") {
		if width := len([]rune(line)); width > 64 {
			t.Fatalf("review line width = %d, want at most 64: %q", width, line)
		}
	}
	for _, want := range []string{"Reviewing project checks", "Agent  codex:a-very-long-model-name/high@work", " Files\n   "} {
		if !strings.Contains(got, want) {
			t.Errorf("review banner missing %q:\n%s", want, got)
		}
	}
	afterDecision := captureStderr(t, func() { printFinalReview(4, 3, "codex:test", 1, reviewPart{}) })
	if !strings.Contains(afterDecision, "Final review · After decision") || strings.Contains(afterDecision, "Round 4 of 3") {
		t.Fatalf("post-decision review banner = %q", afterDecision)
	}

	one := captureStderr(t, func() { printReopened("Final review", []string{"a"}, []string{"Fix login retries"}) })
	if !strings.Contains(one, "Final review · 1 task needs more work") || !strings.Contains(one, "Continuing the task queue") {
		t.Fatalf("one-task reopen = %q", one)
	}
	two := captureStderr(t, func() { printReopened("Verification", []string{"a", "b"}, []string{"One", "Two"}) })
	if !strings.Contains(two, "Verification · 2 tasks need more work") || strings.Contains(two, "2 tasks needs") {
		t.Fatalf("multi-task reopen = %q", two)
	}
	long := strings.Repeat("long-title-", 10)
	completed := captureStderr(t, func() { printTaskCompleted(taskLine{title: long}) })
	for _, line := range strings.Split(completed, "\n") {
		if len([]rune(line)) > 79 {
			t.Fatalf("completion history exceeded the static terminal width: %q", line)
		}
	}
	wrapped := captureStderr(t, func() {
		printReopened("Final review", []string{"a"}, []string{long})
		printReviewLimit([]string{long}, 3)
	})
	for _, line := range strings.Split(wrapped, "\n") {
		if len([]rune(line)) > 64 {
			t.Fatalf("completion/review history exceeded its bounded width: %q", line)
		}
	}
}

func TestLoopResultTextNeutralizesTaskControls(t *testing.T) {
	bad := "Fix \x1b[31mlogin\x1b[0m\nINJECT"
	got := captureStderr(t, func() {
		printFinalVerdict(tasks.TaskCounts{Todo: 1}, []taskLine{{title: bad, state: "todo", reopened: true}}, nil, notYetDue{}, "coop loop", true)
		printTaskLimitReached(loopTaskLimit{max: 1, settled: 1, lastTitle: bad, lastState: tasks.StateDone}, "coop loop")
		h := newLoopHealth()
		h.noteReopen([]string{"task"})
		printRunSummary([]taskLine{{id: "task", title: bad}}, runCost{}, h)
		ui.Alert("This in-progress task already has a commit", alreadyCommittedCause(bad, "abc123"))
	})
	if strings.Contains(got, "\x1b") || strings.Contains(got, "\nINJECT") {
		t.Fatalf("loop result text retained injectable controls: %q", got)
	}
	for _, want := range []string{"Fix loginINJECT is back in todo.", "Completed: Fix loginINJECT", "Fix loginINJECT was reopened", "Fix loginINJECT is linked to abc123"} {
		if !strings.Contains(got, want) {
			t.Errorf("sanitized result missing %q:\n%s", want, got)
		}
	}
}

// A queue root maps to the subproject shown beside a task id; the repository's own queue has none.
func TestQueueScope(t *testing.T) {
	for queue, want := range map[string]string{
		".agent/tasks":                  "",
		"internal/auth/.agent/tasks":    "internal/auth",
		"services/api/web/.agent/tasks": "services/api/web",
	} {
		if got := queueScope(queue); got != want {
			t.Errorf("queueScope(%q) = %q, want %q", queue, got, want)
		}
	}
}

func TestProgressLine(t *testing.T) {
	// The mid-iteration line the live bar shows: done/total, blocked only when there is some,
	// and the active task.
	if got := progressLineWidth(tasks.TaskCounts{Done: 8, Blocked: 1, Todo: 11}, "Add a password reset link", 80); got != "8/20 done · 1 blocked · Add a password reset link" {
		t.Errorf("progressLineWidth = %q", got)
	}
	if got := progressLineWidth(tasks.TaskCounts{Done: 20}, "", 80); got != "20/20 done" {
		t.Errorf("done-only progressLineWidth = %q", got)
	}
	// A long title is truncated, not printed whole: the counts never give way to it.
	long := strings.Repeat("x", 80)
	if got := progressLineWidth(tasks.TaskCounts{Todo: 1}, long, 60); !strings.Contains(got, "…") || strings.Contains(got, long) || !strings.HasPrefix(got, "0/1 done") {
		t.Errorf("long title not truncated: %q", got)
	}
	if got := progressLineWidth(tasks.TaskCounts{Doing: 1}, "Fix \x1b[31mlogin\x1b[0m\nINJECT", 80); strings.Contains(got, "\x1b") || strings.Contains(got, "\n") || !strings.Contains(got, "Fix loginINJECT") {
		t.Errorf("live progress retained task-title controls: %q", got)
	}
}

func TestProgressLineWidthUsesAvailableTerminalWidth(t *testing.T) {
	activity := "Reconcile every provider credential rotation before the deployment cutover"
	wide := progressLineWidth(tasks.TaskCounts{Doing: 1}, activity, 120)
	if !strings.Contains(wide, activity) {
		t.Errorf("wide progress line should show activity past the old fixed cap: %q", wide)
	}

	const narrowWidth = 44
	narrow := progressLineWidth(tasks.TaskCounts{Doing: 1}, activity, narrowWidth)
	if strings.Contains(narrow, activity) || !strings.Contains(narrow, "…") {
		t.Errorf("narrow progress line should elide activity: %q", narrow)
	}
	if got := len([]rune(narrow)); got > narrowWidth {
		t.Errorf("narrow progress line width = %d, want at most %d: %q", got, narrowWidth, narrow)
	}
}

func TestNoActionableTasksAgreesWithOneTask(t *testing.T) {
	got := captureStderr(t, func() { printNoActionableTasks(tasks.TaskCounts{Blocked: 1}, notYetDue{}) })
	if !strings.Contains(got, "1 task needs your decision.") {
		t.Errorf("banner = %q", got)
	}
}
