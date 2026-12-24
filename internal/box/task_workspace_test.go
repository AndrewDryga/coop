package box

import (
	"os"
	"path/filepath"
	"testing"
)

type workerQueueStub struct {
	TaskToolServer
	root           string
	draft          string
	check, refresh func(string) error
}

func (s *workerQueueStub) WorkerQueues() ([]string, string, string) {
	return []string{s.root}, s.root, "mine"
}
func (s *workerQueueStub) StartOutputs(draft string, check, refresh func(string) error) (func() error, error) {
	s.draft, s.check, s.refresh = draft, check, refresh
	return func() error { return nil }, nil
}

func TestWorkerQueueVisibilityAndRefresh(t *testing.T) {
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent/tasks")
	task := "10_in_progress/mine"
	write := func(path, body string) { t.Helper(); writeCopyFixture(t, filepath.Join(queue, path), body) }
	write(task+"/task.md", "one")
	write(task+"/decision.md", "old")
	write("00_todo/other/task.md", "other")
	write(task+"/artifacts/.coopignore", "private.txt\n")
	for _, name := range []string{".env", "private.txt", "hidden/file", "ordinary"} {
		write(task+"/artifacts/"+name, name)
	}
	server := &workerQueueStub{root: queue}
	spec := RunSpec{Repo: repo, TaskTools: server}
	private := []Mount{{Target: filepath.Join("/workspace/.agent/tasks", task, "artifacts/hidden")}}
	files, err := prepareWorkerTaskFiles(spec, "/workspace", t.TempDir(), nil, private)
	if err != nil {
		t.Fatal(err)
	}
	if len(files.mounts) != 4 || !files.mounts[0].RO {
		t.Fatalf("mounts %v", files.mounts)
	}
	view := files.mounts[0].Source
	for _, name := range []string{".env", "private.txt", "hidden/file"} {
		if _, err := os.Lstat(filepath.Join(server.draft, "artifacts", name)); !os.IsNotExist(err) {
			t.Fatalf("%s visible: %v", name, err)
		}
		if err := server.check("artifacts/" + name); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	if err := server.check("artifacts/.coopignore"); err == nil {
		t.Fatal("accepted policy replacement")
	}
	if err := server.check("artifacts/sub/new"); err != nil {
		t.Fatal(err)
	}
	if err := server.check("artifacts/ordinary"); err != nil {
		t.Fatal(err)
	}
	write(task+"/artifacts/.coopignore", "private.txt\nordinary\n")
	if err := server.check("artifacts/ordinary"); err == nil {
		t.Fatal("ignored policy change")
	}
	write(task+"/task.md", "two")
	if err := os.Remove(filepath.Join(queue, task, "decision.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(queue, "00_todo/other"), filepath.Join(queue, "10_in_progress/other")); err != nil {
		t.Fatal(err)
	}
	write("00_todo/new/task.md", "added")
	if err := server.refresh(activeTaskState); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{task + "/task.md": "two", "00_todo/new/task.md": "added", "10_in_progress/other/task.md": "other"} {
		if got, err := os.ReadFile(filepath.Join(view, path)); err != nil || string(got) != want {
			t.Fatalf("%s %q %v", path, got, err)
		}
	}
	for _, path := range []string{"00_todo/other", task + "/decision.md"} {
		if _, err := os.Lstat(filepath.Join(view, path)); !os.IsNotExist(err) {
			t.Fatalf("stale %s %v", path, err)
		}
	}
}
