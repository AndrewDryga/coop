package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runfiles"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// reapMinimumAge is how long a temp entry must exist before it can be reaped
// even when nothing mounts it.
//
// Ownership alone is not enough: a box being launched right now has written its
// config and not yet started its container, so for a moment its files are
// genuinely unmounted. Deleting one then breaks the launch in a way that looks
// like a corrupt config. Age alone is not enough either, because a warm box can
// outlive any threshold. Together they are safe — old AND unmounted.
const reapMinimumAge = time.Hour

// tempPrefixes are the temp entries this sweep may remove: kinds no box mounts, or whose owner decides. It is not every
// name coop creates in the temp directory: a staged build context (coop-buildctx-) and a fork
// review or gate clone are removed only by their own deferred cleanup, so a killed coop leaves them
// until the OS clears temp. Anything not listed is never touched. That includes a run folder there: it does not say which daemon its box ran on, so no
// listing can prove it unused (see runDirPrefix).
var tempPrefixes = []string{
	"coop-audit-trees-",
	// What a killed test binary leaves: teststate's folder.
	"coop-test-state-",
	// A Compose command's private copy of registry auth, under the protected runfiles root. It
	// lives for that one command, well inside the hour of grace.
	"coop-compose-client-",
	// One Compose command's or build's private inputs: the compose snapshot and its overrides,
	// the approved service image pins, a filtered, protected or controller start's own Compose
	// document (a protected one holds the services' resolved environment), and a toolchain build's
	// context. Each lives for its command
	// or build and no container binds from it (the .coopignore copies a sidecar binds are kept in
	// the durable service state instead), so one an hour old is a killed coop's leftover. A filtered
	// start's document lives from its preparation to its box's cleanup instead, which an approval
	// prompt can stretch past the hour, so its owner decides (filteredServicesDirPrefix).
	"coop-compose-",
	"coop-service-images-",
	filteredServicesDirPrefix,
	"coop-service-filesystem-",
	"coop-controller-services-",
	"coop-toolchain-",
	// Host network setup's empty project, which its smoke box mounts; its owner decides
	// (ownedFolderPrefixes).
	networkSetupDirPrefix,
	// An Apple project image exported to check its layers, and the filesystem helper's build log. Each
	// lives for that one check or build.
	"coop-image-check-",
	"coop-fs-build-",
	// An editor session's handoff to the process that replaces it, read and removed as that starts.
	"coop-acp-resume-",
	// One image build's own files, kept for longer (buildFilePrefixes), and a commit draft's private
	// settings and workspace, which its box mounts; its owner decides (ownedFolderPrefixes).
	projectBuildIDPrefix,
	baseBuildDirPrefix,
	commitDraftDirPrefix,
}

// filteredServicesDirPrefix names the folder of a filtered start's own Compose document. It names the
// process that wrote it (recordRunOwner); one without a record, from an older coop, goes by age.
const filteredServicesDirPrefix = "coop-filtered-services-"

// commitDraftDirPrefix names the folder of one commit message draft.
const commitDraftDirPrefix = "coop-commit-draft-"

// NewCommitDraftDir makes a commit draft's folder, which names this process as its owner: the agent
// writing the draft may take longer than reapMinimumAge.
func NewCommitDraftDir() (string, error) { return newOwnedTempDir("", commitDraftDirPrefix) }

// runDirPrefix names the folder in the runfiles root where an ordinary run keeps every file its
// box mounts. Two things can still use one: the coop process that made it, and a container that
// run started. So the folder names both. Its owner record (recordRunOwner) is written first, and
// its daemon record (recordRunDaemon) before the run starts any container, because only the
// daemon that runs a box can say the box is gone: any other daemon's listing never shows it.
// runFolderUnused is the judgment; removing a live box's files is worse than keeping a killed one's.
const runDirPrefix = "coop-run-"

// runDaemonFile, inside a run folder, holds the ID of the daemon the run's box was started on.
const runDaemonFile = "daemon"

// runOwnerFile, inside a run folder, names the coop process that made it, as a supervisor label
// does (supervisorLabelValue), with a final newline that marks the record complete.
const runOwnerFile = "owner"

