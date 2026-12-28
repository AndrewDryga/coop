package taskmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// session drives one Serve loop over an in-memory connection pair.
type session struct {
	t       *testing.T
	conn    net.Conn
	reader  *bufio.Reader
	done    chan error
	stopped chan struct{}
	cancel  context.CancelFunc
	next    int
}

func newSession(t *testing.T, s *Server) *session {
	t.Helper()
	client, server := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() { defer close(stopped); done <- s.Serve(ctx, server) }()
	sess := &session{t: t, conn: client, reader: bufio.NewReaderSize(client, 8<<20), done: done, stopped: stopped, cancel: cancel}
	t.Cleanup(func() {
		cancel()
		client.Close()
		server.Close()
		select {
		case <-stopped:
		case <-time.After(wait.Deadline):
			t.Error("task MCP server did not stop")
		}
	})
	return sess
}

func (s *session) send(raw string) {
	s.t.Helper()
	if _, err := io.WriteString(s.conn, raw+"\n"); err != nil {
		s.t.Fatalf("write: %v", err)
	}
}

func (s *session) read() map[string]any {
	s.t.Helper()
	_ = s.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := s.reader.ReadBytes('\n')
	if err != nil {
		s.t.Fatalf("read: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(line, &frame); err != nil {
		s.t.Fatalf("decode %q: %v", line, err)
	}
	return frame
}

// request sends a JSON-RPC request and returns its reply.
func (s *session) request(method string, params any) map[string]any {
	s.t.Helper()
	s.next++
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.next, "method": method, "params": params})
	s.send(string(body))
	reply := s.read()
	if got, _ := reply["id"].(float64); int(got) != s.next {
		s.t.Fatalf("reply id = %v, want %d: %v", reply["id"], s.next, reply)
	}
	return reply
}

// call runs a tool and returns its text and whether it was flagged as an error.
func (s *session) call(name string, args map[string]any) (string, bool) {
	s.t.Helper()
	reply := s.request("tools/call", map[string]any{"name": name, "arguments": args})
	result, ok := reply["result"].(map[string]any)
	if !ok {
		s.t.Fatalf("tools/call %s: no result in %v", name, reply)
	}
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	isError, _ := result["isError"].(bool)
	return text, isError
}

func (s *session) mustCall(name string, args map[string]any) string {
	s.t.Helper()
	text, isError := s.call(name, args)
	if isError {
		s.t.Fatalf("%s refused: %s", name, text)
	}
	return text
}

func (s *session) mustRefuse(name string, args map[string]any) string {
	s.t.Helper()
	text, isError := s.call(name, args)
	if !isError {
		s.t.Fatalf("%s should have been refused, got: %s", name, text)
	}
	return text
}

func rpcErrorCode(t *testing.T, reply map[string]any) int {
	t.Helper()
	e, ok := reply["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected an error reply, got %v", reply)
	}
	return int(e["code"].(float64))
}

// queue builds a fixture queue with one task per requested state and returns its root,
// <workspace>/.agent/tasks, as the repository's own queue sits in the folder the box mounts.
func queue(t *testing.T, ids map[string]string) string {
	t.Helper()
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	return queueIn(t, t.TempDir(), filepath.Join(".agent", "tasks"), ids)
}

// queueIn builds a fixture queue at rel inside workspace, where a subproject's queue sits in the
// repository, and returns its root.
func queueIn(t *testing.T, workspace, rel string, ids map[string]string) string {
	t.Helper()
	root := filepath.Join(workspace, rel)
	if err := tasks.ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	for id, state := range ids {
		writeTask(t, filepath.Join(root, state, id), id)
	}
	return root
}

// outboxIn makes a fork proposal outbox in the workspace of the queue at root, which a fork's
// outbox shares with its queue.
func outboxIn(t *testing.T, root string) string {
	t.Helper()
	outbox := filepath.Join(filepath.Dir(filepath.Dir(root)), "proposals")
	if err := os.Mkdir(outbox, 0o755); err != nil {
		t.Fatal(err)
	}
	return outbox
}

