package tasks

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The fixtures' start time, as task.md writes it and as Coop says it. The tests' clock reads in a
// fixed zone, so the words do not depend on the machine that runs them.
const (
	notBeforeLine  = "not_before: 2026-12-01T14:08:00Z"
	notBeforeWords = "Tue Dec 1 at 08:08 CST"
)

var notBeforeAt = time.Date(2026, 12, 1, 14, 8, 0, 0, time.UTC)

// clockAt sets the time a not_before line is read against, for the rest of the test.
func clockAt(t *testing.T, at time.Time) {
	t.Helper()
	previous := clock
	clock = func() time.Time { return at.In(time.FixedZone("CST", -6*60*60)) }
	t.Cleanup(func() { clock = previous })
}

// A not_before time holds a task back until the clock reaches it, then is met for good. A value
// that is not an RFC 3339 time holds nothing back. With a waits_on line too, both must be met, and a
// wait for a task nothing will finish is broken whatever the time.
func TestNotBeforeHoldsATaskUntilItsTime(t *testing.T) {
	root := t.TempDir()
	for id, front := range map[string]string{
		"later":  notBeforeLine,
		"offset": `not_before: "2026-12-01T08:08:00-06:00"`, // the same moment, quoted, in another zone
		"typo":   "not_before: next tuesday",
		"dated":  "not_before: 2026-12-01",
		"both":   "waits_on: first\n" + notBeforeLine,
		"lost":   "waits_on: gone\n" + notBeforeLine,
		"first":  "title: First",
	} {
		writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "---\n"+front+"\n---\n# "+id+"\n")
	}
	read := func() (queueIndex, map[string]Item) {
		items := mustReadTaskTree(t, root)
		byID := map[string]Item{}
		for _, item := range items {
			byID[item.ID] = item
		}
		return indexOf(items), byID
	}
	index, byID := read()
	for id, want := range map[string]time.Time{"later": notBeforeAt, "offset": notBeforeAt, "both": notBeforeAt, "typo": {}, "dated": {}, "first": {}} {
		if got := byID[id].NotBefore; !got.Equal(want) {
			t.Errorf("%s: NotBefore = %s, want %s", id, got, want)
		}
	}
	check := func(when string, at time.Time, want map[string]waitStatus) {
		t.Helper()
		clockAt(t, at)
		for id, status := range want {
			if got, _ := index.wait(byID[id]); got != status {
				t.Errorf("%s the time, %s: wait = %d, want %d", when, id, got, status)
			}
			if got := index.waiting(byID[id]); got != (status != waitMet) {
				t.Errorf("%s the time, %s: waiting = %v", when, id, got)
			}
		}
	}
	check("a second before", notBeforeAt.Add(-time.Second), map[string]waitStatus{
		"later": waitPending, "offset": waitPending, "typo": waitMet, "dated": waitMet, "both": waitPending, "lost": waitBroken, "first": waitMet,
	})
	check("at", notBeforeAt, map[string]waitStatus{
		"later": waitMet, "offset": waitMet, "typo": waitMet, "dated": waitMet, "both": waitPending, "lost": waitBroken,
	})
	check("after", notBeforeAt.Add(24*time.Hour), map[string]waitStatus{"later": waitMet, "both": waitPending, "lost": waitBroken})

	// The task it names is done: now only the time holds it.
	if err := MoveTaskDir(root, byID["first"], StateDone); err != nil {
		t.Fatal(err)
	}
	index, byID = read()
	check("before", notBeforeAt.Add(-time.Hour), map[string]waitStatus{"both": waitPending})
	check("after", notBeforeAt.Add(time.Hour), map[string]waitStatus{"both": waitMet})
}

