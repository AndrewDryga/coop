package tasks

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/ui"
)

// A todo task can wait for another task: the `waits_on:` line of its task.md frontmatter names the
// task it must not start before. The folder stays in 00_todo/, so a wait is an ordering rather than
// another state, and the loop skips the task until the named one is in 99_done/. A wait nothing
// will ever meet (the named task is missing, in two queues, blocked for a person, the task itself,
// or waits for this one in turn) becomes that person's decision instead of a task skipped forever.
const waitsOnField = "waits_on"

// A todo task can also wait for a time: the `not_before:` line of its task.md frontmatter is an
// RFC 3339 time it must not start before, such as the end of a dependency's cooldown. The same
// predicate reads it, so the loop, a fork, the listing and the board skip or mark the task with no
// rule of their own. This wait ends by itself and needs no person: once the time has passed the
// line changes nothing, and nothing removes it or notes that it passed. A task may carry both
// lines, and then waits for both.
const notBeforeField = "not_before"

// needsHostField keeps a task that depends on host-only access in the ordinary lifecycle while
// making it unavailable to unattended box scheduling. The host clears it when the task can resume.
const needsHostField = "needs_host"

// notBeforeExample is a value in the one spelling not_before has, for messages that ask for one.
const notBeforeExample = "2026-12-01T14:08:00Z"

// clock is the time a not_before line is read against, and the time noteBlockedMove notes. Tests
// replace it to stand before or after one.
var clock = time.Now

// parseNotBefore reads a not_before value.
func parseNotBefore(value string) (time.Time, error) { return time.Parse(time.RFC3339, value) }

// errNotBeforeFormat refuses a not_before value that is not an RFC 3339 time.
var errNotBeforeFormat = errors.New("not_before must be an RFC 3339 time: the date, the time with seconds, and a zone, like " + notBeforeExample)

// notBeforePassed refuses a new task's not_before time that has already passed. Such a time holds
// nothing back, so it is a slip more often than a wish: a wrong year or zone. Saying how it was
// read shows which.
type notBeforePassed struct{ at time.Time }

func (e notBeforePassed) Error() string {
	return "not_before was read as " + startTime(e.at) + ", which has already passed: use a time that is still ahead, or leave it out for a task that can start now"
}

// CheckNotBefore reads a new task's not_before value as coop tasks add --not-before and
// tasks_propose both take it: an RFC 3339 time still ahead.
func CheckNotBefore(value string) (time.Time, error) {
	at, err := parseNotBefore(value)
	if err != nil {
		return time.Time{}, errNotBeforeFormat
	}
	if !clock().Before(at) {
		return at, notBeforePassed{at}
	}
	return at, nil
}

// notYet reports whether the clock is still before t's not_before time, and that time. At the time
// itself the task may start.
func (t Item) notYet() (time.Time, bool) { return t.NotBefore, clock().Before(t.NotBefore) }

type waitStatus int

const (
	waitMet     waitStatus = iota // no wait, or the task it names is done and its time has come
	waitPending                   // the named task is still todo or in progress, or its time is ahead
	waitBroken                    // nothing will meet it: a person decides
)

// queueIndex is every task of a loop's queues by id; an id found in two queues has two entries.
type queueIndex map[string][]Item

func (q queueIndex) add(item Item) { q[item.ID] = append(q[item.ID], item) }

// indexOf is the index of one queue's tasks.
func indexOf(items []Item) queueIndex {
	index := queueIndex{}
	for _, item := range items {
		index.add(item)
	}
	return index
}

// wait says whether item may start and, for a broken wait, why not, in words for its decision. Both
// of its waits must allow it. A wait for a task that nothing will meet is reported whatever the
// time, since a person has to settle it either way.
func (q queueIndex) wait(item Item) (waitStatus, string) {
	status, why := q.waitOnTask(item)
	if _, early := item.notYet(); status == waitMet && early {
		return waitPending, ""
	}
	return status, why
}

