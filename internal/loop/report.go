package loop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// This file is the loop's VOICE: every line a person reads while an unattended run works the
// queue. The run itself is bookkeeping (leases, completion windows, receipts); what shows up on
// the terminal is a short narration — which task is being worked by which agent, that it
// completed, which agent reviewed it, and how the run ended. Each block is built here so the
// wording lives in one file instead of being scattered through the state machine.

// taskLine is one task as a report names it: the title a human recognizes, the id that identifies
// it, the subproject scope it belongs to (empty at the repo root) and — where the report describes
// what is LEFT to do — the queue state it is actually in. Completions are recorded as they are
// accepted, so the closing report describes work that landed rather than what a commit range
// happens to contain. reopened marks a task a review sent back, the only kind the closing report
// may call "back" in the queue.
type taskLine struct {
	id, title, scope, state string
	needsHost               string
	taskFile                string // the task.md a person edits to end a host wait; "" in a fork's run
	doneSubtasks, subtasks  int
	reopened                bool
}

func taskReportLine(item tasks.Item, scope string) taskLine {
	done := 0
	for _, checked := range item.Subtasks {
		if checked {
			done++
		}
	}
	return taskLine{
		id: item.ID, title: item.Title, scope: scope, needsHost: item.NeedsHost,
		doneSubtasks: done, subtasks: len(item.Subtasks),
	}
}

func taskTitleWithProgress(t taskLine) string {
	title := cleanDiagnosticLine(t.title)
	if t.subtasks == 0 {
		return title
	}
	return fmt.Sprintf("%s · %d/%d subtasks", title, t.doneSubtasks, t.subtasks)
}

// rememberCompletion keeps the closing digest to one current row per task. A review may reopen and
// re-complete the same task; its latest authoritative checklist replaces the earlier snapshot.
func rememberCompletion(lines []taskLine, completed taskLine) []taskLine {
	for i := range lines {
		if lines[i].id == completed.id {
			lines[i] = completed
			return lines
		}
	}
	return append(lines, completed)
}

// queueScope is the subproject a task queue belongs to — "internal/auth" for
// internal/auth/.agent/tasks, "" for the repository's own queue. It is the scope shown beside a
// task id, so a monorepo run says which member the work is in without a separate ledger.
func queueScope(rel string) string {
	dir := filepath.Dir(filepath.Clean(rel)) // …/.agent/tasks -> …/.agent
	dir = filepath.Dir(dir)                  // …/.agent       -> …
	if dir == "." || dir == "/" || dir == "" {
		return "" // the repository's own queue: there is nothing to distinguish it from
	}
	return filepath.ToSlash(dir)
}

// taskIdentity is the "<id> · <scope>" line under a task's title. Scope is omitted when the task
// belongs to the repository's own queue: there is nothing to distinguish it from.
func taskIdentity(id, scope string) string {
	id, scope = cleanDiagnosticLine(id), cleanDiagnosticLine(scope)
	if scope == "" {
		return id
	}
	return id + " · " + scope
}

func loopConfigLine(configured bool) string {
	if !configured {
		return "Using built-in defaults"
	}
	return "Using " + loopConfigName
}

// loopConfigName is the committed loop configuration's repo-relative path, as the intro names it.
const loopConfigName = ".agent/loop.yaml"

func printLoopPreparation(prep Preparation, nudges []string, awake bool) {
	ui.Section("Preparing loop")
	if prep.RemovedBoxes > 0 {
		ui.Pass("Removed %s whose co:op processes had stopped", ui.Count(prep.RemovedBoxes, "box", "boxes"))
	}
	if prep.RemovedServices > 0 {
		ui.Pass("Removed %s whose co:op processes had stopped", ui.Count(prep.RemovedServices, "project service container"))
	}
	if prep.RemovedNetworks > 0 {
		ui.Pass("Removed %s", ui.Count(prep.RemovedNetworks, "unused co:op network"))
	}
	if prep.RecoveredFilteredRuns > 0 {
		ui.Caution("Recovered %s", ui.Count(prep.RecoveredFilteredRuns, "interrupted filtered network run"))
		ui.Note("    Their co:op processes are no longer running.")
		// The recovery pass settles every project's runs on this host, not only this one's.
		ui.Note("    Details: coop net runs --all-projects")
	}
	for _, nudge := range nudges {
		printLoopStaleness(nudge)
	}
	if awake {
		if prep.RemovedBoxes+prep.RemovedServices+prep.RemovedNetworks+prep.RecoveredFilteredRuns > 0 || len(nudges) > 0 {
			ui.Note("")
		}
		ui.Pass("Keeping this Mac awake using caffeinate")
	}
}

func printLoopStaleness(nudge string) {
	ui.Note("")
	switch {
	case strings.HasPrefix(nudge, "box image is stale —"):
		ui.Caution("Box image is out of date")
		ui.Note("    The box Dockerfile or .tool-versions changed since it was built.")
		ui.Note("    To rebuild: coop build --egress open")
	case strings.HasPrefix(nudge, "box image was built by co:op "):
		ui.Caution("Box image does not match this co:op version")
		ui.Note("    %s", nudge)
		ui.Note("    To rebuild: coop build --egress open")
	case strings.HasPrefix(nudge, "box image is ") && strings.Contains(nudge, " days old"):
		ui.Caution("Box image is old")
		ui.Note("    %s", nudge)
		ui.Note("    To refresh: coop update")
	default:
		ui.Caution("%s", nudge)
	}
}

