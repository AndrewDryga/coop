//go:build boxruntimee2e

package box

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

const runtimeInitTestImage = "alpine:3.25.1"

func TestRuntimeEntrypointDescendantSupervision(t *testing.T) {
	rt := runtimeInitTestRuntime(t)
	image := buildRuntimeEntrypointImage(t, rt)
	repo := runtimeInitTestRepo(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	PrepareRuntimeState(t, rt, cfg)

	run := func(command string, extra ...string) (int, error) {
		t.Helper()
		return Run(cfg, rt, RunSpec{
			Image: image, Repo: repo, Workdir: "/workspace", Batch: true, Quiet: true,
			Cmd: []string{"sh", "-c", command}, SuperviseDescendants: true, ExtraArgs: extra,
		})
	}

	if rt.AppleReady() {
		t.Run("gate slots survive a killed holder", func(t *testing.T) {
			// Two gates consume the slots. The third must wait for a released
			// socket, then let its own nested command run in that same slot.
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			const command = `set -eu
test -S /tmp/coop-gate.sock
coop-gate-slot sh -c 'touch /tmp/first; exec sleep 75' &
first=$!
coop-gate-slot sh -c 'touch /tmp/second; exec sleep 75' &
second=$!
until test -f /tmp/first && test -f /tmp/second; do sleep .1; done
coop-gate-slot -- coop-gate-slot sh -c 'test "$COOP_GATE_SLOT_HELD" = 1 && exit 17' 2>/tmp/waiting &
third=$!
until grep -q 'Waiting for another gate' /tmp/waiting; do kill -0 "$third" || exit 5; sleep .1; done
kill -KILL "$first"
wait "$first" || :
wait "$third" && exit 6
result=$?
kill -0 "$second" || exit 7
exit "$result"`
			code, err := Run(cfg, rt, RunSpec{
				Ctx: ctx, Image: appleBase(), Repo: repo, Workdir: "/workspace", Cache: true, Batch: true, Quiet: true,
				Cmd: []string{"sh", "-c", command},
			})
			if err != nil || code != 17 {
				t.Fatalf("gate slot handover = exit %d, err %v; want 17", code, err)
			}
		})
	}

	if rt.SupportsRunLimits() {
		t.Run("project ceilings fit the daemon", func(t *testing.T) {
			project := runtimeInitTestRepo(t)
			if err := os.MkdirAll(filepath.Join(project, ".agent"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, ".agent", "project.yaml"), []byte("box:\n  cpus: 1000000\n  memory: 1p\n"), 0644); err != nil {
				t.Fatal(err)
			}
			m := rt.Capacity(t.Context())
			if m.CPUs <= 0 || m.Memory <= 0 {
				t.Fatal("daemon did not report its capacity")
			}
			// Keep one quarter for the host and round to whole MiB.
			want := (m.Memory - m.Memory/4) >> 20 << 20
			var output strings.Builder
			command := fmt.Sprintf(`if test -f /sys/fs/cgroup/memory.max; then
  test "$(cat /sys/fs/cgroup/pids.max)" = 128
  test "$(cat /sys/fs/cgroup/memory.max)" = %d
  awk '4 * $1 == 3 * %d * $2 { ok=1 } END { exit !ok }' /sys/fs/cgroup/cpu.max
else
  test "$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes)" = %d
  cd /sys/fs/cgroup/cpu
  test "$(cat cpu.cfs_quota_us)" = "$((3 * %d * $(cat cpu.cfs_period_us) / 4))"
fi`, want, m.CPUs, want, m.CPUs)
			settings := *cfg
			settings.NoNewPrivileges, settings.Pids = true, "128"
			var report FilesystemReport
			code, err := Run(&settings, rt, RunSpec{Ctx: t.Context(), Image: image, Repo: project,
				OnFilesystemReport: func(r FilesystemReport) { report = r }, Workdir: "/workspace", Batch: true, Quiet: true, Cmd: []string{"sh", "-exc", command}, Stderr: &output})
			if err != nil || code != 0 {
				t.Fatalf("capacity check exit %d, %v\n%s", code, err, output.String())
			}
			t.Logf("%s verified %.2f of %d CPUs and %d of %d bytes", report.Backend, float64(m.CPUs)*0.75, m.CPUs, want, m.Memory)
		})
		t.Run("limited boxes keep separate scratch", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			project := runtimeInitTestRepo(t)
			limited := *cfg
			limited.Memory, limited.CPUs = "512m", "0.5"
			launch := func(command string) error {
				var stdout, stderr strings.Builder
				settings := limited
				code, err := Run(&settings, rt, RunSpec{
					Ctx: ctx, Image: image, Repo: project, Workdir: "/workspace", Batch: true, Quiet: true,
					Cmd: []string{"sh", "-ec", command}, Stdout: &stdout, Stderr: &stderr,
				})
				if err != nil || code != 0 {
					return fmt.Errorf("limited box exit %d, %v\n%s%s", code, err, stdout.String(), stderr.String())
				}
				return nil
			}
			// The sibling owns the same filenames in its private mounts. A
			// shared source marker coordinates the two without networking.
			var siblingErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				siblingErr = launch(`echo sibling > /tmp/coop-test
echo sibling > /dev/shm/coop-test
echo sibling > /tmp/coop-gate/coop-test
echo ready > ready
until test -f full; do sleep .1; done
echo responsive > /dev/shm/progress
cp /dev/shm/progress /tmp/coop-gate/progress
cp /tmp/coop-gate/progress received.tmp && mv received.tmp received
until test -f checked; do sleep .1; done
test "$(cat /tmp/coop-test)" = sibling
test "$(cat /dev/shm/coop-test)" = sibling
test "$(cat /tmp/coop-gate/coop-test)" = sibling`)
			}()
			defer func() {
				cancel()
				<-done
				if siblingErr != nil {
					t.Error(siblingErr)
				}
			}()
			awaitRuntimeInitMarker(t, filepath.Join(project, "ready"), "ready\n")
			if err := launch(`
test ! -e /tmp/coop-test
echo gate > /tmp/coop-test
test ! -e /dev/shm/coop-test
test ! -e /tmp/coop-gate/coop-test
echo gate > /dev/shm/coop-test
echo gate > /tmp/coop-gate/coop-test
test "$(df -Pk /dev/shm | awk 'NR==2 {print $2}')" = 131072
test "$(df -Pk /tmp/coop-gate | awk 'NR==2 {print $2}')" = 131072
if test -f /sys/fs/cgroup/memory.max; then
  test "$(cat /sys/fs/cgroup/memory.max)" = 536870912
  awk '$1 * 2 != $2 { exit 1 }' /sys/fs/cgroup/cpu.max
fi
# Keep both mounts full until the sibling writes to both. Bound each
# attempt even if a runtime reports a misleading mount size.
for mount in /dev/shm /tmp/coop-gate; do
  if dd if=/dev/zero of="$mount/sample" bs=1048576 count=129 2>limit-error; then exit 1; fi
  grep -q "No space left on device" limit-error
  test "$(df -Pk "$mount" | awk 'NR==2 {print $4}')" = 0
done
touch full
until test -f received; do sleep .1; done
test "$(cat received)" = responsive
for mount in /dev/shm /tmp/coop-gate; do
  rm "$mount/sample"
  echo recovered > "$mount/sample"
  test "$(cat "$mount/sample")" = recovered
done
unset TMPDIR GOTMPDIR COOP_GATE_SLOT_HELD
for status in 0 17; do
  result=0
  coop-gate-slot sh -ec '
    case "$TMPDIR" in /tmp/coop-gate-run.*) ;; *) exit 2 ;; esac
    test "$TMPDIR" = "$GOTMPDIR"
    echo "$TMPDIR" > location
    echo ok > "$TMPDIR/sample"
    exit "$1"
  ' sh "$status" || result=$?
  test "$result" = "$status"
  test ! -e "$(cat location)"
done
touch checked`); err != nil {
				t.Fatal(err)
			}
			// Give the sibling time to finish inspecting its own mounts.
			<-done
		})
	}

	t.Run("clean provider exit stays successful", func(t *testing.T) {
		code, err := run("exit 0", "-e", "COOP_DESCENDANT_TIMEOUT=1")
		if err != nil || code != 0 {
			t.Fatalf("clean supervised provider = exit %d, err %v; want exit 0, nil", code, err)
		}
	})

	t.Run("double setsid descendant drains", func(t *testing.T) {
		// Only Coop's explicit ownership marker skips drain; arbitrary background work does not.
		code, err := run("unset COOP_CONSULT_OWNED; setsid setsid sh -c 'sleep 1; echo drained > /workspace/drained' &", "-e", "COOP_DESCENDANT_TIMEOUT=5")
		if err != nil || code != DescendantsDrainedExit {
			t.Fatalf("drained descendant = exit %d, err %v; want exit %d, nil", code, err, DescendantsDrainedExit)
		}
		awaitRuntimeInitMarker(t, filepath.Join(repo, "drained"), "drained\n")
	})

	t.Run("term resistant descendant times out and is killed", func(t *testing.T) {
		code, err := run("setsid setsid sh -c 'trap \"echo term > /workspace/term\" TERM; while :; do sleep 1; done' &", "-e", "COOP_DESCENDANT_TIMEOUT=1")
		if err != nil || code != DescendantsTimedOutExit {
			t.Fatalf("timed-out descendant = exit %d, err %v; want exit %d, nil", code, err, DescendantsTimedOutExit)
		}
		awaitRuntimeInitMarker(t, filepath.Join(repo, "term"), "term\n")
	})

	// A setsid wrapper still detaching with inherited output is real
	// work. Join it and observe the final child before the provider exits.
	awaitDetached := func(marker string) string {
		return fmt.Sprintf("launcher=$!; wait \"$launcher\" || exit 97; i=0; while [ ! -e /workspace/%s ]; do i=$((i+1)); [ \"$i\" -lt %d ] || exit 97; sleep %g; done; ", marker, int(wait.Deadline/wait.Poll), wait.Poll.Seconds())
	}

	// A consult that outlives the provider that asked is coop's OWN work and is already worthless —
	// nothing can read the reply. It must be reaped outright: no drain wait, and no handoff exit
	// (which un-completes a finished task and re-runs it). The marker, not a deadline, is what
	// distinguishes it; consult timeout is unlimited by default, while the provider watchdog
	// separately bounds attempts.
	t.Run("stranded consult is reaped instead of draining", func(t *testing.T) {
		start := time.Now()
		// The provider stamps its own exit, so a slow run can be attributed: the supervision phase
		// (provider exit → container exit, the part this test is about) versus container
		// create/start/teardown under a starved runtime, which the whole-run bound also counts.
		// The consult has coop-consult's shape: a shell started with the marker stays in the provider's
		// session waiting on a peer in a session of its own. The provider exits only once the peer is
		// running: before that the first scan can catch a launcher between fork and exec, whose
		// environment does not show the marker yet, count it as work and hand off (exit 190).
		code, err := run(
			"rm -f /workspace/consult-ready; "+
				"COOP_CONSULT_OWNED=1 sh -c 'setsid sh -c \"trap \\\"\\\" TERM; : > /workspace/consult-ready; while :; do sleep 1; done\" & wait \"$!\"' & "+
				fmt.Sprintf("i=0; while [ ! -e /workspace/consult-ready ]; do i=$((i+1)); [ \"$i\" -lt %d ] || exit 97; sleep %g; done; ", int(wait.Deadline/wait.Poll), wait.Poll.Seconds())+
				"date +%s.%N > /workspace/provider-exit",
			"-e", "COOP_DESCENDANT_TIMEOUT=30",
		)
		finished := time.Now()
		if err != nil || code != 0 {
			t.Fatalf("stranded consult = exit %d, err %v; want exit 0 (reaped, no handoff)", code, err)
		}
		supervision := runtimeInitPhaseSince(t, filepath.Join(repo, "provider-exit"), finished)
		t.Logf("stranded consult: whole run %s, provider exit → container exit %s", finished.Sub(start).Round(time.Millisecond), supervision.Round(time.Millisecond))
		// The supervision itself is TERM → 1s → KILL → one 0.1s rescan: seconds, never the window.
		if supervision > 10*time.Second {
			t.Fatalf("supervision of a coop-owned consult took %s after the provider exited; want it reaped in seconds, not drained", supervision)
		}
		// It must not have sat through the 30s window it would get as agent background work.
		if elapsed := finished.Sub(start); elapsed > 20*time.Second {
			t.Fatalf("a coop-owned consult run took %s, of which supervision was %s — the rest is container create/start/teardown (a starved runtime), not the drain window", elapsed, supervision)
		}
	})

	// A daemon the provider leaves behind, as an Erlang test's `epmd -daemon` does, never exits by
	// itself: it is stopped a few seconds after the provider exits instead of held for the whole drain
	// window, the log names it, and nothing is handed off, so the provider's result stands. A fork
	// idled 15 minutes on epmd and then re-ran a finished task (2026-11-05).
	daemon := "rm -f /workspace/daemon-ready; setsid setsid sh -c 'exec </dev/null >/dev/null 2>&1; exec 3>/workspace/daemon-ready; exec 3>&-; while :; do sleep 1; done' & " +
		awaitDetached("daemon-ready")
	const stopped = "The provider left a daemon running, which never exits by itself — stopping: "
	supervised := func(t *testing.T, command string) (int, string, time.Duration) {
		t.Helper()
		var stderr strings.Builder
		code, err := Run(cfg, rt, RunSpec{
			Image: image, Repo: repo, Workdir: "/workspace", Batch: true, Quiet: true, Stderr: &stderr,
			Cmd: []string{"sh", "-c", command + "date +%s.%N > /workspace/provider-exit"}, SuperviseDescendants: true,
			ExtraArgs: []string{"-e", "COOP_DESCENDANT_TIMEOUT=120"},
		})
		finished := time.Now()
		if err != nil {
			t.Fatalf("supervised run: %v\nstderr:\n%s", err, stderr.String())
		}
		return code, stderr.String(), runtimeInitPhaseSince(t, filepath.Join(repo, "provider-exit"), finished)
	}

	t.Run("detached daemon is stopped instead of drained", func(t *testing.T) {
		code, stderr, supervision := supervised(t, daemon)
		if code != 0 || !strings.Contains(stderr, stopped) {
			t.Fatalf("a daemon left behind = exit %d, stderr:\n%s\nwant exit 0 and %q", code, stderr, stopped)
		}
		// The grace is 10s, then TERM → 1s → KILL and one rescan: well inside the 120s window.
		if supervision > 40*time.Second {
			t.Fatalf("a daemon held the box %s after the provider exited; want it stopped after its grace", supervision)
		}
	})

	t.Run("a daemon stays while real work drains", func(t *testing.T) {
		code, stderr, _ := supervised(t, daemon+"setsid setsid sh -c 'sleep 3; echo worked > /workspace/worked' & ")
		if code != DescendantsDrainedExit || !strings.Contains(stderr, stopped) {
			t.Fatalf("a daemon beside real work = exit %d, stderr:\n%s\nwant exit %d and %q", code, stderr, DescendantsDrainedExit, stopped)
		}
		awaitRuntimeInitMarker(t, filepath.Join(repo, "worked"), "worked\n")
	})

	t.Run("forwarder does not delay a failed provider", func(t *testing.T) {
		start := time.Now()
		command := "exit 7"
		if rt.AppleReady() {
			command = "date +%s.%N > /workspace/forward-exit; exit 7"
		}
		code, err := run(command, "-e", "COOP_FORWARD=45678:missing:45678", "-e", "COOP_DESCENDANT_TIMEOUT=1")
		if err != nil || code != 7 {
			t.Fatalf("failed provider with forwarder = exit %d, err %v; want exit 7, nil", code, err)
		}
		elapsed := time.Since(start)
		// The forwarder cannot affect VM boot. Measure from the provider's
		// exit stamp, with the same deadline as the Docker fixture.
		if rt.AppleReady() {
			elapsed = runtimeInitPhaseSince(t, filepath.Join(repo, "forward-exit"), time.Now())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("forwarder delayed failed provider for %s", elapsed)
		}
	})

	t.Run("failed provider terminates detached descendants", func(t *testing.T) {
		command := "setsid setsid sh -c 'trap \"echo killed > /workspace/failed-killed; exit 0\" TERM; echo ready > /workspace/failed-ready; while :; do sleep 1; done' & " +
			"while [ ! -e /workspace/failed-ready ]; do :; done; exit 7"
		code, err := run(command, "-e", "COOP_DESCENDANT_TIMEOUT=1")
		if err != nil || code != 7 {
			t.Fatalf("failed provider with descendant = exit %d, err %v; want exit 7, nil", code, err)
		}
		awaitRuntimeInitMarker(t, filepath.Join(repo, "failed-killed"), "killed\n")
	})

	for _, reserved := range []int{190, 191} {
		t.Run(fmt.Sprintf("provider cannot spoof handoff %d", reserved), func(t *testing.T) {
			code, err := run(fmt.Sprintf("exit %d", reserved), "-e", "COOP_DESCENDANT_TIMEOUT=1")
			if err != nil || code != 1 {
				t.Fatalf("spoofed reserved exit = %d, %v; want 1", code, err)
			}
		})
	}
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("termination during drain %t", drain), func(t *testing.T) {
			work := runtimeInitTestRepo(t)
			name := fmt.Sprintf("coop-supervisor-signal-%d", time.Now().UnixNano())
			t.Cleanup(func() { _, _ = rt.Run(nil, nil, nil, "rm", "-f", name) })
			command := `trap 'echo terminated > /workspace/terminated; exit 0' TERM; echo ready > /workspace/ready; while :; do sleep 1; done`
			if drain {
				command = "setsid setsid sh -c " + "'" + strings.ReplaceAll(command, "'", "'\\''") + "' &"
			}
			var output strings.Builder
			var attached chan error
			if rt.AppleReady() {
				// Apple exposes the process result on the attached run only.
				attached = make(chan error, 1)
				go func() {
					code, err := rt.Run(nil, &output, &output, "run", "--init", "--name", name, "-e", "COOP_SUPERVISE_DESCENDANTS=1", "-e", "COOP_DESCENDANT_TIMEOUT=120", "-v", work+":/workspace", image, "sh", "-c", command)

					if code != 143 || err != nil {
						attached <- fmt.Errorf("expected exit 143, got %d: %v: %s", code, err, output.String())
						return
					}
					attached <- nil
				}()
			} else {
				code, err := rt.Run(nil, &output, &output, "run", "-d", "--init", "--name", name, "-e", "COOP_SUPERVISE_DESCENDANTS=1", "-e", "COOP_DESCENDANT_TIMEOUT=120", "-v", work+":/workspace", image, "sh", "-c", command)
				if code != 0 || err != nil {
					t.Fatalf("start signal fixture: %d, %v: %s", code, err, output.String())
				}
			}
			awaitRuntimeInitMarker(t, filepath.Join(work, "ready"), "ready\n")
			if drain {
				wait.For(t, "supervisor draining", func() bool {
					var logs strings.Builder
					_, _ = rt.Run(nil, &logs, &logs, "logs", name)
					return strings.Contains(logs.String(), "background work still live")
				})
			}
			if code, err := rt.Run(nil, nil, nil, "kill", "--signal", "TERM", name); code != 0 || err != nil {
				t.Fatalf("signal: %d, %v", code, err)
			}
			awaitRuntimeInitMarker(t, filepath.Join(work, "terminated"), "terminated\n")
			if attached != nil {
				select {
				case err := <-attached:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("Apple VM still running after termination")
				}
				return
			}
			var result strings.Builder
			if code, err := rt.Run(nil, &result, &result, "wait", name); code != 0 || err != nil || strings.TrimSpace(result.String()) != "143" {
				t.Fatalf("wait: %d, %v: %s", code, err, result.String())
			}
		})
	}

}