// Docker Desktop may still hold a nested bind briefly after the last
// container exits. Remove all other artifacts now, but keep the two
// records the daily sweep needs to safely retry a partial cleanup.
func removeRunFolder(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.Remove(dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == runOwnerFile || name == runDaemonFile {
			continue
		}
		if strings.HasPrefix(name, cachePrivatePrefix) {
			err = errors.Join(err, removeReadOnlyTree(root, name))
		} else {
			err = errors.Join(err, root.RemoveAll(name))
		}
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// removeReadOnlyTree removes name in root, also when it holds folders without write permission, as
// Go's module cache does.
func removeReadOnlyTree(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	_ = fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = root.Chmod(path, 0o700)
		}
		return nil // the second removal reports what is still in the way
	})
	return root.RemoveAll(name)
}

// rebootMargin is how long before this host booted a run folder must have last changed for the
// reboot alone to prove it unused. It covers a clock set forward after boot, which moves the boot
// time recorded by the kernel past folders a live process made before the change.
const rebootMargin = 24 * time.Hour

// runfilesPrefixes adds what only the private runfiles root holds: each run's folder, each editor
// session's tool handoff and child folders, and the folders a coop hands Docker as its client config:
// one for a build, and an empty one for a whole run. It mounts neither, so old and unmounted does not mean unused there. Removing a live one
// costs the run nothing, since Docker reads a missing one as empty, and in that owner-only folder no
// one else can recreate it. A build's holds its result too, so it is kept for longer
// (buildFileAge). In a shared /tmp anyone could, with a Docker config of their own, so a
// temp directory sweep never looks for these.
var runfilesPrefixes = slices.Concat(tempPrefixes, []string{"coop-docker-client-", dockerBuildDirPrefix}, ownedFolderPrefixes)

// buildFilePrefixes are what one image build reads or writes while it runs: the working folder where
// Docker writes the image ID the build ends with (runtime.Docker.BuildImage), the file a project
// build's ID goes to, and the shared base's build context. A build can outlive reapMinimumAge, and
// losing one fails it, so they go only after buildFileAge, longer than any build runs.
var buildFilePrefixes = []string{dockerBuildDirPrefix, projectBuildIDPrefix, baseBuildDirPrefix}

const (
	dockerBuildDirPrefix = "coop-docker-build-"
	projectBuildIDPrefix = "coop-build-id-"
	baseBuildDirPrefix   = "coop-base-"
	buildFileAge         = 24 * time.Hour
)

// ownedFolderPrefixes are the folders that name the process that made them (recordRunOwner): a live
// editor session keeps its folders for days, so old and unmounted do not make one unused;
// runFolderUnused judges them.
var ownedFolderPrefixes = []string{runDirPrefix, mcpHandoffDirPrefix, sessionChildDirPrefix, networkSetupDirPrefix, commitDraftDirPrefix}

// mountLister is the part of the runtime reaping needs, named here so this can
// be tested without a container runtime.
type mountLister interface {
	// ComposeBinding names the daemon a runtime frozen by FreezeCompose lists, and only that one;
	// an unfrozen runtime names none.
	ComposeBinding() (endpoint, daemonID string)
	MountSourcesByLabel(ctx context.Context, key, value string) (map[string]runtime.MountHolder, error)
}

// KeptRunFolder is a run folder over a day old that a sweep kept, and why: a box still mounts it,
// removing it failed, or, with neither set, its records do not prove its run has stopped. It is
// what lets doctor say why a leftover it reports is still there.
type KeptRunFolder struct {
	Path      string `json:"path"`
	Box       string `json:"box,omitempty"`       // the box that mounts something in it
	Workspace string `json:"workspace,omitempty"` // the folder that box works in
	Error     string `json:"error,omitempty"`     // why removing it failed
}

// ErrMountsUnknown marks a reap that removed nothing because the runtime could not say what boxes
// mount. Unlike a failed removal, it is worth trying again soon.
var ErrMountsUnknown = errors.New("cannot tell what boxes mount")

