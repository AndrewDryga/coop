package box

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

type assignedTestWorker struct{ workerQueueStub }

func (*assignedTestWorker) Serve(context.Context, io.ReadWriter) error {
	return errors.New("unexpected task call")
}

func workerCheckoutFixture(t *testing.T) (RunSpec, string) {
	t.Helper()
	spec, head := rebaseFixture(t)
	base := filepath.Join(spec.Repo, ".coop", "task-executions", spec.ForkGeneration, strings.Repeat("c", 32))
	server := &assignedTestWorker{workerQueueStub{root: filepath.Join(base, "tasks"), outbox: filepath.Join(base, "proposals")}}
	spec.LoopQueues = []string{server.root}
	writeCopyFixture(t, filepath.Join(server.root, "README.md"), "original tasks")
	writeCopyFixture(t, filepath.Join(filepath.Dir(base), "other/tasks/private"), "other")
	if err := forkspace.Exclude(spec.Repo, ".coop/"); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.Exclude(spec.Repo, "scratch.local"); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(server.root, "10_in_progress/mine/task.md"), "original")
	writeCopyFixture(t, filepath.Join(server.outbox, "README.md"), "proposal")
	spec.TaskTools, spec.AssignedTask = server, "mine"
	spec.ActivityTask = &forkspace.ExecutionTaskRef{QueueID: strings.Repeat("a", 32), TaskID: strings.Repeat("b", 32), ID: "mine", Assignment: strings.Repeat("c", 32)}
	spec.RepoReadOnlyPaths = nil
	return spec, head
}

func TestWorkerCheckout(t *testing.T) {
	pinHome(t)
	spec, head := workerCheckoutFixture(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	g, attempt, err := NewForkWorkerCheckout(cfg, spec, head)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	attempt.gateCheckout = g
	if attempt.Workdir != spec.Repo || attempt.Repo == spec.Repo || attempt.executionWorkspace() != spec.Repo {
		t.Fatal("wrong assignment workspace")
	}
	roots, err := isolatedMountParents(attempt)
	if err != nil || !slices.Contains(roots, spec.Repo) || !slices.Contains(roots, spec.ActivityRepo) {
		t.Fatalf("unprotected source %v %v", roots, err)
	}
	dir := filepath.Join(".coop", "task-executions", spec.ForkGeneration, spec.ActivityTask.Assignment)
	for _, rel := range []string{dir + "/proposals/README.md", dir + "/tasks/README.md", dir + "/tasks/10_in_progress/mine/task.md", filepath.Dir(dir) + "/other/tasks/private", ".local", "alias"} {
		if _, err := os.Lstat(filepath.Join(g.Dir(), rel)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s: %v", rel, err)
		}
	}
	files, err := prepareWorkerTaskFiles(attempt, attempt.Workdir, t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer files.finish()
	server := spec.TaskTools.(*assignedTestWorker)
	writeCopyFixture(t, filepath.Join(server.root, "10_in_progress/mine/task.md"), "updated")
	if err := server.refresh(activeTaskState); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(files.mounts[0].Source, "10_in_progress/mine/task.md")); err != nil || string(got) != "updated" {
		t.Fatalf("stale task %q %v", got, err)
	}
	attempt.ActivityTask.Assignment = strings.Repeat("d", 32)
	if _, err := isolatedMountParents(attempt); err == nil {
		t.Fatal("accepted changed assignment")
	}
	attempt.ActivityTask.Assignment = strings.Repeat("c", 32)
	server.outbox = filepath.Join(spec.Repo, "other")
	if _, err := isolatedMountParents(attempt); err == nil {
		t.Fatal("accepted changed outbox")
	}
	attempt.TaskTools = nil
	if _, err := isolatedMountParents(attempt); err == nil {
		t.Fatal("accepted missing lease")
	}
}
