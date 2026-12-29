package taskmcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// newSessionServer serves the fixture queue at root to an interactive session bound to actor.
func newSessionServer(t *testing.T, root string, actor tasks.ClaimActor) *Server {
	t.Helper()
	s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Session: &actor,
		Owner: tasks.TaskLeaseOwner{PID: os.Getpid(), Provider: actor.Label, Target: actor.Label}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sessionActor(t *testing.T, label string, pid int) tasks.ClaimActor {
	t.Helper()
	actor, err := tasks.SessionClaimActor(label, pid)
	if err != nil {
		t.Skipf("no stable process identity on this platform: %v", err)
	}
	return actor
}

// liveProcess starts a child that outlives the test body, so a second session has a live process
// to bind its claims to.
func liveProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a sleeper: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func TestNewRefusesASessionMixedWithLoopAuthority(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateTodo})
	workspace := filepath.Dir(filepath.Dir(root))
	actor := sessionActor(t, "claude", os.Getpid())
	for name, authority := range map[string]Authority{
		"assigned task": {Workspace: workspace, QueueRoots: []string{root}, Session: &actor, Assigned: "t1"},
		"fork outbox":   {Workspace: workspace, QueueRoots: []string{root}, Session: &actor, ProposalOutbox: outboxIn(t, root)},
		"unbound actor": {Workspace: workspace, QueueRoots: []string{root}, Session: &tasks.ClaimActor{Label: "claude"}},
	} {
		if _, err := New(authority); err == nil {
			t.Errorf("%s: New accepted a session authority it must refuse", name)
		}
	}
}

// Only interactive sessions are offered the tools for choosing and resuming their own work.
func TestInteractiveSessionToolSet(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateTodo})
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	result := sess.request("initialize", map[string]any{"protocolVersion": protocolVersion})["result"].(map[string]any)
	instructions, _ := result["instructions"].(string)
	for _, want := range []string{"not installed", "tasks_claim", "tasks_release", "tasks_unblock", "never by moving task folders", tasks.TaskTextScope} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("session instructions lack %q: %s", want, instructions)
		}
	}
	var listed []string
	for _, tool := range sess.request("tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		listed = append(listed, tool.(map[string]any)["name"].(string))
	}
	want := []string{"tasks_list", "tasks_get", "tasks_claim", "tasks_update_state", "tasks_append_log", "tasks_complete", "tasks_block", "tasks_set_waits_on", "tasks_unblock", "tasks_release", "tasks_set_subtasks", "tasks_propose", "secrets_request"}
	if !slices.Equal(listed, want) {
		t.Fatalf("session tools/list = %v, want %v", listed, want)
	}

	loop := newSession(t, newServer(t, queue(t, map[string]string{"mine": tasks.StateInProgress}), "mine"))
	if instructions := loop.request("initialize", nil)["result"].(map[string]any)["instructions"].(string); strings.Contains(instructions, "tasks_claim") || !strings.Contains(instructions, tasks.TaskTextScope) {
		t.Fatalf("unexpected assignment or task source guidance: %s", instructions)
	}
	for _, name := range []string{"tasks_claim", "tasks_release", "tasks_unblock"} {
		reply := loop.request("tools/call", map[string]any{"name": name, "arguments": map[string]any{"id": "mine"}})
		if code := rpcErrorCode(t, reply); code != codeInvalidParams {
			t.Fatalf("%s on a loop box = %v, want unknown tool", name, reply)
		}
	}
}

// tasks_list leaves finished tasks out unless asked, so the instructions must not promise it reads
// every task, and must say how to reach the finished ones.
func TestInstructionsSayHowToReachFinishedTasks(t *testing.T) {
	for name, text := range map[string]string{"loop": serverInstructions, "session": sessionInstructions} {
		if strings.Contains(text, "tasks_list / tasks_get read any task") || !strings.Contains(text, "state: done") || !strings.Contains(text, "query") {
			t.Errorf("%s instructions = %q", name, text)
		}
	}
}

// A decision answered in chat travels with the task when the interactive agent returns it to Todo.
func TestInteractiveSessionAppliesAnAnswerToABlockedTask(t *testing.T) {
	root := queue(t, map[string]string{"picked": tasks.StateTodo})
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "codex", os.Getpid())))
	id := map[string]any{"id": "picked"}
	sess.mustCall("tasks_claim", id)
	sess.mustCall("tasks_block", map[string]any{"id": "picked", "question": "Which store?", "why": "The choice changes persistence.", "options": []string{"SQLite", "Postgres"}, "recommendation": "A. SQLite is enough for one node."})
	for _, answer := range []string{"", "pending owner direction", "one\ntwo"} {
		sess.mustRefuse("tasks_unblock", map[string]any{"id": "picked", "answer": answer})
	}
	answer := map[string]any{"id": "picked", "answer": "Use SQLite."}
	sess.mustCall("tasks_unblock", answer)
	sess.mustCall("tasks_unblock", answer)
	sess.mustRefuse("tasks_unblock", map[string]any{"id": "picked", "answer": "Use Postgres."})
	dir := filepath.Join(root, tasks.StateTodo, "picked")
	for _, file := range []string{"decision.md", "log.md"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || strings.Count(string(data), "Use SQLite.") != 1 || strings.Contains(string(data), "Use Postgres.") {
			t.Fatalf("%s = %q, %v", file, data, err)
		}
	}
	sess.mustCall("tasks_claim", id)
}

