package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// orphanPinsDaemon answers retireOrphanController as a daemon would and notes what it was asked to
// change, in order.
type orphanPinsDaemon struct {
	container  runtime.DockerContainer
	present    bool
	inspectErr error
	inUse      map[string]error // by cgroup parent
	abandonErr error
	inspected  []string
	calls      []string
}

func (d *orphanPinsDaemon) InspectContainer(_ context.Context, ref runtime.DockerRef) (runtime.DockerContainer, bool, error) {
	d.inspected = append(d.inspected, ref.Name)
	return d.container, d.present, d.inspectErr
}

func (d *orphanPinsDaemon) CgroupParentUnused(_ context.Context, parent string) error {
	d.calls = append(d.calls, "unused "+parent)
	return d.inUse[parent]
}

func (d *orphanPinsDaemon) RemoveContainer(_ context.Context, ref runtime.DockerRef) error {
	d.calls = append(d.calls, "remove "+ref.ID)
	return nil
}

func (d *orphanPinsDaemon) abandon(context.Context) error {
	d.calls = append(d.calls, "abandon")
	return d.abandonErr
}

// changes are the calls that change Docker or the kernel.
func (d *orphanPinsDaemon) changes() []string {
	return slices.DeleteFunc(slices.Clone(d.calls), func(call string) bool { return strings.HasPrefix(call, "unused ") })
}

// orphanPinsFixture is a state root whose controller folder is gone, the orphan that bound it, and a
// daemon holding its container, started an hour ago.
func orphanPinsFixture(t *testing.T) (root string, orphan orphanController, parents []string, d *orphanPinsDaemon, now time.Time) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "filesystem-controllers"), 0o700); err != nil {
		t.Fatal(err)
	}
	name := "coop-fs-controller-" + strings.Repeat("a", 32)
	orphan = orphanController{ID: strings.Repeat("1", 64), State: filepath.Join(root, "filesystem-controllers", name+"-x1")}
	now = time.Now()
	d = &orphanPinsDaemon{present: true, container: runtime.DockerContainer{ID: orphan.ID, Name: name + "-controller", State: runtime.DockerContainerState{StartedAt: now.Add(-time.Hour)}}}
	return root, orphan, []string{"/" + name, fsfilter.ControllerSlice(name)}, d, now
}

// An orphan's pins go before its container, after Docker showed nothing under either spelling of its
// cgroup: the container is the only thing that says whose the pins are, and it is not touched before
// the helper finished.
func TestOrphanControllerPinsGoBeforeItsContainer(t *testing.T) {
	_, orphan, parents, d, now := orphanPinsFixture(t)
	if err := retireOrphanController(t.Context(), d, orphan, parents, d.abandon, now); err != nil {
		t.Fatal(err)
	}
	want := []string{"unused " + parents[0], "unused " + parents[1], "abandon", "remove " + orphan.ID}
	if !slices.Equal(d.calls, want) {
		t.Fatalf("calls = %q, want %q", d.calls, want)
	}
	if !slices.Equal(d.inspected, []string{d.container.Name}) {
		t.Fatalf("inspected %q, want only the controller's own container %s", d.inspected, d.container.Name)
	}
}

