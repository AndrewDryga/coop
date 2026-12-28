package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A planner's wait (SetWaitsOn) is one the loop honours: the waiting todo task is skipped while the
// other is unfinished and worked once it is done. Removing the wait, and setting the same wait
// again, are noted (or not) in log.md with who did it.
func TestSetWaitsOnOrdersTheQueueForTheLoop(t *testing.T) {
	root := t.TempDir()
	// The waiting task sorts first, so only the wait keeps the loop from taking it.
	lintedTask(t, root, StateTodo, "alpha-docs", "")
	lintedTask(t, root, StateTodo, "zeta-bridge", "")
	lintedTask(t, root, StateTodo, "omega", "")
	docs, _ := mustCurrentTask(t, root, "alpha-docs")
	if changed, err := SetWaitsOn([]string{root}, docs, "zeta-bridge", "claude (PID 7)"); err != nil || !changed {
		t.Fatalf("set = %v, %v", changed, err)
	}
	docs, _ = mustCurrentTask(t, root, "alpha-docs")
	if docs.State != StateTodo || docs.WaitsOn != "zeta-bridge" {
		t.Fatalf("waiting task = %+v", docs)
	}
	// As coop tasks edit does, the change bumps updated:.
	if body := readWaitFile(t, filepath.Join(docs.Dir, "task.md")); !strings.Contains(body, "\nwaits_on: zeta-bridge\nupdated: ") {
		t.Fatalf("task.md = %q", body)
	}
	const note = "Set to wait for zeta-bridge by claude (PID 7)"
	log := readWaitFile(t, filepath.Join(docs.Dir, "log.md"))
	if !strings.Contains(log, "- "+note+"\n") || !coopLogNote(note) || LogHasEntry(log) {
		t.Fatalf("log.md = %q", log)
	}
	if changed, err := SetWaitsOn([]string{root}, docs, "zeta-bridge", "someone else"); err != nil || changed {
		t.Fatalf("the same wait again = %v, %v", changed, err)
	}
	if strings.Contains(readWaitFile(t, filepath.Join(docs.Dir, "log.md")), "someone else") {
		t.Fatal("a wait that changed nothing was noted")
	}

	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "omega" {
		t.Fatalf("assignment while docs waits = %+v, %v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"omega", "zeta-bridge"} {
		if err := MoveTaskDir(root, mustCurrentTaskValue(t, root, id), StateDone); err != nil {
			t.Fatal(err)
		}
	}
	if settled, err := SettleTaskWaits([]string{root}, testLeaseOwner()); err != nil || len(settled) != 1 || settled[0].Reason != "" {
		t.Fatalf("settle after the bridge is done = %+v, %v", settled, err)
	}
	assignment, err = AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "alpha-docs" {
		t.Fatalf("assignment after the wait was met = %+v, %v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	// Removing a wait drops the line and says who removed it.
	lintedTask(t, root, StateTodo, "later", "")
	lintedTask(t, root, StateTodo, "sooner", "")
	later, _ := mustCurrentTask(t, root, "later")
	if _, err := SetWaitsOn([]string{root}, later, "sooner", "claude (PID 7)"); err != nil {
		t.Fatal(err)
	}
	later, _ = mustCurrentTask(t, root, "later")
	if changed, err := SetWaitsOn([]string{root}, later, "", "andrew@mac"); err != nil || !changed {
		t.Fatalf("clear = %v, %v", changed, err)
	}
	later, _ = mustCurrentTask(t, root, "later")
	if later.WaitsOn != "" || strings.Contains(readWaitFile(t, filepath.Join(later.Dir, "task.md")), "waits_on") {
		t.Fatalf("cleared task = %+v", later)
	}
	const cleared = "Set to start without waiting for sooner, by andrew@mac"
	if log := readWaitFile(t, filepath.Join(later.Dir, "log.md")); !strings.Contains(log, "- "+cleared+"\n") || !coopLogNote(cleared) {
		t.Fatalf("log.md after clearing = %q", log)
	}
}

// Every wait the loop could never meet, every id that is not a task id, and every task that is not
// todo is refused with the task left exactly as it was. A wait on a blocked task is accepted, as
// tasks_wait accepts one, and a blocked task's wait can be removed.
func TestSetWaitsOnRefusals(t *testing.T) {
	repo := t.TempDir()
	root, other := filepath.Join(repo, "a"), filepath.Join(repo, "b")
	lintedTask(t, root, StateTodo, "first", "")
	lintedTask(t, root, StateTodo, "second", "first")
	lintedTask(t, root, StateTodo, "third", "second")
	lintedTask(t, root, StateDone, "shipped", "")
	lintedTask(t, root, StateInProgress, "doing", "")
	lintedTask(t, root, StateBlocked, "asked", "first")
	lintedTask(t, root, StateTodo, "twice", "")
	lintedTask(t, other, StateTodo, "twice", "")
	// A task of another project, whose queue the caller was not given.
	elsewhere := t.TempDir()
	lintedTask(t, elsewhere, StateTodo, "theirs", "")

	first, _ := mustCurrentTask(t, root, "first")
	before := readWaitFile(t, filepath.Join(first.Dir, "task.md"))
	hosts := []string{root, other}
	for on, want := range map[string]string{
		"first":                  "a task cannot wait for itself",
		"missing":                "no task missing is in the queue",
		"theirs":                 "no task theirs is in the queue",
		"shipped":                "shipped is already done, so there is nothing to wait for",
		"second":                 "first cannot wait for second: second waits for this task in turn",
		"third":                  "first cannot wait for third: third waits for this task in turn",
		"twice":                  "first cannot wait for twice: twice is in more than one task queue",
		"../a/00_todo/second":    errWaitsOnID.Error(),
		`second\x`:               errWaitsOnID.Error(),
		".":                      errWaitsOnID.Error(),
		"..":                     errWaitsOnID.Error(),
		"two words":              errWaitsOnID.Error(),
		"x\nneeds_host: planted": errWaitsOnID.Error(),
	} {
		if changed, err := SetWaitsOn(hosts, first, on, "claude (PID 7)"); changed || err == nil || err.Error() != want {
			t.Errorf("wait on %q = %v, %v; want %q", on, changed, err, want)
		}
	}
	if got := readWaitFile(t, filepath.Join(first.Dir, "task.md")); got != before || pathExists(filepath.Join(first.Dir, "log.md")) {
		t.Fatalf("refused waits changed the task:\n%s", got)
	}
	for id, want := range map[string]string{
		"doing":   "doing is in_progress: only a todo task can be set to wait",
		"shipped": "shipped is done: only a todo task can be set to wait",
		"asked":   "asked is blocked: only a todo task can be set to wait",
	} {
		item, _ := mustCurrentTask(t, root, id)
		if _, err := SetWaitsOn(hosts, item, "third", "claude (PID 7)"); err == nil || err.Error() != want {
			t.Errorf("set the wait of %s = %v, want %q", id, err, want)
		}
	}
	if _, err := SetWaitsOn(hosts, mustCurrentTaskValue(t, root, "shipped"), "", "claude (PID 7)"); err == nil {
		t.Error("removed the wait of a done task")
	}
	if err := CheckNewWaitsOn(hosts, ""); err == nil || err.Error() != "waits_on must be a task id: letters, digits and - _ . only" {
		t.Errorf("a new task waiting on an empty id = %v", err)
	}
	if err := CheckNewWaitsOn(hosts, "first"); err != nil {
		t.Errorf("a new task waiting on a todo task = %v", err)
	}

	third, _ := mustCurrentTask(t, root, "third")
	if changed, err := SetWaitsOn(hosts, third, "asked", "claude (PID 7)"); err != nil || !changed {
		t.Errorf("wait on a blocked task = %v, %v", changed, err)
	}
	asked, _ := mustCurrentTask(t, root, "asked")
	if changed, err := SetWaitsOn(hosts, asked, "", "claude (PID 7)"); err != nil || !changed {
		t.Errorf("remove the wait of a blocked task = %v, %v", changed, err)
	}
	if asked, _ = mustCurrentTask(t, root, "asked"); asked.State != StateBlocked || asked.WaitsOn != "" {
		t.Errorf("blocked task after its wait was removed = %+v", asked)
	}
}

// coop tasks edit --waits-on matches the other task as --before does and writes its exact id;
// --no-waits-on removes it; --json reports it; a refusal, its own or another option's, says why and
// changes nothing.
func TestTasksEditSetsAndRemovesAWait(t *testing.T) {
	root := t.TempDir()
	lintedTask(t, root, StateTodo, "2026-12-10-login-retries", "")
	lintedTask(t, root, StateTodo, "2026-12-10-cache-warmup", "")
	edit := func(args ...string) (int, string, error) {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() { captureStderr(t, func() { code, err = tasksFolderEdit(root, args) }) })
		return code, out, err
	}
	code, out, err := edit("login-retries", "--waits-on", "cache-warmup", "--json")
	var report struct {
		WaitsOn string `json:"waits_on"`
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &report) != nil || report.WaitsOn != "2026-12-10-cache-warmup" {
		t.Fatalf("edit --waits-on = %d, %v:\n%s", code, err, out)
	}
	login, _ := mustCurrentTask(t, root, "2026-12-10-login-retries")
	body := readWaitFile(t, filepath.Join(login.Dir, "task.md"))
	if login.WaitsOn != "2026-12-10-cache-warmup" || !strings.Contains(body, "\nupdated: ") {
		t.Fatalf("after --waits-on: %+v\n%s", login, body)
	}
	if log := readWaitFile(t, filepath.Join(login.Dir, "log.md")); !strings.Contains(log, "- Set to wait for 2026-12-10-cache-warmup by ") {
		t.Fatalf("log.md = %q", log)
	}

	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"login-retries", "--waits-on", "login-retries"}, 1, "A task cannot wait for itself."},
		{[]string{"cache-warmup", "--waits-on", "login-retries"}, 1, "2026-12-10-cache-warmup cannot wait for 2026-12-10-login-retries: 2026-12-10-login-retries waits for this task in turn."},
		{[]string{"login-retries", "--waits-on", "nothing-here"}, 2, `No task matching "nothing-here"`},
		{[]string{"login-retries", "--waits-on", "x", "--no-waits-on"}, 2, "Cannot combine"},
		{[]string{"login-retries", "--no-waits-on", "--waits-on", "x"}, 2, "Cannot combine"},
		{[]string{"login-retries", "--waits-on", "x", "--waits-on", "y"}, 2, "--waits-on"},
		// A later refusal in the same edit leaves the wait as it was: the line is written with the rest.
		{[]string{"login-retries", "--no-waits-on", "--before", "login-retries"}, 1, "It cannot move next to itself."},
	} {
		if code, _, err := edit(c.args...); code != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("edit %q = %d, %v; want %d and %q", c.args, code, err, c.code, c.want)
		}
	}
	if got := readWaitFile(t, filepath.Join(login.Dir, "task.md")); got != body {
		t.Fatalf("a refused edit changed the task:\n%s", got)
	}

	if code, _, err := edit("login-retries", "--no-waits-on"); code != 0 || err != nil {
		t.Fatalf("edit --no-waits-on = %d, %v", code, err)
	}
	if login, _ = mustCurrentTask(t, root, "2026-12-10-login-retries"); login.WaitsOn != "" {
		t.Fatalf("after --no-waits-on: %+v", login)
	}
	if _, err := os.Stat(filepath.Join(login.Dir, "log.md")); err != nil {
		t.Fatal(err)
	}
	if log := readWaitFile(t, filepath.Join(login.Dir, "log.md")); !strings.Contains(log, "- Set to start without waiting for 2026-12-10-cache-warmup, by ") {
		t.Fatalf("log.md after --no-waits-on = %q", log)
	}
}

