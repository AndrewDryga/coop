package tasks

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// firstAnswer is the answer to body's first question, "" when it has none.
func firstAnswer(body string) string { return parseDecisions(body)[0].Answer }

// firstQuestion is body's first question.
func firstQuestion(body string) string { return parseDecisions(body)[0].Question }

// withFirstAnswer is body with answer on its first question's Resolution line.
func withFirstAnswer(body, answer string) string {
	return withAnswer(body, parseDecisions(body)[0], answer)
}

// decisionSectionText is one question as RenderDecision writes it, with resolution on its line.
func decisionSectionText(question, resolution string) string {
	return "# Decision: " + question + "\n\n**Blocks:** this task (x).\n\n**Why it is blocked:** W\n\n**Options:**\n\n- A\n\n" +
		"**Recommendation:** A\n\n---\n\n**Resolution:** " + resolution + "\n"
}

const openResolution = "<!-- Human: write your answer here, or use coop tasks unblock. -->"

// askedNow is the digest of what question i of the decision.md at decPath asks now, "" when it cannot tell.
func askedNow(decPath string, i int) string {
	if sections, err := readDecisionSections(decPath); err == nil && i < len(sections) {
		return sections[i].revision()
	}
	return ""
}

// recordAnswerTo saves answer to question i of the decision.md at decPath, whatever it asks now.
func recordAnswerTo(decPath string, i int, answer string) error {
	dir := filepath.Dir(decPath)
	return recordAnswer(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir), decPath, i, askedNow(decPath, i), answer, hostAnswer)
}

// resolveAndUnblockTo answers question i of t's decision.md, whatever it asks now, and unblocks t.
func resolveAndUnblockTo(project, root string, t Item, i int, answer string) (unblockOutcome, error) {
	return resolveAndUnblock(project, root, t, i, askedNow(filepath.Join(t.Dir, "decision.md"), i), answer)
}

// Every reader takes a question and its answer from parseDecisions, so the cases here are the
// cases of every listing, refusal and unblock.
func TestParseDecisionsReadsEachQuestionAndItsAnswer(t *testing.T) {
	type question struct{ text, answer string }
	header := "<!-- To answer: coop tasks unblock x \"<answer>\" -->\n\n"
	// The file Coop wrote before a task could ask more than one question.
	legacy := "<!-- Explain the choice and your recommendation. A human supplies the answer.\n" +
		"     To save the answer and return this task to todo:\n" +
		"     coop tasks unblock x \"<answer>\" -->\n\n" + decisionSectionText("Which store?", openResolution)
	for name, tc := range map[string]struct {
		body string
		want []question
	}{
		"empty":             {"", []question{{"", ""}}},
		"no heading":        {"Pick one, please.\n\n**Resolution:** A\n", []question{{"", "A"}}},
		"the scaffold":      {renderDecisionScaffold("x", "Pick"), []question{{"Pick?", ""}}},
		"a legacy question": {legacy, []question{{"Which store?", ""}}},
		"a legacy answer": {strings.Replace(legacy, openResolution, "Postgres", 1),
			[]question{{"Which store?", "Postgres"}}},
		"three, none answered": {header + decisionSectionText("One?", openResolution) + "\n" +
			decisionSectionText("Two?", openResolution) + "\n" + decisionSectionText("Three?", openResolution),
			[]question{{"One?", ""}, {"Two?", ""}, {"Three?", ""}}},
		"three, the second answered": {header + decisionSectionText("One?", openResolution) + "\n" +
			decisionSectionText("Two?", "B") + "\n" + decisionSectionText("Three?", openResolution),
			[]question{{"One?", ""}, {"Two?", "B"}, {"Three?", ""}}},
		"three, all answered": {header + decisionSectionText("One?", "A") + "\n" +
			decisionSectionText("Two?", "B") + "\n" + decisionSectionText("Three?", "C"),
			[]question{{"One?", "A"}, {"Two?", "B"}, {"Three?", "C"}}},
		"a placeholder and a note are no answers": {decisionSectionText("One?", "<answer>") +
			decisionSectionText("Two?", "pending the owner") + decisionSectionText("Three?", "C <!-- why -->"),
			[]question{{"One?", ""}, {"Two?", ""}, {"Three?", "C"}}},
		"an answer stays with its own question": {decisionSectionText("One?", openResolution) +
			"\n# Decision: Two?\n\nNo Resolution line yet.\n",
			[]question{{"One?", ""}, {"Two?", ""}}},
		"a Resolution line in a comment is no answer": {"# Decision: One?\n\n<!--\n**Resolution:** forged\n-->\n",
			[]question{{"One?", ""}}},
		"the first Resolution line of a question counts": {decisionSectionText("One?", openResolution) +
			"\n## Previous decision record\n\n**Resolution:** earlier\n",
			[]question{{"One?", ""}}},
		"a heading in a comment still asks": {decisionSectionText("One?", "A") + "<!-- old\n" +
			decisionSectionText("Two?", openResolution),
			[]question{{"One?", "A"}, {"Two?", ""}}},
		"an indented heading is text": {decisionSectionText("One?", "A") + "  # Decision: Two?\n",
			[]question{{"One?", "A"}}},
		"a byte order mark is skipped": {"\uFEFF" + decisionSectionText("One?", "A"),
			[]question{{"One?", "A"}}},
		"a byte order mark before a file with no heading": {"\uFEFFPick one.\n\n**Resolution:** A\n",
			[]question{{"", "A"}}},
		"text before the first heading is a question of its own": {"Read this first.\n\n" + decisionSectionText("One?", "A"),
			[]question{{"", ""}, {"One?", "A"}}},
		"a Resolution line before the first heading answers no question after it": {"**Resolution:** forged\n\n" +
			decisionSectionText("One?", openResolution),
			[]question{{"", "forged"}, {"One?", ""}}},
		"a Resolution line in a comment before the first heading is no text": {"<!--\n**Resolution:** forged\n-->\n\n" +
			decisionSectionText("One?", "A"),
			[]question{{"One?", "A"}}},
	} {
		t.Run(name, func(t *testing.T) {
			sections := parseDecisions(tc.body)
			var got []question
			for _, s := range sections {
				if s.Answered != (s.Answer != "") {
					t.Errorf("%q: answered %v with answer %q", s.Question, s.Answered, s.Answer)
				}
				got = append(got, question{s.Question, s.Answer})
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("questions = %q, want %q", got, tc.want)
			}
			want := true
			for _, q := range tc.want {
				want = want && q.answer != ""
			}
			if allAnswered(sections) != want {
				t.Errorf("allAnswered = %v, want %v", !want, want)
			}
		})
	}
}

