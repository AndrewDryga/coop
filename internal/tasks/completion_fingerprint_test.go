package tasks

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// A window opens and closes over the whole archive for every loop attempt, and binds each archived
// task by its files' metadata: it opens no task.md, so one nobody can read does not stop it. It still
// finds every change below an archived folder, and reads the tasks it returns in full.
func TestCompletionWindowFindsChangesWithoutReadingTheArchive(t *testing.T) {
	root := writeArchivedQueue(t, 8)
	path := func(id, rel string) string { return filepath.Join(root, StateDone, id, rel) }
	writeTaskFile(t, path("done-0002", "artifacts/deep/log.txt"), "one\n")
	writeTaskFile(t, path("done-0004", "artifacts/gone.txt"), "one\n")
	if err := os.Chmod(path("done-0000", "task.md"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path("done-0000", "task.md"), 0o644) })

	baseline, err := snapshotDoneCompletions(root, "")
	if err != nil {
		t.Fatalf("window over an archived task nobody can read: %v", err)
	}
	if len(baseline) != 8 {
		t.Fatalf("baseline holds %d tasks, want 8", len(baseline))
	}
	if changed, err := changedDoneCompletions(root, baseline, ""); err != nil || len(changed) != 0 {
		t.Fatalf("untouched archive = %v, %v", changed, err)
	}

	// The same size, and the modification time put back: only the change time tells.
	inPlace := path("done-0001", "task.md")
	before, err := os.Stat(inPlace)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, inPlace, "# DONE-0001\n\n- [x] done\n")
	if err := os.Chtimes(inPlace, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, path("done-0002", "artifacts/deep/log.txt"), "two\n")
	writeTaskFile(t, path("done-0003", "added.txt"), "new\n")
	if err := os.Remove(path("done-0004", "artifacts/gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, StateTodo, "todo-0"), filepath.Join(root, StateDone, "todo-0")); err != nil {
		t.Fatal(err)
	}
	changed, err := changedDoneCompletions(root, baseline, "")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, task := range changed {
		ids = append(ids, task.Item.ID)
		if task.Item.skimmed || len(task.Item.Subtasks) != 1 {
			t.Errorf("%s came back without its text: %+v", task.Item.ID, task.Item)
		}
	}
	if want := []string{"done-0001", "done-0002", "done-0003", "done-0004", "todo-0"}; !slices.Equal(ids, want) {
		t.Errorf("changed = %v, want %v", ids, want)
	}
}

// Windows and pending reviews keep tree digests across co:op versions, so the walk must give exactly
// the entries, in the order, that a plain fs.WalkDir of the folder gives.
func TestCompletionTreeKeepsItsRecordedOrder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateDone, "task-a")
	for _, name := range []string{"task.md", "artifacts/a/b/c.txt", "artifacts/a-1.txt", "artifacts/a.txt", "with space/é.txt", ".hidden/x"} {
		writeTaskFile(t, filepath.Join(dir, name), name)
	}
	if err := os.Symlink("artifacts", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	var want []completionTreeEntry
	if err := fs.WalkDir(os.DirFS(dir), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return err
		}
		info, err := os.Lstat(filepath.Join(dir, rel))
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		sec, nsec := statChangeTime(stat)
		want = append(want, completionTreeEntry{rel: rel, mode: uint32(info.Mode()), size: info.Size(), inode: uint64(stat.Ino), sec: sec, nsec: nsec})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := PendingTaskFingerprint(Item{ID: "task-a", State: StateDone, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.walk, want) || len(want) != 13 {
		t.Errorf("walk = %+v\nwant %+v", got.walk, want)
	}
	if err := os.Symlink("task-a", filepath.Join(root, StateDone, "task-b")); err != nil {
		t.Fatal(err)
	}
	if _, err := PendingTaskFingerprint(Item{ID: "task-b", Dir: filepath.Join(root, StateDone, "task-b")}); err == nil {
		t.Error("a task folder that is a link was fingerprinted")
	}
}

// Several stopped loops leave a window each. Recovery compares them all against one pass over the
// archive before it locks the changed tasks and one after, not two passes for each window.
func TestDeadWindowRecoverySharesArchivePasses(t *testing.T) {
	root := writeArchivedQueue(t, 4)
	const dead = 4
	for range dead {
		windows, err := BeginCompletionWindows([]string{root})
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.Abandon(); err != nil {
			t.Fatal(err)
		}
	}
	// One task changed after every window, and one moved to done with no receipt.
	writeTaskFile(t, filepath.Join(root, StateDone, "done-0001", "added.txt"), "new\n")
	if err := os.Rename(filepath.Join(root, StateTodo, "todo-0"), filepath.Join(root, StateDone, "todo-0")); err != nil {
		t.Fatal(err)
	}
	before := TaskTreeReads()
	err := ReconcileCompletionWindows([]string{root})
	reads := TaskTreeReads() - before
	if ids := OnlyBaselineMutations(err); !slices.Equal(ids, []string{"done-0001"}) {
		t.Fatalf("recovery = %v, want done-0001 reported as changed", err)
	}
	if task, ok := mustCurrentTask(t, root, "todo-0"); !ok || task.State != StateInProgress {
		t.Errorf("the task moved to done without a receipt = %+v, want it back in progress", task)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil || len(index.Windows) != 0 {
		t.Errorf("windows left = %v, %v", index.Windows, err)
	}
	// Each window also looks once for tasks that left done.
	if want := int64(2 + dead); reads != want {
		t.Errorf("recovery of %d windows read the queue %d times, want %d", dead, reads, want)
	}
}
