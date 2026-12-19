package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func readTaskMD(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// coop tasks add and coop backlog add write priority and labels with task.md, and a repeated label
// is written once. Neither option makes the task structured.
func TestTasksAddWritesPriorityAndLabels(t *testing.T) {
	root := t.TempDir()
	for _, add := range []struct{ state, label string }{{StateTodo, "tasks add"}, {StateBacklog, "backlog add"}} {
		var code int
		var err error
		captureStderr(t, func() {
			code, err = tasksFolderAdd(root, []string{"Fix the " + add.state, "--priority", "high", "--label", "ui", "--label=bug", "--label", "ui"}, add.state, add.label)
		})
		if code != 0 || err != nil {
			t.Fatalf("%s = %d, %v", add.label, code, err)
		}
	}
	items := append(mustReadTaskTree(t, root), mustReadBacklog(t, root)...)
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	for _, item := range items {
		body := readTaskMD(t, filepath.Join(item.Dir, "task.md"))
		if item.Priority != "high" || !strings.Contains(body, "\nlabels: [ui, bug]\n") || strings.Count(body, "labels:") != 1 {
			t.Errorf("%s: priority %q\n%s", item.ID, item.Priority, body)
		}
		if !strings.HasPrefix(body, "<!--") { // still the template to fill in
			t.Errorf("%s: header options made the task structured:\n%s", item.ID, body)
		}
	}
	for _, args := range [][]string{
		{"X", "--priority", "urgent"}, {"X", "--priority", "normal"}, {"X", "--priority", "high", "--priority", "low"},
		{"X", "--label", "two words"}, {"X", "--label", "a,b"}, {"X", "--label", ""},
	} {
		if code, err := tasksFolderAdd(root, args, StateTodo, "tasks add"); code != 2 || err == nil {
			t.Errorf("%q = %d, %v; want a refusal", args, code, err)
		}
	}
}

const editFixture = "<!-- a header comment -->\n---\nid: x\ntitle: Fix it\nlabels: [ui, bug]\npriority: low\nupdated: 2026-01-01T00:00:00Z\nextra: kept\n---\n\n# Fix it\n\n**Context:** body  with  odd   spacing\t\n\n- [ ] one\n- [x] two\nno trailing newline"

// coop tasks edit rewrites only priority, labels and updated; the rest stays byte for byte.
func TestTasksEditKeepsTheRestOfTheFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, StateInProgress, "2026-12-10-fix-it", "task.md")
	writeTaskFile(t, path, editFixture)
	clockAt(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	run := func(args ...string) string {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() {
			captureStderr(t, func() { code, err = tasksFolderEdit(root, args) })
		})
		if code != 0 || err != nil {
			t.Fatalf("edit %q = %d, %v", args, code, err)
		}
		return out
	}
	run("fix-it", "--priority", "high", "--label", "api", "--no-label", "bug")
	want := strings.NewReplacer(
		"labels: [ui, bug]", "labels: [ui, api]",
		"priority: low", "priority: high",
		"updated: 2026-01-01T00:00:00Z", "updated: 2026-12-10T06:00:00-06:00",
	).Replace(editFixture)
	if got := readTaskMD(t, path); got != want {
		t.Fatalf("after edit:\n%q\nwant\n%q", got, want)
	}
	out := run("fix-it", "--priority=normal", "--no-label", "ui", "--no-label", "api", "--json")
	var report struct {
		ID, State, Priority string
		Labels              []string
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if report.ID != "2026-12-10-fix-it" || report.State != "in_progress" || report.Priority != "normal" || report.Labels == nil || len(report.Labels) != 0 {
		t.Errorf("json = %+v", report)
	}
	want = strings.Replace(strings.Replace(want, "priority: high\n", "", 1), "labels: [ui, api]", "labels: []", 1)
	if got := readTaskMD(t, path); got != want {
		t.Fatalf("normal and no labels:\n%q\nwant\n%q", got, want)
	}
	// An edit that changes nothing writes nothing, so updated: stays.
	clockAt(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	run("fix-it", "--priority", "normal", "--no-label", "gone")
	if got := readTaskMD(t, path); got != want {
		t.Errorf("a no-op edit changed the file:\n%q", got)
	}
}

// A block list of labels becomes one flow list, and an idea in the backlog can be edited.
func TestTasksEditBacklogIdeaAndBlockList(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, StateBacklog, "2026-12-10-idea", "task.md")
	writeTaskFile(t, path, "---\nid: idea\nlabels:\n  - one\n  - two\nupdated: x\n---\n# Idea\n")
	captureStderr(t, func() {
		if code, err := tasksFolderEdit(root, []string{"idea", "--label", "three"}); code != 0 || err != nil {
			t.Fatalf("edit = %d, %v", code, err)
		}
	})
	got := readTaskMD(t, path)
	if !strings.HasPrefix(got, "---\nid: idea\nlabels: [one, two, three]\nupdated: ") || !strings.HasSuffix(got, "\n---\n# Idea\n") {
		t.Errorf("backlog edit:\n%s", got)
	}
	if labels := FrontmatterList(got, "labels"); !slices.Equal(labels, []string{"one", "two", "three"}) {
		t.Errorf("labels = %q", labels)
	}
}