func TestRuntimeInitReapsKilledOrphan(t *testing.T) {
	rt := runtimeInitTestRuntime(t)
	helper := buildRuntimeInitProbe(t, rt)
	repo := runtimeInitTestRepo(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	PrepareRuntimeState(t, rt, cfg)

	var stderr strings.Builder
	code, err := Run(cfg, rt, RunSpec{
		Image: runtimeInitTestImage, Repo: repo, Workdir: "/workspace",
		Cmd:       []string{"/coop-init-probe", "orphan", "/tmp/coop-orphan-pid"},
		Batch:     true,
		Quiet:     true,
		Stderr:    &stderr,
		ExtraArgs: []string{"-v", helper + ":/coop-init-probe:ro"},
	})
	if err != nil || code != 23 {
		t.Fatalf("orphan probe = exit %d, err %v; want exit 23, nil\nstderr:\n%s", code, err, stderr.String())
	}
}

func TestRuntimeInitForwardsTerminationSignal(t *testing.T) {
	for _, delayedInventory := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed_inventory_%t", delayedInventory), func(t *testing.T) {
			testRuntimeInitForwardsTerminationSignal(t, delayedInventory)
		})
	}
}

func testRuntimeInitForwardsTerminationSignal(t *testing.T, delayedInventory bool) {
	rt := runtimeInitTestRuntime(t)
	inventory := rt
	if delayedInventory {
		// Docker can start the child before publishing its running-container snapshot.
		// Model that ordering by withholding the first inventory response only.
		realRuntime, err := exec.LookPath(rt.Name)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
		seen := quote(filepath.Join(dir, "queried"))
		shim := filepath.Join(dir, "docker")
		script := "#!/bin/sh\nset -eu\nif [ \"$1\" = ps ] && [ ! -f " + seen + " ]; then\n  touch " + seen + "\n  exit 0\nfi\nexec " + quote(realRuntime) + " \"$@\"\n"
		if rt.AppleReady() {
			shim = filepath.Join(dir, "container")
			script = strings.Replace(script, "= ps", "= list", 1)
			script = strings.Replace(script, "exit 0", "echo '[]'; exit 0", 1)
		}
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		inventory.Name = shim
	}
	helper := buildRuntimeInitProbe(t, rt)
	repo := runtimeInitTestRepo(t)
	ready := filepath.Join(repo, "ready")
	received := filepath.Join(repo, "received")
	for _, path := range []string{ready, received} {
		if err := os.WriteFile(path, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	PrepareRuntimeState(t, rt, cfg)
	runID := fmt.Sprintf("runtime-init-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = rt.RemoveByLabel(cleanupCtx, LabelRun, runID)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan struct {
		code int
		err  error
	}, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		code, err := Run(cfg, rt, RunSpec{
			Image: runtimeInitTestImage, Repo: repo, Workdir: "/workspace", Ctx: ctx,
			Cmd:       []string{"/coop-init-probe", "signal", "/workspace/ready", "/workspace/received"},
			RunID:     runID,
			Batch:     true,
			Quiet:     true,
			ExtraArgs: []string{"-v", helper + ":/coop-init-probe:ro"},
		})
		result <- struct {
			code int
			err  error
		}{code: code, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(wait.Deadline):
			t.Error("signal-probe runtime did not finish during cleanup")
		}
	})

	awaitRuntimeInitMarker(t, ready, "ready\n")
	// Child readiness precedes Docker's published running inventory. Wait for both
	// before testing cancellation; runtime errors and unexpected exits still fail.
	wait.For(t, "one running signal-probe container", func() bool {
		select {
		case got := <-result:
			t.Fatalf("signal probe exited before cancellation: exit %d, err %v", got.code, got.err)
		default:
		}
		got := runtimeInitRunningCount(t, inventory, LabelRun, runID)
		if got > 1 {
			t.Fatalf("running box count = %d, want 1", got)
		}
		return got == 1
	})
	cancel()
	select {
	case got := <-result:
		if got.code != -1 || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled run = exit %d, err %v; want -1, context canceled", got.code, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled runtime did not return")
	}
	awaitRuntimeInitMarker(t, received, "term\n")
	if got := runtimeInitRunningCount(t, rt, LabelRun, runID); got != 0 {
		t.Fatalf("canceled box count = %d, want 0", got)
	}
}

