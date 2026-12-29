package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
)

// stopHarness is a project with a container runtime that lists the containers named in its
// "containers" file and logs every call, and an app that stops boxes in it.
type stopHarness struct {
	repo, dir string
	a         *app
}

func newStopHarness(t *testing.T) stopHarness {
	t.Helper()
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$*\" >> " + shellword.Quote(filepath.Join(dir, "calls")) +
		"\nif [ \"$1\" = ps ]; then cat " + shellword.Quote(filepath.Join(dir, "containers")) + " 2>/dev/null; fi\nexit 0\n"
	if err := os.WriteFile(docker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: docker}, rtSet: true}
	a.cfg.RepoOverride = repo
	return stopHarness{repo: repo, dir: dir, a: a}
}

func (h stopHarness) calls(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(body)
}

// record publishes a box's record, then names pid and token in it as the process that runs the
// box: BeginExecution only ever records the calling process.
func (h stopHarness) record(t *testing.T, role forkspace.ExecutionRole, pid int, token string) forkspace.ExecutionObservation {
	t.Helper()
	record, err := forkspace.BeginExecution(h.repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionACP, Role: role, Workspace: h.repo})
	if err != nil {
		t.Fatal(err)
	}
	path := forkspace.ExecutionObservation{Record: record}.Path()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	fields["pid"], fields["token"] = pid, token
	if body, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return h.observation(t, record.ID)
}

func (h stopHarness) observation(t *testing.T, id string) forkspace.ExecutionObservation {
	t.Helper()
	observations, problems := forkspace.Executions(h.repo)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, observation := range observations {
		if observation.Record.ID == id {
			return observation
		}
	}
	t.Fatalf("no record %s", id)
	return forkspace.ExecutionObservation{}
}

func (h stopHarness) records(t *testing.T) int {
	t.Helper()
	observations, problems := forkspace.Executions(h.repo)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return len(observations)
}

// stop runs coop stop and returns its exit code, stdout, stderr and error.
func (h stopHarness) stop(t *testing.T, args ...string) (code int, stdout, stderr string, err error) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, err = h.a.cmdStop(args) })
	})
	return code, stdout, stderr, err
}

// stopChild starts a process that leads its own group, as a box's supervisor does, and returns it
// with the channel its exit arrives on. ignoreTERM makes it one that SIGTERM does not end.
func stopChild(t *testing.T, ignoreTERM bool) (*exec.Cmd, <-chan syscall.WaitStatus) {
	t.Helper()
	script := `echo ready; while :; do sleep 1; done`
	if ignoreTERM {
		script = `trap "" TERM; ` + script
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The trap is set before "ready" is printed, so a signal sent after this read meets it.
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child start = %q, %v", line, err)
	}
	exited := make(chan syscall.WaitStatus, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.Sys().(syscall.WaitStatus)
	}()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	return cmd, exited
}

func stopExitSignal(t *testing.T, exited <-chan syscall.WaitStatus) syscall.Signal {
	t.Helper()
	select {
	case status := <-exited:
		if !status.Signaled() {
			t.Fatalf("the process exited with %d, not by a signal", status.ExitStatus())
		}
		return status.Signal()
	case <-time.After(10 * time.Second):
		t.Fatal("the process still runs")
		return 0
	}
}

func stopStillRuns(t *testing.T, cmd *exec.Cmd, exited <-chan syscall.WaitStatus) {
	t.Helper()
	select {
	case status := <-exited:
		t.Fatalf("the process ended: %v", status)
	case <-time.After(200 * time.Millisecond):
	}
	if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
		t.Fatalf("the process is gone: %v", err)
	}
}

// stopForbidSignals fails the test when coop stop sends any signal but the probe, signal 0.
func stopForbidSignals(t *testing.T) {
	t.Helper()
	real := forkspace.SignalPID
	forkspace.SignalPID = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			t.Errorf("sent signal %v to pid %d", sig, pid)
			return nil
		}
		return real(pid, sig)
	}
	t.Cleanup(func() { forkspace.SignalPID = real })
}