// coop tasks edit refuses a done task, an unknown priority, an unknown id, a bad label and an edit
// with nothing to change, and leaves the file alone.
func TestTasksEditRefusals(t *testing.T) {
	root := t.TempDir()
	done := filepath.Join(root, StateDone, "2026-12-10-shipped", "task.md")
	writeTaskFile(t, done, "---\nid: shipped\nupdated: x\n---\n# Shipped\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-12-10-open", "task.md"), "---\nid: open\n---\n# Open\n")
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"shipped", "--priority", "high"}, 1, "Could not edit 2026-12-10-shipped"},
		{[]string{"shipped", "--label", "ui", "--priority", "high"}, 1, "Could not edit 2026-12-10-shipped"},
		{[]string{"open", "--priority", "urgent"}, 2, `Invalid value "urgent" for "--priority"`},
		{[]string{"nothing-here", "--priority", "high"}, 2, `No task matching "nothing-here"`},
		{[]string{"open", "--label", "a b"}, 2, `Invalid value "a b" for "--label"`},
		{[]string{"open", "--no-label", "a,b"}, 2, `Invalid value "a,b" for "--no-label"`},
		{[]string{"open"}, 2, "Missing --priority, --before, --after, --label, --no-label, --waits-on or --no-waits-on"},
		{[]string{"open", "--label", "x", "--no-label", "x"}, 2, "Cannot combine"},
		{[]string{"open", "--bogus"}, 2, "--bogus"},
	} {
		code, err := tasksFolderEdit(root, c.args)
		if code != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("edit %q = %d, %v; want %d and %q", c.args, code, err, c.code, c.want)
		}
	}
	if got := readTaskMD(t, done); got != "---\nid: shipped\nupdated: x\n---\n# Shipped\n" {
		t.Errorf("done task changed:\n%s", got)
	}
}

// A finished task still takes a label change, and nothing else: its labels are how a person files it.
func TestTasksEditLabelsADoneTask(t *testing.T) {
	root := t.TempDir()
	done := filepath.Join(root, StateDone, "2026-12-10-shipped", "task.md")
	writeTaskFile(t, done, "---\nid: shipped\n---\n# Shipped\n")
	if code, err := tasksFolderEdit(root, []string{"shipped", "--label", "ui"}); code != 0 || err != nil {
		t.Fatalf("label a done task = %d, %v; want 0", code, err)
	}
	if got := readTaskMD(t, done); !strings.Contains(got, "ui") {
		t.Errorf("done task did not take the label:\n%s", got)
	}
	if code, err := tasksFolderEdit(root, []string{"shipped", "--no-label", "ui"}); code != 0 || err != nil {
		t.Fatalf("remove a done task's label = %d, %v; want 0", code, err)
	}
	if got := readTaskMD(t, done); strings.Contains(got, "ui") {
		t.Errorf("done task kept the label:\n%s", got)
	}
}

// With several queues, edit finds the task, or the idea, in whichever queue holds it.
func TestTasksEditAcrossQueues(t *testing.T) {
	repo := t.TempDir()
	rels := []string{".agent/tasks", "web/.agent/tasks"}
	task := filepath.Join(repo, rels[1], StateTodo, "2026-12-10-web-fix", "task.md")
	idea := filepath.Join(repo, rels[1], StateBacklog, "2026-12-10-web-idea", "task.md")
	writeTaskFile(t, task, "---\nid: web-fix\n---\n# Web fix\n")
	writeTaskFile(t, idea, "---\nid: web-idea\n---\n# Web idea\n")
	if err := os.MkdirAll(filepath.Join(repo, rels[0], StateTodo), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, path string }{{"web-fix", task}, {"web-idea", idea}} {
		captureStderr(t, func() {
			if code, err := tasksAcrossQueues(repo, rels, "edit", []string{"edit", c.id, "--priority", "low"}); code != 0 || err != nil {
				t.Fatalf("edit %s = %d, %v", c.id, code, err)
			}
		})
		if fields, _ := SplitFrontmatter(readTaskMD(t, c.path)); fields["priority"] != "low" {
			t.Errorf("%s: %v", c.id, fields)
		}
	}
}