func runtimeInitRunningCount(t *testing.T, rt runtime.Runtime, key, value string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ids, err := rt.RunningContainerIDsByLabel(ctx, key, value)
	if err != nil {
		t.Fatalf("query running containers by %s=%s: %v", key, value, err)
	}
	return len(ids)
}

func runtimeInitTestRuntime(t *testing.T) runtime.Runtime {
	t.Helper()
	name := os.Getenv("COOP_RUNTIME")
	if name == "" {
		t.Skip("COOP_RUNTIME is required; run make box-runtime-e2e with Docker")
	}
	rt, err := runtime.Detect(name)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.SupportsInit() {
		t.Fatalf("runtime %q does not have co:op's verified init contract", name)
	}
	if err := rt.EnsureDaemon(); err != nil {
		t.Fatal(err)
	}
	return rt
}

func TestRuntimeInitProbeTarget(t *testing.T) {
	for _, tc := range []struct {
		platform string
		want     string
		wantErr  bool
	}{
		{platform: "linux/amd64", want: "amd64"},
		{platform: " linux/arm64\n", want: "arm64"},
		{platform: "darwin/arm64", wantErr: true},
		{platform: "linux/amd64/v3", wantErr: true},
		{platform: "linux/", wantErr: true},
	} {
		got, err := runtimeInitProbeArchitecture(tc.platform)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("runtimeInitProbeArchitecture(%q) = %q, %v; want %q, error %v",
				tc.platform, got, err, tc.want, tc.wantErr)
		}
	}
}

