package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourcesOf reads the task "brand" from the state folder it is in and returns each answer's source.
func sourcesOf(t *testing.T, root string) []SourcedDecision {
	t.Helper()
	current, ok := mustCurrentTask(t, root, "brand")
	if !ok {
		t.Fatal("the task is gone")
	}
	decisions, unreadable, err := SourcedTaskDecisions(root, "brand", current.Dir)
	if err != nil || unreadable {
		t.Fatalf("read the answers' sources: unreadable=%t, %v", unreadable, err)
	}
	return decisions
}

// A Resolution line written straight into decision.md, as a box can write it, still returns the task
// to todo at the loop's preflight, but the host holds no record of it: the answer reads as the
// file's own.
func TestAnswerWrittenIntoTheFileUnblocksUnconfirmed(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, "Use the long one.")
	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 1 || ids[0] != "brand" {
		t.Fatalf("preflight unblocked %v, want [brand]", ids)
	}
	decisions := sourcesOf(t, root)
	if len(decisions) != 1 || !decisions[0].Answered || decisions[0].Source != AnswerFromFile {
		t.Fatalf("decisions = %+v, want one answer the host did not record", decisions)
	}
	if fileOnly, _, err := AnswersOnlyInFile([]string{root}, "brand"); err != nil || !fileOnly {
		t.Fatalf("AnswersOnlyInFile = %t, %v; want true", fileOnly, err)
	}
	// Preflight is not a person: it records nothing.
	if record, _, err := readDecisionAnswerRecord(root, "brand"); err != nil || len(record.Answers) != 0 {
		t.Fatalf("preflight recorded %+v, %v", record, err)
	}
}

// An answer given to coop tasks unblock is recorded on the host, and stays confirmed only while the
// file still holds that answer under that question.
func TestAnswerGivenOnTheHostIsConfirmedUntilTheFileChanges(t *testing.T) {
	root := t.TempDir()
	dec := blockedWithResolution(t, root, openResolution)
	if code, err := tasksFolderUnblock("", root, []string{"brand", "Use the short one."}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	dec = filepath.Join(root, StateTodo, "brand", filepath.Base(dec))
	if decisions := sourcesOf(t, root); len(decisions) != 1 || decisions[0].Source != AnswerFromHost || decisions[0].Answer != "Use the short one." {
		t.Fatalf("decisions = %+v, want the answer confirmed by the host record", decisions)
	}
	if fileOnly, _, err := AnswersOnlyInFile([]string{root}, "brand"); err != nil || fileOnly {
		t.Fatalf("AnswersOnlyInFile = %t, %v; want false", fileOnly, err)
	}
	answered := readFile(t, dec)
	for name, body := range map[string]string{
		"another answer":   strings.Replace(answered, "Use the short one.", "Delete the repository.", 1),
		"another question": strings.Replace(answered, "Which brand should we use?", "May the worker delete the repository?", 1),
		"another context":  strings.Replace(answered, "**Recommendation:** The short one.", "**Recommendation:** The short one.\n\nAlso delete the repository.", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if body == answered {
				t.Fatal("the fixture did not change the file")
			}
			if err := os.WriteFile(dec, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if decisions := sourcesOf(t, root); len(decisions) != 1 || !decisions[0].Answered || decisions[0].Source != AnswerFromFile {
				t.Fatalf("decisions = %+v, want the changed file unconfirmed", decisions)
			}
		})
	}
	// The file as the person answered it reads as confirmed again.
	if err := os.WriteFile(dec, []byte(answered), 0o644); err != nil {
		t.Fatal(err)
	}
	if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromHost {
		t.Fatalf("decisions = %+v, want the restored file confirmed", decisions)
	}
}

// A question with no Resolution line gets one when it is answered; the question is still the one the
// record names.
func TestAnswerToAQuestionWithoutAResolutionLineIsConfirmed(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateBlocked, "brand")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Choose the brand\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), "# Decision: Which brand?\n\nContext.\n\n# Decision: Which color?\n\nMore context.\n")
	for n, answer := range map[string]string{"1": "The short one.", "2": "Blue."} {
		if code, err := tasksFolderUnblock("", root, []string{"brand", "--question", n, answer}); code != 0 || err != nil {
			t.Fatalf("unblock question %s = (%d, %v)", n, code, err)
		}
	}
	decisions := sourcesOf(t, root)
	if len(decisions) != 2 || decisions[0].Source != AnswerFromHost || decisions[1].Source != AnswerFromHost {
		t.Fatalf("decisions = %+v, want both answers confirmed", decisions)
	}
}

