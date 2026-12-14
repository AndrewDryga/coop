package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/ui"
)

// What has been, or could be, left on the Resolution line in place of an answer. The first three are
// real: the first two made the owner take an open question for finished on 2026-11-03.
var pendingNotes = []string{
	"pending user answer to the existing asynchronous question.",
	"pending owner direction.",
	"Pending the user's answer. The current optimization is committed and tested; no idle helper is running.",
	"pending owner direction",
	"awaiting the owner",
	"TBD",
	"tbd by the owner",
	"TBC",
	"Pending",
	"PENDING.",
	"_pending_",
	"**Pending**",
	"(pending)",
	"[awaiting owner]",
	"Awaiting owner decision",
	"Awaits the owner's answer",
	"Waiting on the owner",
	"waiting for your answer",
	"Waiting to hear back",
	"Waiting.",
	"Still pending",
	"still waiting for the owner",
	"Currently undecided",
	"Still open",
	"Open",
	"Open — awaiting owner",
	"Open question for the owner",
	"Answer pending",
	"Decision pending the owner's review",
	"The answer is still pending",
	"Your answer is pending",
	"Owner's decision pending",
	"Owner approval pending",
	"Owner decision awaited",
	"Blocked pending owner decision",
	"2026-11-03: awaiting the owner",
	"To be decided",
	"to be determined by the owner",
	"To be filled in by the owner",
	"Not yet answered",
	"not decided yet",
	"Not resolved",
	"The owner has not answered yet",
	"Owner hasn't decided",
	"This question is still open",
	"Question remains open",
	"Not yet",
	"No answer yet",
	"No decision",
	"None yet",
	"None",
	"Nothing yet",
	"Undecided",
	"Unanswered",
	"Unresolved",
	"TODO",
	"To do",
	"Needs your answer",
	"Needs an owner decision",
	"Need human input",
	"<your answer>",
	"—",
	"?",
	"...",
	"",
	"<!-- Human: write your answer here, or use coop tasks unblock. -->",
	"<!-- unterminated",
	// A person may mean this one, but nothing tells it from a note, so it is asked again.
	"Pending review is fine, publish it",
}

// Real answers, several of them close to a note. The ones naming an owner, a date or an option number
// have the shape of answers in real decision files.
var realAnswers = []string{
	"Publish it, the pending review is fine",
	"The pending review is fine, publish it",
	"This pending review is fine, publish it",
	"Postgres.",
	"A",
	"B — go SQLite",
	"Yes",
	"No",
	"Yes, pending legal review",
	"Approve, pending CI",
	"Hold pending the legal review",
	"Wait for the review, then publish",
	"Keep waiting for the vendor",
	"Waiting is fine",
	"Open a follow-up task and ship this one",
	"None of them, drop the feature",
	"Not yet, revisit it after the launch",
	"No answer needed: no folders remain.",
	"No decision needed, it is moot.",
	"Needs more testing first, keep it on hold",
	"Todo list, not a wiki",
	"Decision: ship A",
	"Answer: Postgres",
	"Owner approved option A",
	"Owner 2026-10-06: looks great, commit it.",
	"Resolved by evidence, not judgement.",
	"Has been decided: go with A",
	"Close the four old waiting conversations.",
	"A — wait for the full qualification.",
	"2 - go with A or C",
	"N/A, the question went away",
	"Use <Button> in the header",
}

// Both readers take their answer from one place, so neither can see an answer the other does not.
func TestAPendingNoteIsNoAnswerAndARealAnswerIs(t *testing.T) {
	check := func(resolution, want string) {
		t.Helper()
		body := "# Decision: Which one?\n\n**Resolution:** " + resolution + "\n"
		if got := firstAnswer(body); got != want {
			t.Errorf("firstAnswer(%q) = %q, want %q", resolution, got, want)
		}
		dec := filepath.Join(t.TempDir(), "decision.md")
		writeTaskFile(t, dec, body)
		if got := mustDecisionResolved(t, dec); got != (want != "") {
			t.Errorf("decisionResolved(%q) = %v, want %v", resolution, got, want != "")
		}
	}
	for _, note := range pendingNotes {
		check(note, "")
	}
	for _, answer := range realAnswers {
		check(answer, answer)
	}
	// The stub's comment is invisible in a rendered view, so an answer can land on either side of it.
	stub := "<!-- Human: write your answer here, or use coop tasks unblock. -->"
	check(stub, "")
	check(stub+" Use B", "Use B")
	check("Use B "+stub, "Use B")
	check("<!-- unterminated Use B", "")
}

