package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/nativedocker"
)

// fakeMounts is a runtime whose boxes mount sources. With daemon set, it is frozen to that daemon
// and lists it alone, as runtime.FreezeCompose makes the sweep's runtime.
type fakeMounts struct {
	daemon  string
	sources map[string]runtime.MountHolder
	err     error
}

func (f fakeMounts) ComposeBinding() (string, string) { return "", f.daemon }

func (f fakeMounts) MountSourcesByLabel(
	context.Context, string, string,
) (map[string]runtime.MountHolder, error) {
	return f.sources, f.err
}

func writeEntry(t *testing.T, dir, name string, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// newRunfiles is a Coop home with an empty private runfiles root, returned with links resolved as
// the launch mounts from it (macOS's temp directory is under a /var link).
func newRunfiles(t *testing.T) (*config.Config, string) {
	t.Helper()
	cfg := &config.Config{BoxHome: t.TempDir()}
	root := filepath.Join(cfg.BoxHome, "runfiles")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, root
}

// runFolder is a run's folder in root, made by a Coop that recorded no owner, whose box started on
// daemon (a record naming none when empty).
func runFolder(t *testing.T, root, name, daemon string, age time.Duration) string {
	t.Helper()
	return runFolderBy(t, root, name, "", true, daemon, age)
}

// runFolderBy is a run's folder in root with owner's record (none when empty). Its box started on
// daemon, as runFolder's did, or, when started is false, its run never started a container.
func runFolderBy(t *testing.T, root, name, owner string, started bool, daemon string, age time.Duration) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	recordRunOwner(path, owner)
	if err := os.WriteFile(filepath.Join(path, "env"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if started {
		if err := recordRunDaemon(path, daemon); err != nil {
			t.Fatal(err)
		}
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

// Reaping takes both signals, because either alone is wrong.
//
// Ownership alone races a box that has written its config and not yet started
// its container — for that moment its files are genuinely unmounted, and
// deleting one breaks the launch in a way that looks like a corrupt config.
// Age alone is wrong because a warm box outlives any threshold.
func TestReapNeedsBothUnmountedAndOld(t *testing.T) {
	cfg, root := newRunfiles(t)
	orphan := runFolder(t, root, "coop-run-orphan", "daemon-a", 3*time.Hour)
	inUse := runFolder(t, root, "coop-run-live", "daemon-a", 3*time.Hour)
	justWritten := runFolder(t, root, "coop-run-starting", "daemon-a", time.Minute)
	notOurs := writeDirEntry(t, root, "someone-elses-dir", 3*time.Hour)

	removed, _, err := ReapOrphanRunfiles(context.Background(),
		fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{inUse: {}}}, cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed %d entries, want 1", removed)
	}
	if exists(orphan) {
		t.Error("the orphan survived")
	}
	for name, path := range map[string]string{
		"a mounted run folder":      inUse,
		"a box that is starting up": justWritten,
		"another program's folder":  notOurs,
	} {
		if !exists(path) {
			t.Errorf("%s was deleted", name)
		}
	}
}

func TestReapPreservesRunDirectoryWhileAChildArtifactIsMounted(t *testing.T) {
	cfg, root := newRunfiles(t)
	run := runFolder(t, root, "coop-run-live", "daemon-a", 3*time.Hour)
	artifact := filepath.Join(run, "env")
	removed, _, err := ReapOrphanRunfiles(context.Background(),
		fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{artifact: {}}}, cfg, time.Now())
	if err != nil || removed != 0 {
		t.Fatalf("mounted run directory reap = %d, %v", removed, err)
	}
	if _, err := os.Stat(artifact); err != nil {
		t.Fatalf("mounted artifact was reaped with its parent: %v", err)
	}
}

// Doctor reports a run folder over a day old whose owner is gone, so for each one the sweep keeps it
// says why: the box that still mounts it, the removal that failed, or neither when its records do not
// prove the run stopped. A folder it removed, or one too young for doctor, needs no reason.
func TestReapRunfilesSaysWhyItKeptALeftoverRunFolder(t *testing.T) {
	cfg, root := newRunfiles(t)
	workspace := t.TempDir()
	gone := goneSupervisorLabel(t, workspace)
	day := 2 * leftoverRunAge
	mounted := runFolderBy(t, root, "coop-run-mounted", gone, true, "daemon-a", day)
	young := runFolderBy(t, root, "coop-run-young", gone, true, "daemon-a", 3*time.Hour)
	elsewhere := runFolderBy(t, root, "coop-run-elsewhere", gone, true, "daemon-b", day)
	stuck := runFolderBy(t, root, "coop-run-stuck", gone, true, "daemon-a", day)
	removable := runFolderBy(t, root, "coop-run-removable", gone, true, "daemon-a", day)
	// A folder whose entries cannot be unlinked, as one a box left read-only would be.
	locked := filepath.Join(stuck, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	when := time.Now().Add(-day)
	if err := os.Chtimes(stuck, when, when); err != nil {
		t.Fatal(err)
	}
	holder := runtime.MountHolder{Container: "coop-box-1", WorkingDir: "/work/project"}

	removed, kept, err := reapOrphanRunfiles(context.Background(), fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{
		filepath.Join(mounted, "env"): holder,
		filepath.Join(young, "env"):   holder,
	}}, cfg, time.Now(), localHost(), time.Time{})
	if removed != 1 || exists(removable) || err == nil {
		t.Fatalf("reap = %d, %v (removable folder left: %v); want the removable one gone and the failed removal returned", removed, err, exists(removable))
	}
	reasons := map[string]KeptRunFolder{}
	for _, why := range kept {
		reasons[filepath.Base(why.Path)] = why
	}
	if why := reasons["coop-run-mounted"]; why.Box != holder.Container || why.Workspace != holder.WorkingDir || why.Path != mounted {
		t.Errorf("the mounted folder's reason = %+v, want the box that mounts it", why)
	}
	if why, ok := reasons["coop-run-elsewhere"]; !ok || why != (KeptRunFolder{Path: elsewhere}) {
		t.Errorf("the unproven folder's reason = %+v (recorded: %v), want one naming no box or error", why, ok)
	}
	if why := reasons["coop-run-stuck"]; why.Error == "" || !exists(stuck) {
		t.Errorf("the folder that could not be removed has reason %+v, want its removal error", why)
	}
	if len(kept) != 3 {
		t.Errorf("kept = %+v, want reasons for exactly the mounted, unproven and stuck folders", kept)
	}
}

// A sweep lists one daemon's boxes, so it proves what that daemon's boxes use and nothing more:
// after `docker context use other`, or with DOCKER_HOST pointing elsewhere, the boxes still running
// on the first daemon are not in the listing at all, and their run folders look unused. A run
// folder is removed only when it names the daemon that answered; one that names another daemon,
// or none, is kept however old it is.
func TestReapRunfilesJudgesARunFolderOnlyByItsOwnDaemon(t *testing.T) {
	cfg, root := newRunfiles(t)
	here := runFolder(t, root, "coop-run-here", "daemon-a", 3*time.Hour)
	elsewhere := runFolder(t, root, "coop-run-elsewhere", "daemon-b", 3*time.Hour)
	unknown := runFolder(t, root, "coop-run-unknown", "", 3*time.Hour)

	removed, _, err := ReapOrphanRunfiles(context.Background(),
		fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}}, cfg, time.Now())
	if err != nil || removed != 1 {
		t.Fatalf("reap = %d, %v; want this daemon's one orphaned run folder", removed, err)
	}
	if exists(here) {
		t.Error("an orphaned run folder of the daemon that answered survived")
	}
	for name, path := range map[string]string{"another daemon's run folder": elsewhere, "a run folder that names no daemon": unknown} {
		if !exists(path) {
			t.Errorf("%s was removed on this daemon's word", name)
		}
	}

	// An unfrozen runtime names no daemon: Apple's container, or one the sweep could not pin. Its
	// listing proves no run folder unused, though what needs no daemon's word still goes.
	client := writeDirEntry(t, root, "coop-docker-client-1", 3*time.Hour)
	removed, _, err = ReapOrphanRunfiles(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, cfg, time.Now())
	if err != nil || removed != 1 || exists(client) || !exists(elsewhere) || !exists(unknown) {
		t.Fatalf("reap by an unfrozen runtime = %d, %v; want only the client folder removed", removed, err)
	}
}

