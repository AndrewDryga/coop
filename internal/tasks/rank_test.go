package tasks

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// claimedOrder claims every todo task in root the way the loop does and returns their ids in turn.
func claimedOrder(t *testing.T, root string, n int) []string {
	t.Helper()
	var order []string
	for range n {
		assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
		if err != nil || assignment.Outcome != assignmentReady {
			t.Fatalf("assignment = (%+v, %v)", assignment, err)
		}
		order = append(order, assignment.Task.Item.ID)
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(root, assignment.Task.Item, StateDone); err != nil {
			t.Fatal(err)
		}
	}
	return order
}

// coop tasks edit --before and --after reorder a queue's todo tasks: the moved task takes the
// other's priority, ranks keep the rest in the order they had, and the loop, Up next and the JSON
// all follow. A task with no rank still comes after the ranked ones.
func TestTasksEditMovesATaskInTheQueue(t *testing.T) {
	root := t.TempDir()
	writePriorityTask(t, root, "2026-01-01-a", "")
	writePriorityTask(t, root, "2026-01-02-b", "")
	writePriorityTask(t, root, "2026-01-03-c", "")
	writePriorityTask(t, root, "2026-01-04-d", "low")
	writePriorityTask(t, root, "2026-01-05-e", "high")
	clockAt(t, time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
	edit := func(args ...string) string {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() {
			captureStderr(t, func() { code, err = tasksFolderEdit(root, args) })
		})
		if code != 0 || err != nil {
			t.Fatalf("edit %q = %d, %v", args, code, err)
		}
		return out
	}
	// c goes before a; the low task d goes after b and becomes normal.
	before := taskTreeReads.Load()
	edit("2026-01-03-c", "--before", "2026-01-01-a")
	if reads := taskTreeReads.Load() - before; reads != 1 {
		t.Fatalf("moving a task read the queue %d times, want one", reads)
	}
	out := edit("2026-01-04-d", "--after", "2026-01-02-b", "--json")
	var report struct {
		Priority string
		Rank     int
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Priority != "normal" || report.Rank != 4 {
		t.Fatalf("json = %+v (%v)\n%s", report, err, out)
	}
	if got := readTaskMD(t, filepath.Join(root, StateTodo, "2026-01-04-d", "task.md")); strings.Contains(got, "priority:") || !strings.Contains(got, "rank: 4\n") {
		t.Errorf("d's task.md:\n%s", got)
	}
	// A new normal task has no rank, so it waits behind the ordered ones.
	writePriorityTask(t, root, "2026-01-00-f", "")
	ranks := map[string]int{}
	for _, task := range ReadProjectSnapshot(root, []string{root}).Tasks {
		ranks[task.Item.ID] = task.Rank
	}
	if want := map[string]int{"2026-01-00-f": 0, "2026-01-01-a": 2, "2026-01-02-b": 3, "2026-01-03-c": 1, "2026-01-04-d": 4, "2026-01-05-e": 0}; !reflect.DeepEqual(ranks, want) {
		t.Errorf("JSON ranks = %v, want %v", ranks, want)
	}
	want := []string{"2026-01-05-e", "2026-01-03-c", "2026-01-01-a", "2026-01-02-b", "2026-01-04-d", "2026-01-00-f"}
	if _, next, ok, err := QueueState([]string{root}); err != nil || !ok || next.Item.ID != want[0] {
		t.Fatalf("QueueState next = %s (%v, %v)", next.Item.ID, ok, err)
	}
	if got := claimedOrder(t, root, 6); !reflect.DeepEqual(got, want) {
		t.Errorf("the loop claimed %v, want %v", got, want)
	}
}

// --priority clears a rank, since it orders a task only among tasks of one priority.
func TestTasksEditPriorityClearsTheRank(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, StateTodo, "2026-01-01-a", "task.md")
	writeTaskFile(t, path, "---\ntitle: a\nrank: 3\n---\n# a\n")
	captureStderr(t, func() {
		if code, err := tasksFolderEdit(root, []string{"2026-01-01-a", "--priority", "high"}); code != 0 || err != nil {
			t.Fatalf("edit = %d, %v", code, err)
		}
	})
	if got := readTaskMD(t, path); strings.Contains(got, "rank:") || !strings.Contains(got, "priority: high") {
		t.Errorf("task.md:\n%s", got)
	}
}

