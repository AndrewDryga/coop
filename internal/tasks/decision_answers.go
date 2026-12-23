package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"
)

// Where an answer in a decision.md came from. A box mounts the task folder writable, so the file
// alone cannot say who wrote a Resolution line. Every answer co:op itself saves is also noted in a
// host-only record in the task-authority registry, which no box mounts (as feedback.go keeps a
// person's feedback), and a reader compares the file with that record. An answer the record does not
// hold may be a person's hand edit or a box's write: the file cannot tell them apart.

// AnswerSource says how an answer reached decision.md.
type AnswerSource string

const (
	// AnswerFromFile is an answer only the file holds: co:op did not save it.
	AnswerFromFile AnswerSource = ""
	// AnswerFromHost is an answer a person gave on the host: coop tasks unblock, or decisions -i.
	AnswerFromHost AnswerSource = "host"
	// AnswerFromSession is an answer an interactive session's agent passed on with tasks_unblock.
	AnswerFromSession AnswerSource = "session"
)

const (
	decisionAnswerVersion = 1
	// decisionAnswerLimit keeps the record bounded; the oldest answers go first.
	decisionAnswerLimit = 64
)

// decisionAnswerEntry is one saved answer: the question it answered, as a digest of the question's
// whole section without its Resolution line, and a digest of the answer. An answer copied under
// another question, or a question whose text changed after the answer, matches no entry.
type decisionAnswerEntry struct {
	Section string       `json:"section_sha256"`
	Answer  string       `json:"answer_sha256"`
	Source  AnswerSource `json:"source"`
	// Session names the session that passed the answer on, for AnswerFromSession.
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at"`
}

type decisionAnswerRecord struct {
	Version int                   `json:"version"`
	TaskID  string                `json:"task_id"`
	Answers []decisionAnswerEntry `json:"answers"`
	// Returned says the task has left 50_blocked/ since these answers were given, or that they
	// were given while it was outside it: they belong to a finished round of questions. A task
	// found blocked with such a record blocked again without co:op seeing it, so the record is
	// dropped, not matched: a box cannot put an old question and its answer back and have it read
	// as the person's (decisionAnswersLeftBlocked, noteDecisionAnswers).
	Returned bool `json:"returned,omitempty"`
}

// answerOrigin is who gave an answer co:op is about to save.
type answerOrigin struct {
	source  AnswerSource
	session string
}

// hostAnswer is the origin of an answer a person gave to a host command.
var hostAnswer = answerOrigin{source: AnswerFromHost}

// sessionAnswer is the origin of an answer a session's agent passed on.
func sessionAnswer(actor ClaimActor) answerOrigin {
	if actor.Label != "" {
		return answerOrigin{source: AnswerFromSession, session: actor.Label}
	}
	return answerOrigin{source: AnswerFromSession, session: claimedBy(actor)}
}

func decisionAnswerRecordName(root, id string) (string, error) {
	key, err := LeaseAuthorityKey(root, id)
	if err != nil {
		return "", err
	}
	return key + ".answers.json", nil
}

func validateDecisionAnswerRecord(record decisionAnswerRecord, id string) error {
	if record.Version != decisionAnswerVersion {
		return fmt.Errorf("unsupported decision answer record version %d", record.Version)
	}
	if record.TaskID != id || len(record.Answers) > decisionAnswerLimit {
		return errors.New("invalid decision answer record")
	}
	for i, entry := range record.Answers {
		if !validFeedbackDigest(entry.Section) || !validFeedbackDigest(entry.Answer) ||
			(entry.Source != AnswerFromHost && entry.Source != AnswerFromSession) ||
			(entry.Session != "" && !ValidTaskText(entry.Session, false, TaskLineLimit)) {
			return fmt.Errorf("invalid decision answer %d", i+1)
		}
	}
	return nil
}

// readDecisionAnswerRecord reads the task's record. One that cannot be read or is not valid, such
// as one a later version wrote, reads as no record with unreadable set: every answer then reads as
// the file's own, the safe side, and neither the loop nor an unblock stops on it. err is only for
// a registry that cannot be reached.
func readDecisionAnswerRecord(root, id string) (record decisionAnswerRecord, unreadable bool, err error) {
	name, err := decisionAnswerRecordName(root, id)
	if err != nil {
		return decisionAnswerRecord{}, false, err
	}
	ok, err := readLeaseRecord(name, &record)
	if err != nil {
		return decisionAnswerRecord{}, true, nil
	}
	if !ok {
		return decisionAnswerRecord{}, false, nil
	}
	if err := validateDecisionAnswerRecord(record, id); err != nil {
		return decisionAnswerRecord{}, true, nil
	}
	return record, false, nil
}

