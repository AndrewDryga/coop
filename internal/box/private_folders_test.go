package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestPrivateFolderMountsCoverEachFolderOfALastingCheckout(t *testing.T) {
	repo := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "left"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Repo: repo, Cache: true}
	mounts, err := privateFolderMounts(spec, []string{"node_modules", "apps/web/.next"}, "/work")
	if err != nil {
		t.Fatal(err)
	}
	want := []Mount{
		{Kind: Private, Source: privateVolume(repo, "node_modules", ""), Target: "/work/node_modules"},
		{Kind: Private, Source: privateVolume(repo, "apps/web/.next", ""), Target: "/work/apps/web/.next"},
	}
	if !slices.EqualFunc(mounts, want, mountsEqual) {
		t.Fatalf("mounts = %+v, want %+v", mounts, want)
	}
	// The missing folder is made on the host as the mount point; the existing one is left as it is.
	if info, err := os.Lstat(filepath.Join(repo, "apps", "web", ".next")); err != nil || !info.IsDir() {
		t.Fatalf("the missing private folder was not made: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "node_modules", "left")); err != nil {
		t.Fatalf("the host's own folder changed: %v", err)
	}

	spec.RepoReadOnly = true
	mounts, err = privateFolderMounts(spec, []string{"node_modules", "apps/web/.next"}, "/work")
	if err != nil || len(mounts) != 2 || !mounts[0].RO || !mounts[1].RO {
		t.Fatalf("a read-only box must mount its private folder read-only: %+v, %v", mounts, err)
	}
	if got := RenderMounts(mounts[:1], "", ""); !slices.Equal(got, []string{"-v", privateVolume(repo, "node_modules", "") + ":/work/node_modules:ro"}) {
		t.Fatalf("rendered %q", got)
	}
}

func TestPrivateFolderMountsSkipBoxesThatKeepNothing(t *testing.T) {
	repo := realTempDir(t)
	scratch := realTempDir(t)
	for name, spec := range map[string]RunSpec{
		"no cache volume":       {Repo: repo},
		"sign-in":               {Repo: repo, Cache: true, Login: true},
		"controller job":        {Repo: repo, Cache: true, ControllerJob: true},
		"grading":               {Repo: repo, Cache: true, GradeSnapshot: true},
		"a gate's scratch tree": {Repo: scratch, PolicyRepo: repo, Cache: true},
	} {
		mounts, err := privateFolderMounts(spec, []string{"node_modules"}, "/work")
		if err != nil || len(mounts) != 0 {
			t.Errorf("%s: mounts %+v, %v; want none", name, mounts, err)
		}
	}
	for _, dir := range []string{repo, scratch} {
		if _, err := os.Lstat(filepath.Join(dir, "node_modules")); !os.IsNotExist(err) {
			t.Errorf("a box that gets no private folder made one in %s: %v", dir, err)
		}
	}
}