// A run folder names the process that made it and, once its run could start a container, the daemon
// that container started on. The sweep removes it only when those records prove nothing can still
// use it: an owner this host can prove gone, and a run that started no container, started its box
// on the daemon whose listing shows it unused, or ended before this host last booted. A live run's
// folder survives however old it is and whatever its daemon record says.
func TestReapRunfilesJudgesARunFolderByItsOwnerAndDaemon(t *testing.T) {
	workspace := t.TempDir()
	live := liveSupervisorLabel(t, workspace)
	gone := goneSupervisorLabel(t, workspace)
	reused := deadSupervisorLabel(workspace)
	elsewhere := supervisorLabelOn(otherHost, workspace, os.Getpid())
	now := time.Now()
	sinceBoot, beforeBoot := 3*time.Hour, 72*time.Hour
	bootedRecently := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name    string
		owner   string
		started bool
		daemon  string
		age     time.Duration
		boot    time.Time
		removed bool
	}{
		{name: "a live run whose box is on this daemon", owner: live, started: true, daemon: "daemon-a", age: sinceBoot},
		{name: "a live run still setting up", owner: live, age: sinceBoot},
		{name: "a live run on another daemon", owner: live, started: true, daemon: "daemon-b", age: sinceBoot},
		{name: "a run killed during setup", owner: gone, age: sinceBoot, removed: true},
		{name: "a run killed during setup whose pid was reused", owner: reused, age: sinceBoot, removed: true},
		{name: "a killed run whose box was on this daemon", owner: gone, started: true, daemon: "daemon-a", age: sinceBoot, removed: true},
		{name: "a killed run whose box was on another daemon", owner: gone, started: true, daemon: "daemon-b", age: sinceBoot},
		{name: "a killed run whose box was on an unnamed daemon", owner: gone, started: true, age: sinceBoot},
		{name: "a killed run whose box was on another daemon before the last boot", owner: gone, started: true, daemon: "daemon-b", age: beforeBoot, boot: bootedRecently, removed: true},
		{name: "another host's run", owner: elsewhere, age: beforeBoot, boot: bootedRecently},
		{name: "an earlier co:op's run whose box was on this daemon", started: true, daemon: "daemon-a", age: sinceBoot, removed: true},
		{name: "an earlier co:op's run on another daemon", started: true, daemon: "daemon-b", age: sinceBoot},
		{name: "an earlier co:op's run with no daemon record", age: sinceBoot},
		{name: "an earlier co:op's run with no daemon record before the last boot", age: beforeBoot, boot: bootedRecently, removed: true},
		{name: "an earlier co:op's run on another daemon before the last boot", started: true, daemon: "daemon-b", age: beforeBoot, boot: bootedRecently, removed: true},
		{name: "an earlier co:op's run from within a day of the last boot", age: 25 * time.Hour, boot: bootedRecently},
		{name: "an earlier co:op's run when the boot time is unknown", age: beforeBoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, root := newRunfiles(t)
			run := runFolderBy(t, root, "coop-run-1", tc.owner, tc.started, tc.daemon, tc.age)
			removed, _, err := reapOrphanRunfiles(context.Background(),
				fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}}, cfg, now, localHost(), tc.boot)
			want := 0
			if tc.removed {
				want = 1
			}
			if err != nil || removed != want || exists(run) == tc.removed {
				t.Fatalf("reap = %d, %v (folder left: %v); want %d removed", removed, err, exists(run), want)
			}
		})
	}
}