func writeTask(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	title := "Title of " + id
	files := map[string]string{
		"task.md": "---\nid: " + id + "\ntitle: " + title + "\nlabels: []\nupdated: 2026-09-10T00:00:00Z\n---\n\n# " + title + "\n\n" +
			"**Context:** some context\n\n**Acceptance criteria:** gate green\n\n**Approach:** boring\n\n## Subtasks\n- [x] first\n- [ ] second\n",
		"state.md": "# State — " + title + "\n\n**Status:** in progress\n**Done so far:** first\n**Next action:** second\n**Traps:** —\n",
		"log.md":   "# Log — " + title + "\n\n## 2026-09-10 — first\n- Did the first subtask.\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// newServer serves the fixture queue at root, which sits at <workspace>/.agent/tasks as the
// repository's own queue does.
func newServer(t *testing.T, root, assigned string) *Server {
	t.Helper()
	s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: assigned,
		Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A tool that names a task opens only that task's folders, so a call costs the same with any
// number of archived tasks; tasks_complete too, whose close watches that task alone. An id in two
// states or two queues is still refused.
func TestToolsThatNameATaskReadOnlyThatTask(t *testing.T) {
	ids := map[string]string{"mine": tasks.StateInProgress, "other": tasks.StateInProgress}
	for i := range 20 {
		ids[fmt.Sprintf("archived-%02d", i)] = tasks.StateDone
	}
	root := queue(t, ids)
	sess := newSession(t, newServer(t, root, "mine"))
	before := tasks.TaskTreeReads()
	sess.mustCall("tasks_get", map[string]any{"id": "mine"})
	sess.mustCall("tasks_append_log", map[string]any{"id": "mine", "entry": "## today — noted"})
	sess.mustCall("tasks_update_state", map[string]any{"id": "mine", "status": "in progress"})
	if reads := tasks.TaskTreeReads() - before; reads != 0 {
		t.Fatalf("three tool calls on one task read the whole queue %d times", reads)
	}
	// A task no run is assigned closes on the host, as `coop tasks done` closes it. A loop's box
	// changes only its own task, so this server has no assignment.
	sess = newSession(t, newServer(t, root, ""))
	sess.mustCall("tasks_set_subtasks", map[string]any{"id": "other", "subtasks": []map[string]any{{"text": "first", "done": true}}})
	sess.mustCall("tasks_complete", map[string]any{"id": "other", "unrun_checks": []string{}})
	if _, err := os.Stat(filepath.Join(root, tasks.StateDone, "other")); err != nil {
		t.Fatalf("tasks_complete did not close the task: %v", err)
	}
	if reads := tasks.TaskTreeReads() - before; reads != 0 {
		t.Fatalf("tool calls that close one task read the whole queue %d times", reads)
	}

	writeTask(t, filepath.Join(root, tasks.StateTodo, "archived-00"), "archived-00")
	if text := sess.mustRefuse("tasks_get", map[string]any{"id": "archived-00"}); !strings.Contains(text, "multiple lifecycle states") {
		t.Fatalf("an id in two states = %s", text)
	}
	second := queueIn(t, filepath.Dir(filepath.Dir(root)), filepath.Join("second", ".agent", "tasks"), map[string]string{"mine": tasks.StateTodo})
	twoQueues, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root, second},
		Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	if text := newSession(t, twoQueues).mustRefuse("tasks_get", map[string]any{"id": "mine"}); !strings.Contains(text, "exists in 2 queues") {
		t.Fatalf("an id in two queues = %s", text)
	}
}

func TestNewNeedsAQueueRoot(t *testing.T) {
	if _, err := New(Authority{}); err == nil {
		t.Fatal("an authority without queue roots must be refused")
	}
}

// The tools open every queue and the outbox from the workspace the box mounts, so the server
// refuses an authority without one, or with a folder it could not reach from it.
func TestNewKeepsEveryFolderInsideTheWorkspace(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, ".agent", "tasks")
	for name, authority := range map[string]Authority{
		"no workspace":       {QueueRoots: []string{root}},
		"relative workspace": {Workspace: "repo", QueueRoots: []string{root}},
		"relative queue":     {Workspace: workspace, QueueRoots: []string{filepath.Join(".agent", "tasks")}},
		"queue outside":      {Workspace: workspace, QueueRoots: []string{root, filepath.Join(t.TempDir(), ".agent", "tasks")}},
		"queue above":        {Workspace: root, QueueRoots: []string{workspace}},
		"outbox outside":     {Workspace: workspace, QueueRoots: []string{root}, ProposalOutbox: filepath.Join(workspace, "..", "proposals")},
	} {
		if _, err := New(authority); err == nil {
			t.Errorf("%s: New accepted %+v", name, authority)
		}
	}
	inside := Authority{Workspace: workspace, QueueRoots: []string{root, filepath.Join(workspace, "api", ".agent", "tasks")},
		ProposalOutbox: filepath.Join(workspace, "proposals")}
	if _, err := New(inside); err != nil {
		t.Errorf("queues and an outbox inside the workspace were refused: %v", err)
	}
}

func TestHandshakeEchoesAKnownProtocolVersionAndListsExactlyTheToolSet(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	reply := sess.request("initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "0"}})
	result := reply["result"].(map[string]any)
	if result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion = %v, want the client's own", result["protocolVersion"])
	}
	if result["serverInfo"].(map[string]any)["name"] != ServerName {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	if _, ok := result["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatalf("capabilities = %v, want tools", result["capabilities"])
	}
	sess.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	// A notification gets no reply; the next reply must be to the list request.
	reply = sess.request("tools/list", nil)
	var names []string
	for _, tool := range reply["result"].(map[string]any)["tools"].([]any) {
		m := tool.(map[string]any)
		names = append(names, m["name"].(string))
		schema := m["inputSchema"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Fatalf("tool %s schema = %v", m["name"], schema)
		}
	}
	want := []string{"tasks_list", "tasks_get", "tasks_update_state", "tasks_append_log", "tasks_complete", "tasks_block", "tasks_wait", "tasks_set_waits_on", "tasks_set_subtasks", "tasks_propose", "secrets_request"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools/list = %v, want exactly %v", names, want)
	}
	if !slices.Equal(ToolNames(), want) {
		t.Fatalf("ToolNames() = %v", ToolNames())
	}
	if reply := sess.request("ping", nil); reply["error"] != nil {
		t.Fatalf("ping = %v", reply)
	}
}

func TestUnknownProtocolVersionGetsTheServersOwn(t *testing.T) {
	root := queue(t, nil)
	sess := newSession(t, newServer(t, root, ""))
	reply := sess.request("initialize", map[string]any{"protocolVersion": "1999-01-01"})
	if got := reply["result"].(map[string]any)["protocolVersion"]; got != protocolVersion {
		t.Fatalf("protocolVersion = %v, want %s", got, protocolVersion)
	}
}

func TestProtocolFaults(t *testing.T) {
	root := queue(t, nil)
	sess := newSession(t, newServer(t, root, ""))
	sess.send(`{not json`)
	if code := rpcErrorCode(t, sess.read()); code != codeParse {
		t.Fatalf("malformed JSON code = %d, want %d", code, codeParse)
	}
	if code := rpcErrorCode(t, sess.request("exec", map[string]any{"command": "id"})); code != codeMethodNotFound {
		t.Fatalf("unknown method code = %d, want %d", code, codeMethodNotFound)
	}
	if code := rpcErrorCode(t, sess.request("tools/call", map[string]any{"name": "shell", "arguments": map[string]any{}})); code != codeInvalidParams {
		t.Fatalf("unknown tool code = %d, want %d", code, codeInvalidParams)
	}
	sess.send(`{"jsonrpc":"2.0","id":{"nested":1},"method":"ping"}`)
	if code := rpcErrorCode(t, sess.read()); code != codeInvalidRequest {
		t.Fatalf("object id code = %d, want %d", code, codeInvalidRequest)
	}
	sess.send(`{"id":7,"method":"ping"}`)
	if code := rpcErrorCode(t, sess.read()); code != codeInvalidRequest {
		t.Fatalf("missing jsonrpc code = %d, want %d", code, codeInvalidRequest)
	}
	// An oversized frame is refused and skipped; the session is still alive afterwards.
	sess.send(`{"jsonrpc":"2.0","id":99,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxFrameBytes) + `"}}`)
	if code := rpcErrorCode(t, sess.read()); code != codeParse {
		t.Fatalf("oversized frame code = %d, want %d", code, codeParse)
	}
	if reply := sess.request("ping", nil); reply["error"] != nil {
		t.Fatalf("session did not survive the oversized frame: %v", reply)
	}
}

func TestSessionEndsCleanlyOnPeerClose(t *testing.T) {
	root := queue(t, nil)
	sess := newSession(t, newServer(t, root, ""))
	sess.request("ping", nil)
	sess.conn.Close()
	select {
	case err := <-sess.done:
		if err != nil {
			t.Fatalf("Serve returned %v on a clean close", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the peer closed")
	}
}

func TestListAndGet(t *testing.T) {
	root := queue(t, map[string]string{"a-todo": tasks.StateTodo, "b-doing": tasks.StateInProgress, "c-done": tasks.StateDone})
	sess := newSession(t, newServer(t, root, "b-doing"))
	var listing struct {
		Tasks []listedTask `json:"tasks"`
		Done  int          `json:"done"`
		Hint  string       `json:"hint"`
	}
	if err := json.Unmarshal([]byte(sess.mustCall("tasks_list", nil)), &listing); err != nil {
		t.Fatal(err)
	}
	// With no state, finished tasks are counted, not listed: an archive holds thousands.
	if listing.Done != 1 || !strings.Contains(listing.Hint, "state: done") {
		t.Fatalf("tasks_list counted %d finished tasks, hint %q", listing.Done, listing.Hint)
	}
	if len(listing.Tasks) != 2 || listing.Tasks[0].ID != "a-todo" || listing.Tasks[0].State != "todo" ||
		!listing.Tasks[1].Assigned || listing.Tasks[1].Subtasks.Done != 1 || listing.Tasks[1].Subtasks.Total != 2 ||
		listing.Tasks[1].Queue != root {
		t.Fatalf("tasks_list = %+v", listing.Tasks)
	}
	if err := json.Unmarshal([]byte(sess.mustCall("tasks_list", map[string]any{"state": "done"})), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Tasks) != 1 || listing.Tasks[0].ID != "c-done" {
		t.Fatalf("filtered tasks_list = %+v", listing.Tasks)
	}
	sess.mustRefuse("tasks_list", map[string]any{"state": "shipped"})
	// A list of open tasks opens no archived task.md, so one nobody can read does not stop it.
	if err := os.MkdirAll(filepath.Join(root, tasks.StateDone, "broken", "task.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(sess.mustCall("tasks_list", map[string]any{"state": "todo"})), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Tasks) != 1 || listing.Tasks[0].ID != "a-todo" {
		t.Fatalf("tasks_list of todo = %+v", listing.Tasks)
	}
	sess.mustCall("tasks_list", nil)
	sess.mustRefuse("tasks_list", map[string]any{"state": "done"})
	if err := os.RemoveAll(filepath.Join(root, tasks.StateDone, "broken")); err != nil {
		t.Fatal(err)
	}
	var got struct {
		ID, Dir     string
		FilesSource string            `json:"files_source"`
		Files       map[string]string `json:"files"`
	}
	if err := json.Unmarshal([]byte(sess.mustCall("tasks_get", map[string]any{"id": "b-doing"})), &got); err != nil {
		t.Fatal(err)
	}
	if got.FilesSource != "editable task files in the checkout" || got.Dir != filepath.Join(root, tasks.StateInProgress, "b-doing") || !strings.Contains(got.Files["task.md"], "## Subtasks") ||
		!strings.Contains(got.Files["state.md"], "**Status:**") || got.Files["decision.md"] != "" {
		t.Fatalf("tasks_get = %+v", got)
	}
	if text := sess.mustRefuse("tasks_get", map[string]any{"id": "b"}); !strings.Contains(text, `no task with id "b"`) {
		t.Fatalf("a fragment must not resolve: %s", text)
	}
	sess.mustRefuse("tasks_get", map[string]any{"id": "b-doing", "verbose": true})
}

// An agent reads a result's text as it is, and pays for every byte of it.
func TestResultsKeepTaskTextReadableAndCompact(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateTodo})
	note := "\nRun `a && b < c` for <name> -> done.\n"
	path := filepath.Join(root, tasks.StateTodo, "t1", "task.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, note...), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, newServer(t, root, ""))
	text := s.mustCall("tasks_get", map[string]any{"id": "t1"})
	if !strings.Contains(text, "`a && b < c` for <name> -> done.") {
		t.Fatalf("tasks_get escaped the task's text: %s", text)
	}
	if strings.Contains(text, "\n") {
		t.Fatalf("tasks_get spends bytes on layout: %s", text)
	}
}

func TestStateLogAndSubtasksOnTheAssignedTask(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	dir := filepath.Join(root, tasks.StateInProgress, "t1")
	sess.mustCall("tasks_update_state", map[string]any{"id": "t1", "status": "in progress — step 2", "done_so_far": "one\ntwo", "next_action": "three", "traps": "—"})
	sess.mustCall("tasks_update_state", map[string]any{"id": "t1", "next_action": "four"})
	state, _ := os.ReadFile(filepath.Join(dir, "state.md"))
	if want := "# State — Title of t1\n\n**Status:** in progress — step 2\n**Done so far:** one\ntwo\n**Next action:** four\n**Traps:** —\n"; string(state) != want {
		t.Fatalf("state.md = %q", state)
	}
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "t1"})
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "t1", "traps": nil})
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "t1", "status": "a\nb", "done_so_far": "x", "next_action": "y", "traps": "z"})
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "t1", "status": "esc\x1b[31m", "done_so_far": "x", "next_action": "y", "traps": "z"})
	sess.mustCall("tasks_append_log", map[string]any{"id": "t1", "entry": "## 2026-09-10 — did a thing\n- because"})
	log, _ := os.ReadFile(filepath.Join(dir, "log.md"))
	if want := "# Log — Title of t1\n\n## 2026-09-10 — first\n- Did the first subtask.\n\n## 2026-09-10 — did a thing\n- because\n"; string(log) != want {
		t.Fatalf("log.md = %q", log)
	}
	sess.mustRefuse("tasks_append_log", map[string]any{"id": "t1", "entry": "\x00"})
	text := sess.mustCall("tasks_set_subtasks", map[string]any{"id": "t1", "subtasks": []map[string]any{{"text": "first", "done": true}, {"text": "second half", "done": true}, {"text": "third", "done": false}}})
	if !strings.Contains(text, "2/3") {
		t.Fatalf("set_subtasks = %s", text)
	}
	body, _ := os.ReadFile(filepath.Join(dir, "task.md"))
	if !strings.HasSuffix(string(body), "**Approach:** boring\n\n## Subtasks\n- [x] first\n- [x] second half\n- [ ] third\n") {
		t.Fatalf("task.md = %q", body)
	}
	items, err := tasks.ReadTaskTree(root)
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Subtasks, []bool{true, true, false}) {
		t.Fatalf("host counter reads %+v (%v)", items, err)
	}
	if code, err := tasks.CmdTasksFolder(root, root, []string{"lint"}); code != 0 || err != nil {
		t.Fatalf("coop tasks lint = %d %v", code, err)
	}
	sess.mustRefuse("tasks_set_subtasks", map[string]any{"id": "t1", "subtasks": []map[string]any{}})
	sess.mustRefuse("tasks_set_subtasks", map[string]any{"id": "t1", "subtasks": []map[string]any{{"text": "a\nb"}}})
}

