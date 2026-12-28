package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTask creates <root>/<state>/<id>/<file>=content for each entry, making dirs.
func writeTaskFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkQueueProgress is the loop's progress tick (every 2 s while an iteration runs) and the
// whole-tree read inside every board frame, on a queue shaped like this repository's: a few live
// tasks over 1,300 archived ones.
func BenchmarkQueueProgress(b *testing.B) {
	root := writeArchivedQueue(b, 1300)
	for b.Loop() {
		if counts, _, err := QueueProgress([]string{root}); err != nil || counts.Done != 1300 {
			b.Fatalf("counts = %+v, %v", counts, err)
		}
	}
}

// BenchmarkCountTasks is the loop's count of the same queue between iterations.
func BenchmarkCountTasks(b *testing.B) {
	root := writeArchivedQueue(b, 1300)
	for b.Loop() {
		if counts, err := CountTasks([]string{root}); err != nil || counts.Done != 1300 {
			b.Fatalf("counts = %+v, %v", counts, err)
		}
	}
}

// BenchmarkCountOpenTasks is coop prompt's read, on every shell prompt, of the same queue.
func BenchmarkCountOpenTasks(b *testing.B) {
	root := writeArchivedQueue(b, 1300)
	for b.Loop() {
		if counts, err := CountOpenTasks([]string{root}); err != nil || counts.Todo != 5 {
			b.Fatalf("counts = %+v, %v", counts, err)
		}
	}
}

