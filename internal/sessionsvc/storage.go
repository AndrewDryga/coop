package sessionsvc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// Why a fork's storage is being kept. Only "disposable" and "staged_discard" are
// bytes that can be reclaimed through their respective owner-controlled cleanup paths.
const (
	StorageCategoryActive        = "active"
	StorageCategoryGrace         = "grace"
	StorageCategoryDisposable    = "disposable"
	StorageCategoryProtected     = "protected"
	StorageCategoryStagedDiscard = "staged_discard"
	StorageCategoryControl       = "control"
	StorageCategoryUnattributed  = "unattributed"
)

const (
	// The approved per-worker ceiling for inactive disposable forks.
	DefaultStorageDisposableBudget = 10 << 30
	// The documented grace an ordinary completed session's workspace gets before its storage is
	// anybody's to reclaim, matching the control plane's own 15-minute close grace.
	DefaultStorageGraceWindow = 15 * time.Minute
	// A full tree walk is expensive; a heartbeat is not allowed to cost one. measured_at carries
	// the staleness so a reader never has to guess.
	DefaultStorageMeasureInterval = 5 * time.Minute
	// Cleanup concurrency is bounded by doing one scan at a time and at most this many candidates
	// in it, so reclamation can never crowd out the runtime work it exists to protect.
	DefaultStorageMaxReclaimPerPass = 4

	storageForkRootEntries = 4096
)

// StorageLimits is the configured storage policy for one worker.
//
// The watermarks are USED-byte levels on the accounted volume: allocation closes at or above the
// high one and reopens only at or below the low one, which is what stops a worker from flapping
// open the instant a single fork is reclaimed. ReserveBytes is a FREE-byte floor underneath both,
// and it is never spent on new work: cleanup and control run inside it. Checkpoint
// recovery allocates new custody and waits above the reserve, retaining its body and fence.
//
// The defaults are derived from the volume's measured capacity rather than written down as
// absolutes, because the same worker binary runs on very different disks. They keep ONE reserve
// free and, once that is breached, require TWO before taking new work again: on a 500 GiB volume
// that is a 25 GiB reserve, allocation closing at 475 GiB used and reopening at 450 GiB.
//
// The watermarks deliberately track the reserve rather than a fixed "percent full" line. A worker
// does not own the whole volume, and refusing every session because unrelated data fills the host
// disk is not this policy's job — keeping room for the work coop itself accepts is.
type StorageLimits struct {
	ReserveBytes          int64
	HighWatermarkBytes    int64
	LowWatermarkBytes     int64
	DisposableBudgetBytes int64
	ProtectedBudgetBytes  int64
	GraceWindow           time.Duration
	MeasureInterval       time.Duration
	MaxReclaimPerPass     int
}

// DefaultStorageLimits derives a policy from measured capacity. A capacity of zero — an unreadable
// volume — yields only the capacity-independent fields, and the caller must not evaluate pressure
// against it.
func DefaultStorageLimits(capacityBytes int64) StorageLimits {
	limits := StorageLimits{
		DisposableBudgetBytes: DefaultStorageDisposableBudget,
		GraceWindow:           DefaultStorageGraceWindow,
		MeasureInterval:       DefaultStorageMeasureInterval,
		MaxReclaimPerPass:     DefaultStorageMaxReclaimPerPass,
	}
	if capacityBytes <= 0 {
		return limits
	}
	limits.ReserveBytes = capacityBytes / 20
	limits.HighWatermarkBytes = capacityBytes - limits.ReserveBytes
	limits.LowWatermarkBytes = capacityBytes - 2*limits.ReserveBytes
	// Protected storage that alone reaches the level reclamation would have to return the volume
	// to is protected storage reclamation can never fix. Refuse new work and say why, rather than
	// deleting protected data to satisfy a quota.
	limits.ProtectedBudgetBytes = limits.LowWatermarkBytes
	return limits
}

// Validate rejects a policy that cannot be satisfied. capacityBytes of zero checks only the
// internal coherence, for the configuration path that runs before any volume is measured.
func (l StorageLimits) Validate(capacityBytes int64) error {
	if l.ReserveBytes < 0 {
		return errors.New("storage reserve cannot be negative")
	}
	if l.LowWatermarkBytes <= 0 || l.LowWatermarkBytes >= l.HighWatermarkBytes {
		return errors.New("storage watermarks must be an ordered low/high pair")
	}
	if l.DisposableBudgetBytes <= 0 {
		return errors.New("storage disposable budget must be positive")
	}
	if l.ProtectedBudgetBytes <= 0 {
		return errors.New("storage protected budget must be positive")
	}
	if l.GraceWindow < 0 {
		return errors.New("storage grace window cannot be negative")
	}
	if l.MeasureInterval <= 0 {
		return errors.New("storage measure interval must be positive")
	}
	if l.MaxReclaimPerPass <= 0 {
		return errors.New("storage reclamation must be bounded to a positive number of candidates")
	}
	if capacityBytes > 0 && (l.ReserveBytes > capacityBytes || l.HighWatermarkBytes > capacityBytes) {
		return errors.New("storage limits exceed the measured volume capacity")
	}
	return nil
}

