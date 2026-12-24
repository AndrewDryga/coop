package forkspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateObjectsUpgrade(t *testing.T) {
	repo := committedSetupRepo(t)
	gitIn(t, repo, "tag", "base")
	gitIn(t, repo, "repack", "-ad")
	gitIn(t, repo, "commit", "--allow-empty", "-qm", "loose")
	ws, err := Setup(repo, "work")
	if err != nil {
		t.Fatal(err)
	}
	id := ensureTestGeneration(t, repo, "work")
	type original struct {
		path string
		info os.FileInfo
	}
	var originals []original
	// Recreate a pre-upgrade fork, including both packed and loose data.
	err = filepath.WalkDir(filepath.Join(repo, ".git", "objects"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		to := filepath.Join(ws, rel)
		if err := os.Remove(to); err != nil {
			return err
		}
		if err := os.Link(path, to); err != nil {
			return err
		}
		info, err := os.Stat(path)
		originals = append(originals, original{to, info})
		return err
	})
	if err != nil || len(originals) < 3 {
		t.Fatalf("prepare old clone: %d objects, %v", len(originals), err)
	}
	readme := filepath.Join(ws, "README.md")
	if err := os.WriteFile(readme, []byte("staged\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ws, "add", "README.md")
	if err := os.WriteFile(readme, []byte("unstaged\n"), 0644); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		return GitOut(ws, "show-ref") + "\n" + GitOut(ws, "diff", "--cached") + "\n" + GitOut(ws, "diff")
	}
	before := snapshot()
	active, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionForkACP, Workspace: ws, Fork: &id, SourceID: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if err := PrepareForkObjects(ws); err == nil {
		t.Error("upgraded a running fork")
	}
	if err := EndExecution(repo, active); err != nil {
		t.Fatal(err)
	}
	for _, original := range originals {
		if got, err := os.Stat(original.path); err != nil || !os.SameFile(got, original.info) {
			t.Fatal("changed active object", err)
		}
	}
	// Simulate an interrupted attempt with one complete copy but no marker.
	first := originals[0].path
	dir, err := os.Open(filepath.Dir(first))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	state, err := openExistingStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	temp := privateObjectsKey(id) + ".copy"
	if err := detachForkObject(dir, filepath.Base(first), state, temp); err != nil {
		t.Fatal(err)
	}
	partial, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(StateDir(repo), temp)
	if err := os.WriteFile(leftover, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	ctrl, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionForkLoop, Role: ExecutionRoleController, Workspace: ws, Fork: &id, SourceID: "controller"})
	if err != nil {
		t.Fatal(err)
	}
	defer EndExecution(repo, ctrl)
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover migration data: %v", err)
	}
	if err := PrepareForkObjects(ws); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(first); err != nil || !os.SameFile(got, partial) {
		t.Fatal("retried completed copy", err)
	}
	for _, original := range originals {
		got, err := os.Stat(original.path)
		if err != nil || os.SameFile(got, original.info) || got.Mode() != original.info.Mode() || got.ModTime().UnixMicro() != original.info.ModTime().UnixMicro() {
			t.Fatalf("object %s: %v, %v, %v", original.path, original.info, got, err)
		}
	}
	if snapshot() != before {
		t.Fatal("fork refs, staging or worktree changed")
	}
	gitIn(t, repo, "fsck", "--full")
	gitIn(t, ws, "fsck", "--full")
}

func TestPrivateObjectsRefuseChangedOrLockedFile(t *testing.T) {
	path := t.TempDir()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := os.WriteFile(filepath.Join(path, "object"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(path, "object"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(path, "object"), filepath.Join(path, "object.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "object"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkForkObject(dir, "object", info); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatal("missed replaced file", err)
	}
	if err := detachForkObject(dir, "object.lock", dir, "copy"); err == nil {
		t.Error("replaced a Git lock")
	}
}