// printTaskHeader announces the attempt about to start: its ordinal in this run, the task's title,
// its scope when needed, and the agent (or custom command) that will work it. Ordinals are stable
// per task for the whole run, so a retry keeps the number a reader already saw.
func printTaskHeader(ordinal, attempt int, task taskLine, runner string, custom bool, counts tasks.TaskCounts) {
	width := ui.TermWidth(os.Stderr)
	if width > 64 {
		width = 64
	}
	if width < 24 {
		width = 24
	}
	ui.Note("")
	for _, line := range taskBannerLines(ui.For(os.Stderr), width, ordinal, attempt, task, runner, custom, counts) {
		ui.Note("%s", line)
	}
	ui.Note("")
}

func taskBannerLines(p ui.Palette, width, ordinal, attempt int, task taskLine, runner string, custom bool, counts tasks.TaskCounts) []string {
	label := "Agent  "
	if custom {
		label = "Command  "
	}
	rule := p.Dim(strings.Repeat("━", width))
	lines := []string{rule, p.Dim(fmt.Sprintf(" Task %d - Attempt %d", ordinal, attempt)), ""}
	for _, line := range ui.WrapLines(cleanDiagnosticLine(task.title), width-1) {
		lines = append(lines, " "+line)
	}
	lines = append(lines, "")
	if task.scope != "" {
		for _, line := range ui.PrefixedLines("Project  ", cleanDiagnosticLine(task.scope), width-1) {
			lines = append(lines, p.Dim(" "+line))
		}
	}
	if runner != "" {
		for _, line := range ui.PrefixedLines(label, cleanDiagnosticLine(runner), width-1) {
			lines = append(lines, p.Dim(" "+line))
		}
	}
	queue := fmt.Sprintf("%d completed · %d active · %d pending · %d blocked", counts.Done, counts.Doing, counts.Todo, counts.Blocked)
	for _, line := range ui.PrefixedLines("Queue  ", queue, width-1) {
		lines = append(lines, p.Dim(" "+line))
	}
	return append(lines, rule)
}

func wrappedLoopText(text string, indent int) string {
	return strings.Join(ui.WrapLines(cleanDiagnosticLine(text), loopOutputWidth(nil)-indent), "\n")
}

func alreadyCommittedCause(title, commit string) string {
	return wrappedLoopText(fmt.Sprintf("%s is linked to %s in this branch. Check its work before marking it done.", title, commit), 6)
}

// offlineLoopRefusal refuses a loop whose own --egress offline would start a built-in agent where it
// cannot reach its provider. It is rejected input, so the CLI exits 2.
func offlineLoopRefusal(agent string) error {
	name, vendor := agent, "its provider"
	if ag, ok := agents.Get(agent); ok {
		name, vendor = ag.DisplayName(), ag.Vendor()
	}
	return &ui.UsageError{Headline: fmt.Sprintf("An offline run cannot reach %s, which %s needs", vendor, name)}
}

func extraBindingsCause(e *tasks.ExtraBindingsError, state string) string {
	if state != tasks.StateDone {
		return wrappedLoopText(e.Cause()+" When its work is finished, close it outside a loop with coop tasks done "+e.TaskID+". A loop cannot finish it.", 6)
	}
	return wrappedLoopText(e.Cause()+" A final review cannot reopen it until only one commit carries that trailer. "+e.Remedy()+".", 6)
}

// printTaskCompleted marks an accepted completion. It says the task finished, not that it passed
// the final review — that verdict is the run's, at the end.
func printTaskCompleted(task taskLine) {
	ui.Note("")
	lines := ui.PrefixedLines("Task completed: ", taskTitleWithProgress(task), loopOutputWidth(nil)-2)
	ui.OK("%s", lines[0])
	for _, line := range lines[1:] {
		ui.Note("  %s", line)
	}
}

type reviewField struct {
	label  string
	values []string
}

// printReviewBanner opens a review stage with the agent that was actually selected for it.
// Review rotations are independent of the work rotation, so the target is read at the stage.
func printReviewBanner(title, target string, fields ...reviewField) {
	width := ui.TermWidth(os.Stderr)
	if width > 64 {
		width = 64
	}
	if width < 24 {
		width = 24
	}
	p := ui.For(os.Stderr)
	rule := p.Dim(strings.Repeat("─", width))
	ui.Note("")
	ui.Note("%s", rule)
	for _, line := range ui.WrapLines(cleanDiagnosticLine(title), width-1) {
		ui.Note(" %s", line)
	}
	if target != "" || len(fields) > 0 {
		ui.Note("")
	}
	if target != "" {
		for _, line := range ui.PrefixedLines("Agent  ", cleanDiagnosticLine(target), width-1) {
			ui.Note("%s", p.Dim(" "+line))
		}
	}
	for _, field := range fields {
		prefix := field.label + "  "
		for _, value := range field.values {
			for _, line := range ui.PrefixedLines(prefix, cleanDiagnosticLine(value), width-1) {
				ui.Note("%s", p.Dim(" "+line))
			}
			prefix = strings.Repeat(" ", len([]rune(prefix)))
		}
	}
	ui.Note("%s", rule)
	ui.Note("")
}