func (l StorageLimits) budget() StorageBudget {
	return StorageBudget{
		ReserveBytes: l.ReserveBytes, HighWatermarkBytes: l.HighWatermarkBytes,
		LowWatermarkBytes: l.LowWatermarkBytes, DisposableBudgetBytes: l.DisposableBudgetBytes,
		ProtectedBudgetBytes: l.ProtectedBudgetBytes,
		GraceSeconds:         int64(l.GraceWindow / time.Second),
		MeasureSeconds:       int64(l.MeasureInterval / time.Second),
		MaxReclaimPerPass:    l.MaxReclaimPerPass,
	}
}

// StorageBudget is the operator-readable projection of StorageLimits.
type StorageBudget struct {
	ReserveBytes          int64 `json:"reserve_bytes"`
	HighWatermarkBytes    int64 `json:"high_watermark_bytes"`
	LowWatermarkBytes     int64 `json:"low_watermark_bytes"`
	DisposableBudgetBytes int64 `json:"disposable_budget_bytes"`
	ProtectedBudgetBytes  int64 `json:"protected_budget_bytes"`
	GraceSeconds          int64 `json:"grace_seconds"`
	MeasureSeconds        int64 `json:"measure_seconds"`
	MaxReclaimPerPass     int   `json:"max_reclaim_per_pass"`
}

// StorageTotals charges retained trees at their single-link block allocation.
// A file clone may share some of that charge. Reclaimable categories exclude
// regular files of writable staged jobs when their private extents are unknown.
type StorageTotals struct {
	BaselineSharedBytes int64 `json:"baseline_shared_bytes"`
	ActiveBytes         int64 `json:"active_bytes"`
	GraceBytes          int64 `json:"grace_bytes"`
	DisposableBytes     int64 `json:"disposable_bytes"`
	ProtectedBytes      int64 `json:"protected_bytes"`
	StagedDiscardBytes  int64 `json:"staged_discard_bytes"`
	ControlBytes        int64 `json:"control_bytes"`
	UnattributedBytes   int64 `json:"unattributed_bytes"`
	PrivateStateBytes   int64 `json:"private_state_bytes"`
	CompanionBytes      int64 `json:"companion_bytes"`
	CheckpointBytes     int64 `json:"checkpoint_bytes"`
	ReviewArtifactBytes int64 `json:"review_artifact_bytes"`
	Unknown             bool  `json:"unknown"`
}

// reclaimable is everything an authorized discard or staged-cleanup retry could return.
func (t StorageTotals) reclaimable() int64 {
	return t.DisposableBytes + t.StagedDiscardBytes
}

// retained is everything this worker is holding on purpose. The shared baseline belongs here: the
// parent checkout keeps those links alive, so discarding every fork would not return them.
func (t StorageTotals) retained() int64 {
	return t.BaselineSharedBytes + t.ActiveBytes + t.GraceBytes + t.ProtectedBytes + t.ControlBytes +
		t.PrivateStateBytes + t.CompanionBytes + t.CheckpointBytes + t.ReviewArtifactBytes
}

// StorageFork is one directory under a fork root and the evidence that put it in its category.
type StorageFork struct {
	Repository            string `json:"repository"`
	Name                  string `json:"name"`
	Generation            string `json:"generation,omitempty"`
	SessionID             string `json:"session_id,omitempty"`
	Category              string `json:"category"`
	Reason                string `json:"reason,omitempty"`
	AllocatedBytes        int64  `json:"allocated_bytes"`
	SharedBytes           int64  `json:"shared_bytes"`
	ExclusiveBytes        int64  `json:"exclusive_bytes"`
	UnverifiedExtentBytes int64  `json:"unverified_extent_bytes,omitempty"`
	AgeSeconds            int64  `json:"age_seconds"`
	Unknown               bool   `json:"unknown,omitempty"`
}

// StorageRoot is one accounted volume.
type StorageRoot struct {
	Repository    string `json:"repository"`
	Path          string `json:"path"`
	CapacityBytes int64  `json:"capacity_bytes"`
	FreeBytes     int64  `json:"free_bytes"`
}

// StorageReport is the worker's own inventory. Storage is exactly what rides on the hello; the
// rest is detail for whoever is looking at this worker directly.
type StorageReport struct {
	Storage  workerproto.Storage `json:"storage"`
	Budget   StorageBudget       `json:"budget"`
	Totals   StorageTotals       `json:"totals"`
	Roots    []StorageRoot       `json:"roots"`
	Forks    []StorageFork       `json:"forks"`
	Problems []string            `json:"problems"`
}

// StorageReclaim is one bounded reclamation pass.
type StorageReclaim struct {
	StagedPurged          int `json:"staged_purged"`
	SourcesPruned         int `json:"sources_pruned"`
	SnapshotsPruned       int `json:"snapshots_pruned"`
	CompanionsReclaimed   int `json:"companions_reclaimed"`
	CompanionStagesPurged int `json:"companion_stages_purged"`
	// NetworkSessionsExpired counts closed sessions whose network records went.
	NetworkSessionsExpired int      `json:"network_sessions_expired"`
	Problems               []string `json:"problems"`
}

// StoragePressureError refuses one NEW fork and names the limit that refused it, so a controller
// can tell "this worker is full" from "this request was wrong" without parsing prose.
type StoragePressureError struct {
	Reason               string
	FreeBytes            int64
	UsedBytes            int64
	ReserveBytes         int64
	HighWatermarkBytes   int64
	LowWatermarkBytes    int64
	ProtectedBytes       int64
	ProtectedBudgetBytes int64
}

