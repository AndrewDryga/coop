package box

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	// Like TaskLease.PrepareOutputs, supply even empty folders before the
	// runtime resolves the bind sources. Apple never creates them for us.
	for _, name := range []string{"artifacts", "screenshots", "tmp"} {
		if err := os.Mkdir(filepath.Join(draft, name), 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	s.draft, s.check, s.refresh, s.showProposal = draft, check, refresh, showProposal
	return func() error { return nil }, nil
}

func TestWorkerQueueRetiresNotesWithoutMovingMounts(t *testing.T) {
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent/tasks")
	active := filepath.Join(activeTaskState, "mine")
	notes := []string{"task.md", "log.md", "state.md", "decision.md", "spec.md"}
	for _, name := range notes {
		writeCopyFixture(t, filepath.Join(queue, active, name), name)
	}
	server := &workerQueueStub{root: queue}
	files, err := prepareWorkerTaskFiles(RunSpec{Repo: repo, TaskTools: server}, "/workspace", t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	view := files.mounts[0].Source
	slots := make(map[string]os.FileInfo)
	for _, name := range []string{"tmp", "artifacts", "screenshots"} {
		path := filepath.Join(view, active, name)
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			t.Fatalf("output %s: %v", name, err)
		}
		slots[path] = info
	}
	if err := os.Mkdir(filepath.Join(queue, "99_done"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(queue, active), filepath.Join(queue, "99_done/mine")); err != nil {
		t.Fatal(err)
	}
	if err := server.refresh("99_done"); err != nil {
		t.Fatal(err)
	}
	for _, name := range notes {
		if _, err := os.Lstat(filepath.Join(view, active, name)); !os.IsNotExist(err) {
			t.Errorf("stale %s: %v", name, err)
		}
		if b, err := os.ReadFile(filepath.Join(view, "99_done/mine", name)); err != nil || string(b) != name {
			t.Errorf("archived %s: %q %v", name, b, err)
		}
	}
	for path, before := range slots {
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) {
			t.Errorf("mountpoint changed at %s: %v", path, err)
		}
	}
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
	for _, m := range files.mounts[1:] {
		name := filepath.Base(m.Target)
		info, err := os.Lstat(m.Source)
		if err != nil || !info.IsDir() || m.RO || m.Source != filepath.Join(server.draft, name) {
			t.Fatalf("missing private output mount %+v: %v", m, err)
		}
		if name != "artifacts" {
			if _, err := os.Lstat(filepath.Join(queue, task, name)); !os.IsNotExist(err) {
				t.Fatalf("created original %s: %v", name, err)
			}
		}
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

// A queue copy leaves hidden files out, and a cover for one of them has no mount point there: Docker
// refused to start any box whose task folders held a secret-looking file.
func TestQueueCopyDropsCoversOfFilesItLeavesOut(t *testing.T) {
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent/tasks")
	for _, name := range []string{
		"99_done/old/task.md", "99_done/old/artifacts/run/ca.pem", "99_done/old/artifacts/.coopignore",
		"00_todo/next/task.md", "00_todo/next/.env", "10_in_progress/mine/task.md", "10_in_progress/mine/artifacts/.env",
		"10_in_progress/mine/artifacts/.coopignore", "10_in_progress/mine/artifacts/secrets/key.pem",
	} {
		writeCopyFixture(t, filepath.Join(queue, name), "private.txt\n")
	}
	writeCopyFixture(t, filepath.Join(repo, ".env"), "x")
	at := func(name string) string { return filepath.Join("/workspace/.agent/tasks", name) }
	mounts := []Mount{
		{Kind: Bind, Source: repo, Target: "/workspace"},
		{Kind: Decoy, Target: "/workspace/.env"},
		{Kind: Decoy, Target: at("99_done/old/artifacts/run/ca.pem")},
		{Kind: Policy, Target: at("99_done/old/artifacts/.coopignore")},
		{Kind: Decoy, Target: at("00_todo/next/.env")},
		{Kind: Decoy, Target: at("10_in_progress/mine/artifacts/.env")},
		{Kind: DirDecoy, Target: at("10_in_progress/mine/artifacts/gone")},
		{Kind: Policy, Target: at("10_in_progress/mine/artifacts/.coopignore")},
	}
	files, err := prepareWorkerTaskFiles(RunSpec{Repo: repo, TaskTools: &workerQueueStub{root: queue}}, "/workspace", t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, m := range withoutAbsentCovers(mounts, files.mounts) {
		kept = append(kept, m.Target)
	}
	want := []string{"/workspace", "/workspace/.env", at("10_in_progress/mine/artifacts/.coopignore")}
	if !slices.Equal(kept, want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}
	if len(mounts) != 8 || mounts[2].Target != at("99_done/old/artifacts/run/ca.pem") {
		t.Fatalf("changed the caller's plan: %v", mounts)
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

func prepareWorkerTaskFiles(spec RunSpec, workdir, parent string, mounts, private []Mount) (*workerTaskFiles, error) {
	snapshot, err := snapshotWorkerTasks(context.Background(), spec, workdir, parent, private)
	if err != nil || snapshot == nil {
		return nil, err
	}
	return snapshot.activate(mounts)
}