// waitOnTask is the waits_on half of wait.
func (q queueIndex) waitOnTask(item Item) (waitStatus, string) {
	on := item.WaitsOn
	if on == "" {
		return waitMet, ""
	}
	if on == item.ID {
		return waitBroken, "it names itself"
	}
	if !validWaitsOnID(on) {
		return waitBroken, waitsOnNotAnID
	}
	found := q[on]
	switch {
	case len(found) == 0:
		return waitBroken, on + " is not in the task queues this loop works"
	case len(found) > 1:
		return waitBroken, on + " is in more than one task queue"
	case found[0].State == StateDone:
		return waitMet, ""
	case found[0].State == StateBlocked:
		return waitBroken, on + " is blocked, waiting for a person's decision"
	}
	// Follow the todo tasks' own waits: a chain that comes back to this task never ends by itself.
	// A circle further on is reported by the tasks in it.
	seen := map[string]bool{item.ID: true, on: true}
	for next := found[0]; next.State == StateTodo && next.WaitsOn != ""; next = q[next.WaitsOn][0] {
		if next.WaitsOn == item.ID {
			return waitBroken, on + " waits for this task in turn"
		}
		if seen[next.WaitsOn] || len(q[next.WaitsOn]) != 1 {
			break
		}
		seen[next.WaitsOn] = true
	}
	return waitPending, ""
}

// waiting reports whether the loop must skip item for now.
func (q queueIndex) waiting(item Item) bool {
	if item.NeedsHost != "" {
		return true
	}
	status, _ := q.wait(item)
	return status != waitMet
}

// notYetDue reports whether only its not_before time holds a todo task back: the time is still
// ahead, and the task its waits_on names, if any, is done. Such a wait ends by itself and nobody
// has to act for it, so a loop that leaves the task has left no work behind.
func (q queueIndex) notYetDue(item Item) bool {
	if item.NeedsHost != "" {
		return false
	}
	status, _ := q.waitOnTask(item)
	_, early := item.notYet()
	return item.State == StateTodo && status == waitMet && early
}

// waitNotes are the markers the listing and the board put on a task the loop skips for now: the
// task it waits for, and when it can start. The time holds back only a todo task, so a task that is
// in progress or blocked gets no start time, whatever its not_before line says.
func (q queueIndex) waitNotes(item Item) []string {
	var notes []string
	if item.NeedsHost != "" {
		notes = append(notes, "Waiting for host session: "+item.NeedsHost)
	}
	if status, _ := q.waitOnTask(item); status != waitMet {
		notes = append(notes, "Waits for "+item.WaitsOn)
	}
	if at, early := item.notYet(); early && item.State == StateTodo {
		notes = append(notes, "Waits until "+startTime(at))
	}
	return notes
}

// startTime is a not_before time as the listing, the board and a refused claim say it.
func startTime(at time.Time) string { return ui.DayAndTime(clock(), at) }

// WaitsForAnotherTask reports whether task went back to 00_todo/ to wait (tasks_wait). Handing a task
// back is progress, not a stalled attempt: the loop takes other work next. A queue it cannot read is
// an error, not "no wait": the box can write the queue, so it must not be able to hide a wait. It
// reads the whole queue, not only the task's folders, so anything unreadable the box left fails it.
func WaitsForAnotherTask(task QueuedTask) (bool, error) {
	items, err := ReadTaskTree(task.Root)
	if err != nil {
		return false, fmt.Errorf("read task %s after its attempt: %w", task.Item.ID, err)
	}
	for _, current := range items {
		if current.ID == task.Item.ID {
			return current.State == StateTodo && current.WaitsOn != "", nil
		}
	}
	return false, nil
}

// RestoreRejectedWait returns a task whose wait the loop refused to in progress, with its work and
// the resume step its worker left, such as applying a patch saved in tmp/. The caller holds the
// iteration lease until the restoration and completion-window audit finish.
func RestoreRejectedWait(task QueuedTask, reason string) error {
	current, ok, err := CurrentTask(task.Root, task.Item.ID)
	if err != nil {
		return err
	}
	if !ok || current.State != StateTodo || current.WaitsOn == "" {
		return fmt.Errorf("restore task %s: its waiting folder is no longer present", task.Item.ID)
	}
	if err := MoveTaskDir(task.Root, current, StateInProgress); err != nil {
		return err
	}
	dir := filepath.Join(task.Root, StateInProgress, current.ID)
	guidance := "finish this task, or use tasks_block if it must not land before " + current.WaitsOn
	next := resumeStep(dir, guidance)
	if next == waitResumeFallback(current.WaitsOn) { // the wait's own step, not the worker's
		next = guidance
	}
	return errors.Join(
		setTaskWaitsOn(dir, ""),
		AppendTaskLogStrict(dir, "wait for "+current.WaitsOn+" rejected: "+reason),
		NormalizeTaskState(current.ID, dir, "in progress — wait rejected", next,
			"the wait was rejected; committed work is preserved", "request a wait before committing; never add a second Coop-Task binding"),
	)
}