func (e *StoragePressureError) Error() string { return e.detail() }

// Unwrap gives the refusal the retryable service code, so it reaches a controller as
// storage_unavailable rather than an internal failure it would stop retrying.
func (e *StoragePressureError) Unwrap() error {
	return &session.Error{Code: session.CodeStorageUnavailable, Detail: e.detail()}
}

func (e *StoragePressureError) detail() string {
	switch {
	case e.Reason == workerproto.StorageRefusalProtectedBudget:
		return fmt.Sprintf(
			"refusing a new workspace: %d bytes of protected storage exceed the %d-byte budget, and protected storage is never deleted to make room",
			e.ProtectedBytes, e.ProtectedBudgetBytes)
	case e.FreeBytes < e.ReserveBytes:
		return fmt.Sprintf("refusing a new workspace: %d free bytes are below the %d-byte reserve",
			e.FreeBytes, e.ReserveBytes)
	default:
		return fmt.Sprintf(
			"refusing a new workspace: %d used bytes reached the %d-byte high watermark; allocation reopens under the %d-byte low watermark",
			e.UsedBytes, e.HighWatermarkBytes, e.LowWatermarkBytes)
	}
}

// storagePressure is the sticky allocation decision. It is one small state machine so the number
// published on the heartbeat and the number an allocation is refused against can never disagree.
type storagePressure struct {
	closed bool
	reason string
}

func (p *storagePressure) evaluate(limits StorageLimits, capacity, free, protected int64) (string, *string) {
	used := capacity - free
	switch {
	case free < limits.ReserveBytes:
		p.closed, p.reason = true, workerproto.StorageRefusalReserveExhausted
	case protected > limits.ProtectedBudgetBytes:
		p.closed, p.reason = true, workerproto.StorageRefusalProtectedBudget
	case used >= limits.HighWatermarkBytes:
		// The protocol has two reasons and this is the space one; the watermark close is still an
		// "out of room" refusal, just an earlier one than the bare reserve floor.
		p.closed, p.reason = true, workerproto.StorageRefusalReserveExhausted
	case p.closed && used > limits.LowWatermarkBytes:
		// Hysteresis: a refusal holds until the volume is back under the LOW watermark, so one
		// reclaimed fork cannot reopen allocation just to close it again on the next create.
	default:
		p.closed, p.reason = false, ""
	}
	if !p.closed {
		return workerproto.StorageAllocationOpen, nil
	}
	reason := p.reason
	return workerproto.StorageAllocationRefused, &reason
}

// storageAccountant is the service's storage state: the configured policy, the sticky pressure
// decision, the last measurement, and the admissions currently in flight.
type storageAccountant struct {
	mu                   sync.Mutex
	measureMu            sync.Mutex
	reclaimMu            sync.Mutex
	snapshotSweep        companionSnapshotSweep
	companionCursor      int
	companionStageCursor int
	companionStageFirst  bool
	configured           *StorageLimits
	pressure             storagePressure
	report               *StorageReport
	measuredAt           time.Time
	inflight             int
	meanForkBytes        int64
}

// setStorageLimits replaces the policy and drops the cached measurement, so the next report is
// classified under the new one.
func (s *Service) setStorageLimits(limits StorageLimits) error {
	if err := limits.Validate(0); err != nil {
		return err
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	bound := limits
	s.storage.configured = &bound
	s.storage.report = nil
	return nil
}

func (s *Service) storageLimitsLocked(capacityBytes int64) StorageLimits {
	if s.storage.configured != nil {
		return *s.storage.configured
	}
	return DefaultStorageLimits(capacityBytes)
}

// Staging precedes session creation, so a crashed create can leave owned forks
// with no session row. A row can also name a fork root no staged source holds.
func (s *Service) storageRepositories(sessions []session.Session) ([]string, error) {
	seen := map[string]bool{}
	var repos []string
	add := func(repo string) {
		if repo == "" || !filepath.IsAbs(repo) || seen[repo] {
			return
		}
		seen[repo] = true
		repos = append(repos, repo)
	}
	for _, sess := range sessions {
		// A discarded session's workspace is gone, and source GC may since have collected its job
		// source. Nothing of it is left to measure, so a missing folder is no problem to report.
		if sess.State == session.SessionDiscarded {
			if _, err := os.Lstat(storageMeasurePath(sess.Repository)); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		add(sess.Repository)
	}
	root := filepath.Join(s.stateRoot, "job-sources")
	info, err := os.Lstat(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return nil, errors.New("job source inventory is not a private directory")
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, fmt.Errorf("read job source inventory: %w", err)
		}
		if len(entries) > storageForkRootEntries {
			return nil, errors.New("job source inventory exceeds its scan bound")
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".source-") {
				continue // An unpublished source cannot own a session workspace.
			}
			info, err := entry.Info()
			if err != nil || !validSessionDigest(entry.Name()) || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
				return nil, errors.New("job source inventory contains an unproven directory")
			}
			add(filepath.Join(root, entry.Name(), "repository"))
		}
	}
	sort.Strings(repos)
	return repos, nil
}

// storageMeasurePath is the existing path whose volume a repository's forks land on.
func storageMeasurePath(repo string) string {
	home := forkspace.Home(repo)
	if info, err := os.Lstat(home); err == nil && info.IsDir() {
		return home
	}
	return repo
}

