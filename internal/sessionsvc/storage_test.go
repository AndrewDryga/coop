package sessionsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const storageTestPayload = 512 << 10

func writeStorageBytes(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i % 251)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// storageTestRepo is a checkout every fork clones, carrying one committed payload so a fork's
// working tree holds real bytes while its status stays clean.
func storageTestRepo(t *testing.T) string {
	t.Helper()
	repo, git := gitrepo.New(t)
	body := make([]byte, storageTestPayload)
	for i := range body {
		body[i] = byte(i % 251)
	}
	if err := os.WriteFile(filepath.Join(repo, "payload.bin"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "payload.bin")
	git("commit", "-qm", "payload")
	return repo
}

func storageTestService(t *testing.T, repo string) *Service {
	t.Helper()
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	t.Cleanup(func() { _ = service.Stop() })
	return service.Service
}

func storageTestStagedRepository(t *testing.T, service *Service, upstream string) string {
	t.Helper()
	source := stageTestJobSource(t, service.stateRoot, upstream)
	repository, err := stagedJobRepository(service.stateRoot, source)
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

// storageTestFork creates one real fork workspace and, when sessionID is set, the session row that
// owns it — the reconciliation the accounting has to perform for real.
func storageTestFork(t *testing.T, service *Service, repo, name, sessionID string) forkspace.Identity {
	t.Helper()
	workspace, err := forkspace.Setup(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, name)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if sessionID == "" {
		return identity
	}
	if _, err := service.Store().CreateSession(context.Background(), sessionID+"-create", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest,
		ID: sessionID, Target: "codex@work",
		Repository: repo, Workspace: workspace, ForkName: name, ForkGeneration: string(identity.Generation),
		BaseCommit: gitOut(repo, "rev-parse", "HEAD"),
		MaxTurns:   3, MaxQueuedTurns: 3, MaxQueuedBytes: 4096,
	}); err != nil {
		t.Fatal(err)
	}
	return identity
}

func storageCloseSession(t *testing.T, service *Service, sessionID string) {
	t.Helper()
	current, err := service.Store().GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().CloseSession(context.Background(), sessionID+"-close", session.CloseSessionRequest{
		SessionID: sessionID, ExpectedRevision: current.Revision,
	}); err != nil {
		t.Fatal(err)
	}
}

func storageForkEntry(t *testing.T, report StorageReport, name string) StorageFork {
	t.Helper()
	for _, fork := range report.Forks {
		if fork.Name == name {
			return fork
		}
	}
	t.Fatalf("fork %q is missing from the accounting: %+v", name, report.Forks)
	return StorageFork{}
}

func mustSetStorageLimits(t *testing.T, service *Service, limits StorageLimits) {
	t.Helper()
	if err := service.setStorageLimits(limits); err != nil {
		t.Fatal(err)
	}
}

// storageTestLimits places the watermarks around whatever the test machine's volume is actually
// holding, so the fixtures exercise the classification rather than the developer's disk usage.
func storageTestLimits(t *testing.T) StorageLimits {
	t.Helper()
	volume, err := forkspace.MeasureFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	used := volume.CapacityBytes - volume.FreeBytes
	limits := StorageLimits{
		ReserveBytes:          1 << 20,
		LowWatermarkBytes:     used + volume.FreeBytes/4,
		HighWatermarkBytes:    used + volume.FreeBytes/2,
		DisposableBudgetBytes: DefaultStorageDisposableBudget,
		GraceWindow:           0,
		MeasureInterval:       time.Nanosecond,
		MaxReclaimPerPass:     DefaultStorageMaxReclaimPerPass,
	}
	limits.ProtectedBudgetBytes = limits.LowWatermarkBytes
	return limits
}

func TestStorageReportCountsExternalReadOnlySessionOutput(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	writeStorageBytes(t, filepath.Join(service.stateRoot, "output", "remote_output", "interrupted.bin"), storageTestPayload)

	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.PrivateStateBytes < storageTestPayload {
		t.Fatalf("private state bytes = %d, want external session output included", report.Totals.PrivateStateBytes)
	}
}

// The whole point of the accounting: every retained byte has a reason, and the reason decides
// whether the control plane may ask for it back.
func TestStorageReportSeparatesActiveGraceDisposableAndUnattributedForks(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	limits := storageTestLimits(t)
	limits.GraceWindow = time.Hour
	mustSetStorageLimits(t, service, limits)

	storageTestFork(t, service, repo, "fork-active", "session-active")
	storageTestFork(t, service, repo, "fork-grace", "session-grace")
	storageCloseSession(t, service, "session-grace")
	// A directory nobody can prove coop created. It is storage, it is reported, and it is never
	// anybody's to delete.
	foreign := filepath.Join(forkspace.Home(repo), "operator-copy")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStorageBytes(t, filepath.Join(foreign, "notes.bin"), 128<<10)

	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := storageForkEntry(t, report, "fork-active").Category; got != StorageCategoryActive {
		t.Fatalf("open session fork category = %q, want %q", got, StorageCategoryActive)
	}
	if got := storageForkEntry(t, report, "fork-grace").Category; got != StorageCategoryGrace {
		t.Fatalf("just-closed session fork category = %q, want %q", got, StorageCategoryGrace)
	}
	unattributed := storageForkEntry(t, report, "operator-copy")
	if unattributed.Category != StorageCategoryUnattributed || unattributed.SessionID != "" {
		t.Fatalf("foreign directory = %+v, want unattributed with no owner", unattributed)
	}
	if len(report.Problems) != 0 {
		t.Fatalf("measurement reported problems: %v", report.Problems)
	}
	if report.Totals.UnattributedBytes < 128<<10 {
		t.Fatalf("unattributed bytes = %d, want at least the foreign payload", report.Totals.UnattributedBytes)
	}
	if report.Storage.DisposableBytes != 0 {
		t.Fatalf("disposable bytes = %d while every fork is active or in grace", report.Storage.DisposableBytes)
	}
	if report.Storage.UnattributedBytes == nil || *report.Storage.UnattributedBytes != report.Totals.UnattributedBytes {
		t.Fatalf("published unattributed bytes = %v, want %d", report.Storage.UnattributedBytes, report.Totals.UnattributedBytes)
	}
	if err := report.Storage.Validate(); err != nil {
		t.Fatalf("published storage failed its own contract: %v", err)
	}
	t.Logf("totals: %+v", report.Totals)
	t.Logf("published: capacity=%d free=%d disposable=%d protected=%d unattributed=%d allocation=%s",
		report.Storage.CapacityBytes, report.Storage.FreeBytes, report.Storage.DisposableBytes,
		report.Storage.ProtectedBytes, *report.Storage.UnattributedBytes, report.Storage.Allocation)

	// Once the grace window is behind it, the same fork is the control plane's to reclaim.
	limits.GraceWindow = 0
	mustSetStorageLimits(t, service, limits)
	report, err = service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := storageForkEntry(t, report, "fork-grace").Category; got != StorageCategoryDisposable {
		t.Fatalf("post-grace fork category = %q, want %q", got, StorageCategoryDisposable)
	}
	if report.Storage.DisposableBytes < storageTestPayload {
		t.Fatalf("disposable bytes = %d, want at least one fork's working tree", report.Storage.DisposableBytes)
	}
}

// A fork holding uncommitted work is not disposable at any age, and the accounting has to say so
// before anything decides the disk is full of garbage.
func TestStorageReportHoldsDirtyAndQuarantinedForksOutOfTheDisposableTotal(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	mustSetStorageLimits(t, service, storageTestLimits(t))

	storageTestFork(t, service, repo, "fork-dirty", "session-dirty")
	storageCloseSession(t, service, "session-dirty")
	writeStorageBytes(t, filepath.Join(forkspace.Workspace(repo, "fork-dirty"), "unsaved.bin"), 256<<10)
	storageTestFork(t, service, repo, "fork-quarantined", "session-quarantined")
	storageCloseSession(t, service, "session-quarantined")
	service.mu.Lock()
	service.quarantined["session-quarantined"] = struct{}{}
	service.mu.Unlock()

	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dirty := storageForkEntry(t, report, "fork-dirty")
	if dirty.Category != StorageCategoryProtected || !strings.Contains(dirty.Reason, "uncommitted") {
		t.Fatalf("dirty fork = %+v, want protected with an uncommitted-work reason", dirty)
	}
	quarantined := storageForkEntry(t, report, "fork-quarantined")
	if quarantined.Category != StorageCategoryProtected || !strings.Contains(quarantined.Reason, "quarantined") {
		t.Fatalf("quarantined fork = %+v, want protected with a quarantine reason", quarantined)
	}
	if report.Storage.DisposableBytes != 0 {
		t.Fatalf("disposable bytes = %d, want nothing while both forks are protected", report.Storage.DisposableBytes)
	}
	if report.Storage.ProtectedBytes < storageTestPayload {
		t.Fatalf("protected bytes = %d, want at least the retained working trees", report.Storage.ProtectedBytes)
	}
}

// Reclamation has to be measurable: the promised bytes must actually leave the volume.
func TestStorageReportDisposableBytesFallAfterTheForkIsDiscarded(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	mustSetStorageLimits(t, service, storageTestLimits(t))
	storageTestFork(t, service, repo, "fork-done", "session-done")
	storageCloseSession(t, service, "session-done")

	before, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Storage.DisposableBytes < storageTestPayload {
		t.Fatalf("disposable bytes = %d before discard, want the fork's working tree", before.Storage.DisposableBytes)
	}
	plan, err := planSessionWorkspaceDiscard(repo, forkspace.Workspace(repo, "fork-done"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardSessionWorkspace(plan); err != nil {
		t.Fatal(err)
	}

	after, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if after.Storage.DisposableBytes != 0 {
		t.Fatalf("disposable bytes = %d after discard, want 0", after.Storage.DisposableBytes)
	}
	freed := before.Storage.DisposableBytes - after.Storage.DisposableBytes
	t.Logf("disposable bytes before=%d after=%d freed=%d (working tree payload %d, shared baseline before=%d)",
		before.Storage.DisposableBytes, after.Storage.DisposableBytes, freed, storageTestPayload, before.Totals.BaselineSharedBytes)
	if freed < storageTestPayload {
		t.Fatalf("accounted reclamation = %d bytes, want at least the %d-byte working tree", freed, storageTestPayload)
	}
	if pathExists(forkspace.Workspace(repo, "fork-done")) {
		t.Fatal("the discarded workspace is still on disk")
	}
	if staged, err := forkspace.StagedDiscards(repo, ""); err != nil || len(staged) != 0 {
		t.Fatalf("discard left staged garbage: %v, %v", staged, err)
	}
}

// Oscillation is its own outage: a worker that reopens the instant one fork is reclaimed and
// closes again on the next allocation never makes progress. Closing at the high watermark and
// reopening only under the low one is the whole mechanism.
func TestStoragePressureClosesAtTheHighWatermarkAndReopensOnlyUnderTheLow(t *testing.T) {
	capacity := int64(100 << 30)
	limits := StorageLimits{
		ReserveBytes: 5 << 30, HighWatermarkBytes: 85 << 30, LowWatermarkBytes: 75 << 30,
		DisposableBudgetBytes: 10 << 30, ProtectedBudgetBytes: 75 << 30,
		GraceWindow: time.Minute, MeasureInterval: time.Minute, MaxReclaimPerPass: 4,
	}
	pressure := &storagePressure{}

	if allocation, reason := pressure.evaluate(limits, capacity, 40<<30, 0); allocation != workerproto.StorageAllocationOpen || reason != nil {
		t.Fatalf("a healthy volume = %q/%v, want open", allocation, reason)
	}
	if allocation, reason := pressure.evaluate(limits, capacity, 14<<30, 0); allocation != workerproto.StorageAllocationRefused ||
		reason == nil || *reason != workerproto.StorageRefusalReserveExhausted {
		t.Fatalf("crossing the high watermark = %q/%v, want a refusal", allocation, reason)
	}
	// Between the watermarks the refusal is sticky: one reclaimed fork must not reopen the gate.
	if allocation, _ := pressure.evaluate(limits, capacity, 20<<30, 0); allocation != workerproto.StorageAllocationRefused {
		t.Fatalf("between the watermarks = %q, want the refusal to hold", allocation)
	}
	if allocation, reason := pressure.evaluate(limits, capacity, 25<<30, 0); allocation != workerproto.StorageAllocationOpen || reason != nil {
		t.Fatalf("recovering under the low watermark = %q/%v, want open", allocation, reason)
	}

	if allocation, reason := pressure.evaluate(limits, capacity, 1<<30, 0); allocation != workerproto.StorageAllocationRefused ||
		reason == nil || *reason != workerproto.StorageRefusalReserveExhausted {
		t.Fatalf("below the reserve = %q/%v, want reserve_exhausted", allocation, reason)
	}
	fresh := &storagePressure{}
	if allocation, reason := fresh.evaluate(limits, capacity, 40<<30, 80<<30); allocation != workerproto.StorageAllocationRefused ||
		reason == nil || *reason != workerproto.StorageRefusalProtectedBudget {
		t.Fatalf("protected storage over budget = %q/%v, want protected_storage_exceeds_budget", allocation, reason)
	}
	// Deleting nothing is the correct response to a budget filled by protected data; recovery
	// happens when the protected bytes themselves go, not by force.
	if allocation, _ := fresh.evaluate(limits, capacity, 40<<30, 10<<30); allocation != workerproto.StorageAllocationOpen {
		t.Fatalf("protected storage back under budget = %q, want open", allocation)
	}
}

// Under pressure the worker stops taking NEW work; it must not stop recovering the work it
// already has, or a full disk becomes a permanently stuck fleet.
func TestForkAllocationRefusesNewForksUnderPressureButStillAdoptsExistingWork(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	base := gitOut(repo, "rev-parse", "HEAD")
	existing, err := ensureSessionWorkspaceContext(context.Background(), service, repo, "fork-existing", base, testSessionStoreID, "fork-existing")
	if err != nil {
		t.Fatal(err)
	}

	limits := storageTestLimits(t)
	limits.ReserveBytes = 1<<63 - 1 // every real filesystem is safely below the floor
	mustSetStorageLimits(t, service, limits)

	_, err = ensureSessionWorkspaceContext(context.Background(), service, repo, "fork-new", base, testSessionStoreID, "fork-new")
	if session.CodeOf(err) != session.CodeStorageUnavailable {
		t.Fatalf("a new fork under reserve pressure = %v, want storage_unavailable", err)
	}
	var pressure *StoragePressureError
	if !errors.As(err, &pressure) || pressure.Reason != workerproto.StorageRefusalReserveExhausted {
		t.Fatalf("refusal did not name its cause: %v", err)
	}
	if pathExists(forkspace.Workspace(repo, "fork-new")) {
		t.Fatal("a refused allocation still created a workspace")
	}
	adopted, err := ensureSessionWorkspaceContext(context.Background(), service, repo, "fork-existing", base, testSessionStoreID, "fork-existing")
	if err != nil {
		t.Fatalf("recovery of existing work was refused under pressure: %v", err)
	}
	if adopted.Fork != existing.Fork {
		t.Fatalf("recovery adopted %+v, want the original %+v", adopted.Fork, existing.Fork)
	}

	limits.ReserveBytes = 1 << 20
	mustSetStorageLimits(t, service, limits)
	if _, err := ensureSessionWorkspaceContext(context.Background(), service, repo, "fork-new", base, testSessionStoreID, "fork-new"); err != nil {
		t.Fatalf("allocation stayed closed after the pressure cleared: %v", err)
	}
}

// A controller that sees an internal error stops retrying; one that sees storage_unavailable with
// the limit that refused it can place elsewhere and come back. The type has to survive the wrapping
// every create failure goes through.
func TestStoragePressureErrorReachesTheAPIAsARetryableTypedRefusal(t *testing.T) {
	wrapped := fmt.Errorf("ensure session workspace: %w", &StoragePressureError{
		Reason: workerproto.StorageRefusalReserveExhausted, FreeBytes: 1 << 20, ReserveBytes: 5 << 30,
	})
	code, status, detail := sessionHTTPError(wrapped)
	if code != string(session.CodeStorageUnavailable) || status != http.StatusServiceUnavailable {
		t.Fatalf("pressure refusal surfaced as %s/%d", code, status)
	}
	if !strings.Contains(detail, "reserve") {
		t.Fatalf("pressure refusal lost its cause: %q", detail)
	}
	watermark := &StoragePressureError{
		Reason: workerproto.StorageRefusalReserveExhausted, FreeBytes: 30 << 30, UsedBytes: 470 << 30,
		ReserveBytes: 25 << 30, HighWatermarkBytes: 475 << 30, LowWatermarkBytes: 450 << 30,
	}
	if !strings.Contains(watermark.Error(), "high watermark") {
		t.Fatalf("a watermark close blamed the reserve: %q", watermark.Error())
	}
}

// A clean generation proves neither which session store owns a fork nor that its create intent
// has finished. No age threshold turns absent local rows into deletion authority.
func TestReclaimStorageKeepsUnboundForksForManualRecovery(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	limits := storageTestLimits(t)
	limits.GraceWindow = 0
	mustSetStorageLimits(t, service, limits)

	storageTestFork(t, service, repo, "fork-orphan", "")
	storageTestFork(t, service, repo, "fork-dirty-orphan", "")
	writeStorageBytes(t, filepath.Join(forkspace.Workspace(repo, "fork-dirty-orphan"), "unsaved.bin"), 64<<10)
	storageTestFork(t, service, repo, "fork-owned", "session-owned")
	reserved := storageTestFork(t, service, repo, "fork-reserved", "")
	unlock, err := forkspace.LockState(repo, "fork-reserved")
	if err != nil {
		t.Fatal(err)
	}
	err = forkspace.ReserveWorkspaceLocked(repo, forkspace.WorkspaceReservation{
		Version: forkspace.WorkspaceReservationVersion, Fork: reserved,
		Kind: forkspace.WorkspaceReservationRemoteSession, OwnerStoreID: testSessionStoreID, OwnerID: "session-pending", CreatedAt: time.Now().UTC(),
	})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(forkspace.Home(repo), "operator-copy")
	writeStorageBytes(t, filepath.Join(foreign, "notes.bin"), 32<<10)

	result, err := service.ReclaimStorage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.StagedPurged != 0 {
		t.Fatalf("reclaim touched unbound forks: %+v", result)
	}
	for _, kept := range []string{"fork-orphan", "fork-dirty-orphan", "fork-owned", "fork-reserved", "operator-copy"} {
		if !pathExists(filepath.Join(forkspace.Home(repo), kept)) {
			t.Fatalf("%s was deleted without proof", kept)
		}
	}
	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fork := storageForkEntry(t, report, "fork-orphan")
	if fork.Category != StorageCategoryProtected ||
		!strings.Contains(fork.Reason, "no session in this store proves ownership") {
		t.Fatalf("unbound fork was reported as disposable: %+v", fork)
	}
}

// A removal that cannot finish must not report that it did, and what it leaves behind must stay
// finishable. Deleting in place fails both: the fork keeps its name while losing the .git every
// later plan needs, so its bytes are stranded and the receipt is a lie.
func TestDiscardStagesItsWorkspaceAndRefusesAReceiptUntilTheBytesAreGone(t *testing.T) {
	repo, git := gitrepo.New(t)
	writeStorageBytes(t, filepath.Join(repo, "locked", "payload.bin"), storageTestPayload)
	git("add", "locked/payload.bin")
	git("commit", "-qm", "payload")
	service := storageTestService(t, repo)
	repo = storageTestStagedRepository(t, service, repo)
	mustSetStorageLimits(t, service, storageTestLimits(t))
	storageTestFork(t, service, repo, "fork-stuck", "")
	workspace := forkspace.Workspace(repo, "fork-stuck")
	// Removal will fail partway: the directory holding a tracked file is not writable. The
	// workspace itself stays clean and fully merged, so the plan admits it.
	locked := filepath.Join(workspace, "locked")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	plan, err := planSessionWorkspaceDiscard(repo, workspace, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardSessionWorkspace(plan); err == nil {
		t.Fatal("a discard that could not remove its bytes reported success")
	}
	if pathExists(workspace) {
		t.Fatal("the fork path survived the discard, so no later pass can tell it from live work")
	}
	staged, err := forkspace.StagedDiscards(repo, "fork-stuck")
	if err != nil || len(staged) != 1 {
		t.Fatalf("staged discards = %v, %v, want the interrupted tree retained", staged, err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(staged[0], "locked"), 0o700) })
	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	discard := storageForkEntry(t, report, filepath.Base(forkspace.StagedDiscardDir(repo)))
	if discard.AllocatedBytes < storageTestPayload || discard.UnverifiedExtentBytes < storageTestPayload ||
		report.Totals.StagedDiscardBytes >= storageTestPayload || !discard.Unknown {
		t.Fatalf("staged removal lost its allocation or advertised unverified extents: %+v", discard)
	}

	// The obstruction clears; the next pass finishes the removal it started.
	if err := os.Chmod(filepath.Join(staged[0], "locked"), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := service.ReclaimStorage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.StagedPurged != 1 || pathExists(staged[0]) {
		t.Fatalf("resumed purge = %d, staged still present = %v", result.StagedPurged, pathExists(staged[0]))
	}
}

// The crash case: the rename that begins a removal survived, the removal itself did not. The next
// pass has to finish it without re-deriving anything the crash destroyed.
func TestReclaimStoragePurgesInterruptedDeleteButRetainsUnboundGeneration(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	repo = storageTestStagedRepository(t, service, repo)
	mustSetStorageLimits(t, service, storageTestLimits(t))
	storageTestFork(t, service, repo, "fork-interrupted", "")

	handle, info, err := forkspace.Pin(forkspace.Workspace(repo, "fork-interrupted"))
	if err != nil {
		t.Fatal(err)
	}
	staged, err := forkspace.StageWorkspaceDiscardLocked(repo, "fork-interrupted", info)
	_ = handle.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The crash: half the tree removed, the generation record still naming a workspace that is
	// no longer where it was.
	if err := os.RemoveAll(filepath.Join(staged, ".git")); err != nil {
		t.Fatal(err)
	}

	report, err := service.StorageReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	discard := storageForkEntry(t, report, filepath.Base(forkspace.StagedDiscardDir(repo)))
	if discard.AllocatedBytes < storageTestPayload || discard.UnverifiedExtentBytes < storageTestPayload ||
		report.Totals.StagedDiscardBytes >= storageTestPayload || !discard.Unknown {
		t.Fatalf("staged removal lost its allocation or advertised unverified extents: %+v", discard)
	}

	result, err := service.ReclaimStorage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.StagedPurged != 1 {
		t.Fatalf("staged purged = %d, want the interrupted delete finished", result.StagedPurged)
	}
	if pathExists(staged) {
		t.Fatal("the interrupted delete was reported finished while its bytes remain")
	}
	if _, ok, _ := forkspace.ReadGeneration(repo, "fork-interrupted"); !ok {
		t.Fatal("staged cleanup inferred authority to retire an unbound generation")
	}
}

func TestStorageInventoryRefusesLinkedJobSources(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	foreign := t.TempDir()
	link := filepath.Join(service.stateRoot, "job-sources", strings.Repeat("e", 64))
	if err := os.Symlink(foreign, link); err != nil {
		t.Fatal(err)
	}
	if _, err := service.StorageReport(context.Background()); err == nil {
		t.Fatal("linked source produced an authoritative storage report")
	}
	if _, err := service.ReclaimStorage(context.Background()); err == nil {
		t.Fatal("reclamation followed an unproven source inventory")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign source was removed")
	}
}

// Operators inspect a worker through its owner-private socket, not a new port.
func TestSessionHTTPStorageReportsTheWorkerAccounting(t *testing.T) {
	repo := storageTestRepo(t)
	service := storageTestService(t, repo)
	mustSetStorageLimits(t, service, storageTestLimits(t))
	storageTestFork(t, service, repo, "fork-active", "session-active")

	response := sessionHTTPTestRequest(t, NewHTTPHandler(service), http.MethodGet, "/v1/storage", "", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET /v1/storage = %d: %s", response.Code, response.Body.String())
	}
	var body struct {
		Storage workerproto.Storage `json:"storage"`
		Totals  StorageTotals       `json:"totals"`
		Forks   []StorageFork       `json:"forks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode storage report: %v\n%s", err, response.Body.String())
	}
	if err := body.Storage.Validate(); err != nil {
		t.Fatalf("the published storage object is invalid: %v\n%s", err, response.Body.String())
	}
	if body.Storage.Allocation != workerproto.StorageAllocationOpen {
		t.Fatalf("allocation = %q on a healthy worker", body.Storage.Allocation)
	}
	active := storageForkEntry(t, StorageReport{Forks: body.Forks}, "fork-active")
	if active.SessionID != "session-active" || active.Category != StorageCategoryActive {
		t.Fatalf("per-fork inventory = %+v", body.Forks)
	}
	if control := storageForkEntry(t, StorageReport{Forks: body.Forks}, ".coop"); control.Category != StorageCategoryControl {
		t.Fatalf("coop's own control directory = %+v, want it inventoried as control", control)
	}
	if body.Totals.ActiveBytes < storageTestPayload {
		t.Fatalf("active bytes = %d, want the live fork's working tree", body.Totals.ActiveBytes)
	}
}

// The derived defaults are policy, not law: an operator whose volume is shared with something else
// has to be able to say so, in the file they already own, and be told at load if what they wrote
// cannot hold.
func TestNewServiceReleasesStoreWhenStorageLimitsAreInvalid(t *testing.T) {
	cfg := Config{StateRoot: filepath.Join(t.TempDir(), "state"), SourceConfig: &config.Config{}, StorageLimits: &StorageLimits{}}
	if service, err := NewService(cfg); err == nil {
		_ = service.Stop()
		t.Fatal("accepted invalid storage limits")
	}
	cfg.StorageLimits = nil
	service, err := NewService(cfg)
	if err != nil {
		t.Fatalf("corrected configuration cannot reopen state: %v", err)
	}
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageLimitsValidateRejectsIncoherentBudgets(t *testing.T) {
	capacity := int64(100 << 30)
	if err := DefaultStorageLimits(capacity).Validate(capacity); err != nil {
		t.Fatalf("the documented defaults are invalid: %v", err)
	}
	for name, mutate := range map[string]func(*StorageLimits){
		"reserve above capacity":    func(l *StorageLimits) { l.ReserveBytes = capacity + 1 },
		"watermarks inverted":       func(l *StorageLimits) { l.LowWatermarkBytes = l.HighWatermarkBytes },
		"high watermark off volume": func(l *StorageLimits) { l.HighWatermarkBytes = capacity + 1 },
		"no disposable budget":      func(l *StorageLimits) { l.DisposableBudgetBytes = 0 },
		"no protected budget":       func(l *StorageLimits) { l.ProtectedBudgetBytes = -1 },
		"negative grace":            func(l *StorageLimits) { l.GraceWindow = -time.Second },
		"no measure interval":       func(l *StorageLimits) { l.MeasureInterval = 0 },
		"unbounded reclaim":         func(l *StorageLimits) { l.MaxReclaimPerPass = 0 },
	} {
		limits := DefaultStorageLimits(capacity)
		mutate(&limits)
		if err := limits.Validate(capacity); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestStorageForkDirtyIncludesNestedWork(t *testing.T) {
	for _, mode := range []string{"clean", "tracked", "untracked", "commit", "assume unchanged", "staged only", "staged deletion"} {
		t.Run(mode, func(t *testing.T) {
			repo := nestedSessionSource(t)
			workspace, err := forkspace.Setup(repo, "storage")
			if err != nil {
				t.Fatal(err)
			}
			sessionWorkspaceGit(t, workspace, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "--quiet")
			child := filepath.Join(workspace, "vendor", "child", "nested space")
			switch mode {
			case "tracked", "commit", "assume unchanged":
				if mode == "assume unchanged" {
					sessionWorkspaceGit(t, child, "update-index", "--assume-unchanged", "code")
				}
				sessionWorkspaceWrite(t, filepath.Join(child, "code"), "uncommitted nested work\n")
				if mode == "commit" {
					sessionWorkspaceGit(t, child, "add", "code")
					sessionWorkspaceGit(t, child, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "nested history")
				}
			case "staged only", "staged deletion":
				original, err := os.ReadFile(filepath.Join(child, "code"))
				if err != nil {
					t.Fatal(err)
				}
				if mode == "staged only" {
					sessionWorkspaceWrite(t, filepath.Join(child, "code"), "staged nested work\n")
					sessionWorkspaceGit(t, child, "add", "code")
				} else {
					sessionWorkspaceGit(t, child, "rm", "code")
				}
				if err := os.WriteFile(filepath.Join(child, "code"), original, 0o600); err != nil {
					t.Fatal(err)
				}
			case "untracked":
				sessionWorkspaceWrite(t, filepath.Join(child, "new file"), "untracked work\n")
			}
			service := &Service{}
			dirty, reason := service.forkIsDirty(repo, "storage")
			if dirty != (mode != "clean") {
				t.Fatalf("dirty=%v: %s", dirty, reason)
			}
			if _, err := os.Stat(child); err != nil {
				t.Fatalf("inspection removed child: %v", err)
			}
		})
	}
}

// A hydrated LFS file differs from its pointer by stat, but it is the committed content, not work.
func TestStorageForkDirtyIgnoresHydratedLFS(t *testing.T) {
	repo := nestedSessionSource(t, []byte("hydrated\x00payload\n"))
	workspace, err := forkspace.Setup(repo, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if err := forkspace.HydrateLFS(context.Background(), workspace, gitOut(repo, "rev-parse", "HEAD"), forkspace.ProjectLFS(repo, gitOut(repo, "rev-parse", "HEAD"))); err != nil {
		t.Fatal(err)
	}
	service := &Service{}
	if dirty, reason := service.forkIsDirty(repo, "storage"); dirty {
		t.Fatalf("hydrated LFS read as dirty: %s", reason)
	}
	sessionWorkspaceWrite(t, filepath.Join(workspace, "code"), "real work\n")
	if dirty, _ := service.forkIsDirty(repo, "storage"); !dirty {
		t.Fatal("real work beside hydrated LFS read as clean")
	}
}

// A discarded session whose source GC took away is not measured, so it is no problem in the report.
// A closed one keeps its fork, so a folder missing there still shows.
func TestStorageRepositoriesSkipCollectedDiscardedSources(t *testing.T) {
	root, present := t.TempDir(), t.TempDir()
	gone := filepath.Join(root, "collected", "repository")
	service := &Service{stateRoot: t.TempDir()}
	repos, err := service.storageRepositories([]session.Session{
		{Repository: gone, State: session.SessionDiscarded},
		{Repository: present, State: session.SessionDiscarded},
		{Repository: filepath.Join(root, "closed", "repository"), State: session.SessionClosed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(repos, gone) || !slices.Contains(repos, present) || len(repos) != 2 {
		t.Errorf("repositories = %q", repos)
	}
}