// The loop and a fork take no task before its time, and take it once the time has come. Nothing
// changes the task while it waits or afterwards: the line stays, and no note is written.
func TestTheLoopAndForksSkipATaskBeforeItsTime(t *testing.T) {
	root := t.TempDir()
	// The task that is not due sorts first, so only its time keeps the loop from taking it.
	const early = "---\ntitle: Early\n" + notBeforeLine + "\n---\n# Early\n- [ ] wait\n"
	writeTaskFile(t, filepath.Join(root, StateTodo, "alpha-early", "task.md"), early)
	writeTaskFile(t, filepath.Join(root, StateTodo, "zeta-ready", "task.md"), "# Ready\n- [ ] work\n")
	clockAt(t, notBeforeAt.Add(-time.Hour))

	if _, unowned, _, err := forkAssignmentCandidates([]string{root}, forkspace.Identity{}); err != nil || len(unowned) != 1 || unowned[0].Item.ID != "zeta-ready" {
		t.Fatalf("fork candidates before the time = %+v, %v; want only zeta-ready", unowned, err)
	}
	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "zeta-ready" {
		t.Fatalf("assignment before the time = %+v, %v; want zeta-ready", assignment, err)
	}
	// While another controller holds work, the queue is not drained: the run must not sign off.
	held, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || held.Outcome != AssignmentUnavailable || held.Busy.Busy != 1 || held.Busy.Waiting != 1 || held.Busy.NotYet != 1 {
		t.Fatalf("assignment beside held work = %+v, %v; want unavailable with one busy and one not yet due", held, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, assignment.Task.Item, StateDone); err != nil {
		t.Fatal(err)
	}

	// Only the task that is not due is left. Nobody holds it and its wait ends by itself, so the
	// queue is drained for this run, and the summary says when the task can start.
	if settled, err := SettleTaskWaits([]string{root}, testLeaseOwner()); err != nil || len(settled) != 0 {
		t.Fatalf("settle = %+v, %v; a not_before wait is nothing to settle", settled, err)
	}
	drained, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || drained.Outcome != AssignmentDrained || drained.Lease != nil ||
		drained.Busy.Waiting != 1 || drained.Busy.NotYet != 1 || !drained.Busy.NextStart.Equal(notBeforeAt) {
		t.Fatalf("assignment with only a task that is not due = %+v, %v; want drained, next start %s", drained, err, notBeforeAt)
	}
	waiting, ok := mustCurrentTask(t, root, "alpha-early")
	if !ok || waiting.State != StateTodo || readWaitFile(t, filepath.Join(waiting.Dir, "task.md")) != early || pathExists(filepath.Join(waiting.Dir, "log.md")) {
		t.Fatalf("the waiting task was changed: %+v", waiting)
	}

	clockAt(t, notBeforeAt)
	if _, unowned, _, err := forkAssignmentCandidates([]string{root}, forkspace.Identity{}); err != nil || len(unowned) != 1 || unowned[0].Item.ID != "alpha-early" {
		t.Fatalf("fork candidates at the time = %+v, %v; want alpha-early", unowned, err)
	}
	due, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || due.Outcome != assignmentReady || due.Task.Item.ID != "alpha-early" {
		t.Fatalf("assignment at the time = %+v, %v; want alpha-early", due, err)
	}
	defer due.Lease.Release()
	if body := readWaitFile(t, filepath.Join(due.Task.Item.Dir, "task.md")); body != early {
		t.Fatalf("starting the task changed its file:\n%s", body)
	}
	if log := taskLogOf(t, root, "alpha-early"); log != taskLogNote(transitionNote(StateTodo, StateInProgress)) {
		t.Fatalf("expected only the claim at the due time, got %q", log)
	}
}

// A task with both waits keeps its waits_on line until both are met: settling it sooner would write
// "ready" into a task that still cannot start. Settling removes the waits_on line only, never the
// not_before one.
func TestSettleLeavesATaskWithBothWaitsUntilItsTime(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "both", "task.md"), "---\nid: both\nwaits_on: first\n"+notBeforeLine+"\n---\n\n# Both\n- [ ] work\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "first", "task.md"), "# First\n- [x] done\n")
	clockAt(t, notBeforeAt.Add(-time.Hour))
	if settled, err := SettleTaskWaits([]string{root}, testLeaseOwner()); err != nil || len(settled) != 0 {
		t.Fatalf("settle before the time = %+v, %v", settled, err)
	}
	if task, _ := mustCurrentTask(t, root, "both"); task.State != StateTodo || task.WaitsOn != "first" || pathExists(filepath.Join(task.Dir, "log.md")) {
		t.Fatalf("task before the time = %+v", task)
	}
	clockAt(t, notBeforeAt)
	settled, err := SettleTaskWaits([]string{root}, testLeaseOwner())
	if err != nil || len(settled) != 1 || settled[0].Task.Item.ID != "both" || settled[0].Reason != "" {
		t.Fatalf("settle at the time = %+v, %v", settled, err)
	}
	task, _ := mustCurrentTask(t, root, "both")
	if body := readWaitFile(t, filepath.Join(task.Dir, "task.md")); task.State != StateTodo || task.WaitsOn != "" || !task.NotBefore.Equal(notBeforeAt) ||
		body != "---\nid: both\n"+notBeforeLine+"\n---\n\n# Both\n- [ ] work\n" {
		t.Fatalf("task at the time = %+v\n%s", task, body)
	}
}

