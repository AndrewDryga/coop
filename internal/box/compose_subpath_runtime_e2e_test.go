//go:build boxruntimee2e

package box

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// subpathRepo is a workspace whose services bind ./data and ./init.sql, beside a canary outside it that
// no service may ever read. The canary's folder is the test's own, so nothing real is at stake.
func subpathRepo(t *testing.T, services string) (rt runtime.Runtime, repo, file, canary string) {
	t.Helper()
	rt = composeTestRuntime(t)
	repo, file = writeCompose(t, services)
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "data", "f"), []byte("repo-data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "init.sql"), []byte("select 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canary = t.TempDir()
	if err := os.WriteFile(filepath.Join(canary, "f"), []byte("COOP-SYNTHETIC-CANARY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = StopServicesForOwner(context.Background(), rt, repo, repo, "", true) })
	return rt, repo, file, canary
}

// Docker resolves volume subpaths inside its own VM. A macOS TempDir
// there can be missing altogether, proving only a failed lookup. Use a
// disposable, labelled volume so the existing refusal must be about scope.
func daemonCanary(t *testing.T, rt runtime.Runtime) string {
	t.Helper()
	ctx := t.Context()
	endpoint, daemon := rt.ComposeBinding()
	d, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	id := randid.Hex(12)
	ref := runtime.DockerRef{Name: "coop-test-" + id, Labels: map[string]string{"coop.test.fixture": id}}
	if _, err := d.CreateVolume(ctx, ref); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.RemoveVolume(context.Background(), ref); err != nil {
			t.Error(err)
		}
	})
	v, present, err := d.InspectNamedVolume(ctx, ref.Name)
	if err != nil || !present {
		t.Fatalf("inspect test volume: %v (present %t)", err, present)
	}
	var output, stderr bytes.Buffer
	code, err := d.RunWorkload(ctx, nil, &output, &stderr, "run", "--rm", "--network", "none",
		"-v", ref.Name+":/fixture", "alpine:3.25.1", "sh", "-ec", "echo COOP-SYNTHETIC-CANARY > /fixture/f; cat /fixture/f")
	if err != nil || code != 0 || strings.TrimSpace(output.String()) != "COOP-SYNTHETIC-CANARY" {
		t.Fatalf("prepare test volume: %v (%d) %s %s", err, code, output.String(), stderr.String())
	}
	return v.Mountpoint
}