// blockedWithResolution writes the blocked task "brand" with a hand-written decision.md holding
// resolution on its Resolution line, and returns that file's path.
func blockedWithResolution(t *testing.T, root, resolution string) string {
	t.Helper()
	dir := filepath.Join(root, StateBlocked, "brand")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Choose the brand\n")
	dec := filepath.Join(dir, "decision.md")
	writeTaskFile(t, dec, "# Decision: Which brand should we use?\n\n**Recommendation:** The short one.\n\n---\n\n**Resolution:** "+resolution+"\n")
	return dec
}

// assertStillBlocked fails unless the task "brand" is blocked with its decision.md unchanged.
func assertStillBlocked(t *testing.T, root, dec, before string) {
	t.Helper()
	if current, ok := mustCurrentTask(t, root, "brand"); !ok || current.State != StateBlocked {
		t.Errorf("the task moved: %+v, found=%v", current, ok)
	}
	if after := readFile(t, dec); after != before {
		t.Errorf("decision.md changed:\n%s", after)
	}
}

// brandBrowser opens the decision browser on the task "brand".
func brandBrowser(root string) []decisionRef { return []decisionRef{{root: root, id: "brand"}} }

// The incident: a note on the line read as the owner's answer. It must read as an open question in
// the list, the decisions listing and the browser, and be refused by every path that needs an answer.
func TestAPendingNoteStaysAQuestionInEveryCommand(t *testing.T) {
	pipedStdin(t)
	for _, note := range []string{
		"pending owner direction", "awaiting the owner", "TBD",
		"pending user answer to the existing asynchronous question.",
	} {
		t.Run(note, func(t *testing.T) {
			root := t.TempDir()
			dec := blockedWithResolution(t, root, note)
			before := readFile(t, dec)

			list := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
			if !strings.Contains(list, "Needs your answer") || !strings.Contains(list, "Answer blocked tasks: coop tasks decisions -i") ||
				strings.Contains(list, "Answered") {
				t.Errorf("coop tasks does not ask:\n%s", list)
			}

			decisions := captureStdout(t, func() { _, _ = tasksFolderDecisions("", root, nil) })
			if !strings.Contains(decisions, "Questions waiting for your answer · 1") || !strings.Contains(decisions, "Which brand should we use?") ||
				!strings.Contains(decisions, "Recommendation: The short one.") ||
				strings.Contains(decisions, "Answered") || strings.Contains(decisions, "Answer:") || strings.Contains(decisions, note) {
				t.Errorf("coop tasks decisions does not ask:\n%s", decisions)
			}

			// decisions -i picks it as a question. With no terminal it says it cannot ask, where an
			// answered task would have nothing to ask and succeed.
			code, err := tasksFolderDecisions("", root, []string{"-i"})
			if code != 2 || err == nil || !strings.Contains(err.Error(), "needs an interactive terminal") {
				t.Errorf("decisions -i = (%d, %v), want it to go on to ask", code, err)
			}
			var browser bytes.Buffer
			if code, err := runDecisionBrowser("", brandBrowser(root), strings.NewReader(":q\n"), &browser); code != 0 || err != nil {
				t.Fatalf("browser = (%d, %v)", code, err)
			}
			if out := browser.String(); !strings.Contains(out, "Which brand should we use?") || !strings.Contains(out, "Your answer (Enter to skip):") ||
				strings.Contains(out, "Answered") || strings.Contains(out, note) {
				t.Errorf("the browser does not ask:\n%s", out)
			}

			code, err = tasksFolderUnblock("", root, []string{"brand"})
			if code != 2 || err == nil || !strings.Contains(err.Error(), "has no resolution yet") || !strings.Contains(err.Error(), waitingAnswerNote) {
				t.Errorf("unblock with no answer = (%d, %v), want the refusal naming the rule", code, err)
			}
			if ids := mustUnblockResolved(t, []string{root}); len(ids) != 0 {
				t.Errorf("preflight unblocked %v", ids)
			}
			assertStillBlocked(t, root, dec, before)
		})
	}
}