func reviewHeader(text string, target string) {
	printReviewBanner(text, target)
}

// printProtectedReview names the gate-defining files a completed task changed and what the review
// is for. It is mandatory, so it is never described as optional.
func printProtectedReview(target string, files, uncommitted []string) {
	fields := []reviewField{{label: "Files", values: files}}
	if len(uncommitted) > 0 {
		fields = append(fields, reviewField{label: "Not committed", values: uncommitted})
	}
	printReviewBanner("Reviewing project checks", target, fields...)
	ui.Note("Checking that these changes did not weaken the checks.")
}

func printFinalReview(round, rounds int, target string, tasks int, part reviewPart) {
	title := fmt.Sprintf("Final review · Round %d of %d", round, rounds)
	if round > rounds {
		title = "Final review · After decision"
	}
	printReviewBanner(title+part.title(), target,
		reviewField{label: "Tasks", values: []string{part.bannerTasks(tasks)}})
}

func printVerification(target string, tasks int, part reviewPart) {
	printReviewBanner("Verification"+part.title(), target,
		reviewField{label: "Tasks", values: []string{part.bannerTasks(tasks)}})
}

// title is the part's suffix to its banner title.
func (p reviewPart) title() string {
	if p.count < 2 {
		return ""
	}
	if p.resumed {
		return fmt.Sprintf(" · Remaining part %d of %d", p.index, p.count)
	}
	return fmt.Sprintf(" · Part %d of %d", p.index, p.count)
}

// bannerTasks is the banner's task count for a part of n tasks.
func (p reviewPart) bannerTasks(n int) string {
	if p.count < 2 {
		return fmt.Sprintf("%d completed", n)
	}
	return fmt.Sprintf("%d of %d", n, p.total)
}

// printReviewPromptTooLong reports a final review whose prompt cannot fit a box. The pending review
// keeps the prompt of the run that started it, so a shorter one in .agent/loop.yaml reaches it only
// through reread, the command that gives it loop.yaml's prompts ("" in a fork loop).
func printReviewPromptTooLong(err error, reread string) {
	ui.Failure("The final review prompt is too long", reviewPromptFailure(err)+"\nThe final review stopped; the tasks it has not reviewed still need it.",
		rereadRows(err, reread)...)
}

// printVerifyPromptTooLong is printReviewPromptTooLong for the final verification, which leaves the
// work unverified and lets the run finish.
func printVerifyPromptTooLong(err error, reread string) {
	ui.Alert("The final checks could not run", reviewPromptFailure(err)+"\nThe affected work remains unverified.", rereadRows(err, reread)...)
}

// rereadRows names reread when a shorter project prompt can make the prompt fit.
func rereadRows(err error, reread string) [][2]string {
	var tooLong reviewPromptTooLong
	if reread == "" || !errors.As(err, &tooLong) || !tooLong.shorterPromptFits() {
		return nil
	}
	return [][2]string{{"Set a shorter " + tooLong.setting + " in .agent/loop.yaml, then run:", reread}}
}

// rereadsPrompt reports whether a review stage whose prompt does not fit a box (err) gives up its
// stored project prompt for current, the one in .agent/loop.yaml: the person running the loop
// asked, the two differ, and a shorter prompt can make it fit.
func rereadsPrompt(asked bool, stored, current string, err error) bool {
	var tooLong reviewPromptTooLong
	return asked && stored != current && errors.As(err, &tooLong) && tooLong.shorterPromptFits()
}

func reviewPromptFailure(err error) string {
	var tooLong reviewPromptTooLong
	if errors.As(err, &tooLong) {
		return tooLong.detail()
	}
	text := err.Error()
	return prose.Start(text) + "."
}