// --before and --after refuse a task that is not todo, a target that is not todo or is in another
// queue, the task itself, both options at once, and a priority with them, and change nothing.
func TestTasksEditMoveRefusals(t *testing.T) {
	root := t.TempDir()
	writePriorityTask(t, root, "2026-01-01-a", "")
	writePriorityTask(t, root, "2026-01-02-b", "")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-03-busy", "task.md"), "---\ntitle: busy\n---\n# busy\n")
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"2026-01-03-busy", "--before", "2026-01-01-a"}, 1, "Only a todo task moves"},
		{[]string{"2026-01-01-a", "--before", "2026-01-03-busy"}, 1, "not todo"},
		{[]string{"2026-01-01-a", "--after", "2026-01-01-a"}, 1, "next to itself"},
		{[]string{"2026-01-01-a", "--before", "2026-01-02-b", "--after", "2026-01-02-b"}, 2, "Cannot combine"},
		{[]string{"2026-01-01-a", "--before", "2026-01-02-b", "--priority", "high"}, 2, "Cannot combine"},
		{[]string{"2026-01-01-a", "--before", "nothing-here"}, 2, `No task matching "nothing-here"`},
	} {
		var code int
		var err error
		captureStderr(t, func() { code, err = tasksFolderEdit(root, c.args) })
		if code != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("edit %q = %d, %v; want %d and %q", c.args, code, err, c.code, c.want)
		}
	}
	for _, id := range []string{"2026-01-01-a", "2026-01-02-b"} {
		if got := readTaskMD(t, filepath.Join(root, StateTodo, id, "task.md")); strings.Contains(got, "rank:") {
			t.Errorf("%s changed:\n%s", id, got)
		}
	}
}

// A rank that is not a positive number orders nothing, so the task keeps its folder place, and
// lint names it.
func TestTasksFolderLintNamesABadRank(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	body := "\n# x\n**Context:** c\n**Acceptance criteria:** a\n**Approach:** p\n"
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-good", "task.md"), "---\ntitle: good\nrank: 2\n---"+body)
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Fatalf("lint of a good rank = (%d, %v), want clean", code, err)
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-bad", "task.md"), "---\ntitle: bad\nrank: first\n---"+body)
	if items, err := ReadTaskTree(root); err != nil || len(items) != 2 || items[1].Rank != 0 {
		t.Fatalf("items = %+v, %v; want the bad rank read as none", items, err)
	}
	var code int
	out := captureStdout(t, func() { _ = captureStderr(t, func() { code, _ = tasksFolderLint(root) }) })
	if want := `2026-01-02-bad: has rank "first", which is not a positive number`; code != 1 || !strings.Contains(out, want) {
		t.Errorf("lint = %d:\n%s\nwant %q", code, out, want)
	}
}

// A task the loop claims while a move is being written has left todo, so its rank line is passed
// over: writeRank reports a missing folder as fs.ErrNotExist, which edit skips.
func TestWriteRankOnATaskThatLeftTodo(t *testing.T) {
	root := t.TempDir()
	writePriorityTask(t, root, "2026-01-01-a", "")
	items, err := ReadTaskTree(root)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v", items, err)
	}
	if err := os.Rename(items[0].Dir, filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := writeRank(items[0], 1); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("writeRank on a moved task = %v, want fs.ErrNotExist", err)
	}
}

// --priority with the priority a task already has keeps its rank, so it keeps its place.
func TestTasksEditSamePriorityKeepsTheRank(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, StateTodo, "2026-01-01-a", "task.md")
	writeTaskFile(t, path, "---\ntitle: a\npriority: high\nrank: 3\n---\n# a\n")
	captureStderr(t, func() {
		if code, err := tasksFolderEdit(root, []string{"2026-01-01-a", "--priority", "high"}); code != 0 || err != nil {
			t.Fatalf("edit = %d, %v", code, err)
		}
	})
	if got := readTaskMD(t, path); !strings.Contains(got, "rank: 3\n") {
		t.Errorf("task.md:\n%s", got)
	}
}
