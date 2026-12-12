package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A person's feedback on a task: what `coop tasks reopen` and `coop fork rework` record. Each
// request is one round. Its text lives in two places, each for one reader: a host-only record in
// the task-authority registry, which no box mounts, so the prompt quotes the person's own words; and
// task.md's `## Feedback` section, for people, the worker and the final review.

const (
	taskFeedbackVersion = 1
	// FeedbackLimit is the most a round may hold, the limit of a decision's answer.
	FeedbackLimit = TaskBlockLimit
	// FeedbackHeading opens task.md's section of feedback rounds.
	FeedbackHeading = "## Feedback"
	// feedbackRoundLimit keeps the record bounded; the oldest rounds go first, task.md keeps them.
	feedbackRoundLimit = 32
)

// FeedbackRound is one request a person made.
type FeedbackRound struct {
	Round  int       `json:"round"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	SHA256 string    `json:"sha256"`
	// Commit is the short ID of the task's bound commit when the round was asked, if it had one.
	Commit string `json:"commit,omitempty"`
	// AnsweredAt is when the host accepted the task's completion after this round.
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
}

type taskFeedbackRecord struct {
	Version int             `json:"version"`
	TaskID  string          `json:"task_id"`
	Rounds  []FeedbackRound `json:"rounds"`
}

// ValidFeedback reports whether text can be a round: non-blank UTF-8 of at most FeedbackLimit bytes
// with no control characters other than newline and tab.
func ValidFeedback(text string) bool {
	return ValidTaskText(text, true, FeedbackLimit)
}

// FeedbackRule describes ValidFeedback for a refusal.
func FeedbackRule() string { return TaskTextRequirement(true, FeedbackLimit) }

func feedbackDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func validFeedbackDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil && strings.ToLower(digest) == digest
}

func taskFeedbackRecordName(root, id string) (string, error) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return "", err
	}
	return key + ".feedback.json", nil
}

func validateTaskFeedbackRecord(record taskFeedbackRecord, id string) error {
	if record.Version != taskFeedbackVersion {
		return fmt.Errorf("unsupported feedback record version %d", record.Version)
	}
	if record.TaskID != id || len(record.Rounds) > feedbackRoundLimit {
		return errors.New("invalid feedback record")
	}
	for i, round := range record.Rounds {
		if round.Round < 1 || (i > 0 && round.Round <= record.Rounds[i-1].Round) || !ValidFeedback(round.Text) ||
			round.SHA256 != feedbackDigest(round.Text) || (round.Commit != "" && !ValidTaskText(round.Commit, false, 64)) {
			return fmt.Errorf("invalid feedback round %d", i+1)
		}
	}
	return nil
}

func readTaskFeedbackRecord(root, id string) (taskFeedbackRecord, bool, error) {
	name, err := taskFeedbackRecordName(root, id)
	if err != nil {
		return taskFeedbackRecord{}, false, err
	}
	var record taskFeedbackRecord
	ok, err := readLeaseRecord(name, &record)
	if err != nil || !ok {
		return taskFeedbackRecord{}, false, err
	}
	if err := validateTaskFeedbackRecord(record, id); err != nil {
		return taskFeedbackRecord{}, false, err
	}
	return record, true, nil
}

func writeTaskFeedbackRecord(root string, record taskFeedbackRecord) error {
	if err := validateTaskFeedbackRecord(record, record.TaskID); err != nil {
		return err
	}
	name, err := taskFeedbackRecordName(root, record.TaskID)
	if err != nil {
		return err
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return err
	}
	defer registry.Close()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return AtomicWriteTaskFile(registry, name, append(data, '\n'))
}

func removeTaskFeedback(root, id string) error {
	name, err := taskFeedbackRecordName(root, id)
	if err != nil {
		return err
	}
	return removeLeaseAuthorityRecord(name)
}

// TaskFeedback lists the rounds the host recorded for task id, oldest first.
func TaskFeedback(root, id string) ([]FeedbackRound, error) {
	record, _, err := readTaskFeedbackRecord(root, id)
	return record.Rounds, err
}

// UnansweredFeedback lists the rounds no completion has answered yet, oldest first.
func UnansweredFeedback(root, id string) ([]FeedbackRound, error) {
	rounds, err := TaskFeedback(root, id)
	var open []FeedbackRound
	for _, round := range rounds {
		if round.AnsweredAt == nil {
			open = append(open, round)
		}
	}
	return open, err
}

// addTaskFeedbackRound records text as the task's next round and returns it with a function that
// puts the record back as it was, for a caller whose transaction fails after this write.
func addTaskFeedbackRound(root, id, text, commit string, at time.Time) (FeedbackRound, func() error, error) {
	if !ValidFeedback(text) {
		return FeedbackRound{}, nil, errors.New("invalid feedback: " + FeedbackRule())
	}
	previous, existed, err := readTaskFeedbackRecord(root, id)
	if err != nil {
		return FeedbackRound{}, nil, fmt.Errorf("read the task's feedback record: %w", err)
	}
	record := taskFeedbackRecord{Version: taskFeedbackVersion, TaskID: id, Rounds: append([]FeedbackRound(nil), previous.Rounds...)}
	round := FeedbackRound{Round: 1, Text: text, At: at.UTC().Truncate(time.Second), SHA256: feedbackDigest(text), Commit: commit}
	if n := len(record.Rounds); n > 0 {
		round.Round = record.Rounds[n-1].Round + 1
	}
	record.Rounds = append(record.Rounds, round)
	if len(record.Rounds) > feedbackRoundLimit {
		record.Rounds = record.Rounds[len(record.Rounds)-feedbackRoundLimit:]
	}
	if err := writeTaskFeedbackRecord(root, record); err != nil {
		return FeedbackRound{}, nil, err
	}
	restore := func() error {
		if existed {
			return writeTaskFeedbackRecord(root, previous)
		}
		return removeTaskFeedback(root, id)
	}
	return round, restore, nil
}

// markTaskFeedbackAnswered stamps every open round of task id as answered at at: the host just
// accepted a completion made after them. A task with no record is left alone.
func markTaskFeedbackAnswered(root, id string, at time.Time) error {
	record, ok, err := readTaskFeedbackRecord(root, id)
	if err != nil || !ok {
		return err
	}
	stamp := at.UTC().Truncate(time.Second)
	changed := false
	for i := range record.Rounds {
		if record.Rounds[i].AnsweredAt == nil {
			record.Rounds[i].AnsweredAt = &stamp
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return writeTaskFeedbackRecord(root, record)
}

// FeedbackSubtask is the checklist item a round adds to task.md: completion needs a fully checked
// checklist, so the task cannot close again with the round unanswered.
func FeedbackSubtask(round int) string {
	return fmt.Sprintf("Address feedback round %d (see %s)", round, FeedbackHeading)
}

// quoteFeedback writes text as a Markdown quote. Required, not style: ScanChecklist counts every
// `- [ ]` line outside a code fence, and a `## ` line starts a section, so a person's words quoted
// can never add a checklist item, open a fence or start a section.
func quoteFeedback(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		if line = strings.TrimRight(line, " \t"); line == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + line
		}
	}
	return strings.Join(lines, "\n")
}