// StorageReport returns the worker's storage accounting, re-measuring only when the cached one is
// older than the configured interval. A tree walk is far too expensive to run on every heartbeat,
// so measured_at carries the staleness instead of the walk carrying the cost.
func (s *Service) StorageReport(ctx context.Context) (StorageReport, error) {
	if report, ok := s.cachedStorageReport(); ok {
		return report, nil
	}
	s.storage.measureMu.Lock()
	defer s.storage.measureMu.Unlock()
	if report, ok := s.cachedStorageReport(); ok {
		return report, nil
	}
	report, err := s.measureStorage(ctx)
	if err != nil {
		return StorageReport{}, err
	}
	s.storage.mu.Lock()
	bound := report
	s.storage.report = &bound
	s.storage.measuredAt = time.Now()
	s.storage.meanForkBytes = meanForkBytes(report.Forks)
	s.storage.mu.Unlock()
	return report, nil
}

func (s *Service) cachedStorageReport() (StorageReport, bool) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.report == nil {
		return StorageReport{}, false
	}
	// The accountant's own stamp, not the published one: a measurement that found no readable
	// volume publishes no storage object, and it must still be cached or every heartbeat would
	// pay for a full tree walk.
	limits := s.storageLimitsLocked(s.storage.report.Storage.CapacityBytes)
	if time.Since(s.storage.measuredAt) >= limits.MeasureInterval {
		return StorageReport{}, false
	}
	return *s.storage.report, true
}

func meanForkBytes(forks []StorageFork) int64 {
	total, counted := int64(0), int64(0)
	for _, fork := range forks {
		if fork.Generation == "" {
			continue // not a fork coop created: control state, staged garbage, or a foreign directory
		}
		total += fork.ExclusiveBytes + fork.UnverifiedExtentBytes
		counted++
	}
	if counted == 0 {
		return 0
	}
	return total / counted
}

func (s *Service) measureStorage(ctx context.Context) (StorageReport, error) {
	// measured_at is published at second resolution; the classification compares against the real
	// clock, because a truncated "now" can land BEFORE a session that closed this second and turn
	// an eligible workspace back into one inside its grace window.
	now := time.Now().UTC()
	measuredAt := now.Truncate(time.Second)
	sessions, err := s.store.ListSessionsForRecovery(ctx)
	if err != nil {
		return StorageReport{}, err
	}
	byFork := make(map[string]session.Session, len(sessions))
	for _, sess := range sessions {
		byFork[storageForkKey(sess.Repository, sess.ForkName, sess.ForkGeneration)] = sess
	}

	report := StorageReport{}
	scan := forkspace.NewUsageScan()
	// Classification needs only the grace window, which does not depend on capacity; the
	// capacity-bound limits are resolved once the tightest volume is known below.
	limits := s.storageLimitsSnapshot()
	repositories, err := s.storageRepositories(sessions)
	if err != nil {
		return StorageReport{}, err
	}
	for _, repo := range repositories {
		s.measureForkRoot(scan, repo, byFork, limits, now, &report)
		if s.isStagedStorageRepository(repo) {
			usage := s.measureTree(scan, repo, &report)
			report.Totals.ControlBytes += usage.ExclusiveBytes()
			report.Totals.BaselineSharedBytes += usage.SharedBytes
		}
	}
	s.measurePrivateState(scan, &report)

	volume, ok := s.accountedVolume(&report)
	if !ok {
		// No volume could be read. Publish nothing rather than a zeroed disk: unknown is not zero.
		report.Budget = limits.budget()
		return report, nil
	}
	limits = s.storageLimitsFor(volume.CapacityBytes)
	unattributed := report.Totals.UnattributedBytes
	published := &unattributed
	if report.Totals.Unknown {
		published = nil
	}
	allocation, reason := s.evaluateStoragePressure(limits, volume.CapacityBytes, volume.FreeBytes, report.Totals.retained())
	report.Budget = limits.budget()
	report.Storage = workerproto.Storage{
		Version: workerproto.StorageVersion, MeasuredAt: measuredAt,
		CapacityBytes: volume.CapacityBytes, FreeBytes: volume.FreeBytes,
		ReserveBytes: limits.ReserveBytes, HighWatermarkBytes: limits.HighWatermarkBytes,
		LowWatermarkBytes: limits.LowWatermarkBytes,
		DisposableBytes:   report.Totals.reclaimable(), ProtectedBytes: report.Totals.retained(),
		UnattributedBytes: published, Allocation: allocation, RefusalReason: reason,
	}
	if err := report.Storage.Validate(); err != nil {
		// Either a bug or limits an operator wrote that do not fit the volume this daemon actually
		// measured. Advertise nothing rather than numbers describing no real disk, and say so
		// somewhere an operator will see without polling the endpoint.
		report.Storage = workerproto.Storage{}
		report.Problems = append(report.Problems, "storage accounting is incoherent: "+err.Error())
		s.log.Warn("worker storage accounting is incoherent and will not be advertised",
			"capacity_bytes", volume.CapacityBytes, "error", err)
	}
	return report, nil
}

func (s *Service) storageLimitsSnapshot() StorageLimits {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return s.storageLimitsLocked(0)
}

func (s *Service) storageLimitsFor(capacityBytes int64) StorageLimits {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return s.storageLimitsLocked(capacityBytes)
}

func (s *Service) evaluateStoragePressure(limits StorageLimits, capacity, free, protected int64) (string, *string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return s.storage.pressure.evaluate(limits, capacity, free, protected)
}