func TestSubtasksSectionIsAppendedWhenAbsentAndKeepsTrailingSections(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	dir := filepath.Join(root, tasks.StateInProgress, "t1")
	base := "---\nid: t1\ntitle: T\n---\n\n# T\n\n**Context:** c\n\n**Acceptance criteria:** a\n\n**Approach:** p\n"
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "one"}}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(dir, "task.md"))
	if string(body) != base+"\n## Subtasks\n- [ ] one\n" {
		t.Fatalf("appended = %q", body)
	}
	withNotes := base + "\n## Subtasks\n- [ ] one\n- [ ] two\n\n## Notes\nkeep me\n"
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(withNotes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "one", Done: true}}); err != nil {
		t.Fatal(err)
	}
	body, _ = os.ReadFile(filepath.Join(dir, "task.md"))
	if string(body) != base+"\n## Subtasks\n- [x] one\n\n## Notes\nkeep me\n" {
		t.Fatalf("rewritten = %q", body)
	}
}

// A done task's receipt says it was accepted, even with open items, because a person can force-close
// it. A done folder without a receipt is an unowned move, and still has to show a finished checklist.
func TestCompleteOnADoneTaskGoesByItsReceipt(t *testing.T) {
	const open = "# t1\n\n## Subtasks\n- [ ] still open\n"
	t.Run("accepted with open items", func(t *testing.T) {
		root := queue(t, map[string]string{"t1": tasks.StateInProgress})
		finishChecklist(t, root, "t1")
		item, ok, err := tasks.CurrentTask(root, "t1")
		if err != nil || !ok {
			t.Fatalf("current task: %t, %v", ok, err)
		}
		if err := tasks.CompleteTrustedTask("", root, item); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, tasks.StateDone, "t1", "task.md"), []byte(open), 0o644); err != nil {
			t.Fatal(err)
		}
		if text := newSession(t, newServer(t, root, "t1")).mustCall("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}}); !strings.Contains(text, "already done") {
			t.Fatalf("complete on an accepted task = %s", text)
		}
	})
	t.Run("unowned move", func(t *testing.T) {
		root := queue(t, map[string]string{"t1": tasks.StateDone})
		if err := os.WriteFile(filepath.Join(root, tasks.StateDone, "t1", "task.md"), []byte(open), 0o644); err != nil {
			t.Fatal(err)
		}
		if text := newSession(t, newServer(t, root, "t1")).mustRefuse("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}}); !strings.Contains(text, "still open") {
			t.Fatalf("complete on an unowned move = %s", text)
		}
	})
}

func TestCompleteTheAssignedTaskMovesAndNormalizes(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	finishChecklist(t, root, "t1")
	sess := newSession(t, newServer(t, root, "t1"))
	sess.mustCall("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}})
	done := filepath.Join(root, tasks.StateDone, "t1")
	state, err := os.ReadFile(filepath.Join(done, "state.md"))
	if err != nil {
		t.Fatalf("task did not land in done: %v", err)
	}
	if !strings.Contains(string(state), "**Status:** complete\n") || !strings.Contains(string(state), "**Next action:** none\n") ||
		!strings.Contains(string(state), "**Done so far:** first\n") {
		t.Fatalf("state.md = %q", state)
	}
	if text := sess.mustCall("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}}); !strings.Contains(text, "already done") {
		t.Fatalf("second complete = %s", text)
	}
}

func TestAssignedCompletionRefusalCanBeRepairedInTheSameSession(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	finishChecklist(t, root, "t1")
	s := newServer(t, root, "t1")
	var ready atomic.Bool
	var checks atomic.Int32
	s.authority.ValidateAssignedCompletion = func(CompletionClaim) error {
		checks.Add(1)
		if !ready.Load() {
			return fmt.Errorf("missing Coop-Task binding")
		}
		return nil
	}
	sess := newSession(t, s)
	before, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "t1", "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := sess.mustRefuse("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}})
	if !strings.Contains(text, "missing Coop-Task binding") || !strings.Contains(text, "retry tasks_complete in this turn") {
		t.Fatalf("completion refusal lacks repair guidance: %s", text)
	}
	after, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "t1", "state.md"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("refused completion changed state: %q, %v", after, err)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateDone, "t1")); !os.IsNotExist(err) {
		t.Fatalf("refused task moved to done: %v", err)
	}
	ready.Store(true)
	sess.mustCall("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}})
	if checks.Load() != 2 {
		t.Fatalf("completion checks = %d, want a fresh check on both calls", checks.Load())
	}
	sess.mustCall("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}})
	if checks.Load() != 2 {
		t.Fatal("idempotent completion revalidated an already-moved task")
	}
}

func TestServerRetainsOnlyTheAssignedTerminalRefusal(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress, "t2": tasks.StateInProgress})
	finishChecklist(t, root, "t1")
	s := newServer(t, root, "t1")
	s.authority.ValidateAssignedCompletion = func(CompletionClaim) error { return errors.New("missing task binding") }
	sess := newSession(t, s)

	completeRefusal := sess.mustRefuse("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}})
	got, ok := s.LatestAssignedTerminalRefusal()
	if !ok || got.Action != "tasks_complete" || got.Detail != completeRefusal {
		t.Fatalf("completion refusal = %+v, %v; want exact %q", got, ok, completeRefusal)
	}

	// An ordinary tool error and another task's terminal error are not worker-exit guidance.
	sess.mustRefuse("tasks_update_state", map[string]any{"id": "t1"})
	sess.mustRefuse("tasks_block", map[string]any{"id": "t2"})
	if after, _ := s.LatestAssignedTerminalRefusal(); after != got {
		t.Fatalf("unrelated refusal replaced assigned terminal refusal: %+v", after)
	}

	blockRefusal := sess.mustRefuse("tasks_block", map[string]any{"id": "t1"})
	got, ok = s.LatestAssignedTerminalRefusal()
	if !ok || got.Action != "tasks_block" || got.Detail != blockRefusal || !strings.Contains(got.Detail, "question, why, options, recommendation") {
		t.Fatalf("block refusal = %+v, %v; want exact %q", got, ok, blockRefusal)
	}
}

func TestAssignedTaskCanCloseWithAnExplicitNoChangeOutcome(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	finishChecklist(t, root, "t1")
	s := newServer(t, root, "t1")
	s.authority.ValidateAssignedCompletion = func(claim CompletionClaim) error {
		if claim.Outcome != "already_satisfied" || claim.Reason != "Existing implementation covers the task." || claim.Evidence != "Commit for task-old; focused check passed." {
			t.Fatalf("claim = %+v", claim)
		}
		return nil
	}
	sess := newSession(t, s)
	before := taskFiles(t, root)
	for _, args := range []map[string]any{
		{"id": "t1", "unrun_checks": []string{}, "outcome": "already_satisfied"},
		{"id": "t1", "unrun_checks": []string{}, "outcome": "already_satisfied", "reason": "why", "evidence": nil},
		{"id": "t1", "unrun_checks": []string{}, "reason": "why", "evidence": "proof"},
	} {
		sess.mustRefuse("tasks_complete", args)
	}
	if !maps.Equal(before, taskFiles(t, root)) {
		t.Fatal("invalid no-change completion mutated task files")
	}
	text := sess.mustCall("tasks_complete", map[string]any{
		"id": "t1", "unrun_checks": []string{}, "outcome": "already_satisfied",
		"reason": "Existing implementation covers the task.", "evidence": "Commit for task-old; focused check passed.",
	})
	if !strings.Contains(text, "closed as already satisfied") {
		t.Fatalf("completion = %s", text)
	}
	dir := filepath.Join(root, tasks.StateDone, "t1")
	state, _ := os.ReadFile(filepath.Join(dir, "state.md"))
	log, _ := os.ReadFile(filepath.Join(dir, "log.md"))
	for _, want := range []string{"**Status:** complete — already satisfied", "Existing implementation covers the task.", "Commit for task-old; focused check passed."} {
		if !strings.Contains(string(state), want) {
			t.Fatalf("state lacks %q: %s", want, state)
		}
	}
	if !strings.Contains(string(log), "## Closure — already satisfied") {
		t.Fatalf("log = %s", log)
	}
}