// humanTokenCount renders a token total the way the closing report quotes it: grouped in
// thousands, exact. A usage number a person compares against an invoice is not rounded.
func humanTokenCount(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// authHeadline names the exact failed target, keeps its account name terminal-safe, and wraps
// before Alert adds its two-column mark. The continuation indent is part of the returned headline
// because Alert colors the headline as one value.
func authHeadline(t agents.Target) string {
	message := cleanDiagnosticLine(agents.DisplayTarget(t.String())) + " could not sign in"
	return strings.Join(ui.WrapLines(message, loopOutputWidth(nil)-2), "\n  ")
}

// taskOrdinals numbers the tasks a run works, in the order it first selected them. A retry keeps
// its task's number, and a signoff round that sends work back does not renumber it: the ordinal
// answers "which task is this" for a person reading a long log, not "how many boxes have run".
type taskOrdinals struct {
	byID     map[string]int
	attempts map[string]int
	next     int
}

func newTaskOrdinals() *taskOrdinals { return &taskOrdinals{byID: map[string]int{}} }

// attempt counts, and returns, how many times this run has launched a box for one task — the
// number a refusal or a retry names, so "task attempt 2" always means the second try at THAT task.
func (o *taskOrdinals) attempt(id string) int {
	if o.attempts == nil {
		o.attempts = map[string]int{}
	}
	o.attempts[id]++
	return o.attempts[id]
}

func (o *taskOrdinals) of(id string) int {
	if n, seen := o.byID[id]; seen {
		return n
	}
	o.next++
	o.byID[id] = o.next
	return o.next
}

// notYetDue is the todo tasks a run leaves that only their not_before time holds back
// (tasks.TasksNotYetDue), by folder, and the earliest of their times. Nobody has to act for such a
// task, and a run started before that time finds nothing to do in it. So no closing report counts
// one as work left to finish or offers a Continue command for it, and no exit status reports the
// queue as unfinished because of it. A task that waits for an unfinished task is not one of them.
type notYetDue struct {
	dirs []string
	next time.Time
}

// readNotYetDue reads the tasks in hosts that only their not_before time holds back.
func readNotYetDue(hosts []string) (notYetDue, error) {
	items, err := tasks.TasksNotYetDue(hosts)
	if err != nil {
		return notYetDue{}, err
	}
	var early notYetDue
	for _, item := range items {
		early.dirs = append(early.dirs, item.Dir)
		if early.next.IsZero() || item.NotBefore.Before(early.next) {
			early.next = item.NotBefore
		}
	}
	return early, nil
}

// unfinished is how many of the queue's todo and in-progress tasks are work left to finish.
func (n notYetDue) unfinished(cf tasks.TaskCounts) int { return max(cf.Todo+cf.Doing-len(n.dirs), 0) }

// line says how many tasks cannot start yet and when the next one can, or "" when there is none.
func (n notYetDue) line(now time.Time) string {
	if len(n.dirs) == 0 {
		return ""
	}
	return cannotStartYet(now, len(n.dirs), n.next) + "."
}

// queueTaskLines reads what the run is LEAVING behind: the tasks still actionable (todo or in
// progress) and the tasks parked on a human decision, each with the title and scope a report
// names it by. Both lists come from the queue itself, never from a commit range. A task early
// holds back is not actionable: the report counts it apart.
func queueTaskLines(hosts []string, scopes map[string]string, early notYetDue, inFork bool) (actionable, blocked []taskLine, err error) {
	for _, host := range hosts {
		items, readErr := tasks.ReadOpenTaskTree(host)
		if readErr != nil {
			return nil, nil, readErr
		}
		for _, item := range items {
			line := taskLine{id: item.ID, title: item.Title, scope: scopes[host], state: stateWords(item.State), needsHost: item.NeedsHost}
			if item.NeedsHost != "" && !inFork {
				line.taskFile = filepath.Join(item.Dir, "task.md")
			}
			switch item.State {
			case tasks.StateTodo, tasks.StateInProgress:
				if slices.Contains(early.dirs, item.Dir) {
					continue
				}
				actionable = append(actionable, line)
			case tasks.StateBlocked:
				blocked = append(blocked, line)
			}
		}
	}
	return actionable, blocked, nil
}

// stateWords is a queue state as prose — "todo", "in progress" — for a sentence that says where a
// task actually sits. It never forces every reopened task to read as todo.
func stateWords(state string) string {
	return strings.ReplaceAll(tasks.StateLabel(state), "_", " ")
}

// taskTitle is one task's human title, or its id when the queue cannot be read: a report never
// invents a title, but it also never fails because of one.
func taskTitle(hosts []string, id string) string {
	for _, host := range hosts {
		if item, ok, err := tasks.CurrentTask(host, id); err == nil && ok {
			return item.Title
		}
	}
	return id
}

// titlesOf is taskTitle for a set, preserving the caller's order.
func titlesOf(hosts []string, ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = taskTitle(hosts, id)
	}
	return out
}

// printReopened says what the final review sent back, by title, and that the queue continues.
func printReopened(stage string, ids []string, titles []string) {
	width := ui.TermWidth(os.Stderr)
	if width > 64 {
		width = 64
	}
	if width < 24 {
		width = 24
	}
	p := ui.For(os.Stderr)
	rule := p.Dim(strings.Repeat("─", width))
	ui.Note("")
	ui.Note("%s", rule)
	verb := "need"
	if len(ids) == 1 {
		verb = "needs"
	}
	ui.Note(" %s · %s", stage, ui.Yellow(ui.Count(len(ids), "task")+" "+verb+" more work"))
	ui.Note("")
	for i, title := range titles {
		if i == maxReportedTasks {
			ui.Note("  … and %d more", len(titles)-maxReportedTasks)
			break
		}
		for _, line := range ui.WrapLines(cleanDiagnosticLine(title), width-2) {
			ui.Note("  %s", line)
		}
	}
	ui.Note("")
	ui.Note("%s", p.Dim(" Continuing the task queue"))
	ui.Note("%s", rule)
	ui.Note("")
}