// A task blocked on several questions takes the user's answers one at a time, to the first open
// question or to the one named, and returns to Todo with the last.
func TestInteractiveSessionAnswersEachQuestionOfABlockedTask(t *testing.T) {
	root := queue(t, map[string]string{"picked": tasks.StateTodo})
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "codex", os.Getpid())))
	sess.mustCall("tasks_claim", map[string]any{"id": "picked"})
	for _, question := range []string{"Which store?", "Which region?", "Which size?"} {
		sess.mustCall("tasks_block", map[string]any{"id": "picked", "question": question, "why": "W", "options": []string{"A", "B"}, "recommendation": "A"})
	}
	decision := filepath.Join(root, tasks.StateBlocked, "picked", "decision.md")
	asked, err := os.ReadFile(decision)
	if err != nil {
		t.Fatal(err)
	}
	for _, question := range []any{0, -1, 1.5, nil, "2", 4} {
		sess.mustRefuse("tasks_unblock", map[string]any{"id": "picked", "answer": "eu", "question": question})
	}
	if after, err := os.ReadFile(decision); err != nil || string(after) != string(asked) {
		t.Fatalf("a refused answer changed decision.md: %v\n%s", err, after)
	}
	text := sess.mustCall("tasks_unblock", map[string]any{"id": "picked", "answer": "eu", "question": 2})
	if !strings.Contains(text, "1 of 3 questions are answered. Still open: 1. Which store?; 3. Which size?") {
		t.Fatalf("a partial answer = %s", text)
	}
	// A retry changes nothing, and a different answer to an answered question is refused. The same
	// answer with no number may be a retry or the answer to an open question, so it is refused
	// until the user says which, as coop tasks unblock refuses it.
	sess.mustCall("tasks_unblock", map[string]any{"id": "picked", "answer": "eu", "question": 2})
	if text := sess.mustRefuse("tasks_unblock", map[string]any{"id": "picked", "answer": "eu"}); !strings.Contains(text, "question 2 of picked already has this answer") {
		t.Fatalf("a repeated answer with no number = %s", text)
	}
	sess.mustRefuse("tasks_unblock", map[string]any{"id": "picked", "answer": "us", "question": 2})
	if after, err := os.ReadFile(decision); err != nil || strings.Count(string(after), "**Resolution:** eu") != 1 {
		t.Fatalf("a retry or a refusal changed the answers: %v\n%s", err, after)
	}
	if text := sess.mustCall("tasks_unblock", map[string]any{"id": "picked", "answer": "SQLite"}); !strings.Contains(text, "2 of 3 questions are answered. Still open: 3. Which size?") {
		t.Fatalf("an answer to the first open question = %s", text)
	}
	if _, err := os.Stat(decision); err != nil {
		t.Fatalf("the task left Blocked with a question open: %v", err)
	}
	if text := sess.mustCall("tasks_unblock", map[string]any{"id": "picked", "answer": "small"}); !strings.Contains(text, "is in 00_todo/") {
		t.Fatalf("the last answer = %s", text)
	}
	dir := filepath.Join(root, tasks.StateTodo, "picked")
	decisions, _, err := tasks.SourcedTaskDecisions(root, "picked", dir)
	if err != nil || len(decisions) != 3 {
		t.Fatalf("decisions in Todo = %+v, %v", decisions, err)
	}
	for i, want := range []string{"SQLite", "eu", "small"} {
		if decisions[i].Answer != want || decisions[i].Source != tasks.AnswerFromSession {
			t.Errorf("question %d = %+v, want session answer %q", i+1, decisions[i], want)
		}
	}
	if log, err := os.ReadFile(filepath.Join(dir, "log.md")); err != nil || !strings.Contains(string(log), "SQLite; eu; small") {
		t.Fatalf("log.md = %q, %v", log, err)
	}
}

// The whole interactive cycle runs through the tools: claim a todo task, work it, complete it.
func TestSessionClaimsWorksAndCompletesATask(t *testing.T) {
	root := queue(t, map[string]string{"work": tasks.StateTodo})
	actor := sessionActor(t, "claude", os.Getpid())
	sess := newSession(t, newSessionServer(t, root, actor))
	if text := sess.mustCall("tasks_claim", map[string]any{"id": "work"}); !strings.Contains(text, "claimed by this session") {
		t.Fatalf("claim = %s", text)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "work")); err != nil {
		t.Fatalf("claimed task is not in progress: %v", err)
	}
	record, owned, err := tasks.ReadTaskOwnerRecord(root, "work")
	if err != nil || !owned || record.ActorPID != actor.PID || record.Actor != "claude" {
		t.Fatalf("claim record = %+v, %t, %v", record, owned, err)
	}
	if text := sess.mustCall("tasks_list", map[string]any{"state": "in_progress"}); !strings.Contains(text, `"work"`) {
		t.Fatalf("list after claim = %s", text)
	}
	sess.mustCall("tasks_append_log", map[string]any{"id": "work", "entry": "## today — did it"})
	sess.mustCall("tasks_set_subtasks", map[string]any{"id": "work", "subtasks": []map[string]any{{"text": "first", "done": true}, {"text": "second", "done": true}}})
	if text := sess.mustRefuse("tasks_complete", map[string]any{"id": "work", "unrun_checks": []string{}, "outcome": "already_satisfied", "reason": "r", "evidence": "e"}); !strings.Contains(text, "without outcome") {
		t.Fatalf("a session's no-change completion must explain the plain path: %s", text)
	}
	if text := sess.mustCall("tasks_get", map[string]any{"id": "work"}); !strings.Contains(text, `"claim":"yours"`) {
		t.Fatalf("the session's own claim must read as yours: %s", text)
	}
	sess.mustCall("tasks_complete", map[string]any{"id": "work", "unrun_checks": []string{}})
	if _, err := os.Stat(filepath.Join(root, tasks.StateDone, "work")); err != nil {
		t.Fatalf("completed task is not done: %v", err)
	}
	// A done task is final: a late note would take a lease that clears its completion receipt.
	if text := sess.mustRefuse("tasks_append_log", map[string]any{"id": "work", "entry": "## later — one more note"}); !strings.Contains(text, "final") {
		t.Fatalf("a write to a done task = %s", text)
	}
	if _, owned, _ := tasks.ReadTaskOwnerRecord(root, "work"); owned {
		t.Fatal("completion must clear the session's claim")
	}
}

// A session that claims a task a final review reopened hears the rule `coop tasks claim` prints: a
// commit with the task's trailer would leave it stuck, so the fix goes in without one. Any other
// claim answers as before.
func TestSessionClaimOfAReopenedTaskSaysToCommitTheFixWithoutTheTrailer(t *testing.T) {
	// The reopen is captured from real history, so the process environment keeps the host's config out.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	root, git := committedQueue(t, map[string]string{"reworked": tasks.StateInProgress, "ordinary": tasks.StateTodo})
	git("commit", "--allow-empty", "-qm", "Implement it\n\nCoop-Task: reworked")
	record, err := tasks.CaptureAuditReopen(filepath.Dir(filepath.Dir(root)), "reworked")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	claimed := func(id string) string {
		return id + " is claimed by this session, in 10_in_progress/ — keep its files current as you work, then finish with tasks_complete, tasks_block or tasks_release"
	}
	want := claimed("reworked") + ". A final review reopened this task: commit its fix as one commit without a Coop-Task trailer, " +
		"or close it again without a commit if the finding does not hold. A commit with this task's trailer " +
		"needs a person's explicit coop tasks unblock before work can continue."
	if got := sess.mustCall("tasks_claim", map[string]any{"id": "reworked"}); got != want {
		t.Errorf("claim of a reopened task answered\n%q\nwant\n%q", got, want)
	}
	if got := sess.mustCall("tasks_claim", map[string]any{"id": "ordinary"}); got != claimed("ordinary") {
		t.Errorf("claim of an ordinary task answered\n%q\nwant\n%q", got, claimed("ordinary"))
	}
}