// Two tasks wait only for their time, and a third waits for one of them: the summary counts all
// three as waiting and names the earlier start. A task that waits for work nobody holds back by a
// time is not one of them, so that queue is not drained.
func TestLoopSummaryNamesTheEarliestStart(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "a", "task.md"), "---\nnot_before: 2026-12-12T14:24:00Z\n---\n# A\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "b", "task.md"), "---\n"+notBeforeLine+"\n---\n# B\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "c", "task.md"), "---\nwaits_on: b\n---\n# C\n")
	clockAt(t, notBeforeAt.Add(-time.Hour))
	got, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || got.Outcome != AssignmentDrained || got.Busy.Waiting != 3 || got.Busy.NotYet != 2 || !got.Busy.NextStart.Equal(notBeforeAt) {
		t.Fatalf("assignment = %+v, %v; want drained, three waiting, two for their time, next start %s", got, err, notBeforeAt)
	}
	// Once both times have passed, nothing here waits for a time: b is taken as ordinary work.
	clockAt(t, notBeforeAt.Add(30*24*time.Hour))
	got, err = AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || got.Outcome != assignmentReady || got.Task.Item.ID != "a" {
		t.Fatalf("assignment after both times = %+v, %v; want a", got, err)
	}
	defer got.Lease.Release()
}

// coop tasks claim and the box's tasks_claim both refuse a todo task before its time, in plain
// words that name the time, and --force does not get past it. At its time the task is claimed like
// any other. A task already in progress has started, so its claim still works.
func TestClaimsRefuseATaskBeforeItsTime(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "later", "task.md"), "---\ntitle: Update the parser\n"+notBeforeLine+"\n---\n# Update the parser\n- [ ] bump\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "started", "task.md"), "---\n"+notBeforeLine+"\n---\n# Started\n- [ ] go on\n")
	clockAt(t, notBeforeAt.Add(-time.Minute))

	want := "\n✗ Update the parser cannot start yet\n\n" +
		"      It can start " + notBeforeWords + ", the not_before time in its task.md.\n" +
		"      To start it sooner, change or delete that line.\n"
	for _, opts := range []claimOptions{{}, {force: true}, {actor: selfActor(t, "codex")}} {
		code, err := tasksFolderMoveWith(root, []string{"later"}, StateInProgress, "claim", opts)
		if code != 1 || err == nil || refusal(t, err).Render(ui.Palette{}) != want {
			t.Fatalf("claim %+v before the time = %d, %v; want exit 1 and\n%s", opts, code, err, want)
		}
	}
	item, _ := mustCurrentTask(t, root, "later")
	_, err := ClaimSessionTask(root, item, selfActor(t, "claude"))
	const boxWant = "later cannot start before " + notBeforeWords + ", the not_before time in its task.md; work another task, and leave that line for a person to change"
	if err == nil || err.Error() != boxWant {
		t.Fatalf("session claim before the time = %v\nwant %s", err, boxWant)
	}
	// A lease covers work in progress, and a todo task is sent where claim sends it.
	if code, err := holdTaskLease(t.Context(), root, leaseRequest{id: "later"}, time.Millisecond); code != 1 || err == nil || refusal(t, err).Render(ui.Palette{}) != want {
		t.Fatalf("lease before the time = %d, %v; want the refusal claim gives", code, err)
	}
	if current, _ := mustCurrentTask(t, root, "later"); current.State != StateTodo {
		t.Fatalf("a refused claim moved the task to %s", current.State)
	}
	if _, owned := taskOwned(t, root, "later"); owned {
		t.Fatal("a refused claim left a claim on the task")
	}
	if code, err := tasksFolderMoveWith(root, []string{"started"}, StateInProgress, "claim", claimOptions{}); code != 0 || err != nil {
		t.Fatalf("claim of a task already in progress = %d, %v", code, err)
	}

	clockAt(t, notBeforeAt)
	if _, err := ClaimSessionTask(root, item, selfActor(t, "claude")); err != nil {
		t.Fatalf("session claim at the time: %v", err)
	}
	if current, _ := mustCurrentTask(t, root, "later"); current.State != StateInProgress {
		t.Fatalf("task claimed at its time is %s", current.State)
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "due", "task.md"), "---\n"+notBeforeLine+"\n---\n# Due\n- [ ] bump\n")
	if code, err := tasksFolderMoveWith(root, []string{"due"}, StateInProgress, "claim", claimOptions{}); code != 0 || err != nil {
		t.Fatalf("claim at the time = %d, %v", code, err)
	}
}