func printReviewLimit(titles []string, rounds int) {
	width := ui.TermWidth(os.Stderr)
	if width > 64 {
		width = 64
	}
	if width < 24 {
		width = 24
	}
	p := ui.For(os.Stderr)
	rule := p.Dim(strings.Repeat("─", width))
	ui.Note("")
	ui.Note("%s", rule)
	ui.Note(" Final review · %s", ui.Yellow("Review limit reached"))
	ui.Note("")
	for i, title := range titles {
		if i == maxReportedTasks {
			ui.Note("  … and %d more", len(titles)-maxReportedTasks)
			break
		}
		for _, line := range ui.WrapLines(cleanDiagnosticLine(title), width-1) {
			ui.Note(" %s", line)
		}
	}
	ui.Note("")
	work := "this work"
	if len(titles) == 1 {
		work = "this task"
	}
	ui.Note("%s", p.Dim(fmt.Sprintf(" Could not resolve %s after %s.", work, ui.Count(rounds, "round"))))
	ui.Note("%s", p.Dim(" Blocked for your decision."))
	ui.Note("%s", rule)
	ui.Note("")
}

// printSigningFailure reports commits the host key could not sign. It never implies the commits
// were lost — they exist, unsigned — and it names the command that signs them.
func printSigningFailure(commits int, err error) {
	what := "some commits"
	if commits > 0 {
		what = ui.Count(commits, "commit")
	}
	ui.Alert("Could not sign "+what, cleanDiagnosticLine(fmt.Sprintf("%v", err)), [2]string{"Sign them:", "coop sign"})
}

// printRunSummary closes the run with what it completed and what that cost. Both sections are
// omitted when there is nothing to report: a zero ledger is noise, and an invented total is worse.
func printRunSummary(completed []taskLine, cost runCost, h *loopHealth) {
	if len(completed) > 0 {
		ui.Note("")
		ui.Note("Completed this run")
		for _, t := range completed {
			ui.Note("  %s", taskTitleWithProgress(t))
			ui.Note("    %s", taskIdentity(t.id, t.scope))
		}
	}
	printUsage(cost)
	printFlagged(completed, h)
}

// runsOnHost is the files the commits from base to head changed that run on this computer:
// hostsurface's table, the Dockerfile and compose files project.yaml names, and the folder
// core.hooksPath names here. It reads one commit range the loop already knows, and no working
// tree. A range Git cannot read gives no rows.
func runsOnHost(repo, base, head string) []hostsurface.Finding {
	if base == "" || head == "" || base == head {
		return nil
	}
	out, err := forkspace.GitOutput(repo, "diff", "--name-status", "-z", base+".."+head)
	if err != nil {
		return nil
	}
	changes, err := gitdiff.NameStatus(out)
	if err != nil {
		return nil
	}
	return loopSurfaces(repo).Runs(changes, hostsurface.Between(base, head, func(rev, path string) ([]byte, bool) {
		return forkspace.BlobAt(repo, rev, path, runsReadLimit)
	}))
}

func loopSurfaces(repo string) hostsurface.Configured {
	surfaces := hostsurface.Configured{HooksFolder: forkspace.HooksFolder(repo)}
	if p, _ := project.Load(repo); p != nil { // nil when invalid: such a file names no box inputs
		surfaces.Dockerfiles = append(surfaces.Dockerfiles, p.Box.Dockerfile)
		surfaces.Composes = append(surfaces.Composes, p.Box.Compose)
	}
	if review, err := project.LoadReview(repo); err == nil {
		surfaces.Composes = append(surfaces.Composes, review.Compose)
	}
	return surfaces
}

// runsReadLimit is the largest file runsOnHost compares, as it does a package.json; a larger one
// is listed unread.
const runsReadLimit = 5 << 20

// printTaskRuns lists, under a task's completion line, the files its commits changed that run on
// this computer, each with what runs it. No rows, no lines.
func printTaskRuns(runs []hostsurface.Finding) {
	noteRuns("  ", runs)
}

// printTaskGitChanges lists, under a task's attempt, the refs, stash entries, submodule pointers
// and unfinished Git operations that changed while its box ran. The box shares the project's Git
// folder, and none of these show in the commits the lists above read.
func printTaskGitChanges(changes []forkspace.GitChange) {
	box.NoteGitChanges("  ", changes)
}

// printRunsOnHost is that list for the whole run, as a section of the closing summary.
func printRunsOnHost(runs []hostsurface.Finding) {
	if len(runs) > 0 {
		ui.Note("")
	}
	noteRuns("", runs)
}

func noteRuns(indent string, runs []hostsurface.Finding) {
	if len(runs) == 0 {
		return
	}
	ui.Note("%s%s", indent, hostsurface.RunsHeading)
	for _, run := range runs {
		ui.Note("%s  %s", indent, run.Row(ui.SafeInline))
	}
}