// A session that closes its task, with several commits carrying the trailer, while a final review
// waits on a task committed before them, hears what `coop tasks done` prints, so the agent can tell
// its user. The answer is the plain one otherwise.
func TestSessionCloseNamesAReviewWaitingOnAnEarlierTask(t *testing.T) {
	// The close runs git itself, so the process environment keeps the host's config out.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	root, git := committedQueue(t, map[string]string{"review-me": tasks.StateInProgress, "follow-up": tasks.StateTodo})
	repo := filepath.Dir(filepath.Dir(root))
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "--allow-empty", "-qm", "Implement it\n\nCoop-Task: review-me")
	finishChecklist(t, root, "review-me")
	earlier, _, err := tasks.CurrentTask(root, "review-me")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.CompleteTrustedTask("", root, earlier); err != nil {
		t.Fatal(err)
	}
	plan, err := tasks.NewPendingReviewPlan(repo, []string{root}, base, "abc123", "coop loop",
		tasks.PendingReviewStage{Targets: []string{"codex:test@personal"}, Prompt: "review", Writes: "tasks"}, 5, false, tasks.PendingReviewStage{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.EnrollExistingPendingReviews(repo, []string{root}, []string{"review-me"}, plan); err != nil {
		t.Fatal(err)
	}

	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	sess.mustCall("tasks_claim", map[string]any{"id": "follow-up"})
	finishChecklist(t, root, "follow-up")
	git("commit", "--allow-empty", "-qm", "Fix it\n\nCoop-Task: follow-up")
	git("commit", "--allow-empty", "-qm", "Cover it\n\nCoop-Task: follow-up")
	got := sess.mustCall("tasks_complete", map[string]any{"id": "follow-up", "unrun_checks": []string{}})
	want := "follow-up moved to 99_done/" + completionEvidenceHandoff + "\n\n" +
		"A final review is still waiting on task review-me, which was committed earlier. If that review reopens review-me, " +
		"the fix is a new commit on top or closing it again without a new commit, never a rewrite of history."
	if got != want {
		t.Fatalf("tasks_complete answered\n%q\nwant\n%q", got, want)
	}
}

func TestSessionClaimAndReleaseRefuseWhatTheSessionDoesNotOwn(t *testing.T) {
	root := queue(t, map[string]string{
		"theirs": tasks.StateTodo, "held": tasks.StateInProgress, "blocked": tasks.StateBlocked,
		"done": tasks.StateDone, "mine": tasks.StateTodo, "free": tasks.StateTodo,
	})
	other := newSession(t, newSessionServer(t, root, sessionActor(t, "codex", liveProcess(t))))
	other.mustCall("tasks_claim", map[string]any{"id": "theirs"})
	held, _, err := tasks.CurrentTask(root, "held")
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := tasks.TryTaskLease(root, held, tasks.TaskLeaseOwner{RunID: "loop", PID: os.Getpid(), Provider: "gemini"})
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()

	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	if text := sess.mustCall("tasks_get", map[string]any{"id": "theirs"}); !strings.Contains(text, `"claim":"claimed by codex (PID`) {
		t.Fatalf("another session's claim must be named: %s", text)
	}
	// Another live session's claim keeps every write off its task, not just a second claim.
	for name, args := range map[string]map[string]any{
		"tasks_append_log":   {"id": "theirs", "entry": "x"},
		"tasks_unblock":      {"id": "theirs", "answer": "Go ahead."},
		"tasks_update_state": {"id": "theirs", "status": "s"},
		"tasks_set_subtasks": {"id": "theirs", "subtasks": []map[string]any{{"text": "x"}}},
		"tasks_complete":     {"id": "theirs", "unrun_checks": []string{}},
		"tasks_block":        {"id": "theirs", "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"},
	} {
		if text := sess.mustRefuse(name, args); !strings.Contains(text, "claimed by codex") {
			t.Fatalf("%s on another session's claimed task = %s", name, text)
		}
	}
	for id, want := range map[string]string{
		"theirs": "claimed by codex", "held": "held by another live process", "blocked": "human", "done": "archive",
	} {
		if text := sess.mustRefuse("tasks_claim", map[string]any{"id": id}); !strings.Contains(text, want) {
			t.Fatalf("claim %s refusal = %s, want it to say %q", id, text, want)
		}
	}
	if text := sess.mustRefuse("tasks_unblock", map[string]any{"id": "held", "answer": "Continue."}); !strings.Contains(text, "held by another live process") {
		t.Fatalf("unblocking a leased task = %s", text)
	}
	if text := sess.mustRefuse("tasks_release", map[string]any{"id": "theirs"}); !strings.Contains(text, "claimed by codex") {
		t.Fatalf("releasing another session's claim = %s", text)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "theirs")); err != nil {
		t.Fatalf("a refused release moved the other session's task: %v", err)
	}
	if text := sess.mustCall("tasks_release", map[string]any{"id": "free"}); !strings.Contains(text, "already") {
		t.Fatalf("releasing an unclaimed todo task = %s", text)
	}
	sess.mustCall("tasks_claim", map[string]any{"id": "mine"})
	if text := sess.mustCall("tasks_release", map[string]any{"id": "mine"}); !strings.Contains(text, "returned to 00_todo/") {
		t.Fatalf("release of the session's own claim = %s", text)
	}
	if _, owned, _ := tasks.ReadTaskOwnerRecord(root, "mine"); owned {
		t.Fatal("release must drop the session's claim")
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateTodo, "mine")); err != nil {
		t.Fatalf("released task is not in todo: %v", err)
	}
}