// A coop acp editor session keeps its tool handoff and child folders for as long as the editor stays open, and
// a killed session leaves them behind. The sweep removes one by the run folder's rule: only once its
// owner is provably gone, or, for a folder that names no owner, once it predates the
// last boot. Old and unmounted alone never make a live session's folder unused.
func TestReapRunfilesJudgesAnEditorSessionsFoldersByTheirOwner(t *testing.T) {
	workspace := t.TempDir()
	now := time.Now()
	bootedRecently := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name    string
		owner   string
		age     time.Duration
		removed bool
	}{
		{name: "a live editor session's", owner: liveSupervisorLabel(t, workspace), age: 72 * time.Hour},
		{name: "a killed editor session's", owner: goneSupervisorLabel(t, workspace), age: 3 * time.Hour, removed: true},
		{name: "a killed editor session's from within the hour", owner: goneSupervisorLabel(t, workspace), age: 30 * time.Minute},
		{name: "another host's", owner: supervisorLabelOn(otherHost, workspace, os.Getpid()), age: 72 * time.Hour},
		{name: "an earlier co:op's since the last boot", age: 3 * time.Hour},
		{name: "an earlier co:op's before the last boot", age: 72 * time.Hour, removed: true},
	} {
		for _, prefix := range []string{mcpHandoffDirPrefix, sessionChildDirPrefix} {
			t.Run(prefix+tc.name, func(t *testing.T) {
				cfg, root := newRunfiles(t)
				folder := runFolderBy(t, root, prefix+"1", tc.owner, false, "", tc.age)
				removed, _, err := reapOrphanRunfiles(context.Background(),
					fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}}, cfg, now, localHost(), bootedRecently)
				if err != nil || exists(folder) == tc.removed {
					t.Fatalf("reap = %d, %v (folder left: %v); want removed %v", removed, err, exists(folder), tc.removed)
				}
			})
		}
	}
}

// An editor session's handoff folder names this process as its owner before the child writes into
// it, so a session killed at any moment leaves a folder the sweep can attribute.
func TestAnEditorHandoffFolderNamesItsOwner(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	repo := t.TempDir()
	dir, err := NewSessionMCPHandoffDir(cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(filepath.Join(dir, runOwnerFile))
	want := supervisorLabelValue(supervisorScope(RunSpec{Repo: repo}), os.Getpid())
	if err != nil || want == "" || string(record) != want+"\n" {
		t.Fatalf("owner record = %q (%v), want %q", record, err, want+"\n")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	judge := runJudge{daemon: "daemon-a", host: localHost(), boot: time.Now().Add(-time.Hour)}
	if judge.runFolderUnused(dir, info.ModTime().Add(-72*time.Hour)) {
		t.Fatal("this live session's handoff folder was judged unused")
	}
}

// An owner record cut short could name a process that is gone, though its run is live. Only a
// complete record, ended by its newline, is read; anything else keeps the folder, even from
// before the last boot.
func TestReapRunfilesKeepsAFolderWhoseOwnerRecordIsIncomplete(t *testing.T) {
	cfg, root := newRunfiles(t)
	run := runFolderBy(t, root, "coop-run-1", "", false, "", 72*time.Hour)
	label := goneSupervisorLabel(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(run, runOwnerFile), []byte(label), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(run, when, when); err != nil {
		t.Fatal(err)
	}
	removed, _, err := reapOrphanRunfiles(context.Background(), fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}},
		cfg, time.Now(), localHost(), time.Now().Add(-time.Hour))
	if err != nil || removed != 0 || !exists(run) {
		t.Fatalf("reap = %d, %v; want the folder kept", removed, err)
	}
}

func TestPartialRunCleanupPreservesRecordsForReaping(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	cfg, root := newRunfiles(t)
	gone := goneSupervisorLabel(t, t.TempDir())
	dir := runFolderBy(t, root, "coop-run-partial", gone, true, "daemon-a", 0)
	busy := filepath.Join(dir, "busy")
	if err := os.Mkdir(busy, 0700); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(busy, "child"), "file")
	if err := os.Chmod(busy, 0500); err != nil {
		t.Fatal(err)
	}
	err := removeRunFolder(dir)
	reap := func() (int, error) {
		n, _, err := ReapOrphanRunfiles(t.Context(), fakeMounts{daemon: "daemon-a"}, cfg, time.Now().Add(3*time.Hour))
		return n, err
	}
	n, retryErr := reap()
	if restore := os.Chmod(busy, 0700); restore != nil {
		t.Fatal(restore)
	}
	if !errors.Is(err, os.ErrPermission) || !errors.Is(retryErr, os.ErrPermission) || n != 0 {
		t.Fatalf("partial removal: %v, retry: %d %v", err, n, retryErr)
	}
	for _, name := range []string{runDaemonFile, runOwnerFile} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || len(b) == 0 {
			t.Errorf("lost %s: %q %v", name, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "env")); !os.IsNotExist(err) {
		t.Error("unrelated artifact was left behind")
	}
	if n, err := reap(); err != nil || n != 1 {
		t.Fatalf("final reap: %d %v", n, err)
	}
}