// writeArchivedQueue writes a queue shaped like this repository's: five todo tasks over done
// archived ones, named done-0000 on, oldest first.
func writeArchivedQueue(tb testing.TB, done int) string {
	tb.Helper()
	root := filepath.Join(tb.TempDir(), ".agent", "tasks")
	write := func(state, id string) {
		dir := filepath.Join(root, state, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+id+"\n\n- [x] done\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	for i := range done {
		write(StateDone, fmt.Sprintf("done-%04d", i))
	}
	for i := range 5 {
		write(StateTodo, fmt.Sprintf("todo-%d", i))
	}
	return root
}

// Every reader that needs only an archived task's id and state leaves its task.md closed: a lookup by
// part of an ID, a wait, the sweep guard, and each queue read of a loop iteration.
func TestQueueReadersOpenNoArchivedTask(t *testing.T) {
	root := writeArchivedQueue(t, 3)
	repo := filepath.Dir(filepath.Dir(root))
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-shipped", "task.md"), "# Shipped\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-next", "task.md"), "---\nwaits_on: done-0000\n---\n# Next\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "stuck", "task.md"), "# Stuck\n")
	locked := filepath.Join(root, StateDone, "done-0000", "task.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if _, err := ReadTaskTree(root); err == nil {
		t.Skip("this user can read a mode-0 file, so the test cannot tell a read")
	}
	hosts := []string{root}
	for name, read := range map[string]func() error{
		"find":        func() error { _, err := FindTask(root, "2-next"); return err },
		"held":        func() error { _, err := heldTaskFolders(hosts, nil); return err },
		"waiting":     func() error { _, err := waitingTaskFolders(hosts); return err },
		"not yet due": func() error { _, err := TasksNotYetDue(hosts); return err },
		"check wait":  func() error { return CheckNewWaitsOn(hosts, "todo-0") },
		"progress":    func() error { _, _, err := QueueProgress(hosts); return err },
		"snapshot":    func() error { _, err := QueueSnapshot(hosts); return err },
		"duplicates":  func() error { _, err := NonArchivedDuplicateTaskIDs(hosts); return err },
		"unblock":     func() error { _, err := UnblockResolved(hosts); return err },
		"release":     func() error { _, err := ReleaseGoneOwners(hosts); return err },
		"decisions": func() error {
			_, err := tasksDecisionsAll(repo, []string{TasksRoot, "b/.agent/tasks"}, nil)
			return err
		},
		"settle waits": func() error { _, err := SettleTaskWaits(hosts, testLeaseOwner()); return err },
		"edit":         func() error { _, err := tasksFolderEdit(root, []string{"2-next", "--priority", "high"}); return err },
	} {
		var err error
		captureStdout(t, func() { err = read() })
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	assignment, err := assignLoopTask(hosts, testLeaseOwner())
	if err != nil || assignment.Lease == nil {
		t.Fatalf("assign over an unreadable archived task = %+v, %v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	// A finished task found by a part of its ID is read in full: its title, not its ID.
	if got, err := FindTask(root, "shipped"); err != nil || got.Title != "Shipped" || got.skimmed {
		t.Errorf("FindTask(shipped) = %+v, %v", got, err)
	}
	if got, err := FindTaskAcrossQueues(repo, []string{TasksRoot, "b/.agent/tasks"}, "shipped"); err != nil || got.Title != "Shipped" || got.skimmed {
		t.Errorf("FindTaskAcrossQueues(shipped) = %+v, %v", got, err)
	}
	// Asked for by name, the task nobody can read is still an error.
	if _, err := FindTask(root, "one-0000"); err == nil {
		t.Error("FindTask returned a task whose task.md cannot be read")
	}
}

// coop prompt counts the open tasks and never lists the archive: a done folder nobody can read
// leaves its counts right.
func TestCountOpenTasksNeverListsTheArchive(t *testing.T) {
	root := writeArchivedQueue(t, 3)
	writeTaskFile(t, filepath.Join(root, StateInProgress, "doing", "task.md"), "# Doing\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "stuck", "task.md"), "# Stuck\n")
	want := TaskCounts{Todo: 5, Doing: 1, Blocked: 1}
	if got, err := CountOpenTasks([]string{root}); err != nil || got != want {
		t.Fatalf("CountOpenTasks = %+v, %v; want %+v", got, err, want)
	}
	done := filepath.Join(root, StateDone)
	if err := os.Chmod(done, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(done, 0o755) })
	if _, err := CountTasks([]string{root}); err == nil {
		t.Skip("this user can list a mode-0 folder, so the test cannot tell a read")
	}
	if got, err := CountOpenTasks([]string{root}); err != nil || got != want {
		t.Errorf("CountOpenTasks with an unreadable archive = %+v, %v; want %+v", got, err, want)
	}
	// The same task in two open states is a copy mistake, which no count hides.
	writeTaskFile(t, filepath.Join(root, StateTodo, "stuck", "task.md"), "# Stuck\n")
	if _, err := CountOpenTasks([]string{root}); err == nil {
		t.Error("CountOpenTasks counted a task that is in two open states")
	}
}

// coop tasks ls and completion know a done task by its folder, as the loop's counts do: they match the
// whole read's on a 1,300-task archive, a folder with no task.md still counts as no task, and an
// archived task.md nobody can read stops only the views that show it.
func TestOpenTaskTreeReadsNoArchivedTask(t *testing.T) {
	root := writeArchivedQueue(t, 1300)
	writeTaskFile(t, filepath.Join(root, StateInProgress, "doing", "task.md"), "# Doing\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "stuck", "task.md"), "# Stuck\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "no-task-md", "notes.md"), "not a task\n")
	writeTaskFile(t, filepath.Join(root, StateDone, ".DS_Store"), "")
	writeTaskFile(t, filepath.Join(root, StateDone, "zz-recent", "task.md"), "# Recently shipped\n")
	full, _, err := QueueProgress([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := CountTasks([]string{root}); err != nil || got != full {
		t.Fatalf("CountTasks = %+v, %v; the whole read counts %+v", got, err, full)
	}
	if full.Done != 1301 {
		t.Fatalf("whole read counts %d done, want 1301", full.Done)
	}

	// An archived task.md that cannot be read: the counts, the open tree and a listing that does not
	// show it never open it; the listing of the whole archive does, and says so.
	locked := filepath.Join(root, StateDone, "done-0000", "task.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if _, err := ReadTaskTree(root); err == nil {
		t.Skip("this user can read a mode-0 file, so the test cannot tell a read")
	}
	if got, err := CountTasks([]string{root}); err != nil || got != full {
		t.Errorf("CountTasks with an unreadable archived task = %+v, %v; want %+v", got, err, full)
	}
	items, err := ReadOpenTaskTree(root)
	if err != nil || len(items) != full.Total() {
		t.Fatalf("ReadOpenTaskTree = %d tasks, %v; want %d", len(items), err, full.Total())
	}
	for _, item := range items {
		if item.skimmed != (item.State == StateDone) {
			t.Errorf("task %s in %s: skimmed = %v", item.ID, item.State, item.skimmed)
		}
	}
	for _, only := range [][]string{nil, {StateTodo}} {
		var code int
		out := captureStdout(t, func() { code, err = tasksFolderList(root, false, only...) })
		if code != 0 || err != nil {
			t.Errorf("ls %v = %d, %v", only, code, err)
		}
		if shown := strings.Contains(out, "Recently shipped"); shown != (only == nil) {
			t.Errorf("ls %v shows the newest done task by its title: %v, want %v:\n%s", only, shown, only == nil, out)
		}
	}
	repo := filepath.Dir(filepath.Dir(root)) // the roll-up reads each queue once, the same way
	var code int
	out := captureStdout(t, func() {
		code, err = tasksListAll(repo, []string{TasksRoot, "other/.agent/tasks"}, []string{"--todo"}, "")
	})
	if code != 0 || err != nil || !strings.Contains(out, "todo-4") {
		t.Errorf("roll-up ls --todo = %d, %v:\n%s", code, err, out)
	}
	if code, err := tasksFolderList(root, true, StateDone); code == 0 || err == nil {
		t.Errorf("ls --done --all read past an unreadable task.md: %d, %v", code, err)
	}
}

func TestSplitFrontmatter(t *testing.T) {
	fields, body := SplitFrontmatter("---\nid: x-1\ntitle: Do the thing\nlabels: [a, b]\n# a comment\n---\n\n# Heading\nbody text\n")
	if fields["id"] != "x-1" || fields["title"] != "Do the thing" || fields["labels"] != "[a, b]" {
		t.Fatalf("fields = %v", fields)
	}
	if _, ok := fields["a comment"]; ok {
		t.Errorf("comment line leaked into fields: %v", fields)
	}
	if got := firstH1(body); got != "Heading" {
		t.Errorf("body H1 = %q", got)
	}

	// A YAML-quoted scalar is unquoted — a title opening with a flow indicator ([) MUST be quoted,
	// so it arrives with quotes and must be stripped (else the list shows literal "…").
	if fq, _ := SplitFrontmatter("---\ntitle: \"[DEAD] approvals reason\"\n---\nbody\n"); fq["title"] != "[DEAD] approvals reason" {
		t.Errorf("quoted title not unquoted: %q", fq["title"])
	}

	// No header → all body, no fields.
	f2, b2 := SplitFrontmatter("# Just a title\ntext")
	if len(f2) != 0 || b2 != "# Just a title\ntext" {
		t.Errorf("no-header parse: fields=%v body=%q", f2, b2)
	}
	// Unterminated header → treat as body, don't hang/panic.
	f3, b3 := SplitFrontmatter("---\nid: x\nno closing fence\n")
	if len(f3) != 0 || b3 == "" {
		t.Errorf("unterminated header should fall back to body: fields=%v", f3)
	}
}

func TestUnquoteScalar(t *testing.T) {
	cases := map[string]string{
		`"[DEAD] foo"`: `[DEAD] foo`, // double-quoted (required for a leading [)
		`'it''s ok'`:   `it's ok`,    // single-quoted: '' is an escaped '
		`plain`:        `plain`,      // unquoted → as-is
		`[a, b]`:       `[a, b]`,     // a bare flow value isn't quoted → untouched
		`""`:           ``,           // empty quoted
	}
	for in, want := range cases {
		if got := unquoteScalar(in); got != want {
			t.Errorf("unquoteScalar(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScanSubtasksSkipsFences(t *testing.T) {
	body := "## Subtasks\n- [ ] one\n- [x] two\n  - [X] nested done\n```\n- [ ] fenced, not a subtask\n```\n- [w] in progress\n"
	subs, _ := scanSubtasks(body)
	if len(subs) != 4 {
		t.Fatalf("want 4 subtasks (fenced one excluded), got %d: %v", len(subs), subs)
	}
	done := 0
	for _, d := range subs {
		if d {
			done++
		}
	}
	if done != 2 { // [x] and [X]; [ ] and [w] are not done
		t.Errorf("done subtasks = %d, want 2", done)
	}
}

// The exported checklist is the same scan with its labels: one entry per counted checkbox, in
// order, control characters stripped, so a control plane can show "Run the gate" beside the
// boolean a checkpoint carried for it instead of "subtask 3".
func TestScanChecklistKeepsLabelsAlignedWithSubtasks(t *testing.T) {
	body := "## Subtasks\n- [ ] one\n- [x] two\x1b[0m bright\n  - [X] nested done\n```\n- [ ] fenced\n```\n- [w] in progress\n"
	items := ScanChecklist(body)
	subs, labels := scanSubtasks(body)
	if len(items) != len(subs) || len(labels) != len(subs) {
		t.Fatalf("checklist has %d items, subtasks %d, labels %d", len(items), len(subs), len(labels))
	}
	want := []ChecklistItem{{"one", false}, {"two[0m bright", true}, {"nested done", true}, {"in progress", false}}
	for i, item := range items {
		if item != want[i] || item.Checked != subs[i] || item.Label != labels[i] {
			t.Errorf("item %d = %+v, want %+v (subtask %v, label %q)", i, item, want[i], subs[i], labels[i])
		}
	}
}

func TestParseTaskFolderTitleResolution(t *testing.T) {
	dir := t.TempDir()
	// frontmatter title wins
	a := filepath.Join(dir, StateTodo, "2026-01-01-a")
	writeTaskFile(t, filepath.Join(a, "task.md"), "---\ntitle: From frontmatter\n---\n# From H1\n")
	if it, ok := mustParseTaskFolder(t, a, StateTodo); !ok || it.Title != "From frontmatter" || it.ID != "2026-01-01-a" {
		t.Fatalf("frontmatter title: ok=%v item=%+v", ok, it)
	}
	// no frontmatter title → H1
	b := filepath.Join(dir, StateTodo, "2026-01-01-b")
	writeTaskFile(t, filepath.Join(b, "task.md"), "# Heading title\nbody")
	if it, _ := mustParseTaskFolder(t, b, StateTodo); it.Title != "Heading title" {
		t.Errorf("H1 title = %q", it.Title)
	}
	// neither → id
	c := filepath.Join(dir, StateTodo, "2026-01-01-c")
	writeTaskFile(t, filepath.Join(c, "task.md"), "just prose, no heading")
	if it, _ := mustParseTaskFolder(t, c, StateTodo); it.Title != "2026-01-01-c" {
		t.Errorf("id fallback title = %q", it.Title)
	}
	// no task.md → not a task
	empty := filepath.Join(dir, StateTodo, "not-a-task")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := mustParseTaskFolder(t, empty, StateTodo); ok {
		t.Errorf("folder without task.md should not parse as a task")
	}
}

func TestReadTaskTreeAndCounts(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-second", "task.md"), "# Second todo\n- [ ] a\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-first", "task.md"), "# First todo\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-03-active", "task.md"), "# Active one\n- [x] done\n- [ ] todo\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "2026-01-04-stuck", "task.md"), "# Stuck\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "2026-01-04-stuck", "decision.md"), "# Decision: ?\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-05-shipped", "task.md"), "# Shipped\n")
	// a stray non-task folder is ignored
	if err := os.MkdirAll(filepath.Join(root, StateTodo, "scratch"), 0o755); err != nil {
		t.Fatal(err)
	}

	items := mustReadTaskTree(t, root)
	if len(items) != 5 {
		t.Fatalf("want 5 tasks, got %d", len(items))
	}
	// sorted by state (todo first), then ID within state
	if items[0].ID != "2026-01-01-first" || items[1].ID != "2026-01-02-second" {
		t.Errorf("todo not sorted by id: %s, %s", items[0].ID, items[1].ID)
	}
	if items[0].State != StateTodo || items[4].State != StateDone {
		t.Errorf("state ordering wrong: %s … %s", items[0].State, items[4].State)
	}

	c, active := TaskTreeCounts(items)
	if c.Todo != 2 || c.Doing != 1 || c.Blocked != 1 || c.Done != 1 {
		t.Errorf("counts = %+v", c)
	}
	if active != "Active one" { // first in_progress wins over todo
		t.Errorf("active = %q, want the in_progress task", active)
	}

	// blocked task carries its decision; the in_progress one has 1/2 subtasks done
	var stuck, act Item
	for _, it := range items {
		switch it.ID {
		case "2026-01-04-stuck":
			stuck = it
		case "2026-01-03-active":
			act = it
		}
	}
	if !stuck.HasDecision {
		t.Errorf("blocked task should report HasDecision")
	}
	if len(act.Subtasks) != 2 || act.doneSubtasks() != 1 {
		t.Errorf("active subtasks = %v (done %d)", act.Subtasks, act.doneSubtasks())
	}
}

func TestReadTaskTreeRejectsPersistentDuplicate(t *testing.T) {
	root := t.TempDir()
	// the SAME id present in both 10_in_progress and 99_done, as during a mid-read move
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-01-x", "task.md"), "# X\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-x", "task.md"), "# X\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-a", "task.md"), "# A\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-03-b", "task.md"), "# B\n")

	if _, err := ReadTaskTree(root); err == nil || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Fatalf("persistent duplicate error = %v", err)
	}
}

func TestQueueCounts(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, TasksRoot)
	writeTaskFile(t, filepath.Join(dir, StateTodo, "2026-01-01-a", "task.md"), "# one\n")
	writeTaskFile(t, filepath.Join(dir, StateInProgress, "2026-01-02-b", "task.md"), "# two\n")
	c, active := mustQueueCounts(t, dir)
	if c.Todo != 1 || c.Doing != 1 {
		t.Errorf("counts = %+v", c)
	}
	if active != "two" {
		t.Errorf("active = %q", active)
	}
	// A missing/empty tree reads as all-zero, no panic.
	if c0, a0 := mustQueueCounts(t, filepath.Join(t.TempDir(), "nope")); c0.Total() != 0 || a0 != "" {
		t.Errorf("missing tree = %+v %q, want zero/empty", c0, a0)
	}
}

func TestTaskTreeCountsActiveFallsBackToTodo(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-only", "task.md"), "# Only todo\n")
	_, active := TaskTreeCounts(mustReadTaskTree(t, root))
	if active != "Only todo" {
		t.Errorf("active = %q, want the todo task when none in progress", active)
	}
}

func TestFrontmatterList(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		want    string
	}{
		"flow":           {"---\npaths: [svc/a/main.go, \"docs/**\"]\n---\n", "svc/a/main.go|docs/**"},
		"block":          {"---\ntitle: x\npaths:\n  - svc/a/main.go\n  - sp ace.txt\nlabels: []\n---\n", "svc/a/main.go|sp ace.txt"},
		"scalar":         {"---\npaths: svc/a/main.go, docs/**\n---\n", "svc/a/main.go|docs/**"},
		"empty flow":     {"---\npaths: []\n---\n", ""},
		"missing":        {"---\ntitle: x\n---\n", ""},
		"no frontmatter": {"# just a body\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := strings.Join(FrontmatterList(tc.content, "paths"), "|"); got != tc.want {
				t.Errorf("FrontmatterList = %q, want %q", got, tc.want)
			}
		})
	}
}