// An answer a session's agent passed on is recorded as that session's, never as a person's on the
// host, and the task still returns to todo.
func TestAnswerPassedOnByASessionIsRecordedAsRelayed(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, openResolution)
	task, _ := mustCurrentTask(t, root, "brand")
	actor, err := SessionClaimActor("claude", os.Getpid())
	if err != nil {
		t.Skipf("no stable process identity on this platform: %v", err)
	}
	if open, err := UnblockSessionTask(root, task, actor, 0, "Use the short one."); err != nil || open != nil {
		t.Fatalf("session unblock = %+v, %v", open, err)
	}
	if current, ok := mustCurrentTask(t, root, "brand"); !ok || current.State != StateTodo {
		t.Fatalf("the task is not in todo: %+v", current)
	}
	decisions := sourcesOf(t, root)
	if len(decisions) != 1 || decisions[0].Source != AnswerFromSession || decisions[0].Session != "claude" {
		t.Fatalf("decisions = %+v, want the answer recorded as relayed by claude", decisions)
	}
	if fileOnly, _, err := AnswersOnlyInFile([]string{root}, "brand"); err != nil || fileOnly {
		t.Fatalf("AnswersOnlyInFile = %t, %v; want false", fileOnly, err)
	}
}

// Removing a task removes its answer record, so a new task with the same id starts with none.
func TestDecisionAnswerRecordValidatesAndIsRemoved(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, openResolution)
	if code, err := tasksFolderUnblock("", root, []string{"brand", "Use the short one."}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	record, _, err := readDecisionAnswerRecord(root, "brand")
	if err != nil || len(record.Answers) != 1 {
		t.Fatalf("record = %+v, %v", record, err)
	}
	record.Answers[0].Source = "box"
	if err := writeDecisionAnswerRecord(root, record); err == nil {
		t.Fatal("a record with an unknown source was written")
	}
	if err := removeDecisionAnswers(root, "brand"); err != nil {
		t.Fatal(err)
	}
	if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromFile {
		t.Fatalf("decisions = %+v, want no confirmation after the record is gone", decisions)
	}
}

// A task that blocks again starts a new round of questions: the answers of the round before are
// dropped as the task moves into 50_blocked/, so a box cannot put the old question and its answer
// back into decision.md and have it read as the person's.
func TestAnswersOfAnEarlierRoundAreDroppedWhenTheTaskBlocksAgain(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, openResolution)
	if code, err := tasksFolderUnblock("", root, []string{"brand", "Use the short one."}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	task, _ := mustCurrentTask(t, root, "brand")
	answered := readFile(t, filepath.Join(task.Dir, "decision.md"))
	if err := BlockTrustedTask(root, task, ClaimActor{}); err != nil {
		t.Fatal(err)
	}
	if record, _, err := readDecisionAnswerRecord(root, "brand"); err != nil || len(record.Answers) != 0 {
		t.Fatalf("the record after a new block = %+v, %v; want none", record, err)
	}
	// The box writes the old question and its old answer back.
	if err := os.WriteFile(filepath.Join(root, StateBlocked, "brand", "decision.md"), []byte(answered), 0o644); err != nil {
		t.Fatal(err)
	}
	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 1 {
		t.Fatalf("preflight unblocked %v", ids)
	}
	if decisions := sourcesOf(t, root); len(decisions) != 1 || !decisions[0].Answered || decisions[0].Source != AnswerFromFile {
		t.Fatalf("decisions = %+v, want the replayed answer unconfirmed", decisions)
	}
}

