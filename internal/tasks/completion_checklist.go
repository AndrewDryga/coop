package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ErrIncompleteChecklist distinguishes unfinished work from a failed metadata
// write or cleanup. A checked item is still not independent verification evidence.
var ErrIncompleteChecklist = errors.New("task checklist is unfinished")

// A refusal names at most maxShownOpen open items, each cut to maxShownLabel runes: task.md is
// agent-authored, so the message stays readable however long the checklist grows.
const (
	maxShownOpen  = 5
	maxShownLabel = 120
)

// IncompleteChecklistError refuses completion of a task whose checklist is empty or still open.
// It matches ErrIncompleteChecklist and names the open items, so every refusal (the host CLI, the
// in-box task tools and the loop's safe stop) says what is left, not only how much.
type IncompleteChecklistError struct {
	ID          string
	Done, Total int
	Open        []string // the open items' labels in task order; empty when they are unknown
}

func (e *IncompleteChecklistError) Is(target error) bool { return target == ErrIncompleteChecklist }

func (e *IncompleteChecklistError) Error() string {
	msg := fmt.Sprintf("%v: %s has %d/%d subtasks done", ErrIncompleteChecklist, e.ID, e.Done, e.Total)
	if e.Total == 0 {
		return msg + "; record a nonempty, truthful checklist before completing"
	}
	if open := e.openSummary(); open != "" {
		msg += "; open: " + open
	}
	return msg + "; finish the remaining work and required checks, and keep a check open if it failed, could not run or has not run"
}

// openSummary lists the open items on one line, quoted and capped: `"Run the gate" and 2 more`.
// It is empty when the labels are unknown.
func (e *IncompleteChecklistError) openSummary() string {
	shown, more := e.shownOpen()
	quoted := make([]string, len(shown))
	for i, label := range shown {
		quoted[i] = strconv.Quote(label)
	}
	summary := strings.Join(quoted, ", ")
	if summary != "" && more > 0 {
		summary += fmt.Sprintf(" and %d more", more)
	}
	return summary
}

// shownOpen returns the open items a refusal names, shortened, and how many more it leaves out.
func (e *IncompleteChecklistError) shownOpen() (shown []string, more int) {
	for i, label := range e.Open {
		if i == maxShownOpen {
			return shown, len(e.Open) - maxShownOpen
		}
		if label == "" {
			label = "(unlabeled)"
		}
		shown = append(shown, truncate(label, maxShownLabel))
	}
	return shown, 0
}

// RequireCompletedChecklist enforces the structural completion contract using
// the same parsed checkboxes as task progress, including its code-fence rules.
func RequireCompletedChecklist(task Item) error {
	done, total := task.doneSubtasks(), len(task.Subtasks)
	if total > 0 && done == total {
		return nil
	}
	return &IncompleteChecklistError{ID: task.ID, Done: done, Total: total, Open: task.openSubtaskLabels()}
}

func requireCurrentCompletedChecklist(taskDir string) error {
	task, ok, err := parseTaskFolder(taskDir, StateDone)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("completion needs a readable task.md in %s", taskDir)
	}
	return RequireCompletedChecklist(task)
}

// neverWritten reports a task nobody ever wrote: every checklist item is one of the template's <…>
// placeholders, state.md is missing or still holds the template's text, and no commit carries the
// task's Coop-Task trailer. It is the scaffold `coop tasks add "<title>"` leaves, which the host's
// plain `coop tasks done` closes. One real item, a filled state.md or a commit is someone's work,
// so that task is held to the full completion contract. Anything Coop cannot read counts as
// written. project is the folder whose history is searched; with no repository or no commit yet
// there is no trailer to find.
func neverWritten(project string, task Item) bool {
	if len(task.Subtasks) == 0 || len(task.SubtaskLabels) != len(task.Subtasks) ||
		slices.ContainsFunc(task.SubtaskLabels, func(label string) bool { return !isPlaceholder(label) }) {
		return false
	}
	switch fields, err := ReadTaskState(task.Dir); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil || len(StateTemplateFields(fields)) == 0:
		return false
	}
	repo, head := auditHistory(project)
	if repo == "" || head == "" {
		return true
	}
	history, err := readRawTaskHistory(repo, head)
	return err == nil && len(history.bindings[task.ID]) == 0
}

// neverWrittenNote is the log line the host's `coop tasks done` leaves when it closes a task nobody
// wrote, so the archive never reads as finished work. coopLogNotes lists it as Coop's own.
const neverWrittenNote = "Closed without ever being written: its checklist was still the template's, its state.md was never filled in and no commit carries its " + CoopTaskTrailer + " trailer."

// closedUnwritten reports whether taskDir's log.md holds neverWrittenNote, which only that close
// writes. A log.md Coop cannot read holds none.
func closedUnwritten(taskDir string) bool {
	body, _, err := readOptionalTaskMetadataPath(filepath.Join(taskDir, "log.md"))
	return err == nil && slices.Contains(strings.Split(string(body), "\n"), "- "+neverWrittenNote)
}

// errWrittenSinceCheck refuses a never-written close when the task stopped being one between the
// command's check and the close: someone wrote in it or committed for it meanwhile.
var errWrittenSinceCheck = errors.New("the task was written to while it was closing")

// forcedClose is what a person's `coop tasks done --force` waived: an unfinished checklist, a second
// commit bound to the task, or both. Nil when the close needed no override.
type forcedClose struct {
	checklist *IncompleteChecklistError
	bindings  *ExtraBindingsError
}

// closeNotes is what a finished close left in the task's log for the person to hear at the terminal
// too: forced, what their --force waived, bound, the several commits carrying the task's trailer
// that it accepted, forced or not, and unwritten, that it took a task nobody ever wrote
// (neverWritten) with no --force. Nil when the close has nothing to add.
type closeNotes struct {
	forced    *forcedClose
	bound     *ExtraBindingsError
	unwritten bool
}

// earlierReviews is what the close says about final reviews still waiting on earlier tasks, which
// the terminal and a box's answer repeat from the log. Empty when there is nothing to say.
func (n *closeNotes) earlierReviews() string {
	if n == nil || n.bound == nil {
		return ""
	}
	return n.bound.earlierReviews()
}

// forcedCompletionNote is the log line a person's `coop tasks done --force` leaves, so the archive
// never reads as verified: the override and what was still open. Only a person at a terminal can
// force a close, and such a claim carries no process. The checklist itself stays as the person
// left it.
func forcedCompletionNote(f *forcedClose) string {
	note := "Closed with coop tasks done --force"
	if e := f.checklist; e != nil {
		if e.Total == 0 {
			note += " without a checklist"
		} else {
			open, verb := e.Total-e.Done, "were"
			if open == 1 {
				verb = "was"
			}
			note += fmt.Sprintf(" while %d of %d checklist items %s open", open, e.Total, verb)
			if summary := e.openSummary(); summary != "" {
				note += ": " + summary
			}
		}
	}
	note += "."
	if b := f.bindings; b != nil {
		note += fmt.Sprintf(" %d commits carry its %s trailer (%s), so a later review cannot reopen it.",
			b.Found, CoopTaskTrailer, strings.Join(b.Commits, ", "))
		if earlier := b.earlierReviews(); earlier != "" {
			note += " " + earlier
		}
	}
	return note
}