// A session a forced claim displaced is refused block and release with the words coop tasks done
// uses, naming who holds the task now, and the task stays theirs.
func TestADisplacedSessionCannotBlockOrReleaseTheTask(t *testing.T) {
	root := queue(t, map[string]string{"work": tasks.StateTodo})
	displaced := sessionActor(t, "codex", liveProcess(t))
	sess := newSession(t, newSessionServer(t, root, displaced))
	sess.mustCall("tasks_claim", map[string]any{"id": "work"})
	forcer := liveProcess(t)
	if code, err := tasks.CmdTasksFolder("", root, []string{"claim", "work", "--force", "--as", "alice", "--pid", strconv.Itoa(forcer)}); code != 0 || err != nil {
		t.Fatalf("forced claim = (%d, %v)", code, err)
	}
	want := fmt.Sprintf("alice (PID %d) took it over from codex (PID %d). It is theirs now, so stop working on it.", forcer, displaced.PID)
	for name, args := range map[string]map[string]any{
		"tasks_block":   {"id": "work", "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"},
		"tasks_release": {"id": "work"},
	} {
		if text := sess.mustRefuse(name, args); !strings.Contains(text, want) || strings.Contains(text, "leave it to its owner") {
			t.Fatalf("%s by the displaced session = %s\nwant it to say %q", name, text, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "work")); err != nil {
		t.Fatalf("a refused block or release moved the task: %v", err)
	}
	if record, owned, err := tasks.ReadTaskOwnerRecord(root, "work"); err != nil || !owned || record.ActorPID != forcer {
		t.Fatalf("owner after the refusals = %+v, %t, %v; want alice's forced claim", record, owned, err)
	}
}

// A loop box changes only the task the loop assigned it. Each tool that writes a task's files or
// moves it refuses any other task: one nobody holds, one a live session claimed, and a done one. The
// refusal names the assigned task, and nothing of the other task changes. Reading, proposing and
// ordering the queue stay open, and so does every tool on its own task.
func TestLoopBoxChangesOnlyItsAssignedTask(t *testing.T) {
	root := queue(t, map[string]string{
		"mine": tasks.StateInProgress, "free": tasks.StateInProgress, "todo": tasks.StateTodo, "theirs": tasks.StateTodo, "shipped": tasks.StateDone,
	})
	finishChecklist(t, root, "free")
	session := newSession(t, newSessionServer(t, root, sessionActor(t, "codex", liveProcess(t))))
	session.mustCall("tasks_claim", map[string]any{"id": "theirs"})
	loop := newSession(t, newServer(t, root, "mine"))
	limited := func(id string) map[string]map[string]any {
		return map[string]map[string]any{
			"tasks_append_log":   {"id": id, "entry": "x"},
			"tasks_update_state": {"id": id, "status": "s"},
			"needs_host":         {"id": id, "needs_host": "host signing"},
			"tasks_set_subtasks": {"id": id, "subtasks": []map[string]any{{"text": "x", "done": true}}},
			"tasks_complete":     {"id": id, "unrun_checks": []string{}},
			"tasks_block":        {"id": id, "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"},
		}
	}
	snapshot := func(id, state string) string {
		var out strings.Builder
		for _, name := range []string{"task.md", "state.md", "log.md", "decision.md"} {
			data, _ := os.ReadFile(filepath.Join(root, state, id, name))
			out.WriteString(name + ":" + string(data) + "\n")
		}
		return out.String()
	}
	for id, state := range map[string]string{"free": tasks.StateInProgress, "todo": tasks.StateTodo, "theirs": tasks.StateInProgress, "shipped": tasks.StateDone} {
		before := snapshot(id, state)
		for name, args := range limited(id) {
			tool := name
			if name == "needs_host" {
				tool = "tasks_update_state"
			}
			text := loop.mustRefuse(tool, args)
			if !strings.Contains(text, "this run is assigned mine and changes only that task") || !strings.Contains(text, id) || strings.Contains(text, "\n") {
				t.Fatalf("loop box %s on %s = %q, want one line naming the assigned task", name, id, text)
			}
		}
		if after := snapshot(id, state); after != before {
			t.Fatalf("a refused call changed %s:\n%s", id, after)
		}
	}
	// What stays open on another task.
	loop.mustCall("tasks_get", map[string]any{"id": "free"})
	loop.mustCall("tasks_list", map[string]any{})
	loop.mustCall("tasks_set_waits_on", map[string]any{"id": "todo", "waits_on": "free"})
	// Its own task takes every one of them.
	loop.mustCall("tasks_append_log", map[string]any{"id": "mine", "entry": "## now — own task"})
	loop.mustCall("tasks_update_state", map[string]any{"id": "mine", "status": "in progress"})
	loop.mustCall("tasks_set_subtasks", map[string]any{"id": "mine", "subtasks": []map[string]any{{"text": "first", "done": true}}})
	loop.mustCall("tasks_block", map[string]any{"id": "mine", "question": "Ship it?", "why": "W", "options": []string{"A — yes"}, "recommendation": "A"})
	if _, err := os.Stat(filepath.Join(root, tasks.StateBlocked, "mine", "decision.md")); err != nil {
		t.Fatalf("the loop box could not block its own task: %v", err)
	}
}

// The limit is the loop box's alone: an interactive session still writes and closes a task nobody
// holds without claiming it first, as before.
func TestSessionBoxStillChangesAnUnclaimedTask(t *testing.T) {
	root := queue(t, map[string]string{"free": tasks.StateInProgress, "park": tasks.StateInProgress})
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	sess.mustCall("tasks_append_log", map[string]any{"id": "free", "entry": "## now — a note"})
	sess.mustCall("tasks_update_state", map[string]any{"id": "free", "status": "in progress"})
	sess.mustCall("tasks_set_subtasks", map[string]any{"id": "free", "subtasks": []map[string]any{{"text": "first", "done": true}}})
	sess.mustCall("tasks_block", map[string]any{"id": "park", "question": "Ship it?", "why": "W", "options": []string{"A — yes"}, "recommendation": "A"})
	if _, err := os.Stat(filepath.Join(root, tasks.StateBlocked, "park", "decision.md")); err != nil {
		t.Fatalf("the session could not block an unclaimed task: %v", err)
	}
}

// A session's tasks_unblock still returns the task to todo, and the host notes the answer as one the
// session passed on, not as one a person gave on the host.
func TestSessionUnblockIsRecordedAsRelayed(t *testing.T) {
	root := queue(t, map[string]string{"parked": tasks.StateInProgress})
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	sess.mustCall("tasks_block", map[string]any{"id": "parked", "question": "Ship it?", "why": "W", "options": []string{"A — yes"}, "recommendation": "A"})
	sess.mustCall("tasks_unblock", map[string]any{"id": "parked", "answer": "Yes, ship it."})
	decisions, _, err := tasks.SourcedTaskDecisions(root, "parked", filepath.Join(root, tasks.StateTodo, "parked"))
	if err != nil || len(decisions) != 1 || decisions[0].Answer != "Yes, ship it." ||
		decisions[0].Source != tasks.AnswerFromSession || decisions[0].Session != "claude" {
		t.Fatalf("decisions = %+v, %v; want the answer noted as relayed by the claude session", decisions, err)
	}
}

// A session cannot claim a todo task before its not_before time. The refusal names the time and
// the line that sets it, the task stays in todo with no claim, and tasks_list shows the time. A
// task whose time has passed is claimed like any other.
func TestSessionClaimRefusesATaskBeforeItsTime(t *testing.T) {
	root := queue(t, map[string]string{"later": tasks.StateTodo, "due": tasks.StateTodo})
	for id, at := range map[string]string{"later": "2999-06-15T12:00:00Z", "due": "2000-01-01T00:00:00Z"} {
		path := filepath.Join(root, tasks.StateTodo, id, "task.md")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(body), "---\n", "---\nnot_before: "+at+"\n", 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sess := newSession(t, newSessionServer(t, root, sessionActor(t, "claude", os.Getpid())))
	text := sess.mustRefuse("tasks_claim", map[string]any{"id": "later"})
	for _, want := range []string{"claim later: later cannot start before ", ", 2999 at ", ", the not_before time in its task.md; work another task, and leave that line for a person to change"} {
		if !strings.Contains(text, want) {
			t.Fatalf("claim before the time = %s\nwant it to contain %q", text, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateTodo, "later")); err != nil {
		t.Fatalf("a refused claim moved the task: %v", err)
	}
	if _, owned, err := tasks.ReadTaskOwnerRecord(root, "later"); err != nil || owned {
		t.Fatalf("a refused claim left a claim: %t, %v", owned, err)
	}
	listed := sess.mustCall("tasks_list", map[string]any{"state": "todo"})
	for _, want := range []string{`"not_before":"2999-06-15T12:00:00Z"`, `"not_before":"2000-01-01T00:00:00Z"`} {
		if !strings.Contains(listed, want) {
			t.Fatalf("tasks_list = %s\nwant it to contain %s", listed, want)
		}
	}
	sess.mustCall("tasks_claim", map[string]any{"id": "due"})
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "due")); err != nil {
		t.Fatalf("a task whose time has passed was not claimed: %v", err)
	}
}

func TestAssignmentStaysInItsLeasedQueue(t *testing.T) {
	root := queue(t, map[string]string{"other": tasks.StateTodo})
	workspace := filepath.Dir(filepath.Dir(root))
	second := queueIn(t, workspace, filepath.Join("second", ".agent", "tasks"), map[string]string{"mine": tasks.StateInProgress})
	finishChecklist(t, second, "mine")
	authority := Authority{Workspace: workspace, QueueRoots: []string{root, second}, Assigned: "mine"}
	if _, err := New(authority); err == nil {
		t.Fatal("multiple queues require a lease root")
	}
	authority.AssignedRoot = second
	authority.ValidateAssignedCompletion = func(CompletionClaim) error {
		// Model a concurrent queue move while the host validates the commit.
		return os.Rename(filepath.Join(second, tasks.StateInProgress, "mine"), filepath.Join(root, tasks.StateInProgress, "mine"))
	}
	server, err := New(authority)
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, server)
	sess.mustCall("tasks_get", map[string]any{"id": "other"})
	sess.mustCall("tasks_append_log", map[string]any{"id": "mine", "entry": "ready"})
	for _, check := range []struct {
		name string
		args map[string]any
	}{
		{"tasks_complete", map[string]any{"id": "mine", "unrun_checks": []string{}}},
		{"tasks_append_log", map[string]any{"id": "mine", "entry": "late"}},
		{"tasks_wait", map[string]any{"id": "mine", "on": "other", "reason": "dependency"}},
	} {
		if got := sess.mustRefuse(check.name, check.args); !strings.Contains(got, "leased queue") {
			t.Fatalf("%s: %s", check.name, got)
		}
	}
	if queue, refused := server.proposalRoot(""); refused != nil || queue != second {
		t.Fatalf("default proposal drifted from the leased queue: %q %v", queue, refused)
	}
	if queue, refused := server.proposalRoot(root); refused != nil || queue != root {
		t.Fatalf("explicit proposal queue: %q %v", queue, refused)
	}
	if current, ok, err := tasks.CurrentTask(root, "mine"); err != nil || !ok || current.State != tasks.StateInProgress || server.listed(root, current).Assigned {
		t.Fatalf("moved task: %+v %v", current, err)
	}
}