// printRoleHealth says what happened to each configured preset role without making an optional,
// unused role look like a failed run. Consult/delegate wrappers emit these rows; native roles stay
// explicitly unobserved because their provider does not expose a reliable per-role lifecycle.
func printRoleHealth(p *preset.Preset, records []PeerRecord) {
	if p == nil || len(p.Roles) == 0 {
		return
	}
	ui.Note("")
	ui.Note("Preset roles")
	for _, role := range p.Roles {
		var successes, failures []PeerRecord
		for _, record := range records {
			if record.Kind != "role_health" || record.Role != role.Name {
				continue
			}
			if record.Outcome == "success" {
				successes = append(successes, record)
			} else if record.Outcome == "failed" {
				failures = append(failures, record)
			}
		}
		switch {
		case len(successes) > 0:
			last := successes[len(successes)-1]
			detail := "succeeded on " + cleanDiagnosticLine(last.Target)
			if len(failures) > 0 {
				detail += " after " + ui.Count(len(failures), "failed target")
			}
			ui.Pass("%s · %s", role.Name, detail)
		case len(failures) > 0:
			last := failures[len(failures)-1]
			detail := fmt.Sprintf("failed on %s after %s", cleanDiagnosticLine(last.Target), ui.Count(last.Attempts, "attempt"))
			if last.Cause != "" {
				detail += " · " + cleanDiagnosticLine(last.Cause)
			}
			ui.Caution("%s · %s", role.Name, detail)
		case role.Mode == preset.ModeNative:
			ui.Note("  %s · usage not reported by the lead provider", cleanDiagnosticLine(role.Name))
		default:
			ui.Note("  %s · not used", cleanDiagnosticLine(role.Name))
		}
	}
}

// printUsage reports what the providers said this run cost. Cost the provider never reported is
// "not reported", never $0.00; a run with no usage data at all prints no section.
func printUsage(cost runCost) {
	if len(cost.byModel) == 0 && !cost.total.costReported && cost.total.usd == 0 && cost.total.inTok == 0 && cost.total.outTok == 0 {
		return
	}
	ui.Note("")
	ui.Note("Usage")
	if len(cost.byModel) > 1 {
		w := 0
		for _, m := range cost.byModel {
			if n := len([]rune(cleanDiagnosticLine(m.model))); n > w {
				w = n
			}
		}
		for _, m := range cost.byModel {
			model := cleanDiagnosticLine(m.model)
			ui.Note("  %s%s  %s · %s", model, strings.Repeat(" ", w-len([]rune(model))), reportedCost(m.cost), tokenText(m.cost.inTok, m.cost.outTok))
			ui.Note("    %s · output %s · provider time %s", inputBreakdown(m.cost), reportedToken(m.cost.output), reportedDuration(m.cost.elapsed))
		}
		return
	}
	ui.Note("  Reported cost: %s", reportedCost(cost.total))
	ui.Note("  Tokens: %s", tokenText(cost.total.inTok, cost.total.outTok))
	ui.Note("  Input: %s", inputBreakdown(cost.total))
	ui.Note("  Output: %s", reportedToken(cost.total.output))
	ui.Note("  Provider time: %s", reportedDuration(cost.total.elapsed))
}

func reportedToken(value reportedInt) string {
	if !value.reported {
		return "not reported"
	}
	if value.missing {
		return humanTokenCount(value.value) + " reported; some usage not split"
	}
	return humanTokenCount(value.value)
}

func inputBreakdown(cost stageCost) string {
	return "fresh " + reportedToken(cost.fresh) + " · cache write " + reportedToken(cost.cacheWrite) + " · cache read " + reportedToken(cost.cacheRead)
}

func reportedDuration(value reportedInt) string {
	if !value.reported {
		return "not reported"
	}
	duration := (time.Duration(value.value) * time.Millisecond).Round(time.Second)
	if value.missing {
		return duration.String() + " reported; some usage not timed"
	}
	return duration.String()
}

// reportedCost renders a cost the provider actually reported. An absent cost says so in words: a
// $0.00 would read as a free run.
func reportedCost(cost stageCost) string {
	if !cost.costReported && cost.usd <= 0 {
		return "not reported"
	}
	return fmt.Sprintf("$%.2f", cost.usd)
}

func tokenText(in, out int) string {
	return humanTokenCount(in) + " in · " + humanTokenCount(out) + " out"
}

// printFlagged points at completed work whose run had a risk signal — the review reopened it, or
// it edited the checks that judge it — so the reader knows where to look first.
func printFlagged(completed []taskLine, h *loopHealth) {
	if h == nil {
		return
	}
	var lines []string
	for _, t := range completed {
		th := h.byTask[t.id]
		if th == nil || !th.shaky() {
			continue
		}
		switch {
		case th.reopens == 1:
			lines = append(lines, fmt.Sprintf("%s was reopened once by the review.", cleanDiagnosticLine(t.title)))
		case th.reopens > 1:
			lines = append(lines, fmt.Sprintf("%s was reopened %d times by the review.", cleanDiagnosticLine(t.title), th.reopens))
		default:
			lines = append(lines, fmt.Sprintf("%s changed the project checks that judge it.", cleanDiagnosticLine(t.title)))
		}
	}
	if len(lines) == 0 {
		return
	}
	ui.Note("")
	ui.Note("Worth a look")
	for _, line := range lines {
		ui.Note("  %s", line)
	}
}

// silenceDetail is what the watchdog actually observed, in the operator's words: the clock that
// fired and the silence it measured. It never claims the model was idle — only that nothing it
// recognizes was recorded.
func silenceDetail(c iterationClassification) string {
	if detail := strings.TrimPrefix(c.timeoutDetail(), " after "); detail != "" {
		return detail
	}
	return "no provider activity"
}

