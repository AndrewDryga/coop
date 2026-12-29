package box

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

func appleCleanupFixture(t *testing.T, script string) runtime.Runtime {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "container")
	const status = `#!/bin/sh
if [ "$1" = system ]; then
 echo '{"status":"running","host":{"architecture":"arm64"},"paths":{"appRoot":"/a","installRoot":"/i"},"server":{"version":"1.7.1","commit":"a"},"client":{"version":"1.7.1"}}'
 exit 0
fi
`
	if err := os.WriteFile(cli, []byte(status+script), 0700); err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.DetectContext(t.Context(), cli)
	if err != nil || !rt.AppleReady() {
		t.Fatalf("fixture: %v", err)
	}
	return rt
}

func TestAppleTagCleanupRequiresProof(t *testing.T) {
	const alias = "coop-apple-run:temporary"
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, list string
		removed    bool
	}{
		{"already gone", "[]", true},
		{"invalid inventory", "null", false},
		{"still present", fmt.Sprintf(`[{"configuration":{"name":"docker.io/library/%s"},"id":"%s"}]`, alias, id), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`case "$1 $2" in
  'image tag') exit 0 ;;
  'image inspect') echo '[{"id":"%s"}]' ;;
  'image rm') exit 1 ;;
  'image list') echo '%s' ;;
  *) exit 2 ;;
esac
`, id, tc.list)
			rt := appleCleanupFixture(t, script)
			release, err := pinAppleTag(t.Context(), rt, "source", alias, "sha256:"+id)
			if err != nil {
				t.Fatal(err)
			}
			if err = release(); (err == nil) != tc.removed {
				t.Fatalf("alias cleanup: %v", err)
			}
		})
	}
}

func TestAppleSettlementDuringAutoRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		gone       bool
	}{
		{"retired", "[]", true},
		{"replaced", `[{"id":"box","configuration":{"labels":{"coop.apple.network":"other"}}}]`, false},
		{"unreadable", "null", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`case "$1" in
 list)
  if mkdir "$0.seen" 2>/dev/null; then
    echo '[{"id":"box","configuration":{"labels":{"coop.apple.network":"run"}},"status":{"state":"stopped"}}]'
  else
    echo '%s'
  fi ;;
 rm) touch "$0.removed"; exit 1 ;;
 *) exit 2 ;;
esac
`, tc.next)
			rt := appleCleanupFixture(t, script)
			id, root, err := rt.AppleIdentity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			r := networkstate.Execution{ID: "run", DaemonID: id, Endpoint: root, WorkloadStarted: true, Resources: []networkstate.Resource{{Role: "agent", Name: "box"}}}
			if _, err = settleAppleRun(t.Context(), rt, nil, r, false, nil); (err == nil) != tc.gone {
				t.Fatalf("settle: %v", err)
			}
			if _, err := os.Stat(rt.Name + ".removed"); !os.IsNotExist(err) {
				t.Fatal("forced removal raced auto-removal")
			}
		})
	}
}