func TestPrivateFolderMountsRefuseALinkAFileOrAHiddenFolder(t *testing.T) {
	repo := realTempDir(t)
	outside := realTempDir(t)
	if err := os.Symlink(outside, filepath.Join(repo, "apps")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".next"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("generated/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Repo: repo, Cache: true}
	for folder, want := range map[string]string{
		"node_modules":       `box.private "node_modules": node_modules is a link`,
		"apps/web/.next":     `box.private "apps/web/.next": apps is a link`,
		".next":              `box.private ".next": .next is a file`,
		".next/cache/fetch":  `box.private ".next/cache/fetch": .next is a file`,
		"generated":          `box.private "generated": generated is hidden from the box`,
		"generated/web/dist": `box.private "generated/web/dist": generated is hidden from the box`,
		".ssh":               `box.private ".ssh": .ssh is hidden from the box`,
	} {
		_, err := privateFolderMounts(spec, []string{folder}, "/work")
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), ".agent/project.yaml") {
			t.Errorf("%s: %v, want a refusal containing %q", folder, err, want)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("co:op made a folder through a link: %v", entries)
	}
}

func TestPrivateVolumeNamesAreStableDistinctAndValid(t *testing.T) {
	repo := realTempDir(t)
	other := realTempDir(t)
	names := map[string]string{}
	for _, folder := range []string{"node_modules", ".next", "apps/web/node_modules", "apps-web/node_modules", "Build", "build",
		strings.Repeat("deep/", 60) + "x"} {
		name := privateVolume(repo, folder, "")
		if name != privateVolume(repo, folder, "") {
			t.Fatalf("%s: the name changed between calls", folder)
		}
		if earlier, taken := names[name]; taken {
			t.Fatalf("%s and %s share the volume %s", earlier, folder, name)
		}
		names[name] = folder
		if !strings.HasPrefix(name, "coop-private-") || len(name) > 128 || strings.Trim(strings.ToLower(name), "abcdefghijklmnopqrstuvwxyz0123456789_.-") != "" {
			t.Fatalf("%s: %q is not a volume name co:op can inspect", folder, name)
		}
	}
	if privateVolume(repo, "node_modules", "") == privateVolume(other, "node_modules", "") {
		t.Fatal("two checkouts share a private volume")
	}
	if got := privateVolume(repo, "node_modules", ""); !strings.HasSuffix(got, "-node_modules") && boxAgentIdentity() == (agentIdentity{1000, 1000}) {
		t.Fatalf("a plain folder name must read as itself: %s", got)
	}
}

func TestWithPrivateFoldersDropsCoopsMountsInsideTheVolume(t *testing.T) {
	private := []Mount{{Kind: Private, Source: "vol-nm", Target: "/work/node_modules"}, {Kind: Private, Source: "vol-next", Target: "/work/web/.next"}}
	mounts := []Mount{
		{Kind: Bind, Source: "/repo", Target: "/work"},
		{Kind: DirDecoy, Target: "/work/node_modules", RO: true},       // a .coopignore'd folder: the volume replaces it
		{Kind: Decoy, Target: "/work/node_modules/pkg/.env", RO: true}, // a secret inside the folder
		{Kind: Policy, Source: "/repo/web/.next/.coopignore", Target: "/work/web/.next/.coopignore", RO: true},
		{Kind: Bind, Source: "/snap", Target: "/work/node_modules/.agent/tasks", RO: true},
		{Kind: Decoy, Target: "/work/node_modules_old/.env", RO: true}, // a sibling with the same prefix stays
		{Kind: Decoy, Target: "/work/web/.env", RO: true},
	}
	got := withPrivateFolders(mounts, private)
	want := []Mount{mounts[0], mounts[5], mounts[6], private[0], private[1]}
	if !slices.EqualFunc(got, want, mountsEqual) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := withPrivateFolders(mounts, nil); !slices.EqualFunc(got, mounts, mountsEqual) {
		t.Fatal("no private folders must leave the plan as it is")
	}
}

// privateRuntimeScript stands in for docker: it logs each call, and a volume exists while a file of
// its name does.
const privateRuntimeScript = `#!/bin/sh
echo "$*" >> "$COOP_TEST_EVENTS"
case "$1 $2" in
"volume inspect")
	[ -n "$COOP_TEST_INSPECT_FAIL" ] && exit 1
	shift 2
	for name in "$@"; do [ -e "$COOP_TEST_VOLUMES/$name" ] || exit 1; done
	;;
"volume create")
	for last in "$@"; do :; done
	[ "$last" = "${COOP_TEST_CREATE_FAIL:-}" ] && exit 1
	[ -e "$COOP_TEST_VOLUMES/$last" ] || echo "${10}" > "$COOP_TEST_VOLUMES/$last"
	;;
"volume ls")
	for f in "$COOP_TEST_VOLUMES"/*; do
		[ -f "$f" ] && [ "label=$(cat "$f")" = "$4" ] && printf '["%s"]\n' "$(basename "$f")"
	done
	exit 0
	;;
"volume rm")
	rm -f "$COOP_TEST_VOLUMES/$3"
	;;
"run --rm")
	exit "${COOP_TEST_RUN_EXIT:-0}"
	;;
esac
`

func privateRuntime(t *testing.T) (runtime.Runtime, string, string) {
	t.Helper()
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	dir := t.TempDir()
	volumes := filepath.Join(dir, "volumes")
	if err := os.MkdirAll(volumes, 0o755); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(privateRuntimeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(dir, "events")
	t.Setenv("COOP_TEST_EVENTS", events)
	t.Setenv("COOP_TEST_VOLUMES", volumes)
	return runtime.Runtime{Name: cli}, volumes, events
}

func TestEnsurePrivateVolumesMakesMissingOnesTheBoxUsersOwn(t *testing.T) {
	rt, volumes, events := privateRuntime(t)
	repo := realTempDir(t)
	mounts := []Mount{
		{Kind: Bind, Source: repo, Target: "/work"},
		{Kind: Private, Source: "vol-nm", Target: "/work/node_modules"},
		{Kind: Private, Source: "vol-next", Target: "/work/apps/web/.next"},
	}
	if err := os.WriteFile(filepath.Join(volumes, "vol-nm"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateVolumes(context.Background(), rt, nil, "coop-box:test", repo, "/work", mounts); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(events)
	calls := strings.Split(strings.TrimSpace(string(log)), "\n")
	label, err := os.ReadFile(filepath.Join(volumes, "vol-next"))
	if err != nil || !strings.HasPrefix(string(label), privateSetupLabel+"=") {
		t.Fatalf("setup label = %q: %v", label, err)
	}
	setup := strings.TrimSpace(string(label))
	want := []string{
		"volume inspect vol-nm vol-next",
		"volume inspect vol-nm",
		"volume inspect vol-next",
		"volume create --label coop=private-folder --label coop.private.checkout=" + repo + " --label coop.private.folder=apps/web/.next --label " + setup + " vol-next",
		`volume ls --filter label=` + setup + ` --format [{{json .Name}}]`,
		"run --rm --network none --user root --cap-drop ALL --cap-add CHOWN --security-opt no-new-privileges -v vol-next:/coop-private/0 --entrypoint chown coop-box:test " + boxAgentIdentity().user() + " /coop-private/0",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}

	// Once every volume exists, a launch asks one question and makes nothing.
	_ = os.Remove(events)
	if err := ensurePrivateVolumes(context.Background(), rt, nil, "coop-box:test", repo, "/work", mounts); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(events); strings.TrimSpace(string(log)) != "volume inspect vol-nm vol-next" {
		t.Fatalf("a launch with every volume in place ran:\n%s", log)
	}
}

func TestEnsurePrivateVolumesPreservesExistingDataOnUncertainInspection(t *testing.T) {
	rt, volumes, events := privateRuntime(t)
	repo := realTempDir(t)
	mounts := []Mount{{Kind: Private, Source: "vol-nm", Target: "/work/node_modules"}}
	original := filepath.Join(volumes, "vol-nm")
	if err := os.WriteFile(original, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ensurePrivateVolumes(ctx, rt, nil, "coop-box:test", repo, "/work", mounts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if log, _ := os.ReadFile(events); len(log) != 0 {
		t.Fatalf("canceled setup ran: %s", log)
	}
	t.Setenv("COOP_TEST_INSPECT_FAIL", "1")
	if err := ensurePrivateVolumes(t.Context(), rt, nil, "coop-box:test", repo, "/work", mounts); err == nil || !strings.Contains(err.Error(), "fresh volume") {
		t.Fatalf("ambiguous create: %v", err)
	}
	if log, _ := os.ReadFile(events); strings.Contains(string(log), "volume rm") || strings.Contains(string(log), "run --rm") {
		t.Fatalf("changed an existing volume: %s", log)
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "existing" {
		t.Fatalf("existing volume: %q, %v", data, err)
	}
}

func TestEnsurePrivateVolumesRemovesWhatItMadeWhenTheOwnerCannotBeSet(t *testing.T) {
	rt, volumes, _ := privateRuntime(t)
	t.Setenv("COOP_TEST_RUN_EXIT", "1")
	repo := realTempDir(t)
	mounts := []Mount{{Kind: Private, Source: "vol-nm", Target: "/work/node_modules"}}
	err := ensurePrivateVolumes(context.Background(), rt, nil, "coop-box:test", repo, "/work", mounts)
	if err == nil || !strings.Contains(err.Error(), "give the box.private volumes to the box's user") {
		t.Fatalf("err = %v", err)
	}
	// A volume left root-owned would refuse every later box's writes, so it goes.
	if _, err := os.Stat(filepath.Join(volumes, "vol-nm")); !os.IsNotExist(err) {
		t.Fatalf("the volume co:op could not give to the box's user is still there: %v", err)
	}
}

func TestEnsurePrivateVolumesRemovesWhatItMadeWhenALaterOneCannotBeMade(t *testing.T) {
	rt, volumes, events := privateRuntime(t)
	t.Setenv("COOP_TEST_CREATE_FAIL", "vol-next")
	repo := realTempDir(t)
	mounts := []Mount{
		{Kind: Private, Source: "vol-nm", Target: "/work/node_modules"},
		{Kind: Private, Source: "vol-next", Target: "/work/.next"},
	}
	err := ensurePrivateVolumes(context.Background(), rt, nil, "coop-box:test", repo, "/work", mounts)
	if err == nil || !strings.Contains(err.Error(), "create the box.private volume vol-next") {
		t.Fatalf("err = %v", err)
	}
	// vol-nm was made but never given to the box's user, so it goes too.
	if _, err := os.Stat(filepath.Join(volumes, "vol-nm")); !os.IsNotExist(err) {
		t.Fatalf("a volume co:op made but did not give to the box's user is still there: %v", err)
	}
	if log, _ := os.ReadFile(events); strings.Contains(string(log), "run --rm") {
		t.Fatalf("co:op set an owner after a volume could not be made:\n%s", log)
	}
}

func TestRemovePrivateVolumesTakesTheCheckoutsByLabel(t *testing.T) {
	rt, _, events := privateRuntime(t)
	repo := realTempDir(t)
	if _, err := RemovePrivateVolumes(context.Background(), rt, repo); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(events); !strings.Contains(string(log), "volume ls -q --filter label=coop.private.checkout="+repo) {
		t.Fatalf("calls:\n%s", log)
	}
}

func mountsEqual(a, b Mount) bool {
	return a.Kind == b.Kind && a.Source == b.Source && a.Target == b.Target && a.RO == b.RO
}

// realTempDir is a test folder by its real path: on a Mac the temp folder is reached through a link.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