// Go makes the folders of its module cache read-only, and a run on Apple Container can have that cache
// in its run folder. It must not stay on disk.
func TestRunCleanupRemovesAReadOnlyModuleCache(t *testing.T) {
	_, root := newRunfiles(t)
	dir := runFolderBy(t, root, "coop-run-modules", goneSupervisorLabel(t, t.TempDir()), true, "daemon-a", 0)
	outside := t.TempDir()
	if err := os.Chmod(outside, 0500); err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(dir, cachePrivatePrefix+"go-mod-1", "example.com", "m@v1.0.0")
	nested := filepath.Join(module, "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(nested, "go.mod"), "module m")
	if err := os.Symlink(outside, filepath.Join(module, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{nested, module} {
		if err := os.Chmod(path, 0555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = os.Chmod(module, 0700), os.Chmod(nested, 0700) })
	if err := removeRunFolder(dir); err != nil || exists(dir) {
		t.Fatalf("removeRunFolder = %v, folder left: %t", err, exists(dir))
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0500 {
		t.Fatalf("cleanup followed a link out of the cache: %v %v", info, err)
	}
}

// A run folder names its owner before anything else is written there, so a run killed at any moment
// of its setup leaves a folder the sweep can attribute, and the owner is this process.
func TestARunFolderNamesItsOwnerFirst(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	spec := RunSpec{Repo: t.TempDir()}
	artifacts := defaultCompositionArtifactOps()
	cleanup, err := prepareCompositionArtifactParent(&artifacts, cfg, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	entries, err := os.ReadDir(artifacts.runDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != runOwnerFile {
		t.Fatalf("a new run folder holds %v (%v); want only its owner record", entries, err)
	}
	record, err := os.ReadFile(filepath.Join(artifacts.runDir, runOwnerFile))
	want := supervisorLabelValue(supervisorScope(spec), os.Getpid())
	if err != nil || want == "" || string(record) != want+"\n" {
		t.Fatalf("owner record = %q (%v), want %q", record, err, want+"\n")
	}
	info, err := os.Stat(artifacts.runDir)
	if err != nil {
		t.Fatal(err)
	}
	judge := runJudge{daemon: "daemon-a", host: localHost(), boot: time.Now().Add(-time.Hour)}
	if judge.runFolderUnused(artifacts.runDir, info.ModTime().Add(-72*time.Hour)) {
		t.Fatal("this live process's run folder was judged unused")
	}
}

// Doctor counts what killed runs left: run folders over a day old whose owner is gone or was never
// recorded. A live run's folder, another host's, a young one and Coop's other entries are not
// leftovers, and looking creates no runfiles root.
func TestLeftoverRunFoldersCountsWhatKilledRunsLeft(t *testing.T) {
	cfg, root := newRunfiles(t)
	workspace := t.TempDir()
	runFolderBy(t, root, "coop-run-gone", goneSupervisorLabel(t, workspace), true, "daemon-a", 48*time.Hour)
	runFolder(t, root, "coop-run-earlier", "daemon-b", 48*time.Hour)
	runFolderBy(t, root, "coop-run-live", liveSupervisorLabel(t, workspace), true, "daemon-a", 48*time.Hour)
	runFolderBy(t, root, "coop-run-elsewhere", supervisorLabelOn(otherHost, workspace, os.Getpid()), true, "daemon-a", 48*time.Hour)
	runFolderBy(t, root, "coop-run-young", goneSupervisorLabel(t, workspace), false, "", time.Hour)
	writeDirEntry(t, root, "coop-docker-client-1", 48*time.Hour)
	got, leftovers, err := LeftoverRunFolders(cfg, time.Now())
	want := []string{filepath.Join(root, "coop-run-earlier"), filepath.Join(root, "coop-run-gone")}
	if err != nil || got != root || !slices.Equal(leftovers, want) {
		t.Fatalf("leftovers = %q, %q, %v; want %q, %q", got, leftovers, err, root, want)
	}

	none := &config.Config{BoxHome: filepath.Join(t.TempDir(), "box-home")}
	if got, leftovers, err := LeftoverRunFolders(none, time.Now()); got != "" || leftovers != nil || err != nil {
		t.Fatalf("leftovers without a root = %q, %q, %v", got, leftovers, err)
	}
	if _, err := os.Stat(none.BoxHome); !os.IsNotExist(err) {
		t.Fatalf("looking for leftovers created state: %v", err)
	}
}

// A frozen runtime's listing fails when its daemon stops answering, or another daemon answers on
// its socket by the end (runtime.MountSourcesByLabel). A sweep without that daemon's word removes
// nothing at all, so the next launch tries again.
func TestReapRunfilesRefusesAListingFromAnUnprovenDaemon(t *testing.T) {
	cfg, root := newRunfiles(t)
	run := runFolder(t, root, "coop-run-orphan", "daemon-a", 3*time.Hour)
	client := writeDirEntry(t, root, "coop-docker-client-1", 3*time.Hour)

	lister := fakeMounts{daemon: "daemon-a", err: errors.New("Docker daemon identity changed; custody remains pending")}
	removed, _, err := ReapOrphanRunfiles(context.Background(), lister, cfg, time.Now())
	if !errors.Is(err, ErrMountsUnknown) || removed != 0 {
		t.Fatalf("reap = %d, %v; want ErrMountsUnknown and nothing removed", removed, err)
	}
	if !exists(run) || !exists(client) {
		t.Fatal("a sweep that could not prove its daemon removed something")
	}
}

// A runtime that cannot be asked what is mounted must stop the reaper, not
// empty the directory.
//
// This is the failure that would turn a cleanup into an outage: docker briefly
// unavailable, every path reads as unmounted, and every running box loses its
// configuration at once.
func TestReapRefusesToGuessWhenTheRuntimeIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	orphan := writeEntry(t, dir, "coop-audit-trees-orphan", 3*time.Hour)

	removed, err := ReapOrphanTempEntries(
		context.Background(),
		fakeMounts{err: errors.New("cannot connect to the docker daemon")},
		dir, time.Now(),
	)
	if !errors.Is(err, ErrMountsUnknown) {
		t.Fatalf("an unavailable runtime = %v, want ErrMountsUnknown, never an empty mount list", err)
	}
	if removed != 0 {
		t.Fatalf("removed %d entries while unable to check what is in use", removed)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Error("deleted a file without being able to confirm it was unused")
	}
}

func writeDirEntry(t *testing.T, dir, name string, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

// Coop's Docker and Compose client directories are coop entries too. A killed run leaves one
// behind every time (3,731 Docker client directories on one Mac), so the sweep of Coop's private
// runfiles root, where both now live, removes them under the same old-and-unmounted rule as
// everything else.
func TestReapRunfilesCoversCoopClientConfigs(t *testing.T) {
	cfg, root := newRunfiles(t)
	docker := writeDirEntry(t, root, "coop-docker-client-123", 3*time.Hour)
	compose := writeDirEntry(t, root, "coop-compose-client-456", 3*time.Hour)
	run := runFolder(t, root, "coop-run-789", "daemon-a", 3*time.Hour)
	starting := writeDirEntry(t, root, "coop-docker-client-012", time.Minute)
	notOurs := writeDirEntry(t, root, "someone-elses-dir", 3*time.Hour)

	build := writeDirEntry(t, root, "coop-docker-build-345", 25*time.Hour)
	building := writeDirEntry(t, root, "coop-docker-build-678", 3*time.Hour)

	removed, _, err := ReapOrphanRunfiles(context.Background(), fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}}, cfg, time.Now())
	if err != nil || removed != 4 {
		t.Fatalf("reap = %d, %v; want 4", removed, err)
	}
	for name, path := range map[string]string{"Docker client": docker, "Docker build": build, "Compose client": compose, "run": run} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the old %s directory survived: %v", name, err)
		}
	}
	for name, path := range map[string]string{"a client directory younger than an hour": starting, "a build that runs for hours": building, "another program's directory": notOurs} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

// A live run keeps handing Docker its client directory without mounting it, so in a temp directory
// other users can write, removing one would let any of them recreate it with a Docker config of
// their own. A temp directory sweep therefore never removes one, not even from a temp directory
// only this user can write; everything else is swept as before.
func TestReapTempLeavesDockerClientConfigs(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"private temp directory": 0o700, "shared temp directory": 0o1777} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			docker := writeDirEntry(t, dir, "coop-docker-client-123", 3*time.Hour)
			compose := writeDirEntry(t, dir, "coop-compose-client-456", 3*time.Hour)

			removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
			if err != nil || removed != 1 {
				t.Fatalf("reap = %d, %v; want 1", removed, err)
			}
			if _, err := os.Stat(compose); !os.IsNotExist(err) {
				t.Errorf("the old Compose client directory survived: %v", err)
			}
			if _, err := os.Stat(docker); err != nil {
				t.Errorf("a temp directory sweep removed a Docker client directory: %v", err)
			}
		})
	}
}

