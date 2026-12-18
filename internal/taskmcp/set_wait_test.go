package taskmcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/tasks"
)

func taskLog(t *testing.T, root, id string) string {
	t.Helper()
	item, ok, err := tasks.CurrentTask(root, id)
	if err != nil || !ok {
		t.Fatalf("task %s: %v, %v", id, ok, err)
	}
	data, err := os.ReadFile(filepath.Join(item.Dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// An interactive session (the Super Agent, a task's chat) orders the queue with tasks_set_waits_on:
// it sets and removes another todo task's wait with no claim of its own, and log.md names the
// session that did it. Every wait the loop could never meet is refused with nothing changed.
func TestSessionOrdersTheQueueWithSetWaitsOn(t *testing.T) {
	root := queue(t, map[string]string{
		"first": tasks.StateTodo, "second": tasks.StateTodo, "doing": tasks.StateInProgress,
		"shipped": tasks.StateDone, "asked": tasks.StateBlocked, "theirs": tasks.StateTodo,
	})
	// Another project's queue, which this session's box does not reach.
	queueIn(t, t.TempDir(), filepath.Join(".agent", "tasks"), map[string]string{"foreign": tasks.StateTodo})
	other := newSession(t, newSessionServer(t, root, sessionActor(t, "codex", liveProcess(t))))
	other.mustCall("tasks_claim", map[string]any{"id": "theirs"})

	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	if text := sess.mustCall("tasks_set_waits_on", map[string]any{"id": "second", "waits_on": "first"}); !strings.Contains(text, "second waits for first") {
		t.Fatalf("set = %s", text)
	}
	second, _, _ := tasks.CurrentTask(root, "second")
	if second.State != tasks.StateTodo || second.WaitsOn != "first" {
		t.Fatalf("waiting task = %+v", second)
	}
	if log := taskLog(t, root, "second"); !strings.Contains(log, "- Set to wait for first by claude (PID ") {
		t.Fatalf("log.md = %q", log)
	}
	if listed := sess.mustCall("tasks_list", map[string]any{"state": "todo"}); !strings.Contains(listed, `"waits_on": "first"`) {
		t.Fatalf("tasks_list = %s", listed)
	}

	before := taskFiles(t, root)
	for _, refused := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"id": "first", "waits_on": "first"}, "a task cannot wait for itself"},
		{map[string]any{"id": "first", "waits_on": "missing"}, "no task missing is in the queue"},
		{map[string]any{"id": "first", "waits_on": "foreign"}, "no task foreign is in the queue"},
		{map[string]any{"id": "first", "waits_on": "shipped"}, "shipped is already done"},
		{map[string]any{"id": "first", "waits_on": "second"}, "first cannot wait for second: second waits for this task in turn"},
		{map[string]any{"id": "first", "waits_on": "../" + tasks.StateTodo + "/second"}, "waits_on must be a task id"},
		{map[string]any{"id": "first", "waits_on": "x\nneeds_host: planted"}, "waits_on must be a task id"},
		{map[string]any{"id": "first", "waits_on": nil}, "invalid argument waits_on"},
		{map[string]any{"id": "first"}, "missing required fields: waits_on"},
		{map[string]any{"id": "../" + tasks.StateTodo + "/first", "waits_on": "second"}, "no task with id"},
		{map[string]any{"id": "foreign", "waits_on": "first"}, "no task with id"},
		{map[string]any{"id": "doing", "waits_on": "first"}, "doing is in_progress: only a todo task can be set to wait"},
		{map[string]any{"id": "shipped", "waits_on": ""}, "is done and its folder is final"},
		{map[string]any{"id": "theirs", "waits_on": "first"}, "claimed by codex"},
	} {
		if text := sess.mustRefuse("tasks_set_waits_on", refused.args); !strings.Contains(text, refused.want) {
			t.Errorf("tasks_set_waits_on %v = %s, want %q", refused.args, text, refused.want)
		}
	}
	if after := taskFiles(t, root); len(after) != len(before) {
		t.Fatalf("refusals changed the queue's files: %d then %d", len(before), len(after))
	} else {
		for path, content := range before {
			if after[path] != content {
				t.Fatalf("refusals changed %s:\n%s", path, after[path])
			}
		}
	}

	if text := sess.mustCall("tasks_set_waits_on", map[string]any{"id": "second", "waits_on": ""}); !strings.Contains(text, "no longer waits") {
		t.Fatalf("clear = %s", text)
	}
	if second, _, _ = tasks.CurrentTask(root, "second"); second.WaitsOn != "" {
		t.Fatalf("cleared task = %+v", second)
	}
	if log := taskLog(t, root, "second"); !strings.Contains(log, "- Set to start without waiting for first, by claude (PID ") {
		t.Fatalf("log.md after clearing = %q", log)
	}
	if text := sess.mustCall("tasks_set_waits_on", map[string]any{"id": "second", "waits_on": ""}); !strings.Contains(text, "waits for no task") {
		t.Fatalf("clear again = %s", text)
	}
	// A wait on a task that waits for a person is accepted: the loop then hands it to the person.
	sess.mustCall("tasks_set_waits_on", map[string]any{"id": "first", "waits_on": "asked"})
}