// accountedVolume is the tightest volume behind this worker's roots. Admission is bounded by
// whichever filesystem runs out first, and capacity/free have to come from the same statfs or the
// pair describes no real disk.
func (s *Service) accountedVolume(report *StorageReport) (forkspace.Filesystem, bool) {
	tightest, found := forkspace.Filesystem{}, false
	for _, root := range report.Roots {
		volume := forkspace.Filesystem{CapacityBytes: root.CapacityBytes, FreeBytes: root.FreeBytes}
		if volume.CapacityBytes <= 0 {
			continue
		}
		if !found || volume.FreeBytes < tightest.FreeBytes {
			tightest, found = volume, true
		}
	}
	return tightest, found
}

func (s *Service) isStagedStorageRepository(repo string) bool {
	return filepath.Dir(filepath.Dir(repo)) == filepath.Join(s.stateRoot, "job-sources")
}

func storageForkKey(repo, name, generation string) string {
	return repo + "\x00" + name + "\x00" + generation
}

func (s *Service) measureForkRoot(
	scan *forkspace.UsageScan,
	repo string,
	byFork map[string]session.Session,
	limits StorageLimits,
	now time.Time,
	report *StorageReport,
) {
	root := StorageRoot{Repository: repo, Path: storageMeasurePath(repo)}
	if volume, err := forkspace.MeasureFilesystem(root.Path); err == nil {
		root.CapacityBytes, root.FreeBytes = volume.CapacityBytes, volume.FreeBytes
	} else {
		report.Problems = append(report.Problems, err.Error())
	}
	report.Roots = append(report.Roots, root)

	// Coop's own fork records live in its private state, outside the fork root. The report keeps
	// the name they had there, and lists them only when there are any: a first look makes the
	// folder empty.
	if records := forkspace.StateDir(repo); folderHasEntries(records) {
		usage := s.measureTree(scan, records, report)
		report.Totals.ControlBytes += usage.ExclusiveBytes()
		report.Totals.BaselineSharedBytes += usage.SharedBytes
		report.Forks = append(report.Forks, storageOwnEntry(repo, ".coop", usage,
			StorageCategoryControl, "co:op's own fork lifecycle, generation, reservation and execution records"))
	}

	home := forkspace.Home(repo)
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		report.Problems = append(report.Problems, err.Error())
		report.Totals.Unknown = true
		return
	}
	if len(entries) > storageForkRootEntries {
		report.Problems = append(report.Problems, fmt.Sprintf("fork root %q exceeds %d entries", home, storageForkRootEntries))
		report.Totals.Unknown = true
		return
	}
	for _, entry := range entries {
		path := filepath.Join(home, entry.Name())
		switch {
		case entry.Name() == filepath.Base(forkspace.StagedDiscardDir(repo)):
			// Proven garbage mid-removal. It is reclaimable, and it is measured separately so an
			// operator can tell "coop is cleaning up" from "coop is holding this".
			usage := s.measureTree(scan, path, report)
			fork := storageOwnEntry(repo, entry.Name(), usage,
				StorageCategoryStagedDiscard, "workspaces proven removable whose deletion has not finished")
			// A renamed discard has already lost the per-workspace session path.
			if s.isStagedStorageRepository(repo) {
				report.withholdUnverifiedExtents(&fork, usage)
			}
			report.Totals.StagedDiscardBytes += fork.ExclusiveBytes
			report.Totals.BaselineSharedBytes += usage.SharedBytes
			report.Forks = append(report.Forks, fork)
		default:
			s.measureForkEntry(scan, repo, entry.Name(), path, entry.IsDir(), byFork, limits, now, report)
		}
	}
}

// storageOwnEntry is the inventory line for a directory coop itself owns under a fork root.
func storageOwnEntry(repo, name string, usage forkspace.Usage, category, reason string) StorageFork {
	return StorageFork{
		Repository: repo, Name: name, Category: category, Reason: reason,
		AllocatedBytes: usage.AllocatedBytes, SharedBytes: usage.SharedBytes,
		ExclusiveBytes: usage.ExclusiveBytes(), Unknown: usage.Unknown,
	}
}

// Files sharing extents still own distinct inodes. Until a filesystem can
// prove which extents are private, withhold the possible shared charge from
// promised reclaim. Budget checks keep the full charge, and reserve checks
// read the current volume's free space on every admission.
func (r *StorageReport) withholdUnverifiedExtents(fork *StorageFork, usage forkspace.Usage) {
	if usage.SingleLinkFileBytes == 0 {
		return
	}
	fork.UnverifiedExtentBytes = usage.SingleLinkFileBytes
	fork.ExclusiveBytes -= fork.UnverifiedExtentBytes
	fork.Unknown = true
	r.Totals.Unknown = true
}

func (s *Service) measureTree(scan *forkspace.UsageScan, path string, report *StorageReport) forkspace.Usage {
	usage, err := scan.Measure(path)
	if errors.Is(err, os.ErrNotExist) {
		return forkspace.Usage{}
	}
	if err != nil {
		report.Problems = append(report.Problems, err.Error())
		report.Totals.Unknown = true
		return forkspace.Usage{}
	}
	if usage.Unknown {
		report.Totals.Unknown = true
	}
	return usage
}