// The multi-queue roll-up picks its questions apart from the single-queue listing, so it is checked
// on its own, in both of its forms.
func TestTheRollUpAsksAPendingNote(t *testing.T) {
	pipedStdin(t)
	repo := t.TempDir()
	rels := []string{"svc-a/.agent/tasks", "svc-b/.agent/tasks"}
	blockedWithResolution(t, filepath.Join(repo, rels[1]), "pending owner direction")
	out := captureStdout(t, func() {
		if code, err := tasksDecisionsAll(repo, rels, nil); code != 0 || err != nil {
			t.Errorf("roll-up = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "Questions waiting for your answer · 1") || strings.Contains(out, "Answered") {
		t.Errorf("the roll-up does not ask:\n%s", out)
	}
	code, err := tasksDecisionsAll(repo, rels, []string{"-i"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "needs an interactive terminal") {
		t.Errorf("roll-up -i = (%d, %v), want it to go on to ask", code, err)
	}
}

// A real answer written by hand keeps counting, including one that uses the word pending.
func TestAHandWrittenAnswerCountsInEveryCommand(t *testing.T) {
	pipedStdin(t)
	for _, answer := range []string{"Publish it, the pending review is fine", "Yes, pending legal review", "Postgres."} {
		t.Run(answer, func(t *testing.T) {
			root := t.TempDir()
			blockedWithResolution(t, root, answer)

			list := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
			if !strings.Contains(list, "Answered · finish it: coop tasks unblock brand") || strings.Contains(list, "Needs your answer") ||
				strings.Contains(list, "Answer blocked tasks") {
				t.Errorf("coop tasks asks again:\n%s", list)
			}

			decisions := captureStdout(t, func() {
				if code, err := tasksFolderDecisions("", root, nil); code != 0 || err != nil {
					t.Errorf("decisions = (%d, %v)", code, err)
				}
			})
			if strings.Contains(decisions, "Questions waiting") || !strings.Contains(decisions, "Answered, still blocked · 1") ||
				!strings.Contains(decisions, "Answer: "+answer) || !strings.Contains(decisions, "Finish it: coop tasks unblock brand") {
				t.Errorf("coop tasks decisions asks again:\n%s", decisions)
			}

			interactive := captureStdout(t, func() {
				if code, err := tasksFolderDecisions("", root, []string{"-i"}); code != 0 || err != nil {
					t.Errorf("decisions -i = (%d, %v), want nothing left to ask", code, err)
				}
			})
			if !strings.Contains(interactive, "Answer: "+answer) {
				t.Errorf("decisions -i lost the answer:\n%s", interactive)
			}

			// The browser shows the answer when it comes back to it, and Enter keeps it.
			var browser bytes.Buffer
			if code, err := runDecisionBrowser("", brandBrowser(root), strings.NewReader("\n"), &browser); code != 0 || err != nil {
				t.Fatalf("browser = (%d, %v)", code, err)
			}
			if out := browser.String(); !strings.Contains(out, "Answered: "+answer) || !strings.Contains(out, "Enter to keep it") {
				t.Errorf("the browser does not show the answer:\n%s", out)
			}

			if code, err := tasksFolderUnblock("", root, []string{"brand"}); code != 0 || err != nil {
				t.Fatalf("unblock with the written answer = (%d, %v)", code, err)
			}
			if current, ok := mustCurrentTask(t, root, "brand"); !ok || current.State != StateTodo {
				t.Fatalf("the answered task is not in todo: %+v, found=%v", current, ok)
			}
			if !strings.Contains(readFile(t, filepath.Join(root, StateTodo, "brand", "log.md")), "Unblocked: "+answer) {
				t.Errorf("the log does not carry the answer")
			}
			lint := captureStdout(t, func() { _, _ = tasksFolderLint(root) })
			if strings.Contains(lint, "unresolved decision.md") {
				t.Errorf("lint calls the answered task unresolved:\n%s", lint)
			}
		})
	}
}

// Preflight returns a task only on a real answer, whichever words the answer uses.
func TestPreflightUnblocksARealAnswerThatSaysPending(t *testing.T) {
	root := t.TempDir()
	blockedWithResolution(t, root, "Publish it, the pending review is fine")
	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 1 || ids[0] != "brand" {
		t.Fatalf("preflight unblocked %v, want [brand]", ids)
	}
}

// An answer given to unblock replaces whatever the line held, a note included, and reads back as the
// answer. This is the one path that writes the line for the person answering.
func TestUnblockRecordsARealAnswerOverANote(t *testing.T) {
	const answer = "Publish it, the pending review is fine"
	root := t.TempDir()
	blockedWithResolution(t, root, "pending owner direction")
	if code, err := tasksFolderUnblock("", root, []string{"brand", answer}); code != 0 || err != nil {
		t.Fatalf("unblock with an answer = (%d, %v)", code, err)
	}
	dir := filepath.Join(root, StateTodo, "brand")
	body := readFile(t, filepath.Join(dir, "decision.md"))
	if !strings.Contains(body, "**Resolution:** "+answer+"\n") || strings.Contains(body, "pending owner direction") {
		t.Errorf("the answer did not replace the note:\n%s", body)
	}
	if !mustDecisionResolved(t, filepath.Join(dir, "decision.md")) {
		t.Error("the recorded answer does not read back as an answer")
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "log.md")), "Unblocked: "+answer) {
		t.Error("the log does not carry the answer")
	}
	if lint := captureStdout(t, func() { _, _ = tasksFolderLint(root) }); strings.Contains(lint, "unresolved decision.md") {
		t.Errorf("lint calls the answered task unresolved:\n%s", lint)
	}
}

// Recording a note as the answer would send the task to todo with its question open, the state lint
// rejects, so unblock asks again. Nothing moves and nothing is written.
func TestUnblockRefusesANoteGivenAsTheAnswer(t *testing.T) {
	for _, note := range []string{"pending owner direction", "TBD", "<answer>", "-", "Pending review is fine, publish it"} {
		t.Run(note, func(t *testing.T) {
			root := t.TempDir()
			dec := blockedWithResolution(t, root, "<!-- Human: write your answer here -->")
			before := readFile(t, dec)
			code, err := tasksFolderUnblock("", root, []string{"brand", note})
			usage := refusal(t, err)
			if want := fmt.Sprintf("%q reads as no answer yet", note); code != 2 || usage.Headline != want || usage.Cause != waitingAnswerNote {
				t.Errorf("unblock = (%d, %+v), want exit 2 and %q", code, usage, want)
			}
			assertStillBlocked(t, root, dec, before)
			if _, err := os.Stat(filepath.Join(root, StateBlocked, "brand", "log.md")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused unblock wrote the log: %v", err)
			}
		})
	}
}

// Typed into the browser, a note saves nothing and the same question comes back, the way a refused
// park does. A real answer then replaces whatever note the file held.
func TestDecisionBrowserAsksAgainAfterANote(t *testing.T) {
	const answer = "Publish it, the pending review is fine"
	root := t.TempDir()
	dec := blockedWithResolution(t, root, "awaiting the owner")
	before := readFile(t, dec)

	var stopped bytes.Buffer
	if code, err := runDecisionBrowser("", brandBrowser(root), strings.NewReader("pending owner direction\n"), &stopped); code != 0 || err != nil {
		t.Fatalf("browser = (%d, %v)", code, err)
	}
	if out := stopped.String(); !strings.Contains(out, waitingAnswerNote) || strings.Count(out, "Question 1 of 1") != 2 {
		t.Errorf("the browser did not ask again after a note:\n%s", out)
	}
	assertStillBlocked(t, root, dec, before)

	var answered bytes.Buffer
	if code, err := runDecisionBrowser("", brandBrowser(root), strings.NewReader("TBD\n"+answer+"\n"), &answered); code != 0 || err != nil {
		t.Fatalf("browser = (%d, %v)", code, err)
	}
	body := readFile(t, filepath.Join(root, StateTodo, "brand", "decision.md"))
	if !strings.Contains(body, "**Resolution:** "+answer+"\n") || strings.Contains(body, "awaiting the owner") || strings.Contains(body, "TBD") {
		t.Errorf("the real answer did not replace the note:\n%s", body)
	}
}

// The commands around the question agree too: a note is nobody's answer, so lint flags it on a todo
// task, promote brings a parked task back blocked, and blocking neither stops at "already answered"
// nor reports the note as an earlier answer.
func TestThePendingNoteIsNoAnswerToTheOtherCommands(t *testing.T) {
	const note = "pending owner direction"
	const decision = "# Decision: Which brand should we use?\n\n**Resolution:** " + note + "\n"

	t.Run("lint flags it on a todo task", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "brand", "task.md"), "# Choose the brand\n")
		writeTaskFile(t, filepath.Join(root, StateTodo, "brand", "decision.md"), decision)
		lint := captureStdout(t, func() {
			if code, _ := tasksFolderLint(root); code != 1 {
				t.Errorf("lint = %d, want 1", code)
			}
		})
		if !strings.Contains(lint, "has an unresolved decision.md but is todo — block it, or write its Resolution") {
			t.Errorf("lint did not flag the open question:\n%s", lint)
		}
	})

	t.Run("promote brings a parked task back blocked", func(t *testing.T) {
		root := t.TempDir()
		blockedWithResolution(t, root, note)
		if code, err := tasksFolderPark(root, []string{"brand"}); code != 0 || err != nil {
			t.Fatalf("park = (%d, %v)", code, err)
		}
		if code, err := backlogFolderPromote(root, []string{"brand"}); code != 0 || err != nil {
			t.Fatalf("promote = (%d, %v)", code, err)
		}
		if !pathExists(filepath.Join(root, StateBlocked, "brand")) {
			t.Error("a promoted task with a note should come back blocked")
		}
	})

	t.Run("a plain block of a todo task goes through and keeps the file", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "brand", "task.md"), "# Choose the brand\n")
		writeTaskFile(t, filepath.Join(root, StateTodo, "brand", "decision.md"), decision)
		if code, err := tasksFolderBlock(root, []string{"brand"}); code != 0 || err != nil {
			t.Fatalf("block = (%d, %v), want no 'already answered' refusal", code, err)
		}
		if got := readFile(t, filepath.Join(root, StateBlocked, "brand", "decision.md")); got != decision {
			t.Errorf("the block changed decision.md:\n%s", got)
		}
	})

	t.Run("a new question at the terminal joins it as a second open question", func(t *testing.T) {
		root := t.TempDir()
		dec := blockedWithResolution(t, root, note)
		before := readFile(t, dec)
		code, err := tasksFolderBlock(root, []string{"brand", "--question", "Which region?", "--why", "W", "--option", "A — eu-west", "--recommendation", "A"})
		if code != 0 || err != nil {
			t.Fatalf("block = (%d, %v), want the question added", code, err)
		}
		after := readFile(t, dec)
		sections := parseDecisions(after)
		if !strings.HasPrefix(after, before) || len(sections) != 2 || sections[0].Answered || sections[1].Question != "Which region?" || sections[1].Answered {
			t.Fatalf("decision.md does not keep the note's question open and add the new one:\n%s", after)
		}
		assertStillBlocked(t, root, dec, after)
	})

	t.Run("a new question from the box files it as unanswered", func(t *testing.T) {
		root := t.TempDir()
		blockedWithResolution(t, root, note)
		dir := filepath.Join(root, StateBlocked, "brand")
		if err := ReplaceDecision(dir, "brand", "Choose the brand", Decision{Question: "Which region?", Why: "W", Options: []string{"A — eu-west"}, Recommendation: "A"}); err != nil {
			t.Fatalf("ReplaceDecision = %v", err)
		}
		log := readFile(t, filepath.Join(dir, "log.md"))
		if !strings.Contains(log, "## Unanswered question, replaced by a new one") || !strings.Contains(log, "> **Resolution:** "+note) {
			t.Errorf("the log does not keep the note as an unanswered question:\n%s", log)
		}
	})
}

