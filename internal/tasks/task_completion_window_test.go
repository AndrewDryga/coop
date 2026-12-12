package tasks

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// The window of a close watches the closed task alone, so `coop tasks done` costs the same with any
// number of archived tasks: it reads none of them.
func TestDoneReadsNoArchivedTask(t *testing.T) {
	root := t.TempDir()
	for i := range 20 {
		taskWithCompletedChecklist(t, root, StateDone, fmt.Sprintf("2026-01-01-archived-%02d", i))
	}
	task := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-02-closing")
	writeTaskFile(t, filepath.Join(task.Dir, "state.md"),
		"# State\n\n**Status:** done\n**Done so far:** all\n**Next action:** none\n**Traps:** none\n")
	before := taskTreeReads.Load()
	if code, err := CmdTasksFolder("", root, []string{"done", task.ID}); code != 0 || err != nil {
		t.Fatalf("coop tasks done = (%d, %v)", code, err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("coop tasks done read the whole queue %d times; want none", reads)
	}
	if !pathExists(filepath.Join(root, StateDone, task.ID)) {
		t.Fatal("the task did not reach done")
	}
}

// A close moves no folder but its own task's, so its window judges that task only: another task
// that reaches done or changes there meanwhile is left to the windows of loops and reviews, which
// read the whole archive. The closed task stays judged: a crash leaves the window behind, and
// recovery returns the task it moved to done without a receipt, and a task that was in done when
// the window opened may not leave done or the queue.
func TestATaskCompletionWindowJudgesOnlyItsTask(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "2026-01-01-archived")
	closing := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-02-closing")
	other := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-03-other")

	before := taskTreeReads.Load()
	windows, err := beginTaskCompletionWindow(root, closing.ID)
	if err != nil {
		t.Fatal(err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if record := index.Windows[windows.windows[0].id]; record.OnlyTask != closing.ID || len(record.Baseline) != 0 {
		t.Fatalf("window record = %+v; want only %s and an empty baseline", record, closing.ID)
	}
	if err := MoveTaskDir(root, other, StateDone); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(archived.Dir, "late.log"), "changed\n")
	if err := MoveTaskDir(root, closing, StateDone); err != nil {
		t.Fatal(err)
	}
	closed, _ := mustCurrentTask(t, root, closing.ID)
	if err := windows.rejectAndClose(QueuedTask{Root: root, Item: closed}); err != nil {
		t.Fatalf("closing one task = %v; want the other tasks left to other windows", err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("a window of one task read the whole queue %d times; want none", reads)
	}
	if !pathExists(filepath.Join(root, StateDone, other.ID)) {
		t.Fatal("a window of one task restored a task it does not watch")
	}

	t.Run("a crash leaves the moved task to recovery", func(t *testing.T) {
		moved := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-04-crashed")
		bystander := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-05-bystander")
		windows, err := beginTaskCompletionWindow(root, moved.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range []Item{moved, bystander} {
			if err := MoveTaskDir(root, task, StateDone); err != nil {
				t.Fatal(err)
			}
		}
		if err := windows.Abandon(); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileCompletionWindows([]string{root}); err != nil {
			t.Fatal(err)
		}
		if !pathExists(filepath.Join(root, StateInProgress, moved.ID)) {
			t.Fatal("recovery did not return the task a crashed close moved to done without a receipt")
		}
		if !pathExists(filepath.Join(root, StateDone, bystander.ID)) {
			t.Fatal("recovery of a window of one task moved a task it does not watch")
		}
	})

	for _, tc := range []struct {
		name, want string
		change     func(Item) error
	}{
		{"left done", "left done", func(task Item) error { return MoveTaskDir(root, task, StateInProgress) }},
		{"left the queue", "left the queue", func(task Item) error { return os.RemoveAll(task.Dir) }},
	} {
		t.Run("the archived task "+tc.name, func(t *testing.T) {
			task := taskWithCompletedChecklist(t, root, StateDone, "2026-01-06-"+strings.ReplaceAll(tc.name, " ", "-"))
			windows, err := beginTaskCompletionWindow(root, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if record := windows.windows[0].record; !slices.Equal(slices.Sorted(maps.Keys(record.Baseline)), []string{task.ID}) {
				t.Fatalf("baseline = %v; want only %s", record.Baseline, task.ID)
			}
			if err := tc.change(task); err != nil {
				t.Fatal(err)
			}
			if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("rejectAndClose = %v; want %q", err, tc.want)
			}
		})
	}
}

// Recovery classifies the candidates of every window it settles against each of them. A task
// outside a window of one task is not new to that window: the window that read the task judges
// it. Here a loop's window counted an archived task that was then edited, so recovery keeps it
// in done and reports the edit; it must not return it to in progress as an arrival.
func TestRecoveryLeavesATaskOutsideAOneTaskWindowToTheWindowThatReadIt(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "2026-01-01-archived")
	closing := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-02-closing")
	loop, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	one, err := beginTaskCompletionWindow(root, closing.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(archived.Dir, "late.log"), "changed\n")
	if err := loop.Abandon(); err != nil {
		t.Fatal(err)
	}
	if err := one.Abandon(); err != nil {
		t.Fatal(err)
	}
	err = ReconcileCompletionWindows([]string{root})
	if edited := OnlyBaselineMutations(err); !slices.Equal(edited, []string{archived.ID}) {
		t.Fatalf("recovery = %v; want only the edit of %s reported", err, archived.ID)
	}
	if !pathExists(filepath.Join(root, StateDone, archived.ID)) {
		t.Fatal("recovery took the edited archived task out of done")
	}
}

// A close refused before it wrote anything closes its window: there is nothing to recover, and the
// index stays at version 1, so an older Coop, a loop already running included, goes on. A window
// left behind once a close wrote (here abandoned, as a crash leaves it) carries the one-task
// version, which a Coop that reads no OnlyTask refuses instead of auditing the whole archive
// against the window's one-task baseline. Recovery settles it without touching another archived
// task, even one without a receipt, and the index is version 1 again.
func TestOneTaskWindowsKeepOlderCoopsOutOnlyWhileTheyMatter(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "2026-01-01-archived")
	closing := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-02-closing")
	held, err := lockLeaseAuthority(root, closing.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask("", root, closing); !errors.Is(err, ErrTaskLeased) {
		t.Fatalf("close of a leased task = %v; want ErrTaskLeased", err)
	}
	if err := unlockLeaseFile(held); err != nil {
		t.Fatal(err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(index.Windows) != 0 || indexVersion(t, root) != completionWindowVersion {
		t.Fatalf("after a refused close: %d windows, version %d; want none, version %d",
			len(index.Windows), indexVersion(t, root), completionWindowVersion)
	}

	windows, err := beginTaskCompletionWindow(root, closing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.Abandon(); err != nil {
		t.Fatal(err)
	}
	if version := indexVersion(t, root); version != completionWindowOneTaskVersion {
		t.Fatalf("with a window left behind the index is version %d; want %d", version, completionWindowOneTaskVersion)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateDone, archived.ID)) || !pathExists(closing.Dir) {
		t.Fatal("recovery of a one-task window moved a task")
	}
	if index, err = ReadCompletionWindowIndex(root); err != nil || len(index.Windows) != 0 {
		t.Fatalf("after recovery: %+v, %v; want no window", index.Windows, err)
	}
	if version := indexVersion(t, root); version != completionWindowVersion {
		t.Fatalf("after recovery the index is version %d; want %d", version, completionWindowVersion)
	}
}

// Removing a task deletes the dead one-task windows of its closes, which have nothing left to
// recover. A live close's window and another task's window stay, with OnlyTask intact: cleared, it
// would make the window judge the whole archive.
func TestRemovingATaskDeletesItsDeadOneTaskWindows(t *testing.T) {
	root := t.TempDir()
	removed := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-01-removed")
	other := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-02-other")
	for _, task := range []Item{removed, other} {
		windows, err := beginTaskCompletionWindow(root, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.Abandon(); err != nil {
			t.Fatal(err)
		}
	}
	live, err := beginTaskCompletionWindow(root, removed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := removeTaskFolderAndRecords(root, removed); !ok || err != nil {
		t.Fatalf("remove = %v, %v", ok, err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, record := range index.Windows {
		left = append(left, record.OnlyTask)
	}
	slices.Sort(left)
	if want := []string{removed.ID, other.ID}; !slices.Equal(left, want) {
		t.Fatalf("windows after remove watch %v; want %v (the live close and the other task)", left, want)
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatal(err)
	}
	if version := indexVersion(t, root); version != completionWindowVersion {
		t.Fatalf("after recovery the index is version %d; want %d", version, completionWindowVersion)
	}
}

// indexVersion is the version the completion-window index of root was written with.
func indexVersion(t *testing.T, root string) int {
	t.Helper()
	name, err := CompletionWindowIndexName(root)
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Version int `json:"version"`
	}
	if ok, err := readLeaseRecord(name, &index); err != nil || !ok {
		t.Fatalf("read index %s = %v, %v", name, ok, err)
	}
	return index.Version
}