func (s *Service) measureForkEntry(
	scan *forkspace.UsageScan,
	repo, name, path string,
	isDir bool,
	byFork map[string]session.Session,
	limits StorageLimits,
	now time.Time,
	report *StorageReport,
) {
	usage := forkspace.Usage{}
	if isDir {
		usage = s.measureTree(scan, path, report)
	} else {
		// A loose file or symlink in a fork root is not a workspace and has no measured block
		// count here. Report it as storage nobody accounted for rather than inventing a number in
		// different units from every other total.
		usage.Unknown = true
		report.Totals.Unknown = true
	}
	fork := StorageFork{
		Repository: repo, Name: name,
		AllocatedBytes: usage.AllocatedBytes, SharedBytes: usage.SharedBytes,
		ExclusiveBytes: usage.ExclusiveBytes(), Unknown: usage.Unknown,
	}
	identity, owned, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		report.Problems = append(report.Problems, fmt.Sprintf("%s: %v", name, err))
	}
	if !isDir || !owned || err != nil || !forkspace.ValidExistingName(name) {
		// Nothing proves coop created this. It is storage, it is reported, and it is never
		// reclaimed on a guess.
		fork.Category, fork.Reason = StorageCategoryUnattributed, "no coop generation record proves ownership"
		if s.isStagedStorageRepository(repo) {
			report.withholdUnverifiedExtents(&fork, usage)
		}
		report.Totals.UnattributedBytes += usage.ExclusiveBytes()
		report.Totals.BaselineSharedBytes += fork.SharedBytes
		report.Forks = append(report.Forks, fork)
		return
	}
	fork.Generation = string(identity.Generation)
	var owner *session.Session
	if sess, ok := byFork[storageForkKey(repo, name, string(identity.Generation))]; ok {
		owner = &sess
	} else if sess, ok := byFork[storageForkKey(repo, name, "")]; ok {
		// A session bound before fork generations existed still owns its workspace.
		owner = &sess
	}
	// The fork can exist before its session row or in another store. In
	// either case a staged root alone cannot rule out a writable clone.
	if owner == nil && s.isStagedStorageRepository(repo) || owner != nil && owner.Source != nil && !owner.RepositoryReadOnly {
		report.withholdUnverifiedExtents(&fork, usage)
	}
	if owner != nil {
		fork.SessionID = owner.ID
		fork.AgeSeconds = int64(now.Sub(owner.UpdatedAt).Seconds())
	} else if created, err := forkspace.GenerationCreatedAt(repo, identity); err == nil {
		fork.AgeSeconds = int64(now.Sub(created).Seconds())
	}
	fork.Category, fork.Reason = s.classifyFork(repo, identity, owner, limits, now)
	switch fork.Category {
	case StorageCategoryActive:
		report.Totals.ActiveBytes += usage.ExclusiveBytes()
	case StorageCategoryGrace:
		report.Totals.GraceBytes += usage.ExclusiveBytes()
	case StorageCategoryDisposable:
		report.Totals.DisposableBytes += fork.ExclusiveBytes
	default:
		report.Totals.ProtectedBytes += usage.ExclusiveBytes()
	}
	report.Totals.BaselineSharedBytes += fork.SharedBytes
	report.Forks = append(report.Forks, fork)
}

// classifyFork decides what may happen to one owned fork, cheapest and most conclusive proof
// first. Everything it cannot positively clear stays protected.
func (s *Service) classifyFork(
	repo string,
	identity forkspace.Identity,
	owner *session.Session,
	limits StorageLimits,
	now time.Time,
) (string, string) {
	if forkspace.NeedsStop(repo, identity.Name) {
		return StorageCategoryProtected, "a worker or its cleanup is still pending"
	}
	if err := forkspace.RequireNoForkExecutionsLocked(repo, identity); err != nil {
		return StorageCategoryProtected, "sandbox activity is registered against this fork"
	}
	if err := forkspace.RequireNoRebaseInstall(repo, identity); err != nil {
		return StorageCategoryProtected, "a fork rebase is unfinished"
	}
	if _, err := os.Lstat(forkspace.LandIntentPath(repo, identity)); err == nil {
		return StorageCategoryProtected, "an interrupted fork land still owns this workspace"
	}
	if active, err := tasks.ForkTaskState(repo, identity); err != nil || active {
		return StorageCategoryProtected, "canonical task authority lives in this workspace"
	}
	if owner != nil {
		if s.sessionQuarantined(owner.ID) {
			return StorageCategoryProtected, "its session is quarantined"
		}
		if owner.State != session.SessionClosed && owner.State != session.SessionDiscarded {
			return StorageCategoryActive, "a live session owns it"
		}
		if now.Sub(owner.UpdatedAt) < limits.GraceWindow {
			return StorageCategoryGrace, "inside the close grace window"
		}
		if dirty, reason := s.forkIsDirty(repo, identity.Name); dirty {
			return StorageCategoryProtected, reason
		}
		return StorageCategoryDisposable, "its session is finished and its workspace is clean"
	}
	return StorageCategoryProtected, "no session in this store proves ownership; inspect manually"
}

