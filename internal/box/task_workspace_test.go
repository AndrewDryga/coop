package box

import (
	"os"
	"path/filepath"
	"testing"
)

type workerQueueStub struct {
	TaskToolServer
	root, outbox                 string
	draft                        string
	check, refresh, showProposal func(string) error
}

func (s *workerQueueStub) WorkerQueues() ([]string, string, string, string) {
	return []string{s.root}, s.root, "mine", s.outbox
}
func (s *workerQueueStub) StartOutputs(draft string, check, refresh, showProposal func(string) error) (func() error, error) {
	s.draft, s.check, s.refresh, s.showProposal = draft, check, refresh, showProposal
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

func TestWorkerQueueOutbox(t *testing.T) {
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	outbox := filepath.Join(repo, ".agent", "proposals")
	writeCopyFixture(t, filepath.Join(queue, activeTaskState, "mine", "task.md"), "assigned")
	const old = "11111111111111111111111111111111.json"
	const next = "22222222222222222222222222222222.json"
	const hidden = "33333333333333333333333333333333.json"
	for _, name := range []string{old, "unrelated.json"} {
		writeCopyFixture(t, filepath.Join(outbox, name), name)
	}
	writeCopyFixture(t, filepath.Join(outbox, ".coopignore"), hidden+"\n")
	server := &workerQueueStub{root: queue, outbox: outbox}
	spec := RunSpec{Repo: repo, TaskTools: server}
	files, err := prepareWorkerTaskFiles(spec, "/workspace", t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files.mounts) != 5 || files.mounts[1].Target != "/workspace/.agent/proposals" || !files.mounts[1].RO || files.mounts[1].Source == outbox {
		t.Fatalf("outbox mounts: %+v", files.mounts)
	}
	view := files.mounts[1].Source
	if names := folderNames(t, view); len(names) != 1 || names[0] != old {
		t.Fatal(names)
	}
	for _, name := range []string{next, hidden} {
		writeCopyFixture(t, filepath.Join(outbox, name), name)
	}
	if err := server.showProposal(next); err != nil {
		t.Fatal(err)
	}
	if err := server.refresh(activeTaskState); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(view, next)) != next {
		t.Fatal("new proposal not visible")
	}
	for _, name := range []string{hidden, "../" + next, "unrelated.json"} {
		if err := server.showProposal(name); err == nil {
			t.Fatalf("unexpected proposal %s", name)
		}
	}
	if names := folderNames(t, view); len(names) != 2 {
		t.Fatal(names)
	}
	if err := files.finish(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{queue, filepath.Dir(queue), t.TempDir()} {
		server.outbox = bad
		if _, err := prepareWorkerTaskFiles(spec, "/workspace", t.TempDir(), nil, nil); err == nil {
			t.Fatalf("accepted outbox %s", bad)
		}
	}
}