// A Compose command's snapshot, the service image pins and a toolchain build context are removed by
// deferred calls a killed coop never makes. The sweep takes the old ones and leaves a fresh one.
func TestReapTempRemovesKilledCommandInputs(t *testing.T) {
	dir := t.TempDir()
	var old []string
	for _, name := range []string{"coop-compose-1", "coop-service-images-2", "coop-toolchain-3",
		"coop-filtered-services-5", "coop-service-filesystem-6", "coop-controller-services-7",
		"coop-image-check-8", "coop-fs-build-9.log"} {
		old = append(old, writeDirEntry(t, dir, name, 3*time.Hour))
	}
	fresh := writeDirEntry(t, dir, "coop-compose-4", time.Minute)
	removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
	if err != nil || removed != len(old) {
		t.Fatalf("reap = %d, %v; want %d", removed, err, len(old))
	}
	for _, path := range old {
		if exists(path) {
			t.Errorf("%s survived", filepath.Base(path))
		}
	}
	if !exists(fresh) {
		t.Error("the sweep removed a running command's snapshot")
	}
}

// A base image build can take hours, and losing its context or its image ID file fails it. So the
// sweep keeps both for a day.
func TestReapTempKeepsARunningBuildsFiles(t *testing.T) {
	dir := t.TempDir()
	for _, prefix := range []string{"coop-build-id-", "coop-base-"} {
		killed := writeDirEntry(t, dir, prefix+"1", 25*time.Hour)
		building := writeDirEntry(t, dir, prefix+"2", 3*time.Hour)
		removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
		if err != nil || removed != 1 || exists(killed) || !exists(building) {
			t.Errorf("%s: reap = %d, %v (killed build's left: %v, running build's left: %v)", prefix, removed, err, exists(killed), exists(building))
		}
	}
}