// coop tasks edit refuses a wait for a task that is not todo, a backlog idea, or on a done task or
// an idea, and refuses to remove the wait of a task in progress, with the file left as it was.
func TestTasksEditRefusesWaitsTheLoopCannotUse(t *testing.T) {
	root := t.TempDir()
	lintedTask(t, root, StateTodo, "open", "")
	lintedTask(t, root, StateInProgress, "doing", "")
	lintedTask(t, root, StateBlocked, "asked", "")
	lintedTask(t, root, StateDone, "shipped", "")
	lintedTask(t, root, StateBacklog, "someday", "")
	files := map[string]string{}
	for _, item := range append(mustReadTaskTree(t, root), mustReadBacklog(t, root)...) {
		files[item.ID] = readWaitFile(t, filepath.Join(item.Dir, "task.md"))
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"doing", "--waits-on", "open"}, 1, "doing is in_progress: only a todo task can be set to wait."},
		{[]string{"doing", "--no-waits-on"}, 1, "doing is in_progress: only a todo task can be set to wait."},
		{[]string{"asked", "--waits-on", "open"}, 1, "asked is blocked: only a todo task can be set to wait."},
		{[]string{"shipped", "--waits-on", "open"}, 1, "Its state is done."},
		{[]string{"someday", "--waits-on", "open"}, 1, "someday is backlog: only a todo task can be set to wait."},
		{[]string{"open", "--waits-on", "shipped"}, 1, "shipped is already done, so there is nothing to wait for."},
		{[]string{"open", "--waits-on", "someday"}, 2, `No task matching "someday"`},
	} {
		var code int
		var err error
		captureStderr(t, func() { code, err = tasksFolderEdit(root, c.args) })
		if code != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("edit %q = %d, %v; want %d and %q", c.args, code, err, c.code, c.want)
		}
	}
	for _, item := range append(mustReadTaskTree(t, root), mustReadBacklog(t, root)...) {
		if got := readWaitFile(t, filepath.Join(item.Dir, "task.md")); got != files[item.ID] || pathExists(filepath.Join(item.Dir, "log.md")) {
			t.Errorf("a refused edit changed %s:\n%s", item.ID, got)
		}
	}
}