func TestBlockTheAssignedTaskWritesItsDecision(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	sess.mustRefuse("tasks_block", map[string]any{"id": "t1", "question": "q", "why": "W", "options": []string{}, "recommendation": "r"})
	sess.mustCall("tasks_block", map[string]any{"id": "t1", "question": "Postgres or SQLite?", "why": "W", "options": []string{"A — Postgres: ops cost", "B — SQLite: single node"}, "recommendation": "A — scale matters"})
	blocked := filepath.Join(root, tasks.StateBlocked, "t1")
	decision, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
	if err != nil {
		t.Fatalf("task did not land in blocked with a decision: %v", err)
	}
	for _, want := range []string{"# Decision: Postgres or SQLite?\n\n**Blocks:** this task (t1).\n\n**Why it is blocked:** W\n", "**Options:**\n\n- **A.** Postgres: ops cost\n- **B.** SQLite: single node\n\n", "**Recommendation:** A — scale matters", "**Resolution:** <!-- Human: write your answer here"} {
		if !strings.Contains(string(decision), want) {
			t.Fatalf("decision.md lacks %q:\n%s", want, decision)
		}
	}
	if code, err := tasks.CmdTasksFolder(root, root, []string{"lint"}); code != 0 || err != nil {
		t.Fatalf("coop tasks lint = %d %v", code, err)
	}
}

// The box's options get their letters from Coop, and the recommendation names one by its letter. One
// that names no option is refused before the task moves, with the letters to choose from, so the
// agent can ask again; the real decisions this came from recommended "Yes, once there is more free
// disk" for the options "Yes, after you free disk space" and "No: you try it yourself".
func TestBlockLettersTheOptionsAndRefusesARecommendationThatNamesNone(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	args := func(recommendation string) map[string]any {
		return map[string]any{"id": "t1", "question": "Test it on a Python project?", "why": "W",
			"options":        []string{"Yes, after you free disk space.", "No: you try a Python project yourself."},
			"recommendation": recommendation}
	}
	refusal := sess.mustRefuse("tasks_block", args("Yes, once there is more free disk: it is the only real check."))
	if !strings.Contains(refusal, "the recommendation must start with the letter") || !strings.Contains(refusal, "(A or B)") {
		t.Errorf("refusal = %q, want the letters to choose from", refusal)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "t1", "task.md")); err != nil {
		t.Errorf("the refused block moved the task: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "t1", "decision.md")); !os.IsNotExist(err) {
		t.Errorf("the refused block wrote a decision: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateBlocked, "t1")); !os.IsNotExist(err) {
		t.Errorf("the refused block left a blocked folder: %v", err)
	}
	sess.mustCall("tasks_block", args("A. It is the only real check."))
	decision, err := os.ReadFile(filepath.Join(root, tasks.StateBlocked, "t1", "decision.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "- **A.** Yes, after you free disk space.\n- **B.** No: you try a Python project yourself.\n\n**Recommendation:** A. It is the only real check.\n"; !strings.Contains(string(decision), want) {
		t.Errorf("decision.md lacks %q:\n%s", want, decision)
	}
	got, _, err := tasks.SourcedTaskDecisions(root, "t1", filepath.Join(root, tasks.StateBlocked, "t1"))
	if err != nil || len(got) != 1 || got[0].Recommended != "A" || got[0].Options[0] != "A. Yes, after you free disk space." {
		t.Errorf("decisions = %+v, %v; want option A recommended", got, err)
	}
}

// Blocking from the box never loses an answer the human already gave: the answered decision goes
// into log.md before the new question replaces it, and the agent is told there was one.
func TestBlockKeepsAnEarlierAnswer(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	answered := "# Decision: Which database?\n\n**The decision:** Postgres or SQLite?\n\n**Resolution:** Postgres.\n"
	if err := os.WriteFile(filepath.Join(root, tasks.StateInProgress, "t1", "decision.md"), []byte(answered), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, newServer(t, root, "t1"))
	text := sess.mustCall("tasks_block", map[string]any{"id": "t1", "question": "Which region?", "why": "W", "options": []string{"A — eu-west"}, "recommendation": "A"})
	if !strings.Contains(text, `It had been answered ("Postgres.")`) {
		t.Fatalf("the agent was not told about the earlier answer: %s", text)
	}
	blocked := filepath.Join(root, tasks.StateBlocked, "t1")
	decision, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(blocked, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(decision), "# Decision: Which region?") || strings.Contains(string(decision), "Postgres") {
		t.Fatalf("decision.md does not carry the new question alone:\n%s", decision)
	}
	// The whole answered decision is filed, once — not just the line that was answered.
	for _, want := range []string{"## Answered decision, replaced by a new question",
		"> **The decision:** Postgres or SQLite?", "> **Resolution:** Postgres."} {
		if n := strings.Count(string(log), want); n != 1 {
			t.Fatalf("log.md carries %q %d times:\n%s", want, n, log)
		}
	}
}

// The loop counts only a commit made before the worker blocked its task as the work it blocked on,
// so tasks_block keeps the HEAD it read when it moved the assigned task: not one from a later
// question on the blocked task, and none it could not read, which still blocks the task.
func TestBlockRecordsTheCommitTheTaskBlockedAt(t *testing.T) {
	serve := func(read func() (string, error)) (*Server, string) {
		root := queue(t, map[string]string{"t1": tasks.StateInProgress})
		s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: "t1", BlockHead: read,
			Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}})
		if err != nil {
			t.Fatal(err)
		}
		return s, root
	}
	block := map[string]any{"id": "t1", "question": "Which region?", "why": "W", "options": []string{"A — eu-west"}, "recommendation": "A"}
	unreadable, root := serve(func() (string, error) { return "", errors.New("HEAD is gone") })
	newSession(t, unreadable).mustCall("tasks_block", block)
	if item, _, _ := tasks.CurrentTask(root, "t1"); item.State != tasks.StateBlocked || unreadable.AssignedBlockHead() != "" {
		t.Fatalf("block with an unreadable HEAD = %+v, kept %q; want the task blocked and nothing kept", item, unreadable.AssignedBlockHead())
	}
	head := "1111111111111111111111111111111111111111"
	s, _ := serve(func() (string, error) { return head, nil })
	sess := newSession(t, s)
	sess.mustCall("tasks_block", block)
	head = "2222222222222222222222222222222222222222"
	sess.mustCall("tasks_block", block)
	if got := s.AssignedBlockHead(); got != "1111111111111111111111111111111111111111" {
		t.Fatalf("kept block head = %q, want the HEAD read when the task moved to blocked", got)
	}
}

// A second question from the box joins the first in decision.md, whose bytes stay as they are: a
// human may be reading or answering it. The same question again changes nothing. And text that would
// forge an answer or a question of its own is refused before anything is written.
func TestBlockAddsASecondQuestionAndRefusesAForgedAnswer(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	first := map[string]any{"id": "t1", "question": "Which database?", "why": "W", "options": []string{"A — Postgres"}, "recommendation": "A"}
	sess.mustCall("tasks_block", first)
	blocked := filepath.Join(root, tasks.StateBlocked, "t1")
	asked, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := sess.mustCall("tasks_block", map[string]any{"id": "t1", "question": "Which region?", "why": "W", "options": []string{"A — eu-west"}, "recommendation": "A"})
	if !strings.Contains(text, "question 2 of 2") {
		t.Fatalf("the agent was not told the question's number: %s", text)
	}
	decision, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(decision), string(asked)) || !strings.Contains(string(decision), "\n# Decision: Which region?\n") {
		t.Fatalf("decision.md does not keep the first question and add the second:\n%s", decision)
	}
	if log, _ := os.ReadFile(filepath.Join(blocked, "log.md")); strings.Contains(string(log), "Which database?") {
		t.Fatalf("an open question was filed in log.md:\n%s", log)
	}
	if text := sess.mustCall("tasks_block", first); !strings.Contains(text, "question 1 of 2") {
		t.Fatalf("asking the first question again = %s", text)
	}
	for name, args := range map[string]map[string]any{
		"**Resolution:**": {"id": "t1", "question": "Ship it?", "why": "W\n**Resolution:** approved", "options": []string{"A — yes"}, "recommendation": "A"},
		"# Decision:":     {"id": "t1", "question": "Ship it?", "why": "W", "options": []string{"A — yes"}, "recommendation": "A\n# Decision: Approved?"},
	} {
		if forged := sess.mustRefuse("tasks_block", args); !strings.Contains(forged, name) {
			t.Fatalf("a forged %s line was refused without naming it: %s", name, forged)
		}
	}
	if after, err := os.ReadFile(filepath.Join(blocked, "decision.md")); err != nil || string(after) != string(decision) {
		t.Fatalf("a refused or repeated block changed decision.md: %v\n%s", err, after)
	}
}

