package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// keepArchiveForTest turns the archive on for one test and empties it before and after.
func keepArchiveForTest(t *testing.T) {
	t.Helper()
	forget := func() {
		archived.Lock()
		defer archived.Unlock()
		clear(archived.items)
		clear(archived.identities)
	}
	forget()
	keepArchived.Store(true)
	quiet := archivedQuiet
	archivedQuiet = 0 // the tests keep files they wrote a moment ago; one test checks the wait
	t.Cleanup(func() {
		keepArchived.Store(false)
		archivedQuiet = quiet
		forget()
	})
}

func archiveQueue(t *testing.T, ids ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".agent", "tasks")
	for _, state := range TaskStates {
		if err := os.MkdirAll(filepath.Join(root, state), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		dir := filepath.Join(root, StateDone, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(dir, "task.md"), "---\ntitle: First "+id+"\n---\n\n- [x] one\n")
		if _, err := ensureTaskIdentity(dir); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := EnsureQueueIdentity(root); err != nil {
		t.Fatal(err)
	}
	return root
}

// readArchive reads the queue as a snapshot does: every task, then every task's instance. It
// returns the tasks by ID and how many done tasks were read in full.
func readArchive(t *testing.T, root string) (map[string]Item, map[string]TaskInstance, int64) {
	t.Helper()
	before := archivedFullReads.Load()
	items, err := ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := readQueueIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	instances, errs := taskInstancesOf(root, queue, items)
	byID, instanceOf := map[string]Item{}, map[string]TaskInstance{}
	for i, item := range items {
		if errs[i] != nil {
			t.Fatalf("instance of %s: %v", item.ID, errs[i])
		}
		byID[item.ID], instanceOf[item.ID] = item, instances[i]
	}
	return byID, instanceOf, archivedFullReads.Load() - before
}

func TestAnUnchangedDoneTaskIsReadOnce(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a", "b")
	first, firstInstances, reads := readArchive(t, root)
	if reads != 4 { // each task's task.md and its identity
		t.Fatalf("first read made %d full reads, want 4", reads)
	}
	again, againInstances, reads := readArchive(t, root)
	if reads != 0 {
		t.Fatalf("second read made %d full reads, want 0", reads)
	}
	for _, id := range []string{"a", "b"} {
		if again[id].Title != first[id].Title || again[id].Title != "First "+id || len(again[id].Subtasks) != 1 {
			t.Fatalf("%s read again as %+v, first %+v", id, again[id], first[id])
		}
		if againInstances[id] != firstInstances[id] || againInstances[id].Ref.TaskID == "" {
			t.Fatalf("%s instance read again as %+v, first %+v", id, againInstances[id], firstInstances[id])
		}
	}
	// What a reader does to its copy is not in the next reader's.
	again["a"].Subtasks[0] = false
	if third, _, _ := readArchive(t, root); !third["a"].Subtasks[0] {
		t.Fatal("a reader's change to its copy reached the kept task")
	}
}

func TestAChangedDoneTaskIsReadAgain(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a", "b")
	readArchive(t, root)
	path := filepath.Join(root, StateDone, "a", "task.md")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Same length and the same modification time put back: only the change time tells.
	writeTaskFile(t, path, "---\ntitle: Later a\n---\n\n- [x] one\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	items, _, reads := readArchive(t, root)
	if items["a"].Title != "Later a" || reads != 1 {
		t.Fatalf("after an edit: title %q with %d full reads, want the new title with 1", items["a"].Title, reads)
	}
	// Screenshots added to a kept task are seen: the folder they are in changes the task's.
	if shots := taskScreenshotsOf(items["a"]); len(shots) != 0 {
		t.Fatalf("screenshots %v before any were added", shots)
	}
	if again, _, _ := readArchive(t, root); !again["a"].noScreenshots {
		t.Fatal("a kept task with no screenshots folder is looked into again")
	}
	if err := os.MkdirAll(filepath.Join(root, StateDone, "a", "screenshots", "view"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, StateDone, "a", "screenshots", "view", "v1.png"), "png")
	items, _, _ = readArchive(t, root)
	if shots := taskScreenshotsOf(items["a"]); len(shots) != 1 || shots[0] != "view/v1.png" {
		t.Fatalf("screenshots %v after one was added", shots)
	}
	// A decision file that appears is part of the task. It changes the folder too, so the task's
	// identity is read again with it.
	writeTaskFile(t, filepath.Join(root, StateDone, "b", "decision.md"), "# Decision\n")
	items, _, reads = readArchive(t, root)
	if !items["b"].HasDecision || reads != 2 {
		t.Fatalf("after a decision file: HasDecision %v with %d full reads", items["b"].HasDecision, reads)
	}
}

func TestADoneTaskFolderMadeAgainIsADifferentTask(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a")
	_, first, _ := readArchive(t, root)
	dir := filepath.Join(root, StateDone, "a")
	// Keep the original inode allocated until the replacement has been read.
	if err := os.Rename(dir, filepath.Join(filepath.Dir(root), "held")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(dir, "task.md"), "---\ntitle: First a\n---\n\n- [x] one\n")
	if _, err := ensureTaskIdentity(dir); err != nil {
		t.Fatal(err)
	}
	_, again, reads := readArchive(t, root)
	if reads != 2 || again["a"].Ref.TaskID == first["a"].Ref.TaskID || again["a"].Generation == first["a"].Generation {
		t.Fatalf("a folder made again read as %+v after %+v, with %d full reads", again["a"], first["a"], reads)
	}
}

func TestADoneTaskTurnedIntoALinkIsRefusedAsBefore(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a")
	readArchive(t, root)
	dir := filepath.Join(root, StateDone, "a")
	elsewhere := filepath.Join(t.TempDir(), "a")
	if err := os.Rename(dir, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTaskTree(root); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("a linked task folder read with error %v", err)
	}
	// A task.md that became a link is read in full, which refuses it.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	readArchive(t, root)
	real := filepath.Join(t.TempDir(), "task.md")
	if err := os.Rename(filepath.Join(dir, "task.md"), real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "task.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTaskTree(root); err == nil {
		t.Fatal("a linked task.md was read from the kept task")
	}
}

func TestAKeptDoneTaskIsReadAgainAfterFiveMinutes(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a")
	now := time.Now()
	previous := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = previous })
	readArchive(t, root)
	now = now.Add(archivedMaxAge - time.Second)
	if _, _, reads := readArchive(t, root); reads != 0 {
		t.Fatalf("%d full reads inside the age limit", reads)
	}
	now = now.Add(2 * time.Second)
	if _, _, reads := readArchive(t, root); reads != 2 {
		t.Fatalf("%d full reads past the age limit, want 2", reads)
	}
}

