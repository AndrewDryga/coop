package sessionsvc

import (
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// A clean writable stage can have a 1 GiB payload and a few MiB of private
// blocks. Admission must still protect its files, and GC cannot promise the
// full working-tree size to a controller planning how much to discard.
func TestWritableStagedWorkspaceChargesItsBudgetWithoutPromisingSharedBlocks(t *testing.T) {
	repo := storageTestRepo(t)
	svc := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	t.Cleanup(func() { _ = svc.Stop() })
	limits := storageTestLimits(t)
	limits.GraceWindow = 0
	mustSetStorageLimits(t, svc.Service, limits)
	sess, err := svc.CreateRemoteSession(t.Context(), "writable", svc.request(t, "writable"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := svc.StorageReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	active := storageForkEntry(t, report, sess.ForkName)
	if active.Category != StorageCategoryActive || report.Totals.ActiveBytes < storageTestPayload || !active.Unknown || report.Storage.UnattributedBytes != nil {
		t.Fatalf("active staged allocation must be charged with unverified extent ownership: fork=%+v, totals=%+v", active, report.Totals)
	}
	storageCloseSession(t, svc.Service, sess.ID)
	mustSetStorageLimits(t, svc.Service, limits)
	report, err = svc.StorageReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	closed := storageForkEntry(t, report, sess.ForkName)
	if closed.Category != StorageCategoryDisposable || closed.ExclusiveBytes >= storageTestPayload || report.Storage.DisposableBytes >= storageTestPayload || !closed.Unknown {
		t.Fatalf("advertised potentially shared extents as freed by discard: fork=%+v, disposable=%d", closed, report.Storage.DisposableBytes)
	}
}

func TestStagedWorkspaceWithoutSessionNeverPromisesSharedExtents(t *testing.T) {
	repo := storageTestRepo(t)
	svc := storageTestService(t, repo)
	staged := storageTestStagedRepository(t, svc, repo)
	storageTestFork(t, svc, staged, "before-session", "")
	writeStorageBytes(t, filepath.Join(forkspace.Home(staged), "before-generation", "payload"), storageTestPayload)
	report, err := svc.StorageReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"before-generation": StorageCategoryUnattributed, "before-session": StorageCategoryProtected} {
		entry := storageForkEntry(t, report, name)
		if entry.Category != want || !entry.Unknown || entry.UnverifiedExtentBytes < storageTestPayload || entry.ExclusiveBytes >= storageTestPayload {
			t.Fatalf("unbound workspace extent ownership %+v, want %s to withhold regular-file allocation", entry, want)
		}
	}
}