// forkIsDirty reports uncommitted work. An unreadable status counts as dirty: a workspace coop
// cannot inspect is one it cannot prove is empty.
func (s *Service) forkIsDirty(repo, name string) (bool, string) {
	workspace := forkspace.Workspace(repo, name)
	// The LFS-aware status drops hydrated payloads that differ from their pointers only by stat;
	// submodules are inspected below through their own views.
	status, truncated, err := sessionWorkspaceStatusContext(context.Background(), workspace)
	if err != nil {
		return true, "its workspace status cannot be read"
	}
	if truncated || len(status) > 0 {
		return true, "it holds uncommitted work"
	}
	// Parent status must not enter a child's box-written Git configuration.
	// Inspect descendants through their own pinned views before allowing cleanup.
	head, err := sessionWorkspaceCommitContext(context.Background(), workspace, "HEAD")
	if err != nil {
		return true, "its workspace HEAD cannot be read"
	}
	remaining := 1024
	clean, err := storageGitlinksClean(context.Background(), workspace, head, 0, &remaining)
	if err != nil || !clean {
		return true, "a submodule holds uncommitted work or cannot be inspected"
	}
	return false, ""
}

// measurePrivateState accounts the per-session stores that outlive a turn: the agent's private
// state, read-only-session output scratch, companion checkouts, retained workspace checkpoints and
// review patches. They are counted by Lstat only — nothing here opens a file, because this state is
// credential-bearing or agent-produced.
func (s *Service) measurePrivateState(scan *forkspace.UsageScan, report *StorageReport) {
	root := StorageRoot{Path: s.stateRoot}
	if volume, err := forkspace.MeasureFilesystem(s.stateRoot); err == nil {
		root.CapacityBytes, root.FreeBytes = volume.CapacityBytes, volume.FreeBytes
		report.Roots = append(report.Roots, root)
	}
	for name, into := range map[string]*int64{
		"acp":                 &report.Totals.PrivateStateBytes,
		"output":              &report.Totals.PrivateStateBytes,
		"repositories":        &report.Totals.CompanionBytes,
		companionSnapshotRoot: &report.Totals.CompanionBytes,
		// Stages may contain unknown or replaced trees. Until GC proves their
		// receipt, conservatively retain their bytes as companion storage.
		companionDiscardRoot:    &report.Totals.CompanionBytes,
		"workspace-checkpoints": &report.Totals.CheckpointBytes,
		"review-artifacts":      &report.Totals.ReviewArtifactBytes,
		"review-candidates":     &report.Totals.ReviewArtifactBytes,
	} {
		usage := s.measureTree(scan, filepath.Join(s.stateRoot, name), report)
		*into += usage.ExclusiveBytes()
		report.Totals.BaselineSharedBytes += usage.SharedBytes
	}
}

// Reclaim at the low watermark, while reserve is still available. This runs
// before taking any fork allocation lock; invoking GC inside admitNewFork
// would invert the session/fork lock order against closed-session cleanup.
func (s *Service) reclaimBeforeAllocation(ctx context.Context) {
	volume, err := forkspace.MeasureFilesystem(s.stateRoot)
	if err != nil {
		return
	}
	limits := s.storageLimitsFor(volume.CapacityBytes)
	used := volume.CapacityBytes - volume.FreeBytes
	reservePressure := volume.FreeBytes-limits.ReserveBytes <= limits.ReserveBytes
	if used < limits.LowWatermarkBytes && !reservePressure {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, companionReclaimTimeout)
	defer cancel()
	s.reclaimStorageOnce(ctx)
}

