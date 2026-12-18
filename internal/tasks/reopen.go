package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop tasks reopen <id> "<feedback>"`: a person returns a finished task to todo with written
// feedback. A task with one commit carrying its trailer is reopened the way a final review's verdict
// reopens one (PrepareReviewReopen and MoveTrustedTasksFromDoneWith): it keeps that commit as its one
// binding, and its fix is one commit without the trailer, or none. The reopen record names the
// feedback round, so the next worker gets the person's words (FeedbackResumePrompt) and the rework
// rules. A task no commit binds returns as ordinary work. Either way it goes to todo, for whichever
// loop takes it next; a person's reopen holds no lease.

const reopenUsage = `coop tasks reopen <task-id> "<feedback>" [--json]`

// reopenedBy opens the log.md note a person's reopen writes (coopLogNotes).
const reopenedBy = "Reopened with a person's feedback"

// ReopenExitSeveralCommits is the exit code of a reopen refused because several commits carry the
// task's trailer, so a program can offer a new task for the fix without reading the message.
const ReopenExitSeveralCommits = 3

// ReopenExitBusy is the exit code of a reopen refused because another co:op process held the
// checkout's ref authority for the whole wait. Nothing was changed, so a program can send the same
// reopen again.
const ReopenExitBusy = 4

// reopenLockWait bounds how long a reopen waits for the ref authority. Its holders keep it for a
// completion's validate-and-consume window, a signing rewrite or a fork's land: seconds, so a
// person's press outlasts them, and a stuck holder still ends in a refusal. A test shortens it.
var reopenLockWait = 20 * time.Second

const reopenLockPoll = 200 * time.Millisecond

// lockForReopen takes the ref authority for a reopen, waiting a bounded time while another process
// holds it. Only that contention is waited out: it is refused before the reopen reads or changes
// anything, so trying again cannot repeat a change. Every other failure returns at once. After a
// wait, the task must be as it was when the reopen started (same folder, task.md and log.md), so a
// reopen pressed for one completion never lands on a newer one or on a task another reopen took.
// HEAD may move meanwhile (a land or a signing rewrite holds the same lock); the reopen reads its
// commit under the lock.
func lockForReopen(cfg *config.Config, repo string, rels, args []string) (func(), int, error) {
	release, err := LockRefAuthority(cfg, repo)
	var busy *RefAuthorityBusy
	if !errors.As(err, &busy) {
		if err != nil {
			return nil, -1, fmt.Errorf("acquire ref authority for %s: %w", repo, err)
		}
		return release, 0, nil
	}
	req, _ := parseTaskReopenArgs(args) // malformed arguments were refused before the lock
	id := ui.SafeInline(req.id)
	before := reopenMark(repo, rels, req.id)
	ui.Note("Waiting for another co:op process to finish with this checkout…")
	for deadline := time.Now().Add(reopenLockWait); time.Now().Before(deadline); {
		time.Sleep(reopenLockPoll)
		release, err = LockRefAuthority(cfg, repo)
		if errors.As(err, &busy) {
			continue
		}
		if err != nil {
			return nil, -1, fmt.Errorf("acquire ref authority for %s: %w", repo, err)
		}
		if reopenMark(repo, rels, req.id) != before {
			release()
			return nil, 1, ui.CommandFailed("Could not reopen "+id,
				"It changed while co:op waited for another co:op process. Look at it again before you reopen it.")
		}
		return release, 0, nil
	}
	rows := [][2]string{{"Try again:", fmt.Sprintf("coop tasks reopen %s %q", id, "<feedback>")}}
	if busy.Holder != "" {
		rows = append(rows, [2]string{"Busy with:", ui.SafeInline(busy.Holder)})
	}
	refusal := ui.CommandFailed("Could not reopen "+id,
		fmt.Sprintf("Another co:op process kept this checkout busy for %s. Nothing was changed.", reopenLockWait.Round(time.Second)), rows...)
	refusal.ExitCode = ReopenExitBusy
	return nil, ReopenExitBusy, refusal
}

// reopenMark is what a reopen checks did not change while it waited: which queue and folder hold
// task id, and its task.md and log.md. "" when no queue has it.
func reopenMark(repo string, rels []string, id string) string {
	h, found := sha256.New(), false
	for _, rel := range rels {
		t, err := FindTask(filepath.Join(repo, rel), id)
		if err != nil {
			continue
		}
		found = true
		fmt.Fprintf(h, "%s\x00%s\x00", rel, t.Dir)
		for _, name := range []string{"task.md", "log.md"} {
			body, _ := os.ReadFile(filepath.Join(t.Dir, name))
			fmt.Fprintf(h, "%d\x00", len(body))
			h.Write(body)
		}
	}
	if !found {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

type reopenRequest struct {
	id, feedback string
	json         bool
}

func parseTaskReopenArgs(args []string) (reopenRequest, error) {
	const command = "coop tasks reopen"
	var req reopenRequest
	var words []string
	for _, arg := range args {
		switch {
		case arg == "--json" && req.json:
			return req, ui.RepeatedOption(arg, command)
		case arg == "--json":
			req.json = true
		case arg != "-" && strings.HasPrefix(arg, "-") && req.id == "":
			return req, unknownOptionErr(arg, command, []string{"--json"})
		case req.id == "":
			req.id = arg
		default:
			words = append(words, arg)
		}
	}
	if req.id == "" {
		return req, ui.MissingArgument("task ID", command, reopenUsage)
	}
	req.feedback = strings.TrimSpace(strings.Join(words, " "))
	if req.feedback == "" {
		return req, ui.MissingArgument("feedback", command, reopenUsage)
	}
	if !ValidFeedback(req.feedback) {
		return req, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid feedback for %q", command),
			Cause:    "Use " + FeedbackRule() + ".",
			Rows:     [][2]string{{"Usage:", reopenUsage}, {"Help:", ui.HelpCommand(command)}},
		}
	}
	return req, nil
}

// TaskReopen is what a person's reopen did.
type TaskReopen struct {
	Task   Item
	Round  FeedbackRound
	Commit string // the bound commit's short ID and subject, or "" when no commit binds the task
}

func tasksFolderReopen(project, root string, args []string) (int, error) {
	req, err := parseTaskReopenArgs(args)
	if err != nil {
		return 2, err
	}
	t, err := FindTask(root, req.id)
	if err != nil {
		return lookupExit(err), err
	}
	reopened, err := ReopenTask(project, root, t, req.feedback, time.Now())
	if err != nil {
		var refusal *ui.UsageError
		if errors.As(err, &refusal) {
			if refusal.ExitCode == ReopenExitSeveralCommits {
				return ReopenExitSeveralCommits, err
			}
			return 1, err
		}
		return -1, err
	}
	if req.json {
		return 0, printReopenedTask(reopened)
	}
	ui.OK("Reopened task: %s", reopened.Task.Title)
	ui.Note("\n  Your feedback is saved in task.md, round %d. The task is back in todo.", reopened.Round.Round)
	if reopened.Commit != "" {
		ui.Note("  Its fix goes on top of: %s", reopened.Commit)
	} else {
		ui.Note("  No commit on this branch carries its %s trailer.", CoopTaskTrailer)
	}
	return 0, nil
}

func printReopenedTask(r TaskReopen) error {
	commit, _, _ := strings.Cut(r.Commit, " ")
	body, err := json.MarshalIndent(struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
		State   string `json:"state"`
		Path    string `json:"path"`
		Round   int    `json:"round"`
		Commit  string `json:"commit,omitempty"`
	}{1, r.Task.ID, "todo", r.Task.Dir, r.Round.Round, commit}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

// ReopenTask returns the done task t to todo with a person's feedback, all or nothing. A refusal is
// a *ui.UsageError that names what to run instead.
func ReopenTask(project, root string, t Item, feedback string, now time.Time) (TaskReopen, error) {
	id := ui.SafeInline(t.ID)
	refuse := func(cause string, rows ...[2]string) error {
		return ui.CommandFailed("Could not reopen "+id, cause, rows...)
	}
	again := fmt.Sprintf("coop tasks reopen %s %q", id, "<feedback>")
	switch t.State {
	case StateDone:
	case StateBlocked:
		return TaskReopen{}, refuse("It is blocked. Your answer to its decision is the feedback.",
			[2]string{"Answer it:", "coop tasks unblock " + id + ` "<answer>"`})
	default:
		if fork := taskForkName(root, t); fork != "" {
			return TaskReopen{}, refuse("Fork "+ui.SafeInline(fork)+" is working on it, and its work is not merged.",
				[2]string{"Send it to the fork:", "coop fork rework " + ui.SafeInline(fork) + ` "<feedback>"`})
		}
		return TaskReopen{}, refuse("It is " + StateLabel(t.State) + ", not done. Nothing to reopen.")
	}
	if running, err := finalReviewRunning(root); err != nil {
		return TaskReopen{}, fmt.Errorf("inspect the final reviews of %s: %w", root, err)
	} else if running {
		return TaskReopen{}, refuse("A loop's final review is running.", [2]string{"Try again when it ends:", again})
	}
	repo, head := auditHistory(project)
	var bound []string
	if repo != "" && head != "" {
		bindings, ok := rawTaskBindings(repo, head)
		if !ok {
			return TaskReopen{}, fmt.Errorf("read the commits carrying %s trailers in %s", CoopTaskTrailer, repo)
		}
		bound = bindings[t.ID]
	}
	if len(bound) > 1 {
		refusal := ui.CommandFailed("Could not reopen "+id,
			extraBindings(repo, t.ID, bound).facts("Task")+".\nA loop binds one commit per task, so it could not finish this task again.",
			[2]string{"Add a task for the fix instead:", `coop tasks add "<title>"`})
		refusal.ExitCode = ReopenExitSeveralCommits
		return TaskReopen{}, refusal
	}
	var reopen *AuditReopenRecord
	var pending *PendingReviewRecord
	result := TaskReopen{Task: t}
	shortID := ""
	if len(bound) == 1 {
		record, prior, err := PrepareReviewReopen(repo, root, t.ID, "")
		if err != nil {
			return TaskReopen{}, fmt.Errorf("reopen task %s on its commit %s: %w", t.ID, shortCommit(bound[0]), err)
		}
		reopen, pending = &record, prior
		shortID = forkspace.GitOut(repo, "show", "-s", "--format=%h", bound[0])
		result.Commit = markHidden(forkspace.GitOut(repo, "show", "-s", "--format=%h %s", bound[0]))
		if shortID == "" {
			shortID = shortCommit(bound[0])
		}
	}
	round, restoreFeedback, err := addTaskFeedbackRound(root, t.ID, feedback, shortID, now)
	if err != nil {
		return TaskReopen{}, fmt.Errorf("save the feedback for %s: %w", t.ID, err)
	}
	result.Round = round
	if reopen != nil {
		reopen.Feedback = round.SHA256
	}
	move := TrustedTaskMove{
		Root: root, Task: t, NewState: StateTodo, Reopen: reopen, PendingReview: pending,
		MetadataNames: []string{"task.md", "log.md", "state.md"},
		AfterMove:     reopenedWithFeedback(t.ID, round, now),
	}
	if err := MoveTrustedTasksFromDoneWith([]TrustedTaskMove{move}); err != nil {
		if restoreErr := restoreFeedback(); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore the feedback record: %w", restoreErr))
		}
		if errors.Is(err, errLeaseCandidateGone) {
			return TaskReopen{}, refuse("It changed while co:op reopened it.", [2]string{"Try again:", again})
		}
		return TaskReopen{}, fmt.Errorf("reopen task %s: %w", t.ID, err)
	}
	result.Task.State, result.Task.Dir = StateTodo, filepath.Join(root, StateTodo, t.ID)
	if pending != nil {
		// The loop's next start marks the review reopened on its own (it finds the task out of the
		// archive with review authority), so a failure here leaves the debt owed, not lost.
		if err := MarkExpectedPendingReviewsReopened([]string{root}, []PendingReviewRecord{*pending}); err != nil {
			ui.Warn("The task's final review is still owed; the next loop records it as reopened: %v", err)
		}
	}
	return result, nil
}

// reopenedWithFeedback writes a person's feedback round into a reopened task's folder: the Feedback
// section and subtask, the log note and the resume note. A fork's rework writes the same.
func reopenedWithFeedback(id string, round FeedbackRound, now time.Time) func(string) error {
	return func(dir string) error {
		if err := AddFeedbackToTask(dir, round, now); err != nil {
			return err
		}
		return errors.Join(
			AppendTaskLogStrict(dir, fmt.Sprintf("%s (round %d); it is in task.md's %s section.", reopenedBy, round.Round, FeedbackHeading)),
			NormalizeTaskState(id, dir, "reopened — a person's feedback", "address the newest feedback in task.md",
				"a person reopened this task with feedback", "—"))
	}
}