// A loop box is offered the tool too and names its agent by the task it works; a fork, whose
// projection holds one task, is refused.
func TestLoopAgentOrdersTheQueueAndAForkCannot(t *testing.T) {
	root, _ := committedQueue(t, map[string]string{"t1": tasks.StateInProgress, "t2": tasks.StateTodo, "t3": tasks.StateTodo})
	sess := newSession(t, newServer(t, root, "t1"))
	sess.mustCall("tasks_set_waits_on", map[string]any{"id": "t3", "waits_on": "t2"})
	if log := taskLog(t, root, "t3"); !strings.Contains(log, "- Set to wait for t2 by the loop agent working t1\n") {
		t.Fatalf("log.md = %q", log)
	}
	// Its own task waits with tasks_wait, which checks for its commit first, and once it waits in
	// todo this tool can neither change nor drop that wait.
	if text := sess.mustRefuse("tasks_set_waits_on", map[string]any{"id": "t1", "waits_on": "t2"}); !strings.Contains(text, "make it wait with tasks_wait") {
		t.Fatalf("set the wait of the assigned task = %s", text)
	}
	sess.mustCall("tasks_wait", map[string]any{"id": "t1", "on": "t2", "reason": "the docs must not land before the fix"})
	for _, on := range []string{"", "t3"} {
		if text := sess.mustRefuse("tasks_set_waits_on", map[string]any{"id": "t1", "waits_on": on}); !strings.Contains(text, "make it wait with tasks_wait") {
			t.Fatalf("change the assigned task's own wait to %q = %s", on, text)
		}
	}
	if item, _, _ := tasks.CurrentTask(root, "t1"); item.State != tasks.StateTodo || item.WaitsOn != "t2" {
		t.Fatalf("the assigned task's wait changed: %+v", item)
	}

	forkRoot := queue(t, map[string]string{"t1": tasks.StateInProgress, "t2": tasks.StateTodo})
	fork, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(forkRoot)), QueueRoots: []string{forkRoot}, Assigned: "t1", ProposalOutbox: outboxIn(t, forkRoot)})
	if err != nil {
		t.Fatal(err)
	}
	forkSess := newSession(t, fork)
	if text := forkSess.mustRefuse("tasks_set_waits_on", map[string]any{"id": "t2", "waits_on": "t1"}); !strings.Contains(text, "a fork works one task") {
		t.Fatalf("fork = %s", text)
	}
	if text := forkSess.mustRefuse("tasks_propose", proposal("Later", map[string]any{"waits_on": "t1"})); !strings.Contains(text, "leave out waits_on") {
		t.Fatalf("fork proposal with a wait = %s", text)
	}
}

