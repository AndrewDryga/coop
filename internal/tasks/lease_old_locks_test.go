package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop tasks rm --old-locks previews, refuses without a person or --yes, and then deletes only the
// empty, unheld lock files at least a day old that no record names. It needs no project: the registry is host-wide.
func TestRemoveOldLeaseLocks(t *testing.T) {
	registry := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, registry)
	outside := t.TempDir()
	september := time.Date(2026, 9, 3, 12, 0, 0, 0, time.Local)
	age := func(path string, when time.Time) string {
		t.Helper()
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write := func(dir, name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return age(path, september)
	}
	key := func(id string) string { return leaseKeyOf("/gone/september/.agent/tasks", id) }
	old := []string{write(registry, key("a")+".lock", ""), write(registry, key("b")+".lock", "")}
	held := write(registry, key("held")+".lock", "")
	fresh := age(write(registry, key("fresh")+".lock", ""), time.Now()) // created and about to be taken
	kept := []string{
		held, fresh,
		write(registry, key("full")+".lock", "a receipt"),
		write(registry, key("reopen")+".lock", ""), write(registry, key("reopen")+".reopen.json", "{}\n"),
		write(registry, "notakey.lock", ""),
		write(registry, key("c")+".lock.bak", ""),
	}
	target := write(outside, key("target")+".lock", "")
	link := filepath.Join(registry, key("link")+".lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, link, target)
	_, leasedKey := leasedQueue(t, t.TempDir(), "live", "task-a") // has its identity record
	kept = append(kept, age(filepath.Join(registry, leasedKey+".lock"), september))

	lock, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	cfg := &config.Config{RepoOverride: t.TempDir()} // not a project
	run := func(args ...string) (string, int, error) {
		var code int
		var err error
		out := captureStderr(t, func() { code, err = CmdTasks(Host{}, cfg, append([]string{"rm", "--old-locks"}, args...)) })
		return out, code, err
	}
	exists := func(paths []string) {
		t.Helper()
		for _, path := range paths {
			if _, err := os.Lstat(path); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}

	preview, code, err := run()
	if code != 2 || err == nil {
		t.Fatalf("without a terminal or --yes = (%d, %v), want a refusal", code, err)
	}
	for _, want := range []string{"Delete 3 empty lock files that name no task", registry, key("a")[:16], "Created:  2026-09-03 to 2026-09-03"} {
		if !strings.Contains(preview, want) {
			t.Errorf("the preview lacks %q:\n%s", want, preview)
		}
	}
	exists(append(old, kept...))

	restore := ui.AnswerConfirmationsFrom(strings.NewReader("n\n"))
	_, code, err = run()
	restore()
	if code != 1 || err == nil {
		t.Fatalf("answered no = (%d, %v), want 1", code, err)
	}
	exists(append(old, kept...))

	out, code, err := run("--yes")
	if code != 0 || err != nil {
		t.Fatalf("--yes = (%d, %v)", code, err)
	}
	for _, path := range old {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s was kept: %v", path, err)
		}
	}
	exists(kept)
	if !strings.Contains(out, "Deleted 2 lock files") || !strings.Contains(out, "Kept 1 lock file: held") {
		t.Errorf("the result lacks the counts:\n%s", out)
	}
}

func TestRemoveOldLeaseLocksArguments(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	cfg := &config.Config{RepoOverride: t.TempDir()}
	for _, args := range [][]string{
		{"rm", "--old-locks", "--all-done"},
		{"rm", "--old-locks", "some-task"},
		{"--tasks", ".agent/tasks", "rm", "--old-locks"},
	} {
		if code, err := CmdTasks(Host{}, cfg, args); code != 2 || err == nil {
			t.Errorf("%v = (%d, %v), want a usage error", args, code, err)
		}
	}
	var code int
	var err error
	out := captureStderr(t, func() { code, err = CmdTasks(Host{}, cfg, []string{"rm", "--old-locks"}) })
	if code != 0 || err != nil || !strings.Contains(out, "No old lock files to delete.") {
		t.Errorf("an empty registry = (%d, %v):\n%s", code, err, out)
	}
}

// A folder's run lock is empty and names no task, so only its own record keeps it from the removal
// of old locks: taking it writes that record, and the lock stays however old it is.
func TestOldLockRemovalKeepsARunLock(t *testing.T) {
	registry := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, registry)
	folder := t.TempDir()
	file, err := lockLoopRun(folder, true, syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(file); err != nil {
		t.Fatal(err)
	}
	locks, err := filepath.Glob(filepath.Join(registry, "*.lock"))
	if err != nil || len(locks) != 1 {
		t.Fatalf("run locks = %v, %v", locks, err)
	}
	key := strings.TrimSuffix(filepath.Base(locks[0]), ".lock")
	if _, err := os.Stat(filepath.Join(registry, key+loopRunMarkSuffix)); err != nil {
		t.Fatalf("the run lock has no record of its own: %v", err)
	}
	september := time.Date(2026, 9, 3, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(locks[0], september, september); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	found, err := findOldLeaseLocks(root, time.Now())
	if err != nil || len(found) != 0 {
		t.Fatalf("old locks listed = %v, %v", found, err)
	}
	// Asked for by key all the same, as after a listing made before the record was written.
	if gone, err := removeOldLeaseLock(root, key, time.Now()); err != nil || gone {
		t.Fatalf("removed a run lock: %v, %v", gone, err)
	}
	// A run lock from before the record is removed while unheld; its next holder then locks the
	// file that is there, not the one that went.
	if err := os.Remove(filepath.Join(registry, key+loopRunMarkSuffix)); err != nil {
		t.Fatal(err)
	}
	if gone, err := removeOldLeaseLock(root, key, time.Now()); err != nil || !gone {
		t.Fatalf("an unheld old lock stayed: %v, %v", gone, err)
	}
	again, err := lockLoopRun(folder, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLeaseFile(again)
	held, err := again.Stat()
	if err != nil {
		t.Fatal(err)
	}
	linked, err := os.Lstat(locks[0])
	if err != nil || !os.SameFile(held, linked) {
		t.Fatalf("the run lock held is not the file its name has: %v", err)
	}
}
