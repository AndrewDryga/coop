package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
)

func mountInventoryFixture(t *testing.T, ids []string, inspect string) (Runtime, string) {
	t.Helper()
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", composeFixtureDaemon(t))
	recorder := filepath.Join(t.TempDir(), "commands")
	path := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in\n" +
		"  *\"ps -q\"*) printf '%b' " + strconv.Quote(strings.Join(ids, "\n")) + " ;;\n" +
		"  *\"inspect --type container --format\"*)\n" +
		"    while [ \"$1\" != --format ]; do shift; done\n    shift 2\n" + inspect + "\n;;\nesac\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return Runtime{Name: path}, recorder
}

// A box removed between the listing and its inspect mounts nothing, so it must not abort the sweep
// that asked and cancel the whole day's temp cleanup. The inspect's wording is no proof (Docker 29
// prints "error: no such object"), so only the same listing, run again and no longer showing the
// box, counts. A re-listing that fails, or still shows the id — the box itself, or another box
// sharing its short id — keeps the inspect's error.
func TestMountSourcesSkipsABoxThatVanishedBeforeItsInspect(t *testing.T) {
	for _, tc := range []struct {
		name, relist, detail string
		skipped              bool
	}{
		{name: "provably gone", relist: "echo live", skipped: true},
		{name: "re-listing failed", relist: "echo 'daemon query broke' >&2; exit 42", detail: "daemon query broke"},
		{name: "still listed", relist: "printf 'live\\ngone\\n'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "docker")
			script := `#!/bin/sh
case "$*" in
"ps -q -a --filter label=coop=box")
	if [ -e "$COOP_TEST_LISTED" ]; then eval "$COOP_TEST_RELIST"; else : > "$COOP_TEST_LISTED"; printf 'live\ngone\n'; fi ;;
'inspect --format ` + mountHolderFormat + ` live') printf '%s\n' '{"Name":"/box-live","WorkingDir":"/repo","Mounts":[{"Source":"/live"}]}' ;;
'inspect --format ` + mountHolderFormat + ` gone') printf '\nerror: no such object: gone\n' >&2; exit 1 ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_TEST_LISTED", filepath.Join(dir, "listed"))
			t.Setenv("COOP_TEST_RELIST", tc.relist)

			sources, err := (Runtime{Name: cli}).MountSourcesByLabel(context.Background(), "coop", "box")
			if tc.skipped {
				if err != nil || !reflect.DeepEqual(sources, map[string]MountHolder{"/live": {Container: "box-live", WorkingDir: "/repo"}}) {
					t.Fatalf("mount sources = %v, %v; want the live box's mount and the vanished box skipped", sources, err)
				}
				return
			}
			if err == nil || sources != nil || !strings.Contains(err.Error(), "no such object") || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("an unproven disappearance = %v, %v; want the inspect failure and no sources", sources, err)
			}
		})
	}
}

// Listing the mounts or images of many boxes is one inspect, not one per box: a cleanup and a rebuild
// both ask with every box running. An answer that does not name each listed box in turn is not
// believed, since cleanup deletes what no box mounts: each box is then asked on its own.
func TestListedContainersAreInspectedTogether(t *testing.T) {
	for _, tc := range []struct {
		name, together string
		calls          int
	}{
		{name: "complete", together: "answer aaa; answer bbb; answer ccc", calls: 2},
		{name: "one missing", together: "answer aaa; answer ccc", calls: 5},
		{name: "out of order", together: "answer bbb; answer aaa; answer ccc", calls: 5},
		{name: "another container", together: "answer aaa; answer ddd; answer ccc", calls: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli, recorder := filepath.Join(dir, "docker"), filepath.Join(dir, "commands")
			script := `#!/bin/sh
echo call >> ` + strconv.Quote(recorder) + `
for last; do :; done
answer() {
	case "$kind" in
	mounts) echo "{\"ID\":\"$1-full\",\"Name\":\"/box-$1\",\"WorkingDir\":\"/repo\",\"Mounts\":[{\"Source\":\"/src-$1\"}]}" ;;
	*) echo "[\"$1-full\",\"sha256:$1\"]" ;;
	esac
}
case "$*" in
*Mounts*) kind=mounts ;;
*) kind=images ;;
esac
case "$*" in
"ps -q"*) printf 'aaa\nbbb\nccc\n' ;;
*"inspect --format "*" aaa bbb ccc") ` + tc.together + ` ;;
*"inspect --format "*) answer "$last" ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			calls := func() int {
				data, _ := os.ReadFile(recorder)
				_ = os.Remove(recorder)
				return strings.Count(string(data), "call")
			}
			sources, err := (Runtime{Name: cli}).MountSourcesByLabel(t.Context(), "coop", "box")
			want := map[string]MountHolder{}
			for _, id := range []string{"aaa", "bbb", "ccc"} {
				want["/src-"+id] = MountHolder{Container: "box-" + id, WorkingDir: "/repo"}
			}
			if err != nil || !reflect.DeepEqual(sources, want) {
				t.Errorf("mount sources = %v, %v; want %v", sources, err, want)
			}
			if got := calls(); got != tc.calls {
				t.Errorf("mounts took %d runtime calls, want %d", got, tc.calls)
			}
			containers, err := (Runtime{Name: cli}).RunningContainerImages(t.Context(), "coop", "box")
			if err != nil || len(containers) != 3 || containers[0].ID != "aaa-full" || containers[1].Image != "sha256:bbb" || containers[2].ID != "ccc-full" {
				t.Errorf("running images = %+v, %v", containers, err)
			}
			if got := calls(); got != tc.calls {
				t.Errorf("images took %d runtime calls, want %d", got, tc.calls)
			}
		})
	}
}

