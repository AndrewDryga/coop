package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// leasedQueue makes a queue at parent/name/.agent/tasks and takes and releases the lease lock of
// task id there, with its lease metadata and last-holder record, and returns the queue and the key.
func leasedQueue(t *testing.T, parent, name, id string) (root, key string) {
	t.Helper()
	root = filepath.Join(parent, name, ".agent", "tasks")
	if err := os.MkdirAll(filepath.Join(root, "00_todo", id), 0o755); err != nil {
		t.Fatal(err)
	}
	authority, err := lockLeaseAuthority(root, id, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	meta := taskLeaseMetadata{Version: leaseMetadataVersion, Provider: "claude"}
	if err := writeLeaseAuthorityMetadata(root, id, meta); err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseHolderRecord(root, id, meta); err != nil {
		t.Fatal(err)
	}
	if key, err = LeaseAuthorityKey(root, id); err != nil {
		t.Fatal(err)
	}
	return root, key
}

// The daily pass removes the lease records of a queue whose repository is gone. It keeps a live
// task's lock, the lock of a task removed from a queue that still exists (a task of that id can come
// back there, and a done task's lock carries its completion receipt, which a probe of the queue's
// archive must not find busy), a gone queue's lock a process still holds, the records of a queue
// whose whole parent folder is gone (a disk that is not attached looks the same), and a lock from
// before identity records.
func TestSweepGoneLeaseRecordsRemovesOnlyGoneQueues(t *testing.T) {
	registry := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, registry)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "other-work.txt"), []byte("kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, gone := leasedQueue(t, parent, "gone", "task-a")
	live, liveKey := leasedQueue(t, parent, "live", "task-b")
	_, removedTaskKey := leasedQueue(t, parent, "live", "task-c")
	if err := os.RemoveAll(filepath.Join(live, "00_todo", "task-c")); err != nil {
		t.Fatal(err)
	}
	heldRoot, held := leasedQueue(t, parent, "held", "task-d")
	orphanParent := filepath.Join(parent, "scratch")
	_, orphan := leasedQueue(t, orphanParent, "repo", "task-e")
	for _, dir := range []string{filepath.Join(parent, "gone"), filepath.Join(parent, "held"), orphanParent} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := lockLeaseAuthority(heldRoot, "task-d", false, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLeaseFile(lock)
	old := filepath.Join(registry, leaseKeyOf("/no/such/queue", "old")+".lock")
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := SweepGoneLeaseRecords(100)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v; want the gone queue's records alone", removed, err)
	}
	for _, suffix := range []string{".lock", ".json", ".holder.json", ".task.json"} {
		if _, err := os.Lstat(filepath.Join(registry, gone+suffix)); !os.IsNotExist(err) {
			t.Errorf("the gone queue's %s was kept", suffix)
		}
		for _, key := range []string{liveKey, removedTaskKey, held, orphan} {
			if _, err := os.Lstat(filepath.Join(registry, key+suffix)); err != nil {
				t.Errorf("%s%s was removed: %v", key, suffix, err)
			}
		}
	}
	if _, err := os.Lstat(old); err != nil {
		t.Errorf("a lock with no identity record was removed: %v", err)
	}
}

// A registry can hold more live records than one pass looks at. Later passes look at others, so a gone
// queue's records go wherever their key sorts.
func TestSweepGoneLeaseRecordsReachesEveryRecord(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, gone := leasedQueue(t, parent, "gone", "task-a")
	for i, first := 0, false; !first; i++ { // until a live record sorts before the gone one
		_, live := leasedQueue(t, parent, "live", fmt.Sprintf("task-%d", i))
		first = live < gone
	}
	if err := os.RemoveAll(filepath.Join(parent, "gone")); err != nil {
		t.Fatal(err)
	}
	removed := 0
	for range 10_000 {
		if removed, err = SweepGoneLeaseRecords(1); err != nil {
			t.Fatal(err)
		} else if removed == 1 {
			return
		}
	}
	t.Error("no pass reached the gone queue's records")
}

// A lock unlinked between its open and its flock is not the task's lock any more: the acquire takes
// the file the name holds now, so two processes never hold different inodes under one name.
func TestLeaseLockIsTakenAgainWhenItsFileWasUnlinked(t *testing.T) {
	registry := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, registry)
	root := filepath.Join(t.TempDir(), ".agent", "tasks")
	key, err := LeaseAuthorityKey(root, "task-a")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(registry, key+".lock")
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlinked := false
	file, err := lockLeaseAuthorityWith(root, "task-a", true, func(f *os.File) error {
		if !unlinked {
			unlinked = true
			if err := os.Remove(name); err != nil {
				return err
			}
		}
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLeaseFile(file)
	held, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	linked, err := os.Lstat(name)
	if err != nil || !os.SameFile(held, linked) {
		t.Fatalf("the lock held is not the file named %s (%v)", name, err)
	}
	if _, err := os.Lstat(filepath.Join(registry, key+".task.json")); err != nil {
		t.Fatalf("the lock has no identity record: %v", err)
	}
}

func TestSweepOnlyEmptyIdleUnidentifiedLeaseLocks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, dir)
	root, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	old := time.Now().Add(-48 * time.Hour)
	paths := map[string]string{}
	for _, kind := range []string{"empty", "receipt", "shared", "exclusive", "sibling", "young", "unknown", "link"} {
		key := leaseKeyOf(dir, kind)
		if kind == "unknown" {
			key = "other"
		}
		path := filepath.Join(root.Name(), key+".lock")
		paths[kind] = path
		if kind == "link" {
			if err := os.Symlink(paths["receipt"], path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		body := ""
		if kind == "receipt" {
			body = "trusted completion"
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if kind != "young" {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
		if kind == "shared" || kind == "exclusive" {
			how := syscall.LOCK_SH
			if kind == "exclusive" {
				how = syscall.LOCK_EX
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
		}
		if kind == "sibling" {
			if err := os.WriteFile(filepath.Join(root.Name(), key+".reopen.json"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n, err := SweepGoneLeaseRecords(100); n != 1 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	for kind, path := range paths {
		if _, err := os.Lstat(path); os.IsNotExist(err) != (kind == "empty") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}