// A commit draft's agent may write for longer than an hour, so its owner decides as well.
func TestReapTempJudgesACommitDraftByItsOwner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	live, err := NewCommitDraftDir()
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(live, when, when); err != nil {
		t.Fatal(err)
	}
	killed := runFolderBy(t, dir, "coop-commit-draft-2", goneSupervisorLabel(t, dir), false, "", 3*time.Hour)
	removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
	if err != nil || removed != 1 || exists(killed) || !exists(live) {
		t.Fatalf("reap = %d, %v (killed left: %v, live left: %v)", removed, err, exists(killed), exists(live))
	}
}

// A filtered launch writes its services' Compose document while it prepares and starts them from it
// much later, after an approval prompt nobody answered for an hour. So its owner decides: a live
// launch's stays, however old, and a killed one's goes.
func TestReapTempJudgesAFilteredStartsServiceFileByItsOwner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	live, _, err := writeFilteredServiceOverride(t.TempDir(), []byte("services: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(filepath.Dir(live), when, when); err != nil {
		t.Fatal(err)
	}
	killed := runFolderBy(t, dir, filteredServicesDirPrefix+"2", goneSupervisorLabel(t, dir), false, "", 3*time.Hour)
	if removed, err := ReapUnmountedTempKinds(dir, time.Now()); err != nil || removed != 1 || exists(killed) || !exists(live) {
		t.Fatalf("sweep that lists no mounts = %d, %v (killed left: %v, live left: %v)", removed, err, exists(killed), exists(live))
	}
	killed = runFolderBy(t, dir, filteredServicesDirPrefix+"3", goneSupervisorLabel(t, dir), false, "", 3*time.Hour)
	removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
	if err != nil || removed != 1 || exists(killed) || !exists(live) {
		t.Fatalf("reap = %d, %v (killed left: %v, live left: %v)", removed, err, exists(killed), exists(live))
	}
}

// A network setup can wait for hours, on image builds or another setup, before its box mounts the
// folder it made. So its owner decides: a live setup's stays, however old, and a killed one's goes.
func TestReapTempJudgesANetworkSetupFolderByItsOwner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	live, project, err := newNetworkSetupDir()
	if err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(project); err != nil || len(left) != 0 {
		t.Fatalf("the smoke box's project is not empty: %v %v", left, err)
	}
	when := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(live, when, when); err != nil {
		t.Fatal(err)
	}
	killed := runFolderBy(t, dir, networkSetupDirPrefix+"2", goneSupervisorLabel(t, dir), false, "", 3*time.Hour)
	removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now())
	if err != nil || removed != 1 || exists(killed) || !exists(live) {
		t.Fatalf("reap = %d, %v (killed left: %v, live left: %v)", removed, err, exists(killed), exists(live))
	}
}

// A run folder in the temp directory does not say which daemon its box ran on, so no listing can
// prove it unused and the sweep leaves it; what no box mounts, such as an audit's tree snapshot, it
// still removes.
func TestReapTempKeepsRunFolders(t *testing.T) {
	dir := t.TempDir()
	run := writeDirEntry(t, dir, "coop-run-1", 72*time.Hour)
	audit := writeDirEntry(t, dir, "coop-audit-trees-1", 72*time.Hour)

	removed, err := ReapOrphanTempEntries(context.Background(), fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{}}, dir, time.Now())
	if err != nil || removed != 1 || exists(audit) {
		t.Fatalf("reap = %d, %v (audit snapshot left: %v); want only the audit snapshot removed", removed, err, exists(audit))
	}
	if !exists(run) {
		t.Errorf("the temp sweep removed the run folder %s", filepath.Base(run))
	}
}