// The host-wide bind inventory inspects every listed container in one call, which fails as a whole
// when one of them is removed after the listing. It relists and inspects the ones still there, so a
// moment of churn does not cost the day's orphan-controller sweep.
func TestLabelledContainerBindsRelistsAContainerRemovedBeforeItsInspect(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	script := `#!/bin/sh
case "$*" in
"ps -q -a")
	if [ -e "$COOP_TEST_LISTED" ]; then echo live; else : > "$COOP_TEST_LISTED"; printf 'live\ngone\n'; fi ;;
*"--format"*" live gone") printf '%s\n' '{"ID":"live","Mounts":[{"Type":"bind","Source":"/live"}]}'; echo 'error: no such object: gone' >&2; exit 1 ;;
*"--format"*" live") printf '%s\n' '{"ID":"live","Mounts":[{"Type":"bind","Source":"/live"}]}' ;;
*) exit 99 ;;
esac
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_LISTED", filepath.Join(dir, "listed"))
	found, err := (Runtime{Name: cli}).LabelledContainerBinds(context.Background(), nil)
	if err != nil || !reflect.DeepEqual(found, []ContainerBinds{{ID: "live", Binds: []string{"/live"}}}) {
		t.Fatalf("binds = %v, %v; want the live container and the removed one skipped", found, err)
	}
}

// The daily sweep judges a run's folder by one daemon's word, so a runtime frozen to that daemon
// lists it alone. Every call goes to its socket whatever the current context says by then, so no
// `docker context use` and back mid-listing can slip another daemon's boxes in. Another daemon
// answering on that socket, before the listing or by its end, is an error, never a listing.
func TestFrozenMountSourcesListOneDaemon(t *testing.T) {
	replaced := filepath.Join(t.TempDir(), "daemon-replaced")
	t.Setenv("DOCKER_CONTEXT", "")
	endpoint := dockersock.Serve(t, func() (dockersock.Info, error) {
		id := "daemon-one"
		if _, err := os.Stat(replaced); err == nil {
			id = "daemon-two"
		}
		return dockersock.Info{ID: id, OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "fixture", SecurityOptions: []string{}}, nil
	})
	t.Setenv("DOCKER_HOST", endpoint)
	recorder := filepath.Join(t.TempDir(), "commands")
	cli := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\ncase \"$*\" in\n" +
		"*'ps -q -a --filter label=coop=box') echo live ;;\n" +
		"*'inspect --format " + mountHolderFormat + " live') echo '{\"Mounts\":[{\"Source\":\"/live\"}]}'\n" +
		"\t[ -z \"$COOP_TEST_REPLACE\" ] || : > " + strconv.Quote(replaced) + " ;;\nesac\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt, err := (Runtime{Name: cli}).FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix:///other.sock")

	sources, err := rt.MountSourcesByLabel(t.Context(), "coop", "box")
	if err != nil || !reflect.DeepEqual(sources, map[string]MountHolder{"/live": {}}) {
		t.Fatalf("frozen mount sources = %v, %v; want the frozen daemon's box", sources, err)
	}
	commands, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(commands)), "\n") {
		if !strings.Contains(line, "--host "+endpoint+" ") {
			t.Fatalf("a frozen listing followed the current context: %s", line)
		}
	}
	t.Setenv("COOP_TEST_REPLACE", "1")
	if sources, err := rt.MountSourcesByLabel(t.Context(), "coop", "box"); err == nil || sources != nil {
		t.Fatalf("a listing another daemon finished = %v, %v; want an error", sources, err)
	}
	if sources, err := rt.MountSourcesByLabel(t.Context(), "coop", "box"); err == nil || sources != nil {
		t.Fatalf("a listing of a replaced daemon = %v, %v; want an error", sources, err)
	}
}

func mountRecord(id, mounts string) string {
	return `{"ID":"` + id + `","Status":"exited","Mounts":` + mounts + `}`
}

func TestDockerBindInventoryBatchesCompleteIDsAndFiltersMounts(t *testing.T) {
	ids := make([]string, 89)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+1)
	}
	inspect := `for id do printf '{"ID":"%s","Status":"exited","Mounts":[{"Type":"bind","Source":"/z","RW":true},{"Type":"bind","Source":"/a","RW":false},{"Type":"volume","Source":"/ignored","RW":true}]}\n' "$id"; done`
	rt, recorder := mountInventoryFixture(t, ids, inspect)
	labels := map[string]string{"z": "two", "a": ""}
	for _, writable := range []bool{false, true} {
		mounts, err := rt.BindMountsByLabels(t.Context(), labels, true, writable)
		want := []BindMount{{Source: "/a", Stopped: true, Container: "000000000000"}, {Source: "/z", Stopped: true, Container: "000000000000"}}
		if writable {
			want = want[1:]
		}
		if err != nil || !reflect.DeepEqual(mounts, want) {
			t.Fatalf("writable=%v: %v, %v", writable, mounts, err)
		}
	}
	commands, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(commands), "inspect --type container --format") != 6 || !strings.Contains(string(commands), "ps -q --no-trunc -a --filter label=a --filter label=z=two") {
		t.Fatalf("inventory did not use sorted filters and three bounded batches per call: %s", commands)
	}
}

func TestDockerBindInventoryRefusesIncompleteObservation(t *testing.T) {
	id := strings.Repeat("a", 64)
	valid := mountRecord(id, `[{"Type":"bind","Source":"/must-not-return","RW":true}]`)
	for _, test := range []struct {
		name    string
		ids     []string
		output  string
		command string
	}{
		{name: "missing", output: ""},
		{name: "duplicate", output: valid + "\n" + valid},
		{name: "wrong identity", output: mountRecord(strings.Repeat("b", 64), "[]")},
		{name: "malformed", output: `{`},
		{name: "trailing JSON", output: valid + `{}`},
		{name: "extra record", output: valid + "\n{}"},
		{name: "extra field", output: strings.TrimSuffix(valid, "}") + `,"Env":"private-canary"}`},
		{name: "missing mounts", output: `{"ID":"` + id + `","Status":"exited"}`},
		{name: "missing status", output: `{"ID":"` + id + `","Mounts":[]}`},
		{name: "unknown status", output: `{"ID":"` + id + `","Status":"unknown","Mounts":[]}`},
		{name: "malformed mounts", output: mountRecord(id, `{}`)},
		{name: "missing writable fact", output: mountRecord(id, `[{"Type":"bind","Source":"/unknown"}]`)},
		{name: "missing bind source", output: mountRecord(id, `[{"Type":"bind","RW":true}]`)},
		{name: "oversized", output: mountRecord(id, `[{"Type":"volume","Source":"`+strings.Repeat("x", 1<<20)+`"}]`)},
		{name: "partial command failure", output: valid, command: "exit 1"},
		{name: "short listed identity", ids: []string{"abc"}, output: valid},
		{name: "duplicate listed identity", ids: []string{id, id}, output: valid},
	} {
		t.Run(test.name, func(t *testing.T) {
			ids := test.ids
			if ids == nil {
				ids = []string{id}
			}
			inspect := "printf '%b\\n' " + strconv.Quote(test.output) + "\nprintf '%s\\n' private-canary >&2\n" + test.command
			rt, _ := mountInventoryFixture(t, ids, inspect)
			mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false)
			if err == nil || mounts != nil || strings.Contains(err.Error(), "private-canary") {
				t.Fatalf("unavailable inventory returned data or private diagnostics: %v, %v", mounts, err)
			}
		})
	}
}

func TestDockerBindInventoryAllowsEmptyAndNullMounts(t *testing.T) {
	for _, ids := range [][]string{nil, {strings.Repeat("a", 64)}} {
		rt, _ := mountInventoryFixture(t, ids, `for id do printf '{"ID":"%s","Status":"exited","Mounts":null}\n' "$id"; done`)
		if mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false); err != nil || len(mounts) != 0 {
			t.Fatalf("complete empty inventory = %v, %v", mounts, err)
		}
	}
}

func TestDockerBindInventoryStreamsMultipleBoundedRecords(t *testing.T) {
	ids := make([]string, 9)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+1)
	}
	// More than the control-call aggregate bound, but each discarded mount record is bounded.
	format := `{"ID":"%s","Status":"exited","Mounts":[{"Type":"volume","Source":"` + strings.Repeat("x", 512<<10) + `"}]}\n`
	rt, _ := mountInventoryFixture(t, ids, "for id do printf '"+format+"' \"$id\"; done")
	if mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false); err != nil || len(mounts) != 0 {
		t.Fatalf("bounded records were incorrectly limited in aggregate: %v, %v", mounts, err)
	}
}

func TestDockerBindInventoryCancellationReturnsNoPartialSources(t *testing.T) {
	id := strings.Repeat("a", 64)
	rt, _ := mountInventoryFixture(t, []string{id}, "printf '%s\\n' '"+mountRecord(id, `[{"Type":"bind","Source":"/partial","RW":true}]`)+"'\nexec sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if mounts, err := rt.BindMountsByLabels(ctx, nil, true, false); err == nil || mounts != nil {
		t.Fatalf("cancelled inventory = %v, %v", mounts, err)
	}
}

func TestDockerBindInventoryRefusesDaemonReplacementDuringObservation(t *testing.T) {
	for _, stage := range []string{"empty enumeration", "enumeration", "inspect"} {
		t.Run(stage, func(t *testing.T) {
			id := strings.Repeat("a", 64)
			rt, _ := mountInventoryFixture(t, nil, "")
			marker := filepath.Join(t.TempDir(), "daemon-replaced")
			t.Setenv("DOCKER_HOST", dockersock.Serve(t, func() (dockersock.Info, error) {
				identity := "daemon-one"
				if _, err := os.Stat(marker); err == nil {
					identity = "daemon-two"
				}
				return dockersock.Info{ID: identity, OSType: "linux", Architecture: "amd64", ServerVersion: "29", KernelVersion: "fixture", SecurityOptions: []string{}}, nil
			}))
			ps := "printf '%s\\n' '" + id + "'"
			inspect := "printf '%s\\n' '" + mountRecord(id, `[{"Type":"bind","Source":"/unproven","RW":true}]`) + "'"
			replace := "touch " + strconv.Quote(marker) + "\n"
			if stage == "inspect" {
				inspect += "\n" + replace
			} else {
				ps = replace + ps
				if stage == "empty enumeration" {
					ps = replace
				}
			}
			script := "#!/bin/sh\ncase \"$*\" in\n*\"ps -q\"*)\n" + ps + "\n;;\n*\"inspect --type container --format\"*)\n" + inspect + "\n;;\nesac\n"
			if err := os.WriteFile(rt.Name, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false); err == nil || mounts != nil || !strings.Contains(err.Error(), "daemon identity changed") {
				t.Fatalf("mixed-daemon inventory accepted: %v, %v", mounts, err)
			}
		})
	}
}

func TestDockerDesktopHostBinds(t *testing.T) {
	const vm, local = "/host_mnt/private/project", "/private/project"
	if got := DockerHostPath("/host_mnt2/private/project"); got != "/host_mnt2/private/project" {
		t.Fatal(got)
	}
	if goruntime.GOOS != "darwin" {
		if got := DockerHostPath(vm); got != vm {
			t.Fatal(got)
		}
		return
	}
	ids := []string{fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)}
	inspect := `printf '{"ID":"%s","Status":"exited","Mounts":[{"Type":"bind","Source":"` + local + `","RW":true}]}
' "$1"
printf '{"ID":"%s","Status":"running","Mounts":[{"Type":"bind","Source":"` + vm + `","RW":true}]}
' "$2"`
	rt, _ := mountInventoryFixture(t, ids, inspect)
	mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, true)
	if err != nil || len(mounts) != 1 || mounts[0].Source != local || mounts[0].Stopped {
		t.Fatalf("shared host path = %v, %v", mounts, err)
	}
}