// TasksNotYetDue lists the todo tasks in hosts, a loop's queues, that only their not_before time
// holds back (queueIndex.notYetDue), in the order the queues list them. The loop's closing verdict
// and exit status leave them out of the work left to finish. A task that also waits for an
// unfinished task is not listed: that wait keeps its own rule.
func TasksNotYetDue(hosts []string) ([]Item, error) {
	todo, index, err := todoTasks(hosts)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(todo, func(item Item) bool { return !index.notYetDue(item) }), nil
}

// todoTasks reads roots' queues: their todo tasks in the order the queues list them, and the index
// of every task in them, which a wait is read against.
func todoTasks(roots []string) ([]Item, queueIndex, error) {
	index := queueIndex{}
	var todo []Item
	for _, root := range roots {
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range items {
			index.add(item)
			if item.State == StateTodo {
				todo = append(todo, item)
			}
		}
	}
	return todo, index, nil
}

func readQueueIndex(hosts []string) (queueIndex, []QueuedTask, error) {
	index := queueIndex{}
	var waits []QueuedTask
	for _, root := range hosts {
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range items {
			index.add(item)
			if item.State == StateTodo && item.WaitsOn != "" {
				waits = append(waits, QueuedTask{Root: root, Item: item})
			}
		}
	}
	return index, waits, nil
}

// WaitForTask is tasks_wait for the in-progress task a loop iteration holds: it records the wait,
// says why in log.md and state.md, and returns the folder to 00_todo/. A refusal changes nothing. A
// wait for a task that is blocked for a person is recorded, and the loop's next SettleTaskWaits
// hands it to that person too.
func WaitForTask(hosts []string, task QueuedTask, on, reason string) error {
	if task.Item.State != StateInProgress {
		return fmt.Errorf("%s is %s; only the task you are working can wait", task.Item.ID, StateLabel(task.Item.State))
	}
	if on == task.Item.ID {
		return errors.New("a task cannot wait for itself")
	}
	index, _, err := readQueueIndex(hosts)
	if err != nil {
		return err
	}
	found := index[on]
	if len(found) == 0 {
		return fmt.Errorf("no task %s is in this loop's queues: check its id with tasks_list, or file that work first with tasks_propose", on)
	}
	waiting := task.Item
	waiting.WaitsOn = on
	// Only the waits_on rule: this task is already being worked, whatever its not_before says.
	switch status, why := index.waitOnTask(waiting); {
	case status == waitMet:
		return fmt.Errorf("%s is already done, so there is nothing to wait for: continue this task", on)
	case status == waitBroken && (len(found) != 1 || found[0].State != StateBlocked):
		return fmt.Errorf("%s cannot wait for %s: %s", task.Item.ID, on, why)
	}
	metadata, err := snapshotTaskMetadata(task.Item.Dir, "task.md", "log.md", "state.md")
	if err != nil {
		return err
	}
	if err := MoveTaskDir(task.Root, task.Item, StateTodo); err != nil {
		return err
	}
	dir := filepath.Join(task.Root, StateTodo, task.Item.ID)
	err = setTaskWaitsOn(dir, on)
	if err == nil {
		err = errors.Join(
			AppendTaskLogStrict(dir, "waits for "+on+" before it can go on: "+strings.Join(strings.Fields(reason), " ")),
			NormalizeTaskState(task.Item.ID, dir, "waiting — must not start before "+on+" is done",
				resumeStep(dir, waitResumeFallback(on)), "—", "—"),
		)
	}
	if err != nil {
		moved := task.Item
		moved.State, moved.Dir = StateTodo, dir
		return errors.Join(err, restoreTaskMetadata(dir, metadata), renameTaskDir(task.Root, moved, StateInProgress))
	}
	return nil
}

// setToWaitFor and setToStartWithout open the log.md notes SetWaitsOn writes (coopLogNotes).
const (
	setToWaitFor      = "Set to wait for "
	setToStartWithout = "Set to start without waiting for "
)

// errWaitsOnID refuses a waits_on value that is not a task id.
var errWaitsOnID = errors.New("waits_on must be a task id: letters, digits and - _ . only")

// validWaitsOnID reports whether on can be a waits_on value. It is written into task.md's
// frontmatter as it is, so it is held to what a task folder made by coop is named: no separator,
// space or control character can leave the line or name a path.
func validWaitsOnID(on string) bool {
	if on == "" || on == "." || on == ".." || len(on) > TaskLineLimit {
		return false
	}
	for _, r := range on {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_.", r) {
			return false
		}
	}
	return true
}

