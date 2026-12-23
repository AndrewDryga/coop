//go:build boxruntimee2e

package box_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// TestTaskChannelLiveInARealBox is the real proof: a coop-box container reaches its task queue
// through the channel — lists the tools, completes its own task, and is refused on a held one —
// under --network none, with no coop binary and no host socket. It needs a built coop-box image
// and a container runtime, so it rides the boxruntimee2e tag like the other live box tests.
// `make task-channel-e2e` runs only this test, so a missing runtime or image fails it: a skip
// would let the target pass having run nothing.
func TestTaskChannelLiveInARealBox(t *testing.T) {
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	// The Docker binding makes its client folder in Coop's runfiles; a config root of the test's own
	// keeps it out of the developer's.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", BaseImage: box.ManagedBaseRepository}
	box.PrepareRuntimeState(t, rt, cfg)
	box.ResolveBaseImage(cfg) // coop-box:<definition>, as every launch names it
	if !box.ImageExists(rt, cfg.BaseImage) {
		t.Fatalf("the box image %s is not built (run make build, then ./coop build --egress open)", cfg.BaseImage)
	}
	image := cfg.BaseImage

	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	if err := tasks.ScaffoldStateDirs(queue); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"mine", "theirs"} {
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
	// The loop holds the assignment until it has retired the channel and
	// finalized the archive. A different live worker owns the second task.
	var assigned *tasks.TaskLease
	for _, id := range []string{"mine", "theirs"} {
		item, ok, err := tasks.CurrentTask(queue, id)
		if err != nil || !ok {
			t.Fatalf("read %s: %v", id, err)
		}
		lease, _, err := tasks.TryTaskLease(queue, item, tasks.TaskLeaseOwner{RunID: id, PID: os.Getpid(), Provider: "codex", Target: "codex"})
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
	server, err := taskmcp.New(taskmcp.Authority{Workspace: repo, QueueRoots: []string{queue}, Assigned: "mine", AssignedRoot: queue})
	if err != nil {
		t.Fatal(err)
	}
	// The box connects with the exact client command the bound MCP snapshot carries, one request
	// per line, and prints the replies. This is what an agent's MCP client does.
	probe := `set -e
[ -S /coop/tasks/mcp.sock ] || { echo "NOSOCKET"; ls -la /coop/tasks; exit 1; }
task=/workspace/.agent/tasks/10_in_progress/mine
test -r "$task/task.md"
for output in tmp artifacts screenshots; do echo kept > "$task/$output/fixture"; done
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
test -f "$done/task.md"
test -f "$done/tmp/fixture"
test ! -e "$task/task.md"
for output in artifacts screenshots; do test "$(cat "$done/$output/fixture")" = kept; done
echo archive-visible`
	var out, errOut strings.Builder
	code, runErr := box.Run(cfg, rt, box.RunSpec{
		Image: image, Repo: repo, Workdir: "/workspace", Cmd: []string{"sh", "-c", probe},
		// A successful loop must not wait for the task transport to exit.
		SuperviseDescendants: true, ExtraArgs: []string{"-e", "COOP_DESCENDANT_TIMEOUT=3"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut, TaskTools: server,
	})
	server.Retire()
	assigned.Quiesce()
	if code != 0 || runErr != nil {
		t.Fatalf("supervised task exit=%d: %v\n%s", code, runErr, errOut.String())
	}
	got := out.String()
	if strings.Contains(got, "NOSOCKET") || !strings.Contains(got, "NOCOOP") {
		t.Fatalf("box did not see the socket, or coop leaked in:\n%s", got)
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
		"artifacts/fixture":   "kept",
		"screenshots/fixture": "kept",
	} {
		body, err := os.ReadFile(filepath.Join(archived, file))
		if err != nil || !strings.Contains(string(body), want) {
			t.Errorf("%s lacks %s: %v", file, want, err)
		}
	}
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
