package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// tempReapInterval is how often orphaned temp entries are swept.
//
// Daily rather than per-run: the leak accumulates over days, and asking the
// container runtime what is mounted on every single command would put an
// inspect round trip on a hot path to solve a slow problem.
const tempReapInterval = 24 * time.Hour

// serviceLockSweepLimit bounds how many service-launch locks one pass looks at, so the tens of
// thousands that piled up before the sweep existed go over days rather than in one launch.
const serviceLockSweepLimit = 10000

// tempReapTimeout bounds the sweep. It is housekeeping — if the runtime is slow
// or wedged, giving up costs nothing and blocking costs the user's command.
const tempReapTimeout = 30 * time.Second

// recoverFilesystemAdmissions is box.RecoverFilesystemAdmissions; a variable so a test can see what
// the sweep asks of it.
var recoverFilesystemAdmissions = box.RecoverFilesystemAdmissions

func tempReapPath(cfg *config.Config) string {
	return filepath.Join(cfg.LocalHome(), "temp-reap")
}

// appleReapPath stamps the day for the pass on Apple's container tool. It is a stamp of its own: that
// pass does only part of the work, so on a Mac that uses Docker too it must not count as Docker's.
func appleReapPath(cfg *config.Config) string {
	return tempReapPath(cfg) + "-apple"
}

func tempReapDue(path string, now time.Time) bool {
	fi, err := os.Stat(path)
	return err != nil || now.Sub(fi.ModTime()) >= tempReapInterval
}

// startTempReap sweeps orphaned box temp entries once a day, in the background
// of a box launch.
//
// Coop's per-run cleanup is a deferred call, which does not run when the
// process is killed — the normal way a box ends under supervision, a restart,
// or a machine sleeping. Everything those runs leave behind accumulates in the
// temp directory until it fills the volume.
//
// The sweep dies with its process, so it starts, once per process, only where a
// box keeps the process alive: runBox (direct, editor and fork launches) and the
// orphan-box sweep that loop and fork starts run first. A build's recycle runs that sweep too, near its end; if the process
// exits first, the next launch tries again. Doctor probes, eval trials and fork
// merge gates launch boxes without it.
//
// Nothing waits on this and nothing is reported: a user running a command should
// never see housekeeping in their output or their latency. Every runtime call and
// removal happens in the goroutine; the launch pays for a few filesystem calls. It reports whether it
// started a pass.
func (a *app) startTempReap() bool {
	if !a.tempReapPending {
		return false
	}
	a.tempReapPending = false // once per process
	stamp := tempReapPath(a.cfg)
	if a.rt.IsApple() {
		stamp = appleReapPath(a.cfg)
	}
	if !tempReapDue(stamp, time.Now()) {
		return false
	}
	go reapTemp(a.rt, a.cfg.Clone(), stamp) // the launch goes on changing a.cfg (a loop's applyTarget)
	return true
}

