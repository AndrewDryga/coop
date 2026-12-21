package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// isolateServiceState gives the test a service state root of its own, so a sweep sees only its records.
func isolateServiceState(t *testing.T) {
	t.Helper()
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
}

// launchedRepo makes a checkout with a hidden .env in a folder that keeps another entry, launches it so
// its record is written, and returns the checkout and its record.
func launchedRepo(t *testing.T) (repo, record string) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, parent, map[string]string{"other/readme": "x\n", "repo/.env": "KEY=1\n"})
	repo = filepath.Join(parent, "repo")
	launch(t, repo)
	if record, err = hiddenFilesPath(repo); err != nil {
		t.Fatal(err)
	}
	return repo, record
}

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	then := time.Now().Add(-by)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
}

// A launch that hides nothing writes no record and keeps no lock, and drops an empty record it
// finds; one that hides something records its checkout's path.
func TestALaunchThatHidesNothingKeepsNoHiddenFilesRecord(t *testing.T) {
	isolateServiceState(t)
	repo := t.TempDir()
	writeTree(t, repo, map[string]string{"src/main.go": "package main\n"})
	record, err := hiddenFilesPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTree(t, filepath.Dir(record), map[string]string{filepath.Base(record): `{"version":1,"files":null}`, filepath.Base(record) + ".lock": ""})
	launch(t, repo)
	if exists(record) || exists(record+".lock") {
		t.Fatalf("a launch that hid nothing left record %v, lock %v", exists(record), exists(record+".lock"))
	}
	// The kernel backend's admission persists the same way.
	if err := withHiddenFilesLock(t.Context(), repo, (&filesystemSnapshot{root: repo}).remember); err != nil {
		t.Fatal(err)
	}
	if exists(record) || exists(record+".lock") {
		t.Fatalf("an admission that hid nothing left record %v, lock %v", exists(record), exists(record+".lock"))
	}

	repo, record = launchedRepo(t)
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var got hiddenFilesRecord
	if err := json.Unmarshal(data, &got); err != nil || got.Version != hiddenFilesVersion || got.Repo != repo || len(got.Files) != 1 {
		t.Fatalf("record = %+v, %v; want version %d naming %s and its .env", got, err, hiddenFilesVersion, repo)
	}
}

// The daily sweep removes the record and lock of a checkout gone for a month, and an empty record;
// it keeps a checkout that exists, one gone only lately, one whose folder above is gone too (a disk
// that is not attached looks the same), a record from before version 2 that remembers files, and
// any record whose lock a launch holds.
func TestTheSweepRemovesHiddenFilesRecordsOfGoneCheckouts(t *testing.T) {
	isolateServiceState(t)
	now := time.Now()
	month := goneCheckoutAge + time.Hour

	gone, goneRecord := launchedRepo(t)
	age(t, goneRecord, month)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	_, liveRecord := launchedRepo(t)
	age(t, liveRecord, month)
	lately, latelyRecord := launchedRepo(t)
	if err := os.RemoveAll(lately); err != nil {
		t.Fatal(err)
	}
	orphan, orphanRecord := launchedRepo(t)
	age(t, orphanRecord, month)
	if err := os.RemoveAll(filepath.Dir(orphan)); err != nil {
		t.Fatal(err)
	}
	held, heldRecord := launchedRepo(t)
	age(t, heldRecord, month)
	if err := os.RemoveAll(held); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(heldRecord+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(goneRecord)
	oldFull := filepath.Join(dir, hiddenFilesName("/no/such/old-checkout"))
	oldEmpty := filepath.Join(dir, hiddenFilesName("/no/such/old-empty"))
	otherEmpty := filepath.Join(dir, hiddenFilesName("/no/such/other-version")) // not this build's version: kept unjudged
	writeTree(t, dir, map[string]string{
		filepath.Base(oldFull):    `{"version":1,"files":[{"dev":1,"ino":2,"path":".env"}]}`,
		filepath.Base(oldEmpty):   `{"version":2,"files":null}`,
		filepath.Base(otherEmpty): `{"version":1,"files":null}`,
	})

	if _, err := SweepGoneHiddenFiles(100, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{goneRecord, goneRecord + ".lock", oldEmpty} {
		if exists(path) {
			t.Errorf("%s was kept", filepath.Base(path))
		}
	}
	for _, path := range []string{liveRecord, latelyRecord, orphanRecord, heldRecord, heldRecord + ".lock", oldFull, otherEmpty} {
		if !exists(path) {
			t.Errorf("%s was removed", filepath.Base(path))
		}
	}
	// A kept record keeps no lock the sweep made for it.
	if exists(oldFull + ".lock") {
		t.Error("the sweep left a lock beside a record it kept")
	}
}

// The daily sweep removes the service approvals of a workspace gone for a month, and keeps one of a
// workspace that exists or that went only lately.
func TestTheSweepRemovesServiceApprovalsOfGoneCheckouts(t *testing.T) {
	isolateServiceState(t)
	root, err := serviceApprovalRoot()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, parent, map[string]string{"live/compose.yaml": "services: {}\n"})
	approval := func(name, workspace string, old time.Duration) string {
		data, err := json.Marshal(ServiceApproval{Version: serviceApprovalVersion, Anchor: name, Workspace: workspace, File: "compose.yaml"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, name+".json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		age(t, path, old)
		return path
	}
	month := goneCheckoutAge + time.Hour
	gone := approval("gone", filepath.Join(parent, "gone"), month)
	live := approval("live", filepath.Join(parent, "live"), month)
	lately := approval("lately", filepath.Join(parent, "lately"), time.Hour)
	if removed, err := SweepGoneServiceApprovals(100, time.Now()); err != nil || removed != 1 {
		t.Fatalf("removed %d, %v; want 1", removed, err)
	}
	if exists(gone) || !exists(live) || !exists(lately) {
		t.Fatalf("gone kept %v, live kept %v, lately kept %v; want false, true, true", exists(gone), exists(live), exists(lately))
	}
}