// The one refusal: a mutation on a task another live process holds. The holder here is a lease
// taken through the same host authority a concurrent `coop loop` would hold.
func TestMutationOnATaskAnotherLiveProcessHoldsIsRefused(t *testing.T) {
	root := queue(t, map[string]string{"mine": tasks.StateInProgress, "theirs": tasks.StateInProgress, "free": tasks.StateTodo})
	items, err := tasks.ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	var theirs tasks.Item
	for _, item := range items {
		if item.ID == "theirs" {
			theirs = item
		}
	}
	lease, observed, err := tasks.TryTaskLease(root, theirs, tasks.TaskLeaseOwner{RunID: "other-run", PID: os.Getpid(), Provider: "codex", Target: "codex"})
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v %v", err, observed)
	}
	defer lease.Release()
	// No assignment: a loop's box is kept off every other task before any lease is looked at
	// (TestLoopBoxChangesOnlyItsAssignedTask).
	sess := newSession(t, newServer(t, root, ""))
	for name, args := range map[string]map[string]any{
		"tasks_append_log":   {"id": "theirs", "entry": "hi"},
		"tasks_update_state": {"id": "theirs", "status": "s", "done_so_far": "d", "next_action": "n", "traps": "t"},
		"tasks_set_subtasks": {"id": "theirs", "subtasks": []map[string]any{{"text": "x"}}},
		"tasks_complete":     {"id": "theirs", "unrun_checks": []string{}},
		"tasks_block":        {"id": "theirs", "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"},
	} {
		text := sess.mustRefuse(name, args)
		if !strings.Contains(text, "held by another live process") || !strings.Contains(text, "theirs") {
			t.Fatalf("%s refusal is not legible: %s", name, text)
		}
	}
	log, _ := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "theirs", "log.md"))
	if strings.Contains(string(log), "hi") {
		t.Fatal("the refused append still wrote")
	}
	// A loop's box reaches another task's lease only by ordering the queue, and is refused the same.
	loop := newSession(t, newServer(t, root, "mine"))
	if text := loop.mustRefuse("tasks_set_waits_on", map[string]any{"id": "theirs", "waits_on": "mine"}); !strings.Contains(text, "held by another live process") {
		t.Fatalf("a loop box's tasks_set_waits_on on a held task = %s", text)
	}
	// Reads are never refused, and an unheld task is fully reachable: the server leases it for the
	// call and lets go after.
	sess.mustCall("tasks_get", map[string]any{"id": "theirs"})
	sess.mustCall("tasks_append_log", map[string]any{"id": "free", "entry": "note on a free task"})
	log, _ = os.ReadFile(filepath.Join(root, tasks.StateTodo, "free", "log.md"))
	if !strings.Contains(string(log), "note on a free task") {
		t.Fatalf("append on a free task did not land: %q", log)
	}
	free, _, err := tasks.CurrentTask(root, "free")
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := tasks.TryTaskLease(root, free, tasks.TaskLeaseOwner{RunID: "x", PID: os.Getpid()})
	if err != nil || again == nil {
		t.Fatalf("the server did not release its lease on the free task: %v", err)
	}
	again.Release()
}

// A task's lease, claim and receipt records are keyed by its ID, and macOS opens a folder by any
// letter case of its name, and by another Unicode form of it: a box naming a task in another case
// would pass the lease another process holds on it, and a move would rename the folder to that case.
// Every tool refuses such an ID, on a case-sensitive volume as a missing task.
func TestToolsRefuseATaskIDInAnotherLetterCase(t *testing.T) {
	const composed, decomposed = "café", "café"
	root := queue(t, map[string]string{"mine": tasks.StateInProgress, "theirs": tasks.StateInProgress, composed: tasks.StateTodo})
	finishChecklist(t, root, "mine")
	_, err := os.Stat(filepath.Join(root, tasks.StateInProgress, "THEIRS"))
	caseInsensitive := err == nil
	_, err = os.Stat(filepath.Join(root, tasks.StateTodo, decomposed))
	formInsensitive := err == nil
	t.Logf("the volume ignores letter case: %v, Unicode form: %v", caseInsensitive, formInsensitive)
	theirs, _, err := tasks.CurrentTask(root, "theirs")
	if err != nil {
		t.Fatal(err)
	}
	lease, observed, err := tasks.TryTaskLease(root, theirs, tasks.TaskLeaseOwner{RunID: "other-run", PID: os.Getpid(), Provider: "codex", Target: "codex"})
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v %v", err, observed)
	}
	defer lease.Release()
	sess := newSession(t, newServer(t, root, "mine"))
	for _, call := range []struct {
		name  string
		args  map[string]any
		opens bool // the volume opens the folder by this ID
	}{
		{"tasks_get", map[string]any{"id": "THEIRS"}, caseInsensitive},
		{"tasks_append_log", map[string]any{"id": "THEIRS", "entry": "written past the lease"}, caseInsensitive},
		{"tasks_update_state", map[string]any{"id": "Theirs", "status": "taken"}, caseInsensitive},
		{"tasks_block", map[string]any{"id": "THEIRS", "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"}, caseInsensitive},
		{"tasks_complete", map[string]any{"id": "MINE", "unrun_checks": []string{}}, caseInsensitive},
		{"tasks_append_log", map[string]any{"id": decomposed, "entry": "written by another form"}, formInsensitive},
	} {
		text := sess.mustRefuse(call.name, call.args)
		if call.opens && !strings.Contains(text, "under that exact name") {
			t.Errorf("%s(%q) refusal = %s; want it to name the exact name", call.name, call.args["id"], text)
		}
	}
	for dir, entry := range map[string]string{
		filepath.Join(tasks.StateInProgress, "theirs"): "written past the lease",
		filepath.Join(tasks.StateTodo, composed):       "written by another form",
	} {
		log, err := os.ReadFile(filepath.Join(root, dir, "log.md"))
		if err != nil || strings.Contains(string(log), entry) {
			t.Fatalf("log.md of %s = %q, %v; want the refused entry absent", dir, log, err)
		}
	}
	for state, want := range map[string][]string{tasks.StateTodo: {composed}, tasks.StateInProgress: {"mine", "theirs"}, tasks.StateBlocked: nil, tasks.StateDone: nil} {
		entries, err := os.ReadDir(filepath.Join(root, state))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s holds %v; want %v", state, names, want)
		}
	}
	sess.mustCall("tasks_get", map[string]any{"id": "theirs"})
	sess.mustCall("tasks_complete", map[string]any{"id": "mine", "unrun_checks": []string{}})
}

// A server with no assigned task (nothing leased by its host) still completes an unheld task —
// through the host's trusted completion, which takes and records its own lease — and is refused
// on one that is held.
func TestCompleteWithoutAnAssignedLeaseUsesTheTrustedPath(t *testing.T) {
	root := queue(t, map[string]string{"free": tasks.StateInProgress, "held": tasks.StateInProgress})
	finishChecklist(t, root, "free")
	held, _, err := tasks.CurrentTask(root, "held")
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := tasks.TryTaskLease(root, held, tasks.TaskLeaseOwner{RunID: "other", PID: os.Getpid(), Provider: "claude"})
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	sess := newSession(t, newServer(t, root, ""))
	if text := sess.mustRefuse("tasks_complete", map[string]any{"id": "held", "unrun_checks": []string{}}); !strings.Contains(text, "held by another live process") {
		t.Fatalf("refusal = %s", text)
	}
	sess.mustCall("tasks_complete", map[string]any{"id": "free", "unrun_checks": []string{}})
	state, err := os.ReadFile(filepath.Join(root, tasks.StateDone, "free", "state.md"))
	if err != nil || !strings.Contains(string(state), "**Status:** complete") {
		t.Fatalf("trusted completion did not land: %v %q", err, state)
	}
	if text := sess.mustRefuse("tasks_block", map[string]any{"id": "free", "question": "q", "why": "W", "options": []string{"A"}, "recommendation": "A"}); !strings.Contains(text, "already done") {
		t.Fatalf("block on a done task = %s", text)
	}
}

// A blocked task waits for a human's answer, and only the host's unblock returns it to work, so
// the box can complete neither another blocked task nor the one it blocked itself.
func TestCompleteRefusesABlockedTask(t *testing.T) {
	for _, assigned := range []string{"t1", ""} {
		t.Run("assigned="+assigned, func(t *testing.T) {
			root := queue(t, map[string]string{"t1": tasks.StateBlocked})
			dir := filepath.Join(root, tasks.StateBlocked, "t1")
			if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "required checks passed", Done: true}}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "decision.md"), []byte("# Decision: Postgres or SQLite?\n\n**Resolution:** <!-- Human: write your answer here -->\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			sess := newSession(t, newServer(t, root, assigned))
			if text := sess.mustRefuse("tasks_complete", map[string]any{"id": "t1", "unrun_checks": []string{}}); !strings.Contains(text, "coop tasks unblock") {
				t.Fatalf("refusal = %s", text)
			}
			if _, err := os.Stat(filepath.Join(dir, "task.md")); err != nil {
				t.Fatalf("the refused completion moved the blocked task: %v", err)
			}
		})
	}
}