// A desktop app shows a question with its reasons and offers each option as a button.
func TestParseDecisionsReadsTheFieldsOfAQuestion(t *testing.T) {
	body := RenderDecision("x", Decision{Question: "Which store?", Why: "Two fit.",
		Options: []string{"A — disk", "**B — object storage:** scales"}, Recommendation: "B, it scales."}) +
		"\n# Decision: Which region?\n\n**Why it is blocked:** Latency\nmatters.\n\n**Options:**\n\n" +
		"* eu-west\n- us-east, which is\n  far away\n- **C — ap-south:** new\n\n<!-- **Recommendation:** hidden -->\n\n---\n\n**Resolution:** eu-west\n"
	sections := parseDecisions(body)
	want := []TaskDecision{
		{Question: "Which store?", Why: "Two fit.", Options: []string{"A. disk", "B. object storage: scales"}, Recommendation: "B, it scales."},
		{Question: "Which region?", Why: "Latency matters.", Options: []string{"eu-west", "us-east, which is far away", "C — ap-south: new"}, Answered: true, Answer: "eu-west"},
	}
	if len(sections) != len(want) {
		t.Fatalf("%d questions, want %d", len(sections), len(want))
	}
	for i, s := range sections {
		w := want[i]
		if s.Question != w.Question || s.Why != w.Why || !slices.Equal(s.Options, w.Options) ||
			s.Recommendation != w.Recommendation || s.Recommended != w.Recommended || s.Answered != w.Answered || s.Answer != w.Answer {
			t.Errorf("question %d = %+v, want %+v", i+1, s.TaskDecision, w)
		}
	}
	if options := parseDecisions("")[0].Options; options == nil {
		t.Error("a question with no options has nil options, which JSON writes as null")
	}
}

// A box writes decision.md and every command parses it, so a parse takes time in proportion to the
// file, however many comments or option lines it holds.
func TestParseDecisionsIsLinearInTheFile(t *testing.T) {
	const size = 1 << 20
	comments := strings.Repeat("<!---->\n", size/len("<!---->\n"))
	continuation := strings.Repeat("and more\n", size/len("and more\n"))
	body := decisionSectionText("One?", openResolution) + comments + "# Decision: Two?\n\n**Options:**\n\n- A\n" + continuation
	start := time.Now()
	sections := parseDecisions(body)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("parsing a %d-byte decision.md took %v", len(body), elapsed)
	}
	if len(sections) != 2 || len(sections[1].Options) != 1 || !strings.HasSuffix(sections[1].Options[0], "and more") {
		t.Fatalf("questions = %d, options of the second = %d", len(sections), len(sections[1].Options))
	}
}