func TestRetiredAssignmentRefusesLateToolCalls(t *testing.T) {
	root := queue(t, map[string]string{"mine": tasks.StateInProgress})
	server := newServer(t, root, "mine")
	sess := newSession(t, server)
	entry := map[string]any{"id": "mine", "entry": "work"}
	sess.mustCall("tasks_append_log", entry)
	server.Retire()
	for _, client := range []*session{sess, newSession(t, server)} {
		if got := client.mustRefuse("tasks_append_log", entry); !strings.Contains(got, "session has ended") {
			t.Fatal(got)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "mine", "log.md"))
	if err != nil || strings.Count(string(data), "work") != 1 {
		t.Fatalf("log after retirement: %s %v", data, err)
	}
}

func TestAssignmentFollowsMovesButRefusesAReplacementDuringCompletion(t *testing.T) {
	for _, replace := range []string{"folder", "queue", "neither"} {
		t.Run(replace, func(t *testing.T) {
			root := queue(t, map[string]string{"mine": tasks.StateTodo})
			workspace := filepath.Dir(filepath.Dir(root))
			a, err := tasks.AssignLoopTaskExcept([]string{root}, tasks.TaskLeaseOwner{RunID: "work", PID: os.Getpid(), Provider: "codex", Target: "codex"}, "mine", nil)
			if err != nil || a.Lease == nil {
				t.Fatalf("assign: %v", err)
			}
			defer a.Lease.Release()
			finishChecklist(t, root, "mine")
			secretCalls := 0
			server, err := New(Authority{Workspace: workspace, QueueRoots: []string{root}, Assigned: "mine",
				CheckAssignment: a.Lease.CheckAssignment,
				RequestSecret:   func(string, string) (string, error) { secretCalls++; return "pending", nil },
				ValidateAssignedCompletion: func(CompletionClaim) error {
					if replace == "neither" {
						return nil
					}
					path := a.Task.Item.Dir
					if replace == "queue" {
						path = root
					}
					if err := os.Rename(path, path+".previous"); err != nil {
						return err
					}
					return os.CopyFS(path, os.DirFS(path+".previous"))
				}})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Retire()
			session := newSession(t, server)
			session.mustCall("tasks_append_log", map[string]any{"id": "mine", "entry": "Earlier work."})
			args := map[string]any{"id": "mine", "unrun_checks": []string{}}
			if replace == "neither" {
				session.mustCall("tasks_complete", args)
				if err := a.Lease.CheckAssignment(root, "mine", tasks.StateDone); err != nil {
					t.Fatal(err)
				}
				if err := a.Lease.Release(); err != nil {
					t.Fatal(err)
				}
				if err := a.Lease.CheckAssignment(root, "mine", tasks.StateDone); err == nil {
					t.Fatal("released assignment still valid")
				}
				return
			}
			for _, call := range []struct {
				name string
				args map[string]any
			}{
				{"tasks_complete", args},
				{"tasks_append_log", map[string]any{"id": "mine", "entry": "Late change."}},
				{"secrets_request", map[string]any{"name": "TOKEN", "reason": "Check assignment."}},
			} {
				if got := session.mustRefuse(call.name, call.args); !strings.Contains(got, "changed during this attempt") {
					t.Fatalf("%s: %s", call.name, got)
				}
			}
			body, err := os.ReadFile(filepath.Join(a.Task.Item.Dir, "log.md"))
			if err != nil || strings.Contains(string(body), "Late change.") || secretCalls != 0 {
				t.Fatalf("changed replacement or requested secret: %s, %v, calls %d", body, err, secretCalls)
			}
			if err := tasks.MoveTaskDir(root, a.Task.Item, tasks.StateDone); err != nil {
				t.Fatal(err)
			}
			if err := a.Lease.MarkCompleted(filepath.Join(root, tasks.StateDone, "mine")); err == nil || !strings.Contains(err.Error(), "changed during this attempt") {
				t.Fatalf("completion receipt: %v", err)
			}
		})
	}
}