// ReapOrphanTempEntries removes coop temp files and directories that no box is
// using.
//
// These leak because cleanup is a deferred call, and a deferred call does not
// run when the process is killed — which is the normal way a box ends under
// supervision, a restart, or a machine going to sleep. The happy path already
// cleans up after itself; this is for every other path.
//
// It refuses to act rather than guess. If the runtime cannot be asked what is
// mounted, nothing is deleted: a transient failure to list containers must not
// read as permission to delete the files they are using.
func ReapOrphanTempEntries(
	ctx context.Context,
	lister mountLister,
	dir string,
	now time.Time,
) (int, error) {
	mounted, err := lister.MountSourcesByLabel(ctx, LabelKey, LabelBox)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrMountsUnknown, err)
	}
	host, _ := thisHost()
	boot, _ := processidentity.BootTime()
	removed, _, err := reapOrphanEntries(dir, tempPrefixes, runJudge{host: host, boot: boot}, mounted, now)
	return removed, err
}

// ReapUnmountedTempKinds is ReapOrphanTempEntries for Apple's container tool, which can never list
// mounts. It takes only the kinds no box mounts: a filtered start's service file by its owner, the
// rest by age. A folder a box does mount stays, even when its owner is gone: nothing here can say
// that its box is.
func ReapUnmountedTempKinds(dir string, now time.Time) (int, error) {
	kinds := slices.DeleteFunc(slices.Clone(tempPrefixes), func(prefix string) bool { return slices.Contains(ownedFolderPrefixes, prefix) })
	host, _ := thisHost()
	boot, _ := processidentity.BootTime()
	removed, _, err := reapOrphanEntries(dir, kinds, runJudge{host: host, boot: boot}, nil, now)
	return removed, err
}

// ReapOrphanRunfiles sweeps Coop's private runfiles root by the same rules, Docker client folders
// included, and each run's folder only by the daemon it recorded. It locates the root itself, so
// these folders are only ever reaped from the validated owner-only one, and it creates nothing: a
// host that never staged a run has no root to sweep.
//
// A run folder is judged only by a frozen runtime, whose whole listing comes from the one daemon
// it names (runtime.FreezeCompose): the CLI otherwise follows whichever Docker context is current,
// so a `docker context use` mid-listing could pass one daemon's word off as another's.
//
// kept is each run folder over a day old it left, and why.
func ReapOrphanRunfiles(ctx context.Context, lister mountLister, cfg *config.Config, now time.Time) (removed int, kept []KeptRunFolder, err error) {
	host, _ := thisHost()
	boot, _ := processidentity.BootTime()
	return reapOrphanRunfiles(ctx, lister, cfg, now, host, boot)
}

// reapOrphanRunfiles is ReapOrphanRunfiles for a coop on host, on a host that booted at boot (zero
// when unknown), so tests can judge owners and reboots this process cannot be.
func reapOrphanRunfiles(ctx context.Context, lister mountLister, cfg *config.Config, now time.Time, host string, boot time.Time) (int, []KeptRunFolder, error) {
	root, exists, err := config.ExistingRunfiles(cfg)
	if err != nil || !exists {
		return 0, nil, err
	}
	mounted, err := lister.MountSourcesByLabel(ctx, LabelKey, LabelBox)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrMountsUnknown, err)
	}
	_, daemon := lister.ComposeBinding()
	return reapOrphanEntries(root, runfilesPrefixes, runJudge{daemon: daemon, host: host, boot: boot}, mounted, now)
}

// recordRunOwner names, inside a run folder it has just made, the coop process that made it, before
// anything else goes in: a run killed at any later moment leaves a folder a sweep can attribute.
// owner is "" when this host cannot name the process (supervisorLabelValue); the folder then has no
// record and runFolderUnused judges it as owner-less. A record cut short could read as another
// process that is gone, so only a complete one stays.
func recordRunOwner(runDir, owner string) {
	if owner == "" {
		return
	}
	path := filepath.Join(runDir, runOwnerFile)
	if os.WriteFile(path, []byte(owner+"\n"), 0o600) != nil {
		_ = os.Remove(path)
	}
}

// newOwnedTempDir makes a folder in root, or in the temp folder for "", that names this process as its
// owner, for a sweep to judge by.
func newOwnedTempDir(root, prefix string) (string, error) {
	dir, err := os.MkdirTemp(root, prefix)
	if err != nil {
		return "", err
	}
	recordRunOwner(dir, tempDirOwner(dir, os.Getpid()))
	return dir, nil
}