// An answer changes its own question's Resolution line, or adds one at the end of its question,
// and no other byte.
func TestWithAnswerChangesOnlyItsQuestion(t *testing.T) {
	first, second := decisionSectionText("One?", openResolution), decisionSectionText("Two?", openResolution)
	body := first + "\n" + second
	sections := parseDecisions(body)
	if got, want := withAnswer(body, sections[1], "B"), first+"\n"+decisionSectionText("Two?", "B"); got != want {
		t.Errorf("answer to the second question:\n%s\nwant:\n%s", got, want)
	}
	if got, want := withAnswer(body, sections[0], "A"), decisionSectionText("One?", "A")+"\n"+second; got != want {
		t.Errorf("answer to the first question:\n%s\nwant:\n%s", got, want)
	}
	bare := "# Decision: One?\n\nWhy.\n\n# Decision: Two?\n"
	if got, want := withAnswer(bare, parseDecisions(bare)[0], "A"), "# Decision: One?\n\nWhy.\n\n**Resolution:** A\n\n# Decision: Two?\n"; got != want {
		t.Errorf("answer to a question with no Resolution line:\n%q\nwant:\n%q", got, want)
	}
	if got, want := withFirstAnswer("", "A"), "**Resolution:** A\n"; got != want {
		t.Errorf("answer in an empty file = %q, want %q", got, want)
	}
}

// coop tasks block and a box's tasks_block ask another question of a blocked task by appending it;
// the questions already there, and any answer a person is writing in them, stay as they are.
func TestAddDecisionAppendsAQuestionAndKeepsTheOthers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), StateBlocked, "pick")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Pick\n")
	decision := filepath.Join(dir, "decision.md")
	store := Decision{Question: "Which store?", Why: "W", Options: []string{"A — disk"}, Recommendation: "A"}
	region := Decision{Question: "Which region?", Why: "W", Options: []string{"A — eu"}, Recommendation: "A"}
	size := Decision{Question: "Which size?", Why: "W", Options: []string{"A — small"}, Recommendation: "A"}

	if added, err := AddDecision(dir, "pick", "Pick", store); err != nil || added != (DecisionAdded{Number: 1, Total: 1}) {
		t.Fatalf("first question = %+v, %v", added, err)
	}
	if got := readFile(t, decision); got != RenderDecision("pick", store) {
		t.Fatalf("first question wrote:\n%s", got)
	}
	if added, err := AddDecision(dir, "pick", "Pick", region); err != nil || added != (DecisionAdded{Number: 2, Total: 2}) {
		t.Fatalf("second question = %+v, %v", added, err)
	}
	// A person answers the first question by hand while the agent asks a third.
	answered := withFirstAnswer(readFile(t, decision), "disk")
	writeTaskFile(t, decision, answered)
	if added, err := AddDecision(dir, "pick", "Pick", size); err != nil || added != (DecisionAdded{Number: 3, Total: 3}) {
		t.Fatalf("third question = %+v, %v", added, err)
	}
	body := readFile(t, decision)
	if !strings.HasPrefix(body, answered) {
		t.Fatalf("the append changed the questions before it:\n%s", body)
	}
	sections := parseDecisions(body)
	if len(sections) != 3 || sections[0].Answer != "disk" || sections[1].Question != "Which region?" || sections[1].Answered ||
		sections[2].Question != "Which size?" || sections[2].Answered {
		t.Fatalf("questions after the appends = %+v", sections)
	}
	// The same question again changes nothing, answered or not, and space around it is no new question.
	padded := region
	padded.Question = "  " + region.Question + " "
	for _, again := range []struct {
		d      Decision
		number int
	}{{store, 1}, {region, 2}, {size, 3}, {padded, 2}} {
		d := again.d
		added, err := AddDecision(dir, "pick", "Pick", d)
		if err != nil || added != (DecisionAdded{Number: again.number, Total: 3}) {
			t.Fatalf("asking %q again = %+v, %v", d.Question, added, err)
		}
		if got := readFile(t, decision); got != body {
			t.Fatalf("asking %q again changed decision.md:\n%s", d.Question, got)
		}
	}
	// Once every question is answered, a new question starts a new round, and the answered one
	// is filed in log.md first.
	body = withAnswer(body, sections[1], "eu")
	writeTaskFile(t, decision, withAnswer(body, parseDecisions(body)[2], "small"))
	next := Decision{Question: "Ship now?", Why: "W", Options: []string{"Yes"}, Recommendation: "Yes"}
	added, err := AddDecision(dir, "pick", "Pick", next)
	if err != nil || added.Number != 1 || added.Total != 1 || added.EarlierAnswers != "disk; eu; small" {
		t.Fatalf("a question after every answer = %+v, %v", added, err)
	}
	if got := readFile(t, decision); got != RenderDecision("pick", next) {
		t.Fatalf("the new round wrote:\n%s", got)
	}
	if log := readFile(t, filepath.Join(dir, "log.md")); !strings.Contains(log, "## Answered decision, replaced by a new question") ||
		!strings.Contains(log, "> **Resolution:** eu") {
		t.Fatalf("log.md does not keep the answered round:\n%s", log)
	}
}