// runtimeInitPhaseSince reads a `date +%s.%N` stamp the provider wrote inside the box and returns
// how long after it the host observed the container gone. Host and box share wall-clock time.
func runtimeInitPhaseSince(t *testing.T, marker string, until time.Time) time.Duration {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("provider exit stamp: %v", err)
	}
	stamp, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil {
		t.Fatalf("provider exit stamp %q: %v", data, err)
	}
	sec, frac := math.Modf(stamp)
	return until.Sub(time.Unix(int64(sec), int64(frac*1e9)))
}

func buildRuntimeInitProbe(t *testing.T, rt runtime.Runtime) string {
	t.Helper()
	arch := runtimeInitTestImageArchitecture(t, rt)
	path := filepath.Join(t.TempDir(), "coop-init-probe")
	cmd := exec.Command("go", "build", "-trimpath", "-o", path, "./testdata/initprobe")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build init probe: %v\n%s", err, output)
	}
	return path
}

func buildRuntimeEntrypointImage(t *testing.T, rt runtime.Runtime) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "coop-entry"), []byte(entrypointScript(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, "coop-supervise"), "./supervisor")
	helper.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtimeInitTestImageArchitecture(t, rt))
	if output, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("build supervisor: %v\n%s", err, output)
	}
	dockerfile := "FROM alpine:3.25.1\nRUN apk add --no-cache util-linux socat\nCOPY coop-entry /usr/local/bin/coop-entry\nCOPY coop-supervise /usr/local/libexec/coop-supervise\nENTRYPOINT [\"/usr/local/bin/coop-entry\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	image := fmt.Sprintf("coop-entry-runtime-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if rt.AppleReady() {
			_ = rt.RemoveImage(context.Background(), image)
		} else {
			_, _ = rt.Run(nil, nil, nil, "image", "rm", "-f", image)
		}
	})
	var stdout, stderr strings.Builder
	code, err := rt.Run(nil, &stdout, &stderr, "build", "-t", image, dir)
	if err != nil || code != 0 {
		t.Fatalf("build entrypoint runtime image = exit %d, err %v\n%s%s", code, err, stdout.String(), stderr.String())
	}
	return image
}

