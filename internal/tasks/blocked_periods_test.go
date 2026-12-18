package tasks

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// blockedAt parses a test time; each step of a test sets the clock to one.
func blockedAt(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// snapshotTask reads the project snapshot of a queue holding one task, its standings filled in.
func snapshotTask(t *testing.T, repo, root string) ProjectTaskSnapshot {
	t.Helper()
	snapshot := ReadProjectSnapshot(repo, []string{root})
	snapshot.FillStandings([]string{root})
	if len(snapshot.Tasks) != 1 || len(snapshot.Problems) != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	return snapshot.Tasks[0]
}

func taskJSON(t *testing.T, task ProjectTaskSnapshot) string {
	t.Helper()
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// blockedNotes is the timed notes of moves into and out of blocked in a log.md, in order.
func blockedNotes(log string) []string {
	var notes []string
	for _, line := range strings.Split(log, "\n") {
		if note, ok := strings.CutPrefix(line, "- "); ok {
			if _, ok := parseBlockedNote(note); ok {
				notes = append(notes, note)
			}
		}
	}
	return notes
}

// A task blocked twice shows two periods, each with its start, its end and its question, whichever
// path blocked or unblocked it: here a person's block and answer, then a stop Coop makes itself and
// an answer written into decision.md that the loop's preflight picks up.
func TestEachBlockAndUnblockIsNotedAsAPeriod(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, ".agent", "tasks")
	dir := func(state string) string { return filepath.Join(root, state, "pick") }
	writeTaskFile(t, filepath.Join(dir(StateInProgress), "task.md"), "---\nwaits_on: gone\n---\n# Pick\n")

	clockAt(t, blockedAt(t, "2026-12-12T10:00:00Z"))
	captureStderr(t, func() {
		if code, err := tasksFolderBlock(root, []string{"pick", "--question", "Which region?", "--why", "W", "--option", "A — eu-west", "--recommendation", "A"}); code != 0 || err != nil {
			t.Fatalf("block = %d, %v", code, err)
		}
	})
	clockAt(t, blockedAt(t, "2026-12-12T10:05:00Z"))
	captureStderr(t, func() {
		if code, err := tasksFolderUnblock("", root, []string{"pick", "eu-west"}); code != 0 || err != nil {
			t.Fatalf("unblock = %d, %v", code, err)
		}
	})

	// The task waits for a task nothing will finish, so the loop parks it with a question of its own.
	clockAt(t, blockedAt(t, "2026-12-12T11:00:00Z"))
	item, ok := mustCurrentTask(t, root, "pick")
	if !ok || item.State != StateTodo {
		t.Fatalf("after the answer the task is %+v", item)
	}
	if err := parkBrokenWait(QueuedTask{Root: root, Item: item}, "it is in no queue"); err != nil {
		t.Fatal(err)
	}
	decision := filepath.Join(dir(StateBlocked), "decision.md")
	writeTaskFile(t, decision, withFirstAnswer(readFile(t, decision), "Drop the wait."))
	clockAt(t, blockedAt(t, "2026-12-12T11:30:00Z"))
	if ids := mustUnblockResolved(t, []string{root}); !slices.Equal(ids, []string{"pick"}) {
		t.Fatalf("preflight unblocked %v", ids)
	}

	log := readFile(t, filepath.Join(dir(StateTodo), "log.md"))
	want := []string{
		"Blocked at 2026-12-12T10:00:00Z on question 1", "Unblocked at 2026-12-12T10:05:00Z",
		"Blocked at 2026-12-12T11:00:00Z on question 1", "Unblocked at 2026-12-12T11:30:00Z",
	}
	if got := blockedNotes(log); !slices.Equal(got, want) {
		t.Fatalf("log.md notes %q, want %q:\n%s", got, want, log)
	}
	task := snapshotTask(t, repo, root)
	if got := taskJSON(t, task); !strings.Contains(got, `"blocked_periods":[`+
		`{"question":1,"since":"2026-12-12T10:00:00Z","until":"2026-12-12T10:05:00Z"},`+
		`{"question":1,"since":"2026-12-12T11:00:00Z","until":"2026-12-12T11:30:00Z"}]`) {
		t.Errorf("the task's JSON lacks its two periods: %s", got)
	}
}

// A task still blocked has an open period, the one its standing counts from. A second question asked
// while it waits, and an answer to one of two questions, start and end nothing: the task waits until
// every question is answered.
func TestAStillBlockedTaskHasAnOpenPeriod(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, ".agent", "tasks")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "choose", "task.md"), "# Choose\n")
	block := func(question string) {
		t.Helper()
		captureStderr(t, func() {
			if code, err := tasksFolderBlock(root, []string{"choose", "--question", question, "--why", "W", "--option", "A", "--recommendation", "A"}); code != 0 || err != nil {
				t.Fatalf("block %q = %d, %v", question, code, err)
			}
		})
	}
	since := blockedAt(t, "2026-12-12T09:00:00Z")
	clockAt(t, since)
	block("Which region?")
	clockAt(t, blockedAt(t, "2026-12-12T09:20:00Z"))
	block("Which size?")
	clockAt(t, blockedAt(t, "2026-12-12T09:40:00Z"))
	captureStderr(t, func() {
		if code, err := tasksFolderUnblock("", root, []string{"choose", "--question", "2", "small"}); code != 0 || err != nil {
			t.Fatalf("answer to question 2 = %d, %v", code, err)
		}
	})

	log := readFile(t, filepath.Join(root, StateBlocked, "choose", "log.md"))
	if got := blockedNotes(log); !slices.Equal(got, []string{"Blocked at 2026-12-12T09:00:00Z on question 1"}) {
		t.Fatalf("log.md notes %q:\n%s", got, log)
	}
	task := snapshotTask(t, repo, root)
	if want := []BlockedPeriod{{Question: 1, Since: since}}; !slices.Equal(task.BlockedPeriods, want) {
		t.Errorf("periods = %+v, want %+v", task.BlockedPeriods, want)
	}
	if task.Standing == nil || !task.Standing.Since.Equal(since) {
		t.Errorf("standing = %+v, want it since the block at %v", task.Standing, since)
	}
	if got := taskJSON(t, task); !strings.Contains(got, `"blocked_periods":[{"question":1,"since":"2026-12-12T09:00:00Z"}]`) {
		t.Errorf("an open period must leave out until: %s", got)
	}
}