func TestDockerBindInventoryCoalescesStoppedEvidenceConservatively(t *testing.T) {
	ids := make([]string, 33)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+1)
	}
	for _, status := range []string{"created", "exited", "running", "paused", "restarting", "dead"} {
		for _, position := range []int{0, 32} {
			t.Run(fmt.Sprintf("%s-%d", status, position), func(t *testing.T) {
				inspect := `for id do status=exited; if [ "$id" = '` + ids[position] + `' ]; then status=` + status + `; fi; printf '{"ID":"%s","Status":"%s","Mounts":[{"Type":"bind","Source":"/shared","RW":false}]}\n' "$id" "$status"; done`
				rt, _ := mountInventoryFixture(t, ids, inspect)
				mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false)
				stopped := status == "created" || status == "exited"
				if err != nil || len(mounts) != 1 || mounts[0].Source != "/shared" || mounts[0].Stopped != stopped {
					t.Fatalf("coalesced mount custody = %v, %v", mounts, err)
				}
			})
		}
	}
}

func TestDockerBindInventoryLateBatchFailureReturnsNoSources(t *testing.T) {
	ids := make([]string, 33)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+1)
	}
	inspect := `for id do [ "$id" != '` + ids[32] + `' ] || continue; printf '{"ID":"%s","Status":"exited","Mounts":[{"Type":"bind","Source":"/partial","RW":true}]}\n' "$id"; done`
	rt, _ := mountInventoryFixture(t, ids, inspect)
	if mounts, err := rt.BindMountsByLabels(t.Context(), nil, true, false); err == nil || mounts != nil {
		t.Fatalf("late incomplete batch returned partial authority: %v, %v", mounts, err)
	}
}