// attemptSubject names what an attempt ran, for its failure line: the agent's product name, or the
// program a custom work.command starts.
func attemptSubject(agent string, custom []string) string {
	if len(custom) > 0 {
		return cleanDiagnosticLine(filepath.Base(custom[0]))
	}
	if ag, ok := agents.Get(agent); ok {
		return ag.DisplayName()
	}
	return cleanDiagnosticLine(agent)
}

// attemptCause says in one line why an attempt failed: the first line of the error that ended it,
// or else the status its process exited with. The process's own output is already above it.
func attemptCause(subject string, code int, err error) string {
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			if cause := cleanDiagnosticLine(line); cause != "" {
				return cause
			}
		}
	}
	switch {
	case code >= 125 && code <= 127:
		// The container runtime's own statuses, which the main process can return too: claim neither.
		return fmt.Sprintf("the container runtime returned status %d", code)
	case code < 0:
		return subject + " ended without an exit status"
	}
	return fmt.Sprintf("%s exited with status %d", subject, code)
}

// noteTaskStop records in the task's log.md why the loop stopped working it, so whoever resumes the
// task finds the cause beside the work rather than only in a terminal that may be gone. A log that
// cannot be written only warns: the stop and its cause are on the terminal either way.
func noteTaskStop(task tasks.QueuedTask, note string) {
	current, ok, err := tasks.CurrentTask(task.Root, task.Item.ID)
	if err == nil && ok {
		err = tasks.AppendTaskLogStrict(current.Dir, note)
	}
	if err != nil {
		ui.Warn("Could not add why the loop stopped to the task's log.md: %v", err)
	}
}

// printParkedWork says why a task's private checkout cannot follow the project to its new commit, on
// the terminal and in the task's log.md, with the command that lets it when there is one. The
// commits stay private: coop never merges them over a commit it did not check.
func printParkedWork(assigned tasks.QueuedTask, title, repo string, parked *box.ParkedWork, continueCmd string) error {
	head, own := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(parked.Dir, "rev-parse", "HEAD")
	short := func(sha string) string { return sha[:min(len(sha), 12)] }
	cause := fmt.Sprintf("The project moved from %s to %s outside this task, and the task's private checkout cannot follow: %v.",
		short(parked.Base), short(head), parked.Err)
	rows := [][2]string{{"Task:", "coop tasks path " + assigned.Item.ID}, {"Checkout:", ui.SafeInline(parked.Dir)}}
	if errors.Is(parked.Err, tasks.ErrRefAuthorityMoved) {
		cause = fmt.Sprintf("The project moved from %s to %s before the task's own commit %s could be added. That commit is not in the project and stays in the private checkout. The next run moves its changes onto the project's new commit, and the agent checks them again.",
			short(parked.Base), short(head), short(own))
	} else if own != "" && own != parked.Base {
		cause += fmt.Sprintf(" Its own commit %s is not in the project and stays in the private checkout.", short(own))
		if fix := parked.Uncommit(); fix != "" && errors.Is(parked.Err, box.ErrOwnCommits) && forkspace.ValidateIndependentGit(parked.Dir) == nil {
			rows = append(rows, [2]string{"Uncommit it:", fix})
		}
	}
	rows = append(rows, [2]string{"Continue:", continueCmd})
	note := "loop set this task aside: " + cause
	for _, row := range rows[1:] {
		note += "\n" + row[0] + " " + row[1]
	}
	noteTaskStop(assigned, note)
	ui.Alert("Set aside "+title, wrappedLoopText(cause, 6), rows...)
	return ui.Reported(fmt.Errorf("task %s: %w", assigned.Item.ID, parked))
}

// printHeldByEdit says that a finished task waits for the person's own uncommitted edit of a file it
// changes, on the terminal and in the task's log.md, and what lets it go on.
func printHeldByEdit(assigned tasks.QueuedTask, title string, held *box.PersonsEdit, dir, continueCmd string) error {
	own := forkspace.GitOut(dir, "rev-parse", "HEAD")
	cause := fmt.Sprintf("The project has an uncommitted edit of %s, which this task changes too. The task's commit %s is not in the project and stays in the private checkout. Commit that edit, then continue.",
		ui.SafeInline(strconv.Quote(held.Path)), own[:min(len(own), 12)])
	noteTaskStop(assigned, fmt.Sprintf("loop set this task aside: %s\nCheckout: %s\nContinue: %s", cause, ui.SafeInline(dir), continueCmd))
	ui.Alert("Set aside "+title, wrappedLoopText(cause, 6), [2]string{"Task:", "coop tasks path " + assigned.Item.ID},
		[2]string{"Checkout:", ui.SafeInline(dir)}, [2]string{"Continue:", continueCmd})
	return ui.Reported(fmt.Errorf("task %s: %w", assigned.Item.ID, held))
}

// noteRewrittenProject says, on the terminal and in the task's log.md, that the project's new commit
// does not build on the one the task's private checkout was on, as after a reset or a rebase. The
// checkout took every difference between the two, which can be far more than one commit's work.
func noteRewrittenProject(assigned tasks.QueuedTask, from, to string) {
	ui.Note("  The project went from commit %s to %s, which does not build on it. The task's private checkout now has the project's files at %s.", from[:min(len(from), 12)], to[:min(len(to), 12)], to[:min(len(to), 12)])
	noteTaskStop(assigned, fmt.Sprintf("the project went from commit %s to %s, which does not build on it, as after a reset, an amend or a rebase. The loop brought this task's private checkout to the project's files at the new commit.", from, to))
}