// A running box named by a prefix of its ID gets SIGTERM, and stop ends the record its process
// left.
func TestStopBoxStopsARunningBox(t *testing.T) {
	h := newStopHarness(t)
	cmd, exited := stopChild(t, false)
	observation := h.record(t, forkspace.ExecutionRoleWarm, cmd.Process.Pid, forkspace.ProcStartToken(cmd.Process.Pid))
	if !observation.Running {
		t.Fatalf("the fixture box is not running: %+v", observation)
	}
	id := observation.Record.ID
	code, stdout, stderr, err := h.stop(t, id[:6])
	if code != 0 || err != nil || stdout != "" {
		t.Fatalf("stop = (%d, %v)\nstdout: %s\nstderr: %s", code, err, stdout, stderr)
	}
	if got := stopExitSignal(t, exited); got != syscall.SIGTERM {
		t.Fatalf("the box's process ended by %v; want SIGTERM", got)
	}
	if !strings.Contains(stderr, "Stopping box "+id[:8]+" (acp warm, pid ") || !strings.Contains(stderr, "Stopped box "+id[:8]) ||
		strings.Contains(stderr, "Killing") || strings.Contains(stderr, "Containers removed") {
		t.Fatalf("stderr:\n%s", stderr)
	}
	if n := h.records(t); n != 0 {
		t.Fatalf("%d records left; want none", n)
	}
	if calls := h.calls(t); !strings.Contains(calls, "label="+box.LabelExecution+"="+id) || strings.Contains(calls, "rm -f") {
		t.Fatalf("runtime calls:\n%s", calls)
	}
}

// --kill sends SIGKILL at once, removes the containers the killed process left, and --json prints
// the one result object.
func TestStopBoxKillPrintsJSON(t *testing.T) {
	h := newStopHarness(t)
	container := strings.Repeat("ab", 32)
	if err := os.WriteFile(filepath.Join(h.dir, "containers"), []byte(container+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, exited := stopChild(t, true)
	id := h.record(t, forkspace.ExecutionRoleActive, cmd.Process.Pid, forkspace.ProcStartToken(cmd.Process.Pid)).Record.ID
	code, stdout, stderr, err := h.stop(t, "--kill", id, "--json")
	if code != 0 || err != nil {
		t.Fatalf("stop --kill = (%d, %v)\nstderr: %s", code, err, stderr)
	}
	if got := stopExitSignal(t, exited); got != syscall.SIGKILL {
		t.Fatalf("the box's process ended by %v; want SIGKILL", got)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, stdout)
	}
	want := map[string]any{
		"id": id, "kind": "acp", "role": "active", "pid": float64(cmd.Process.Pid),
		"result": "killed", "containers_removed": float64(1),
	}
	if len(got) != len(want) {
		t.Fatalf("JSON = %v; want the fields of %v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("JSON %s = %v; want %v", key, got[key], value)
		}
	}
	if strings.Contains(stderr, "Stopping") || !strings.Contains(stderr, "Killed box "+id[:8]) || !strings.Contains(stderr, "Containers removed: 1") {
		t.Fatalf("stderr:\n%s", stderr)
	}
	if n := h.records(t); n != 0 {
		t.Fatalf("%d records left; want none", n)
	}
	if calls := h.calls(t); !strings.Contains(calls, "rm -f "+container) {
		t.Fatalf("runtime calls:\n%s", calls)
	}
}

// A process that does not exit on SIGTERM within the grace period is killed.
func TestStopBoxKillsAfterTheGracePeriod(t *testing.T) {
	h := newStopHarness(t)
	grace := stopGrace
	stopGrace = 300 * time.Millisecond
	t.Cleanup(func() { stopGrace = grace })
	cmd, exited := stopChild(t, true)
	id := h.record(t, forkspace.ExecutionRoleActive, cmd.Process.Pid, forkspace.ProcStartToken(cmd.Process.Pid)).Record.ID
	code, stdout, stderr, err := h.stop(t, id, "--json")
	if code != 0 || err != nil || !strings.Contains(stdout, `"result": "killed"`) {
		t.Fatalf("stop = (%d, %v)\nstdout: %s\nstderr: %s", code, err, stdout, stderr)
	}
	if got := stopExitSignal(t, exited); got != syscall.SIGKILL {
		t.Fatalf("the box's process ended by %v; want SIGKILL", got)
	}
	if !strings.Contains(stderr, "Stopping box") || !strings.Contains(stderr, "Killing box") || h.records(t) != 0 {
		t.Fatalf("records left: %d\nstderr:\n%s", h.records(t), stderr)
	}
}

// A record whose process is gone, or whose pid another process now holds, is cleaned without a
// signal: the process that holds the pid keeps running.
func TestStopBoxCleansADeadOwnersRecord(t *testing.T) {
	h := newStopHarness(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	own := forkspace.ProcStartToken(os.Getpid())
	gone := h.record(t, forkspace.ExecutionRoleWarm, dead.Process.Pid, own)
	cmd, exited := stopChild(t, false)
	reused := h.record(t, forkspace.ExecutionRoleWarm, cmd.Process.Pid, own)
	if !gone.Stale || !reused.Stale {
		t.Fatalf("the fixture records are not stale: %+v %+v", gone, reused)
	}
	stopForbidSignals(t)
	for _, observation := range []forkspace.ExecutionObservation{gone, reused} {
		code, stdout, stderr, err := h.stop(t, observation.Record.ID, "--json")
		if code != 0 || err != nil || !strings.Contains(stdout, `"result": "already_gone"`) || !strings.Contains(stderr, "was already gone") {
			t.Fatalf("stop = (%d, %v)\nstdout: %s\nstderr: %s", code, err, stdout, stderr)
		}
	}
	if n := h.records(t); n != 0 {
		t.Fatalf("%d records left; want none", n)
	}
	stopStillRuns(t, cmd, exited)
}

// A process whose identity cannot be read, a record another operating system wrote, and the
// process that runs the command are each refused: nothing is signalled and the record stays.
func TestStopBoxRefusesWhatItCannotProve(t *testing.T) {
	h := newStopHarness(t)
	cmd, exited := stopChild(t, false)
	pid := cmd.Process.Pid
	foreignToken := "linux-proc-v2:4026531836:0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f:12345"
	if goruntime.GOOS == "linux" {
		foreignToken = "darwin-kinfo-v1:1700000000.000001"
	}
	foreign := h.record(t, forkspace.ExecutionRoleActive, pid, foreignToken)
	if !foreign.Foreign {
		t.Fatalf("the fixture record is not foreign: %+v", foreign)
	}
	own := h.record(t, forkspace.ExecutionRoleActive, os.Getpid(), forkspace.ProcStartToken(os.Getpid()))
	unreadable := h.record(t, forkspace.ExecutionRoleActive, pid, forkspace.ProcStartToken(pid))
	stopForbidSignals(t)

	code, _, _, err := h.stop(t, foreign.Record.ID)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "was started on") || !strings.Contains(err.Error(), "cannot signal it") {
		t.Fatalf("stop of a foreign record = (%d, %v)", code, err)
	}
	code, _, _, err = h.stop(t, "--kill", own.Record.ID)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "runs this command") {
		t.Fatalf("stop of the command's own process = (%d, %v)", code, err)
	}
	readToken := forkspace.ReadProcStartToken
	forkspace.ReadProcStartToken = func(int) string { return "" }
	t.Cleanup(func() { forkspace.ReadProcStartToken = readToken })
	code, _, _, err = h.stop(t, "--kill", unreadable.Record.ID)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("stop of an unreadable identity = (%d, %v)", code, err)
	}
	forkspace.ReadProcStartToken = readToken

	if n := h.records(t); n != 3 {
		t.Fatalf("%d records left; want all 3", n)
	}
	if calls := h.calls(t); calls != "" {
		t.Fatalf("the runtime was called for a refused box:\n%s", calls)
	}
	stopStillRuns(t, cmd, exited)
}

