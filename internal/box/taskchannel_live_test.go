//go:build boxruntimee2e

package box_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Exercise the Docker fallback deliberately as well as the normal launch.
// The default path can itself fall back on hosts without kernel support.
func taskChannelProtections(t *testing.T, run func(*testing.T, runtime.Runtime, bool)) {
	t.Helper()
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	// The test host alone cannot tell two local Docker engines apart.
	// Keep the engine identity out of logs but record the engine and
	// kernel versions beside the protection actually selected below.
	if rt.IsDocker() {
		engine, err := runtime.InspectDocker(t.Context(), rt)
		if err != nil {
			t.Logf("Docker version unavailable: %v", err)
		} else {
			info := engine.Info()
			t.Logf("Docker %s kernel %s (%s/%s)", info.ServerVersion, info.KernelVersion, info.OSType, info.Architecture)
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("default", func(t *testing.T) { run(t, rt, true) })
	if rt.IsDocker() {
		t.Run("mounts", func(t *testing.T) { run(t, rt, false) })
	}
}

func runTaskBox(t *testing.T, cfg *config.Config, rt runtime.Runtime, spec box.RunSpec) (int, error) {
	t.Helper()
	var report box.FilesystemReport
	spec.OnFilesystemReport = func(r box.FilesystemReport) { report = r }
	code, err := box.Run(cfg, rt, spec)
	if err == nil {
		err = taskProtection(t, cfg, rt, report)
	}
	return code, err
}

func taskProtection(t *testing.T, cfg *config.Config, rt runtime.Runtime, report box.FilesystemReport) error {
	t.Helper()
	t.Logf("task workspace protection %q (%s)", report.Backend, report.Reason)
	if report.Backend != "bpf" && report.Backend != "mounts" ||
		!cfg.NoNewPrivileges && report.Backend != "mounts" ||
		report.Backend == "mounts" && (rt.AppleReady() || report.Reason == "") {
		return fmt.Errorf("unexpected task workspace protection %q (%s)", report.Backend, report.Reason)
	}
	return nil
}

func taskChannelFixture(t *testing.T, rt runtime.Runtime, parent string, kernel bool) (*config.Config, string, string) {
	t.Helper()
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	// The Docker binding makes its client folder in Coop's runfiles; a config root of the test's own
	// keeps it out of the developer's.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", BaseImage: box.ManagedBaseRepository}
	box.CleanupMountedTempDir(t, rt, cfg.ConfigDir)
	cfg.NoNewPrivileges = kernel
	if kernel && rt.IsDocker() {
		box.PrepareTaskFilesystemState(t)
	}
	box.PrepareRuntimeState(t, rt, cfg)
	box.ResolveBaseImage(cfg) // coop-box:<definition>, as every launch names it
	if !box.ImageExists(rt, cfg.BaseImage) {
		t.Fatalf("the box image %s is not built (run make build, then ./coop build --egress open)", cfg.BaseImage)
	}

	checkout, _ := gitrepo.New(t)
	box.CleanupMountedTempDir(t, rt, checkout)
	if err := os.WriteFile(filepath.Join(checkout, ".git/info/exclude"), []byte(".coop/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	queue := filepath.Join(repo, parent, "tasks")
	seedChannelTasks(t, queue, "mine", "theirs")
	return cfg, repo, queue
}

func seedChannelTasks(t *testing.T, queue string, ids ...string) {
	t.Helper()
	if err := tasks.ScaffoldStateDirs(queue); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		dir := filepath.Join(queue, tasks.StateInProgress, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Have the channel check the last item and append the evidence.
		body := "---\nid: " + id + "\ntitle: " + id + "\n---\n\n# " + id + "\n\n**Context:** c\n\n**Acceptance criteria:** a\n\n**Approach:** p\n\n## Subtasks\n- [ ] one\n"
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		state := "# State — " + id + "\n\n**Status:** running\n**Done so far:** —\n**Next action:** run the test\n**Traps:** —\n"
		if err := os.WriteFile(filepath.Join(dir, "state.md"), []byte(state), 0o644); err != nil {
			t.Fatal(err)
		}
		// And a log entry of the worker's own.
		if err := os.WriteFile(filepath.Join(dir, "log.md"), []byte("# Log — "+id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTaskChannelLiveInARealBox is the real proof: a coop-box container reaches its task queue
// through the channel — lists the tools, completes its own task, and is refused on a held one —
// under --network none, with no coop binary and no host socket. It needs a built coop-box image
// and a container runtime, so it rides the boxruntimee2e tag like the other live box tests.
// A missing runtime or image fails the target. A skip
// would let the target pass having run nothing.
func TestTaskChannelLiveInARealBox(t *testing.T) {
	taskChannelProtections(t, taskChannelLiveInARealBox)
}

func taskChannelLiveInARealBox(t *testing.T, rt runtime.Runtime, kernel bool) {
	cfg, repo, queue := taskChannelFixture(t, rt, ".agent", kernel)
	image := cfg.BaseImage
	// The loop holds the assignment until it has retired the channel and
	// finalized the archive. A different live worker owns the second task.
	var assigned *tasks.TaskLease
	for _, id := range []string{"mine", "theirs"} {
		item, ok, err := tasks.CurrentTask(queue, id)
		if err != nil || !ok {
			t.Fatalf("read %s: %v", id, err)
		}
		owner := tasks.TaskLeaseOwner{RunID: id, PID: os.Getpid(), Provider: "codex", Target: "codex"}
		var lease *tasks.TaskLease
		if id == "mine" {
			assignment, assignErr := tasks.AssignLoopTaskExcept([]string{queue}, owner, id, nil)
			lease, err = assignment.Lease, assignErr
		} else {
			lease, _, err = tasks.TryTaskLease(queue, item, owner)
		}
		if err != nil || lease == nil {
			t.Fatalf("lease %s: %v", id, err)
		}
		defer lease.Release()
		if id == "mine" {
			assigned = lease
		}
	}
	for _, name := range []string{"artifacts", "tmp", "screenshots"} {
		dir := filepath.Join(queue, tasks.StateInProgress, "mine", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	server, err := taskmcp.New(taskmcp.Authority{OutputLease: assigned, Workspace: repo, QueueRoots: []string{queue}, Assigned: "mine", AssignedRoot: queue})
	if err != nil {
		t.Fatal(err)
	}
	// The box connects with the exact client command the bound MCP snapshot carries, one request
	// per line, and prints the replies. This is what an agent's MCP client does.
	probe := `set -e
[ -S /coop/tasks/mcp.sock ] || { echo "NOSOCKET"; ls -la /coop/tasks; exit 1; }
task=/workspace/.agent/tasks/10_in_progress/mine
test -r "$task/task.md"
test ! -w "$task/task.md"
test ! -w "$task/state.md"
test ! -w /workspace/.agent/tasks/10_in_progress/theirs/log.md
for output in tmp artifacts screenshots; do echo kept > "$task/$output/fixture"; done
exec 3>>"$task/artifacts/fixture"
command -v coop >/dev/null 2>&1 && echo "COOPPRESENT" || echo "NOCOOP"
{
  echo '{"jsonrpc":"2.0","id":"list","method":"tools/list"}'
  echo '{"jsonrpc":"2.0","id":"held","method":"tools/call","params":{"name":"tasks_set_waits_on","arguments":{"id":"theirs","waits_on":"mine"}}}'
  echo '{"jsonrpc":"2.0","id":"outside","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"theirs","entry":"foreign entry"}}}'
  echo '{"jsonrpc":"2.0","id":"state","method":"tools/call","params":{"name":"tasks_update_state","arguments":{"id":"mine","status":"in progress","done_so_far":"Recorded the result","next_action":"complete","traps":"none"}}}'
  echo '{"jsonrpc":"2.0","id":"log","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"Verified the task output."}}}'
  echo '{"jsonrpc":"2.0","id":"check","method":"tools/call","params":{"name":"tasks_set_subtasks","arguments":{"id":"mine","subtasks":[{"text":"one","done":true}]}}}'
  echo '{"jsonrpc":"2.0","id":"done","method":"tools/call","params":{"name":"tasks_complete","arguments":{"id":"mine","unrun_checks":[]}}}'
} | socat -t 5 STDIO UNIX-CONNECT:/coop/tasks/mcp.sock
done=/workspace/.agent/tasks/99_done/mine
# An assigned task keeps its private child mounts after the move.
# Wait for both notes and the saved evidence, not for the mount to vanish.
n=0
while test -e "$task/task.md" || ! test -f "$done/task.md" || ! test -f "$done/tmp/fixture"; do
  test ! -w "$task/task.md"
  test ! -w "$done/task.md"
  test ! -w "$done/artifacts/fixture"
  n=$((n+1))
  if test "$n" -gt 250; then ls -ld "$task/task.md" "$done/task.md" "$done/tmp/fixture" >&2; exit 1; fi
  sleep 0.02
done
test ! -w "$done/task.md"
# A descriptor from before the host move can still reach its private copy.
# A late write must never change the completed task.
if echo late >&3; then echo private-write-accepted; else echo private-write-refused; fi
exec 3>&-
test ! -w "$done/artifacts/fixture"
for output in artifacts screenshots; do test "$(cat "$done/$output/fixture")" = kept; done
echo archive-visible`
	var out, errOut strings.Builder
	started := time.Now()
	code, runErr := runTaskBox(t, cfg, rt, box.RunSpec{
		Image: image, Repo: repo, Workdir: "/workspace", Cmd: []string{"sh", "-c", probe},
		// A successful loop must not wait for the task transport to exit.
		SuperviseDescendants: true, ExtraArgs: []string{"-e", "COOP_DESCENDANT_TIMEOUT=3"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut, TaskTools: server,
	})
	server.Retire()
	assigned.Quiesce()
	if code != 0 || runErr != nil {
		t.Fatalf("supervised task exit=%d: %v\n%s\n%s", code, runErr, errOut.String(), out.String())
	}
	got := out.String()
	switch {
	case strings.Contains(got, "private-write-accepted"):
		t.Log("the old descriptor still wrote to the private copy after the host move")
	case strings.Contains(got, "private-write-refused"):
		t.Log("the runtime refused the old descriptor after the host move")
	default:
		t.Fatal("missing late write result")
	}
	if strings.Contains(got, "Task files could not be refreshed") || strings.Contains(got, "NOSOCKET") || !strings.Contains(got, "NOCOOP") {
		t.Fatalf("task refresh or channel isolation failed:\n%s", got)
	}
	for _, want := range []string{`"tasks_complete"`, "held by another live process", "assigned mine and changes only that task", "moved to 99_done/", "archive-visible"} {
		if !strings.Contains(got, want) {
			t.Fatalf("channel reply missing %q:\n%s", want, got)
		}
	}
	// Only the host finalizes the archive once the worker has exited.
	item, ok, err := tasks.CurrentTask(queue, "mine")
	if err != nil || !ok || item.State != tasks.StateDone {
		t.Fatalf("completion: %v %v", item, err)
	}
	if err := tasks.FinalizeQueuedCompletion(tasks.QueuedTask{Root: queue, Item: item}); err != nil {
		t.Fatal(err)
	}
	archived := filepath.Join(queue, tasks.StateDone, "mine")
	for file, want := range map[string]string{
		"state.md":            "Recorded the result",
		"log.md":              "Verified the task output.",
		"task.md":             "[x] one",
		"screenshots/fixture": "kept",
	} {
		body, err := os.ReadFile(filepath.Join(archived, file))
		if err != nil || !strings.Contains(string(body), want) {
			t.Errorf("%s lacks %s: %v", file, want, err)
		}
	}
	if body, err := os.ReadFile(filepath.Join(archived, "artifacts", "fixture")); err != nil || string(body) != "kept\n" {
		t.Errorf("finalized artifact changed after completion: %q, %v", body, err)
	}
	var retained int64
	for _, folder := range []string{"artifacts", "screenshots"} {
		info, err := os.Lstat(filepath.Join(archived, folder, "fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("expected a regular file in %s", folder)
		}
		retained += info.Size()
	}
	t.Logf("batch launch through archive verification %s, retained outputs %d bytes", time.Since(started).Round(time.Millisecond), retained)
	if _, err := os.Lstat(filepath.Join(archived, "tmp")); !os.IsNotExist(err) {
		t.Errorf("tmp still present: %v", err)
	}
	if held, err := os.ReadFile(filepath.Join(queue, tasks.StateInProgress, "theirs", "task.md")); err != nil || strings.Contains(string(held), "waits_on:") {
		t.Fatalf("held task missing or changed after refusal: %v", err)
	}
	if held, err := os.ReadFile(filepath.Join(queue, tasks.StateInProgress, "theirs", "log.md")); err != nil || string(held) != "# Log — theirs\n" {
		t.Fatalf("other task log missing or changed: %v", err)
	}
}

// Keep the exact packaged multi-request client test above. Each handoff
// and claim step below needs just one reply. Read the complete frame and
// check its ID instead of waiting five seconds for a persistent socket to
// close after every successful operation.
const taskReply = `/usr/bin/python3 -c '
import json, socket, sys
request = sys.stdin.buffer.readline()
with socket.socket(socket.AF_UNIX) as client:
    client.settimeout(5)
    client.connect("/coop/tasks/mcp.sock")
    client.sendall(request)
    with client.makefile("rb") as stream:
        reply = stream.readline(4 * 1024 * 1024)
    if not reply.endswith(b"\n") or json.loads(reply)["id"] != json.loads(request)["id"]:
        sys.exit("incomplete or mismatched task reply")
    if b"Task files could not be refreshed" in reply:
        sys.exit("host could not refresh the task view")
    sys.stdout.buffer.write(reply)
'`

// TestTaskChannelPrivateHandoff exercises the production mounts and recovery
// path with two successive owners and an open file in the retired box.
func TestTaskChannelPrivateHandoff(t *testing.T) {
	taskChannelProtections(t, taskChannelPrivateHandoff)
}

func taskChannelPrivateHandoff(t *testing.T, rt runtime.Runtime, kernel bool) {
	const assignment = ".coop/task-executions/11111111111111111111111111111111/22222222222222222222222222222222"
	cfg, repo, queue := taskChannelFixture(t, rt, assignment, kernel)
	outbox := filepath.Join(repo, assignment, "proposals")
	if err := os.Mkdir(outbox, 0755); err != nil {
		t.Fatal(err)
	}
	private := []string{".coop/local", ".coop/task-executions/other/tasks/log", assignment + "/proposals/hidden"}
	for _, rel := range private {
		name := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, rel := range private {
			if data, err := os.ReadFile(filepath.Join(repo, rel)); err != nil || string(data) != "private" {
				t.Errorf("unexpected change in %s: %v", rel, err)
			}
		}
	})
	image := cfg.BaseImage
	const privacy = `set -eu
hidden() {
    if test -n "$(cat "$1" 2>/dev/null || true)"; then echo "read private data: $1" >&2; exit 1; fi
    if (echo changed >>"$1") 2>/dev/null; then echo "wrote private file: $1" >&2; exit 1; fi
}
hidden /workspace/.coop/local
hidden /workspace/.coop/task-executions/other/tasks/log
hidden /workspace/` + assignment + `/proposals/hidden
`
	for _, review := range []bool{true, false} {
		cmd := privacy + `grep -q "id: mine" /workspace/` + assignment + `/tasks/10_in_progress/mine/task.md`
		if review {
			cmd += "\ntest ! -w /workspace/" + assignment + "/tasks/10_in_progress/mine/task.md"
		}
		var stderr strings.Builder
		code, err := runTaskBox(t, cfg, rt, box.RunSpec{Image: image, Repo: repo, Workdir: "/workspace",
			LoopQueues: []string{queue}, RepoReadOnly: review, Cmd: []string{"sh", "-c", cmd},
			Batch: true, Quiet: true, Stderr: &stderr})
		if err != nil || code != 0 {
			t.Fatalf("fork task visibility (review=%v): %d %v %s", review, code, err, stderr.String())
		}
	}
	type run struct {
		cfg    config.Config
		lease  *tasks.TaskLease
		server *taskmcp.Server
	}
	item := func() tasks.Item {
		got, ok, err := tasks.CurrentTask(queue, "mine")
		if !ok || err != nil || got.State != tasks.StateInProgress {
			t.Fatalf("item: %v %v", got, err)
		}
		return got
	}
	begin := func(id string) *run {
		assignment, err := tasks.AssignLoopTaskExcept([]string{queue}, tasks.TaskLeaseOwner{RunID: id, PID: os.Getpid(), Provider: "codex", Target: "codex"}, "mine", nil)
		lease := assignment.Lease
		if err != nil || lease == nil {
			t.Fatalf("assign %s: %v", id, err)
		}
		t.Cleanup(func() {
			if err := lease.Release(); err != nil {
				t.Error(err)
			}
		})
		r := &run{cfg: *cfg, lease: lease}
		r.server, err = taskmcp.New(taskmcp.Authority{OutputLease: lease, ProposalOutbox: outbox, CheckAssignment: lease.CheckAssignment, Workspace: repo, QueueRoots: []string{queue}, Assigned: "mine", AssignedRoot: queue})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.server.Retire)
		return r
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	launch := func(r *run, script string) error {
		var out, stderr strings.Builder
		const pre = privacy + `assignment=/workspace/` + assignment + `
task=$assignment/tasks/10_in_progress/mine
test -r "$task/task.md"
test ! -w "$task/task.md"
test ! -w "$task/log.md"
test ! -w $assignment/tasks/10_in_progress/theirs/log.md
wait_for(){
   for i in $(seq 1 "${2:-1200}"); do if test -f "/workspace/$1"; then return; fi; sleep .05; done
   echo "timeout $1" >&2; exit 1
}
`
		code, err := runTaskBox(t, &r.cfg, rt, box.RunSpec{Ctx: ctx, RunID: randid.Hex(16), Image: image, Repo: repo, Workdir: "/workspace", Cmd: []string{"sh", "-c", pre + script},
			SuperviseDescendants: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &stderr, TaskTools: r.server})
		if err != nil || code != 0 {
			return fmt.Errorf("box run %d %v %s %s", code, err, stderr.String(), out.String())
		}
		return nil
	}
	old := begin("before")
	oldResult := make(chan error, 1)
	go func() {
		oldResult <- launch(old, `
test ! -w $assignment/proposals
echo '{"jsonrpc":"2.0","id":"proposal","method":"tools/call","params":{"name":"tasks_propose","arguments":{"kind":"task","title":"Fork proposal","context":"c","acceptance":"a","approach":"p","subtasks":["s"]}}}' | `+taskReply+` | grep -q 'proposal filed'
grep -q 'Fork proposal' $assignment/proposals/*.json
test ! -w $assignment/proposals/*.json
echo '{"jsonrpc":"2.0","id":"old","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"Earlier work."}}}' | `+taskReply+`
echo earlier > "$task/artifacts/evidence"
exec 3>>"$task/artifacts/evidence"
touch /workspace/ready
# This wait includes a full second launch with every fallback bind on Docker Desktop.
wait_for replacement 3600
echo '{"jsonrpc":"2.0","id":"retired","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"Too late."}}}' | `+taskReply+` | grep -q 'session has ended'
echo late >&3
exec 3>&-
echo old > "$task/tmp/after"
touch /workspace/late
`)
	}()
	joined := false
	defer func() {
		if !joined {
			cancel()
			if err := <-oldResult; err != nil {
				t.Error(err)
			}
		}
	}()
	limit := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "ready")); err == nil {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("first assignment timed out")
		}
		select {
		case err := <-oldResult:
			joined = true
			t.Fatalf("first worker exited before handoff: %v", err)
		case <-time.After(40 * time.Millisecond):
		}
	}
	if l, _, err := tasks.TryTaskLease(queue, item(), tasks.TaskLeaseOwner{RunID: "after", PID: os.Getpid(), Provider: "codex", Target: "codex"}); err != nil || l != nil {
		if l != nil {
			l.Release()
		}
		t.Fatalf("second assignment should wait till release: %v", err)
	}
	old.server.Retire()
	if err := old.lease.Release(); err != nil {
		t.Fatal(err)
	}
	next := begin("after")
	if err := launch(next, `
grep -q 'Fork proposal' $assignment/proposals/*.json
test ! -w $assignment/proposals/*.json
grep -q 'Earlier work.' "$task/log.md"
test ! -e "$task/artifacts/evidence"
echo current > "$task/artifacts/evidence"
touch /workspace/replacement
wait_for late
test ! -e "$task/tmp/after"
test "$(cat "$task/artifacts/evidence")" = current
echo '{"jsonrpc":"2.0","id":"new","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"New assignment."}}}' | `+taskReply+`
`); err != nil {
		t.Fatal(err)
	}
	err := <-oldResult
	joined = true
	if err == nil || !strings.Contains(err.Error(), "task session ended before its outputs were saved") {
		t.Fatalf("expected private recovery on retirement, got %v", err)
	}
	draft := recoveredTaskDraft(t, err)
	next.server.Retire()
	next.lease.Quiesce()
	saved := filepath.Join(queue, tasks.StateInProgress, "mine")
	if _, err := os.Stat(filepath.Join(saved, "tmp", "after")); !os.IsNotExist(err) {
		t.Fatalf("retired worker tmp reached current task: %v", err)
	}
	for path, want := range map[string]string{
		filepath.Join(draft, "artifacts", "evidence"): "earlier\nlate\n",
		filepath.Join(saved, "artifacts", "evidence"): "current\n",
		filepath.Join(draft, "tmp", "after"):          "old\n",
	} {
		b, err := os.ReadFile(path)
		if err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", path, b, err)
		}
	}
	body, err := os.ReadFile(filepath.Join(queue, tasks.StateInProgress, "mine", "log.md"))
	if err != nil || !strings.Contains(string(body), "Earlier work.") || !strings.Contains(string(body), "New assignment.") || strings.Contains(string(body), "Too late.") {
		t.Fatalf("handoff log: %v %q", err, body)
	}
	t.Log("host denied overlapping owner, retired first channel and reassigned same task; second box read the earlier progress, late output and an old open file remained private")

	if err := next.lease.Release(); err != nil {
		t.Fatal(err)
	}
	// Outside writers do not hold the task lease. Synchronize on the
	// private draft being open, before any publication on worker exit.
	interrupt := func(r *run, signal, script string, act func() error) string {
		t.Helper()
		ready, resume := filepath.Join(repo, signal+"-opened"), filepath.Join(repo, signal+"-resume")
		defer os.Remove(ready)
		defer os.Remove(resume)
		done := make(chan error, 1)
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					done <- fmt.Errorf("worker stopped before opening the artifact")
					return
				case <-time.After(40 * time.Millisecond):
					if _, err := os.Stat(ready); err == nil {
						done <- errors.Join(act(), os.WriteFile(resume, nil, 0600))
						return
					}
				}
			}
		}()
		err := launch(r, "signal="+signal+"\n"+script)
		close(stop)
		if actionErr := <-done; actionErr != nil {
			t.Fatalf("host edit: %v, launch: %v", actionErr, err)
		}
		return recoveredTaskDraft(t, err)
	}
	conflict := begin("conflict")
	evidence := filepath.Join(saved, "artifacts", "evidence")
	draft = interrupt(conflict, "edit", `
grep -qx current "$task/artifacts/evidence"
echo worker > "$task/artifacts/evidence"
touch "/workspace/$signal-opened"
wait_for "$signal-resume"
`, func() error {
		tmp := filepath.Join(saved, "artifacts", "editor-save")
		if err := os.WriteFile(tmp, []byte("editor\n"), 0600); err != nil {
			return err
		}
		return os.Rename(tmp, evidence)
	})
	conflict.server.Retire()
	conflict.lease.Quiesce()
	if err := conflict.lease.Release(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{evidence: "editor\n", filepath.Join(draft, "artifacts", "evidence"): "worker\n"} {
		if data, err := os.ReadFile(name); err != nil || string(data) != want {
			t.Fatalf("conflict at %s: %q, %v", name, data, err)
		}
	}
	t.Log("host replaced the same artifact before worker exit, both versions retained")

	// A host move is different from completion through this session.
	// There is no flush before the move, and the worker is still running.
	external := begin("external")
	current := item()
	draft = interrupt(external, "move", `
grep -qx editor "$task/artifacts/evidence"
exec 3>"$task/artifacts/evidence"
echo pending >&3
touch "/workspace/$signal-opened"
wait_for "$signal-resume"
echo late >&3
exec 3>&-
echo unsaved > "$task/tmp/scratch"
`, func() error { return tasks.MoveTaskDir(queue, current, tasks.StateDone) })
	if err := external.lease.CheckAssignment(queue, "mine", tasks.StateDone); err != nil {
		t.Fatalf("archive does not hold the original assignment: %v", err)
	}
	if _, err := os.Lstat(saved); !os.IsNotExist(err) {
		t.Fatalf("worker recreated the old task folder: %v", err)
	}
	archive := filepath.Join(queue, tasks.StateDone, "mine")
	if _, err := os.Stat(filepath.Join(archive, "tmp", "scratch")); !os.IsNotExist(err) {
		t.Fatalf("late scratch reached the archive: %v", err)
	}
	for path, want := range map[string]string{
		filepath.Join(archive, "artifacts", "evidence"): "editor\n",
		filepath.Join(draft, "artifacts", "evidence"):   "pending\nlate\n",
		filepath.Join(draft, "tmp", "scratch"):          "unsaved\n",
	} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", path, b, err)
		}
	}
	t.Log("host moved the active task independently, archive unchanged, unsaved artifact and scratch retained in the private draft")

}

func recoveredTaskDraft(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("worker exited without reporting unsaved output")
	}
	_, recovery, ok := strings.Cut(err.Error(), "task outputs retained in ")
	draft, _, _ := strings.Cut(recovery, ": ")
	if !ok || !strings.HasPrefix(filepath.Base(draft), "coop-task-outputs-draft-") {
		t.Fatalf("missing recovery folder: %v", err)
	}
	return draft
}

// Claim replies commit the lease on the host. A VM may still cache an
// absent link. Require the actual writable output folders and a read-only
// note before using the slot, including after a release and fresh claim.
const waitForClaim = `
claimed() {
  n=0
  while ! test -r "$1/task.md" || ! test -w "$1/tmp" || ! test -w "$1/screenshots" || ! test -w "$1/artifacts"; do
    test ! -w "$1/task.md"
    n=$((n+1))
    if test "$n" -gt 250; then echo "claim not visible: $1" >&2; exit 1; fi
    sleep 0.02
  done
  test ! -w "$1/task.md"
}
`

// The same box can hold two claims and then release and reclaim one.
// Its task paths are stable even though each writer gets a separate slot.
func TestTaskChannelInteractiveClaims(t *testing.T) {
	taskChannelProtections(t, taskChannelInteractiveClaims)
}

func taskChannelInteractiveClaims(t *testing.T, rt runtime.Runtime, kernel bool) {
	cfg, repo, queue := taskChannelFixture(t, rt, ".agent", kernel)
	actor, err := tasks.SessionClaimActor("editor", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	member := filepath.Join(repo, "api", ".agent", "tasks")
	seedChannelTasks(t, member, "question")
	authority := taskmcp.Authority{Workspace: repo, QueueRoots: []string{queue, member}, Session: &actor,
		Owner: tasks.TaskLeaseOwner{PID: os.Getpid(), Provider: "claude", Target: "claude"}}
	// The host commits a move before the reply. A VM can briefly cache
	// either directory entry. Assert read-only notes even in that window,
	// then require both the disappearance and the new view.
	const pre = `set -eu` + waitForClaim + `
moved() {
  n=0
  while test -e "$1" || ! test -r "$2"; do
    test ! -w "$1/task.md"
    test ! -w "$2"
    n=$((n+1))
    if test "$n" -gt 250; then echo "move not visible: $1 to $2"; exit 1; fi
    sleep 0.02
  done
  test ! -w "$2"
}
call() {
 echo "{\"jsonrpc\":\"2.0\",\"id\":\"test\",\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":{\"id\":\"$2\"${3-}}}}" | ` + taskReply + `
}
`
	run := func(script string) {
		t.Helper()
		server, err := taskmcp.New(authority)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Retire()
		var out, stderr strings.Builder
		code, err := runTaskBox(t, cfg, rt, box.RunSpec{Image: cfg.BaseImage, Repo: repo, Workdir: "/workspace",
			Cmd: []string{"sh", "-c", pre + script + "\necho output-ok"}, Batch: true, Quiet: true, Stdout: &out, Stderr: &stderr, TaskTools: server})
		if code != 0 || err != nil || !strings.Contains(out.String(), "output-ok") {
			t.Fatalf("interactive claims exit=%d: %v\n%s\n%s", code, err, out.String(), stderr.String())
		}
	}
	run(`cd /workspace/.agent/tasks
mine=10_in_progress/mine
other=10_in_progress/theirs
test ! -w "$mine/task.md"
test ! -w "$other/log.md"
call tasks_claim mine
claimed "$mine"
test -w "$mine/artifacts"
test ! -w "$other"
echo first > "$mine/artifacts/fixture"
exec 8> "$mine/tmp/scratch"
echo old >&8
call tasks_claim theirs
claimed "$other"
echo picture > "$other/screenshots/example.png"
call tasks_release mine
moved "$mine" 00_todo/mine/task.md
call tasks_claim mine
claimed "$mine"
test "$(cat "$mine/artifacts/fixture")" = first
echo late >&8
exec 8>&-
test "$(cat "$mine/tmp/scratch")" = old
echo next > "$mine/artifacts/fixture"
test "$(cat "$other/screenshots/example.png")" = picture`)
	for rel, want := range map[string]string{"mine/artifacts/fixture": "next\n", "mine/tmp/scratch": "old\n", "theirs/screenshots/example.png": "picture\n"} {
		got, err := os.ReadFile(filepath.Join(queue, tasks.StateInProgress, rel))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", rel, got, err)
		}
	}

	// A fresh box and channel must recover this session's claims, then
	// follow a member task across a block and a relayed answer.
	run(`cd /workspace/.agent/tasks/10_in_progress
test "$(cat mine/artifacts/fixture)" = next
test "$(cat mine/tmp/scratch)" = old
test ! -w mine/task.md
test -w theirs/screenshots
echo resumed > mine/artifacts/fixture
cd /workspace/api/.agent/tasks
call tasks_claim question
q=10_in_progress/question
claimed "$q"
exec 9> "$q/artifacts/answer"
echo saved >&9
call tasks_block question ',"question":"Which region?","why":"Choose a region","options":["A. North","B. South"],"recommendation":"A"'
moved "$q" 50_blocked/question/decision.md
test ! -e 50_blocked/question/artifacts
if echo late >&9; then echo private-write; else echo denied; fi
exec 9>&-
call tasks_unblock question ',"answer":"North"'
moved 50_blocked/question 00_todo/question/decision.md
test ! -w 00_todo/question/task.md
test ! -e 00_todo/question/artifacts
call tasks_claim question
claimed "$q"
test "$(cat "$q/artifacts/answer")" = saved
call tasks_release question
moved "$q" 00_todo/question/task.md`)
	for path, want := range map[string]string{
		filepath.Join(queue, tasks.StateInProgress, "mine/artifacts/fixture"): "resumed\n",
		filepath.Join(member, tasks.StateTodo, "question/artifacts/answer"):   "saved\n",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
}

func TestTaskChannelPrivateSession(t *testing.T) {
	taskChannelProtections(t, func(t *testing.T, rt runtime.Runtime, kernel bool) {
		cfg, repo, queue := taskChannelFixture(t, rt, ".agent", kernel)
		if cfg.LocalDir == "" { // Apple already has an isolated, seeded boot directory.
			cfg.LocalDir = t.TempDir()
			box.CleanupMountedTempDir(t, rt, cfg.LocalDir)
		}
		_, git := gitrepo.New(t)
		git("-C", repo, "commit", "-qm", "start", "--allow-empty")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		actor, err := tasks.SessionClaimActor("claude", os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		server, err := taskmcp.New(taskmcp.Authority{Workspace: repo, QueueRoots: []string{queue}, Session: &actor, Owner: tasks.TaskLeaseOwner{PID: os.Getpid(), Provider: "claude", Target: "claude"}})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Retire()
		ctx := t.Context()
		var out, stderr strings.Builder
		spec := box.RunSpec{Ctx: ctx, Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, AgentCommand: true, Image: cfg.BaseImage, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &out, Stderr: &stderr, TaskTools: server}
		g, run, _, err := box.OpenSessionCheckout(cfg, rt, spec, box.SessionCheckpoint{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := g.Close(); err != nil {
				t.Error(err)
			}
		}()
		write, _, err := g.SessionTaskWriter()
		if err != nil {
			t.Fatal(err)
		}
		if err := server.DeferSessionCompletion(run.Repo, false, func(c tasks.SessionCompletion) error {
			data, err := json.Marshal(c)
			if err != nil {
				return err
			}
			return write(data)
		}); err != nil {
			t.Fatal(err)
		}
		var report box.FilesystemReport
		run.OnFilesystemReport = func(r box.FilesystemReport) { report = r }
		run.Cmd = []string{"sh", "-c", `set -eu` + waitForClaim + `
cd /workspace
mine=.agent/tasks/10_in_progress/mine
test ! -w "$mine/task.md"
echo '{"jsonrpc":"2.0","id":"claim","method":"tools/call","params":{"name":"tasks_claim","arguments":{"id":"mine"}}}' | ` + taskReply + `
claimed "$mine"
echo proof > "$mine/artifacts/result"
exec 8>>"$mine/artifacts/result"
git -c user.name=Session -c user.email=test@example.org commit --allow-empty -qm work -m "Coop-Task: mine"
echo '{"jsonrpc":"2.0","id":"check","method":"tools/call","params":{"name":"tasks_set_subtasks","arguments":{"id":"mine","subtasks":[{"text":"one","done":true}]}}}' | ` + taskReply + `
echo '{"jsonrpc":"2.0","id":"state","method":"tools/call","params":{"name":"tasks_update_state","arguments":{"id":"mine","status":"in progress","done_so_far":"Recorded the result","next_action":"complete","traps":"none"}}}' | ` + taskReply + `
echo '{"jsonrpc":"2.0","id":"log","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"Verified the task output."}}}' | ` + taskReply + `
echo '{"jsonrpc":"2.0","id":"done","method":"tools/call","params":{"name":"tasks_complete","arguments":{"id":"mine","unrun_checks":[]}}}' | ` + taskReply + `
echo late >&8
exec 8>&-
`}
		if code, err := g.Run(cfg, rt, run); err != nil || code != 0 || strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), "stays open") {
			t.Fatalf("%d %v\n%s\n%s", code, err, out.String(), stderr.String())
		}
		if err := taskProtection(t, cfg, rt, report); err != nil {
			t.Fatal(err)
		}
		current, ok, err := tasks.CurrentTask(queue, "mine")
		if err != nil || !ok || current.State != tasks.StateInProgress || forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
			t.Fatalf("premature publication: %v %v", current, err)
		}
		release, err := tasks.LockRefAuthority(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if err := g.PublishSession(box.WithSessionCompletions(ctx, func(host, tip string, queues []string, request json.RawMessage) error {
			var c tasks.SessionCompletion
			if err := json.Unmarshal(request, &c); err != nil {
				return err
			}
			if host != repo || tip == base || c.Head != tip || len(queues) != 1 || queues[0] != queue {
				return errors.New("changed session authority")
			}
			_, err := tasks.FinishSessionCompletion(host, c, tip)
			return err
		})); err != nil {
			t.Fatal(err)
		}
		done, ok, err := tasks.CurrentTask(queue, "mine")
		if err != nil || !ok || done.State != tasks.StateDone || !tasks.HasCompletionReceipt(queue, done) {
			t.Fatalf("missing receipt: %v %v", done, err)
		}
		if data, err := os.ReadFile(filepath.Join(done.Dir, "artifacts", "result")); err != nil || string(data) != "proof\n" {
			t.Fatalf("wrong evidence %q: %v", data, err)
		}
	})
}