// The -i page prints a decision's labels as text, bold through the palette when color is on, as
// plain coop tasks decisions prints its Recommendation. The text after a label is left as written.
func TestDecisionBrowserPrintsLabelsAsText(t *testing.T) {
	body := RenderDecision("x", Decision{Question: "Which store?", Why: "W **stays** as written",
		Options: []string{"A — disk", "**B — object storage:** scales"}, Recommendation: "B — why"})
	var plain strings.Builder
	fprintDecisionBody(&plain, ui.Palette{}, body)
	want := "\nWhich store?\n\n  Why it is blocked: W **stays** as written\n\n  Options:\n\n" +
		"  - A. disk\n  - B. object storage: scales\n\n  Recommendation: B — why\n"
	if plain.String() != want {
		t.Fatalf("page without color:\n%q\nwant:\n%q", plain.String(), want)
	}
	// An option somebody wrote by hand with a bold name prints its label as text too.
	var hand strings.Builder
	fprintDecisionBody(&hand, ui.Palette{}, "**Options:**\n\n- **B — object storage:** scales\n")
	if want := "\n  Options:\n\n  - B — object storage: scales\n"; hand.String() != want {
		t.Fatalf("hand-written option:\n%q\nwant:\n%q", hand.String(), want)
	}
	p := ui.Colored()
	var colored strings.Builder
	fprintDecisionBody(&colored, p, body)
	for _, want := range []string{
		"  " + p.Bold("Why it is blocked:") + " W **stays** as written\n", "  " + p.Bold("Options:") + "\n",
		"  - " + p.Bold("B.") + " object storage: scales\n", "  " + p.Bold("Recommendation:") + " B — why\n",
	} {
		if !strings.Contains(colored.String(), want) {
			t.Errorf("page with color lacks %q:\n%q", want, colored.String())
		}
	}
	if rest := strings.Replace(colored.String(), "W **stays**", "", 1); strings.Contains(rest, "**") {
		t.Errorf("page with color prints a label as markdown:\n%q", colored.String())
	}
}

