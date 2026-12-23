//go:build filesystemruntimee2e

package box

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
)

// A controller whose state folder was removed with the controller still warm, as live tests did
// until 2026-12-23, keeps its guard links pinned after its container is removed. The daily pass
// retires both once the controller is old enough to judge, and never touches a controller whose
// state folder exists.
func TestFilesystemOrphanControllerPinsRuntime(t *testing.T) {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE") == "" {
		t.Skip("requires local Docker qualification and a client image to list pin folders with")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	rt := runtime.Runtime{Name: "docker"}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// warm starts a controller under the state root the environment names and returns its name.
	warm := func() string {
		a, err := prepareFilesystemAdmission(ctx, rt, []string{repo}, [][]string{nil}, nil)
		if err != nil {
			t.Fatal(err)
		}
		name := a.record.Controller.Name
		if err = a.close(); err != nil {
			t.Fatal(err)
		}
		return name
	}
	keptRoot := liveServiceState(t)
	kept := warm()

	orphanRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(ServiceStateRootEnv, orphanRoot)
	orphan := warm()
	// Whatever the sweep leaves of the orphan goes here: no record names it, so nothing else could.
	t.Cleanup(func() { removeOrphanFixture(t, orphan) })
	t.Setenv(ServiceStateRootEnv, keptRoot)
	if orphan == kept {
		t.Fatal("the second state root reused the first one's controller")
	}
	if err = os.RemoveAll(orphanRoot); err != nil {
		t.Fatal(err)
	}
	present := func(name string) (container, pins bool) {
		t.Helper()
		containers, err := filesystemControllerContainers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		folders, err := filesystemControllerPins(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, container = containers[name]
		return container, folders[name]
	}
	if container, pins := present(orphan); !container || !pins {
		t.Fatalf("before the pass the orphan has container=%v pins=%v, want both", container, pins)
	}

	// A controller this young may still be starting, so the pass leaves all of it.
	if _, err = sweepOrphanControllersAt(ctx, rt, time.Now()); err == nil || !strings.Contains(err.Error(), "too recently") {
		t.Fatalf("a pass minutes after the start = %v, want the orphan kept as too recent", err)
	}
	if container, pins := present(orphan); !container || !pins {
		t.Fatalf("a pass minutes after the start left container=%v pins=%v, want both", container, pins)
	}

	// Old enough for the pass; the helper judges the admission cgroups by the VM's own clock.
	later := time.Now().Add(unfinishedCreateSettle + time.Minute)
	if driver, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.CgroupDriver}}").Output(); err != nil {
		t.Fatal(err)
	} else if strings.TrimSpace(string(driver)) == "cgroupfs" {
		// A killed box leaves its admission cgroup under the controller's. One made just now may
		// belong to an admission that is still starting, so the helper keeps everything.
		admission := "coop-fs-" + strings.Repeat("c", 32)
		kept := func(when string) {
			t.Helper()
			if _, err := sweepOrphanControllersAt(ctx, rt, later); err == nil || !strings.Contains(err.Error(), "remove orphan cgroup") {
				t.Fatalf("a pass with %s = %v, want the helper to refuse at the cgroup", when, err)
			}
			if container, pins := present(orphan); !container || !pins {
				t.Fatalf("a pass with %s left container=%v pins=%v, want both", when, container, pins)
			}
		}
		orphanCgroup(t, orphan, `mkdir "$1/$2"`, admission)
		kept("a new admission cgroup")
		// An old one that is not empty cannot be removed, and no pin goes while the cgroup stays.
		const age = `touch -d "1 hour ago" "$1/$2" && echo $(( $(date +%s) - $(stat -c %Y "$1/$2") ))`
		old := func(out string) {
			t.Helper()
			if seconds, err := strconv.Atoi(strings.TrimSpace(out)); err != nil || seconds < 3000 {
				t.Fatalf("the admission cgroup's age reads %q, want about an hour", out)
			}
		}
		old(orphanCgroup(t, orphan, `mkdir "$1/$2/inner" && `+age, admission))
		kept("an admission cgroup that holds another")
		// An old, empty one is removed with the controller's.
		old(orphanCgroup(t, orphan, `rmdir "$1/$2/inner" && `+age, admission))
	}
	removed, err := sweepOrphanControllersAt(ctx, rt, later)
	if err != nil || removed < 1 {
		t.Fatalf("the pass removed %d: %v", removed, err)
	}
	if container, pins := present(orphan); container || pins {
		t.Fatalf("after the pass the orphan has container=%v pins=%v, want neither", container, pins)
	}
	if out := orphanCgroup(t, orphan, `[ -e "$1" ] && echo left || echo gone`, ""); strings.TrimSpace(out) != "gone" {
		t.Fatalf("after the pass the orphan's cgroup is %q, want gone", out)
	}
	if container, pins := present(kept); !container || !pins {
		t.Fatalf("after the pass the recorded controller has container=%v pins=%v, want both", container, pins)
	}
	// The recorded controller still enforces: a launch reuses it rather than starting another.
	if again := warm(); again != kept {
		t.Fatalf("a launch after the pass started controller %s, want the warm %s", again, kept)
	}
}

// orphanCgroup runs script in the Docker VM with $1 the cgroup of the named test controller, which
// must be the one this test orphaned, and $2 argument. It returns what the script printed.
func orphanCgroup(t *testing.T, name, script, argument string) string {
	t.Helper()
	out, err := exec.Command("docker", "run", "--rm", "--pull", "never", "--network", "none", "--user", "0", "--cgroupns", "host", "--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER", "--entrypoint", "sh",
		"--mount", "type=bind,source=/sys/fs/cgroup,target=/cg", os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE"), "-c", script, "sh", "/cg/"+name, argument).CombinedOutput()
	if err != nil {
		t.Fatalf("cgroup of %s: %v: %s", name, err, out)
	}
	return string(out)
}

// removeOrphanFixture removes the named test controller's container, pin folder and cgroup when the
// test failed before the pass did.
func removeOrphanFixture(t *testing.T, name string) {
	defer orphanCgroup(t, name, `rmdir "$1"/*/* "$1"/* "$1" 2>/dev/null; true`, "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	containers, err := filesystemControllerContainers(ctx)
	if err != nil {
		t.Error(err)
		return
	}
	if _, left := containers[name]; left {
		if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", name+"-controller").CombinedOutput(); err != nil {
			t.Errorf("remove the orphan fixture's container: %v: %s", err, out)
		}
	}
	pins, err := filesystemControllerPins(ctx)
	if err != nil {
		t.Error(err)
		return
	}
	if !pins[name] {
		return
	}
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull", "never", "--network", "none", "--user", "0", "--entrypoint", "sh",
		"--mount", "type=bind,source=/sys/fs/bpf,target=/pins", os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE"), "-c", `rm -f "/pins/$1"/* && rmdir "/pins/$1"`, "sh", name).CombinedOutput()
	if err != nil {
		t.Errorf("remove the orphan fixture's pin folder: %v: %s", err, out)
	}
}
