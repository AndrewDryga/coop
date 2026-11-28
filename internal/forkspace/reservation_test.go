package forkspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testReservationStoreID = "store_test"

func TestWorkspaceReservationIsExactIdempotentAndBlocksLifecycle(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	makeGenerationWorkspace(t, repo, "remote")
	identity := ensureTestGeneration(t, repo, "remote")
	record := WorkspaceReservation{
		Version: workspaceReservationVersion, Fork: identity,
		Kind: WorkspaceReservationRemoteSession, OwnerStoreID: testReservationStoreID, OwnerID: "remote_session", CreatedAt: time.Now().UTC(),
	}
	unlock, err := LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReserveWorkspaceLocked(repo, record); err != nil {
		unlock()
		t.Fatal(err)
	}
	assertForkStatePerm(t, StateDir(repo), 0o700)
	assertForkStatePerm(t, reservationDir(repo), 0o700)
	assertForkStatePerm(t, filepath.Join(reservationDir(repo), reservationName(identity)), 0o600)
	if err := ReserveWorkspaceLocked(repo, record); err != nil {
		unlock()
		t.Fatalf("idempotent reserve: %v", err)
	}
	if err := RequireNoWorkspaceReservationLocked(repo, identity); err == nil {
		unlock()
		t.Fatal("session reservation did not block lifecycle mutation")
	}
	other := record
	other.OwnerID = "other_session"
	if err := ReserveWorkspaceLocked(repo, other); err == nil {
		unlock()
		t.Fatal("another session replaced reservation")
	}
	other = record
	other.OwnerStoreID = "store_other"
	if err := ReserveWorkspaceLocked(repo, other); err == nil {
		unlock()
		t.Fatal("another store replayed the reservation")
	}
	if err := RemoveWorkspaceReservationIfMatchesLocked(repo, other); err == nil {
		unlock()
		t.Fatal("another store removed the reservation")
	}
	if _, present, err := ReadWorkspaceReservation(repo, identity); err != nil || !present {
		unlock()
		t.Fatalf("wrong-store removal changed reservation: present=%t err=%v", present, err)
	}
	if err := RemoveWorkspaceReservationIfMatchesLocked(repo, record); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if _, ok, err := ReadWorkspaceReservation(repo, identity); err != nil || ok {
		t.Fatalf("reservation after cleanup: ok=%v err=%v", ok, err)
	}
}