// The sweep removes in-use Docker client folders only because no other user can recreate one in
// Coop's own runfiles. A runfiles that is a link, or that someone else owns, is not that folder, so
// the sweep refuses it and removes nothing there.
func TestReapRunfilesRefusesALinkedOrForeignRoot(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, runfiles, target string){
		"link": func(t *testing.T, runfiles, target string) {
			if err := os.Symlink(target, runfiles); err != nil {
				t.Fatal(err)
			}
		},
		"someone else's": func(t *testing.T, runfiles, target string) {
			if os.Geteuid() != 0 {
				t.Skip("giving the folder another owner needs root")
			}
			if err := os.Rename(target, runfiles); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(runfiles, 65534, 65534); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{BoxHome: t.TempDir()}
			runfiles := filepath.Join(cfg.BoxHome, "runfiles")
			target := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			writeDirEntry(t, target, "coop-docker-client-123", 3*time.Hour)
			setup(t, runfiles, target)

			removed, _, err := ReapOrphanRunfiles(context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, cfg, time.Now())
			if err == nil || removed != 0 {
				t.Fatalf("reap of a %s runfiles = %d, %v; want a refusal", name, removed, err)
			}
			if _, err := os.Stat(filepath.Join(runfiles, "coop-docker-client-123")); err != nil {
				t.Fatalf("the refused sweep removed a Docker client folder: %v", err)
			}
		})
	}
}

// A host that never staged a run has no runfiles root. Looking for one creates nothing and asks
// the runtime nothing, so an unavailable runtime is no error there.
func TestReapRunfilesWithoutARootDoesNothing(t *testing.T) {
	cfg := &config.Config{BoxHome: filepath.Join(t.TempDir(), "box-home")}
	removed, _, err := ReapOrphanRunfiles(context.Background(), fakeMounts{err: errors.New("cannot connect to the docker daemon")}, cfg, time.Now())
	if err != nil || removed != 0 {
		t.Fatalf("reap without a root = %d, %v; want 0, nil", removed, err)
	}
	if _, err := os.Stat(cfg.BoxHome); !os.IsNotExist(err) {
		t.Fatalf("looking for the runfiles root created state: %v", err)
	}
}

// Only coop's own temp entries are candidates. The temp directory is shared.
func TestReapTouchesOnlyCoopEntries(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"important-user-data", "go-build123", ".hidden", "coopish-but-not-ours",
	} {
		writeEntry(t, dir, name, 72*time.Hour)
	}
	removed, err := ReapOrphanTempEntries(
		context.Background(), fakeMounts{sources: map[string]runtime.MountHolder{}}, dir, time.Now(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed %d entries that were not coop's", removed)
	}
}

// A launch names its daemon inside its run folder from the daemon probe it already makes, and again
// just before the box starts: the CLI starts the box on whichever daemon the current Docker context
// selects by then, and the record is all a later sweep can go on. After a `docker context use`
// while services or brokers start, the folder names the daemon the box started on; when no daemon
// can be named then, the record stays and names none, so the sweep keeps the folder rather than
// read it as a run that never started a container.
func TestRunRecordsTheDaemonItsBoxStartsOn(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) (*config.Config, RunSpec){
		"ordinary": func(t *testing.T) (*config.Config, RunSpec) {
			return &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"},
				RunSpec{Image: "i", Repo: t.TempDir(), Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true}
		},
	} {
		for _, tc := range []struct{ name, atStart, want string }{
			{name: "the same daemon", atStart: "echo daemon-a", want: "daemon-a\n"},
			{name: "another daemon after a context switch", atStart: "echo daemon-b", want: "daemon-b\n"},
			{name: "no daemon answers", atStart: "echo 'failed to connect to the docker API' >&2; exit 1", want: "named none\n"},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				cfg, spec := setup(t)
				dir := t.TempDir()
				probed, recorded := filepath.Join(dir, "probed"), filepath.Join(dir, "recorded-daemon")
				// Named docker: only the Docker kind is probed. The launch's probe answers daemon-a, the
				// one at the box's start answers per case, and the box reports its run folder's record.
				shim := filepath.Join(t.TempDir(), "docker")
				script := "#!/bin/sh\ncase \"$1\" in\n" +
					"info) case \"$2 $3\" in '--format {{.ID}}'|'--format {{.ID}} {{.NCPU}} {{.MemTotal}}') ;; *) exit 0 ;; esac\n" +
					"\tif [ -e " + strconv.Quote(probed) + " ]; then " + tc.atStart + "; else : > " + strconv.Quote(probed) + "; echo daemon-a; fi ;;\n" +
					"run) for f in " + strconv.Quote(filepath.Join(cfg.ConfigDir, "runfiles")) + "/coop-run-*/" + runDaemonFile + "; do\n" +
					"\tif [ ! -e \"$f\" ]; then echo no record; elif [ -s \"$f\" ]; then cat \"$f\"; else echo named none; fi\n" +
					"\tdone >> " + strconv.Quote(recorded) + " ;;\n" +
					"esac\nexit 0\n"
				if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				if code, err := Run(cfg, runtime.Runtime{Name: shim}, spec); code != 0 || err != nil {
					t.Fatalf("Run = %d, %v; want 0, nil", code, err)
				}
				if got, err := os.ReadFile(recorded); err != nil || string(got) != tc.want {
					t.Fatalf("the box started with its run folder naming %q (%v), want %q", got, err, tc.want)
				}
			})
		}
	}
}

