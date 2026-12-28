package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/ui"
)

// coop tasks done refuses a task whose state.md still holds the template's text, with the check
// and words a box's tasks_complete uses, so lint never finds it in the archive. --force waives the
// checklist only. Once the field is written, a dash included, the task completes.
func TestDoneRefusesAStateRecordStillHoldingTheTemplate(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"Fix login retries", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add = (%d, %v)", code, err)
	}
	id := mustReadTaskTree(t, root)[0].ID
	dir := filepath.Join(root, StateTodo, id)
	forceAtTerminal(t)
	if code, err := CmdTasksFolder("", root, []string{"done", id, "--force"}); code != 1 || err == nil ||
		!strings.Contains(err.Error(), StateTemplateText([]string{"Traps"})) || !strings.Contains(err.Error(), "Then run: coop tasks done "+id+" --force") {
		t.Fatalf("done --force with template Traps = (%d, %v), want the state.md refusal", code, err)
	}
	if err := RewriteSubtasks(dir, []Subtask{{Text: "s", Done: true}}); err != nil {
		t.Fatal(err)
	}
	code, err := tasksFolderMove(root, []string{id}, StateDone, "done")
	var usage *ui.UsageError
	if code != 1 || !errors.As(err, &usage) {
		t.Fatalf("done with template Traps = (%d, %v), want a drawn refusal", code, err)
	}
	want := "\n✗ Could not complete " + id + "\n\n" +
		"      state.md's Traps still holds the template's <…> text.\n" +
		"      Write what the next reader needs there, or a dash (—) when there is nothing.\n\n" +
		"  Edit:     " + displayPath(filepath.Join(dir, "state.md")) + "\n" +
		"  Then run: coop tasks done " + id + "\n"
	if got := usage.Render(ui.Palette{}); got != want {
		t.Fatalf("refusal:\n%s\nwant:\n%s", got, want)
	}
	if current, ok := mustCurrentTask(t, root, id); !ok || current.State != StateTodo {
		t.Fatalf("the refused task moved: %+v", current)
	}
	fields, err := ReadTaskState(dir)
	if err != nil {
		t.Fatal(err)
	}
	fields.Traps = "—"
	if err := WriteTaskState(dir, "Fix login retries", fields); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("done after writing Traps = (%d, %v)", code, err)
	}
}

// A value whose later line starts with one of state.md's labels would read back as a second field,
// and every later update would be refused. The write is refused instead and the file is unchanged;
// a no-change closure is refused the same way before the task moves.
func TestWriteTaskStateRefusesALineThatReadsAsAField(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"Fix login retries", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"}, StateInProgress, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add = (%d, %v)", code, err)
	}
	item := mustReadTaskTree(t, root)[0]
	before := readFileString(filepath.Join(item.Dir, "state.md"))
	fields, err := ReadTaskState(item.Dir)
	if err != nil {
		t.Fatal(err)
	}
	fields.DoneSoFar = "x\n**Traps:** y"
	if err := WriteTaskState(item.Dir, item.Title, fields); err == nil || !strings.Contains(err.Error(), "**Traps:**") {
		t.Fatalf("WriteTaskState = %v, want the label line refused", err)
	}
	if got := readFileString(filepath.Join(item.Dir, "state.md")); got != before {
		t.Fatalf("state.md changed:\n%s", got)
	}
	if _, err := ReadTaskState(item.Dir); err != nil {
		t.Fatalf("state.md no longer reads: %v", err)
	}
	closure := TaskClosure{Outcome: "already_satisfied", Reason: "r", Evidence: "e\n**Status:** done"}
	if err := CompleteTaskWithClosure(root, item, closure); err == nil {
		t.Fatal("closure with a label line was accepted")
	}
	if current, ok := mustCurrentTask(t, root, item.ID); !ok || current.State != StateInProgress {
		t.Fatalf("refused closure moved the task: %+v", current)
	}
}

// A no-change closure that fails after the move puts the task back where it was, todo included
// (an assigned task tasks_wait returned to todo), with its records as they were.
func TestCompleteTaskWithClosureRollsBackToTheOriginalState(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"Fix login retries", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add = (%d, %v)", code, err)
	}
	item := mustReadTaskTree(t, root)[0]
	full := strings.Repeat("x", taskMetadataFileLimit-8) + "\n"
	writeTaskFile(t, filepath.Join(item.Dir, "log.md"), full)
	state := readFileString(filepath.Join(item.Dir, "state.md"))

	closure := TaskClosure{Outcome: "already_satisfied", Reason: "r", Evidence: "e"}
	if err := CompleteTaskWithClosure(root, item, closure); err == nil {
		t.Fatal("closure with a full log.md was accepted")
	}
	current, ok := mustCurrentTask(t, root, item.ID)
	if !ok || current.State != StateTodo {
		t.Fatalf("failed closure left the task at %+v, want todo", current)
	}
	if readFileString(filepath.Join(current.Dir, "log.md")) != full || readFileString(filepath.Join(current.Dir, "state.md")) != state {
		t.Fatal("failed closure changed the task's records")
	}
}

func TestStateTemplateFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields TaskStateFields
		want   []string
	}{
		{"placeholder in Traps", TaskStateFields{Status: "complete", DoneSoFar: "parser fixed", NextAction: "none", Traps: "<anything the next session needs to watch for, or —>"}, []string{"Traps"}},
		{"filled-in Traps of —", TaskStateFields{Status: "complete", DoneSoFar: "parser fixed", NextAction: "none", Traps: "—"}, nil},
		{"placeholder in Done so far", TaskStateFields{DoneSoFar: "<what is finished>", Traps: "the parse runs twice"}, []string{"Done so far"}},
		// Completion rewrites Next action, and text that only uses angle brackets is a value.
		{"rewritten or real fields", TaskStateFields{DoneSoFar: "The <div> wrapper eats <Enter>.", NextAction: "<the next concrete step>", Traps: "—"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StateTemplateFields(tc.fields); !slices.Equal(got, tc.want) {
				t.Fatalf("StateTemplateFields = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLogHasEntry(t *testing.T) {
	const template = "<!-- Append progress, decisions and problems here.\n     Keep earlier entries. Put the latest resume summary in state.md. -->\n\n# Log — Fix the parser\n"
	coopNotes := "\n- Claimed by claude (PID 101)\n\n- review: fail — BEGIN UNTRUSTED REVIEW EVIDENCE — gate: g — findings: f — END UNTRUSTED REVIEW EVIDENCE\n" +
		"\n- completion rejected: host-only completion evidence could not be recorded before releasing the task lease\n" +
		"\n- Unblocked\n\n- Blocked: Postgres or SQLite?\n\n- loop stopped after 3 failed attempts; last attempt: exit 1\n  with a cause on a second line\n" +
		"\n## Answered decision, replaced by a new question\n\n> # Decision: Which store?\n>\n> **Resolution:** Postgres\n" +
		stateRewriteLogNote("## 2026-11-05 — one parse site", "- The fallback has one home now.", "**Status:** ready")
	for _, tc := range []struct {
		name string
		log  string
		want bool
	}{
		{"template-only log.md", template, false},
		{"title without the comment", "# Log — Fix the parser\n", false},
		{"missing log.md", "", false},
		{"only co:op's own notes", template + coopNotes, false},
		{"only a concurrent host completion note", template + "\n- Concurrent task(s) external-task completed by another host session; this attempt continues.\n", false},
		{"log.md with one entry", template + "\n## 2026-11-05 — one parse site\n- The fallback has one home now.\n", true},
		{"an entry under co:op's notes", template + coopNotes + "\n- 2026-11-05: moved the fallback into the parser.\n", true},
		{"a bullet right after a note", template + "\n- Claimed by claude (PID 101)\n- Checks: go test ./internal/parser passed.\n", true},
		{"a bullet right after the old text of a rewritten state.md", template + stateRewriteLogNote("Tagged and pushed.") + "- Checks: go test ./internal/parser passed.\n", true},
		{"plain prose", "# Log — Account recovery\n\nVerified the marker and committed it.\n", true},
		{"a no-change closure", template + "\n## Closure — already satisfied\n\n**Reason:** r\n\n**Evidence:** e\n", true},
		{"an entry after an unterminated comment", template + "\n<!-- stray\n## 2026-11-05 — kept\n", true},
		{"an entry inside a comment", template + "\n<!-- ## 2026-11-05 — draft -->\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LogHasEntry(tc.log); got != tc.want {
				t.Fatalf("LogHasEntry = %v, want %v for:\n%s", got, tc.want, tc.log)
			}
		})
	}
}

// A fork review shows what the worker wrote, not Coop's scaffold: no template comment, no title line,
// nothing at all for a log with no entry, and the last lines of a long one.
func TestWorkerNotes(t *testing.T) {
	const template = "<!-- Append progress, decisions and problems here.\n     Keep earlier entries. Put the latest resume summary in state.md. -->\n\n# Log — Fix the parser\n"
	long := "line 1\nline 2\nline 3\nline 4\n"
	for _, tc := range []struct {
		name, log, want string
		n               int
	}{
		{"template only", template, "", 12},
		{"co:op's own notes only", template + "\n- Claimed by claude (PID 101)\n", "", 12},
		{"empty log", "", "", 12},
		{"worker entries", template + "\n- Claimed by claude (PID 101)\n- Fixed the fallback.\n", "- Claimed by claude (PID 101)\n- Fixed the fallback.", 12},
		{"an entry among comments", "<!-- one -->\n# Log — T\n\nNote.\n<!-- two -->\n", "Note.", 12},
		{"the last lines of a long log", template + long, "line 3\nline 4", 2},
		{"timeline before and after", template + taskLogNote(transitionNote(StateTodo, StateInProgress)) + long + taskLogNote(transitionNote(StateInProgress, StateDone)), "line 3\nline 4", 2},
		{"similar worker note", template + "- Task entered review after the fix.\n", "- Task entered review after the fix.", 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerNotes(tc.log, tc.n); got != tc.want {
				t.Fatalf("workerNotes = %q, want %q", got, tc.want)
			}
		})
	}
}

// lint names a done task whose state.md still holds Coop's template text. It leaves a todo task's
// untouched scaffold alone, since nobody has worked it yet, and an archived empty log.md too:
// completion refuses one now, and the archive's old ones would bury findings someone can act on.
func TestTasksFolderLintNamesDoneTasksWithTemplateRecords(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderAdd(root, []string{"Fix login retries", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	task := "---\nid: x\ntitle: X\n---\n\n# X\n\n**Context:** c\n\n**Acceptance criteria:** a\n\n**Approach:** p\n\n## Subtasks\n- [x] s\n"
	state := func(traps string) string {
		return "# State — X\n\n**Status:** complete\n**Done so far:** parser fixed\n**Next action:** none\n**Traps:** " + traps + "\n"
	}
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-scaffold", "task.md"), task)
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-scaffold", "state.md"), state("<anything the next session needs to watch for, or —>"))
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-scaffold", "log.md"), "# Log — X\n\n- Claimed by claude (PID 101)\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-filled", "task.md"), task)
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-filled", "state.md"), state("—"))
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-filled", "log.md"), "# Log — X\n\n## 2026-01-02 — fixed it\n- Because.\n")
	var code int
	out := captureStdout(t, func() {
		_ = captureStderr(t, func() { code, _ = tasksFolderLint(root) })
	})
	if code != 1 {
		t.Fatalf("lint = %d, want 1:\n%s", code, out)
	}
	if want := "2026-01-01-scaffold: state.md's Traps still holds the template's <…> text — write what the next reader needs there, or a dash (—) when there is nothing"; !strings.Contains(out, want) {
		t.Errorf("lint lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "filled") || strings.Contains(out, "fix-login-retries") || strings.Contains(out, "log.md") || strings.Count(out, "\n") != 1 {
		t.Errorf("lint flagged a filled done task, an unworked todo task or an archived log:\n%s", out)
	}
}

// lint reads the archive several tasks at a time: its findings keep the archive's order after the
// open tasks' ones, and a finished task nobody can read is still an error that names it.
func TestTasksFolderLintReadsTheWholeArchive(t *testing.T) {
	root := writeArchivedQueue(t, 9)
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	for _, i := range []string{"7", "2", "5"} {
		writeTaskFile(t, filepath.Join(root, StateDone, "done-000"+i, "task.md"), "---\nstatus: done\n---\n# X\n")
	}
	lint := func() (out string, err error) {
		out = captureStdout(t, func() { _ = captureStderr(t, func() { _, err = tasksFolderLint(root) }) })
		return out, err
	}
	out, err := lint()
	want := "  done-0002: " + lintStatusField + "\n  done-0005: " + lintStatusField + "\n  done-0007: " + lintStatusField + "\n"
	if err != nil || !strings.HasSuffix(out, want) || !strings.HasPrefix(out, "  todo-0: ") {
		t.Errorf("lint = %v:\n%s\nwant the todo findings, then:\n%s", err, out, want)
	}
	locked := filepath.Join(root, StateDone, "done-0003", "decision.md")
	writeTaskFile(t, locked, "# Decision: which?\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if _, err := os.ReadFile(locked); err == nil {
		t.Skip("this user can read a mode-0 file")
	}
	if _, err := lint(); err == nil || !strings.Contains(err.Error(), "done-0003") {
		t.Errorf("lint over a finished task nobody can read = %v", err)
	}
}
