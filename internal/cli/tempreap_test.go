package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	containerruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// The sweep runs once a day, not once a command.
//
// The leak accumulates over days. Asking the container runtime what is mounted
// on every invocation would put an inspect round trip on a hot path to solve a
// slow problem, and would multiply across parallel coops.
func TestTempReapIsDailyNotPerCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "temp-reap")
	now := time.Now()

	if !tempReapDue(path, now) {
		t.Fatal("a machine that has never swept was not due")
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if tempReapDue(path, now) {
		t.Error("due again right after a finished sweep")
	}
	if tempReapDue(path, now.Add(23*time.Hour)) {
		t.Error("swept again within the day")
	}
	if !tempReapDue(path, now.Add(25*time.Hour)) {
		t.Error("did not become due after a day")
	}
}

// A short command must leave the day's sweep due.
//
// The sweep runs in the background and dies with its process. When the first command of the day
// stamped the day before sweeping, a quick `coop tasks ls` used the day up and exited mid-sweep,
// and every orphan waited another 24 hours.
func TestShortCommandLeavesTheDailySweepDue(t *testing.T) {
	useEmptyMainConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// The stamp is a per-machine record in the state folder (config.LocalHome); without a state
	// folder of its own the test would look where no stamp can ever land.
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("COOP_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("COOP_NO_UPDATE_CHECK", "1")
	// Everything the command could touch is this test's own, down to a runtime that does not exist.
	t.Setenv("COOP_RUNTIME", filepath.Join(t.TempDir(), "missing-runtime"))

	captureStdout(t, func() {
		if code := Main([]string{"credentials"}); code != 0 {
			t.Errorf("coop credentials exit = %d, want 0", code)
		}
	})
	if _, err := os.Stat(filepath.Join(state, "coop", "temp-reap")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a short command marked the day's sweep done (stat err %v); it cannot finish one", err)
	}
}

// tempSweepFixture is a host for one sweep: a private temp directory holding an old, unmounted
// coop entry, a Coop home with no stamp, and a container runtime that lists no boxes and records
// its calls. With block set, its `ps` waits for the release file, so a test can look at the stamp
// while the sweep is still running.
type tempSweepFixture struct {
	app                   *app
	orphan, stamp, events string
	started, release      string
}

func newTempSweepFixture(t *testing.T, block bool) tempSweepFixture {
	t.Helper()
	tmp, dir := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	f := tempSweepFixture{
		orphan: filepath.Join(tmp, "coop-audit-trees-orphan"), events: filepath.Join(dir, "events"),
		started: filepath.Join(dir, "started"), release: filepath.Join(dir, "release"),
	}
	if err := os.WriteFile(f.orphan, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(f.orphan, old, old); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "runtime")
	if err := os.WriteFile(cli, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$COOP_TEST_EVENTS"
if [ "$1" = ps ] && [ -n "$COOP_TEST_SWEEP_RELEASE" ]; then
	: > "$COOP_TEST_SWEEP_STARTED"
	while [ ! -e "$COOP_TEST_SWEEP_RELEASE" ]; do sleep 0.01; done
fi
exit 0
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_EVENTS", f.events)
	t.Setenv("COOP_TEST_SWEEP_STARTED", f.started)
	if block {
		t.Setenv("COOP_TEST_SWEEP_RELEASE", f.release)
	} else {
		t.Setenv("COOP_TEST_SWEEP_RELEASE", "")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // a loop start also settles filtered runs: never the host's records
	f.app = &app{cfg: &config.Config{BoxHome: t.TempDir()}, rt: containerruntime.Runtime{Name: cli}, rtSet: true, tempReapPending: true}
	f.stamp = tempReapPath(f.app.cfg)
	return f
}

// oldDir makes dir, and any missing parent, owner-only and three hours old: an orphan to a sweep.
func oldDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

// canceledLaunch runs a launch that box.Run refuses before any host work, so the sweep it may
// start is all that happens.
func canceledLaunch(t *testing.T, a *app) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.runBox(box.RunSpec{Ctx: ctx}); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("canceled launch = %v, want it refused", err)
	}
}

// The day is stamped when the sweep finishes, not when it starts.
//
// The sweep dies with its process. Stamped at its start, a sweep cut short — a launch that failed
// at once, a coop stopped mid-sweep — still used up the day, and its orphans waited another 24
// hours. Coops started while it runs may sweep as well: that only repeats work, because every pass
// asks the runtime what is mounted first.
func TestTempReapStampsTheDayOnlyOnceItFinishes(t *testing.T) {
	f := newTempSweepFixture(t, true)
	canceledLaunch(t, f.app)

	wait.ForFile(t, f.started)
	if pathExists(f.stamp) {
		t.Fatal("the day was stamped while its sweep was still running; a coop exiting now would lose it")
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wait.ForFile(t, f.stamp)
	if pathExists(f.orphan) {
		t.Error("the finished sweep left an old, unmounted coop entry behind")
	}
	if tempReapDue(f.stamp, time.Now()) {
		t.Error("a finished sweep did not count for the day")
	}

	// One sweep per process, however many boxes it launches.
	swept, err := os.ReadFile(f.events)
	if err != nil {
		t.Fatal(err)
	}
	canceledLaunch(t, f.app)
	if calls, err := os.ReadFile(f.events); err != nil || strings.Count(string(calls), "ps ") != strings.Count(string(swept), "ps ") {
		t.Fatalf("runtime listings = %q (%v), want the one sweep's %q", calls, err, swept)
	}
}

// A pass that could not ask the runtime what is mounted removed nothing, so it must not use up the
// day: the next launch tries again, at no cost to that launch, since the pass runs in the
// background. A pass that did ask counts even when part of it failed, such as a root it could not
// read, because that would fail again within the day.
func TestTempReapRetriesAPassThatCouldNotListMounts(t *testing.T) {
	tmp, dir := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// A runfiles root the pass cannot use: a file stands where the folder belongs.
	cfg := &config.Config{BoxHome: dir}
	if err := os.WriteFile(filepath.Join(dir, "runfiles"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(tmp, "coop-audit-trees-orphan")
	if err := os.WriteFile(orphan, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	fake := func(name, script string) containerruntime.Runtime {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return containerruntime.Runtime{Name: path}
	}
	stamp := tempReapPath(cfg)

	reapTemp(fake("broken", "#!/bin/sh\necho 'daemon unavailable' >&2\nexit 1\n"), cfg, stamp)
	if pathExists(stamp) {
		t.Fatal("a pass that could not list mounts used up the day")
	}
	if !pathExists(orphan) {
		t.Fatal("a pass removed an entry without knowing what is mounted")
	}

	// The pass also drops git views whose repository is gone.
	views := t.TempDir()
	t.Setenv(forkspace.GitViewRootEnv, views)
	view := filepath.Join(views, "0123456789abcdef")
	if err := os.Mkdir(view, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone-repo", "objects"), filepath.Join(view, "objects")); err != nil {
		t.Fatal(err)
	}
	reapTemp(fake("working", "#!/bin/sh\nexit 0\n"), cfg, stamp)
	if !pathExists(stamp) {
		t.Fatal("a pass that listed mounts did not count for the day")
	}
	if pathExists(orphan) {
		t.Error("the retried pass left the old, unmounted entry behind")
	}
	if pathExists(view) {
		t.Error("the pass left the view of a repository that is gone")
	}
}

// Apple's container tool cannot list mounts. Its pass still clears what a killed command left in the
// temp folder, except a folder a box may mount, and what co:op kept for repositories that are gone. It
// runs once a day too, but never uses up the day of Docker's fuller pass.
func TestTempReapClearsTheTempFolderOnAppleContainer(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := &config.Config{BoxHome: t.TempDir()}
	handoff, draft := oldDir(t, filepath.Join(tmp, "coop-acp-resume-1")), oldDir(t, filepath.Join(tmp, "coop-commit-draft-1"))
	recent := filepath.Join(tmp, "coop-acp-resume-2")
	if err := os.Mkdir(recent, 0o700); err != nil {
		t.Fatal(err)
	}
	container := filepath.Join(t.TempDir(), "container")
	if err := os.WriteFile(container, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	inputs := strings.Repeat("a", 64)
	if err := store.ApproveProjectBuild("apple-stock-coop-box:earlier", inputs, "sha256:"+inputs); err != nil {
		t.Fatal(err)
	}
	records, err := filepath.Glob(filepath.Join(root, "projectbuild-*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("build records = %q, %v, want one", records, err)
	}
	expired := time.Now().Add(-networkstate.ExecutionRetention - time.Hour)
	if err := os.Chtimes(records[0], expired, expired); err != nil {
		t.Fatal(err)
	}
	views := t.TempDir()
	t.Setenv(forkspace.GitViewRootEnv, views)
	view := filepath.Join(views, "0123456789abcdef")
	if err := os.Mkdir(view, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "gone-repo", "objects"), filepath.Join(view, "objects")); err != nil {
		t.Fatal(err)
	}
	launch := func() bool {
		return (&app{cfg: cfg, rt: containerruntime.Runtime{Name: container}, rtSet: true, tempReapPending: true}).startTempReap()
	}
	if !launch() {
		t.Fatal("the first launch started no pass")
	}
	wait.ForFile(t, appleReapPath(cfg))
	if pathExists(view) {
		t.Error("the pass left the view of a repository that is gone")
	}
	if pathExists(records[0]) {
		t.Error("the pass kept the record of an earlier Apple image")
	}
	if pathExists(handoff) {
		t.Error("the pass left an old editor handoff behind")
	}
	if !pathExists(draft) || !pathExists(recent) {
		t.Errorf("the pass removed a folder a box may mount (%v) or a recent handoff (%v)", !pathExists(draft), !pathExists(recent))
	}
	if pathExists(tempReapPath(cfg)) {
		t.Error("a pass that could not list mounts used up the day of one that can")
	}
	later := oldDir(t, filepath.Join(tmp, "coop-acp-resume-3"))
	if launch() {
		t.Error("a second launch on the same day started another pass")
	}
	yesterday := time.Now().Add(-tempReapInterval)
	if err := os.Chtimes(appleReapPath(cfg), yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	if !launch() {
		t.Fatal("a launch on the next day started no pass")
	}
	wait.For(t, "the next day's pass", func() bool { return !pathExists(later) })
	wait.For(t, "the next day's stamp", func() bool { return !tempReapDue(appleReapPath(cfg), time.Now()) })
}

// No workspace's own recovery can reach a filesystem helper whose workspace is gone, such as the one
// a timed-out host setup check leaves on its scratch folder, so the daily pass asks for those: it
// names no workspace. A pass that could not ask the runtime what is mounted stops before that, and
// the next launch tries again.
func TestTempReapRecoversFilesystemHelpersOfGoneWorkspaces(t *testing.T) {
	var asked []string
	saved := recoverFilesystemAdmissions
	recoverFilesystemAdmissions = func(_ context.Context, _ containerruntime.Runtime, workspace string) (int, error) {
		asked = append(asked, workspace)
		return 0, errors.New("this pass waits a day like any other that failed part of its work")
	}
	t.Cleanup(func() { recoverFilesystemAdmissions = saved })
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	cfg := &config.Config{BoxHome: dir}
	fake := func(name, script string) containerruntime.Runtime {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return containerruntime.Runtime{Name: path}
	}
	stamp := tempReapPath(cfg)
	reapTemp(fake("broken", "#!/bin/sh\nexit 1\n"), cfg, stamp)
	if len(asked) != 0 {
		t.Fatalf("a pass that could not list mounts asked recovery for %q", asked)
	}
	reapTemp(fake("working", "#!/bin/sh\nexit 0\n"), cfg, stamp)
	if len(asked) != 1 || asked[0] != "" {
		t.Fatalf("the pass asked recovery for %q, want one request naming no workspace", asked)
	}
	if !pathExists(stamp) {
		t.Fatal("a filesystem recovery that failed kept the pass from counting for the day")
	}
}

// A pass pins the daemon the current Docker context selects, lists it alone, and removes a killed
// run's folder only when the run recorded that daemon. After `docker context use other` the boxes
// still running on the first daemon are missing from the listing, so their folders stay, as does
// one that names no daemon. A runtime the pass cannot pin, such as one reached over TCP, names no
// daemon: every run folder stays, and the rest is still cleared.
func TestTempReapRemovesOnlyTheListedDaemonsRunFolders(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pinned bool
	}{{"pinned", true}, {"cannot be pinned", false}} {
		pinned := tc.pinned
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv(forkspace.GitViewRootEnv, t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("DOCKER_CONTEXT", "")
			endpoint := "tcp://127.0.0.1:2375"
			if pinned {
				endpoint = dockersock.Serve(t, func() (dockersock.Info, error) {
					return dockersock.Info{ID: "daemon-a", OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "fixture", SecurityOptions: []string{}}, nil
				})
			}
			t.Setenv("DOCKER_HOST", endpoint)
			cfg := &config.Config{BoxHome: t.TempDir()}
			run := func(name, daemon string) string {
				dir := filepath.Join(cfg.BoxHome, "runfiles", name)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if daemon != "" {
					if err := os.WriteFile(filepath.Join(dir, "daemon"), []byte(daemon+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return oldDir(t, dir)
			}
			here, elsewhere, unknown := run("coop-run-here", "daemon-a"), run("coop-run-elsewhere", "daemon-b"), run("coop-run-unknown", "")
			client := oldDir(t, filepath.Join(cfg.BoxHome, "runfiles", "coop-docker-client-killed"))
			// Named docker, so the pass pins it. It lists no boxes at all, and records how it was asked.
			calls := filepath.Join(t.TempDir(), "calls")
			docker := filepath.Join(t.TempDir(), "docker")
			if err := os.WriteFile(docker, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+strconv.Quote(calls)+"\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			stamp := tempReapPath(cfg)

			reapTemp(containerruntime.Runtime{Name: docker}, cfg, stamp)
			if !pathExists(stamp) || pathExists(client) {
				t.Fatalf("the pass did not finish (stamped: %v, client folder left: %v)", pathExists(stamp), pathExists(client))
			}
			if pathExists(here) == pinned {
				t.Errorf("an old, unmounted run folder of the daemon that answered was removed: %v, want %v", !pathExists(here), pinned)
			}
			if !pathExists(elsewhere) || !pathExists(unknown) {
				t.Errorf("the pass removed a run folder it had no proof for (another daemon's: %v, no daemon's: %v)", !pathExists(elsewhere), !pathExists(unknown))
			}
			listings, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			// The mount listings the run folders are judged by. The pass's later steps (orphaned
			// services, gone checkouts, images) ask the ambient daemon, as the launch sweeps do.
			mountListings := 0
			for _, line := range strings.Split(strings.TrimSpace(string(listings)), "\n") {
				call := line
				if _, after, ok := strings.Cut(line, "--host "+endpoint+" "); ok {
					call = after
				}
				if !strings.HasPrefix(call, "ps -q -a --filter label=") && !strings.HasPrefix(call, "inspect --format") {
					continue
				}
				mountListings++
				if pinned != strings.Contains(line, "--host "+endpoint+" ") {
					t.Errorf("listing %q went to the pinned daemon: %v, want %v", line, !pinned, pinned)
				}
			}
			if mountListings == 0 {
				t.Errorf("the pass listed no mounts:\n%s", listings)
			}
		})
	}
}

// Doctor names the run folders killed runs left, so the daily pass records why it kept each one and
// doctor shows it: the box that still mounts it, with the command that removes that box, or the error
// that stopped its removal. Once a later pass removes the folder, its reason goes with it.
func TestTempReapRecordsWhyItKeptALeftoverRunFolder(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(forkspace.GitViewRootEnv, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.Serve(t, func() (dockersock.Info, error) {
		return dockersock.Info{ID: "daemon-a", OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "fixture", SecurityOptions: []string{}}, nil
	}))
	cfg := &config.Config{BoxHome: t.TempDir()}
	if err := os.Mkdir(filepath.Join(cfg.BoxHome, "runfiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(filepath.Join(cfg.BoxHome, "runfiles"))
	if err != nil {
		t.Fatal(err)
	}
	// Folders of runs that recorded their box's daemon, two days old: what doctor reports.
	leftover := func(name string, setup func(dir string)) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "daemon"), []byte("daemon-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		setup(dir)
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	mounted := leftover("coop-run-mounted", func(string) {})
	// A folder whose entries cannot be unlinked, so its removal fails before it changes anything.
	stuck := leftover("coop-run-stuck", func(dir string) {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	// One box, which mounts a file in the first folder while COOP_TEST_BOX is set.
	docker := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\n[ -n \"$COOP_TEST_BOX\" ] || exit 0\ncase \"$*\" in\n" +
		"*'ps -q'*) echo box1 ;;\n" +
		"*inspect*) printf '%s\\n' '{\"Name\":\"/coop-box-1\",\"WorkingDir\":\"/work/old-project\",\"Mounts\":[{\"Source\":\"" + mounted + "/env\"}]}' ;;\n" +
		"esac\n"
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := containerruntime.Runtime{Name: docker}
	stamp := tempReapPath(cfg)
	doctor := func() string {
		return captureStderr(t, func() {
			report := &doctorReport{}
			root, leftovers, err := box.LeftoverRunFolders(cfg, time.Now())
			reportLeftoverRunFolders(report, "docker", root, leftovers, readKeptRunFolders(cfg), err)
			report.print()
		})
	}

	t.Setenv("COOP_TEST_BOX", "1")
	reapTemp(rt, cfg, stamp)
	if !pathExists(mounted) || !pathExists(stuck) {
		t.Fatalf("the pass removed a mounted (%v) or unremovable (%v) folder", !pathExists(mounted), !pathExists(stuck))
	}
	out := doctor()
	for _, want := range []string{
		"Box coop-box-1 in /work/old-project still uses 1 leftover run folder\n    " + mounted + "\n",
		"docker rm -f coop-box-1",
		"co:op's daily cleanup could not remove 1 leftover run folder\n    " + stuck + "\n",
		"permission denied",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "was left behind") {
		t.Errorf("doctor reported a folder the pass explained as one it has yet to judge:\n%s", out)
	}

	// The box is gone and the folder can be removed: the next pass removes both, and their reasons.
	t.Setenv("COOP_TEST_BOX", "")
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	reapTemp(rt, cfg, stamp)
	if pathExists(mounted) || pathExists(stuck) {
		t.Fatalf("a later pass left the folders (mounted: %v, stuck: %v)", pathExists(mounted), pathExists(stuck))
	}
	if kept := readKeptRunFolders(cfg); len(kept) != 0 {
		t.Errorf("the pass that removed the folders still records reasons for them: %v", kept)
	}
}

// A host that never staged a run has no runfiles root, and housekeeping must not make one: pinning a
// daemon keeps a Docker client folder in that root while it lists, so the pass pins only when the
// root already exists.
func TestTempReapMakesNoRunfilesRoot(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(forkspace.GitViewRootEnv, t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	// A daemon the pass could pin. Serve also gives the test a config root of its own, where a pin
	// would make the runfiles root.
	t.Setenv("DOCKER_HOST", dockersock.Serve(t, func() (dockersock.Info, error) {
		return dockersock.Info{ID: "daemon-a", OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "fixture", SecurityOptions: []string{}}, nil
	}))
	// Named docker, so the pass could pin it; it lists no boxes.
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	home, err := config.RootDir() // as Load sets BoxHome: the home a pin's client folder goes under
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BoxHome: home}
	stamp := tempReapPath(cfg)

	reapTemp(containerruntime.Runtime{Name: docker}, cfg, stamp)
	if !pathExists(stamp) {
		t.Fatal("the pass did not finish")
	}
	if root := filepath.Join(cfg.BoxHome, "runfiles"); pathExists(root) {
		t.Errorf("housekeeping made the runfiles root %s on a host that never staged a run", root)
	}
}

// Both kinds of trigger start the sweep: a launch through runBox, and the orphan-box sweep a loop
// or fork start runs before its boxes, which launch inside the loop engine. Only Main's process
// sweeps, so an app built for one operation never does.
//
// The sweep clears a killed run's Docker client folder from Coop's private runfiles, and never one
// in the temp directory: in a shared /tmp another user could recreate a live one with a Docker
// config of their own.
func TestTempReapStartsWithABox(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *app){
		"direct launch": canceledLaunch,
		"loop start":    func(t *testing.T, a *app) { a.collectOrphanBoxes(t.TempDir()) },
	} {
		t.Run(name, func(t *testing.T) {
			stubRecoverNetworkRuns(t, nil, nil)
			f := newTempSweepFixture(t, false)
			killed := oldDir(t, filepath.Join(f.app.cfg.BoxHome, "runfiles", "coop-docker-client-killed"))
			earlier := oldDir(t, filepath.Join(filepath.Dir(f.orphan), "coop-docker-client-earlier"))
			start(t, f.app)
			wait.ForFile(t, f.stamp)
			if pathExists(f.orphan) {
				t.Error("the sweep left an old, unmounted coop entry behind")
			}
			if pathExists(killed) {
				t.Error("the sweep left a killed run's Docker client folder in the runfiles")
			}
			if !pathExists(earlier) {
				t.Error("the sweep removed a Docker client folder from the temp directory")
			}
		})
	}

	f := newTempSweepFixture(t, false)
	f.app.tempReapPending = false
	canceledLaunch(t, f.app)
	if pathExists(f.stamp) || !pathExists(f.orphan) {
		t.Fatal("an app built outside Main swept the host's temp entries")
	}
}

// The sweep runs in the background while the launch goes on changing its configuration (a loop's
// applyTarget sets the active account, model and effort), so the sweep reads a copy taken before it
// starts. Under -race, a copy taken inside the goroutine is reported here.
func TestTempReapReadsItsOwnCopyOfTheConfiguration(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	runtimePath := filepath.Join(dir, "docker")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BoxHome: filepath.Join(dir, "home"), LocalDir: filepath.Join(dir, "local")}
	a := &app{cfg: cfg, rt: containerruntime.Runtime{Name: runtimePath}, rtSet: true, tempReapPending: true}
	stamp := tempReapPath(cfg)
	if !a.startTempReap() {
		t.Fatal("the sweep did not start")
	}
	changes := 0
	wait.For(t, "the background sweep to stamp its pass", func() bool {
		changes++
		cfg.SetActiveProfile("claude", "account-"+strconv.Itoa(changes))
		return pathExists(stamp)
	})
}

// Doctor names a removed project's data volumes with the exact command that removes them, says
// nothing when there are none, and says when it could not look.
func TestDoctorListsTheDataVolumesOfRemovedProjects(t *testing.T) {
	render := func(gone []box.GoneCheckoutVolumes, err error) string {
		return captureStderr(t, func() {
			report := &doctorReport{}
			reportGoneCheckoutVolumes(report, "docker", gone, err)
			report.print()
		})
	}
	out := render([]box.GoneCheckoutVolumes{{Checkout: "/src/old", Volumes: []string{"coop-old-1234abcd_pgdata", "coop-old-1234abcd_redis"}}}, nil)
	for _, want := range []string{
		"/src/old has been missing for 30 days",
		"coop-old-1234abcd_pgdata\n",
		"docker volume rm coop-old-1234abcd_pgdata coop-old-1234abcd_redis",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	if out := render(nil, nil); strings.Contains(out, "removed projects") {
		t.Errorf("doctor reports with nothing to report:\n%s", out)
	}
	if out := render(nil, errors.New("daemon down")); !strings.Contains(out, "Could not check for data volumes of removed projects") {
		t.Errorf("doctor hides a failed check:\n%s", out)
	}
}

type nothingMounted struct{}

func (nothingMounted) ComposeBinding() (endpoint, daemonID string) { return "", "" }
func (nothingMounted) MountSourcesByLabel(context.Context, string, string) (map[string]containerruntime.MountHolder, error) {
	return nil, nil
}

// An editor session hands its state to the process that replaces it in a file, which stays when that
// process never starts. It holds the session, so the sweep takes it once it is old.
func TestTempReapRemovesAnAbandonedSessionHandoff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	path, err := acpctl.WriteResumeState(acpctl.ResumeState{})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := box.ReapOrphanTempEntries(t.Context(), nothingMounted{}, dir, time.Now()); err != nil || n != 0 {
		t.Fatalf("a fresh handoff: reap = %d, %v", n, err)
	}
	if n, err := box.ReapOrphanTempEntries(t.Context(), nothingMounted{}, dir, time.Now().Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("an old handoff: reap = %d, %v, want it removed", n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the handoff survived: %v", err)
	}
}