// The identity can become unreadable after the box was listed: the signal is still refused.
func TestStopBoxRechecksIdentityBeforeEachSignal(t *testing.T) {
	h := newStopHarness(t)
	cmd, exited := stopChild(t, false)
	observation := h.record(t, forkspace.ExecutionRoleActive, cmd.Process.Pid, forkspace.ProcStartToken(cmd.Process.Pid))
	stopForbidSignals(t)
	readToken := forkspace.ReadProcStartToken
	forkspace.ReadProcStartToken = func(int) string { return "" }
	t.Cleanup(func() { forkspace.ReadProcStartToken = readToken })
	var err error
	captureStderr(t, func() { _, err = h.a.stopBox(h.repo, observation, false) })
	if err == nil || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("stopBox = %v; want the unverified refusal", err)
	}
	forkspace.ReadProcStartToken = readToken
	if n := h.records(t); n != 1 {
		t.Fatalf("%d records left; want 1", n)
	}
	stopStillRuns(t, cmd, exited)
}

// An ID that matches no box, a prefix that matches several, a prefix under four characters and a
// missing ID are refusals that list boxes as rows; none picks a box.
func TestStopResolve(t *testing.T) {
	observation := func(id string, role forkspace.ExecutionRole, running bool) forkspace.ExecutionObservation {
		return forkspace.ExecutionObservation{
			Record:  forkspace.ExecutionRecord{ID: id, Kind: forkspace.ExecutionACP, Role: role, StartedAt: time.Now().Add(-3*time.Hour - time.Minute)},
			Running: running, Stale: !running,
		}
	}
	first, second := "abcd1111"+strings.Repeat("0", 24), "abcd1111"+strings.Repeat("1", 24)
	other, stale := "ffff2222"+strings.Repeat("0", 24), "eeee3333"+strings.Repeat("0", 24)
	all := []forkspace.ExecutionObservation{
		observation(first, forkspace.ExecutionRoleActive, true), observation(second, forkspace.ExecutionRoleWarm, true),
		observation(other, forkspace.ExecutionRoleWarm, true), observation(stale, forkspace.ExecutionRoleWarm, false),
	}
	for _, ref := range []string{other, "ffff", "ffff2222", stale, "eeee3"} {
		got, err := stopResolve(all, nil, ref)
		if err != nil || !strings.HasPrefix(got.Record.ID, ref) {
			t.Errorf("stopResolve(%q) = %s, %v", ref, got.Record.ID, err)
		}
	}
	running := []string{"abcd11110  acp  active  3 hours ago", "abcd11111  acp  warm    3 hours ago", "ffff2222   acp  warm    3 hours ago"}
	for _, tc := range []struct {
		ref, headline string
		choices       []string
	}{
		{"abcd", `Box ID "abcd" matches 2 boxes`, running[:2]},
		{"0000", `No box matches "0000"`, running},
		{"fff", `No box matches "fff"`, running},
		{"", `Missing box ID for "coop stop"`, running},
	} {
		_, err := stopResolve(all, nil, tc.ref)
		var usage *ui.UsageError
		if !errors.As(err, &usage) || usage.Headline != tc.headline || strings.Join(usage.Choices, "\n") != strings.Join(tc.choices, "\n") {
			t.Errorf("stopResolve(%q) = %v; want %q with %q", tc.ref, err, tc.headline, tc.choices)
		}
	}
	// With a record that could not be read, a prefix is refused and a full ID still resolves.
	unread := []error{errors.New("bad.json: unreadable")}
	if _, err := stopResolve(all, unread, "ffff"); err == nil || !strings.Contains(err.Error(), "Use a full box ID") {
		t.Errorf("a prefix in an unreadable registry = %v", err)
	}
	if got, err := stopResolve(all, unread, other); err != nil || got.Record.ID != other {
		t.Errorf("a full ID in an unreadable registry = %s, %v", got.Record.ID, err)
	}
}