// A block names the first question still open, so a task whose agent answered question 1 and wrote
// question 2 waits on question 2.
func TestABlockNamesTheFirstOpenQuestion(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateInProgress, "split")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Split\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), decisionSectionText("One?", "yes")+"\n"+decisionSectionText("Two?", openResolution))
	clockAt(t, blockedAt(t, "2026-12-12T08:00:00Z"))
	captureStderr(t, func() {
		if code, err := tasksFolderBlock(root, []string{"split"}); code != 0 || err != nil {
			t.Fatalf("block = %d, %v", code, err)
		}
	})
	log := readFile(t, filepath.Join(root, StateBlocked, "split", "log.md"))
	if got := blockedNotes(log); !slices.Equal(got, []string{"Blocked at 2026-12-12T08:00:00Z on question 2"}) {
		t.Errorf("log.md notes %q:\n%s", got, log)
	}
}

// A task blocked before Coop noted the time reports no period, never a guessed one, and its standing
// keeps its folder's time. Unblocking it notes no end for a start nobody recorded.
func TestATaskWithoutTheNotesHasNoPeriods(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, ".agent", "tasks")
	dir := filepath.Join(root, StateBlocked, "old")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Old\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), decisionSectionText("Keep it?", "Yes."))
	writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n\n- Blocked for a decision in decision.md\n")

	task := snapshotTask(t, repo, root)
	if task.BlockedPeriods != nil || strings.Contains(taskJSON(t, task), "blocked_periods") {
		t.Errorf("a task without the notes reports periods: %+v", task.BlockedPeriods)
	}
	if task.Standing == nil || task.Standing.Since.IsZero() {
		t.Errorf("standing = %+v, want its folder's time", task.Standing)
	}

	clockAt(t, blockedAt(t, "2026-12-12T12:00:00Z"))
	if ids := mustUnblockResolved(t, []string{root}); !slices.Equal(ids, []string{"old"}) {
		t.Fatalf("preflight unblocked %v", ids)
	}
	log := readFile(t, filepath.Join(root, StateTodo, "old", "log.md"))
	if got := blockedNotes(log); len(got) != 0 {
		t.Errorf("an unblock with no recorded block noted %q:\n%s", got, log)
	}
	if task := snapshotTask(t, repo, root); task.BlockedPeriods != nil {
		t.Errorf("periods after the unblock = %+v", task.BlockedPeriods)
	}
}