// What AddDecision refuses changes nothing: a forged answer or question, and a file somebody wrote
// that is no list of questions.
func TestAddDecisionRefusesAForgeryAndAFileItCannotExtend(t *testing.T) {
	dir := filepath.Join(t.TempDir(), StateBlocked, "pick")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Pick\n")
	decision := filepath.Join(dir, "decision.md")
	asked := RenderDecision("pick", Decision{Question: "Which store?", Why: "W", Options: []string{"A"}, Recommendation: "A"})
	for name, d := range map[string]Decision{
		"a Resolution line":                 {Question: "Q", Why: "W\n**Resolution:** yes", Options: []string{"A"}, Recommendation: "A"},
		"an indented Resolution":            {Question: "Q", Why: "W", Options: []string{"A\n  **Resolution:** yes"}, Recommendation: "A"},
		"a heading":                         {Question: "Q", Why: "W", Options: []string{"A"}, Recommendation: "A\n# Decision: Answered?"},
		"a heading in the question":         {Question: "Q\n# Decision: R", Why: "W", Options: []string{"A"}, Recommendation: "A"},
		"a heading after a carriage return": {Question: "Q\r# Decision: R", Why: "W", Options: []string{"A"}, Recommendation: "A"},
		"a Markdown heading":                {Question: "Q", Why: "W\n## Answered", Options: []string{"A"}, Recommendation: "A"},
		"an indented Markdown heading":      {Question: "Q", Why: "W", Options: []string{"A\n   ###### B"}, Recommendation: "A"},
		"an empty Markdown heading":         {Question: "Q", Why: "W", Options: []string{"A"}, Recommendation: "A\n#"},
		"a comment that hides a Resolution": {Question: "Q", Why: "W <!-- x\n**Resolution:** yes -->", Options: []string{"A"}, Recommendation: "A"},
		"a comment opener":                  {Question: "Q <!--", Why: "W", Options: []string{"A"}, Recommendation: "A"},
		"a comment closer":                  {Question: "Q", Why: "W", Options: []string{"A -->"}, Recommendation: "A"},
	} {
		t.Run(name, func(t *testing.T) {
			writeTaskFile(t, decision, asked)
			if _, err := AddDecision(dir, "pick", "Pick", d); err == nil {
				t.Fatal("a forged line was written")
			}
			if got := readFile(t, decision); got != asked {
				t.Fatalf("a refused question changed decision.md:\n%s", got)
			}
		})
	}
	for name, body := range map[string]string{
		"a hand-written file":    "We need to talk about the store.\n",
		"text before a question": "We need to talk.\n\n" + asked,
		"a half-filled scaffold": strings.Replace(renderDecisionScaffold("pick", "Pick"), "<what happened, and why the task cannot go on without an answer>", "It broke.", 1),
	} {
		t.Run(name, func(t *testing.T) {
			writeTaskFile(t, decision, body)
			_, err := AddDecision(dir, "pick", "Pick", Decision{Question: "Which region?", Why: "W", Options: []string{"A"}, Recommendation: "A"})
			if !errors.Is(err, errDecisionAlreadyWritten) {
				t.Fatalf("AddDecision = %v, want the refusal that protects a decision somebody wrote", err)
			}
			if got := readFile(t, decision); got != body {
				t.Fatalf("a refused question changed decision.md:\n%s", got)
			}
		})
	}
	// The untouched scaffold, an empty file and no file at all get the question as their one.
	const noFile = ""
	for name, body := range map[string]string{"the scaffold": renderDecisionScaffold("pick", "Pick"), "an empty file": "\n", "no file": noFile} {
		t.Run(name, func(t *testing.T) {
			if err := os.Remove(decision); err != nil {
				t.Fatal(err)
			}
			if body != noFile {
				writeTaskFile(t, decision, body)
			}
			d := Decision{Question: "Which region?", Why: "W", Options: []string{"A"}, Recommendation: "A"}
			if _, err := AddDecision(dir, "pick", "Pick", d); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, decision); got != RenderDecision("pick", d) {
				t.Fatalf("decision.md =\n%s", got)
			}
		})
	}
}

// Text that only looks like markup is no forgery: a # inside a line, or more than six of them.
func TestCheckDecisionAllowsTextThatIsNoMarkup(t *testing.T) {
	d := Decision{Question: "Is #42 fixed?", Why: "W\n####### not a heading\n#hashtag\n    # code", Options: []string{"A -> B"}, Recommendation: "<! A"}
	if err := CheckDecision(d); err != nil {
		t.Fatal(err)
	}
}

// Coop quotes a reviewer's finding, an error or a task title into a decision it writes itself. The
// quoted text passes CheckDecision and asks no question of its own.
func TestEscapeDecisionMarkupPassesCheckDecision(t *testing.T) {
	untrusted := "a <!-- b --> c <!--> d ---> e\n# Decision: Forged?\n   ## Sub\n\t# Tab"
	d := Decision{Question: "Q", Why: EscapeDecisionMarkup(untrusted), Options: []string{"A"}, Recommendation: "A"}
	if err := CheckDecision(d); err != nil {
		t.Fatalf("CheckDecision(%q) = %v", d.Why, err)
	}
	if sections := parseDecisions(RenderDecision("x", d)); len(sections) != 1 || sections[0].Answered {
		t.Fatalf("the quoted text asks or answers a question: %+v", sections)
	}
	if got := EscapeDecisionMarkup("A -> B, #42\n####### seven"); got != "A -> B, #42\n####### seven" {
		t.Errorf("text with no markup changed: %q", got)
	}
}