// A version 1 reservation, from Coop v10.1.2 or earlier, is refused by name: every read of it fails,
// so the fork name stays blocked and nothing may replace, relabel or remove it, and the file is
// left exactly as it was.
func TestVersion1WorkspaceReservationIsRefusedByName(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	makeGenerationWorkspace(t, repo, "old")
	identity := ensureTestGeneration(t, repo, "old")
	legacy := WorkspaceReservation{
		Version: 1, Fork: identity, Kind: WorkspaceReservationRemoteSession,
		OwnerID: "remote_old", CreatedAt: time.Now().UTC(),
	}
	if err := os.MkdirAll(reservationDir(repo), 0o700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(reservationDir(repo), reservationName(identity))
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, present, err := ReadWorkspaceReservation(repo, identity); err == nil || present || !strings.Contains(err.Error(), "version 1 fork workspace reservation") {
		t.Fatalf("ReadWorkspaceReservation = present %t, %v; want a refusal naming version 1", present, err)
	}
	if err := RequireNoWorkspaceReservationLocked(repo, identity); err == nil || !strings.Contains(err.Error(), "v12.1.0") {
		t.Fatalf("RequireNoWorkspaceReservationLocked = %v; want a refusal naming the converting build", err)
	}
	if err := RequireForkNameAvailable(repo, "old"); err == nil {
		t.Fatal("a version 1 reservation stopped blocking its fork name")
	}
	if err := RemoveWorkspaceReservationIfMatchesLocked(repo, legacy); err == nil {
		t.Fatal("a version 1 reservation gained automatic deletion authority")
	}
	if err := ReserveWorkspaceLocked(repo, WorkspaceReservation{
		Version: WorkspaceReservationVersion, Fork: identity, Kind: WorkspaceReservationRemoteSession,
		OwnerStoreID: testReservationStoreID, OwnerID: legacy.OwnerID, CreatedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("a version 1 reservation was silently relabeled as version 2")
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(body) {
		t.Fatalf("the version 1 reservation changed: %q, %v", after, err)
	}
}

func TestWorkspaceReservationDoesNotFollowRegistrySymlink(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	makeGenerationWorkspace(t, repo, "remote")
	identity := ensureTestGeneration(t, repo, "remote")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), reservationDir(repo)); err != nil {
		t.Fatal(err)
	}
	unlock, err := LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	err = ReserveWorkspaceLocked(repo, WorkspaceReservation{
		Version: workspaceReservationVersion, Fork: identity,
		Kind: WorkspaceReservationRemoteSession, OwnerStoreID: testReservationStoreID, OwnerID: "session", CreatedAt: time.Now().UTC(),
	})
	if err == nil {
		t.Fatal("symlinked reservation registry was accepted")
	}
}

// An eval's CreateRemoteSession failed with ENOENT: another session released its reservation
// between this scan's directory read and its read of that entry, and the vanished entry was
// reported as a registry problem that refused the unrelated create. A released entry is absent;
// an entry that is still there but unreadable is still a problem.
func TestWorkspaceReservationReleasedDuringScanIsAbsentNotAProblem(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	reserve := func(name, owner string) WorkspaceReservation {
		t.Helper()
		makeGenerationWorkspace(t, repo, name)
		identity := ensureTestGeneration(t, repo, name)
		record := WorkspaceReservation{
			Version: workspaceReservationVersion, Fork: identity,
			Kind: WorkspaceReservationRemoteSession, OwnerStoreID: testReservationStoreID, OwnerID: owner, CreatedAt: time.Now().UTC(),
		}
		unlock, err := LockState(repo, name)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := ReserveWorkspaceLocked(repo, record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	kept := reserve("kept", "remote_kept")
	released := reserve("released", "remote_released")

	previous := afterReservationDirectoryRead
	t.Cleanup(func() { afterReservationDirectoryRead = previous })
	afterReservationDirectoryRead = func() {
		if err := os.Remove(filepath.Join(reservationDir(repo), reservationName(released.Fork))); err != nil {
			t.Fatal(err)
		}
	}
	records, problems := WorkspaceReservations(repo)
	if len(problems) != 0 {
		t.Fatalf("a reservation released during the scan was reported as a problem: %v", problems)
	}
	if len(records) != 1 || records[0].OwnerID != kept.OwnerID {
		t.Fatalf("records after a release during the scan = %+v, want only %q", records, kept.OwnerID)
	}

	// An entry replaced by something that is not a reservation still refuses.
	afterReservationDirectoryRead = func() {
		path := filepath.Join(reservationDir(repo), reservationName(kept.Fork))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, problems := WorkspaceReservations(repo); len(problems) != 1 {
		t.Fatalf("an entry replaced during the scan gave problems %v, want one", problems)
	}
}

// reservationForTest makes fork name with a generation and returns a reservation for it, not yet
// published.
func reservationForTest(t *testing.T, repo, name string) WorkspaceReservation {
	t.Helper()
	makeGenerationWorkspace(t, repo, name)
	return WorkspaceReservation{
		Version: workspaceReservationVersion, Fork: ensureTestGeneration(t, repo, name),
		Kind: WorkspaceReservationRemoteSession, OwnerStoreID: testReservationStoreID, OwnerID: "remote_" + name, CreatedAt: time.Now().UTC(),
	}
}

// Anyone may list reservations while one is published: a session being created lists them all, and
// holds no other fork's lock. It finds the new reservation whole and under one name, or not at all.
// A hard-link publish gave the record two names for a moment, and such a scan refused it.
func TestWorkspaceReservationIsNeverSeenHalfPublished(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	record := reservationForTest(t, repo, "remote")
	unlock, err := LockState(repo, "remote")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	previous, unlink := beforeReservationPublished, removePublishedTemp
	t.Cleanup(func() { beforeReservationPublished, removePublishedTemp = previous, unlink })
	scanned := false
	beforeReservationPublished = func() {
		scanned = true
		if records, problems := WorkspaceReservations(repo); len(records) != 0 || len(problems) != 0 {
			t.Errorf("a scan before publication saw %+v and problems %v, want nothing yet", records, problems)
		}
		// Nothing is written after this point: the unpublished file is already the whole record.
		entries, err := os.ReadDir(reservationDir(repo))
		if err != nil || len(entries) != 1 {
			t.Errorf("registry before publication = %v, %v; want one unpublished file", entries, err)
			return
		}
		data, err := os.ReadFile(filepath.Join(reservationDir(repo), entries[0].Name()))
		if staged, decodeErr := decodeWorkspaceReservation(data); err != nil || decodeErr != nil || staged != record {
			t.Errorf("the unpublished file held %q (%v, %v), want the whole reservation", data, err, decodeErr)
		}
	}
	removePublishedTemp = func(root *os.Root, tmp string) error {
		t.Errorf("the reservation was published by hard link: it has two names until %s is removed", tmp)
		return unlink(root, tmp)
	}
	if err := ReserveWorkspaceLocked(repo, record); err != nil {
		t.Fatal(err)
	}
	if !scanned {
		t.Fatal("the reservation was not written before it was published")
	}
	entries, err := os.ReadDir(reservationDir(repo))
	if err != nil || len(entries) != 1 || entries[0].Name() != reservationName(record.Fork) {
		t.Fatalf("registry after publication = %v, %v; want only the reservation", entries, err)
	}
	assertForkStatePerm(t, filepath.Join(reservationDir(repo), reservationName(record.Fork)), 0o600)
	if records, problems := WorkspaceReservations(repo); len(problems) != 0 || len(records) != 1 || records[0] != record {
		t.Fatalf("after publication: %+v, problems %v", records, problems)
	}
}

// The fork lock is what keeps a reservation from replacing another owner's. A writer that finds the
// name taken just before it renames refuses, keeps the other record and removes its own file.
func TestWorkspaceReservationRefusesANameTakenBeforeItRenames(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	record := reservationForTest(t, repo, "remote")
	unlock, err := LockState(repo, "remote")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	path := filepath.Join(reservationDir(repo), reservationName(record.Fork))
	previous := beforeReservationPublished
	t.Cleanup(func() { beforeReservationPublished = previous })
	beforeReservationPublished = func() {
		if err := os.WriteFile(path, []byte("another owner\n"), 0o600); err != nil {
			t.Error(err)
		}
	}
	if err := ReserveWorkspaceLocked(repo, record); err == nil {
		t.Fatal("a reservation replaced one that appeared while it was written")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "another owner\n" {
		t.Fatalf("the other owner's record = %q, %v", got, err)
	}
	if entries, err := os.ReadDir(reservationDir(repo)); err != nil || len(entries) != 1 {
		t.Fatalf("registry after the refusal = %v, %v; want only the other owner's record", entries, err)
	}
}

// Sessions reserve and release their forks while others list every reservation. No scan may find
// the registry unreadable in between.
func TestWorkspaceReservationsStayReadableWhileTheyComeAndGo(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	hold := func(record WorkspaceReservation, change func(string, WorkspaceReservation) error) error {
		unlock, err := LockState(repo, record.Fork.Name)
		if err != nil {
			return err
		}
		defer unlock()
		return change(repo, record)
	}
	// One reservation stays, so the folder is never empty and no writer meets a pruned one.
	if err := hold(reservationForTest(t, repo, "kept"), ReserveWorkspaceLocked); err != nil {
		t.Fatal(err)
	}
	records := []WorkspaceReservation{reservationForTest(t, repo, "one"), reservationForTest(t, repo, "two"),
		reservationForTest(t, repo, "three"), reservationForTest(t, repo, "four")}

	failures := make(chan error, 8)
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, problems := WorkspaceReservations(repo); len(problems) != 0 {
					failures <- errors.Join(problems...)
					return
				}
			}
		}()
	}
	for _, record := range records {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for range 50 {
				err := hold(record, ReserveWorkspaceLocked)
				if err == nil {
					err = hold(record, RemoveWorkspaceReservationIfMatchesLocked)
				}
				if err != nil {
					failures <- err
					return
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	close(failures)
	for err := range failures {
		t.Errorf("the registry was unreadable while reservations came and went: %v", err)
	}
}
