package forkspace

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The daily pass removes a records folder of unheld lock files alone, and in a folder with records
// only the unheld lock files, a day old, of forks that have no record there. It keeps a lock a
// process holds, a fork's lock beside its records or reservation, a new lock, a companion snapshot
// lock, and every record.
func TestSweepForkRecordsRemovesOnlyUnusedLocks(t *testing.T) {
	t.Setenv(PrivateStateRootEnv, t.TempDir())
	root, err := PrivateStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-2 * emptyRecordsAge)
	folder := func(path string) string { return filepath.Join(root, "forks", forkRecordsKeyOf(path)) }
	locksOnly, records := folder("/locks/only"), folder("/with/records")
	writeGoneRecord(t, filepath.Join(locksOnly, "remote-a.lock"), "")
	for _, name := range []string{"live.lock", "live.generation.json", "gone.lock", "remote-b.lock", "held.lock",
		"fresh.lock", "reserved.lock", "reservations/reserved.abc.json", CompanionSnapshotLockPrefix + "x.lock"} {
		writeGoneRecord(t, filepath.Join(records, name), "")
	}
	for _, path := range []string{filepath.Join(locksOnly, "remote-a.lock"), locksOnly,
		filepath.Join(records, "live.lock"), filepath.Join(records, "gone.lock"), filepath.Join(records, "remote-b.lock"),
		filepath.Join(records, "held.lock"), filepath.Join(records, "reserved.lock"), filepath.Join(records, CompanionSnapshotLockPrefix+"x.lock")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	held, err := os.Open(filepath.Join(records, "held.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	removed, err := SweepForkRecords(100, now)
	if err != nil || removed != 3 {
		t.Fatalf("removed %d, %v; want the folder of locks and two unused locks", removed, err)
	}
	for _, path := range []string{locksOnly, filepath.Join(records, "gone.lock"), filepath.Join(records, "remote-b.lock")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s was kept", path)
		}
	}
	for _, name := range []string{"live.lock", "live.generation.json", "held.lock", "fresh.lock", "reserved.lock",
		"reservations/reserved.abc.json", CompanionSnapshotLockPrefix + "x.lock"} {
		if _, err := os.Lstat(filepath.Join(records, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}