// coop tasks and the board mark a task that waits for its time with when it can start, and a task
// with both waits with both. Both list them last, as the loop skips them. After the time the
// marker is gone, and so is its place at the end.
func TestTheListingAndTheBoardSayWhenATaskCanStart(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "shop")
	root := filepath.Join(repo, TasksRoot)
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-alpha", "task.md"), "---\ntitle: Alpha\n"+notBeforeLine+"\n---\n# Alpha\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-bravo", "task.md"), "---\ntitle: Bravo\n---\n# Bravo\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-03-charlie", "task.md"), "---\ntitle: Charlie\nwaits_on: 2026-01-02-bravo\n"+notBeforeLine+"\n---\n# Charlie\n")
	listing := func() string { return captureStdout(t, func() { _, _ = tasksFolderList(root, false) }) }
	upNext := func() []string {
		var rows []string
		for _, line := range strings.Split(captureStdout(t, func() { _, _ = TasksWatch(Host{}, repo, []string{root}) }), "\n") {
			if strings.HasPrefix(line, "  ○ ") {
				rows = append(rows, line)
			}
		}
		return rows
	}

	clockAt(t, notBeforeAt.Add(-48*time.Hour))
	want := "Tasks\n\nTODO · 3\n" +
		"  Bravo\n    2026-01-02-bravo\n" +
		"  Alpha\n    Waits until " + notBeforeWords + "\n    2026-01-01-alpha\n" +
		"  Charlie\n    Waits for 2026-01-02-bravo · Waits until " + notBeforeWords + "\n    2026-01-03-charlie\n"
	if got := listing(); got != want {
		t.Errorf("listing before the time:\n%s\nwant:\n%s", got, want)
	}
	if got, want := upNext(), []string{
		"  ○ Bravo",
		"  ○ Alpha · Waits until " + notBeforeWords,
		"  ○ Charlie · Waits for 2026-01-02-bravo · Waits until " + notBeforeWords,
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("Up next before the time = %q\nwant %q", got, want)
	}

	// Another year reads with its year.
	clockAt(t, notBeforeAt.AddDate(-1, 0, 0))
	if got := listing(); !strings.Contains(got, "    Waits until Tue Dec 1, 2026 at 08:08 CST\n") {
		t.Errorf("listing a year before the time:\n%s", got)
	}

	clockAt(t, notBeforeAt.Add(time.Minute))
	want = "Tasks\n\nTODO · 3\n" +
		"  Alpha\n    2026-01-01-alpha\n" +
		"  Bravo\n    2026-01-02-bravo\n" +
		"  Charlie\n    Waits for 2026-01-02-bravo\n    2026-01-03-charlie\n"
	if got := listing(); got != want {
		t.Errorf("listing after the time:\n%s\nwant:\n%s", got, want)
	}
	if got, want := upNext(), []string{"  ○ Alpha", "  ○ Bravo", "  ○ Charlie · Waits for 2026-01-02-bravo"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Up next after the time = %q\nwant %q", got, want)
	}
}

// The time holds back only a todo task. A task in progress has started and a blocked one waits for a
// person, so neither is marked with a start time, whatever its not_before line says.
func TestOnlyATodoTaskIsMarkedWithItsStartTime(t *testing.T) {
	root := t.TempDir()
	for state, id := range map[string]string{StateTodo: "later", StateInProgress: "started", StateBlocked: "parked"} {
		writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "---\ntitle: "+id+"\n"+notBeforeLine+"\n---\n# "+id+"\n")
	}
	clockAt(t, notBeforeAt.Add(-time.Hour))
	items := mustReadTaskTree(t, root)
	index := indexOf(items)
	for _, item := range items {
		want := ""
		if item.State == StateTodo {
			want = "Waits until " + notBeforeWords
		}
		if got := strings.Join(index.waitNotes(item), " · "); got != want {
			t.Errorf("%s task %s: marker %q, want %q", item.State, item.ID, got, want)
		}
	}
	listing := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if strings.Count(listing, "Waits until") != 1 || !strings.Contains(listing, "  later\n    Waits until "+notBeforeWords+"\n") {
		t.Errorf("listing marks a start time on a task that is not todo:\n%s", listing)
	}
}