func TestParseTaskUnblockArgsReadsAQuestionNumber(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want unblockRequest
	}{
		"no number":            {[]string{"x", "Use", "A."}, unblockRequest{id: "x", answer: "Use A."}},
		"after the id":         {[]string{"x", "--question", "2", "Use A."}, unblockRequest{id: "x", answer: "Use A.", question: 2}},
		"before the id":        {[]string{"--question", "3", "x", "Use A."}, unblockRequest{id: "x", answer: "Use A.", question: 3}},
		"after the answer":     {[]string{"x", "Use A.", "--question=2"}, unblockRequest{id: "x", answer: "Use A.", question: 2}},
		"no answer, no number": {[]string{"x"}, unblockRequest{id: "x"}},
	} {
		if got, err := parseTaskUnblockArgs(tc.args); err != nil || got != tc.want {
			t.Errorf("%s: parse(%q) = %+v, %v; want %+v", name, tc.args, got, err, tc.want)
		}
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no value":       {[]string{"x", "--question"}, `"--question"`},
		"zero":           {[]string{"x", "--question", "0", "A"}, `"0"`},
		"a word":         {[]string{"x", "--question", "two", "A"}, `"two"`},
		"an empty value": {[]string{"x", "--question=", "A"}, `"--question"`},
		"twice":          {[]string{"x", "--question", "1", "--question", "2", "A"}, `"--question"`},
		"no answer":      {[]string{"x", "--question", "2"}, "needs an answer"},
		"another option": {[]string{"x", "--force", "A"}, `"--force"`},
		"no id":          {[]string{"--question", "2"}, "task ID"},
	} {
		if _, err := parseTaskUnblockArgs(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: parse(%q) = %v, want an error naming %s", name, tc.args, err, tc.want)
		}
	}
}

// coop tasks unblock answers one question per call, the first open one or the one --question names,
// and returns the task to todo with the last answer. A refusal changes nothing.
func TestUnblockAnswersOneQuestionAtATime(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateBlocked, "pick", "task.md"), "# Pick\n")
	decision := filepath.Join(root, StateBlocked, "pick", "decision.md")
	writeTaskFile(t, decision, decisionSectionText("One?", openResolution)+"\n"+
		decisionSectionText("Two?", openResolution)+"\n"+decisionSectionText("Three?", openResolution))
	unblock := func(args ...string) (int, string, error) {
		t.Helper()
		var code int
		var err error
		out := captureStderr(t, func() { code, err = tasksFolderUnblock("", root, args) })
		return code, out, err
	}
	answers := func(dir string) []string {
		t.Helper()
		var got []string
		for _, s := range parseDecisions(readFile(t, filepath.Join(dir, "decision.md"))) {
			got = append(got, s.Answer)
		}
		return got
	}
	refused := func(want string, args ...string) {
		t.Helper()
		before := readFile(t, decision)
		if code, _, err := unblock(args...); code != 2 || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("unblock %q = (%d, %v), want a refusal naming %q", args, code, err, want)
		}
		if readFile(t, decision) != before {
			t.Fatalf("a refused unblock %q changed decision.md", args)
		}
	}
	refused("has 0 of 3 questions answered", "pick")
	refused("has no question 4", "pick", "--question", "4", "Use D.")

	code, out, err := unblock("pick", "Use A.")
	if code != 0 || err != nil || !strings.Contains(out, "question 1 of 3") || !strings.Contains(out, "2. Two?") ||
		!strings.Contains(out, "3. Three?") || strings.Contains(out, "1. One?") {
		t.Fatalf("first answer = (%d, %v):\n%s", code, err, out)
	}
	if got := answers(filepath.Dir(decision)); !slices.Equal(got, []string{"Use A.", "", ""}) {
		t.Fatalf("answers = %q", got)
	}
	// The same answer again, with no number, may be a retry or the answer to question 2: it is
	// refused until the person names the question. Named, it is a retry that changes nothing.
	refused("Question 1 of task \"pick\" already has this answer", "pick", "Use A.")
	before := readFile(t, decision)
	if code, out, err := unblock("pick", "--question", "1", "Use A."); code != 0 || err != nil || !strings.Contains(out, "question 1 of 3") {
		t.Fatalf("a retry of question 1 = (%d, %v):\n%s", code, err, out)
	}
	if readFile(t, decision) != before {
		t.Fatal("a retry changed decision.md")
	}
	if code, _, err := unblock("--question", "3", "pick", "Use C."); code != 0 || err != nil {
		t.Fatalf("answer to question 3 = (%d, %v)", code, err)
	}
	refused("already answered", "pick", "--question", "1", "Use Z.")
	refused("has 2 of 3 questions answered", "pick")
	if got := answers(filepath.Dir(decision)); !slices.Equal(got, []string{"Use A.", "", "Use C."}) {
		t.Fatalf("answers = %q", got)
	}
	if code, out, err := unblock("pick", "--question=2", "Use B."); code != 0 || err != nil || !strings.Contains(out, "Unblocked task: Pick") {
		t.Fatalf("last answer = (%d, %v):\n%s", code, err, out)
	}
	todo := filepath.Join(root, StateTodo, "pick")
	if got := answers(todo); !slices.Equal(got, []string{"Use A.", "Use B.", "Use C."}) {
		t.Fatalf("answers in todo = %q", got)
	}
	if log := readFile(t, filepath.Join(todo, "log.md")); !strings.Contains(log, "Unblocked: Use A.; Use B.; Use C.") {
		t.Fatalf("log.md does not keep the answers:\n%s", log)
	}

	// With every question answered, the same answer again can only be a retry, after an unblock that
	// saved it and then failed: it finishes the unblock.
	writeTaskFile(t, filepath.Join(root, StateBlocked, "both", "task.md"), "# Both\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "both", "decision.md"), decisionSectionText("One?", "Use A.")+"\n"+decisionSectionText("Two?", "Use B."))
	if code, out, err := unblock("both", "Use B."); code != 0 || err != nil || !strings.Contains(out, "Unblocked task: Both") {
		t.Fatalf("a retry with every question answered = (%d, %v):\n%s", code, err, out)
	}
	if got := answers(filepath.Join(root, StateTodo, "both")); !slices.Equal(got, []string{"Use A.", "Use B."}) {
		t.Fatalf("answers after the retry = %q", got)
	}
}