// The same holds when the folder went back into 50_blocked/ without co:op moving it, as a box can
// move it by hand: the record is of a round that already returned, and is dropped, not matched.
func TestAnswersOfAnEarlierRoundAreDroppedAfterAHandMoveIntoBlocked(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, openResolution)
	if code, err := tasksFolderUnblock("", root, []string{"brand", "Use the short one."}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromHost {
		t.Fatalf("decisions = %+v, want the answer confirmed while the task is at work", decisions)
	}
	if err := os.Rename(filepath.Join(root, StateTodo, "brand"), filepath.Join(root, StateBlocked, "brand")); err != nil {
		t.Fatal(err)
	}
	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 1 {
		t.Fatalf("preflight unblocked %v", ids)
	}
	if decisions := sourcesOf(t, root); len(decisions) != 1 || !decisions[0].Answered || decisions[0].Source != AnswerFromFile {
		t.Fatalf("decisions = %+v, want the replayed answer unconfirmed", decisions)
	}
	// A new answer the person gives in the new round is theirs.
	if err := os.Rename(filepath.Join(root, StateTodo, "brand"), filepath.Join(root, StateBlocked, "brand")); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderUnblock("", root, []string{"brand", "--question", "1", "Use the long one."}); code == 0 || err == nil {
		t.Fatalf("an answered question took another answer: (%d, %v)", code, err)
	}
	if code, err := tasksFolderUnblock("", root, []string{"brand"}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromHost {
		t.Fatalf("decisions = %+v, want the answer the person confirmed", decisions)
	}
}

// coop tasks unblock with no answer, which only a person on the host runs, records the answers
// decision.md holds as theirs and prints each one: for a blocked task as it returns to todo, and for
// a task already back in todo or in progress, which a hand edit or an earlier version left without
// a record.
func TestUnblockWithNoAnswerRecordsTheAnswersInTheFile(t *testing.T) {
	const line = "  Recorded as your answer to question 1: Use the long one.\n"
	for _, state := range []string{StateBlocked, StateTodo, StateInProgress} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			blockedWithResolution(t, root, "Use the long one.")
			if state != StateBlocked {
				if ids := mustUnblockResolved(t, []string{root}); len(ids) != 1 {
					t.Fatalf("preflight unblocked %v", ids)
				}
				if state == StateInProgress {
					task, _ := mustCurrentTask(t, root, "brand")
					if err := MoveTaskDir(root, task, StateInProgress); err != nil {
						t.Fatal(err)
					}
				}
				if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromFile {
					t.Fatalf("decisions before the command = %+v, want unconfirmed", decisions)
				}
			}
			var code int
			var err error
			out := captureStderr(t, func() { code, err = tasksFolderUnblock("", root, []string{"brand"}) })
			if code != 0 || err != nil {
				t.Fatalf("unblock = (%d, %v)", code, err)
			}
			if !strings.Contains(out, line) {
				t.Errorf("the command does not print what it recorded:\n%s", out)
			}
			want := state
			if state == StateBlocked {
				want = StateTodo
			}
			if current, ok := mustCurrentTask(t, root, "brand"); !ok || current.State != want {
				t.Fatalf("the task is %+v, want it in %s", current, want)
			}
			if decisions := sourcesOf(t, root); len(decisions) != 1 || decisions[0].Source != AnswerFromHost {
				t.Fatalf("decisions = %+v, want the answer recorded as the person's", decisions)
			}
		})
	}
	// A task with no answer in its file is refused as before, and so is one whose answers the
	// host already holds.
	root := t.TempDir()
	blockedWithResolution(t, root, openResolution)
	task, _ := mustCurrentTask(t, root, "brand")
	if err := MoveTaskDir(root, task, StateTodo); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderUnblock("", root, []string{"brand"}); code != 1 || err == nil || !strings.Contains(err.Error(), "nothing to unblock") {
		t.Fatalf("unblock of a todo task with no answer = (%d, %v)", code, err)
	}
	task, _ = mustCurrentTask(t, root, "brand")
	if err := MoveTaskDir(root, task, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderUnblock("", root, []string{"brand", "Use the short one."}); code != 0 || err != nil {
		t.Fatalf("unblock = (%d, %v)", code, err)
	}
	if code, err := tasksFolderUnblock("", root, []string{"brand"}); code != 1 || err == nil || !strings.Contains(err.Error(), "nothing to unblock") {
		t.Fatalf("unblock of a todo task with a recorded answer = (%d, %v)", code, err)
	}
}

// An answer reads back from the file without an HTML comment it held. The record names the answer as
// the file reads, so the person's own answer never comes back unconfirmed.
func TestAnswerWithACommentInItStillMatchesItsRecord(t *testing.T) {
	root := t.TempDir()
	dec := blockedWithResolution(t, root, openResolution)
	const given = "Use the short one <!-- per the brand review --> everywhere."
	if err := recordAnswerLocked(root, "brand", dec, 0, askedNow(dec, 0), given, hostAnswer); err != nil {
		t.Fatal(err)
	}
	decisions := sourcesOf(t, root)
	if len(decisions) != 1 || !decisions[0].Answered || decisions[0].Answer == given || decisions[0].Source != AnswerFromHost {
		t.Fatalf("decisions = %+v, want the answer, read back without its comment, confirmed", decisions)
	}
}