func TestOnlyAProcessThatAsksKeepsDoneTasksAndNeverOpenOnes(t *testing.T) {
	root := archiveQueue(t, "a")
	if _, _, reads := readArchive(t, root); reads != 0 {
		t.Fatalf("a process that did not ask made %d archive reads", reads)
	}
	archived.Lock()
	kept := len(archived.items) + len(archived.identities)
	archived.Unlock()
	if kept != 0 {
		t.Fatalf("a process that did not ask kept %d readings", kept)
	}
	keepArchiveForTest(t)
	open := filepath.Join(root, StateTodo, "open")
	if err := os.MkdirAll(open, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(open, "task.md"), "---\ntitle: Open\n---\n")
	if _, err := ensureTaskIdentity(open); err != nil {
		t.Fatal(err)
	}
	readArchive(t, root)
	archived.Lock()
	defer archived.Unlock()
	for dir := range archived.items {
		if filepath.Base(filepath.Dir(dir)) != StateDone {
			t.Fatalf("kept a task that is not done: %s", dir)
		}
	}
	if len(archived.items) != 1 || len(archived.identities) != 1 {
		t.Fatalf("kept %d tasks and %d identities, want 1 and 1", len(archived.items), len(archived.identities))
	}
}

func TestADoneTaskChangedJustNowIsNotKeptYet(t *testing.T) {
	keepArchiveForTest(t)
	archivedQuiet = 300 * time.Millisecond
	root := archiveQueue(t, "a")
	readArchive(t, root)
	if _, _, reads := readArchive(t, root); reads != 2 {
		t.Fatalf("%d full reads of a task written just now, want 2: its files could change again in the same instant", reads)
	}
	time.Sleep(archivedQuiet + 50*time.Millisecond)
	readArchive(t, root)
	if _, _, reads := readArchive(t, root); reads != 0 {
		t.Fatalf("%d full reads of a task left alone, want 0", reads)
	}
}