// coop tasks watch --json carries each task's waits as its task.md writes them, and neither field
// for a task without the line or with a value Coop cannot read.
func TestTaskWatchJSONCarriesATasksWaits(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "shop")
	root := filepath.Join(repo, TasksRoot)
	writeTaskFile(t, filepath.Join(root, StateTodo, "both", "task.md"), "---\nwaits_on: plain\n"+notBeforeLine+"\n---\n# Both\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "plain", "task.md"), "# Plain\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "typo", "task.md"), "---\nnot_before: soon\n---\n# Typo\n")
	clockAt(t, notBeforeAt.Add(time.Hour)) // a time that has passed is still what the file says
	var code int
	var err error
	out := captureStdout(t, func() { code, err = TasksWatch(Host{}, repo, []string{root}, true) })
	if code != 0 || err != nil {
		t.Fatalf("watch --json = %d, %v", code, err)
	}
	var snapshot struct {
		Tasks []map[string]json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	got := map[string][2]string{}
	for _, task := range snapshot.Tasks {
		got[string(task["id"])] = [2]string{string(task["waits_on"]), string(task["not_before"])}
	}
	want := map[string][2]string{
		`"both"`:  {`"plain"`, `"2026-12-01T14:08:00Z"`},
		`"plain"`: {"", ""},
		`"typo"`:  {"", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("waits in --json = %v\nwant %v", got, want)
	}
}

// coop tasks watch --json writes an empty list as [], never null, so a script reads one shape.
func TestTaskWatchJSONWritesEmptyListsAsArrays(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "shop")
	root := filepath.Join(repo, TasksRoot)
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	var code int
	var err error
	out := captureStdout(t, func() { code, err = TasksWatch(Host{}, repo, []string{root}, true) })
	if code != 0 || err != nil {
		t.Fatalf("watch --json = %d, %v", code, err)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	for _, field := range []string{"tasks", "executions", "forks"} {
		if got := string(snapshot[field]); got != "[]" {
			t.Errorf("%s = %s, want []", field, got)
		}
	}
	if got := string(snapshot["queues"]); !strings.HasPrefix(got, "[") {
		t.Errorf("queues = %s, want a list", got)
	}
}

// lint names a not_before it cannot read and says what Coop does with it: the task does not wait.
// A value that reads, and an archived task's, are left alone.
func TestLintNamesANotBeforeItCannotRead(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	task := func(state, id, front string) {
		writeTaskFile(t, filepath.Join(root, state, id, "task.md"),
			"---\nid: "+id+"\ntitle: "+id+"\n"+front+"---\n\n# "+id+"\n\n**Context:** c\n\n**Acceptance criteria:** a\n\n**Approach:** p\n\n## Subtasks\n- [ ] s\n")
	}
	task(StateTodo, "blank", "not_before:\n")
	task(StateTodo, "good", notBeforeLine+"\n")
	task(StateTodo, "none", "")
	task(StateTodo, "typo", "not_before: 2026-12-01 14:08\n")
	task(StateDone, "shipped", "not_before: whenever\n")
	var code int
	out := captureStdout(t, func() { _ = captureStderr(t, func() { code, _ = tasksFolderLint(root) }) })
	const what = ", which is not an RFC 3339 time, so the task does not wait and can start now — write it like 2026-12-01T14:08:00Z, or delete the line\n"
	want := "  blank: has not_before \"\"" + what + "  typo: has not_before \"2026-12-01 14:08\"" + what
	if code != 1 || out != want {
		t.Fatalf("lint = %d:\n%s\nwant:\n%s", code, out, want)
	}
	// What lint says is what happens: the task is ordinary work, long before the time it meant.
	clockAt(t, notBeforeAt.AddDate(-1, 0, 0))
	items := mustReadTaskTree(t, root)
	index := indexOf(items)
	for _, item := range items {
		if got, want := index.waiting(item), item.ID == "good"; item.State == StateTodo && got != want {
			t.Errorf("%s: waiting = %v, want %v", item.ID, got, want)
		}
	}
}

// coop tasks add --not-before writes the line with task.md, for a template to fill in and for a
// filled task alike, and says the time back in the reader's zone.
func TestTasksAddWritesNotBefore(t *testing.T) {
	root := t.TempDir()
	clockAt(t, notBeforeAt.Add(-time.Hour))
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = tasksFolderAdd(root, []string{"Update the parser", "--not-before", "2026-12-01T14:08:00Z"}, StateTodo, "tasks add")
	})
	if code != 0 || err != nil || !strings.Contains(out, "\n  It waits until "+notBeforeWords+".\n") {
		t.Fatalf("add = %d, %v\n%s", code, err, out)
	}
	out = captureStderr(t, func() {
		code, err = tasksFolderAdd(root, []string{"Bump the client", "--not-before=2026-12-01T08:08:00-06:00",
			"--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"}, StateTodo, "tasks add")
	})
	if code != 0 || err != nil {
		t.Fatalf("filled add = %d, %v\n%s", code, err, out)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 2 {
		t.Fatalf("tasks = %+v", items)
	}
	for _, item := range items {
		body := readWaitFile(t, filepath.Join(item.Dir, "task.md"))
		fields, _ := SplitFrontmatter(body)
		value := "2026-12-01T14:08:00Z"
		if strings.HasSuffix(item.ID, "bump-the-client") {
			value = "2026-12-01T08:08:00-06:00" // kept as typed
		}
		if item.State != StateTodo || !item.NotBefore.Equal(notBeforeAt) || fields[notBeforeField] != value || !strings.Contains(body, "\nnot_before: "+value+"\n---\n") {
			t.Errorf("%s: NotBefore = %s, frontmatter %q:\n%s", item.ID, item.NotBefore, fields[notBeforeField], body)
		}
		if !indexOf(items).waiting(item) {
			t.Errorf("%s does not wait", item.ID)
		}
	}
}

// A --not-before coop tasks add cannot use is refused before anything is created, and the backlog
// does not take the option: an idea has no start to hold back. A time that has already passed
// would hold nothing back, so it is refused too, with how Coop read it: a wrong year or zone then
// shows at a glance.
func TestTasksAddRefusesABadNotBefore(t *testing.T) {
	root := t.TempDir()
	block := refusal(t, func() error {
		_, err := tasksFolderAdd(root, []string{"Update the parser", "--not-before", "tomorrow"}, StateTodo, "tasks add")
		return err
	}())
	want := "\n✗ Invalid value \"tomorrow\" for \"--not-before\" in \"coop tasks add\"\n\n" +
		"      Use an RFC 3339 time: the date, the time with seconds, and a zone.\n\n" +
		"  Example: coop tasks add \"Fix login retries\" --not-before 2026-12-01T14:08:00Z\n" +
		"  Help:    coop help tasks add\n"
	if got := block.Render(ui.Palette{}); got != want {
		t.Errorf("invalid time:\n%s\nwant\n%s", got, want)
	}
	clockAt(t, notBeforeAt.Add(time.Hour))
	for _, value := range []string{"2026-12-01T14:08:00Z", "2026-12-01T08:08:00-06:00"} {
		block = refusal(t, func() error {
			_, err := tasksFolderAdd(root, []string{"Update the parser", "--not-before", value}, StateTodo, "tasks add")
			return err
		}())
		want = "\n✗ Invalid value \"" + value + "\" for \"--not-before\" in \"coop tasks add\"\n\n" +
			"      co:op read it as " + notBeforeWords + ", which has already passed.\n" +
			"      Use a time that is still ahead, or leave the option out for a task that can start now.\n\n" +
			"  Example: coop tasks add \"Fix login retries\" --not-before 2026-12-02T15:00:00Z\n" +
			"  Help:    coop help tasks add\n"
		if got := block.Render(ui.Palette{}); got != want {
			t.Errorf("a time that has passed:\n%s\nwant\n%s", got, want)
		}
	}
	// At the time itself the task could start, so that holds nothing back either.
	clockAt(t, notBeforeAt)
	if code, err := tasksFolderAdd(root, []string{"Update the parser", "--not-before", "2026-12-01T14:08:00Z"}, StateTodo, "tasks add"); code != 2 ||
		!strings.Contains(refusal(t, err).Cause, "which has already passed") {
		t.Errorf("a time that is now = (%d, %v), want the refusal", code, err)
	}
	clockAt(t, notBeforeAt.Add(-time.Hour)) // the times below are still ahead
	for _, tc := range []struct {
		args            []string
		state, label    string
		headline, wants string
	}{
		{[]string{"T", "--not-before"}, StateTodo, "tasks add", `Missing value for "--not-before" in "coop tasks add"`, ""},
		{[]string{"T", "--not-before", "2026-12-01T14:08:00Z", "--not-before", "2026-12-02T14:08:00Z"}, StateTodo, "tasks add", `Option "--not-before" can only be used once in "coop tasks add"`, ""},
		{[]string{"T", "--not-before", "2026-12-01T14:08Z"}, StateTodo, "tasks add", `Invalid value "2026-12-01T14:08Z" for "--not-before" in "coop tasks add"`, ""},
		{[]string{"T", "--not-before", "2026-12-01T14:08:00Z"}, StateBacklog, "backlog add", `Unknown option "--not-before" for "coop backlog add"`, ""},
	} {
		code, err := tasksFolderAdd(root, tc.args, tc.state, tc.label)
		if got := refusal(t, err).Headline; code != 2 || got != tc.headline {
			t.Errorf("%s %q = (%d, %q), want (2, %q)", tc.label, tc.args, code, got, tc.headline)
		}
	}
	if items, ideas := mustReadTaskTree(t, root), mustReadBacklog(t, root); len(items)+len(ideas) != 0 {
		t.Errorf("refused adds created %+v %+v", items, ideas)
	}
}

// `coop tasks queues --waiting` names the todo tasks that cannot start yet, for either reason, and
// stops naming one whose time has come. A wait nothing will meet, and a not_before Coop cannot
// read, leave the task out: the sweep still has to deal with it.
func TestWaitingTaskFoldersListTasksThatCannotStartYet(t *testing.T) {
	cfg := &config.Config{RepoOverride: t.TempDir(), TasksFiles: []string{".agent/tasks"}}
	root := filepath.Join(cfg.RepoOverride, ".agent", "tasks")
	for id, front := range map[string]string{
		"early": notBeforeLine,
		"after": "waits_on: first",
		"first": "title: First",
		"lost":  "waits_on: gone",
		"typo":  "not_before: soon",
	} {
		writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "---\n"+front+"\n---\n# "+id+"\n")
	}
	writeTaskFile(t, filepath.Join(root, StateInProgress, "started", "task.md"), "---\n"+notBeforeLine+"\n---\n# Started\n")
	// The same spelling `coop tasks queues` gives the queue, which is the one the guard compares.
	queued := func(id string) string {
		dir, err := filepath.EvalSymlinks(filepath.Join(root, StateTodo, id))
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	listed := func() []string {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() { code, err = CmdTasks(Host{}, cfg, []string{"queues", "--waiting"}) })
		if code != 0 || err != nil {
			t.Fatalf("queues --waiting = %d, %v", code, err)
		}
		return strings.Fields(out)
	}
	clockAt(t, notBeforeAt.Add(-time.Hour))
	if got, want := listed(), []string{queued("after"), queued("early")}; !slices.Equal(got, want) {
		t.Errorf("waiting before the time = %q\nwant %q", got, want)
	}
	clockAt(t, notBeforeAt.Add(time.Hour))
	if got, want := listed(), []string{queued("after")}; !slices.Equal(got, want) {
		t.Errorf("waiting after the time = %q\nwant %q", got, want)
	}
}

// A fork given --task takes only those tasks, in the order named.
func TestOnlyChosenTasksKeepsTheNamedOnesInOrder(t *testing.T) {
	candidates := []QueuedTask{{Item: Item{ID: "a"}}, {Item: Item{ID: "b"}}, {Item: Item{ID: "c"}}}
	got := onlyChosenTasks(candidates, []string{"c", "a"})
	if len(got) != 2 || got[0].Item.ID != "c" || got[1].Item.ID != "a" {
		t.Fatalf("onlyChosenTasks = %+v, want c then a", got)
	}
}
