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
	"github.com/AndrewDryga/coop/internal/runtime"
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
	g, attempt, err := NewForkWorkerCheckout(cfg, runtime.Runtime{}, spec, head)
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

func TestWorkerDraftOwnership(t *testing.T) {
	pinHome(t)
	spec, head := workerCheckoutFixture(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	open := func(base string) (*GateCheckout, error) {
		g, _, err := NewForkWorkerCheckout(cfg, runtime.Runtime{}, spec, base)
		if err == nil {
			t.Cleanup(func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		return g, err
	}
	g, err := open(head)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open(head); err == nil {
		t.Fatal("concurrent worker admitted")
	}
	dir := g.Dir()
	putHostFile(t, dir, "work", "working", 0644)
	putHostFile(t, dir, ".git/MERGE_MSG", "merge", 0600)
	if err := g.ParkWorker(); err != nil {
		t.Fatal(err)
	}
	if _, err := open(strings.Repeat("a", len(head))); err == nil {
		t.Fatal("lost base admitted")
	}
	original := spec.ActivityTask.TaskID
	spec.ActivityTask.TaskID = strings.Repeat("f", 32)
	if _, err := open(head); err == nil {
		t.Fatal("replacement task inherited draft")
	}
	spec.ActivityTask.TaskID = original
	resume, err := open(head)
	if err != nil || resume.Dir() != dir {
		t.Fatalf("resume %v", err)
	}
	for path, want := range map[string]string{"work": "working", ".git/MERGE_MSG": "merge"} {
		if got, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(got) != want {
			t.Fatalf("lost %s: %q %v", path, got, err)
		}
	}
	if err := resume.ParkWorker(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := open(head); err == nil {
		t.Fatal("replacement directory inherited assignment")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"-saved", dir); err != nil {
		t.Fatal(err)
	}
	final, err := open(head)
	if err != nil {
		t.Fatal(err)
	}
	if err := final.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("retired draft remains: %v", err)
	}
}

func TestWorkerDraftServiceScope(t *testing.T) {
	pinHome(t)
	spec, head := workerCheckoutFixture(t)
	g, attempt, err := NewForkWorkerCheckout(&config.Config{ConfigDir: t.TempDir()}, runtime.Runtime{}, spec, head)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	attempt.gateCheckout = g
	service := RunSpec{Repo: g.dir, IsolatedParent: spec.ActivityRepo}
	base := filepath.Dir(g.dir)
	check := func(src string, scope gateMountScope) error {
		return validateAuthorityMounts(t.Context(), service, []string{"-v", src + ":/payload"}, "", nil, authorityMountAllowlist{privateRoots: []string{base}, serviceScope: scope})
	}
	if err := check(filepath.Join(g.dir, "build"), attempt.gateMounts()); err != nil {
		t.Fatal(err)
	}
	if err := check(filepath.Join(g.dir, "build"), gateMountScope{}); err == nil {
		t.Fatal("unrelated service inherited worker mounts")
	}
	for _, src := range []string{base, filepath.Join(base, workerDraftFile), spec.Repo, spec.ActivityRepo} {
		if err := check(src, attempt.gateMounts()); err == nil {
			t.Fatalf("covered privileged mount %q", src)
		}
	}
}

func TestWorkerDraftOwnerWriteFailure(t *testing.T) {
	pinHome(t)
	spec, head := workerCheckoutFixture(t)
	g, _, err := NewForkWorkerCheckout(&config.Config{ConfigDir: t.TempDir()}, runtime.Runtime{}, spec, head)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	d := g.draft
	if err := d.state.Rename(workerDraftFile, "original"); err != nil {
		t.Fatal(err)
	}
	if err := d.state.Mkdir(workerDraftFile, 0700); err != nil {
		t.Fatal(err)
	}
	owner := [2]string{"daemon", "id"}
	if err := d.setOwner(owner); err == nil || d.record.Owner != [2]string{} {
		t.Fatal("failed launch made the next one skip recording its owner")
	}
	if err := d.state.Remove(workerDraftFile); err != nil {
		t.Fatal(err)
	}
	if err := d.state.Rename("original", workerDraftFile); err != nil {
		t.Fatal(err)
	}
	if err := d.setOwner(owner); err != nil {
		t.Fatal(err)
	}
	if err := d.retire(); err != nil {
		t.Fatal(err)
	}
}