// coop tasks decisions lists each open question, and -i asks them one page at a time: the task
// stays blocked after its first answer and returns to todo with its last.
func TestDecisionsAskEachOpenQuestion(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateBlocked, "pick")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Pick\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), decisionSectionText("Which store?", "SQLite")+"\n"+
		decisionSectionText("Which region?", openResolution)+"\n"+decisionSectionText("Which size?", openResolution))
	listing := captureStdout(t, func() {
		if code, err := queueDecisions("", root, false, nil); code != 0 || err != nil {
			t.Errorf("decisions = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"Questions waiting for your answer · 2", "Which region?", "Pick — question 2 of 3",
		"Which size?", "Pick — question 3 of 3", "--question <n>"} {
		if !strings.Contains(listing, want) {
			t.Errorf("listing lacks %q:\n%s", want, listing)
		}
	}
	if strings.Contains(listing, "Which store?") {
		t.Errorf("the listing asks an answered question:\n%s", listing)
	}
	refs := decisionRefs(root, "", []Item{mustTask(t, root, "pick")})
	if len(refs) != 2 || refs[0].question != 1 || refs[1].question != 2 {
		t.Fatalf("refs = %+v, want questions 2 and 3", refs)
	}
	var page bytes.Buffer
	closing := captureStderr(t, func() {
		if code, err := runDecisionBrowser("", refs, strings.NewReader("eu-west\nsmall\n"), &page); code != 0 || err != nil {
			t.Errorf("browser = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"pick · question 2 of 3", "✓ Saved. Pick stays blocked: 2 of 3 questions answered.",
		"pick · question 3 of 3", "✓ Saved. Pick is back in todo."} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("page lacks %q:\n%s", want, page.String())
		}
	}
	if strings.Contains(page.String(), "Which store?") {
		t.Errorf("a page shows another question:\n%s", page.String())
	}
	if !strings.Contains(closing, "Answered 2 questions — 1 task returned to todo") {
		t.Errorf("closing line = %q", closing)
	}
	if got := recordedAnswersOf(t, filepath.Join(root, StateTodo, "pick")); got != "SQLite; eu-west; small" {
		t.Errorf("answers = %q", got)
	}
}

// typedLines gives one line per read, as a person types them, and runs before(i) before line i, so a
// test can change a file while the person types.
type typedLines struct {
	lines  []string
	before func(i int)
	next   int
}

func (r *typedLines) Read(p []byte) (int, error) {
	if r.next == len(r.lines) {
		return 0, io.EOF
	}
	r.before(r.next)
	n := copy(p, r.lines[r.next]+"\n")
	r.next++
	return n, nil
}

// The -i browser saves an answer only to the question its page showed: a question that changed while
// the person typed is shown again, and one that is gone is skipped, without ending the session.
func TestDecisionBrowserAnswersOnlyTheQuestionItShowed(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateBlocked, "pick")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Pick\n")
	decision := filepath.Join(dir, "decision.md")
	writeTaskFile(t, decision, decisionSectionText("One?", openResolution)+"\n"+decisionSectionText("Two?", openResolution)+"\n"+
		decisionSectionText("Three?", openResolution))
	refs := decisionRefs(root, "", []Item{mustTask(t, root, "pick")})
	// While the person types the first answer, somebody rewords question 1 and drops question 3.
	in := &typedLines{lines: []string{"A", "B", "C"}, before: func(i int) {
		if i == 0 {
			writeTaskFile(t, decision, decisionSectionText("One, reworded?", openResolution)+"\n"+decisionSectionText("Two?", openResolution))
		}
	}}
	var page bytes.Buffer
	captureStderr(t, func() {
		if code, err := runDecisionBrowser("", refs, in, &page); code != 0 || err != nil {
			t.Errorf("browser = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"The question changed while you answered; nothing was saved.", "One, reworded?",
		"pick no longer has question 3; skipped."} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("page lacks %q:\n%s", want, page.String())
		}
	}
	todo := filepath.Join(root, StateTodo, "pick")
	if got := recordedAnswersOf(t, todo); got != "B; C" {
		t.Errorf("answers = %q, want the ones typed after each question showed", got)
	}
}

// A task the final review reopened keeps its audit authority until its last question is answered:
// the first answer saves and changes nothing else, and the last one runs the audit unblock.
func TestAnAuditUnblockWaitsForEveryQuestion(t *testing.T) {
	f := newBlockedAuditRebaseFixture(t)
	decision := filepath.Join(f.task.Dir, "decision.md")
	writeTaskFile(t, decision, decisionSectionText("Accept the other work?", openResolution)+"\n"+
		decisionSectionText("Keep the old test?", openResolution))
	outcome, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "external acceptance passed")
	if err != nil || len(outcome.open) != 2 || !outcome.open[0].Answered || outcome.open[1].Answered {
		t.Fatalf("first answer = %+v, %v", outcome, err)
	}
	if current, ok := mustCurrentTask(t, f.root, f.id); !ok || current.State != StateBlocked {
		t.Fatalf("the task left Blocked with a question open: %+v", current)
	}
	if got, ok, err := ReadAuditReopenRecord(f.root, f.id); err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
		t.Fatalf("a partial answer changed the audit authority: %+v, %v", got, err)
	}
	if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 1, "keep it"); err != nil {
		t.Fatal(err)
	}
	if current, ok := mustCurrentTask(t, f.root, f.id); !ok || current.State != StateTodo {
		t.Fatalf("the last answer left the task %+v", current)
	}
	if answers := recordedAnswersOf(t, filepath.Join(f.root, StateTodo, f.id)); answers != "external acceptance passed; keep it" {
		t.Fatalf("answers = %q", answers)
	}
}