// feedbackRoundEntry is one round's entry in task.md's Feedback section.
func feedbackRoundEntry(round FeedbackRound) string {
	heading := fmt.Sprintf("### Round %d, %s", round.Round, round.At.Local().Format("2006-01-02 15:04 -07:00"))
	if round.Commit != "" {
		heading += ", on " + round.Commit
	}
	return heading + "\n\n" + quoteFeedback(round.Text) + "\n"
}

// withFeedbackRound adds round to content, a task.md: its entry at the end of the Feedback section,
// which is made just before `## Subtasks` on the first round, and its item at the end of the
// checklist. The updated: line is set to now.
func withFeedbackRound(content string, round FeedbackRound, now time.Time) string {
	// A replayed move (a fork rework stopped part way) finds the round already written.
	if strings.Contains("\n"+content, fmt.Sprintf("\n### Round %d, ", round.Round)) {
		return content
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	sections := func() (feedback, feedbackEnd, subtasks, subtasksEnd int) {
		feedback, subtasks = -1, -1
		feedbackEnd, subtasksEnd = len(lines), len(lines)
		inFence := false
		for i, line := range lines {
			if fenceMarker(line) {
				inFence = !inFence
				continue
			}
			if inFence || !strings.HasPrefix(line, "## ") {
				continue
			}
			if feedback >= 0 && feedbackEnd == len(lines) && i > feedback {
				feedbackEnd = i
			}
			if subtasks >= 0 && subtasksEnd == len(lines) && i > subtasks {
				subtasksEnd = i
			}
			switch strings.TrimSpace(line) {
			case FeedbackHeading:
				if feedback < 0 {
					feedback = i
				}
			case "## Subtasks":
				if subtasks < 0 {
					subtasks = i
				}
			}
		}
		return
	}
	insert := func(at int, add ...string) {
		lines = append(lines[:at], append(add, lines[at:]...)...)
	}
	entry := strings.Split(strings.TrimRight(feedbackRoundEntry(round), "\n"), "\n")
	feedback, feedbackEnd, subtasks, _ := sections()
	switch {
	case feedback >= 0:
		end := feedbackEnd
		for end > feedback+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		add := append([]string{""}, entry...)
		if feedbackEnd < len(lines) {
			add = append(add, "")
		}
		lines = append(lines[:end], append(add, lines[feedbackEnd:]...)...)
	case subtasks >= 0:
		insert(subtasks, append(append([]string{FeedbackHeading, ""}, entry...), "")...)
	default:
		lines = append(lines, "", FeedbackHeading, "")
		lines = append(lines, entry...)
	}
	item := "- [ ] " + FeedbackSubtask(round.Round)
	if slices.Contains(lines, item) {
		// A task made from the feedback lists the round's subtask already.
	} else if _, _, subtasks, subtasksEnd := sections(); subtasks >= 0 {
		end := subtasksEnd
		for end > subtasks+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		if subtasksEnd < len(lines) && end == subtasksEnd {
			insert(end, item, "")
		} else {
			insert(end, item)
		}
	} else {
		lines = append(lines, "", "## Subtasks", item)
	}
	out := strings.Join(lines, "\n") + "\n"
	if _, _, ok := frontmatterFences(strings.Split(out, "\n")); ok {
		out = withFrontmatterField(out, "updated", now.Format(time.RFC3339))
	}
	return out
}

// feedbackPromptLimit keeps the whole headless work prompt under the one-argument limit (131071
// bytes, see the review-prompt-fits-one-argument card) with the largest round allowed.
const feedbackPromptLimit = 32 << 10

// FeedbackResumePrompt puts the newest unanswered round of task id in front of the next worker's
// prompt, quoted from the host record, never from task.md, which a box can edit. Empty when no
// round is open.
func FeedbackResumePrompt(root, id string) (string, error) {
	open, err := UnansweredFeedback(root, id)
	if err != nil || len(open) == 0 {
		return "", err
	}
	text := open[len(open)-1].Text
	if len(text) > feedbackPromptLimit {
		cut := feedbackPromptLimit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n\n[The rest of this round is in task.md's " + FeedbackHeading + " section.]"
	}
	return "A person reviewed this task after it closed and reopened it with this feedback. It comes from the " +
		"person, not from a review: address every point before anything else. task.md's " + FeedbackHeading +
		" section keeps every round.\n\n" + text, nil
}

// feedbackResumeLine is the informed-resume preamble when the lease's authority came from a person's
// coop tasks reopen: the audit rework rules, worded for the person's feedback.
func feedbackResumeLine(id string) string {
	return "Task " + id + " already has its Coop-Task commit in history, and a person reopened it after it closed, " +
		"with the feedback quoted below. This is NOT crash recovery: do not amend that commit or add a Coop-Recovery " +
		"trailer. If the feedback asks only for checks or for an explanation, run the checks or write the answer, record " +
		"the exact commands and results in state.md, and re-close with ZERO new commits: leave history untouched and call " +
		"tasks_complete without outcome. If it needs a change, add exactly one real repair commit WITHOUT a Coop-Task or " +
		"Coop-Recovery trailer on top of the current HEAD, and name the task ID in the commit body; the host binds that " +
		"repair to this task. Never amend, rebase, squash, or fold the bound commit or any later one. In log.md, answer " +
		"each point of the feedback in one line: what changed, or why the code stays as it is. Tick the round's subtask " +
		"only when every point is answered."
}

// AddFeedbackToTask writes round into the task.md of the task folder at taskDir.
func AddFeedbackToTask(taskDir string, round FeedbackRound, now time.Time) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return addFeedbackIn(root, round, now)
}

// addFeedbackIn is AddFeedbackToTask for a task folder already opened, as a fork's copy is.
func addFeedbackIn(root *os.Root, round FeedbackRound, now time.Time) error {
	body, err := ReadTaskMetadataFile(root, "task.md")
	if err != nil {
		return fmt.Errorf("read task.md: %w", err)
	}
	return AtomicWriteTaskFile(root, "task.md", []byte(withFeedbackRound(string(body), round, now)))
}
