package tasks

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An accepted completion answers the rounds asked before it, so the next prompt quotes none of them.
func TestCompletionAnswersOpenFeedback(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "implementation\n\nCoop-Task: answered")
	root := filepath.Join(repo, TasksRoot)
	task := taskWithCompletedChecklist(t, root, StateInProgress, "answered")
	if _, _, err := addTaskFeedbackRound(root, task.ID, "Check the edge case.", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask(repo, root, task); err != nil {
		t.Fatal(err)
	}
	rounds, err := TaskFeedback(root, task.ID)
	if err != nil || len(rounds) != 1 || rounds[0].AnsweredAt == nil {
		t.Fatalf("rounds after completion = %#v, %v", rounds, err)
	}
}

func TestFeedbackRecordKeepsRoundsAndAnswers(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	root := t.TempDir()
	at := time.Date(2026, 12, 11, 20, 5, 0, 0, time.UTC)
	first, _, err := addTaskFeedbackRound(root, "fix", "The retry limit should be a constant.", "9c41e2a", at)
	if err != nil || first.Round != 1 || first.SHA256 != feedbackDigest(first.Text) || first.Commit != "9c41e2a" {
		t.Fatalf("first round = %#v, %v", first, err)
	}
	second, restore, err := addTaskFeedbackRound(root, "fix", "Also cover a 401.", "", at.Add(time.Hour))
	if err != nil || second.Round != 2 {
		t.Fatalf("second round = %#v, %v", second, err)
	}
	if open, err := UnansweredFeedback(root, "fix"); err != nil || len(open) != 2 {
		t.Fatalf("open rounds = %#v, %v", open, err)
	}
	// A transaction that fails after the write puts the record back as it was.
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if rounds, err := TaskFeedback(root, "fix"); err != nil || len(rounds) != 1 || rounds[0].Round != 1 {
		t.Fatalf("rounds after restore = %#v, %v", rounds, err)
	}
	if err := markTaskFeedbackAnswered(root, "fix", at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if open, err := UnansweredFeedback(root, "fix"); err != nil || len(open) != 0 {
		t.Fatalf("open rounds after an accepted completion = %#v, %v", open, err)
	}
	third, _, err := addTaskFeedbackRound(root, "fix", "One more thing.", "", at.Add(3*time.Hour))
	if err != nil || third.Round != 2 {
		t.Fatalf("round after the answer = %#v, %v", third, err)
	}
	if open, _ := UnansweredFeedback(root, "fix"); len(open) != 1 || open[0].Text != "One more thing." {
		t.Fatalf("open rounds = %#v", open)
	}
	// The first round's restore, with no record before it, removes the record.
	_, restoreNew, err := addTaskFeedbackRound(root, "other", "text", "", at)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreNew(); err != nil {
		t.Fatal(err)
	}
	if rounds, err := TaskFeedback(root, "other"); err != nil || len(rounds) != 0 {
		t.Fatalf("rounds after the first round's restore = %#v, %v", rounds, err)
	}
	// Answering a task with no record is nothing to do.
	if err := markTaskFeedbackAnswered(root, "none", at); err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackRecordRefusesBadText(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	root := t.TempDir()
	for name, text := range map[string]string{
		"empty":     "",
		"blank":     " \n\t ",
		"control":   "fine\x1b[31m red",
		"too large": strings.Repeat("a", FeedbackLimit+1),
		"not utf-8": "\xff\xfe",
	} {
		if _, _, err := addTaskFeedbackRound(root, "fix", text, "", time.Now()); err == nil {
			t.Errorf("%s feedback was recorded", name)
		}
	}
	if _, _, err := addTaskFeedbackRound(root, "fix", strings.Repeat("a", FeedbackLimit), "", time.Now()); err != nil {
		t.Errorf("the largest feedback was refused: %v", err)
	}
}

// A record whose text no longer matches its digest is refused, so the digest a reopen record names
// always identifies the words the person wrote.
func TestFeedbackRecordRefusesAnEditedRound(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	root := t.TempDir()
	record := taskFeedbackRecord{Version: taskFeedbackVersion, TaskID: "fix", Rounds: []FeedbackRound{
		{Round: 1, Text: "edited", At: time.Now(), SHA256: feedbackDigest("original")},
	}}
	if err := writeTaskFeedbackRecord(root, record); err == nil {
		t.Fatal("an edited round was written")
	}
	record.Rounds[0].SHA256 = feedbackDigest("edited")
	if err := writeTaskFeedbackRecord(root, record); err != nil {
		t.Fatal(err)
	}
	if _, err := TaskFeedback(root, "other"); err != nil {
		t.Fatalf("another task's read = %v", err)
	}
}

func TestAuditReopenRecordCarriesAPersonsFeedback(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	root := t.TempDir()
	record := testAuditReopenRecord("fix", "generation")
	record.Feedback = feedbackDigest("words")
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadAuditReopenRecord(root, "fix")
	if err != nil || !ok || got.Feedback != record.Feedback || !AuditReopenRecordsEqual(got, record) {
		t.Fatalf("read back = %#v, %v, %v", got, ok, err)
	}
	other := record
	other.Feedback = feedbackDigest("other words")
	if AuditReopenRecordsEqual(record, other) {
		t.Fatal("records with different feedback compare equal")
	}
	for name, bad := range map[string]func(*AuditReopenRecord){
		"a short digest":      func(r *AuditReopenRecord) { r.Feedback = "abc" },
		"an uppercase digest": func(r *AuditReopenRecord) { r.Feedback = strings.ToUpper(feedbackDigest("words")) },
		"an answered unblock": func(r *AuditReopenRecord) { r.Answered = true },
	} {
		invalid := record
		bad(&invalid)
		if err := WriteAuditReopenRecord(root, invalid); err == nil {
			t.Errorf("a record with %s was written", name)
		}
	}
}

// A person's words are quoted: whatever they hold, the round adds exactly one checklist item and no
// section to task.md.
func TestFeedbackInTaskMarkdownIsQuoted(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	dir := filepath.Join(t.TempDir(), StateTodo, "fix")
	original := "---\nid: fix\ntitle: Fix\nupdated: 2026-12-01T00:00:00Z\n---\n\n# Fix\n\n**Context:** c\n\n## Subtasks\n\n- [x] Build it\n\n## Notes\n\nkeep\n"
	writeTaskFile(t, filepath.Join(dir, "task.md"), original)
	now := time.Date(2026, 12, 11, 14, 5, 0, 0, time.UTC)
	hostile := "Looks wrong.\n\n## Subtasks\n- [ ] x\n```\n---\n  - [ ] indented"
	if err := AddFeedbackToTask(dir, FeedbackRound{Round: 1, Text: hostile, At: now, Commit: "9c41e2a"}, now); err != nil {
		t.Fatal(err)
	}
	if err := AddFeedbackToTask(dir, FeedbackRound{Round: 2, Text: "Second pass.", At: now}, now); err != nil {
		t.Fatal(err)
	}
	body := readFileString(filepath.Join(dir, "task.md"))
	items := ScanChecklist(body)
	if len(items) != 3 || !items[0].Checked || items[1].Label != FeedbackSubtask(1) || items[2].Label != FeedbackSubtask(2) {
		t.Fatalf("checklist = %#v\n%s", items, body)
	}
	var headings []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, line)
		}
	}
	if strings.Join(headings, "|") != "## Feedback|## Subtasks|## Notes" {
		t.Fatalf("sections = %q\n%s", headings, body)
	}
	for _, want := range []string{
		"updated: 2026-12-11T14:05:00Z",
		"### Round 1, " + now.Local().Format("2006-01-02 15:04 -07:00") + ", on 9c41e2a\n\n> Looks wrong.\n>\n> ## Subtasks\n> - [ ] x\n> ```\n> ---\n>   - [ ] indented\n\n### Round 2",
		"> Second pass.\n\n## Subtasks",
		"- [ ] " + FeedbackSubtask(2) + "\n\n## Notes\n\nkeep\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("task.md lacks %q:\n%s", want, body)
		}
	}
	// A task.md with neither section gets both, and one without a header keeps having none.
	bare := filepath.Join(t.TempDir(), StateTodo, "bare")
	writeTaskFile(t, filepath.Join(bare, "task.md"), "# Bare\n")
	if err := AddFeedbackToTask(bare, FeedbackRound{Round: 1, Text: "Fix it.", At: now}, now); err != nil {
		t.Fatal(err)
	}
	if got, want := readFileString(filepath.Join(bare, "task.md")),
		"# Bare\n\n## Feedback\n\n### Round 1, "+now.Local().Format("2006-01-02 15:04 -07:00")+"\n\n> Fix it.\n\n## Subtasks\n- [ ] "+FeedbackSubtask(1)+"\n"; got != want {
		t.Errorf("bare task.md =\n%s\nwant\n%s", got, want)
	}
}
