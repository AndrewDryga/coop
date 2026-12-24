package tasks

import (
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

// A blocked task's decision.md asks one or more questions, each its own "# Decision:" section with
// its own Resolution line, and the task returns to todo only once every one has an answer. Every
// reader goes through parseDecisions, so whether a question is answered, what the answer is, and
// whether the task as a whole is answered never disagree between commands.

// decisionHeading opens a question's section; the question follows it on the same line.
const decisionHeading = "# Decision:"

// decisionSection is one question of a decision.md, with the byte ranges a writer needs to change
// its answer and nothing else.
type decisionSection struct {
	snapshotKey string
	TaskDecision
	digest     string // question and context, excluding its answer
	headed     bool   // it starts at a "# Decision:" heading; a file without one is one section
	start, end int    // the section's bytes in the body
	resolution [2]int // its Resolution line or block, without the newline; [0] is -1 when it has none
}

// utf8BOM is the byte order mark an editor may write first; it is no part of the first line.
const utf8BOM = "\uFEFF"

// parseDecisions splits a decision.md body into its questions, in file order, and always returns at
// least one. A section starts at a line that begins with "# Decision:" and ends before the next such
// line. A body with no heading at all, an empty one included, is one section made of the whole
// body. A section's first Resolution line holds its answer (decisionAnswer). A leading byte order
// mark is skipped.
//
// Text before the first heading belongs to no question when it is only HTML comments and blank
// lines, such as the comment that says how to answer. Any other text there is a question of its
// own, without a heading, open until its own Resolution line holds an answer: text nobody reads as a
// question must not let the task read as answered, and a Resolution line there answers none of the
// questions after it.
//
// An HTML comment is hidden when the file is rendered, so a Resolution line inside one is no answer.
// A heading inside one still starts a question: a "<!--" left open in one question's text must not
// hide the questions after it and let the task read as answered.
//
// The parse is linear in the size of the body: a box writes the file, and each command reads it.
func parseDecisions(body string) []decisionSection {
	start := 0
	if strings.HasPrefix(body, utf8BOM) {
		start = len(utf8BOM)
	}
	lines := decisionLines(body, start)
	comments := &commentCursor{ranges: htmlCommentRanges(body)}
	var headings []int
	for i, line := range lines {
		if strings.HasPrefix(body[line[0]:line[1]], decisionHeading) {
			headings = append(headings, i)
		}
	}
	var sections []decisionSection
	if len(headings) == 0 {
		sections = append(sections, readDecisionSection(body, lines, comments, false, start, len(body)))
	} else if first := lines[headings[0]][0]; strings.TrimSpace(withoutHTMLComments(body[start:first])) != "" {
		sections = append(sections, readDecisionSection(body, lines[:headings[0]], comments, false, start, first))
	}
	for n, first := range headings {
		last, end := len(lines), len(body)
		if n+1 < len(headings) {
			last = headings[n+1]
			end = lines[last][0]
		}
		sections = append(sections, readDecisionSection(body, lines[first:last], comments, true, lines[first][0], end))
	}
	if len(sections) == 1 {
		// A single-question panel also displays hand-written notes from the
		// file. Bind those exact bytes to the status the desktop received.
		sections[0].snapshotKey = textDigest(body)
	}
	return sections
}

// readDecisionSection reads one section: its question, the text after its "**Why it is blocked:**"
// and "**Recommendation:**" labels up to the next label, the bullets under "**Options:**", the letter
// the recommendation starts with when an option carries that letter, and its first Resolution line.
// Text after the Resolution line or quoted block belongs to no field: Coop files earlier decisions there
// (writeStaleAuditReopenDecision). Multi-line text is joined into one line. The sections of one body
// are read in file order, which the comment cursor relies on.
func readDecisionSection(body string, lines [][2]int, comments *commentCursor, headed bool, start, end int) decisionSection {
	s := decisionSection{headed: headed, start: start, end: end, resolution: [2]int{-1, -1}}
	field := ""
	var why, recommendation []string
	var options [][]string // each option's lines, joined once at the end
	for i, line := range lines {
		raw := body[line[0]:line[1]]
		if i == 0 && headed {
			s.Question = strings.TrimSpace(strings.TrimPrefix(raw, decisionHeading))
			continue
		}
		if comments.inside(line[0]) {
			continue
		}
		if s.resolution[0] >= 0 {
			continue
		}
		if rest, ok := strings.CutPrefix(raw, decisionResolutionPrefix); ok {
			s.resolution = line
			if strings.TrimSpace(rest) == answerBlockStart {
				s.Answer, s.resolution[1] = readAnswerBlock(body, lines[i+1:], line[1])
			} else {
				s.Answer = decisionAnswer(rest)
			}
			s.Answered = s.Answer != ""
			continue
		}
		text := strings.TrimSpace(withoutHTMLComments(raw))
		if bullet, label, rest, ok := markdownLabel(text); ok && bullet == "" {
			field, rest = label, strings.TrimSpace(rest)
			switch {
			case rest == "":
			case field == "Why it is blocked:":
				why = append(why, rest)
			case field == "Recommendation:":
				recommendation = append(recommendation, rest)
			case field == "Options:":
				options = append(options, []string{rest})
			}
			continue
		}
		switch {
		case text == "":
		case text == "---":
			field = ""
		case field == "Why it is blocked:":
			why = append(why, text)
		case field == "Recommendation:":
			recommendation = append(recommendation, text)
		case field == "Options:":
			if option, ok := decisionOption(text); ok {
				options = append(options, []string{option})
			} else if n := len(options); n > 0 {
				options[n-1] = append(options[n-1], text)
			}
		}
	}
	s.Why = strings.Join(why, " ")
	s.Recommendation = strings.Join(recommendation, " ")
	s.Options = make([]string, len(options))
	var letters []string
	for i, parts := range options {
		s.Options[i] = strings.Join(parts, " ")
		if letter, _, ok := optionLabel(s.Options[i]); ok {
			letters = append(letters, letter)
		}
	}
	s.Recommended = recommendedOption(s.Recommendation, letters)
	s.digest = decisionSectionDigest(body, s)
	s.snapshotKey = s.digest
	return s
}

// decisionOption is the text of an option's bullet line, with a leading bold label written as plain
// text: "- **A.** disk" reads "A. disk", and "- **A — disk:** simplest" reads "A — disk: simplest".
// The letter stays in the text, so an answer taken from an option names the choice by itself.
func decisionOption(line string) (string, bool) {
	if bullet, label, rest, ok := markdownLabel(line); ok && bullet != "" {
		return strings.TrimSpace(label + rest), true
	}
	for _, bullet := range []string{"- ", "* "} {
		if text, ok := strings.CutPrefix(line, bullet); ok {
			return strings.TrimSpace(text), true
		}
	}
	return "", false
}

// Quote every line of a pasted answer so copied headings and labels stay text.
// The explicit end keeps a partial write from confirming just the first lines.
// An older reader sees an unanswered question. Single-line files stay unchanged.
const (
	answerBlockStart = "<!-- coop:answer -->"
	answerBlockEnd   = "<!-- /coop:answer -->"
)

func readAnswerBlock(body string, lines [][2]int, start int) (string, int) {
	var text []string
	end := start
	for _, line := range lines {
		raw := strings.TrimSuffix(body[line[0]:line[1]], "\r")
		if raw == answerBlockEnd {
			answer := strings.TrimSpace(strings.Join(text, "\n"))
			if resolutionIsAnswer(answer) {
				return answer, line[1]
			}
			return "", line[1]
		}
		value, ok := strings.CutPrefix(raw, "> ")
		if !ok && raw != ">" {
			break
		}
		end = line[1]
		text = append(text, html.UnescapeString(value))
	}
	return "", end
}

// decisionAnswer is the answer on a Resolution line after its label, or "" when the line holds none
// (resolutionIsAnswer). The scaffold's comment is invisible when rendered, so an answer may sit on
// either side of it.
func decisionAnswer(rest string) string {
	if r := strings.TrimSpace(withoutHTMLComments(rest)); resolutionIsAnswer(r) {
		return r
	}
	return ""
}

// decisionLines is the byte range of each line of body from start on, without its newline.
func decisionLines(body string, start int) [][2]int {
	var lines [][2]int
	for start < len(body) {
		n := strings.IndexByte(body[start:], '\n')
		if n < 0 {
			lines = append(lines, [2]int{start, len(body)})
			break
		}
		lines = append(lines, [2]int{start, start + n})
		start += n + 1
	}
	return lines
}

// htmlCommentRanges is the byte range of each closed HTML comment in body. An unclosed "<!--" opens
// none, as withoutHTMLComments reads it: a hand edit that drops a "-->" must not hide every answer
// after it.
func htmlCommentRanges(body string) [][2]int {
	var ranges [][2]int
	for off := 0; ; {
		open := strings.Index(body[off:], "<!--")
		if open < 0 {
			return ranges
		}
		start := off + open
		closing := strings.Index(body[start+len("<!--"):], "-->")
		if closing < 0 {
			return ranges
		}
		off = start + len("<!--") + closing + len("-->")
		ranges = append(ranges, [2]int{start, off})
	}
}

// commentCursor answers, for line starts given in increasing order, whether each starts inside one
// of a body's comments. It moves one index forward through the comments, which htmlCommentRanges
// returns in order and without overlap, so a whole parse looks at each comment once.
type commentCursor struct {
	ranges [][2]int
	next   int
}

// inside reports whether a line starting at off starts inside a comment.
func (c *commentCursor) inside(off int) bool {
	for c.next < len(c.ranges) && c.ranges[c.next][1] <= off {
		c.next++
	}
	return c.next < len(c.ranges) && c.ranges[c.next][0] < off
}

// allAnswered reports whether every question has an answer: the bar for a blocked task to return to
// todo, in coop tasks unblock, the loop's preflight, lint and every listing.
func allAnswered(sections []decisionSection) bool {
	for _, s := range sections {
		if !s.Answered {
			return false
		}
	}
	return len(sections) > 0
}

// answeredCount is how many of the questions have an answer.
func answeredCount(sections []decisionSection) int {
	n := 0
	for _, s := range sections {
		if s.Answered {
			n++
		}
	}
	return n
}

// Keep a pasted answer in a single log or CLI row without joining words.
func answerLine(answer string) string {
	return strings.ReplaceAll(strings.ReplaceAll(answer, "\r", " "), "\n", " ")
}

// joinedAnswers is the answers the questions hold, in file order, on one line: the form a log note
// or a message quotes. "" when none is answered.
func joinedAnswers(sections []decisionSection) string {
	var answers []string
	for _, s := range sections {
		if s.Answered {
			answers = append(answers, answerLine(s.Answer))
		}
	}
	return strings.Join(answers, "; ")
}

// repeatedAnswer finds the question (0-based) that already holds answer, for an answer given without
// a question number. With no question open it can only be a retry of that question (retry). While one
// is open it may as well be the answer to the open one, so coop tasks unblock and a box's
// tasks_unblock both refuse it and ask which question it is for. ok is false when no question holds
// the answer.
func repeatedAnswer(sections []decisionSection, answer string) (i int, retry, ok bool) {
	i = slices.IndexFunc(sections, func(s decisionSection) bool { return s.Answered && s.Answer == answer })
	return i, i >= 0 && allAnswered(sections), i >= 0
}

// withAnswer is body with answer on the Resolution line of its question s, or on a Resolution line
// added at the end of s when it has none. No byte outside s changes: a person may be writing another
// answer in the same file.
func withAnswer(body string, s decisionSection, answer string) string {
	line := decisionResolutionPrefix + " " + answer
	if strings.Contains(answer, "\n") {
		quoted := strings.ReplaceAll(html.EscapeString(answer), "\n", "\n> ")
		line = decisionResolutionPrefix + " " + answerBlockStart + "\n> " + quoted + "\n" + answerBlockEnd
	}
	if s.resolution[0] >= 0 {
		out := body[:s.resolution[0]] + line + body[s.resolution[1]:]
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		return out
	}
	section := strings.TrimRight(body[s.start:s.end], "\n")
	added := line + "\n"
	if strings.TrimSpace(section) != "" {
		added = section + "\n\n" + added
	}
	if s.end < len(body) {
		added += "\n" // the blank line before the next question's heading
	}
	return body[:s.start] + added + body[s.end:]
}

// revision includes a previous answer, so a concurrent reply is not silently
// overwritten while the person is typing. The registry binds its source separately.
func (s decisionSection) revision() string {
	if !s.Answered {
		return s.digest
	}
	return s.digest + ":" + textDigest(s.Answer)
}

// errDecisionChanged refuses an answer whose question is no longer the one the person answered.
var errDecisionChanged = errors.New("the question changed before the answer was saved")

// recordAnswer writes a person's answer to question i (0-based) of the decision.md at decPath, through
// the task folder's handle. asked is the digest of the question as the person saw it: when question i asks
// something else now, or is gone, nothing is written (errDecisionChanged), since another writer may
// have changed the file since it was read. A question that already holds answer is left as it is. A
// missing decision.md is created holding the answer alone.
//
// decPath is the decision.md of task id in the queue root, and origin is who gave the answer. The
// host-only record notes it first (noteDecisionAnswers): a record of an answer the file then failed
// to take confirms nothing the person did not say. The caller holds the task's owner lock
// (recordAnswerLocked takes it).
func recordAnswer(root, id, decPath string, i int, asked, answer string, origin answerOrigin) error {
	taskRoot, err := OpenTaskMetadataRoot(filepath.Dir(decPath))
	if err != nil {
		return err
	}
	defer taskRoot.Close()
	name := filepath.Base(decPath)
	body, _, err := readOptionalTaskMetadataFile(taskRoot, name)
	if err != nil {
		return err
	}
	sections := parseDecisions(string(body))
	if i < 0 || i >= len(sections) || sections[i].revision() != asked {
		return fmt.Errorf("%w: %s no longer asks question %d as it did", errDecisionChanged, ui.SafeInline(displayPath(decPath)), i+1)
	}
	written := string(body)
	if s := sections[i]; !s.Answered || s.Answer != answer {
		written = withAnswer(written, s, answer)
	}
	// The record names the question and the answer as the file will read once written: an answer
	// with an HTML comment in it reads back without the comment, and must still match its record.
	if after := parseDecisions(written); i < len(after) && after[i].Answered {
		noted := []answeredQuestion{{section: after[i].digest, answer: after[i].Answer}}
		if err := noteDecisionAnswers(root, id, noted, origin, decisionPathBlocked(decPath), time.Now()); err != nil {
			return err
		}
	}
	if written == string(body) {
		return nil
	}
	return AtomicWriteTaskFile(taskRoot, name, []byte(written))
}

// recordAnswerLocked is recordAnswer under the task's owner lock, for a caller that does not hold
// it: the lock serializes the host record's read-modify-write with every other answer and move.
func recordAnswerLocked(root, id, decPath string, i int, asked, answer string, origin answerOrigin) error {
	owner, err := lockTaskOwner(root, id)
	if err != nil {
		return err
	}
	return errors.Join(recordAnswer(root, id, decPath, i, asked, answer, origin), owner.Close())
}

// readDecisionSections parses the decision.md at decPath; a missing one reads as one open question.
func readDecisionSections(decPath string) ([]decisionSection, error) {
	body, _, err := readOptionalTaskMetadataPath(decPath)
	if err != nil {
		return nil, err
	}
	return parseDecisions(string(body)), nil
}

// decisionResolved reports whether the decision.md at decPath answers every question it asks. lint
// uses it: an answered decision rides along on an unblocked (todo) task as its audit trail, but an
// open one on a non-blocked task is the inconsistency to flag.
func decisionResolved(decPath string) (bool, error) {
	sections, err := readDecisionSections(decPath)
	return err == nil && allAnswered(sections), err
}

// recordedAnswers is the answers in the decision.md at decPath, joined in file order (joinedAnswers),
// or "" when it holds none.
func recordedAnswers(decPath string) (string, error) {
	sections, err := readDecisionSections(decPath)
	if err != nil {
		return "", err
	}
	return joinedAnswers(sections), nil
}

// DecisionAnswered reports whether a task's decision.md answers every question it asks, the bar coop
// tasks unblock and the loop's preflight apply, read through the bounded metadata reader.
func DecisionAnswered(taskDir string) (bool, error) {
	return decisionResolved(filepath.Join(taskDir, "decision.md"))
}

// TaskDecisions reads a task's decision.md through the bounded metadata reader: each question in file
// order, with the person's answer to it. A task without a decision.md has none. The texts are as the
// file writes them; a caller that prints them sanitizes them.
func TaskDecisions(taskDir string) ([]TaskDecision, error) {
	body, exists, err := readOptionalTaskMetadataPath(filepath.Join(taskDir, "decision.md"))
	if err != nil || !exists {
		return nil, err
	}
	sections := parseDecisions(string(body))
	decisions := make([]TaskDecision, len(sections))
	for i, s := range sections {
		decisions[i] = s.TaskDecision
	}
	return decisions, nil
}

// DecisionAdded is where AddDecision left a question: its number in decision.md, of how many, and the
// answers of an answered set it filed in log.md first ("" when it filed none).
type DecisionAdded struct {
	Number, Total  int
	EarlierAnswers string
}

// AddDecision asks d in a task's decision.md, as coop tasks block and a box's tasks_block do. A task
// can wait on several questions, and it is answered only when every one is, so:
//
//   - a missing or empty file, or the untouched scaffold, gets d as its one question;
//   - a file whose every question is answered goes into log.md, whole, and d replaces it
//     (ReplaceDecision), as a new round of questions;
//   - a file with an open question that already asks d's question, answered or not, is left as it
//     is, so a retry changes nothing;
//   - a file with an open question gets d appended after its last section, and none of the bytes
//     already there change, since a person may be writing an answer in them;
//   - a file somebody wrote with no "# Decision:" heading, or a scaffold half filled in, is refused
//     (errDecisionAlreadyWritten): appending to it would ask a question nobody finished writing.
func AddDecision(taskDir, id, title string, d Decision) (DecisionAdded, error) {
	if err := CheckDecision(d); err != nil {
		return DecisionAdded{}, err
	}
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return DecisionAdded{}, err
	}
	defer root.Close()
	body, exists, err := readOptionalTaskMetadataFile(root, "decision.md")
	if err != nil {
		return DecisionAdded{}, err
	}
	existing := string(body)
	if !exists || strings.TrimSpace(existing) == "" || existing == renderDecisionScaffold(id, title) {
		return DecisionAdded{Number: 1, Total: 1}, AtomicWriteTaskFile(root, "decision.md", []byte(RenderDecision(id, d)))
	}
	sections := parseDecisions(existing)
	if allAnswered(sections) {
		return DecisionAdded{Number: 1, Total: 1, EarlierAnswers: joinedAnswers(sections)}, ReplaceDecision(taskDir, id, title, d)
	}
	if !sections[0].headed || decisionUnwritten(existing) {
		return DecisionAdded{}, fmt.Errorf("%w — edit %s instead", errDecisionAlreadyWritten, ui.SafeInline(displayPath(filepath.Join(taskDir, "decision.md"))))
	}
	for i, s := range sections {
		if s.Question == strings.TrimSpace(d.Question) { // the parser trims the question it reads
			return DecisionAdded{Number: i + 1, Total: len(sections)}, nil
		}
	}
	if !strings.HasSuffix(existing, "\n") {
		existing += "\n"
	}
	existing += "\n" + renderDecisionSection(id, d)
	return DecisionAdded{Number: len(sections) + 1, Total: len(sections) + 1}, AtomicWriteTaskFile(root, "decision.md", []byte(existing))
}