// A run with native credentials starts its box through the daemon its credential owner is bound
// to, not through whatever the plain CLI would reach, so that is the daemon its run folder must
// name, at the box's start too. Here the plain probe answers with a different ID than the bound
// daemon reports.
func TestANativeRunRecordsTheDaemonItsOwnerIsBoundTo(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) (*config.Config, RunSpec){
		"ordinary": func(t *testing.T) (*config.Config, RunSpec) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
			if err := os.WriteFile(cfg.EnvFile(), []byte("ANTHROPIC_API_KEY=inert-environment-secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			claude, _ := agents.Get("claude")
			return cfg, RunSpec{Image: "i", Repo: t.TempDir(), Cmd: claude.Interactive(cfg), Agent: "claude",
				AgentCommand: true, Homes: true, Batch: true, Quiet: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, spec := setup(t)
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			fixture := nativedocker.NewWithCapacity(t, calls, filepath.Join(dir, "box-env"), runtime.Machine{Memory: 1 << 30})
			recorded := filepath.Join(dir, "recorded-daemon")
			// The fixture's plain `info --format` answers linux/amd64; its bound daemon is fixture-daemon.
			shim := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\nprev=\nfor arg in \"$@\"; do\n" +
				"\t[ \"$prev\" = --env-file ] && cat \"$(dirname \"$arg\")/" + runDaemonFile + "\" >> " + strconv.Quote(recorded) + "\n" +
				"\tprev=$arg\ndone\nexec " + strconv.Quote(fixture.Name) + " \"$@\"\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if code, err := Run(cfg, runtime.Runtime{Name: shim}, spec); code != 0 || err != nil {
				t.Fatalf("native Run = %d, %v; want 0, nil", code, err)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			var workload string
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.Contains(line, "--network container:") {
					workload = line
				}
			}
			if !strings.Contains(workload, "--shm-size 804257792 ") || !strings.Contains(workload, "--tmpfs "+gateTmpfsOption(1<<20)+" ") {
				t.Fatal("native workload did not use the bound daemon's memory")
			}
			if got, err := os.ReadFile(recorded); err != nil || string(got) != "fixture-daemon\n" {
				t.Fatalf("the native box started with its run folder naming %q (%v), want the bound fixture-daemon", got, err)
			}
		})
	}
}

func TestReapRunfilesRescuesInterruptedPersonalEdits(t *testing.T) {
	cfg, root := newRunfiles(t)
	run := runFolder(t, root, "coop-run-personal", "daemon-a", 3*time.Hour)
	leaf := "coop-roles-codex-draft-123"
	draft := filepath.Join(run, leaf)
	if err := os.Mkdir(draft, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(draft, "work"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(run, then, then); err != nil {
		t.Fatal(err)
	}
	m := fakeMounts{daemon: "daemon-a", sources: map[string]runtime.MountHolder{draft: {}}}
	if n, _, err := ReapOrphanRunfiles(t.Context(), m, cfg, time.Now()); err != nil || n != 0 || !exists(draft) {
		t.Fatalf("live copy moved: %d %v", n, err)
	}
	m.sources = nil
	if n, _, err := ReapOrphanRunfiles(t.Context(), m, cfg, time.Now()); err != nil || n != 1 || exists(run) {
		t.Fatalf("run cleanup: %d %v", n, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "personal-recovery-"+leaf, "draft", "work")); err != nil || string(data) != "draft" {
		t.Fatalf("lost personal copy %q: %v", data, err)
	}
}

// A plain Docker run with mount protection has neither a bound kernel
// controller nor a native namespace owner to size its private mounts.
func TestMountLaunchUsesDaemonCapacity(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "docker")
	args := filepath.Join(dir, "options")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	script := `#!/bin/sh
cd ` + strconv.Quote(dir) + ` || exit 1
case "$1" in
  info)
    if test -e probed; then
      machine='small 1 1073741824'
    else
      machine='large 12 17179869184'
      touch probed
    fi
    case "$3" in
      '{{.ID}} {{.NCPU}} {{.MemTotal}}') echo "$machine" ;;
      '{{.ID}}') echo "${machine%% *}" ;;
    esac ;;
  run)
    cat ` + strconv.Quote(filepath.Join(cfg.ConfigDir, "runfiles")) + `/coop-run-*/` + runDaemonFile + ` > recorded || exit 1
    echo "$*" > options ;;
esac
exit 0
`
	if err := os.WriteFile(shim, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Image: "i", Repo: t.TempDir(), Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true}
	if code, err := Run(cfg, runtime.Runtime{Name: shim}, spec); code != 0 || err != nil {
		t.Fatalf("mount box exit %d, %v", code, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "recorded")); err != nil || string(got) != "small\n" {
		t.Fatalf("daemon at launch = %q, %v", got, err)
	}
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "--shm-size 804257792 ") || !strings.Contains(string(got), "--tmpfs "+gateTmpfsOption(1<<20)+" ") {
		t.Fatal("mount box did not use the 1 GiB daemon's memory")
	}
}