// blockedPair is a queue with two blocked tasks, alpha and beta, each asking an unanswered question,
// and the browser refs that walk them.
func blockedPair(t *testing.T) (string, []decisionRef) {
	t.Helper()
	root := t.TempDir()
	var refs []decisionRef
	for _, id := range []string{"alpha", "beta"} {
		dir := filepath.Join(root, StateBlocked, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+strings.ToUpper(id[:1])+id[1:]+"\n")
		if err := WriteDecision(dir, id, Decision{Question: "Which " + id + "?", Why: "W", Options: []string{"A — a", "B — b"}, Recommendation: "B"}); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, decisionRef{root: root, id: id})
	}
	return root, refs
}

// Every answer saved in the browser reaches log.md: the first with the unblock, and one typed after
// the task is back in todo as its own line, so the log never stops at the answer the task came back
// with. Those lines are Coop's own notes, not a worker's entry.
func TestDecisionBrowserLogsEveryAnswerItSaves(t *testing.T) {
	root, refs := blockedPair(t)
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", refs, strings.NewReader("Use B, blue.\n:p\nUse A.\n:p\nUse C, green.\n:q\n"), &out); code != 0 || err != nil {
		t.Fatalf("browser = (%d, %v)", code, err)
	}
	log := readFile(t, filepath.Join(root, StateTodo, "alpha", "log.md"))
	first, second, third := strings.Index(log, "- Unblocked: Use B, blue.\n"), strings.Index(log, "- Answer changed: Use A.\n"), strings.Index(log, "- Answer changed: Use C, green.\n")
	if first < 0 || second < first || third < second {
		t.Fatalf("log.md does not hold the three answers in the order they were typed:\n%s", log)
	}
	if LogHasEntry(log) {
		t.Errorf("log.md reads as holding a worker's entry:\n%s", log)
	}
	if dec := readFile(t, filepath.Join(root, StateTodo, "alpha", "decision.md")); !strings.Contains(dec, "**Resolution:** Use C, green.\n") {
		t.Errorf("decision.md does not hold the last answer:\n%s", dec)
	}
}