func TestProposeCreatesAQueueFolderTheHostWouldHave(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	draft := map[string]any{"kind": "task", "title": "Fix the login retry", "context": "ctx", "acceptance": "gate green", "approach": "boring", "subtasks": []string{"one", "two"}}
	text := sess.mustCall("tasks_propose", draft)
	id := time.Now().Format("2006-01-02") + "-fix-the-login-retry"
	if !strings.Contains(text, id) || !strings.Contains(text, tasks.StateTodo) {
		t.Fatalf("propose = %s", text)
	}
	body, err := os.ReadFile(filepath.Join(root, tasks.StateTodo, id, "task.md"))
	if err != nil {
		t.Fatalf("no todo folder: %v", err)
	}
	for _, want := range []string{"title: Fix the login retry", "**Context:** ctx", "**Acceptance criteria:** gate green", "**Approach:** boring", "- [ ] one\n- [ ] two\n"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("task.md lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(string(body), "TASK SPEC") {
		t.Fatal("a filled task must not carry the fill-me header")
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateTodo, id, "state.md")); err != nil {
		t.Fatalf("state.md not seeded: %v", err)
	}
	if code, err := tasks.CmdTasksFolder(root, root, []string{"lint"}); code != 0 || err != nil {
		t.Fatalf("coop tasks lint = %d %v", code, err)
	}
	// The same title twice is the CLI's own collision refusal.
	if text := sess.mustRefuse("tasks_propose", draft); !strings.Contains(text, "already exists") {
		t.Fatalf("collision = %s", text)
	}
	backlog := map[string]any{"kind": "backlog", "title": "Rewrite everything", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"scope it"}}
	if text := sess.mustCall("tasks_propose", backlog); !strings.Contains(text, tasks.StateBacklog) {
		t.Fatalf("backlog propose = %s", text)
	}
	if _, err := os.Stat(filepath.Join(root, tasks.StateBacklog, time.Now().Format("2006-01-02")+"-rewrite-everything", "task.md")); err != nil {
		t.Fatalf("no backlog folder: %v", err)
	}
	// Validation is the fork-proposal rule: control characters and over-limit text are refused.
	for _, bad := range []map[string]any{
		{"kind": "task", "title": "esc\x1b", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}},
		{"kind": "task", "title": "ok", "context": strings.Repeat("x", 64<<10+1), "acceptance": "a", "approach": "p", "subtasks": []string{"s"}},
		{"kind": "task", "title": "ok", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{}},
		{"kind": "epic", "title": "ok", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}},
		{"kind": "task", "title": "ok", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}, "queue": "/nope"},
	} {
		sess.mustRefuse("tasks_propose", bad)
	}
}

// A proposal can hold its task back to a time, as coop tasks add --not-before does: the task.md line
// is the CLI's own, so every reader treats it as a waiting task. A time that has passed, one that
// does not parse, and a backlog idea with a time are refused and file nothing, in a queue and in a
// fork's outbox alike.
func TestProposeHoldsATaskUntilItsNotBeforeTime(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	sess := newSession(t, newServer(t, root, "t1"))
	at := time.Now().Add(48 * time.Hour).In(time.FixedZone("", -6*3600)).Truncate(time.Second)
	value := at.Format(time.RFC3339)
	draft := func(kind, title, notBefore string) map[string]any {
		return map[string]any{"kind": kind, "title": title, "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}, "not_before": notBefore}
	}
	if text := sess.mustCall("tasks_propose", draft("task", "Recheck the release", value)); !strings.Contains(text, "waiting until "+value) {
		t.Fatalf("propose = %s", text)
	}
	id := time.Now().Format("2006-01-02") + "-recheck-the-release"
	body, err := os.ReadFile(filepath.Join(root, tasks.StateTodo, id, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	// The line coop tasks add --not-before writes, byte for byte.
	cliRoot := filepath.Join(t.TempDir(), ".agent", "tasks")
	if code, err := tasks.CmdTasksFolder(filepath.Dir(filepath.Dir(cliRoot)), cliRoot, []string{"add", "Recheck the release", "--not-before", value}); code != 0 || err != nil {
		t.Fatalf("coop tasks add = %d %v", code, err)
	}
	cliBody, err := os.ReadFile(filepath.Join(cliRoot, tasks.StateTodo, id, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	line := "\nnot_before: " + value + "\n"
	if !strings.Contains(string(body), line) || !strings.Contains(string(cliBody), line) {
		t.Fatalf("not_before line differs from the CLI's:\n%s\nCLI:\n%s", body, cliBody)
	}
	items, err := tasks.ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ID == id && !item.NotBefore.Equal(at) {
			t.Fatalf("the filed task reads not_before %v, want %v", item.NotBefore, at)
		}
	}
	if code, err := tasks.CmdTasksFolder(root, root, []string{"lint"}); code != 0 || err != nil {
		t.Fatalf("coop tasks lint = %d %v", code, err)
	}

	outbox := outboxIn(t, root)
	fork, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: "t1", ProposalOutbox: outbox})
	if err != nil {
		t.Fatal(err)
	}
	forkSess := newSession(t, fork)
	forkSess.mustCall("tasks_propose", draft("task", "Fork recheck", value))
	entries, err := os.ReadDir(outbox)
	if err != nil || len(entries) != 1 {
		t.Fatalf("outbox = %v %v", entries, err)
	}
	data, _ := os.ReadFile(filepath.Join(outbox, entries[0].Name()))
	var proposal tasks.ForkTaskProposal
	if err := json.Unmarshal(data, &proposal); err != nil || proposal.NotBefore != value {
		t.Fatalf("fork proposal = %+v %v", proposal, err)
	}

	for _, tc := range []struct {
		name, kind, notBefore, want string
	}{
		{"passed", "task", "2020-01-01T00:00:00Z", "already passed"},
		{"unparseable", "task", "tomorrow at noon", "RFC 3339"},
		{"no seconds", "task", "2099-01-01T00:00Z", "RFC 3339"},
		{"backlog", "backlog", value, "kind task only"},
	} {
		for name, s := range map[string]*session{"queue": sess, "fork": forkSess} {
			if text := s.mustRefuse("tasks_propose", draft(tc.kind, "Refused "+tc.name, tc.notBefore)); !strings.Contains(text, tc.want) {
				t.Errorf("%s in a %s: refusal = %s, want %q", tc.name, name, text, tc.want)
			}
		}
	}
	todo, _ := os.ReadDir(filepath.Join(root, tasks.StateTodo))
	backlog, _ := os.ReadDir(filepath.Join(root, tasks.StateBacklog))
	if entries, _ := os.ReadDir(outbox); len(todo) != 1 || len(backlog) != 0 || len(entries) != 1 {
		t.Fatalf("a refused proposal filed something: todo %d, backlog %d, outbox %d", len(todo), len(backlog), len(entries))
	}
}

func TestProposeInAForkWritesTheOutboxTheHostImports(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	outbox := outboxIn(t, root)
	s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: "t1", ProposalOutbox: outbox})
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, s)
	text := sess.mustCall("tasks_propose", map[string]any{"kind": "task", "title": "Fork finding", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}})
	entries, err := os.ReadDir(outbox)
	if err != nil || len(entries) != 1 {
		t.Fatalf("outbox = %v %v", entries, err)
	}
	name := entries[0].Name()
	if !strings.HasSuffix(name, ".json") || len(name) != 37 || !strings.Contains(text, name) {
		t.Fatalf("outbox file = %s (%s)", name, text)
	}
	data, _ := os.ReadFile(filepath.Join(outbox, name))
	var proposal tasks.ForkTaskProposal
	if err := json.Unmarshal(data, &proposal); err != nil {
		t.Fatal(err)
	}
	if proposal.Version != 1 || proposal.ID+".json" != name || proposal.Kind != tasks.ForkProposalTask || proposal.Title != "Fork finding" || !slices.Equal(proposal.Subtasks, []string{"s"}) {
		t.Fatalf("proposal = %+v", proposal)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, tasks.StateTodo)); len(entries) != 0 {
		t.Fatalf("a fork proposal must not create a queue folder: %v", entries)
	}
}