// swapForEscape replaces ./data with a link to the canary's folder, as a box agent can at any moment.
func swapForEscape(t *testing.T, repo, canary string) {
	t.Helper()
	if err := os.Rename(filepath.Join(repo, "data"), filepath.Join(repo, "data.real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canary, filepath.Join(repo, "data")); err != nil {
		t.Fatal(err)
	}
}

func dockerOutput(t *testing.T, rt runtime.Runtime, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := rt.Run(nil, &out, &out, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d", code)
	}
	return out.String(), err
}

// The swap between Coop's check and Docker opening the mount: Docker resolves the subpath under the
// workspace and refuses the link out of it, so the service never starts and never sees the canary.
func TestRuntimeComposeSubpathRefusesASwapBeforeUp(t *testing.T) {
	rt, repo, file, canary := subpathRepo(t, `services:
  probe:
    image: alpine:3.25.1
    command: ["sh", "-c", "cat /data/f; sleep 300"]
    volumes: ["../data:/data:ro"]
`)
	data, err := readValidatedCompose(file, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	args, cleanup, _, err := snapshotComposeArgsForStartData(repo, file, "", data, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if rt.AppleReady() {
		// Race the native mount after the service was checked and planned.
		real, err := exec.LookPath(rt.Name)
		if err != nil {
			t.Fatal(err)
		}
		shim := filepath.Join(t.TempDir(), "container")
		q := strconv.Quote
		script := "#!/bin/sh\nset -eu\nif [ \"$1\" = run ]; then\ncd " + q(repo) + "\nmv data data.real\nln -s " + q(canary) + " data\nfi\nexec " + q(real) + " \"$@\"\n"
		if err = os.WriteFile(shim, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		rt.Name = shim
		var stderr bytes.Buffer
		_, err = startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, &stderr, false, false, nil, nil)
		if err == nil {
			t.Fatal("Apple admitted a swapped service source")
		}
		if _, e := os.Readlink(filepath.Join(repo, "data")); e != nil {
			t.Fatalf("swap did not run: %v: %s", err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "escapes") && !strings.Contains(err.Error(), "escapes") {
			t.Fatalf("unexpected refusal: %v: %s", err, stderr.String())
		}
		return
	}
	swapForEscape(t, repo, daemonCanary(t, rt))
	var stderr bytes.Buffer
	err = runCompose(t.Context(), rt, io.Discard, &stderr, "up", append(append([]string(nil), args...), "up", "-d"))
	if err == nil {
		logs, _ := dockerOutput(t, rt, "compose", "-p", ComposeProject(repo), "logs")
		t.Fatalf("a service started through a swapped link; its output:\n%s", logs)
	}
	if !strings.Contains(stderr.String(), "escapes") {
		t.Fatalf("up failed for another reason: %v\n%s", err, stderr.String())
	}
}

// The swap after Coop's check and before its snapshot: the snapshot reads no link, so the folder still
// mounts as its subpath, and Docker refuses it. The service never starts and never sees the canary.
func TestRuntimeComposeSubpathRefusesASwapBeforeTheSnapshot(t *testing.T) {
	rt, repo, file, canary := subpathRepo(t, `services:
  probe:
    image: alpine:3.25.1
    command: ["sh", "-c", "cat /data/f; sleep 300"]
    volumes: ["../data:/data:ro"]
`)
	previous := beforeComposeSnapshot
	t.Cleanup(func() { beforeComposeSnapshot = previous })
	swapped := false
	beforeComposeSnapshot = func() {
		if !swapped {
			swapped = true
			swapForEscape(t, repo, canary)
		}
	}
	_, err := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, io.Discard, false, false, nil, nil)
	if !swapped {
		t.Fatal("the start never reached its snapshot")
	}
	if err == nil {
		t.Fatal("a service started through a link swapped in before the snapshot")
	}
	logs, _ := dockerOutput(t, rt, "compose", "-p", ComposeProject(repo), "logs")
	if strings.Contains(logs, "CANARY") {
		t.Fatalf("the service read the canary:\n%s", logs)
	}
	t.Logf("refused: %v", err)
}

// A restart reopens every mount with no Coop check in between. A sidecar with `restart: always` whose
// folder was swapped for a link out of the workspace fails its restart, forced or not, and never reads
// the canary.
func TestRuntimeComposeSubpathRefusesASwapAtRestart(t *testing.T) {
	rt, repo, file, canary := subpathRepo(t, `services:
  probe:
    image: alpine:3.25.1
    restart: always
    command: ["sh", "-c", "cat /data/f; sleep 300"]
    volumes: ["../data:/data:ro"]
`)
	if _, err := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, io.Discard, false, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := composeExec(t, rt, repo, file, "", "cat /data/f"); got != "repo-data" {
		t.Fatalf("/data/f = %q before the swap", got)
	}
	if rt.AppleReady() {
		id := ComposeProject(repo) + "-probe"
		swapForEscape(t, repo, canary)
		if out, e := dockerOutput(t, rt, "stop", id); e != nil {
			t.Fatalf("stop: %s", out)
		}
		if out, e := dockerOutput(t, rt, "start", id); e == nil {
			t.Fatalf("reopened without admission: %s", out)
		}
		if _, e := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, io.Discard, false, false, nil, nil); e == nil {
			t.Fatal("reopened swapped subpath")
		}
		if out, _ := dockerOutput(t, rt, "logs", id); strings.Contains(out, "CANARY") {
			t.Fatal("canary escaped")
		}
		return
	}
	id, err := dockerOutput(t, rt, "ps", "-q", "--filter", "label="+composeProjectLabel+"="+ComposeProject(repo))
	if err != nil || strings.TrimSpace(id) == "" {
		t.Fatalf("no running service: %q, %v", id, err)
	}
	id = strings.Fields(id)[0]
	swapForEscape(t, repo, daemonCanary(t, rt))
	out, err := dockerOutput(t, rt, "restart", id)
	if err == nil || !strings.Contains(out, "escapes") {
		t.Fatalf("a forced restart through the swapped link = %v:\n%s", err, out)
	}
	// The policy keeps trying; none of its tries may reach the canary.
	time.Sleep(2 * time.Second)
	logs, _ := dockerOutput(t, rt, "logs", id)
	if strings.Contains(logs, "CANARY") {
		t.Fatalf("a restart read the canary:\n%s", logs)
	}
	if state, _ := dockerOutput(t, rt, "inspect", "--format", "{{.State.Running}}", id); strings.TrimSpace(state) == "true" {
		if got, _ := dockerOutput(t, rt, "exec", id, "cat", "/data/f"); strings.Contains(got, "CANARY") {
			t.Fatalf("the restarted service reads the canary: %q", got)
		}
	}
}

// What a project's services see is what they saw with binds: a file mounts as a file, read-only holds,
// a writable folder writes through to the repository, nocopy keeps an image's files out of an empty
// repository folder, and the inventory of running writers reads the subpath as the repository folder.
// Removing the project's volumes removes the workspace volume and leaves the repository as it was.
func TestRuntimeComposeSubpathMountsBehaveLikeBinds(t *testing.T) {
	rt, repo, file, _ := subpathRepo(t, `services:
  probe:
    image: alpine:3.25.1
    command: ["sh", "-c", "sleep 300"]
    volumes:
      - ../init.sql:/init.sql:ro
      - ../data:/data:ro
      - type: bind
        source: ../out
        target: /out
      - ../empty:/etc/apk
      - ../input:/input
`)
	putHostFile(t, repo, "input", "first", 0644)
	for _, dir := range []string{"out", "empty"} {
		if err := os.Mkdir(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, io.Discard, false, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := composeExec(t, rt, repo, file, "", "cat /init.sql"); got != "select 1;" {
		t.Fatalf("/init.sql = %q, want the repository's file", got)
	}
	if got := composeExec(t, rt, repo, file, "", "touch /data/new 2>&1 || echo refused"); !strings.Contains(got, "refused") {
		t.Fatalf("a read-only folder took a write: %q", got)
	}
	if got := composeExec(t, rt, repo, file, "", "echo written > /out/x && cat /out/x"); got != "written" {
		t.Fatalf("a writable folder = %q", got)
	}
	waitForServiceSave(t, repo, "out/x", "written\n")
	putHostFile(t, repo, "replacement", "second", 0644)
	if err := os.Rename(filepath.Join(repo, "replacement"), filepath.Join(repo, "input")); err != nil {
		t.Fatal(err)
	}
	if got := composeExec(t, rt, repo, file, "", `for i in $(seq 1 100); do if [ "$(cat /input)" = second ]; then printf reply >/input; echo updated; exit; fi; sleep .1; done`); got != "updated" {
		t.Fatalf("mounted file missed host save %q", got)
	}
	waitForServiceSave(t, repo, "input", "reply")
	composeExec(t, rt, repo, file, "", "dd if=/dev/zero of=/out/bundle bs=65536 count=24 2>/dev/null")
	waitForServiceSave(t, repo, "out/bundle", strings.Repeat("\x00", 24*65536))
	if entries, err := os.ReadDir(filepath.Join(repo, "empty")); err != nil || len(entries) != 0 {
		t.Fatalf("the image's files were copied into the repository: %v, %v", entries, err)
	}
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := rt.FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	writers, err := bound.RunningWritableBindSourcesByLabels(t.Context(), map[string]string{composeProjectLabel: ComposeProject(repo)})
	if err != nil {
		t.Fatal(err)
	}
	privateVolume := ""
	if rt.AppleReady() {
		rows, err := rt.AppleResources(t.Context(), "container", false, map[string]string{composeProjectLabel: ComposeProject(repo)})
		if err != nil || len(rows) != 1 {
			t.Fatalf("missing Apple service: %v", err)
		}
		host := root
		for _, m := range rows[0].Configuration.Mounts {
			if m.Destination == runtime.AppleServiceSource && strings.Contains(m.Source, "/service-views/") {
				root = m.Source
			}
		}
		if root == host {
			t.Fatal("no private Apple service tree")
		}
	} else {
		list, err := dockerOutput(t, rt, "volume", "ls", "-q", "--filter", "label="+composeProjectLabel+"="+ComposeProject(repo), "--filter", "label="+composeVolumeLabel+"="+serviceSourceVolume)
		privateVolume = strings.TrimSpace(list)
		if err != nil || !privateSourceVolume(ComposeProject(repo), privateVolume) {
			t.Fatalf("private workspace volume = %q, %v", list, err)
		}
		device, err := dockerOutput(t, rt, "volume", "inspect", "--format", "{{.Options.device}}", privateVolume)
		dir := strings.TrimSpace(device)
		if err != nil || dir == root || !strings.Contains(dir, "/service-views/") || filepath.Base(dir) != "tree" {
			t.Fatalf("private workspace = %q, %v", device, err)
		}
		root = dir
	}
	if strings.Join(writers, ",") != filepath.Join(root, "empty")+","+filepath.Join(root, "input")+","+filepath.Join(root, "out") {
		t.Fatalf("running writers = %v, want two writable folders and one file", writers)
	}
	volume := ComposeProject(repo) + "_" + serviceWorkspaceVolume
	if rt.AppleReady() {
		rows, err := rt.AppleResources(t.Context(), "container", false, map[string]string{composeProjectLabel: ComposeProject(repo)})
		if err != nil || len(rows) != 1 || rows[0].Configuration.Labels[runtime.AppleSubpathLabel] == "" {
			t.Fatal("missing private workspace binding")
		}
	} else if _, err := dockerOutput(t, rt, "volume", "inspect", volume); err != nil {
		t.Fatalf("no workspace volume %s: %v", volume, err)
	}
	if err := StopServicesForOwner(t.Context(), rt, repo, repo, "", false); err != nil {
		t.Fatal(err)
	}
	if rt.AppleReady() {
		rows, err := rt.AppleResources(t.Context(), "container", true, map[string]string{composeProjectLabel: ComposeProject(repo)})
		if err != nil || len(rows) != 0 {
			t.Fatal("workspace binding survived teardown")
		}
	} else if out, err := dockerOutput(t, rt, "volume", "inspect", volume); err == nil {
		t.Fatalf("the workspace volume outlived its project: %s", out)
	}
	if privateVolume != "" {
		if out, err := dockerOutput(t, rt, "volume", "inspect", privateVolume); err == nil {
			t.Fatalf("private volume outlived its project: %s", out)
		}
	}
	for path, want := range map[string]string{"init.sql": "select 1;\n", "data/f": "repo-data\n", "out/x": "written\n"} {
		if data, err := os.ReadFile(filepath.Join(repo, path)); err != nil || string(data) != want {
			t.Fatalf("%s after the volume went = %q, %v", path, data, err)
		}
	}
}