// Other sessions and test suites start and remove Compose containers all the time, so one can go
// between the listing and its inspect: docker inspect then fails and has no record of it, and every
// launch that checked service writers failed with "container mount inventory is incomplete". A
// container the listing, run again, no longer shows is gone and binds nothing. One it still shows,
// a re-listing that fails, or a record missing without a failed inspect still fails closed.
func TestBindInventorySkipsAContainerRemovedBeforeItsInspect(t *testing.T) {
	live, gone := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, path := range []string{"pinned daemon", "plain CLI"} {
		for _, tc := range []struct {
			name, relist, inspectExit string
			skipped                   bool
		}{
			{name: "provably gone", relist: "printf '%s\\n' " + live, inspectExit: "exit 1", skipped: true},
			{name: "still listed", relist: "printf '%s\\n%s\\n' " + live + " " + gone, inspectExit: "exit 1"},
			{name: "re-listing failed", relist: "echo 'daemon query broke' >&2; exit 42", inspectExit: "exit 1"},
			{name: "no failed inspect", relist: "printf '%s\\n' " + live, inspectExit: "exit 0"},
		} {
			if path == "plain CLI" && tc.inspectExit == "exit 0" {
				continue // a plain inspect asks per container, so a missing record is always a failed one
			}
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				rt, _ := mountInventoryFixture(t, nil, "")
				all := path == "pinned daemon" // a pinned listing of stopped ones batches through the bound daemon
				listed := filepath.Join(t.TempDir(), "listed")
				record := `{"ID":"` + live + `","Status":"running","Mounts":[{"Type":"bind","Source":"/live","RW":true}]}`
				script := "#!/bin/sh\ncase \"$*\" in\n*\"ps -q\"*)\n" +
					"if [ -e " + strconv.Quote(listed) + " ]; then " + tc.relist + "; else : > " + strconv.Quote(listed) + "; printf '%s\\n%s\\n' " + live + " " + gone + "; fi ;;\n" +
					"*\"inspect --type container --format\"*) printf '%s\\n' '" + record + "'; echo 'Error: No such container: " + gone + "' >&2; " + tc.inspectExit + " ;;\n" +
					"*\"inspect --format \"*\" " + live + "\") printf '%s\\n' '{\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"/live\",\"RW\":true}],\"Requested\":null}' ;;\n" +
					"*\"inspect --format \"*\" " + gone + "\") echo 'Error: No such object: " + gone + "' >&2; exit 1 ;;\n" +
					"*) exit 99 ;;\nesac\n"
				if err := os.WriteFile(rt.Name, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				mounts, err := rt.BindMountsByLabels(t.Context(), nil, all, true)
				if tc.skipped {
					if err != nil || len(mounts) != 1 || mounts[0].Source != "/live" {
						t.Fatalf("mounts = %v, %v; want the live container's bind and the removed one skipped", mounts, err)
					}
					return
				}
				if err == nil || mounts != nil {
					t.Fatalf("an unproven disappearance = %v, %v; want an error and no mounts", mounts, err)
				}
			})
		}
	}
}