// Each saved answer gets one line before the next question, which says where it left the task. The
// person's own answer is shown as they typed it, asterisks and all.
func TestDecisionBrowserConfirmsEachSavedAnswer(t *testing.T) {
	root, refs := blockedPair(t)
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", refs, strings.NewReader("Use **B**, blue.\n:p\nUse A.\n:q\n"), &out); code != 0 || err != nil {
		t.Fatalf("browser = (%d, %v)", code, err)
	}
	page := out.String()
	saved := strings.Index(page, "✓ Saved. Alpha is back in todo.\n")
	if saved < 0 || saved > strings.Index(page, "Question 2 of 2") {
		t.Fatalf("no confirmation before the next question:\n%s", page)
	}
	for _, want := range []string{"Answered: Use **B**, blue.\n", "✓ Saved your new answer to Alpha.\n"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q:\n%s", want, page)
		}
	}
	if dec := readFile(t, filepath.Join(root, StateTodo, "alpha", "decision.md")); !strings.Contains(dec, "**Resolution:** Use A.\n") {
		t.Errorf("the new answer was not saved:\n%s", dec)
	}
	if current, ok := mustCurrentTask(t, root, "beta"); !ok || current.State != StateBlocked {
		t.Errorf("the unanswered task moved: %+v", current)
	}
}