// A wait whose log.md note cannot be written leaves task.md as it was: the tool never reports a
// refusal for a change it made.
func TestSetWaitsOnPutsTaskMDBackWhenTheNoteFails(t *testing.T) {
	root := t.TempDir()
	lintedTask(t, root, StateTodo, "first", "")
	lintedTask(t, root, StateTodo, "second", "")
	second, _ := mustCurrentTask(t, root, "second")
	before := readWaitFile(t, filepath.Join(second.Dir, "task.md"))
	// A log.md one byte short of its limit: it reads, but the note cannot be appended.
	if err := os.WriteFile(filepath.Join(second.Dir, "log.md"), []byte(strings.Repeat("x", taskMetadataFileLimit-1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := SetWaitsOn([]string{root}, second, "first", "claude (PID 7)"); err == nil {
		t.Fatalf("set with an unwritable log = %v, %v", changed, err)
	}
	if got := readWaitFile(t, filepath.Join(second.Dir, "task.md")); got != before {
		t.Fatalf("task.md after a failed note:\n%s", got)
	}
	// coop tasks edit puts task.md back the same way, its other changes too.
	var code int
	captureStderr(t, func() {
		code, _ = tasksFolderEdit(root, []string{"second", "--waits-on", "first", "--priority", "high"})
	})
	if got := readWaitFile(t, filepath.Join(second.Dir, "task.md")); code == 0 || got != before {
		t.Fatalf("edit with a full log = %d, task.md:\n%s", code, got)
	}
}

// With several queues, --waits-on takes a task from any of them, as the loop and a box's
// tasks_set_waits_on do. Of equal matches its own queue's wins, and a circle through
// another queue or an ID two queues hold is refused.
func TestTasksEditWaitsOnATaskInAnotherQueue(t *testing.T) {
	repo := t.TempDir()
	rels := []string{"api/.agent/tasks", "web/.agent/tasks"}
	api, web := filepath.Join(repo, rels[0]), filepath.Join(repo, rels[1])
	lintedTask(t, api, StateTodo, "2026-12-10-api-schema", "")
	lintedTask(t, api, StateTodo, "2026-12-10-cache", "")
	lintedTask(t, api, StateTodo, "2026-12-10-twice", "")
	lintedTask(t, web, StateTodo, "2026-12-10-web-form", "")
	lintedTask(t, web, StateTodo, "2026-12-10-cache-warmup", "")
	lintedTask(t, web, StateTodo, "2026-12-10-twice", "")
	edit := func(args ...string) (int, error) {
		t.Helper()
		var code int
		var err error
		captureStdout(t, func() {
			captureStderr(t, func() { code, err = tasksAcrossQueues(repo, rels, "edit", append([]string{"edit"}, args...)) })
		})
		return code, err
	}
	for _, c := range []struct{ on, want string }{
		{"api-schema", "2026-12-10-api-schema"},
		{"cach", "2026-12-10-cache-warmup"}, // its own queue's
		{"cache", "2026-12-10-cache"},       // a whole slug wins anywhere
		{"2026-12-10-api-schema", "2026-12-10-api-schema"},
	} {
		if code, err := edit("web-form", "--waits-on", c.on); code != 0 || err != nil {
			t.Errorf("--waits-on %s = %d, %v", c.on, code, err)
		}
		if form, _ := mustCurrentTask(t, web, "2026-12-10-web-form"); form.WaitsOn != c.want {
			t.Errorf("--waits-on %s wrote %q, want %q", c.on, form.WaitsOn, c.want)
		}
	}
	for _, c := range []struct{ id, on, want string }{
		{"api-schema", "web-form", "waits for this task in turn"},
		{"web-form", "2026-12-10-twice", "more than one"},
		{"web-form", "nothing-here", "No task matching"},
	} {
		if code, err := edit(c.id, "--waits-on", c.on); code == 0 || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s --waits-on %s = %d, %v; want %q", c.id, c.on, code, err, c.want)
		}
	}
}