// A fork's copy comes back with the block its own move noted, before the project moves its task into
// blocked: that move starts no second period, and the period runs from the fork's note.
func TestAMoveIntoBlockedWhileAPeriodIsOpenStartsNoOther(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateInProgress, "forked")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Forked\n")
	writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n\n- Blocked at 2026-12-12T07:00:00Z on question 1\n")
	item, _ := mustCurrentTask(t, root, "forked")
	clockAt(t, blockedAt(t, "2026-12-12T07:01:00Z"))
	if err := MoveTaskDir(root, item, StateBlocked); err != nil {
		t.Fatal(err)
	}
	clockAt(t, blockedAt(t, "2026-12-12T07:30:00Z"))
	item, _ = mustCurrentTask(t, root, "forked")
	if err := MoveTaskDir(root, item, StateTodo); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, filepath.Join(root, StateTodo, "forked", "log.md"))
	want := []BlockedPeriod{{Question: 1, Since: blockedAt(t, "2026-12-12T07:00:00Z"), Until: blockedAt(t, "2026-12-12T07:30:00Z")}}
	if got := blockedPeriods(log); !slices.Equal(got, want) {
		t.Errorf("periods = %+v, want %+v:\n%s", got, want, log)
	}
	if got := blockedNotes(log); len(got) != 2 {
		t.Errorf("log.md notes %q, want the fork's block and the project's unblock:\n%s", got, log)
	}
}

// Only the exact notes count, paired in time order: an agent's own words, a malformed time or
// question number, and an end with nothing open are skipped. A period still open on a task that is
// not blocked lost the note of its end, so the snapshot leaves it out rather than guess one.
func TestBlockedPeriodsReadOnlyTheExactNotes(t *testing.T) {
	log := strings.Join([]string{
		"# Log",
		"- Blocked at the gate step, so I waited for the fixture",
		"- Blocked at 2026-12-12T10:00:00Z on question 0",
		"- Blocked at 2026-12-12T10:00:00Z on question 01",
		"- Unblocked at yesterday",
		"- Blocked at 2026-12-12T12:00:00Z on question 2", // a fork's copy, before the project's notes
		"- Blocked at 2026-12-12T10:00:00Z on question 1",
		"- Unblocked at 2026-12-12T09:00:00Z",
		"- Unblocked at 2026-12-12T11:00:00Z",
		"",
	}, "\n")
	want := []BlockedPeriod{
		{Question: 1, Since: blockedAt(t, "2026-12-12T10:00:00Z"), Until: blockedAt(t, "2026-12-12T11:00:00Z")},
		{Question: 2, Since: blockedAt(t, "2026-12-12T12:00:00Z")},
	}
	if got := blockedPeriods(log); !slices.Equal(got, want) {
		t.Errorf("periods = %+v, want %+v", got, want)
	}
	if !LogHasEntry("# Log\n\n- Blocked at the gate step, so I waited for the fixture\n") {
		t.Error("an agent's own line that starts like a note must still count as its entry")
	}
	if LogHasEntry("# Log\n\n- Blocked at 2026-12-12T10:00:00Z on question 1\n- Unblocked at 2026-12-12T11:00:00Z\n") {
		t.Error("co:op's notes must not count as the worker's entry")
	}

	root := t.TempDir()
	dir := filepath.Join(root, StateTodo, "lost")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Lost\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), decisionSectionText("Keep it?", "Yes."))
	writeTaskFile(t, filepath.Join(dir, "log.md"), log)
	item, _ := mustCurrentTask(t, root, "lost")
	if _, got := taskPeriods(item); !slices.Equal(got, want[:1]) {
		t.Errorf("a todo task's periods = %+v, want the closed one only", got)
	}
}

func TestStatePeriodsFollowRepeatedClaimsAndLeaveGaps(t *testing.T) {
	var log string
	for i, pair := range [][2]string{{"new", StateTodo}, {StateTodo, StateInProgress}, {StateInProgress, StateBlocked}, {StateBlocked, StateTodo}, {StateTodo, StateInProgress}, {StateInProgress, StateDone}} {
		clockAt(t, time.Date(2026, 12, 15, i, 0, 0, 0, time.UTC))
		log += taskLogNote(transitionNote(pair[0], pair[1]))
	}
	got := statePeriods(log+log, StateDone)
	if len(got) != 6 || !got[0].Filed || got[1].State != "in_progress" || got[4].Until.Sub(got[4].Since) != time.Hour || !got[5].Until.IsZero() || LogHasEntry(log) {
		t.Fatalf("periods = %+v", got)
	}
	retry := strings.Replace(log, "Task entered blocked", "missing", 1)
	retry = strings.Replace(retry, "Task entered todo from blocked", "Task entered in_progress from blocked", 1)
	retry = strings.Replace(retry, "Task entered in_progress from todo at 2026-12-15T04", "missing", 1)
	if got := statePeriods(retry, StateDone); len(got) != 3 || got[1].Since.Hour() != 3 {
		t.Fatalf("repeated claim after missing move = %+v", got)
	}
	gap := strings.Replace(log, "Task entered blocked", "missing", 1)
	if got := statePeriods(gap, StateTodo); len(got) != 3 || got[1].Since.Hour() != 3 || got[2].Until.Hour() != 5 {
		t.Fatalf("missing move or wrong folder = %+v", got)
	}
}