// reapTemp is one pass over the system temp directory and Coop's private runfiles root. That root
// keeps ordinary run credentials and policy snapshots out of the shared temp directory, where a
// prior box with a broad /tmp bind could observe a later run, and holds each run's Docker client
// folder. Locating it is read-only, so housekeeping never creates run state.
//
// A run's folder is judged only by the daemon its box started on (box.ReapOrphanRunfiles): the
// runtime lists the boxes of one Docker daemon, and another daemon's boxes are simply missing from
// that list. So when there is a runfiles root to judge, the pass first pins the daemon the current
// Docker context selects, and lists only that daemon however the context changes meanwhile. A pin
// keeps a Docker client folder in that root while it lists, so a host without one is not pinned.
// Docker at an endpoint that is not a local socket (TCP, SSH) cannot be pinned, and a pass with no
// pinned daemon keeps every run folder while it still clears the rest. Apple's container cannot
// list mounts at all, so there the pass removes only its own leftover tags and folders, the temp entries
// no box mounts, the run folders whose owner no box names (box.ReapAppleRunFolders), the records of
// gone projects (sweepGoneRecords), the network records that need no image listing and the caches of
// gone checkouts, and stamps a day of its own (appleReapPath).
//
// It stamps the day only after a pass in which the runtime said what is mounted. A process that
// exits mid-pass — a launch that fails at once, a coop stopped — stamps nothing, and a pass that
// could not ask removed nothing, so either way the next launch tries again. A pass that failed any
// other way, such as a removal the filesystem refused, would fail again, so it waits a day. Coops
// launched while one sweeps may sweep too, which only repeats work: every pass asks what is mounted
// before it removes anything. The stamp also holds why the pass kept each run folder doctor reports
// as left behind (keptRunFoldersRecord), since nobody watches the pass itself.
func reapTemp(rt runtime.Runtime, cfg *config.Config, stamp string) {
	ctx, cancel := context.WithTimeout(context.Background(), tempReapTimeout)
	defer cancel()
	cfg.SweepHostLocks(time.Now())
	repos := box.KnownProjectPaths()
	box.ScanSessionStorage(ctx, repos, true)
	_, _ = box.ReapAppleTags(ctx, rt, time.Now())
	_, _ = box.ReapAppleFolders(time.Now())
	if rt.IsApple() {
		_, _ = box.ReapUnmountedTempKinds(os.TempDir(), time.Now())
		_, _ = box.ReapAppleRunFolders(ctx, rt, cfg, time.Now())
		// What needs no image listing goes: the records of gone projects, refusals and earlier Apple images.
		_, _ = box.SweepGoneNetworkRecords(ctx, rt, time.Now())
		sweepGoneRecords()
		// The caches and private folders of checkouts gone for 30 days; last, as removing one can take a while.
		_, _ = box.ReapGoneAppleCaches(ctx, rt, cfg.LocalDir, time.Now())
		pruneProjectState(repos, cfg.TasksFiles)
		stampReap(stamp, nil)
		return
	}
	ambient := rt
	if _, exists, err := config.ExistingRunfiles(cfg); err == nil && exists {
		if pinned, err := rt.FreezeCompose(ctx); err == nil {
			rt = pinned
		}
	}
	if _, err := box.ReapOrphanTempEntries(ctx, rt, os.TempDir(), time.Now()); errors.Is(err, box.ErrMountsUnknown) {
		return
	}
	// The run folders it keeps are what doctor reports as left behind, so it records why for doctor:
	// a box still mounts one, removing it failed, or its run may still be going.
	_, kept, err := box.ReapOrphanRunfiles(ctx, rt, cfg, time.Now())
	if errors.Is(err, box.ErrMountsUnknown) {
		return
	}
	// A run with no state folder to name keeps its run files beside the settings (LocalHome falls back to
	// BoxHome). A box it started may still use its own, so the sweep retires them as they end, and the
	// folder goes once it is empty.
	if cfg.LocalDir != "" && cfg.BoxHome != "" && cfg.LocalDir != cfg.BoxHome {
		earlier := cfg.Clone()
		earlier.LocalDir = ""
		if _, _, err := box.ReapOrphanRunfiles(ctx, rt, earlier, time.Now()); errors.Is(err, box.ErrMountsUnknown) {
			return
		}
		_ = os.Remove(filepath.Join(cfg.BoxHome, "runfiles"))
	}
	sweepGoneRecords()
	// Filesystem helpers of every workspace, which a launch only recovers in its own: a timed-out
	// host setup check's deleted scratch folder, a project nobody opened since a Docker restart.
	_, _ = recoverFilesystemAdmissions(ctx, rt, "")
	// The steps below ask the daemon the context names, as a build's reclaim and the launch sweeps do.
	// None needs the pin: each removal rests on what that same daemon answers, which refuses to remove
	// an image or volume a container uses, on this host's process table, or on a checkout gone from
	// this disk, and a dropped image record costs nothing.
	// Gateway helpers of filtered runs whose records are gone, which record-based recovery never finds.
	_, _ = box.ReapRecordlessNetworkHelpers(ctx, ambient)
	// A dead run's own services in a workspace nobody launches in again, such as a removed fork.
	_, _ = box.ReapDeadRunServices(ctx, ambient)
	// The cache and private volumes and project images of checkouts gone for 30 days.
	_, _ = box.ReapGoneCheckouts(ctx, ambient)
	// After the helpers above, so the images they held can go. A launch builds the filesystem
	// helper's image with no build step to reclaim after, and a removed image leaves its records.
	_, _ = box.ReclaimFilesystemImages(ctx, ambient, cfg)
	_, _ = box.DropImageRecordsWithoutImages(ctx, ambient, cfg)
	// Network build records of gone projects and memos of gone images, both kept for 90 days.
	_, _ = box.SweepGoneNetworkRecords(ctx, ambient, time.Now())
	// Agent homes of projects gone for 30 days; last, as removing one can take a while.
	_, _ = box.SweepGoneProjectHomes(ctx, rt, cfg, time.Now())
	pruneProjectState(repos, cfg.TasksFiles)
	stampReap(stamp, keptRunFoldersRecord(kept))
}