func proposal(title string, extra map[string]any) map[string]any {
	args := map[string]any{"kind": "task", "title": title, "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// tasks_propose files a task that waits from its first line, under the same rules.
func TestProposeFilesATaskThatWaits(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress, "shipped": tasks.StateDone})
	sess := newSession(t, newServer(t, root, "t1"))
	text := sess.mustCall("tasks_propose", proposal("Docs after the fix", map[string]any{"waits_on": "t1"}))
	if !strings.Contains(text, "waiting for t1") {
		t.Fatalf("propose = %s", text)
	}
	items, err := tasks.ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	filed := 0
	for _, item := range items {
		if strings.HasSuffix(item.ID, "docs-after-the-fix") {
			filed++
			if item.State != tasks.StateTodo || item.WaitsOn != "t1" {
				t.Fatalf("filed task = %+v", item)
			}
		}
	}
	if filed != 1 {
		t.Fatalf("filed %d tasks", filed)
	}
	for _, refused := range []struct {
		extra map[string]any
		want  string
	}{
		{map[string]any{"waits_on": "missing"}, "no task missing is in the queue"},
		{map[string]any{"waits_on": "shipped"}, "shipped is already done"},
		{map[string]any{"waits_on": "../t1"}, "waits_on must be a task id"},
		{map[string]any{"waits_on": "t1", "kind": "backlog"}, "waits_on is for kind task only"},
	} {
		if text := sess.mustRefuse("tasks_propose", proposal("Refused", refused.extra)); !strings.Contains(text, refused.want) {
			t.Errorf("propose %v = %s, want %q", refused.extra, text, refused.want)
		}
	}
	if items, _ := tasks.ReadTaskTree(root); len(items) != 3 {
		t.Fatalf("refused proposals filed tasks: %d", len(items))
	}
	if ideas, _ := tasks.ReadBacklog(root); len(ideas) != 0 {
		t.Fatalf("refused proposals filed ideas: %+v", ideas)
	}
}

// A task another live process leases, a backlog idea named as the task or as the task it waits
// for, and a proposal's wait on an id in two queues are refused with nothing changed.
func TestSetWaitsOnRefusesHeldTasksIdeasAndAmbiguousIDs(t *testing.T) {
	root := queue(t, map[string]string{"free": tasks.StateTodo, "held": tasks.StateTodo, "idea": tasks.StateBacklog, "twice": tasks.StateTodo})
	held, _, err := tasks.CurrentTask(root, "held")
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := tasks.TryTaskLease(root, held, tasks.TaskLeaseOwner{RunID: "loop", PID: os.Getpid(), Provider: "gemini"})
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	second := queueIn(t, filepath.Dir(filepath.Dir(root)), filepath.Join("second", ".agent", "tasks"), map[string]string{"twice": tasks.StateTodo})
	server, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root, second},
		Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, server)
	before := taskFiles(t, root)
	for _, refused := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"id": "held", "waits_on": "free"}, "held by another live process"},
		{map[string]any{"id": "idea", "waits_on": "free"}, "no task with id"},
		{map[string]any{"id": "free", "waits_on": "idea"}, "no task idea is in the queue"},
	} {
		if text := sess.mustRefuse("tasks_set_waits_on", refused.args); !strings.Contains(text, refused.want) {
			t.Errorf("tasks_set_waits_on %v = %s, want %q", refused.args, text, refused.want)
		}
	}
	if text := sess.mustRefuse("tasks_propose", proposal("Ambiguous", map[string]any{"waits_on": "twice"})); !strings.Contains(text, "twice is in more than one task queue") {
		t.Errorf("propose waiting on an id in two queues = %s", text)
	}
	after := taskFiles(t, root)
	if len(after) != len(before) {
		t.Fatalf("refusals changed the queue's files: %d then %d", len(before), len(after))
	}
	for path, content := range before {
		if after[path] != content {
			t.Fatalf("refusals changed %s", path)
		}
	}
}