// tempDirOwner is the owner record for pid's folder dir. Such a folder belongs to no workspace, so it
// is its own scope.
func tempDirOwner(dir string, pid int) string {
	return supervisorLabelValue(workspaceScope(dir), pid)
}

// recordRunDaemon names, inside a run's folder, the daemon its box is about to start on; "" says
// the box may start on a daemon nobody could name, which no sweep can judge. Once written the record
// stays: a folder without one says its run never started a container, which lets a sweep remove it
// as soon as its owner is gone. So a record coop cannot write stops the launch instead.
func recordRunDaemon(runDir, daemon string) error {
	if runDir == "" {
		return nil
	}
	record := ""
	if daemon != "" {
		record = daemon + "\n"
	}
	if err := os.WriteFile(filepath.Join(runDir, runDaemonFile), []byte(record), 0o600); err != nil {
		return fmt.Errorf("record the Docker daemon in the run folder: %w", err)
	}
	return nil
}

// recordDaemonAtStart records the daemon again just before a box starts through the runtime CLI.
// The CLI starts the box on whichever daemon the current Docker context selects at that moment, not
// the one the launch probed before its setup, and a `docker context use` while the task channel,
// services or broker start would leave the folder naming a daemon that never sees this box: a sweep
// there would remove a live box's files. So the record is rewritten to the daemon that answers now.
// The one race left, a switch between this probe and the start, is the same whether the record
// changed or not; dropping a changed record instead would keep a killed run's credentials forever.
// A probe that names no daemon records none, so the folder is kept.
func recordDaemonAtStart(ctx context.Context, rt runtime.Runtime, runDir string) (runtime.Machine, error) {
	if rt.AppleReady() {
		return runtime.Machine{}, nil // it has no contexts to switch, so the launch's record stands
	}
	if ctx == nil {
		ctx = context.Background()
	}
	machine, err := rt.LaunchMachine(ctx)
	if err != nil {
		machine = runtime.Machine{}
	}
	return machine, recordRunDaemon(runDir, machine.ID)
}

// appleInstallation is what an Apple Container run's folder names in place of a daemon
// (ReapAppleRunFolders); "" when the tool cannot say, or not in time, which keeps the folder.
func appleInstallation(ctx context.Context, rt runtime.Runtime) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id, _, err := rt.AppleIdentity(ctx)
	if err != nil {
		return ""
	}
	return id
}

// runJudge holds what a pass knows when it judges a run folder: the daemon it pinned and listed
// ("" for none), the host field this coop writes, and when this host booted (zero when unknown).
type runJudge struct {
	daemon string
	host   string
	boot   time.Time
}

// runFolderUnused reports whether the run folder at path, last changed at changed, has records
// that prove nothing outside the caller's mount listing can still use it. The caller removes it only
// when it is also old and no listed box mounts it.
//
//   - It names its owner: that process is provably gone from this host (pid gone or reused), and
//     the run either started no container (no daemon record), started its box on the pinned daemon
//     (whose listing the caller checked), or ended before this host's last boot.
//   - It names no owner, because this host could not name the process or the folder records none:
//     it names the pinned daemon, or it last changed before this host's last boot. No
//     process outlives a reboot, nor does a box on a daemon that can mount this host's files.
//
// Everything else stays: a live owner, one this host cannot check, a record it cannot read, a box
// on another or an unnamed daemon, an owner-less folder from since the boot.
func (j runJudge) runFolderUnused(path string, changed time.Time) bool {
	beforeBoot := !j.boot.IsZero() && changed.Before(j.boot.Add(-rebootMargin))
	daemon, err := os.ReadFile(filepath.Join(path, runDaemonFile))
	started := !errors.Is(err, fs.ErrNotExist)
	onPinned := err == nil && j.daemon != "" && strings.TrimSpace(string(daemon)) == j.daemon
	owner, recorded, ok := runOwner(path)
	if !recorded {
		return onPinned || beforeBoot
	}
	if !ok || !supervisorProvablyDead(owner, j.host) {
		return false
	}
	return !started || onPinned || beforeBoot
}