// Twenty fork loops read apart by their fork, task and age, in aligned columns; a task takes the
// line under its box, and one with a long name is cut to the terminal (80 columns when there is
// none) rather than wrapped. A box with no fork or task is one line.
func TestStopRowsTellBoxesApart(t *testing.T) {
	var boxes []forkspace.ExecutionObservation
	for i := range 20 {
		task := fmt.Sprintf("2026-12-14-task-%02d", i)
		if i == 19 {
			task += "-" + strings.Repeat("with-a-very-long-name-", 4)
		}
		boxes = append(boxes, forkspace.ExecutionObservation{Running: true, Record: forkspace.ExecutionRecord{
			ID: fmt.Sprintf("%08x", i) + strings.Repeat("0", 24), Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleDetachedWorker,
			Fork: &forkspace.Identity{Name: fmt.Sprintf("worker-%d", i)}, Task: &forkspace.ExecutionTaskRef{ID: task},
			StartedAt: time.Now().Add(-time.Duration(i+2) * time.Hour)}})
	}
	boxes = append(boxes, forkspace.ExecutionObservation{Running: true, Record: forkspace.ExecutionRecord{
		ID: "ffffffff" + strings.Repeat("0", 24), Kind: forkspace.ExecutionInteractive, Role: forkspace.ExecutionRoleSandbox, StartedAt: time.Now()}})
	rows := stopRows(boxes, boxes)
	for i, want := range map[int]string{
		0:  "00000000  fork-loop    detached-worker  2 hours ago   fork worker-0",
		1:  "          task 2026-12-14-task-00",
		38: "00000013  fork-loop    detached-worker  21 hours ago  fork worker-19",
		40: "ffffffff  interactive  sandbox          just now",
	} {
		if rows[i] != want {
			t.Errorf("row %d = %q, want %q", i, rows[i], want)
		}
	}
	if got := rows[39]; !strings.HasPrefix(got, "          task 2026-12-14-task-19-with-a-very") || !strings.HasSuffix(got, "…") || utf8.RuneCountInString(got) != 78 {
		t.Errorf("long task row = %q", got)
	}
	if len(rows) != 41 {
		t.Errorf("%d rows:\n%s", len(rows), strings.Join(rows, "\n"))
	}
}

// The command refuses rejected input with exit code 2 and signals nothing.
func TestStopRejectedInput(t *testing.T) {
	h := newStopHarness(t)
	stopForbidSignals(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, `Missing box ID for "coop stop"`},
		{[]string{"0123abcd"}, `No box matches "0123abcd"`},
		{[]string{"--force", "0123abcd"}, `--force`},
		{[]string{"0123abcd", "another"}, `Unexpected argument "another"`},
	} {
		code, stdout, _, err := h.stop(t, tc.args...)
		if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) || stdout != "" {
			t.Errorf("coop stop %v = (%d, %v); want exit 2 with %q", tc.args, code, err, tc.want)
		}
	}
}