// Setup compares the name after the probe with the one returned before launch.
// A toolchain alone doesn't select a project image for a filtered Apple run.
func TestAppleFilteredToolImage(t *testing.T) {
	raw := strings.Repeat("a", 64)
	rt := appleCleanupFixture(t, fmt.Sprintf(`[ "$1 $2" = "image inspect" ] || exit 1
echo '[{"id":"%s"}]'
`, raw))
	_, repo, capture := noDestinationsLaunch(t)
	base, id := appleBase(), "sha256:"+raw
	capture.QualificationID = appleQualification + id
	for _, prefix := range []string{"apple-stock-", "apple-smoke-"} {
		if err := capture.Store.ApproveProjectBuild(prefix+base, baseDefHash(), id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		name, gotID, err := FilteredImage(t.Context(), rt, capture)
		if err != nil || name != want || gotID != id {
			t.Fatalf("before probe: %q %q %v, want %q %q", name, gotID, err, want, id)
		}
		if after, err := FilteredImageName(t.Context(), rt, repo); err != nil || after != name {
			t.Fatalf("after probe: %q %v, want %q", after, err, name)
		}
	}
	writeCopyFixture(t, filepath.Join(repo, ".tool-versions"), "golang 1.26.0\n")
	check(base)
	writeCopyFixture(t, filepath.Join(repo, ".agent", "Dockerfile"), "FROM "+base+"\n")
	tag := ImageForRepo(repo, base, "")
	inputs, err := appleInputs(t.Context(), repo, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := capture.Store.ApproveProjectBuild("apple-"+tag, inputs, id); err != nil {
		t.Fatal(err)
	}
	check(tag)
}

// A killed launch's tags go a day after the sweep first saw them. A tag seen for the first time may
// belong to a launch in progress, and any other image is not the sweep's.
func TestReapAppleTagsRemovesOnlyOldLaunchTags(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old, fresh := "coop-apple-run:"+strings.Repeat("a", 32), "coop-apple-init:"+strings.Repeat("b", 32)
	others := []string{"coop-vminit:" + strings.Repeat("c", 32), "coop-apple-run:mine", "team/coop-apple-run:" + strings.Repeat("d", 32), "node:26"}
	dir := t.TempDir()
	rt := appleCleanupFixture(t, fmt.Sprintf(`case "$1 $2" in
 'image list')
  printf '['; sep=
  while read -r tag; do printf '%%s{"configuration":{"name":"docker.io/library/%%s"},"id":"%s"}' "$sep" "$tag"; sep=,; done < %[2]s/tags
  echo ']' ;;
 'image rm') echo "$3" >> %[2]s/removed; grep -vxF "$3" %[2]s/tags > %[2]s/next; mv %[2]s/next %[2]s/tags ;;
 *) exit 2 ;;
esac
`, strings.Repeat("a", 64), dir))
	list := func(tags ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "tags"), []byte(strings.Join(tags, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func(at time.Time, want int) {
		t.Helper()
		if got, err := ReapAppleTags(t.Context(), rt, at); err != nil || got != want {
			t.Fatalf("the sweep removed %d tags, %v; want %d", got, err, want)
		}
	}
	start := time.Now()
	list(append(others, old)...)
	sweep(start, 0)
	sweep(start.Add(appleTagKept-time.Minute), 0)
	list(append(others, old, fresh)...)
	sweep(start.Add(appleTagKept), 1)
	removed, err := os.ReadFile(filepath.Join(dir, "removed"))
	if err != nil || string(removed) != old+"\n" {
		t.Fatalf("removed %q, %v; want only %s", removed, err, old)
	}
	sweep(start.Add(2*appleTagKept), 1)
	if left, _ := os.ReadFile(filepath.Join(dir, "tags")); string(left) != strings.Join(others, "\n")+"\n" {
		t.Fatalf("left %q, want every other image", left)
	}
}

// appleListing is a fixture whose running boxes are the JSON in the returned file.
func appleListing(t *testing.T) (runtime.Runtime, string) {
	t.Helper()
	list := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(list, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	return appleCleanupFixture(t, fmt.Sprintf("[ \"$1\" = list ] && exec cat '%s'\nexit 2\n", list)), list
}

// A lock one Apple Container box takes is not seen by another, so one box at a time has the project's
// shared downloads of the tools that need one, and a second one gets its own. Docker's boxes always share them.
func TestAppleBoxesDoNotShareDownloadsAtOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	rt, list := appleListing(t)
	cache := filepath.Join(t.TempDir(), "coop-cache-r")
	launch := func(cache string) (mounts []string, args []string, release func()) {
		t.Helper()
		spec := RunSpec{Image: "i", Repo: "/r", Cmd: []string{"true"}, Cache: true, cacheVolume: cache}
		release = spec.leaseAppleDownloads(t.Context(), rt)
		t.Cleanup(release)
		var err error
		if spec.cachePrivate, err = makeCachePrivate(t.TempDir(), cachePrivateDirs(cfg, spec)); err != nil {
			t.Fatal(err)
		}
		spec.ExtraArgs = append(spec.ExtraArgs, appleRunArgs(spec, "launch")...)
		args = assembleArgs(cfg, true, spec, nil, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
		for i, arg := range args {
			if source, target, ok := strings.Cut(arg, ":"); ok && args[i-1] == "-v" && strings.HasPrefix(target, "/home/node/.cache") {
				if target == "/home/node/.cache" && source != cache {
					t.Errorf("the cache is %s, want the project's %s", source, cache)
				}
				mounts = append(mounts, strings.TrimPrefix(target, "/home/node/.cache"))
			}
		}
		return mounts, args, release
	}
	shared, own := []string{""}, []string{"", "/bundle", "/cargo", "/go-mod", "/gradle", "/maven", "/nuget", "/pnpm", "/uv"}
	check := func(when string, got, want []string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s mounts %q in the cache, want %q", when, got, want)
		}
	}

	// A lock file whose co:op is gone holds nothing.
	if err := os.WriteFile(filepath.Join(filepath.Dir(cache), ".coop-cache-r.downloads"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	first, args, release := launch(cache)
	check("the first box", first, shared)
	if !containsSeq(args, []string{"--label", appleDownloadsLabel + "=coop-cache-r"}) {
		t.Errorf("the first box does not carry its lease: %q", args)
	}
	second, args, _ := launch(cache)
	check("a second box", second, own)
	if !containsSeq(args, []string{"--label", appleDownloadsLabel + "="}) {
		t.Errorf("a box with its own downloads can keep a lease label of its image: %q", args)
	}
	other, _, _ := launch(cache + "-other")
	check("another project's box", other, shared)
	release()
	third, _, release := launch(cache)
	check("a box after the first ended", third, shared)
	release()

	// A killed co:op holds no lock, but its VM can still be writing.
	left := `[{"id":"left","configuration":{"id":"left","labels":{"` + appleDownloadsLabel + `":"coop-cache-r"}}}]`
	if err := os.WriteFile(list, []byte(left), 0600); err != nil {
		t.Fatal(err)
	}
	orphan, _, _ := launch(cache)
	check("a box beside a killed run's VM", orphan, own)
	if err := os.WriteFile(list, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	after, _, release := launch(cache)
	check("a box after that VM ended", after, shared)
	release()

	// A listing that fails cannot say who has the downloads, and must not stop the launch.
	if err := os.WriteFile(list, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	unknown, _, _ := launch(cache)
	check("a box beside boxes that cannot be listed", unknown, own)
}

// A box with its own downloads says so, for the tools the project's shared cache shows it uses.
func TestOwnDownloadsNotice(t *testing.T) {
	cache, outside := t.TempDir(), t.TempDir()
	notice := func(on, quiet bool) string {
		return captureStderr(t, func() {
			(&launchSections{on: on}).ownDownloads(usedDownloads(cache), "another box of this project is running", quiet)
		})
	}
	put := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "registry"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A project that uses neither has at most an empty folder, made as the mount point of an earlier box's
	// own. A box can also leave a link or a pipe there.
	put(outside)
	if err := os.Mkdir(filepath.Join(cache, "cargo"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cache, "go-mod")); err != nil {
		t.Fatal(err)
	}
	if out := notice(true, false); out != "" {
		t.Errorf("a project without Cargo or Go printed %q", out)
	}
	if err := os.Remove(filepath.Join(cache, "go-mod")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(cache, "go-mod"), 0600); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(cache, "cargo"))
	const cargo = "Cargo downloads: this box only (another box of this project is running)"
	for _, on := range []bool{true, false} {
		if out := notice(on, false); !strings.Contains(out, cargo) || strings.Count(out, "\n") != 1 {
			t.Errorf("narrated %t: printed %q", on, out)
		}
	}
	if out := notice(false, true); out != "" {
		t.Errorf("a quiet launch printed %q", out)
	}
	if err := os.Remove(filepath.Join(cache, "go-mod")); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(cache, "go-mod"))
	if out := notice(true, true); !strings.Contains(out, "Cargo and Go downloads: this box only") {
		t.Errorf("both tools: printed %q", out)
	}
}

// Go makes module folders read-only, and an isolated fork's cache holds them.
func TestRemoveApplePrivateFoldersWithGoModules(t *testing.T) {
	local, fork := t.TempDir(), t.TempDir()
	dir, err := appleIsolatedCacheDir(&config.Config{LocalDir: local}, "coop-cache-f", fork)
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(dir, "go-mod", "m@v1.0.0")
	if err := os.MkdirAll(module, 0700); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(module, "go.mod"), "module m")
	if err := os.Chmod(module, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(module, 0700) })
	if _, err := removeApplePrivateFolders(local, fork); err != nil || exists(filepath.Dir(dir)) {
		t.Fatalf("remove = %v, folder left: %t", err, exists(filepath.Dir(dir)))
	}
}

// Apple Container keeps caches and private folders in co:op's state folder, where no volume listing
// finds them. They go once their checkout has been missing for 30 days and no box has them.
func TestReapGoneAppleCaches(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rt, list := appleListing(t)
	local, projects, outside := t.TempDir(), t.TempDir(), t.TempDir()
	writeCopyFixture(t, filepath.Join(outside, "keep"), "x")
	cfg := &config.Config{LocalDir: local}
	if _, err := appleCacheRoot(cfg, nil); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(local, "apple-cache")
	project := func(name string) (checkout, cache, private string) {
		t.Helper()
		checkout = filepath.Join(projects, name)
		if err := os.Mkdir(checkout, 0700); err != nil {
			t.Fatal(err)
		}
		cache, err := appleCacheDir(cfg, projectCacheName(checkout))
		if err != nil {
			t.Fatal(err)
		}
		recordAppleOwner(base, filepath.Base(cache), checkout)
		module := filepath.Join(cache, "go-mod", "m@v1.0.0")
		if err := os.MkdirAll(module, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(module, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(module, 0555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(module, 0700) })
		mounts := []Mount{{Source: privateVolume(checkout, "node_modules", ""), Kind: Private}}
		if err := applePrivateFolders(local, checkout, mounts); err != nil {
			t.Fatal(err)
		}
		return checkout, cache, filepath.Dir(mounts[0].Source)
	}
	gone, goneCache, gonePrivate := project("gone")
	_, liveCache, livePrivate := project("live")
	if err := os.WriteFile(filepath.Join(base, "."+filepath.Base(goneCache)+".gate-lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Neither a record that names another folder nor a link in place of one is trusted.
	forged := filepath.Join(base, "coop-cache-forged")
	if err := os.Mkdir(forged, 0700); err != nil {
		t.Fatal(err)
	}
	recordAppleOwner(base, "coop-cache-forged", gone)
	linkedCheckout := filepath.Join(projects, "linked")
	linked := filepath.Join(base, projectCacheName(linkedCheckout))
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}
	recordAppleOwner(base, filepath.Base(linked), linkedCheckout)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	pass := func(when string, after time.Duration, want int) {
		t.Helper()
		if n, err := ReapGoneAppleCaches(t.Context(), rt, local, start.Add(after)); err != nil || n != want {
			t.Fatalf("%s: removed %d, %v; want %d", when, n, err, want)
		}
	}
	pass("the first day", 0, 0)
	pass("before 30 days", goneCheckoutKept-time.Hour, 0)
	boxes := fmt.Sprintf(`[{"id":"a","configuration":{"id":"a","labels":{%q:%q}}},{"id":"b","configuration":{"id":"b","labels":{%q:%q}}}]`,
		appleCacheLabel, filepath.Base(goneCache), LabelPrivateCheckout, filepath.Base(gonePrivate))
	if err := os.WriteFile(list, []byte(boxes), 0600); err != nil {
		t.Fatal(err)
	}
	pass("while boxes have them", goneCheckoutKept+time.Hour, 1) // the link alone
	if exists(linked) || !exists(goneCache) || !exists(gonePrivate) {
		t.Fatal("the pass removed a folder a box has, or kept a link in place of one")
	}
	if err := os.WriteFile(list, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	pass("after the boxes ended", goneCheckoutKept+time.Hour, 2)
	for _, path := range []string{liveCache, livePrivate, forged, filepath.Join(outside, "keep")} {
		if !exists(path) {
			t.Errorf("the pass removed %s", path)
		}
	}
	left, err := filepath.Glob(filepath.Join(base, "*"+strings.TrimPrefix(filepath.Base(goneCache), "coop-cache-")+"*"))
	if err != nil || len(left) != 0 || exists(goneCache) || exists(gonePrivate) {
		t.Errorf("the pass left %q (%v)", left, err)
	}
	pass("the next pass", goneCheckoutKept+2*time.Hour, 0)

	// A link in place of the whole cache folder is not co:op's.
	other := t.TempDir()
	if err := os.Symlink(base, filepath.Join(other, "apple-cache")); err != nil {
		t.Fatal(err)
	}
	if n, err := ReapGoneAppleCaches(t.Context(), rt, other, start.Add(goneCheckoutKept*2)); err != nil || n != 0 {
		t.Fatalf("a linked cache root: removed %d, %v", n, err)
	}
}

// Nothing removed what a killed Apple Container run left in its run folder. The daily pass does, once
// the run's process and its box are gone, and keeps the personal drafts in it first, as on Docker.
func TestAppleSweepRemovesAKilledRunsFolder(t *testing.T) {
	cfg, root := newRunfiles(t)
	rt, list := appleListing(t)
	installation := appleInstallation(t.Context(), rt)
	if installation == "" {
		t.Fatal("a run on Apple Container cannot name its installation")
	}
	gone := goneSupervisorLabel(t, t.TempDir())
	live := supervisorLabelValue(workspaceScope(t.TempDir()), os.Getpid())
	const old = 3 * time.Hour
	outside := t.TempDir()
	writeCopyFixture(t, filepath.Join(outside, "keep"), "x")
	add := func(name, owner, daemon string, age time.Duration) string {
		dir := runFolderBy(t, root, name, owner, true, daemon, age)
		module := filepath.Join(dir, cachePrivatePrefix+"go-mod-1", "m@v1.0.0")
		if err := os.MkdirAll(module, 0700); err != nil {
			t.Fatal(err)
		}
		for _, link := range []string{filepath.Join(module, "link"), filepath.Join(dir, "link")} {
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(module, 0555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(module, 0700) })
		draft := filepath.Join(dir, "coop-skills-claude-draft-"+name)
		if err := os.Mkdir(draft, 0700); err != nil {
			t.Fatal(err)
		}
		writeCopyFixture(t, filepath.Join(draft, "work"), "draft")
		when := time.Now().Add(-age)
		if err := os.Chtimes(dir, when, when); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	killed := add("coop-run-killed", gone, installation, old)
	kept := map[string]string{
		"a run just killed":           add("coop-run-recent", gone, installation, 0),
		"a live run":                  add("coop-run-live", live, installation, old),
		"a run of a Docker daemon":    add("coop-run-docker", gone, "daemon-a", old),
		"a run on an unnamed runtime": add("coop-run-unknown", gone, "", old),
		"a run that names no owner":   add("coop-run-unnamed", "", installation, old),
	}
	linked := filepath.Join(root, "coop-run-linked")
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}
	pass := func(when, boxes string, booted time.Time, want int) {
		t.Helper()
		if err := os.WriteFile(list, []byte(boxes), 0600); err != nil {
			t.Fatal(err)
		}
		if n, err := reapAppleRunFolders(t.Context(), rt, cfg, time.Now(), localHost(), booted); err != nil || n != want {
			t.Fatalf("%s: removed %d, %v; want %d", when, n, err, want)
		}
	}
	box := func(owner string) string {
		return fmt.Sprintf(`[{"id":"left","configuration":{"id":"left","labels":{%q:%q,%q:%q}}}]`, LabelKey, LabelBox, LabelHost, owner)
	}
	booted := time.Now().Add(-24 * time.Hour)
	pass("beside the killed run's box", box(gone), booted, 0)
	pass("beside a box that names no owner", box(""), booted, 0)
	pass("after the box ended", "[]", booted, 1)
	if exists(killed) {
		t.Error("the killed run's folder stays")
	}
	draft := filepath.Join(root, "personal-recovery-coop-skills-claude-draft-coop-run-killed", "draft", "work")
	if data, err := os.ReadFile(draft); err != nil || string(data) != "draft" {
		t.Errorf("the draft was lost: %q %v", data, err)
	}
	for what, dir := range kept {
		if !exists(filepath.Join(dir, "env")) {
			t.Errorf("the pass removed the folder of %s", what)
		}
	}
	if !exists(filepath.Join(outside, "keep")) {
		t.Error("the pass followed a link out of the run folder")
	}
}

// A launch asks Apple Container which installation runs once, and an interrupt ends the question.
func TestAppleInstallationIsAskedOnceAndCanBeInterrupted(t *testing.T) {
	rt, _ := appleListing(t)
	dir := t.TempDir()
	if err := recordRunDaemon(dir, appleInstallation(t.Context(), rt)); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, runDaemonFile))
	if err != nil || len(before) == 0 {
		t.Fatalf("the launch recorded %q, %v", before, err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	hung := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> '%s'\nexec sleep 60\n", calls)
	if err := os.WriteFile(rt.Name, []byte(hung), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := recordDaemonAtStart(t.Context(), rt, dir); err != nil || exists(calls) {
		t.Errorf("the start of the box asked again (%v)", err)
	}
	if after, err := os.ReadFile(filepath.Join(dir, runDaemonFile)); err != nil || string(after) != string(before) {
		t.Errorf("the start of the box changed the record: %q to %q, %v", before, after, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	if id := appleInstallation(ctx, rt); id != "" || time.Since(start) > 4*time.Second {
		t.Errorf("an interrupted question answered %q after %v", id, time.Since(start))
	}
}
