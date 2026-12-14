package taskmcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestHostHandoffPreservesCandidateAndPendingChecks(t *testing.T) {
	root := queue(t, map[string]string{"host": tasks.StateInProgress})
	dir := filepath.Join(root, tasks.StateInProgress, "host")
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0755); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(dir, "artifacts", "candidate.patch")
	if err := os.WriteFile(candidate, []byte("prepared candidate\n"), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, newServer(t, root, "host"))
	for _, reason := range []any{nil, "", " ", "two\nlines"} {
		sess.mustRefuse("tasks_update_state", map[string]any{"id": "host", "needs_host": reason})
	}
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "host", "needs_host": "editor", "status": "complete"})
	reply := sess.mustCall("tasks_update_state", map[string]any{
		"id": "host", "needs_host": "check the live editor", "done_so_far": "Candidate in artifacts/candidate.patch; unit tests passed; host check NOT RUN",
		"next_action": "Run the live editor check on the host", "traps": "Do not complete before the host check passes",
	})
	if !strings.Contains(reply, "host session") {
		t.Fatal(reply)
	}
	item, ok, err := tasks.CurrentTask(root, "host")
	if err != nil || !ok || item.State != tasks.StateInProgress || item.NeedsHost != "check the live editor" || item.HasDecision {
		t.Fatalf("handoff: %+v %v", item, err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, beforeBody := tasks.SplitFrontmatter(string(before))
	_, afterBody := tasks.SplitFrontmatter(string(after))
	if beforeBody != afterBody {
		t.Fatal("handoff changed the task body/checklist")
	}
	if body, err := os.ReadFile(candidate); err != nil || string(body) != "prepared candidate\n" {
		t.Fatalf("candidate %q %v", body, err)
	}
	state, err := tasks.ReadTaskState(dir)
	if err != nil || !strings.Contains(state.DoneSoFar, "NOT RUN") || state.NextAction != "Run the live editor check on the host" {
		t.Fatalf("state %+v %v", state, err)
	}
	for _, tool := range []string{"tasks_list", "tasks_get"} {
		args := map[string]any{}
		if tool == "tasks_get" {
			args["id"] = "host"
		}
		if text := sess.mustCall(tool, args); !strings.Contains(text, "needs_host") || !strings.Contains(text, "check the live editor") {
			t.Fatalf("%s: %s", tool, text)
		}
	}
	sess.mustRefuse("tasks_complete", map[string]any{"id": "host", "unrun_checks": []string{"live editor check"}})
	sess.mustCall("tasks_update_state", map[string]any{"id": "host", "traps": "Host must verify the candidate"})
	item, _, _ = tasks.CurrentTask(root, "host")
	if item.NeedsHost == "" {
		t.Fatal("omitted field cleared host marker")
	}
	// Only a person on the host ends the wait (coop tasks resume). A box's blank reason is refused
	// with the marker in place too, and the pinned tool lists hold no tool that removes it.
	for _, reason := range []any{nil, "", " "} {
		sess.mustRefuse("tasks_update_state", map[string]any{"id": "host", "needs_host": reason})
	}
	if item, _, _ = tasks.CurrentTask(root, "host"); item.NeedsHost != "check the live editor" {
		t.Fatalf("a box changed the host marker to %q", item.NeedsHost)
	}
}

func TestHostHandoffRefusesForeignLeaseAndInactiveTasks(t *testing.T) {
	root := queue(t, map[string]string{"foreign": tasks.StateInProgress, "done": tasks.StateDone, "blocked": tasks.StateBlocked})
	item, _, err := tasks.CurrentTask(root, "foreign")
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := tasks.TryTaskLease(root, item, tasks.TaskLeaseOwner{RunID: "other", PID: os.Getpid(), Provider: "test", Target: "test"})
	if err != nil || lease == nil {
		t.Fatalf("lease %v", err)
	}
	defer lease.Release()
	sess := newSession(t, newServer(t, root, ""))
	for _, id := range []string{"foreign", "done", "blocked"} {
		sess.mustRefuse("tasks_update_state", map[string]any{"id": id, "needs_host": "host check"})
		current, _, err := tasks.CurrentTask(root, id)
		if err != nil || current.NeedsHost != "" {
			t.Fatalf("refusal changed %s: %+v %v", id, current, err)
		}
	}
}