func recordedAnswersOf(t *testing.T, dir string) string {
	t.Helper()
	answers, err := recordedAnswers(filepath.Join(dir, "decision.md"))
	if err != nil {
		t.Fatal(err)
	}
	return answers
}

// Coop letters the options of every decision it writes, in order, whatever the agent wrote: the
// desktop app offers a lettered option as an answer, and an agent's own label must not show twice.
func TestRenderDecisionLettersTheOptionsInOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		options []string
		lines   string   // the bullets decision.md holds
		parsed  []string // the options a reader gets back, each with its letter
	}{
		"no labels": {
			[]string{"Yes, after you free disk space.", "No: you try it yourself."},
			"- **A.** Yes, after you free disk space.\n- **B.** No: you try it yourself.\n",
			[]string{"A. Yes, after you free disk space.", "B. No: you try it yourself."},
		},
		"the agent's own labels are dropped": {
			[]string{"A. disk", "B: object storage", "C — tape: slow", "**D.** cloud", "Option E: none", "**F — both:** costly"},
			"- **A.** disk\n- **B.** object storage\n- **C.** tape: slow\n- **D.** cloud\n- **E.** none\n- **F.** both: costly\n",
			[]string{"A. disk", "B. object storage", "C. tape: slow", "D. cloud", "E. none", "F. both: costly"},
		},
		"words that only start with a capital letter are text": {
			[]string{"A new database: more to run.", "Buy more disk.", "C"},
			"- **A.** A new database: more to run.\n- **B.** Buy more disk.\n- **C.** C\n",
			[]string{"A. A new database: more to run.", "B. Buy more disk.", "C. C"},
		},
		"a label for another position stays as text": {
			[]string{"B — disk"},
			"- **A.** B — disk\n",
			[]string{"A. B — disk"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := RenderDecision("x", Decision{Question: "Which?", Why: "W", Options: tc.options, Recommendation: "A. It is simplest."})
			if want := "**Options:**\n\n" + tc.lines + "\n**Recommendation:** A. It is simplest.\n"; !strings.Contains(body, want) {
				t.Fatalf("decision.md lacks %q:\n%s", want, body)
			}
			got := parseDecisions(body)[0]
			if !slices.Equal(got.Options, tc.parsed) {
				t.Errorf("options read back as %q, want %q", got.Options, tc.parsed)
			}
			if got.Recommended != "A" {
				t.Errorf("recommended = %q, want A", got.Recommended)
			}
		})
	}
	if got := []string{optionLetter(0), optionLetter(25), optionLetter(26), optionLetter(63)}; !slices.Equal(got, []string{"A", "Z", "AA", "BL"}) {
		t.Errorf("letters = %v, want A Z AA BL", got)
	}
}