// runOwner reads the owner record of the run folder at path. recorded is false when it has none;
// ok is true only for a complete record this version can read.
func runOwner(path string) (owner supervisorRef, recorded, ok bool) {
	record, err := os.ReadFile(filepath.Join(path, runOwnerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return supervisorRef{}, false, false
	}
	label, complete := strings.CutSuffix(string(record), "\n")
	owner, ok = parseSupervisorLabel(label)
	return owner, true, err == nil && complete && ok
}

// leftoverRunAge is how old a run folder must be before doctor counts it as left behind: older than
// any setup, and old enough for the daily cleanup to have had its chance.
const leftoverRunAge = 24 * time.Hour

// LeftoverRunFolders lists, by name, the paths of the run folders in Coop's runfiles root that are
// over a day old and whose owner is gone or was never recorded: what killed runs left that the daily
// cleanup has not removed, because it has not run since or cannot yet prove that no box uses them.
// It reads only the folders' own records, asks no runtime and creates nothing, so doctor can report
// it anywhere. root is "" when there is no runfiles root.
func LeftoverRunFolders(cfg *config.Config, now time.Time) (root string, leftovers []string, err error) {
	root, exists, err := config.ExistingRunfiles(cfg)
	if err != nil || !exists {
		return "", nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return root, nil, err
	}
	host, _ := thisHost()
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), runDirPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < leftoverRunAge {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if owner, recorded, ok := runOwner(path); !recorded || ok && supervisorProvablyDead(owner, host) {
			leftovers = append(leftovers, path)
		}
	}
	return root, leftovers, nil
}

// reapOrphanEntries removes dir's old, unmounted entries with one of prefixes. mounted is what the
// boxes of judge's daemon mount, and a run folder goes only when judge proves it unused. kept is each
// run folder old enough for doctor to report (leftoverRunAge) that stayed, and why.
func reapOrphanEntries(dir string, prefixes []string, judge runJudge, mounted map[string]runtime.MountHolder, now time.Time) (int, []KeptRunFolder, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil, err
	}
	var removed int
	var kept []KeptRunFolder
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := entry.Info()
		if err != nil {
			continue
		}
		keep := func(why KeptRunFolder) {
			if strings.HasPrefix(name, runDirPrefix) && now.Sub(info.ModTime()) >= leftoverRunAge {
				why.Path = path
				kept = append(kept, why)
			}
		}
		if holder, ok := tempEntryMounted(path, mounted); ok {
			keep(KeptRunFolder{Box: holder.Container, Workspace: holder.WorkingDir})
			continue
		}
		minimumAge := reapMinimumAge
		if slices.ContainsFunc(buildFilePrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			minimumAge = buildFileAge
		}
		if now.Sub(info.ModTime()) < minimumAge {
			continue
		}
		owned := slices.ContainsFunc(ownedFolderPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
		if strings.HasPrefix(name, filteredServicesDirPrefix) {
			_, owned, _ = runOwner(path)
		}
		if owned && !judge.runFolderUnused(path, info.ModTime()) {
			keep(KeptRunFolder{})
			continue
		}
		remove := os.RemoveAll
		if strings.HasPrefix(name, runDirPrefix) && info.IsDir() {
			root, err := os.OpenRoot(dir)
			if err == nil {
				err = runfiles.RescueDrafts(root, name)
				root.Close()
			}
			if err != nil {
				failures = append(failures, err)
				keep(KeptRunFolder{Error: err.Error()})
				continue
			}
			remove = removeRunFolder
		}
		if err := remove(path); err != nil {
			failures = append(failures, err)
			keep(KeptRunFolder{Error: err.Error()})
			continue
		}
		removed++
	}
	return removed, kept, errors.Join(failures...)
}

// tempEntryMounted reports a box that mounts path or something in it.
func tempEntryMounted(path string, mounted map[string]runtime.MountHolder) (runtime.MountHolder, bool) {
	path = filepath.Clean(path)
	for source, holder := range mounted {
		source = filepath.Clean(source)
		rel, err := filepath.Rel(path, source)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return holder, true
		}
	}
	return runtime.MountHolder{}, false
}