func runtimeInitTestImageArchitecture(t *testing.T, rt runtime.Runtime) string {
	t.Helper()
	if rt.AppleReady() {
		if rt.ImageID(runtimeInitTestImage) == "" {
			if code, err := rt.Run(nil, nil, nil, "image", "pull", runtimeInitTestImage); err != nil || code != 0 {
				t.Fatalf("pull Apple test image: %v (%d)", err, code)
			}
		}
		return "arm64"
	}
	inspect := func() (int, string, string, error) {
		var stdout, stderr strings.Builder
		code, err := rt.Run(nil, &stdout, &stderr,
			"image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", runtimeInitTestImage)
		return code, stdout.String(), stderr.String(), err
	}

	code, platform, stderr, err := inspect()
	if err != nil {
		t.Fatalf("inspect runtime test image: %v", err)
	}
	if code != 0 {
		var stdout strings.Builder
		var pullStderr strings.Builder
		code, err = rt.Run(nil, &stdout, &pullStderr, "pull", runtimeInitTestImage)
		if err != nil || code != 0 {
			t.Fatalf("pull runtime test image = exit %d, err %v\n%s%s",
				code, err, stdout.String(), pullStderr.String())
		}
		code, platform, stderr, err = inspect()
	}
	if err != nil || code != 0 {
		t.Fatalf("inspect runtime test image = exit %d, err %v\n%s", code, err, stderr)
	}
	arch, err := runtimeInitProbeArchitecture(platform)
	if err != nil {
		t.Fatal(err)
	}
	return arch
}

func runtimeInitProbeArchitecture(platform string) (string, error) {
	platform = strings.TrimSpace(platform)
	osName, arch, ok := strings.Cut(platform, "/")
	if !ok || osName != "linux" || arch == "" || strings.Contains(arch, "/") {
		return "", fmt.Errorf("runtime test image platform %q is not a Linux GOOS/GOARCH pair", platform)
	}
	return arch, nil
}

func runtimeInitTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.Chmod(repo, 0o777); err != nil {
		t.Fatal(err)
	}
	return repo
}

func awaitRuntimeInitMarker(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && string(data) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, err := os.ReadFile(path)
	t.Fatalf("marker %s = %q, %v; want %q", filepath.Base(path), data, err, want)
}