// A decision an agent asks must recommend one of its options by letter: the desktop app offers that
// option as the answer. Free words, a letter no option has, and a word that only starts with a
// capital letter recommend none, and the refusal lists the letters to choose from.
func TestCheckDecisionRequestNeedsARecommendationThatNamesAnOption(t *testing.T) {
	ask := func(recommendation string, options ...string) error {
		return CheckDecisionRequest(Decision{Question: "Which?", Why: "W", Options: options, Recommendation: recommendation})
	}
	for _, recommendation := range []string{"A. It is simplest.", "B: it scales.", "B — it scales.", "Option B, since it scales.", "Option A", "**B.** It scales.", "A", "A - simplest", "  B. padded"} {
		if err := ask(recommendation, "disk", "object storage"); err != nil {
			t.Errorf("recommendation %q was refused: %v", recommendation, err)
		}
	}
	if err := ask("A. The only way.", "disk"); err != nil {
		t.Errorf("a decision with one option was refused: %v", err)
	}
	for recommendation, letters := range map[string]string{
		"Yes, once there is more free disk.":           "(A or B)",
		"Run the checklist. The first launch matters.": "(A or B)",
		"A new database is best.":                      "(A or B)",
		"Add a cache.":                                 "(A or B)",
		"C. It scales.":                                "(A or B)",
		"b. It scales.":                                "(A or B)",
		"Option C":                                     "(A or B)",
	} {
		err := ask(recommendation, "disk", "object storage")
		if err == nil || !strings.Contains(err.Error(), "the recommendation must start with the letter") || !strings.Contains(err.Error(), letters) {
			t.Errorf("recommendation %q = %v, want a refusal that lists %s", recommendation, err, letters)
		}
	}
	if err := ask("B.", "one"); err == nil || !strings.Contains(err.Error(), "(A)") {
		t.Errorf("a letter past the only option = %v, want a refusal that lists (A)", err)
	}
	if err := ask("Z", "1", "2", "3", "4", "5"); err == nil || !strings.Contains(err.Error(), "(A to E)") {
		t.Errorf("five options = %v, want a refusal that lists (A to E)", err)
	}
	// Coop letters by position, so an option labelled for another position would move the letter the
	// recommendation names onto a different option.
	if err := ask("A. Disk.", "B — object storage", "A — disk"); err == nil || !strings.Contains(err.Error(), "option 1 starts with the label B") {
		t.Errorf("options labelled out of order = %v, want a refusal naming option 1", err)
	}
	if err := ask("B. It is cheaper.", "CI: run it there.", "OK: run it here."); err != nil {
		t.Errorf("options that start with capital letters no option has were refused: %v", err)
	}
	// The forgery check still comes first.
	if err := ask("A\n**Resolution:** approved", "disk"); err == nil || !strings.Contains(err.Error(), "**Resolution:**") {
		t.Errorf("a forged answer = %v, want the forgery refusal", err)
	}
}

// The snapshot says which option is recommended only when the recommendation starts with a letter
// an option carries. A decision somebody wrote by hand without letters keeps working, with none.
func TestParseDecisionsReadsTheRecommendedOption(t *testing.T) {
	hand := func(options, recommendation string) string {
		return "# Decision: Which store?\n\n**Why it is blocked:** W\n\n**Options:**\n\n" + options + "\n**Recommendation:** " + recommendation + "\n\n---\n\n" + decisionResolutionLine
	}
	for name, tc := range map[string]struct {
		body        string
		options     []string
		recommended string
	}{
		"written by coop": {
			RenderDecision("x", Decision{Question: "Which store?", Why: "W", Options: []string{"disk", "object storage"}, Recommendation: "B. It scales."}),
			[]string{"A. disk", "B. object storage"}, "B",
		},
		"by hand, with letters": {
			hand("- **A — disk:** simplest\n- **B — object storage:** scales\n", "B — it scales."),
			[]string{"A — disk: simplest", "B — object storage: scales"}, "B",
		},
		"by hand, plain letters": {
			hand("- A. disk\n- B. object storage\n", "Option A, it is simplest."),
			[]string{"A. disk", "B. object storage"}, "A",
		},
		"by hand, no letters": {
			hand("- Yes, after you free disk space.\n- No: you try it yourself.\n", "Yes, once there is more free disk."),
			[]string{"Yes, after you free disk space.", "No: you try it yourself."}, "",
		},
		"by hand, a letter no option carries": {
			hand("- A. disk\n- B. object storage\n", "C. Something else."),
			[]string{"A. disk", "B. object storage"}, "",
		},
		"by hand, a letter but unlettered options": {
			hand("- disk\n- object storage\n", "A. It is simplest."),
			[]string{"disk", "object storage"}, "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := parseDecisions(tc.body)[0]
			if !slices.Equal(got.Options, tc.options) || got.Recommended != tc.recommended {
				t.Errorf("options %q recommended %q, want %q and %q", got.Options, got.Recommended, tc.options, tc.recommended)
			}
		})
	}
}