// sweepGoneRecords removes what co:op keeps on this host for repositories that are gone. It needs no
// container runtime.
func sweepGoneRecords() {
	// Views of repositories that are gone; the sweep keeps one it cannot judge or that holds an
	// unfinished rebase or merge.
	_, _ = forkspace.SweepGitViews()
	// Service-launch locks of repositories that are gone; one held is never touched.
	_, _ = forkspace.SweepServiceLaunchLocks(serviceLockSweepLimit)
	// Fork records folders that hold no record, and lock files of forks that have none left.
	_, _ = forkspace.SweepForkRecords(serviceLockSweepLimit, time.Now())
	// Task lease records of queues whose repository is gone.
	_, _ = tasks.SweepGoneLeaseRecords(serviceLockSweepLimit)
	// Hidden-files records and service approvals of checkouts gone for a month, and empty records.
	_, _ = box.SweepGoneHiddenFiles(serviceLockSweepLimit, time.Now())
	_, _ = box.SweepGoneServiceApprovals(serviceLockSweepLimit, time.Now())
}

func stampReap(stamp string, record []byte) {
	if err := os.MkdirAll(filepath.Dir(stamp), 0o755); err == nil {
		_ = os.WriteFile(stamp, record, 0o644)
	}
}

// keptRunFoldersVersion versions the stamp's record of the run folders a pass kept
// (.agent/kb/rules/one-upgrade-for-old-state.md); a stamp with none, or another version, records
// nothing. keptRunFoldersLimit bounds the record: doctor names a few folders and sums up the rest.
const (
	keptRunFoldersVersion = 1
	keptRunFoldersLimit   = 100
	keptRunFoldersBytes   = 64 << 10
)

type keptRunFolders struct {
	Version int                 `json:"version"`
	Kept    []box.KeptRunFolder `json:"kept"`
}

// keptRunFoldersRecord is the stamp's content: why the pass kept each leftover run folder, the
// error of a failed removal cut to its first line. A pass that kept none writes an empty stamp, so a
// folder removed since loses its old reason.
func keptRunFoldersRecord(kept []box.KeptRunFolder) []byte {
	if len(kept) == 0 {
		return nil
	}
	kept = slices.Clone(kept[:min(len(kept), keptRunFoldersLimit)])
	for i := range kept {
		kept[i].Error, _, _ = strings.Cut(kept[i].Error, "\n")
	}
	data, err := json.Marshal(keptRunFolders{Version: keptRunFoldersVersion, Kept: kept})
	if err != nil {
		return nil
	}
	return data
}

// readKeptRunFolders is the last pass's reasons by folder path, or none when it recorded none or
// the stamp cannot be read.
func readKeptRunFolders(cfg *config.Config) map[string]box.KeptRunFolder {
	// Never wait on a FIFO put in the stamp's place, nor read more than a record can hold.
	file, err := os.OpenFile(tempReapPath(cfg), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, keptRunFoldersBytes+1))
	var record keptRunFolders
	if err != nil || len(data) == 0 || len(data) > keptRunFoldersBytes ||
		json.Unmarshal(data, &record) != nil || record.Version != keptRunFoldersVersion {
		return nil
	}
	reasons := make(map[string]box.KeptRunFolder, len(record.Kept))
	for _, why := range record.Kept {
		reasons[why.Path] = why
	}
	return reasons
}

// Scanning archived task notes can outlast the runtime sweep. Bound it
// separately and vary the order so short launches cover other projects too.
func pruneProjectState(repos, configured []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// An empty sweep should never have to read the task archive. Once
	// either kind has a candidate, protect references across all projects.
	references := sync.OnceValues(func() (map[string]bool, error) {
		return tasks.RetainedReferences(ctx, repos, configured)
	})
	rand.Shuffle(len(repos), func(i, j int) { repos[i], repos[j] = repos[j], repos[i] })
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		loop.PruneRuns(ctx, repo, references)
		box.PruneSavedCheckouts(ctx, repo, references)
	}
}