func TestAssignedTaskOutputHandoff(t *testing.T) {
	for _, op := range []string{"complete", "block", "wait", "external", "replacement", "retry"} {
		t.Run(op, func(t *testing.T) {
			root, _ := committedQueue(t, map[string]string{"mine": tasks.StateTodo, "other": tasks.StateTodo})
			a, err := tasks.AssignLoopTaskExcept([]string{root}, tasks.TaskLeaseOwner{RunID: "work", PID: os.Getpid(), Provider: "codex", Target: "codex"}, "mine", nil)
			if err != nil || a.Lease == nil {
				t.Fatalf("assign: %v", err)
			}
			defer a.Lease.Release()
			finishChecklist(t, root, "mine")
			workspace := filepath.Dir(filepath.Dir(root))
			optional := filepath.Join(workspace, "member/.agent/tasks")
			server, err := New(Authority{Workspace: workspace, QueueRoots: []string{root, optional}, Assigned: "mine", AssignedRoot: root, OutputLease: a.Lease})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Retire()
			session := newSession(t, server)
			draft := t.TempDir()
			host := a.Task.Item.Dir
			swap := op == "replacement"
			finish, err := server.StartOutputs(draft, func(name string) error {
				if !swap {
					return nil
				}
				swap = false
				if err := os.Rename(host, host+".saved"); err != nil {
					return err
				}
				return os.CopyFS(host, os.DirFS(host+".saved"))
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			evidence := filepath.Join(draft, "artifacts", "proof")
			if err := os.WriteFile(evidence, []byte("saved"), 0600); err != nil {
				t.Fatal(err)
			}
			state := tasks.StateDone
			args := map[string]any{"id": "mine", "unrun_checks": []string{}}
			switch op {
			case "external":
				if err := tasks.MoveTaskDir(root, a.Task.Item, tasks.StateBlocked); err != nil {
					t.Fatal(err)
				}
				session.mustCall("tasks_list", map[string]any{})
				if err := finish(); err == nil {
					t.Fatal("discarded unsaved work after external move")
				}
				return
			case "replacement":
				session.mustRefuse("tasks_complete", args)
				if err := finish(); err == nil {
					t.Fatal("accepted replacement")
				}
				if _, err := os.Stat(filepath.Join(host, "artifacts", "proof")); !os.IsNotExist(err) {
					t.Fatalf("replacement changed: %v", err)
				}
				return
			case "block":
				state = tasks.StateBlocked
				session.mustCall("tasks_block", map[string]any{"id": "mine", "question": "Which?", "why": "Needed", "options": []string{"A — first", "B — second"}, "recommendation": "A — first"})
			case "wait":
				state = tasks.StateTodo
				session.mustCall("tasks_wait", map[string]any{"id": "mine", "on": "other", "reason": "order"})
			default:
				if op == "retry" {
					if err := os.Symlink("proof", evidence+".link"); err != nil {
						t.Fatal(err)
					}
					session.mustRefuse("tasks_complete", args)
					if err := os.Remove(evidence + ".link"); err != nil {
						t.Fatal(err)
					}
				}
				scratch := filepath.Join(draft, "tmp", "build")
				if err := os.WriteFile(scratch, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(scratch, 65<<20); err != nil {
					t.Fatal(err)
				}
				session.mustCall("tasks_complete", args)
			}
			if err := os.WriteFile(evidence, []byte("late"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(filepath.Join(root, state, "mine", "artifacts", "proof")); err != nil || string(body) != "saved" {
				t.Fatalf("saved evidence %q %v", body, err)
			}
		})
	}
}

func TestSessionFilesSurviveTemporaryLeaseAndReachHost(t *testing.T) {
	root := queue(t, map[string]string{"work": tasks.StateTodo, "next": tasks.StateTodo})
	actor := sessionActor(t, "editor", os.Getpid())
	server := newSessionServer(t, root, actor)
	sess := newSession(t, server)
	dirs := map[string]string{}
	var completed []string
	finish, err := server.StartSessionOutputs(func(queue, id string) (string, func(string) error, error) {
		if queue != root {
			t.Fatalf("wrong project %s", queue)
		}
		dir := t.TempDir()
		dirs[id] = dir
		return dir, nil, nil
	}, func(_ map[string]string, done []string) error {
		completed = append(completed, done...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_claim", map[string]any{"id": "work"})
	draft := dirs["work"]
	if draft == "" {
		t.Fatal("claim did not supply private folders")
	}
	proof := filepath.Join("artifacts", "done.txt")
	if err := os.WriteFile(filepath.Join(draft, proof), []byte("verified"), 0600); err != nil {
		t.Fatal(err)
	}
	item, ok, err := tasks.CurrentTask(root, "work")
	if err != nil || !ok {
		t.Fatal("missing task", err)
	}
	lease, _, err := tasks.TryTaskLease(root, item, tasks.TaskLeaseOwner{RunID: "busy", PID: os.Getpid(), Provider: "claude"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	sess.mustCall("tasks_list", map[string]any{})
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_list", map[string]any{})
	if draft != dirs["work"] {
		t.Fatal("brief contention discarded the private draft")
	}
	sess.mustCall("tasks_update_state", map[string]any{"id": "work", "needs_host": "sign on host"})
	if got, err := os.ReadFile(filepath.Join(item.Dir, proof)); err != nil || string(got) != "verified" {
		t.Fatalf("handoff omitted evidence %q %v", got, err)
	}
	if len(server.sessionFiles.active) != 0 {
		t.Fatal("handed-off task still writable")
	}
	// A claim made by the supervisor after launch also gets a fresh slot.
	next, ok, err := tasks.CurrentTask(root, "next")
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := tasks.ClaimSessionTask(root, next, actor); err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_list", map[string]any{})
	if dirs["next"] == "" {
		t.Fatal("adopted claim absent")
	}
	if err := os.WriteFile(filepath.Join(dirs["next"], proof), []byte("result"), 0600); err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_set_subtasks", map[string]any{"id": "next", "subtasks": []map[string]any{{"text": "first", "done": true}, {"text": "second", "done": true}}})
	sess.mustCall("tasks_complete", map[string]any{"id": "next", "unrun_checks": []string{}})
	if !slices.Contains(completed, filepath.Join(root, "next")) {
		t.Fatal("missing completion refresh")
	}
	if got, err := os.ReadFile(filepath.Join(root, tasks.StateDone, "next", proof)); err != nil || string(got) != "result" {
		t.Fatalf("completion omitted evidence %q: %v", got, err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionFilesFollowSubprojectBlockAndUnblock(t *testing.T) {
	root := queue(t, nil)
	workspace := filepath.Dir(filepath.Dir(root))
	member := queueIn(t, workspace, "api/.agent/tasks", map[string]string{"question": tasks.StateTodo})
	actor := sessionActor(t, "editor", os.Getpid())
	server, err := New(Authority{Workspace: workspace, QueueRoots: []string{root, member}, Session: &actor, Owner: tasks.TaskLeaseOwner{PID: os.Getpid(), Provider: actor.Label, Target: actor.Label}})
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, server)
	var dir string
	finish, err := server.StartSessionOutputs(func(queue, id string) (string, func(string) error, error) {
		if queue != member || id != "question" {
			t.Fatal("wrong task")
		}
		dir = t.TempDir()
		return dir, nil, nil
	}, func(map[string]string, []string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_claim", map[string]any{"id": "question"})
	path := filepath.Join("screenshots", "view.png")
	if dir == "" {
		t.Fatal("missing output folder")
	}
	if err := os.WriteFile(filepath.Join(dir, path), []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_block", map[string]any{"id": "question", "question": "Which region?", "why": "Choose a region", "options": []string{"A. North", "B. South"}, "recommendation": "A"})
	if err := os.WriteFile(filepath.Join(dir, path), []byte("late"), 0600); err != nil {
		t.Fatal(err)
	}
	sess.mustCall("tasks_unblock", map[string]any{"id": "question", "answer": "North"})
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(member, tasks.StateTodo, "question", path)); err != nil || string(data) != "saved" {
		t.Fatalf("wrong evidence %q: %v", data, err)
	}
}

func checkCompletionPending(t *testing.T, sess *session, state string, pending bool) {
	t.Helper()
	for _, text := range []string{
		sess.mustCall("tasks_get", map[string]any{"id": "work"}),
		sess.mustCall("tasks_list", map[string]any{"query": "work", "state": state}),
	} {
		if !strings.Contains(text, `"state":"`+state+`"`) || strings.Contains(text, `"completion_pending":true`) != pending {
			t.Fatalf("want %s, completion pending %v: %s", state, pending, text)
		}
	}
}

func TestDeferredSessionCompletion(t *testing.T) {
	for _, scenario := range []string{"publish", "folder", "folder changed", "evidence", "open checklist", "reclaim", "replace", "refused save", "other commit"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			folder := strings.HasPrefix(scenario, "folder")
			if folder {
				repo = t.TempDir()
			} else {
				git("commit", "-qm", "start", "--allow-empty")
			}
			base := ""
			if !folder {
				base = forkspace.GitOut(repo, "rev-parse", "HEAD")
			}
			root := queueIn(t, repo, filepath.Join(".agent", "tasks"), map[string]string{"work": tasks.StateTodo})
			actor := sessionActor(t, "claude", os.Getpid())
			server := newSessionServer(t, root, actor)
			var saved tasks.SessionCompletion
			if err := server.DeferSessionCompletion(repo, folder, func(c tasks.SessionCompletion) error {
				if scenario == "refused save" {
					return os.ErrPermission
				}
				saved = c
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			sess := newSession(t, server)
			args := map[string]any{"id": "work"}
			var slot string
			var opened int
			prepare := func(_, _ string) (string, func(string) error, error) {
				opened++
				slot = t.TempDir()
				return slot, nil, nil
			}
			refresh := func(map[string]string, []string) error { return nil }
			end, err := server.StartSessionOutputs(prepare, refresh)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if end != nil {
					if err := end(); err != nil {
						t.Error(err)
					}
				}
			}()
			sess.mustCall("tasks_claim", args)
			proof := filepath.Join("artifacts", "proof.txt")
			if err := os.WriteFile(filepath.Join(slot, proof), []byte("first"), 0600); err != nil {
				t.Fatal(err)
			}
			sess.mustCall("tasks_set_subtasks", map[string]any{"id": "work", "subtasks": []map[string]any{{"text": "first", "done": true}, {"text": "second", "done": true}}})
			tip := ""
			if !folder {
				git("commit", "-qm", "work\n\nCoop-Task: work", "--allow-empty")
				tip = forkspace.GitOut(repo, "rev-parse", "HEAD")
			}
			request := map[string]any{"id": "work", "unrun_checks": []string{}}
			if scenario == "refused save" {
				sess.mustRefuse("tasks_complete", request)
				checkCompletionPending(t, sess, "in_progress", false)
				sess.mustCall("tasks_append_log", map[string]any{"id": "work", "entry": "## still available"})
				return
			}
			if text := sess.mustCall("tasks_complete", request); !strings.Contains(text, "Completion pending") || !strings.Contains(text, "when the session exits") || !strings.Contains(text, "stays open") || saved.Head != tip {
				t.Fatalf("request: %s %+v", text, saved)
			}
			checkCompletionPending(t, sess, "in_progress", true)
			if err := os.WriteFile(filepath.Join(slot, proof), []byte("late"), 0600); err != nil {
				t.Fatal(err)
			}
			sess.mustRefuse("tasks_release", args)
			sess.mustRefuse("tasks_complete", request)
			if text := sess.mustRefuse("tasks_append_log", map[string]any{"id": "work", "entry": "## late change"}); !strings.Contains(text, "waiting") {
				t.Fatal(text)
			}
			item, ok, err := tasks.CurrentTask(root, "work")
			if err != nil || !ok || item.State != tasks.StateInProgress {
				t.Fatalf("early close: %v %v", item, err)
			}
			if err := end(); err != nil {
				t.Fatal(err)
			}
			end = nil
			resumed := newSessionServer(t, root, actor)
			if err := resumed.DeferSessionCompletion(repo, folder, func(tasks.SessionCompletion) error { return os.ErrInvalid }, saved); err != nil {
				t.Fatal(err)
			}
			end, err = resumed.StartSessionOutputs(prepare, refresh)
			if err != nil {
				t.Fatal(err)
			}
			reopened := newSession(t, resumed)
			checkCompletionPending(t, reopened, "in_progress", true)
			reopened.mustRefuse("tasks_claim", args)
			if data, err := os.ReadFile(filepath.Join(item.Dir, proof)); err != nil || string(data) != "first" || opened != 1 {
				t.Fatalf("late evidence or reopened slot: %s %d %v", data, opened, err)
			}
			switch scenario {
			case "folder changed":
				if err := os.Mkdir(filepath.Join(repo, ".git"), 0700); err != nil {
					t.Fatal(err)
				}
			case "evidence":
				// Notes and screenshots can arrive while the update waits.
				for _, name := range []string{"log.md", "screenshots/late.png"} {
					at := filepath.Join(item.Dir, name)
					if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0755), os.WriteFile(at, []byte("changed"), 0644)); err != nil {
						t.Fatal(err)
					}
				}
			case "open checklist":
				at := filepath.Join(item.Dir, "task.md")
				body, err := os.ReadFile(at)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(at, append(body, "\n- [ ] one more\n"...), 0644); err != nil {
					t.Fatal(err)
				}
			case "reclaim":
				if err := tasks.ReleaseSessionTask(root, item, actor); err != nil {
					t.Fatal(err)
				}
				item, _, _ = tasks.CurrentTask(root, "work")
				if _, err := tasks.ClaimSessionTask(root, item, actor); err != nil {
					t.Fatal(err)
				}
				item, _, _ = tasks.CurrentTask(root, "work")
			case "replace":
				if err := os.Rename(item.Dir, filepath.Join(root, "old")); err != nil {
					t.Fatal(err)
				}
				writeTask(t, item.Dir, "work")
			case "other commit":
				tip = base
			}
			_, err = tasks.FinishSessionCompletion(repo, saved, tip)
			if scenario != "publish" && scenario != "folder" && scenario != "evidence" {
				if err == nil {
					t.Fatal("accepted changed task")
				}
				if _, err := os.Stat(item.Dir); err != nil {
					t.Fatal("moved task on refusal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.FinishSessionCompletion(repo, saved, tip); err != nil {
				t.Fatalf("replay: %v", err)
			}
			item, ok, err = tasks.CurrentTask(root, "work")
			if err != nil || !ok || item.State != tasks.StateDone || !tasks.HasCompletionReceipt(root, item) {
				t.Fatalf("receipt: %v %v", item, err)
			}
			checkCompletionPending(t, reopened, "done", false)
		})
	}
}

// Both providers belong to one supervisor. A parked provider may still
// hold an output slot when another asks the host to finish the task.
func TestSessionSpareSealsCompletion(t *testing.T) {
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	repo, git := gitrepo.New(t)
	git("commit", "-qm", "start", "--allow-empty")
	root := queueIn(t, repo, filepath.Join(".agent", "tasks"), map[string]string{"work": tasks.StateTodo})
	actor := sessionActor(t, "editor", os.Getpid())
	args := map[string]any{"id": "work"}
	var requests []json.RawMessage
	var locked bool
	attach := func() *Server {
		t.Helper()
		s := newSessionServer(t, root, actor)
		if err := s.DeferSessionCompletion(repo, false, func(c tasks.SessionCompletion) error {
			if !locked {
				return os.ErrInvalid
			}
			data, err := json.Marshal(c)
			requests = append(requests, data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.SynchronizeEditorTasks(func() ([]json.RawMessage, func(), error) {
			if locked {
				return nil, nil, os.ErrInvalid
			}
			locked = true
			return requests, func() { locked = false }, nil
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	active := newSession(t, attach())
	active.mustCall("tasks_claim", args)
	active.mustCall("tasks_set_subtasks", map[string]any{"id": "work", "subtasks": []map[string]any{{"text": "first", "done": true}, {"text": "second", "done": true}}})
	spare := attach()
	var slot string
	end, err := spare.StartSessionOutputs(func(_, _ string) (string, func(string) error, error) {
		slot = t.TempDir()
		return slot, nil, nil
	}, func(map[string]string, []string) error { return nil })
	if err != nil || slot == "" {
		t.Fatalf("attach: %v", err)
	}
	if err := os.WriteFile(filepath.Join(slot, "artifacts", "proof"), []byte("later"), 0600); err != nil {
		t.Fatal(err)
	}
	git("commit", "--allow-empty", "-qm", "work\n\nCoop-Task: work")
	if text := active.mustCall("tasks_complete", map[string]any{"id": "work", "unrun_checks": []string{}}); !strings.Contains(text, "after the editor turn ends") {
		t.Fatal(text)
	}
	other := newSession(t, spare)
	checkCompletionPending(t, other, "in_progress", true)
	other.mustRefuse("tasks_release", args)
	other.mustRefuse("tasks_append_log", map[string]any{"id": "work", "entry": "## late"})
	if err := end(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "work", "artifacts", "proof")); !os.IsNotExist(err) || locked || len(requests) != 1 {
		t.Fatalf("stale task write or lock: %v", err)
	}
}