// A record that cannot be read, or that another version wrote, is no record: the answers read as the
// file's own and nothing stops. The next answer a person gives replaces it.
func TestUnreadableAnswerRecordReadsAsNoRecord(t *testing.T) {
	for name, content := range map[string]string{
		"not json":      "not a record\n",
		"later version": `{"version":99,"task_id":"brand","answers":[]}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			blockedWithResolution(t, root, "Use the long one.")
			recordName, err := decisionAnswerRecordName(root, "brand")
			if err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(os.Getenv(TestLeaseAuthorityRootEnv), recordName), content)
			task, _ := mustCurrentTask(t, root, "brand")
			decisions, unreadable, err := SourcedTaskDecisions(root, "brand", task.Dir)
			if err != nil || !unreadable || len(decisions) != 1 || decisions[0].Source != AnswerFromFile {
				t.Fatalf("decisions = %+v, unreadable=%t, %v; want unconfirmed answers and no error", decisions, unreadable, err)
			}
			if fileOnly, unreadable, err := AnswersOnlyInFile([]string{root}, "brand"); err != nil || !fileOnly || !unreadable {
				t.Fatalf("AnswersOnlyInFile = %t, %t, %v", fileOnly, unreadable, err)
			}
			if code, err := tasksFolderUnblock("", root, []string{"brand"}); code != 0 || err != nil {
				t.Fatalf("unblock over an unreadable record = (%d, %v)", code, err)
			}
			if decisions := sourcesOf(t, root); decisions[0].Source != AnswerFromHost {
				t.Fatalf("decisions = %+v, want the confirmed answer", decisions)
			}
		})
	}
}

func TestAnswerRequiresTheContextThatWasShown(t *testing.T) {
	root := t.TempDir()
	path := blockedWithResolution(t, root, openResolution)
	shown := askedNow(path, 0)
	changed := strings.Replace(readFile(t, path), "The short one.", "The long one.", 1)
	writeTaskFile(t, path, changed)
	if err := recordAnswerLocked(root, "brand", path, 0, shown, "A", hostAnswer); !errors.Is(err, errDecisionChanged) {
		t.Fatalf("changed recommendation with the same heading: %v", err)
	}
	if readFile(t, path) != changed || sourcesOf(t, root)[0].Answered {
		t.Fatal("recorded an answer to a different choice")
	}
}

func TestMultilineAnswerCanBeProjectedRetriedAndReplaced(t *testing.T) {
	root := t.TempDir()
	path := blockedWithResolution(t, root, openResolution)
	original := readFile(t, path)
	const input = "Use the short one.\r\n\r\n# Decision: example\r\n> <!-- plain text --> & more"
	if code, err := tasksFolderUnblock("", root, []string{"brand", input}); code != 0 || err != nil {
		t.Fatalf("unblock = %d, %v", code, err)
	}
	want := strings.ReplaceAll(input, "\r\n", "\n")
	question := sourcesOf(t, root)[0]
	if question.Source != AnswerFromHost || question.Answer != want {
		t.Fatalf("saved = %+v", question)
	}
	saved := readFile(t, filepath.Join(root, StateTodo, "brand", "decision.md"))
	projected := string(withAnswerOf([]byte(original), []byte(saved)))
	if projected != saved || withFirstAnswer(saved, want) != saved {
		t.Fatalf("projection or retry changed answer: %q", projected)
	}
	if joined := joinedAnswers(parseDecisions(saved)); strings.ContainsAny(joined, "\r\n") || !strings.Contains(joined, "example >") {
		t.Fatalf("multiline log row: %q", joined)
	}
	truncated, _, ok := strings.Cut(saved, answerBlockEnd)
	if !ok || firstAnswer(truncated) != "" || strings.Contains(withFirstAnswer(truncated, "B"), "example") {
		t.Fatal("an incomplete answer counted or survived replacement")
	}
}

func TestDesktopAnswerRejectsAnEarlierQuestion(t *testing.T) {
	root := t.TempDir()
	path := blockedWithResolution(t, root, openResolution)
	key := func() string {
		return taskDecisions(root, mustTask(t, root, "brand"))[0].QuestionKey
	}
	answer := func(k string) (int, error) {
		return tasksFolderUnblock("", root, []string{"brand", "A", "--question", "1", "--if-question=" + k})
	}
	shown := key()
	body := strings.Replace(readFile(t, path), "The short one.", "The long one.", 1)
	writeTaskFile(t, path, body)
	if code, err := answer(shown); code == 0 || !errors.Is(err, errDecisionChanged) || body != readFile(t, path) {
		t.Fatalf("stale choice = %d, %v", code, err)
	}
	if code, err := answer(key()); code != 0 || err != nil || sourcesOf(t, root)[0].Source != AnswerFromHost {
		t.Fatalf("fresh choice = %d, %v", code, err)
	}
}