// admitNewFork is the atomic pre-allocation pressure check. It re-reads free space under the
// accountant's lock — a statfs, not a walk — counts the admissions already in flight against the
// mean measured fork, and refuses a NEW workspace that would push the volume past its limits.
//
// It deliberately does NOT bound what an already-running task writes: once a fork exists, its
// agent can fill the disk, and nothing here pretends otherwise.
func (s *Service) admitNewFork(repo, _ string) (func(), error) {
	release := func() {}
	volume, err := forkspace.MeasureFilesystem(storageMeasurePath(repo))
	if err != nil {
		// A worker that cannot read its own volume keeps working. Turning an unreadable statfs
		// into a refusal would make a monitoring failure an outage.
		s.log.Warn("worker storage could not be measured before allocation", "repository", repo, "error", err)
		return release, nil
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	limits := s.storageLimitsLocked(volume.CapacityBytes)
	protected := int64(0)
	if s.storage.report != nil {
		protected = s.storage.report.Storage.ProtectedBytes
	}
	projected := volume.FreeBytes - int64(s.storage.inflight)*s.storage.meanForkBytes
	if projected < 0 {
		projected = 0
	}
	allocation, reason := s.storage.pressure.evaluate(limits, volume.CapacityBytes, projected, protected)
	if allocation == workerproto.StorageAllocationRefused && reason != nil {
		return nil, &StoragePressureError{
			Reason: *reason, FreeBytes: projected, UsedBytes: volume.CapacityBytes - projected,
			ReserveBytes: limits.ReserveBytes, HighWatermarkBytes: limits.HighWatermarkBytes,
			LowWatermarkBytes: limits.LowWatermarkBytes,
			ProtectedBytes:    protected, ProtectedBudgetBytes: limits.ProtectedBudgetBytes,
		}
	}
	s.storage.inflight++
	return func() {
		s.storage.mu.Lock()
		s.storage.inflight--
		s.storage.mu.Unlock()
	}, nil
}

// ReclaimStorage finishes removals already staged by an authorized discard, then removes staged job
// sources no session can still use (pruneJobSources) and the network records of sessions closed past
// retention (expireClosedSessionNetworks). An unbound fork generation is not proof of an
// orphan: its owner may live in another session store, or its create operation may have stopped
// before publishing a reservation. Such workspaces require manual review.
func (s *Service) ReclaimStorage(ctx context.Context) (StorageReclaim, error) {
	if !s.storage.reclaimMu.TryLock() {
		return StorageReclaim{}, nil
	}
	defer s.storage.reclaimMu.Unlock()
	sessions, err := s.store.ListSessionsForRecovery(ctx)
	if err != nil {
		return StorageReclaim{}, err
	}
	limits := s.storageLimitsSnapshot()
	result := StorageReclaim{}
	defer func() {
		if result.CompanionsReclaimed > 0 || result.CompanionStagesPurged > 0 || result.StagedPurged > 0 || result.SourcesPruned > 0 || result.SnapshotsPruned > 0 {
			s.storage.mu.Lock()
			s.storage.report = nil
			s.storage.mu.Unlock()
		}
	}()
	s.reclaimReviewStages(ctx, limits, &result)
	s.reclaimClosedCompanions(ctx, sessions, &result)
	s.reclaimCompanionSnapshots(ctx, &result)
	repositories, err := s.storageRepositories(sessions)
	if err != nil {
		return result, err
	}
	for _, repo := range repositories {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		purged, err := forkspace.PurgeStagedDiscards(repo, "")
		result.StagedPurged += purged
		if err != nil {
			result.Problems = append(result.Problems, err.Error())
		}
	}
	now := time.Now()
	pruned, problems := s.pruneJobSources(ctx, sessions, now)
	result.SourcesPruned = pruned
	result.Problems = append(result.Problems, problems...)
	expired, err := s.expireClosedSessionNetworks(ctx, sessions, now)
	result.NetworkSessionsExpired = expired
	if err != nil {
		result.Problems = append(result.Problems, fmt.Sprintf("expire closed sessions' network records: %v", err))
	}
	return result, nil
}

// reclaimStorageOnce is the maintenance loop's bounded reclamation pass. It shares the existing
// cleanup tick rather than adding a second cleanup daemon, and it logs only when it did something.
func (s *Service) reclaimStorageOnce(ctx context.Context) {
	result, err := s.ReclaimStorage(ctx)
	if err != nil && ctx.Err() == nil {
		s.log.Error("worker storage reclamation failed", "error", err)
		return
	}
	for _, problem := range result.Problems {
		s.log.Warn("worker storage reclamation problem", "problem", problem)
	}
	if result.StagedPurged > 0 {
		// Staged fork discards and interrupted review and checkpoint stages share this counter.
		s.log.Info("purged staged discards", "staged_purged", result.StagedPurged)
	}
	if result.SnapshotsPruned > 0 {
		s.log.Info("pruned companion snapshots no session can still use", "snapshots_pruned", result.SnapshotsPruned)
	}
	if result.CompanionsReclaimed > 0 || result.CompanionStagesPurged > 0 {
		s.log.Info("reclaimed closed-session companions", "companions_reclaimed", result.CompanionsReclaimed, "staged_purged", result.CompanionStagesPurged)
	}
	if result.SourcesPruned > 0 {
		s.log.Info("removed staged job sources no session can still use", "sources_pruned", result.SourcesPruned)
	}
	if result.NetworkSessionsExpired > 0 {
		s.log.Info("removed the network records of sessions closed past retention", "network_sessions_expired", result.NetworkSessionsExpired)
	}
}

// A fork may use ordinary .git/modules storage; companion custody's
// independent-directory requirement does not apply to it. Each populated child
// still gets a private pinned index and its own trusted view, never parent Git recursion.
func storageGitlinksClean(ctx context.Context, workspace, commit string, depth int, remaining *int) (bool, error) {
	if depth > 32 || *remaining <= 0 {
		return false, errors.New("too many nested submodules")
	}
	*remaining--
	links, err := forkspace.Gitlinks(ctx, workspace, commit)
	if err != nil {
		return false, err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return false, err
	}
	defer root.Close()
	for path, expected := range links {
		if _, err := root.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		child, err := forkspace.SubmoduleDirectory(workspace, path)
		if err != nil {
			return false, err
		}
		entries, err := os.ReadDir(child)
		if err != nil {
			return false, err
		}
		if len(entries) == 0 {
			continue
		}
		if _, err := root.Lstat(filepath.Join(path, ".git")); err != nil {
			return false, err
		}
		head, err := sessionWorkspaceCommitContext(ctx, child, "HEAD")
		if err != nil || head != expected {
			return false, err
		}
		// The pinned index below detects hidden worktree edits, but cannot see
		// staged-only work whose working bytes were restored to HEAD.
		if _, _, err := runSessionWorkspaceGitWithEnvContext(ctx, child, sessionWorkspaceGitOutputLimit, sessionCompanionGitEnv(),
			"diff-index", "--cached", "--quiet", "--ignore-submodules=dirty", expected, "--"); err != nil {
			return false, err
		}
		status, truncated, err := sessionPinnedStatusContext(ctx, session.CompanionRepository{Workspace: child, BaseCommit: expected})
		if err != nil || truncated || len(status) != 0 {
			return false, err
		}
		clean, err := storageGitlinksClean(ctx, child, expected, depth+1, remaining)
		if err != nil || !clean {
			return false, err
		}
	}
	return true, nil
}

func folderHasEntries(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}