// A reading is of the folder that was open while it was read. A name that leads somewhere else
// by the end of the read keeps nothing.
func TestAReadingIsKeptOnlyForTheFolderItCameFrom(t *testing.T) {
	keepArchiveForTest(t)
	root := archiveQueue(t, "a", "c")
	done := filepath.Join(root, StateDone)
	state, err := os.OpenRoot(done)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	opened, err := openRealSubroot(state, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	held, ok := stampsOf(opened, "task.md", "decision.md")
	if !ok {
		t.Fatal("the opened folder could not be stamped")
	}
	// The other task takes the name while the first folder is still open.
	for _, move := range [][2]string{{"a", "t"}, {"c", "a"}} {
		if err := os.Rename(filepath.Join(done, move[0]), filepath.Join(done, move[1])); err != nil {
			t.Fatal(err)
		}
	}
	named, ok := archivedStamps(state, "a", "task.md", "decision.md")
	if !ok || named == held {
		t.Fatalf("the name's stamps %+v do not tell the swapped folder from the open one", named)
	}
	if again, ok := stampsOf(opened, "task.md", "decision.md"); !ok || again[1] != held[1] {
		t.Fatal("the open folder's own file no longer stamps as it did")
	}
}

// A snapshot's read takes each task's identity and log while the task folder is open. It must
// give what the separate reads give, and a task without an identity must fail the same way.
func TestATreeReadWithInstancesMatchesTheSeparateReads(t *testing.T) {
	root := archiveQueue(t, "a", "b")
	writeTaskFile(t, filepath.Join(root, StateDone, "a", "log.md"), "- 2026-01-02T03:04:05Z in_progress\n- 2026-01-02T04:04:05Z done\n")
	if err := os.Remove(filepath.Join(root, StateDone, "b", TaskIdentityFile)); err != nil {
		t.Fatal(err)
	}
	queue, err := readQueueIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	wantInstances, wantErrs := taskInstancesOf(root, queue, plain)
	together, err := readTaskTreeWithInstances(root)
	if err != nil || len(together) != len(plain) {
		t.Fatalf("read with instances = %d tasks, %v; want %d", len(together), err, len(plain))
	}
	gotInstances, gotErrs := taskInstancesOf(root, queue, together)
	for i, item := range together {
		if item.instance == nil || item.periods == nil || plain[i].instance != nil {
			t.Fatalf("%s: instance %v, periods %v, plain instance %v", item.ID, item.instance, item.periods, plain[i].instance)
		}
		if gotInstances[i] != wantInstances[i] || (gotErrs[i] == nil) != (wantErrs[i] == nil) {
			t.Fatalf("%s: instance %+v (%v), want %+v (%v)", item.ID, gotInstances[i], gotErrs[i], wantInstances[i], wantErrs[i])
		}
		if gotErrs[i] != nil && !errors.Is(gotErrs[i], os.ErrNotExist) {
			t.Fatalf("%s: a missing identity read as %v", item.ID, gotErrs[i])
		}
		states, blocks := taskPeriods(plain[i])
		if !reflect.DeepEqual(item.periods.states, states) || !reflect.DeepEqual(item.periods.blocks, blocks) {
			t.Fatalf("%s: periods %+v %+v, want %+v %+v", item.ID, item.periods.states, item.periods.blocks, states, blocks)
		}
	}
	if gotErrs[1] == nil || gotErrs[0] != nil {
		t.Fatalf("errors = %v, want only b's", gotErrs)
	}
}

func TestReadLargeArchiveInOrder(t *testing.T) {
	ids := make([]string, 137)
	for i := range ids {
		ids[i] = fmt.Sprintf("task-%03d", i)
	}
	root := archiveQueue(t, ids...)
	done := filepath.Join(root, StateDone)
	writeTaskFile(t, filepath.Join(done, ".DS_Store"), "")
	check := func() {
		t.Helper()
		items, err := readTaskTreeWithInstances(root)
		if err != nil || len(items) != len(ids) {
			t.Fatalf("read %d tasks: %v", len(items), err)
		}
		for i, item := range items {
			if item.ID != ids[i] || item.Title != "First "+ids[i] {
				t.Fatalf("item %d: %q %q", i, item.ID, item.Title)
			}
		}
	}
	check()
	keepArchiveForTest(t)
	check()
	check()
	for _, name := range []string{"task-102a", "task-004a"} {
		if err := os.Symlink(ids[0], filepath.Join(done, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, read := range []func(string) ([]Item, error){ReadTaskTree, ReadOpenTaskTree} {
		if _, err := read(root); err == nil || !strings.Contains(err.Error(), "task-004a is not a real directory") {
			t.Fatalf("first bad entry: %v", err)
		}
	}
}