func writeDecisionAnswerRecord(root string, record decisionAnswerRecord) error {
	if err := validateDecisionAnswerRecord(record, record.TaskID); err != nil {
		return err
	}
	name, err := decisionAnswerRecordName(root, record.TaskID)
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

func removeDecisionAnswers(root, id string) error {
	name, err := decisionAnswerRecordName(root, id)
	if err != nil {
		return err
	}
	return removeLeaseAuthorityRecord(name)
}

func textDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// decisionSectionDigest identifies question s of body: its section's text without the Resolution
// line that holds its answer, and without the blank lines around it, which saving an answer changes.
func decisionSectionDigest(body string, s decisionSection) string {
	text := body[s.start:s.end]
	if s.resolution[0] >= 0 {
		text = body[s.start:s.resolution[0]] + body[s.resolution[1]:s.end]
	}
	return textDigest(trimBlankLines(text))
}

// trimBlankLines is text without leading and trailing whitespace, and with each run of blank lines
// as one: saving an answer to a question that had no Resolution line adds a blank line before it.
func trimBlankLines(text string) string {
	var out []byte
	blank := true
	for _, line := range decisionLines(text, 0) {
		l := text[line[0]:line[1]]
		empty := len(trimSpaceRight(l)) == 0
		if empty && blank {
			continue
		}
		blank = empty
		out = append(out, trimSpaceRight(l)...)
		out = append(out, '\n')
	}
	for len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return string(out)
}

func trimSpaceRight(line string) string {
	end := len(line)
	for end > 0 && (line[end-1] == ' ' || line[end-1] == '\t' || line[end-1] == '\r') {
		end--
	}
	return line[:end]
}

// answeredQuestion is one answer to note: the digest of its question's section and the answer.
type answeredQuestion struct {
	section, answer string
}

// noteDecisionAnswers records in the host-only registry that origin gave each of answers. A later
// answer to the same question replaces the earlier. blocked says the task is in 50_blocked/ now:
// answers given there start a new round when the record is of a finished one (Returned), and
// answers given outside it are of a finished round themselves. The caller holds the task's owner
// lock, which serializes this read-modify-write.
func noteDecisionAnswers(root, id string, answers []answeredQuestion, origin answerOrigin, blocked bool, at time.Time) error {
	if len(answers) == 0 {
		return nil
	}
	previous, _, err := readDecisionAnswerRecord(root, id)
	if err != nil {
		return fmt.Errorf("read the task's decision answer record: %w", err)
	}
	if blocked && previous.Returned {
		previous = decisionAnswerRecord{}
	}
	record := decisionAnswerRecord{Version: decisionAnswerVersion, TaskID: id, Returned: !blocked}
	for _, entry := range previous.Answers {
		if !slices.ContainsFunc(answers, func(a answeredQuestion) bool { return a.section == entry.Section }) {
			record.Answers = append(record.Answers, entry)
		}
	}
	for _, a := range answers {
		record.Answers = append(record.Answers, decisionAnswerEntry{
			Section: a.section, Answer: textDigest(a.answer), Source: origin.source, Session: origin.session, At: at.UTC().Truncate(time.Second),
		})
	}
	if n := len(record.Answers); n > decisionAnswerLimit {
		record.Answers = record.Answers[n-decisionAnswerLimit:]
	}
	return writeDecisionAnswerRecord(root, record)
}

// decisionAnswersEnteredBlocked drops the task's record as it moves into 50_blocked/: a new round of
// questions starts, and no answer of an earlier round may be matched in it. Best effort, as the
// move's log notes are; decisionAnswersLeftBlocked drops a record this missed.
func decisionAnswersEnteredBlocked(root, id string) {
	_ = removeDecisionAnswers(root, id)
}

// decisionAnswersLeftBlocked marks the task's record as of a finished round when the task leaves
// 50_blocked/. A record already marked so was not given in the round that just ended: the task
// went back into 50_blocked/ without co:op moving it, as a box moving the folder by hand does, and
// the record is dropped. Best effort, as the move's log notes are.
func decisionAnswersLeftBlocked(root, id string) {
	record, unreadable, err := readDecisionAnswerRecord(root, id)
	switch {
	case err != nil || unreadable || len(record.Answers) == 0:
		// An unreadable record confirms nothing, and stays for preflight to report.
	case record.Returned:
		_ = removeDecisionAnswers(root, id)
	default:
		record.Returned = true
		_ = writeDecisionAnswerRecord(root, record)
	}
}

// copyDecisionAnswers gives the task id under the queue root to the answer record it has under
// from: a fork works from its own copy of the task, which the unblock just filled from the project's
// decision.md, and its loop reads the record by the copy's queue. The copy is of the round the fork
// is about to work, whatever the project's task has done since.
func copyDecisionAnswers(from, to, id string) error {
	record, _, err := readDecisionAnswerRecord(from, id)
	if err != nil {
		return err
	}
	if len(record.Answers) == 0 {
		return removeDecisionAnswers(to, id)
	}
	record.Returned = false
	return writeDecisionAnswerRecord(to, record)
}

// ConfirmedAnswer is one answer coop tasks unblock found in decision.md and recorded as the person's.
type ConfirmedAnswer struct {
	Number   int // the question's number in decision.md, from 1
	Question string
	Answer   string
}

// confirmFileAnswers records every answer the decision.md at decPath holds as one the person gave on
// the host: a person who wrote the answers into the file by hand runs coop tasks unblock with no
// answer, and that command is theirs alone. It returns what it recorded, for the command to print,
// so the person sees exactly which text now counts as theirs. The caller holds the owner lock.
func confirmFileAnswers(root, id, decPath string) ([]ConfirmedAnswer, error) {
	body, exists, err := readOptionalTaskMetadataPath(decPath)
	if err != nil || !exists {
		return nil, err
	}
	var confirmed []ConfirmedAnswer
	var answers []answeredQuestion
	for i, s := range parseDecisions(string(body)) {
		if s.Answered {
			confirmed = append(confirmed, ConfirmedAnswer{Number: i + 1, Question: s.Question, Answer: s.Answer})
			answers = append(answers, answeredQuestion{section: decisionSectionDigest(string(body), s), answer: s.Answer})
		}
	}
	return confirmed, noteDecisionAnswers(root, id, answers, hostAnswer, decisionPathBlocked(decPath), time.Now())
}

// decisionPathBlocked reports whether the decision.md at decPath is a blocked task's.
func decisionPathBlocked(decPath string) bool {
	return filepath.Base(filepath.Dir(filepath.Dir(decPath))) == StateBlocked
}

// SourcedDecision is one question of a task's decision.md with where its answer came from.
type SourcedDecision struct {
	TaskDecision
	// Source is AnswerFromFile for an unanswered question, and for an answer co:op did not save.
	Source AnswerSource
	// Session names the session that passed the answer on, for AnswerFromSession.
	Session string
}

// SourcedTaskDecisions is TaskDecisions for the task id of the queue root, whose folder is taskDir,
// with each answer's source: the host record's, when it holds this answer to this question as the
// file now asks it, and AnswerFromFile otherwise. unreadable says the host record exists and could
// not be used, so every answer reads as the file's.
func SourcedTaskDecisions(root, id, taskDir string) (decisions []SourcedDecision, unreadable bool, err error) {
	body, exists, err := readOptionalTaskMetadataPath(filepath.Join(taskDir, "decision.md"))
	if err != nil || !exists {
		return nil, false, err
	}
	record, unreadable, err := readDecisionAnswerRecord(root, id)
	if err != nil {
		return nil, false, fmt.Errorf("read the task's decision answer record: %w", err)
	}
	sections := parseDecisions(string(body))
	decisions = make([]SourcedDecision, len(sections))
	for i, s := range sections {
		decisions[i].TaskDecision = s.TaskDecision
		if !s.Answered {
			continue
		}
		section, answer := decisionSectionDigest(string(body), s), textDigest(s.Answer)
		for _, entry := range record.Answers {
			if entry.Section == section && entry.Answer == answer {
				decisions[i].Source, decisions[i].Session = entry.Source, entry.Session
			}
		}
	}
	return decisions, unreadable, nil
}

// AnswersOnlyInFile reports whether the task id, in one of the queues hosts, has an answer in its
// decision.md that co:op did not save: one written into the file by hand, or by a box. unreadable
// says its host record could not be used, which makes every answer read so.
func AnswersOnlyInFile(hosts []string, id string) (fileOnly, unreadable bool, err error) {
	for _, host := range hosts {
		item, ok, err := CurrentTask(host, id)
		if err != nil {
			return false, false, err
		}
		if !ok {
			continue
		}
		decisions, unreadable, err := SourcedTaskDecisions(host, id, item.Dir)
		if err != nil {
			return false, false, err
		}
		for _, d := range decisions {
			if d.Answered && d.Source == AnswerFromFile {
				return true, unreadable, nil
			}
		}
		return false, unreadable, nil
	}
	return false, false, nil
}