// checkWaitsOn says why item must not wait for on in the queues q holds, or nil. It is the loop's
// own reading of a wait (waitOnTask), so a wait it accepts is one the loop can meet: on is one
// task, not done, and does not wait for item in turn. A wait for a blocked task is accepted, as
// tasks_wait accepts one: the loop then hands the waiting task to the person too.
func (q queueIndex) checkWaitsOn(item Item, on string) error {
	if !validWaitsOnID(on) {
		return errWaitsOnID
	}
	if on == item.ID {
		return errors.New("a task cannot wait for itself")
	}
	found := q[on]
	switch {
	case len(found) == 0:
		return fmt.Errorf("no task %s is in the queue", on)
	case len(found) == 1 && found[0].State == StateDone:
		return fmt.Errorf("%s is already done, so there is nothing to wait for", on)
	}
	waiting := item
	waiting.WaitsOn = on
	if status, why := q.waitOnTask(waiting); status == waitBroken && (len(found) != 1 || found[0].State != StateBlocked) {
		return fmt.Errorf("%s cannot wait for %s: %s", cmp.Or(item.ID, "the task"), on, why)
	}
	return nil
}

// CheckNewWaitsOn checks a new task's waits_on value against hosts, the queues it is filed into, as
// tasks_propose takes it. No task can wait for a task that does not exist yet, so it closes no circle.
func CheckNewWaitsOn(hosts []string, on string) error {
	index, _, err := readQueueIndex(hosts)
	if err != nil {
		return err
	}
	return index.checkWaitsOn(Item{}, on)
}

// SetWaitsOn orders the queue: it makes item, a todo task in one of hosts, wait for the task on
// names, or with on == "" no longer wait (a blocked task too, whose wait could not be met), and
// bumps its updated: line. by names who did it in the log.md note. It reports whether task.md
// changed. A refusal or a failed write changes nothing: task.md and log.md are put back as they
// were. The caller keeps other writers off the task: a box's tool leases it, as for any write.
func SetWaitsOn(hosts []string, item Item, on, by string) (bool, error) {
	note, err := waitsOnChange(hosts, item, on, by)
	if note == "" || err != nil {
		return false, err
	}
	return true, writeWaitsOn(item.Dir, on, note)
}

// writeWaitsOn writes the waits_on and updated: lines of dir's task.md and the log.md note, or on
// a failure puts both files back as they were.
func writeWaitsOn(dir, on, note string) error {
	metadata, err := snapshotTaskMetadata(dir, "task.md", "log.md")
	if err != nil {
		return err
	}
	err = setTaskFrontmatter(dir, [2]string{waitsOnField, on}, [2]string{"updated", clock().Format(time.RFC3339)})
	if err == nil {
		err = AppendTaskLogStrict(dir, note)
	}
	if err != nil {
		return errors.Join(err, restoreTaskMetadata(dir, metadata))
	}
	return nil
}

// waitsOnChange checks SetWaitsOn's change and returns its log.md note, or "" when the task already
// waits as asked. It writes nothing, so coop tasks edit can fold the line into its one write.
func waitsOnChange(hosts []string, item Item, on, by string) (string, error) {
	if item.State != StateTodo && (on != "" || item.State != StateBlocked) {
		return "", fmt.Errorf("%s is %s: only a todo task can be set to wait", item.ID, StateLabel(item.State))
	}
	if on == item.WaitsOn {
		return "", nil
	}
	if on == "" {
		return setToStartWithout + item.WaitsOn + ", by " + by, nil
	}
	index, _, err := readQueueIndex(hosts)
	if err != nil {
		return "", err
	}
	if err := index.checkWaitsOn(item, on); err != nil {
		return "", err
	}
	return setToWaitFor + on + " by " + by, nil
}

// SettledWait is one wait SettleTaskWaits ended. Reason is empty when the named task finished and
// the task is ordinary work again; otherwise it says why the task was blocked for a person.
type SettledWait struct {
	Task    QueuedTask
	WaitsOn string
	Reason  string
}