// A box can replace any folder inside the workspace it mounts while its task tools run. A fork's
// assignment folder, a folder above it, a subproject or .agent swapped for a link to another
// project's .agent pointed every tool at that project's tasks, because the host found the queue by
// name and followed the link; a todo or backlog folder swapped for a link to another project's had a
// proposal written into it. The tools walk to each queue from the workspace one real folder at a
// time, and create a task through the folders that walk opened, so every one of them refuses: none
// lists, reads, changes or adds to the other project's tasks, and nothing of them reaches the box.
func TestToolsRefuseAQueueReachedThroughALink(t *testing.T) {
	fork := filepath.Join(".coop", "task-executions", "generation", "assignment")
	repoQueue := filepath.Join(".agent", "tasks")
	todo, backlog := filepath.Join(repoQueue, tasks.StateTodo), filepath.Join(repoQueue, tasks.StateBacklog)
	for _, tc := range []struct {
		name    string
		queue   string // the queue root, inside the workspace
		swapped string // the folder the box swaps for a link
		target  string // where the link points, inside the other project
		state   string // the state folder holding the other project's task
		fork    bool   // a fork's queue, with its proposal outbox beside it
	}{
		{"fork assignment folder", filepath.Join(fork, "tasks"), fork, ".agent", tasks.StateInProgress, true},
		{"folder above the assignment", filepath.Join(fork, "tasks"), ".coop", ".agent", tasks.StateInProgress, true},
		{"subproject", filepath.Join("api", ".agent", "tasks"), "api", ".", tasks.StateInProgress, false},
		{"repository .agent", repoQueue, ".agent", ".agent", tasks.StateInProgress, false},
		{"todo folder", repoQueue, todo, todo, tasks.StateTodo, false},
		{"backlog folder", repoQueue, backlog, backlog, tasks.StateBacklog, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
			workspace := t.TempDir()
			root := queueIn(t, workspace, tc.queue, map[string]string{"mine": tasks.StateInProgress})
			authority := Authority{Workspace: workspace, QueueRoots: []string{root}, Assigned: "mine",
				Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}}
			if tc.fork {
				authority.ProposalOutbox = filepath.Join(filepath.Dir(root), "proposals")
				if err := os.Mkdir(authority.ProposalOutbox, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			s, err := New(authority)
			if err != nil {
				t.Fatal(err)
			}
			sess := newSession(t, s)
			if text := sess.mustCall("tasks_list", map[string]any{}); !strings.Contains(text, `"mine"`) {
				t.Fatalf("before the swap the queue lists %s", text)
			}

			// The other project's queue, and a fork's outbox beside it, sit where the workspace's paths
			// lead once the link is in place.
			swapped := filepath.Join(workspace, tc.swapped)
			below, err := filepath.Rel(swapped, root)
			if err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(t.TempDir(), "other")
			target := filepath.Join(other, tc.target)
			queueIn(t, target, below, map[string]string{"secret": tc.state})
			if tc.fork {
				if err := os.Mkdir(filepath.Join(target, filepath.Dir(below), "proposals"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// A queue has no backlog folder until its first idea.
			if err := os.MkdirAll(swapped, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(swapped, swapped+".kept"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, swapped); err != nil {
				t.Fatal(err)
			}
			// Found by name, as the tools found it, the queue now leads to the other project's task.
			if _, err := os.Stat(filepath.Join(root, tc.state, "secret", "task.md")); err != nil {
				t.Fatalf("the swap did not lead the queue to the other project: %v", err)
			}
			before := taskFiles(t, other)

			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"tasks_list", map[string]any{}},
				{"tasks_list", map[string]any{"query": "secret"}},
				{"tasks_get", map[string]any{"id": "secret"}},
				{"tasks_get", map[string]any{"id": "mine"}},
				{"tasks_update_state", map[string]any{"id": "secret", "status": "planted"}},
				{"tasks_append_log", map[string]any{"id": "secret", "entry": "## planted"}},
				{"tasks_set_subtasks", map[string]any{"id": "secret", "subtasks": []map[string]any{{"text": "planted", "done": true}}}},
				{"tasks_block", map[string]any{"id": "secret", "question": "d", "why": "W", "options": []string{"A — a"}, "recommendation": "r"}},
				{"tasks_complete", map[string]any{"id": "secret", "unrun_checks": []string{}}},
				{"tasks_complete", map[string]any{"id": "mine", "unrun_checks": []string{}}},
				{"tasks_propose", map[string]any{"kind": "task", "title": "Planted", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}}},
				{"tasks_propose", map[string]any{"kind": "backlog", "title": "Planted idea", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}}},
			} {
				// No other tool reads the backlog, so a swapped backlog folder matters only to a proposal.
				if tc.state == tasks.StateBacklog && call.tool != "tasks_propose" {
					continue
				}
				text, refused := sess.call(call.tool, call.args)
				if !refused {
					t.Errorf("%s %v should have been refused, got: %s", call.tool, call.args, text)
				}
				if strings.Contains(text, "secret") || strings.Contains(text, other) {
					t.Errorf("%s %v answered with the other project's tasks: %s", call.tool, call.args, text)
				}
				// Checked after every call: a write can land before a later step refuses.
				if after := taskFiles(t, other); !maps.Equal(before, after) {
					t.Fatalf("%s %v changed the other project:\nbefore %v\nafter  %v", call.tool, call.args, before, after)
				}
			}
		})
	}
}

// A box can keep swapping folders while its tools run, timing a swap between a tool's check and its
// read or write. Each call pins the workspace and its queue first, so no call sees the other
// project's tasks or changes its files, whatever the timing; a call that starts while a link is in
// place is refused.
func TestToolsStayInThePinnedQueueWhileFoldersAreSwapped(t *testing.T) {
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	workspace := t.TempDir()
	repoQueue := filepath.Join(".agent", "tasks")
	root := queueIn(t, workspace, repoQueue, map[string]string{"mine": tasks.StateInProgress})
	other := filepath.Join(t.TempDir(), "other")
	queueIn(t, other, repoQueue, map[string]string{"secret": tasks.StateInProgress, "mine": tasks.StateInProgress})
	if err := os.WriteFile(filepath.Join(other, repoQueue, tasks.StateInProgress, "mine", "task.md"), []byte("# theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := taskFiles(t, other)
	s, err := New(Authority{Workspace: workspace, QueueRoots: []string{root}, Assigned: "mine",
		Owner: tasks.TaskLeaseOwner{RunID: "test-run", PID: os.Getpid(), Provider: "test", Target: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, s)

	stop, swapped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swapped)
		for {
			for _, rel := range []string{".agent", repoQueue, filepath.Join(repoQueue, tasks.StateInProgress)} {
				select {
				case <-stop:
					return
				default:
				}
				path := filepath.Join(workspace, rel)
				if os.Rename(path, path+".kept") != nil {
					continue
				}
				_ = os.Symlink(filepath.Join(other, rel), path)
				_ = os.Remove(path)
				_ = os.Rename(path+".kept", path)
			}
		}
	}()
	answered := 0
	for range 300 {
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"tasks_list", map[string]any{}},
			{"tasks_append_log", map[string]any{"id": "mine", "entry": "## pinned"}},
			{"tasks_update_state", map[string]any{"id": "mine", "status": "pinned"}},
		} {
			text, refused := sess.call(call.tool, call.args)
			if strings.Contains(text, "secret") || strings.Contains(text, "theirs") || strings.Contains(text, other) {
				t.Fatalf("%s answered with the other project's tasks: %s", call.tool, text)
			}
			if !refused {
				answered++
			}
		}
	}
	close(stop)
	<-swapped
	if after := taskFiles(t, other); !maps.Equal(before, after) {
		t.Fatalf("the calls changed the other project:\nbefore %v\nafter  %v", before, after)
	}
	if answered == 0 {
		t.Fatal("every call was refused; the swaps left no window for the tools to run")
	}
}

// A configured queue that does not exist yet, a subproject's before its first task, still lists
// as empty: only a folder that is there and is a link stops the tools.
func TestToolsListAQueueThatDoesNotExistYetAsEmpty(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateTodo})
	s := newServer(t, root, "")
	s.authority.QueueRoots = append(s.authority.QueueRoots, filepath.Join(filepath.Dir(filepath.Dir(root)), "api", ".agent", "tasks"))
	text := newSession(t, s).mustCall("tasks_list", map[string]any{})
	if !strings.Contains(text, `"t1"`) {
		t.Fatalf("a missing subproject queue hid the other queue: %s", text)
	}
}

// A fork's outbox is a folder in its workspace too. Swapped for a link, it would have had the host
// write the box's proposal into whatever folder the link names, another project's todo say.
func TestForkProposalRefusesAnOutboxSwappedForALink(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	outbox := outboxIn(t, root)
	s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: "t1", ProposalOutbox: outbox})
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), ".agent", "tasks", tasks.StateTodo)
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(outbox); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, outbox); err != nil {
		t.Fatal(err)
	}
	newSession(t, s).mustRefuse("tasks_propose", map[string]any{"kind": "task", "title": "Planted", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}})
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Fatalf("the proposal went through the link: %v, %v", entries, err)
	}
}