// Each of these keeps the pins and the container: nothing is stopped, abandoned or removed.
func TestOrphanControllerPinsStayWhenAnythingIsUnproven(t *testing.T) {
	failed := errors.New("daemon failed")
	for name, arrange := range map[string]func(t *testing.T, root string, orphan *orphanController, parents []string, d *orphanPinsDaemon){
		"the state folder exists": func(t *testing.T, _ string, orphan *orphanController, _ []string, _ *orphanPinsDaemon) {
			if err := os.Mkdir(orphan.State, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"the registry cannot be opened": func(t *testing.T, root string, orphan *orphanController, _ []string, _ *orphanPinsDaemon) {
			if os.Getuid() == 0 {
				t.Skip("root reads every folder")
			}
			dir := filepath.Join(root, "filesystem-controllers")
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		},
		"the folder does not name a controller": func(_ *testing.T, _ string, orphan *orphanController, _ []string, _ *orphanPinsDaemon) {
			orphan.State = filepath.Join(filepath.Dir(orphan.State), "coop-fs-controller-"+strings.Repeat("A", 32)+"-x1")
		},
		"an admission record names the controller": func(t *testing.T, root string, orphan *orphanController, _ []string, _ *orphanPinsDaemon) {
			t.Setenv(ServiceStateRootEnv, root)
			writeBoundAdmission(t, t.TempDir(), readyControllerRecord(t, controllerOfDirectory(filepath.Base(orphan.State)), "unix:///fixture.sock"))
			// The records are read beside the removed folder, not under the root this process runs under.
			t.Setenv(ServiceStateRootEnv, t.TempDir())
		},
		"an admission record cannot be read": func(t *testing.T, root string, _ *orphanController, _ []string, _ *orphanPinsDaemon) {
			t.Setenv(ServiceStateRootEnv, root)
			writeUnreadableAdmission(t)
			t.Setenv(ServiceStateRootEnv, t.TempDir())
		},
		"the container is gone": func(_ *testing.T, _ string, _ *orphanController, _ []string, d *orphanPinsDaemon) {
			d.present = false
		},
		"another container holds the name": func(_ *testing.T, _ string, _ *orphanController, _ []string, d *orphanPinsDaemon) {
			d.container.ID = strings.Repeat("2", 64)
		},
		"the container cannot be inspected": func(_ *testing.T, _ string, _ *orphanController, _ []string, d *orphanPinsDaemon) {
			d.inspectErr = failed
		},
		"the controller started minutes ago": func(_ *testing.T, _ string, _ *orphanController, _ []string, d *orphanPinsDaemon) {
			d.container.State.StartedAt = time.Now().Add(-unfinishedCreateSettle + time.Minute)
		},
		"the controller never started": func(_ *testing.T, _ string, _ *orphanController, _ []string, d *orphanPinsDaemon) {
			d.container.State.StartedAt = time.Time{}
		},
		"a container is under its cgroup": func(_ *testing.T, _ string, _ *orphanController, parents []string, d *orphanPinsDaemon) {
			d.inUse = map[string]error{parents[0]: failed}
		},
		"a container is under its slice": func(_ *testing.T, _ string, _ *orphanController, parents []string, d *orphanPinsDaemon) {
			d.inUse = map[string]error{parents[1]: failed}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, orphan, parents, d, now := orphanPinsFixture(t)
			arrange(t, root, &orphan, parents, d)
			if err := retireOrphanController(t.Context(), d, orphan, parents, d.abandon, now); err == nil {
				t.Fatal("the orphan was retired")
			}
			if changes := d.changes(); len(changes) != 0 {
				t.Fatalf("changes = %q, want none", changes)
			}
		})
	}
}

// Pins that stayed still need the container to say whose they are: a helper that refused or failed
// leaves the container as it was.
func TestOrphanControllerKeepsItsContainerUntilThePinsAreGone(t *testing.T) {
	failed := errors.New("failed")
	_, orphan, parents, d, now := orphanPinsFixture(t)
	d.abandonErr = failed
	if err := retireOrphanController(t.Context(), d, orphan, parents, d.abandon, now); !errors.Is(err, failed) {
		t.Fatalf("a failed abandon = %v", err)
	}
	if want := []string{"abandon"}; !slices.Equal(d.changes(), want) {
		t.Fatalf("after a failed abandon, changes = %q, want %q", d.changes(), want)
	}
}

// The registry beside the removed folder is held for the whole retirement, as a launch holds it to
// make a controller there: while another holder has it, nothing is judged or changed.
func TestOrphanControllerRetirementWaitsForTheRegistry(t *testing.T) {
	root, orphan, parents, d, now := orphanPinsFixture(t)
	held, err := filesystemControllerLock(t.Context(), filepath.Join(root, "filesystem-controllers", "registry"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := retireOrphanController(ctx, d, orphan, parents, d.abandon, now); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with the registry held = %v, want the wait to end with the deadline", err)
	}
	if len(d.calls) != 0 {
		t.Fatalf("calls = %q, want none while the registry is held", d.calls)
	}
	held.Close()
	if err := retireOrphanController(t.Context(), d, orphan, parents, d.abandon, now); err != nil {
		t.Fatal(err)
	}
	// A whole state root that is gone has no registry anyone could hold.
	_, orphan, parents, d, now = orphanPinsFixture(t)
	if err := os.RemoveAll(filepath.Dir(orphan.State)); err != nil {
		t.Fatal(err)
	}
	if err := retireOrphanController(t.Context(), d, orphan, parents, d.abandon, now); err != nil {
		t.Fatal(err)
	}
}

// The helper that retires an orphan has no state folder to bind; every other helper binds its own.
func TestFilesystemHelperBindsStateOnlyWhenItHasSome(t *testing.T) {
	stateless := strings.Join((&filesystemAdmission{}).helperOptions(true, filesystemControllerRecord{}), " ")
	if strings.Contains(stateless, "/state") || !strings.Contains(stateless, "/host-bpf") {
		t.Fatalf("options without a state folder = %s", stateless)
	}
	bound := strings.Join((&filesystemAdmission{dir: "/custody"}).helperOptions(true, filesystemControllerRecord{}), " ")
	if !strings.Contains(bound, "/custody") || !strings.Contains(bound, "/state") {
		t.Fatalf("options with a state folder = %s", bound)
	}
}