// SettleTaskWaits runs on the host before the loop picks a task. A todo task whose named task is done
// drops its wait; one whose wait can never be met is blocked with a decision.md that says why. A task
// someone else holds or claims is left for a later pass. Blocking a task breaks the wait of a task
// that waits for it, so passes repeat until one blocks nothing.
func SettleTaskWaits(hosts []string, owner TaskLeaseOwner) ([]SettledWait, error) {
	var settled []SettledWait
	for blocked := true; blocked; {
		blocked = false
		index, waits, err := readQueueIndex(hosts)
		if err != nil {
			return settled, err
		}
		for _, task := range waits {
			status, why := index.wait(task.Item)
			if status == waitPending {
				continue
			}
			done, reason, err := settleWait(task, status, why, owner)
			if err != nil {
				return settled, err
			}
			if !done {
				continue
			}
			blocked = blocked || status != waitMet
			settled = append(settled, SettledWait{Task: task, WaitsOn: task.Item.WaitsOn, Reason: reason})
		}
	}
	return settled, nil
}

// settleWaitBeforeWrite lets a test act in the window between settlement's checks and its write.
var settleWaitBeforeWrite func(QueuedTask)

// settleWait settles one waiting task while holding its owner lock, the lock a claim takes to record
// itself before it moves the task. A task claimed first, or moved or changed since the queue was read,
// is left for a later pass; a claim that comes later waits until this settlement is written, so the
// task never moves under it. done reports whether the task was settled, and reason why it was blocked.
func settleWait(task QueuedTask, status waitStatus, why string, owner TaskLeaseOwner) (done bool, reason string, err error) {
	ownerLock, err := lockTaskOwner(task.Root, task.Item.ID)
	if err != nil {
		return false, "", err
	}
	defer ownerLock.Close()
	if _, owned, err := ownerLock.Read(); err != nil || owned {
		return false, "", err
	}
	current, exists, err := CurrentTask(task.Root, task.Item.ID)
	if err != nil {
		return false, "", err
	}
	if !exists || current.State != StateTodo || filepath.Clean(current.Dir) != filepath.Clean(task.Item.Dir) || current.WaitsOn != task.Item.WaitsOn {
		return false, "", nil
	}
	lease, _, err := TryTaskLease(task.Root, task.Item, owner)
	if errors.Is(err, errLeaseCandidateGone) || err == nil && lease == nil {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if settleWaitBeforeWrite != nil {
		settleWaitBeforeWrite(task)
	}
	if status == waitMet {
		why, err = "", releaseWait(task.Item)
	} else {
		err = parkBrokenWait(task, why)
	}
	if err = errors.Join(err, lease.Release()); err != nil {
		return false, "", err
	}
	return true, why, nil
}

// releaseWait makes a waiting task ordinary work again and keeps the worker's resume step.
func releaseWait(item Item) error {
	if err := setTaskWaitsOn(item.Dir, ""); err != nil {
		return err
	}
	return errors.Join(AppendTaskLogStrict(item.Dir, item.WaitsOn+" is done, so this task no longer waits for it"),
		NormalizeTaskState(item.ID, item.Dir, "ready — "+item.WaitsOn+", the task it waited for, is done",
			resumeStep(item.Dir, "continue this task"), "—", "—"))
}

// waitResumeFallback is the Next action a wait writes for a worker that left none.
func waitResumeFallback(on string) string { return "continue this task once " + on + " is done" }

// resumeStep is the Next action the worker left in state.md, or fallback when it left none.
func resumeStep(dir, fallback string) string {
	state, err := ReadTaskState(dir)
	if next := strings.TrimSpace(state.NextAction); err == nil && next != "" && next != "none" && next != "—" && !strings.HasPrefix(next, "<") {
		return next
	}
	return fallback
}

// waitsOnNotAnID is why a wait is broken when its waits_on line could not name a task.
const waitsOnNotAnID = "its waits_on line is not a task id"

// parkBrokenWait blocks a waiting todo task for a person. Its waits_on line stays, so a task sent
// back without a change waits again; the decision says how to settle or drop the wait.
func parkBrokenWait(task QueuedTask, why string) error {
	id, on := task.Item.ID, task.Item.WaitsOn
	dropWait := "Drop the wait: run coop tasks edit " + ui.SafeInline(id) + " --no-waits-on, then send it back to be worked now."
	note := "it waits for " + on + ", but " + why
	status := "its wait for " + on + " cannot be met"
	decision := Decision{
		Question: "This task waits for " + on + ", which will not finish on its own. What should it do?",
		Why: "The task must not start before " + on + " is done, but " + why +
			". The loop skips a waiting task, so without a change nobody would ever work it.",
		Options: []string{
			"Keep the wait: settle " + on + " first (answer its decision, or add it to the queue), then send this task back.",
			dropWait,
		},
		Recommendation: "A. Keep the wait when the order still matters, so this task does not land before the work it depends on.",
	}
	if !validWaitsOnID(on) {
		// A box can write the waits_on line, so what co:op writes for the person never repeats its text.
		note, status = waitsOnNotAnID, waitsOnNotAnID
		decision = Decision{
			Question: "This task's waits_on line is not a task id, so nothing will end its wait. What should it do?",
			Why: "A waits_on line names one task by its id: letters, digits and - _ . only. This one holds something else" +
				". The loop skips a waiting task, so without a change nobody would ever work it.",
			Options: []string{
				"Keep the wait: run coop tasks edit " + ui.SafeInline(id) + " --waits-on <task-id> with the task it must wait for, then send it back.",
				dropWait,
			},
			Recommendation: "B. Drop the wait unless you know which task this one must not start before.",
		}
	}
	metadata, err := snapshotTaskMetadata(task.Item.Dir, "decision.md", "log.md", "state.md")
	if err != nil {
		return err
	}
	if err := MoveTaskDir(task.Root, task.Item, StateBlocked); err != nil {
		return err
	}
	dir := filepath.Join(task.Root, StateBlocked, id)
	err = ReplaceDecision(dir, id, task.Item.Title, decision)
	if err == nil {
		err = errors.Join(AppendTaskLogStrict(dir, "blocked: "+note),
			NormalizeTaskState(id, dir, "blocked — "+status, "resolve decision.md, then send this task back", "—", "—"))
	}
	if err != nil {
		moved := task.Item
		moved.State, moved.Dir = StateBlocked, dir
		return errors.Join(err, restoreTaskMetadata(dir, metadata), renameTaskDir(task.Root, moved, StateTodo))
	}
	return nil
}

// setTaskWaitsOn writes (on != "") or removes (on == "") the waits_on line of dir's task.md, adding
// a frontmatter block when the file has none. Every other line is kept as it was.
func setTaskWaitsOn(dir, on string) error {
	return setTaskFrontmatter(dir, [2]string{waitsOnField, on})
}

// setTaskFrontmatter writes (or with an empty value removes) each key's line of dir's task.md
// frontmatter, as setTaskWaitsOn does one.
func setTaskFrontmatter(dir string, fields ...[2]string) error {
	root, err := OpenTaskMetadataRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := ReadTaskMetadataFile(root, "task.md")
	if err != nil {
		return err
	}
	updated := string(data)
	for _, field := range fields {
		updated = withFrontmatterField(updated, field[0], field[1])
	}
	if updated == string(data) {
		return nil
	}
	return AtomicWriteTaskFile(root, "task.md", []byte(updated))
}

// setTaskNeedsHost writes or removes the one-line host handoff reason, preserving every other
// frontmatter and body line. Host tooling uses the empty value to resume a task; boxes cannot clear
// the marker through tasks_update_state.
func setTaskNeedsHost(dir, reason string) error {
	root, err := OpenTaskMetadataRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return setTaskNeedsHostRoot(root, reason)
}

func setTaskNeedsHostRoot(root *os.Root, reason string) error {
	data, err := ReadTaskMetadataFile(root, "task.md")
	if err != nil {
		return err
	}
	value := ""
	if reason != "" {
		value = strconv.Quote(reason)
	}
	updated := withFrontmatterField(string(data), needsHostField, value)
	if updated == string(data) {
		return nil
	}
	return AtomicWriteTaskFile(root, "task.md", []byte(updated))
}

func withFrontmatterField(content, key, value string) string {
	all := strings.Split(content, "\n")
	start, end, ok := frontmatterFences(all)
	if !ok {
		if value == "" {
			return content
		}
		header := "---\n" + key + ": " + value + "\n---\n\n"
		if text, marked := strings.CutPrefix(content, utf8BOM); marked {
			return utf8BOM + header + text
		}
		return header + content
	}
	out := append([]string{}, all[:start+1]...)
	written := false
	for _, line := range all[start+1 : end] {
		if k, _, found := strings.Cut(strings.TrimSpace(line), ":"); found && strings.TrimSpace(k) == key {
			if value != "" && !written {
				out, written = append(out, key+": "+value), true
			}
			continue
		}
		out = append(out, line)
	}
	if value != "" && !written {
		out = append(out, key+": "+value)
	}
	return strings.Join(append(out, all[end:]...), "\n")
}