// noteReplay says, on the terminal and in the task's log.md, that the task's own commit was undone
// and its changes now sit staged on the project's new commit.
func noteReplay(assigned tasks.QueuedTask, own, base string) {
	short := func(sha string) string { return sha[:min(len(sha), 12)] }
	ui.Note("  The project moved, so the changes of commit %s are now on %s. The agent checks and commits them again.", short(own), short(base))
	noteTaskStop(assigned, fmt.Sprintf("loop moved this task's changes onto the project's new commit %s. Its earlier commit %s was undone, and its changes are staged in the private checkout. Checks that passed before the move do not count.", short(base), own))
}

// printUnconfirmedCompletion says that a task has a commit nobody confirmed as finished, on the
// terminal and in the task's log.md, with where the commit is and the command that finishes the task.
func printUnconfirmedCompletion(assigned tasks.QueuedTask, title, cause, dir, commit, continueCmd string) error {
	summary := fmt.Sprintf("The task has a commit, but its completion was not confirmed. %s", cause)
	kept := fmt.Sprintf("Commit %s stays in the task's private checkout and is not in the project.", commit[:min(len(commit), 12)])
	noteTaskStop(assigned, fmt.Sprintf("loop set this task aside: %s\n%s\nCheckout: %s\nTo finish it, run %s. The agent resumes from that commit.",
		summary, kept, ui.SafeInline(dir), continueCmd))
	ui.Alert("Set aside "+title, wrappedLoopText(summary+" "+kept, 6), [2]string{"Task:", "coop tasks path " + assigned.Item.ID},
		[2]string{"Checkout:", ui.SafeInline(dir)}, [2]string{"Continue:", continueCmd})
	return ui.Reported(fmt.Errorf("task %s exited before confirming completion", assigned.Item.ID))
}

// capitalize upper-cases the first rune of a sentence fragment, so a detail can open a line.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return prose.Start(s)
}

// humanWait renders a wait the way a person says it — "14 minutes", "2 hours 15 minutes" — so a
// reset time reads as a plan rather than a duration literal.
func humanWait(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "less than a minute"
	}
	h, m := int(d/time.Hour), int((d%time.Hour)/time.Minute)
	switch {
	case h == 0:
		return ui.Count(m, "minute")
	case m == 0:
		return ui.Count(h, "hour")
	}
	return ui.Count(h, "hour") + " " + ui.Count(m, "minute")
}

// resetClock is when a usage limit lifts, in the reader's own zone — the clock time plus the zone
// name, so a person can compare it with their watch.
func resetClock(t time.Time) string {
	local := t.Local()
	zone := time.Local.String()
	if zone == "" || zone == "Local" {
		zone, _ = local.Zone()
	}
	return local.Format("15:04") + " " + zone
}

// leaveOperation is the command that ends an open Git operation and keeps the checkout's files. A
// box wrote that checkout's Git settings: unlike --abort and a mixed reset, --quit runs none of its
// filters. It is empty for a rebase, which --quit would leave on no branch, and for a path that
// cannot be shown as one line of shell. A box can delete or replace the checkout's .git, and the
// person's git would then act on another repository, so callers first check that it is the checkout's own.
func leaveOperation(dir, operation string) string {
	if !slices.Contains([]string{"merge", "cherry-pick", "revert"}, operation) || ui.SafeInline(dir) != dir {
		return ""
	}
	return ui.ShellLine(forkspace.PersonGitArgs(dir, operation, "--quit"))
}

// printUnfinishedAttempt says that a built-in agent ended its task's attempt with no commit and no
// close, on the terminal and in the task's log.md, and that the run goes on without the task.
func printUnfinishedAttempt(assigned tasks.QueuedTask, title, cause, dir, continueCmd string, stop error) error {
	summary := "The agent ended without a commit and without closing the task. " + cause
	kept := "Its unfinished work stays in the task's private checkout."
	rows := [][2]string{{"Task:", "coop tasks path " + assigned.Item.ID}, {"Checkout:", ui.SafeInline(dir)}}
	left := ""
	if open := new(forkspace.GitOperationError); errors.As(forkspace.CheckGitPublication(dir), &open) {
		kept += fmt.Sprintf(" A %s is still open there.", open.Name)
		if give := leaveOperation(dir, open.Name); give != "" && forkspace.ValidateIndependentGit(dir) == nil {
			rows = append(rows, [2]string{"Leave the " + open.Name + ":", give})
			left = "\nTo leave the " + open.Name + " and keep its files, run " + give
		}
	}
	rows = append(rows, [2]string{"Continue:", continueCmd})
	noteTaskStop(assigned, fmt.Sprintf("loop set this task aside: %s\n%s\nCheckout: %s%s\nTo finish it, run %s.",
		summary, kept, ui.SafeInline(dir), left, continueCmd))
	ui.Alert("Set aside "+title, wrappedLoopText(summary, 6)+"\n"+kept, rows...)
	return ui.Reported(fmt.Errorf("task %s ended with no commit and no close: %w", assigned.Item.ID, stop))
}