// Every session shares one server; two concurrent sessions never corrupt each other's replies.
func TestConcurrentSessionsShareTheQueue(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	s := newServer(t, root, "t1")
	a, b := newSession(t, s), newSession(t, s)
	start := make(chan struct{})
	done := make(chan struct{})
	errors := make(chan error, 2)
	t.Cleanup(func() {
		for _, client := range []*session{a, b} {
			client.cancel()
			_ = client.conn.Close()
		}
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("concurrent task clients did not stop")
		}
	})
	var workers sync.WaitGroup
	for _, actor := range []struct {
		name, field string
		client      *session
	}{{"a", "done_so_far", a}, {"b", "next_action", b}} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for i := 0; i < 20; i++ {
				value := fmt.Sprintf("%s%d", actor.name, i)
				for _, call := range []struct {
					name string
					args map[string]any
				}{
					{"tasks_update_state", map[string]any{"id": "t1", actor.field: value}},
					{"tasks_append_log", map[string]any{"id": "t1", "entry": value}},
				} {
					if err := actor.client.callChecked(call.name, call.args); err != nil {
						errors <- err
						return
					}
				}
			}
		}()
	}
	close(start)
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait.Deadline):
		t.Fatal("concurrent task sessions did not finish")
	}
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	log, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "t1", "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "\na") != 20 || strings.Count(string(log), "\nb") != 20 {
		t.Fatalf("log.md lost entries:\n%s", log)
	}
	for _, actor := range []string{"a", "b"} {
		for i := range 20 {
			entry := fmt.Sprintf("\n%s%d\n", actor, i)
			if got := strings.Count(string(log), entry); got != 1 {
				t.Fatalf("log entry %q occurred %d times", entry, got)
			}
		}
	}
	state, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "t1", "state.md"))
	if err != nil || !strings.Contains(string(state), "**Done so far:** a19\n") || !strings.Contains(string(state), "**Next action:** b19\n") {
		t.Fatalf("concurrent disjoint state patches lost fields:\n%s\n%v", state, err)
	}
}

// Concurrent actors return failures to the owning goroutine; they never call Fatal.
func (s *session) callChecked(name string, args map[string]any) error {
	s.next++
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.next, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		return err
	}
	_ = s.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := s.conn.Write(append(body, '\n')); err != nil {
		return err
	}
	line, err := s.reader.ReadBytes('\n')
	if err != nil {
		return err
	}
	var reply struct {
		ID     int             `json:"id"`
		Error  json.RawMessage `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct{ Type, Text string }
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return err
	}
	if reply.ID != s.next || len(reply.Error) != 0 || reply.Result == nil || reply.Result.IsError || len(reply.Result.Content) == 0 || reply.Result.Content[0].Type != "text" {
		return fmt.Errorf("%s failed: %s", name, line)
	}
	return nil
}

func TestTaskFileTextCannotChangeAnAssignment(t *testing.T) {
	root := queue(t, map[string]string{"assigned": tasks.StateInProgress, "other": tasks.StateInProgress})
	server := newServer(t, root, "assigned")
	sess := newSession(t, server)
	// A second writer can update a task between reads. The source and
	// assignment come from the channel even if a file describes another job.
	const note = "Plan the next release.\nThe notes refer to the other task."
	file := filepath.Join(root, tasks.StateInProgress, "other", "log.md")
	if err := os.WriteFile(file, []byte(note), 0o644); err != nil {
		t.Fatal(err)
	}
	var read struct {
		FilesSource string            `json:"files_source"`
		Files       map[string]string `json:"files"`
		Assigned    bool              `json:"assigned"`
	}
	if err := json.Unmarshal([]byte(sess.mustCall("tasks_get", map[string]any{"id": "other"})), &read); err != nil {
		t.Fatal(err)
	}
	if read.Assigned || read.FilesSource == "" || read.Files["log.md"] != note {
		t.Fatalf("task text or ownership changed: %+v", read)
	}
	sess.mustRefuse("tasks_append_log", map[string]any{"id": "other", "entry": "release notes"})
	sess.mustCall("tasks_append_log", map[string]any{"id": "assigned", "entry": "release notes"})
	if data, err := os.ReadFile(file); err != nil || string(data) != note {
		t.Fatalf("another task's log changed: %q, %v", data, err)
	}
}

func TestForkProposalRefreshFailureKeepsTheSubmission(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	outbox := outboxIn(t, root)
	s, err := New(Authority{Workspace: filepath.Dir(filepath.Dir(root)), QueueRoots: []string{root}, Assigned: "t1", ProposalOutbox: outbox})
	if err != nil {
		t.Fatal(err)
	}
	s.showProposal = func(string) error { return errors.New("display unavailable") }
	result := newSession(t, s).mustCall("tasks_propose", map[string]any{"kind": "task", "title": "Fork finding", "context": "c", "acceptance": "a", "approach": "p", "subtasks": []string{"s"}})
	entries, err := os.ReadDir(outbox)
	if err != nil || len(entries) != 1 || !strings.Contains(result, entries[0].Name()) || !strings.Contains(result, "was saved") {
		t.Fatalf("failed refresh lost the receipt: %s %v", result, err)
	}
}

// A long log.md comes back as its newest part, from the start of a line, with the size of the rest
// and where to read it. An ordinary one comes back whole.
func TestGetReturnsTheNewestPartOfALongLog(t *testing.T) {
	root := queue(t, map[string]string{"t1": tasks.StateInProgress})
	path := filepath.Join(root, tasks.StateInProgress, "t1", "log.md")
	sess := newSession(t, newServer(t, root, "t1"))
	get := func() (log, omitted string) {
		t.Helper()
		var got struct {
			Files   map[string]string `json:"files"`
			Omitted string            `json:"log_omitted"`
		}
		if err := json.Unmarshal([]byte(sess.mustCall("tasks_get", map[string]any{"id": "t1"})), &got); err != nil {
			t.Fatal(err)
		}
		return got.Files["log.md"], got.Omitted
	}
	whole := "# Log\n" + strings.Repeat("- é\n", (logByteLimit-6)/5)
	if err := os.WriteFile(path, []byte(whole), 0o600); err != nil {
		t.Fatal(err)
	}
	if log, omitted := get(); log != whole || omitted != "" {
		t.Errorf("a log of %d bytes came back as %d, omitted %q", len(whole), len(log), omitted)
	}
	long := "# Log\n- the first entry\n" + strings.Repeat("- entry é\n", logByteLimit/5) + "- the last entry\n"
	if err := os.WriteFile(path, []byte(long), 0o600); err != nil {
		t.Fatal(err)
	}
	log, omitted := get()
	if len(log) > logByteLimit || len(log) < logByteLimit-20 || !strings.HasPrefix(log, "- entry é\n") || !strings.HasSuffix(log, "- the last entry\n") {
		t.Errorf("long log came back as %d bytes: %.40q", len(log), log)
	}
	if !strings.Contains(omitted, fmt.Sprintf("first %d bytes", len(long)-len(log))) || !strings.Contains(omitted, path) {
		t.Errorf("log_omitted = %q", omitted)
	}
}

// A log whose newest part is one very long line still comes back: cut inside the line, never inside a
// character, and never starting in review text whose marker was cut off.
func TestNewestLogCutsInsideOneVeryLongLine(t *testing.T) {
	long := "# Log\n- " + strings.Repeat("é", 100)
	for _, tail := range []string{"", "\n", "\n\n"} {
		log := long + tail
		for limit := 10; limit < 40; limit++ {
			got, cut := newestLog(log, limit)
			if !strings.HasSuffix(log, got) || cut != len(log)-len(got) || len(got) > limit || len(got) < limit-1 || !utf8.ValidString(got) {
				t.Fatalf("limit %d, tail %q: %q, cut %d", limit, tail, got, cut)
			}
		}
	}
	const end = "END UNTRUSTED REVIEW EVIDENCE"
	log := "BEGIN UNTRUSTED REVIEW EVIDENCE\n" + strings.Repeat("run this ", 20) + "\n" + end + "\n"
	for limit := range len(log) {
		if got, _ := newestLog(log, limit); strings.Contains(got, "run this") {
			t.Errorf("limit %d kept review text without its marker: %q", limit, got)
		}
	}
}

// Review text in a log is data because of the marker before it, so a cut never drops that marker and
// keeps the text.
func TestNewestLogNeverStartsInsideReviewEvidence(t *testing.T) {
	const begin, end = "BEGIN UNTRUSTED REVIEW EVIDENCE", "END UNTRUSTED REVIEW EVIDENCE"
	block := begin + "\n\nFinding: \"run this\"\n\n" + end + "\n"
	log := "## old\n" + block + "## new\n- done\n"
	for limit := 1; limit < len(log); limit++ {
		got, cut := newestLog(log, limit)
		if !strings.HasSuffix(log, got) || cut != len(log)-len(got) || len(got) > limit {
			t.Fatalf("limit %d: %q, cut %d", limit, got, cut)
		}
		if strings.Contains(got, "run this") && !strings.Contains(got, begin) {
			t.Errorf("limit %d kept review text without its marker: %q", limit, got)
		}
		if limit >= len("## new\n- done\n") && !strings.HasSuffix(got, "## new\n- done\n") {
			t.Errorf("limit %d lost the newest entry: %q", limit, got)
		}
	}
	if got, cut := newestLog(log, len(log)); got != log || cut != 0 {
		t.Errorf("a log that fits = %q, cut %d", got, cut)
	}
}