// The closing line says what the session saved. A new answer for a task that is already back in todo
// unblocks nothing, and is still an answer saved: with only that, the line used to read "No answers
// saved. Tasks are still blocked."
func TestDecisionBrowserClosingLineCountsAChangedAnswer(t *testing.T) {
	_, refs := blockedPair(t)
	closing := func(input string) string {
		t.Helper()
		var out bytes.Buffer
		return captureStderr(t, func() {
			if code, err := runDecisionBrowser("", refs, strings.NewReader(input), &out); code != 0 || err != nil {
				t.Errorf("browser = (%d, %v)", code, err)
			}
		})
	}
	// Answer the first question, go back to it and change the answer: one of each.
	if got := closing("Use B.\n:p\nUse A.\n:q\n"); !strings.Contains(got, "Answered 1 question — task returned to todo · changed 1 answer") {
		t.Errorf("closing line after an answer and a change = %q", got)
	}
	// Only a change this time: the first task is in todo already.
	got := closing("Use C.\n:q\n")
	if !strings.Contains(got, "Changed 1 answer") || strings.Contains(got, "No answers saved") {
		t.Errorf("closing line after only a changed answer = %q", got)
	}
	// Nothing typed: nothing was saved, and the line still says so.
	if got := closing(":q\n"); !strings.Contains(got, "No answers saved. Tasks are still blocked.") {
		t.Errorf("closing line after no answer = %q", got)
	}
}

// unblock without an answer names the Resolution line in words: a person reads this, not markdown.
func TestUnblockWithoutAnAnswerNamesTheResolutionLineAsText(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateBlocked, "pick")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Pick\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), renderDecisionScaffold("pick", "Pick"))
	code, err := tasksFolderUnblock("", root, []string{"pick"})
	var usage *ui.UsageError
	if code != 2 || !errors.As(err, &usage) {
		t.Fatalf("unblock without an answer = (%d, %v), want a usage refusal", code, err)
	}
	got := usage.Render(ui.Palette{})
	if !strings.Contains(got, "      Write the answer on the Resolution line of its decision.md, or give it here.\n") || strings.Contains(got, "*") {
		t.Fatalf("refusal:\n%s", got)
	}
}

// An agent in a box can write decision.md, and the browser prints it to the terminal of the person
// answering: nothing in it may act on that terminal or turn the text around.
func TestDecisionBrowserShowsNoHiddenCharacters(t *testing.T) {
	pipedStdin(t)
	hostile := string(rune(27)) + "]0;title" + string(rune(7)) + "pick" + string(rune(0x202e)) + "one"
	root := t.TempDir()
	dec := blockedWithResolution(t, root, "Keep "+hostile)
	body := readFile(t, dec)
	writeTaskFile(t, dec, strings.Replace(body, "# Decision:", "# Decision: "+hostile, 1)+"\nA line with "+hostile+"\nAnd the next line\n")
	var browser strings.Builder
	if code, err := runDecisionBrowser("", brandBrowser(root), strings.NewReader(":q\n"), &browser); code != 0 || err != nil {
		t.Fatalf("browser = (%d, %v)", code, err)
	}
	for _, hidden := range []rune{27, 7, 0x202e} {
		if strings.ContainsRune(browser.String(), hidden) {
			t.Errorf("the browser printed %U:\n%q", hidden, browser.String())
		}
	}
	for _, want := range []string{"A line with ]0;titlepickone\n", "And the next line\n", "Answered:"} {
		if !strings.Contains(browser.String(), want) {
			t.Errorf("the browser lost %q:\n%s", want, browser.String())
		}
	}
}
