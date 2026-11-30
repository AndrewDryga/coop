package sshagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/safetext"
)

// An approve: always question cannot be asked on the run's own terminal: the agent's TUI owns it
// and the box writes to it. So the run's proxy leaves the question in owner-only host state, and
// the person answers it with `coop approve` in another terminal. The box can neither see nor
// write that folder (protectRunPrivateState), so it can neither ask nor answer.
//
// Each question is one file, <id>.json, written once and never changed. An answer is
// <id>.answer and names the SHA-256 of the exact question bytes the person was shown, so it
// answers that question and nothing else: a question changed after it was shown, or an answer
// copied from another question, refuses. The proxy removes both files when it stops waiting, so
// an answer covers one signature.

// PromptTimeout is how long a question waits for its answer before the sign-in is refused.
const PromptTimeout = 60 * time.Second

// promptPoll is how often a waiting question looks for its answer.
const promptPoll = 250 * time.Millisecond

// maxPromptFile bounds what is read of a question or an answer.
const maxPromptFile = 4096

// ErrPromptGone is an answer to a question that no longer waits: it expired, its run ended, it was
// answered already, or it changed since it was shown.
var ErrPromptGone = errors.New("that question is no longer waiting")

// PromptRecord is one waiting question, as the run's proxy wrote it.
type PromptRecord struct {
	V          int       `json:"v"`
	ID         string    `json:"id"`  // 32 hex; the file is <ID>.json
	Run        string    `json:"run"` // the run's SSH log ID
	Project    string    `json:"project"`
	Host       string    `json:"host"`
	Port       int       `json:"port"` // 0 when the hosts sharing the pinned key differ in port
	User       string    `json:"user"`
	Key        string    `json:"key"`
	KeyComment string    `json:"key_comment,omitempty"`
	Created    time.Time `json:"created"`
	Expires    time.Time `json:"expires"`
}

// Prompt is a waiting question read for `coop approve`, with the digest of the bytes it was read
// from: the answer carries that digest.
type Prompt struct {
	PromptRecord
	digest [sha256.Size]byte
}

type promptAnswer struct {
	Question string `json:"question"` // hex SHA-256 of the question file
	Answer   string `json:"answer"`   // yes or no
}

// FilePrompter is the Prompter of a run a person can answer: an interactive run or an editor
// session. Dir is owner-only host state; Run is the run's 32-hex SSH log ID; Project is the
// canonical project folder `coop approve` matches. Comment, when set, names the person's key;
// Announce, when set, tells the person once per question where to answer it.
type FilePrompter struct {
	Dir, Run, Project string
	Comment           func(fingerprint string) string
	Announce          func(text string)
	Timeout           time.Duration // 0 means PromptTimeout
}

// PromptNotice is the one line a run shows when it waits for an answer.
func PromptNotice(q Question) string {
	return fmt.Sprintf("coop: %s asks to sign in as %s with your key %s. Answer on the host with: coop approve", q.Host, q.User, q.Key)
}

// Ask leaves the question for `coop approve` and waits for its answer. Anything but a matching
// yes refuses: no answer in time, a no, a changed question, or any failure to ask.
func (p *FilePrompter) Ask(ctx context.Context, q Question) Answer {
	if !validRunID(p.Run) {
		return Declined
	}
	if err := ownerOnlyDir(p.Dir); err != nil {
		return Declined
	}
	sweepExpired(p.Dir, time.Now())
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = PromptTimeout
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Declined
	}
	now := time.Now().UTC()
	rec := PromptRecord{V: 1, ID: hex.EncodeToString(raw[:]), Run: p.Run, Project: p.Project,
		Host: q.Host, Port: q.Port, User: q.User, Key: q.Key, Created: now, Expires: now.Add(timeout)}
	if p.Comment != nil {
		rec.KeyComment = clean(p.Comment(q.Key))
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return Declined
	}
	question, answer := p.path(rec.ID, ".json"), p.path(rec.ID, ".answer")
	defer func() { _ = os.Remove(question); _ = os.Remove(answer) }()
	if err := writeOnce(question, data); err != nil {
		return Declined
	}
	if p.Announce != nil {
		p.Announce(PromptNotice(q))
	}
	digest := sha256.Sum256(data)
	tick := time.NewTicker(promptPoll)
	defer tick.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return Declined
		case <-tick.C:
			if a, ok := readAnswer(answer, digest); ok {
				return a
			}
		case <-deadline.C:
			// An answer written just before the deadline still counts.
			if a, ok := readAnswer(answer, digest); ok {
				return a
			}
			return TimedOut
		}
	}
}

func (p *FilePrompter) path(id, suffix string) string { return filepath.Join(p.Dir, id+suffix) }

// readAnswer reads a question's answer once it exists. Only "yes" for the question's own digest
// allows; any other answer that exists declines.
func readAnswer(path string, digest [sha256.Size]byte) (Answer, bool) {
	data, err := readOwnFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Declined, false
	}
	if err != nil {
		return Declined, true
	}
	var a promptAnswer
	if strictJSON(data, &a) != nil || a.Question != hex.EncodeToString(digest[:]) {
		return Declined, true
	}
	if a.Answer == "yes" {
		return Allowed, true
	}
	return Declined, true
}

// PendingPrompts lists the questions waiting in dir for project, oldest first. An expired,
// unreadable or malformed question is left out: nobody can answer it.
func PendingPrompts(dir, project string, now time.Time) ([]Prompt, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var prompts []Prompt
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validRunID(id) {
			continue
		}
		p, err := readPrompt(dir, id)
		if err != nil || p.Project != project || !now.Before(p.Expires) {
			continue
		}
		prompts = append(prompts, p)
	}
	slices.SortFunc(prompts, func(a, b Prompt) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return prompts, nil
}

// readPrompt reads and checks one question. Everything shown comes from it, so anything that
// would be shown differently than it is stored refuses.
func readPrompt(dir, id string) (Prompt, error) {
	data, err := readOwnFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return Prompt{}, err
	}
	var rec PromptRecord
	if err := strictJSON(data, &rec); err != nil {
		return Prompt{}, err
	}
	shown := []string{rec.Host, rec.User, rec.Key, rec.KeyComment, rec.Project}
	switch {
	case rec.V != 1, rec.ID != id, !validRunID(rec.Run), rec.Port < 0, rec.Port > 65535,
		rec.Host == "", !strings.HasPrefix(rec.Key, "SHA256:"),
		rec.Expires.Before(rec.Created), rec.Expires.Sub(rec.Created) > PromptTimeout,
		slices.ContainsFunc(shown, hasHidden):
		return Prompt{}, errors.New("sshagent: a malformed SSH question")
	}
	return Prompt{PromptRecord: rec, digest: sha256.Sum256(data)}, nil
}

// hasHidden reports text that would not show as stored: a hidden character or invalid UTF-8.
func hasHidden(s string) bool {
	previous := rune(-1)
	for _, r := range s {
		if r == utf8.RuneError || safetext.Hidden(previous, r) {
			return true
		}
		previous = r
	}
	return false
}

// sweepExpired removes questions left behind by a run that ended without removing its own, and
// their answers. A question still waiting is left alone, whichever run asked it.
func sweepExpired(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validRunID(id) {
			continue
		}
		if p, err := readPrompt(dir, id); err == nil && now.Before(p.Expires) {
			continue
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > PromptTimeout {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			_ = os.Remove(filepath.Join(dir, id+".answer"))
		}
	}
}

// AnswerPrompt answers p, once, if it still waits exactly as it was read and has not expired. An
// answer that exists already is never replaced.
func AnswerPrompt(dir string, p Prompt, allow bool, now time.Time) error {
	current, err := readPrompt(dir, p.ID)
	if err != nil || current.digest != p.digest || !now.Before(current.Expires) {
		return ErrPromptGone
	}
	answer := "no"
	if allow {
		answer = "yes"
	}
	data, err := json.Marshal(promptAnswer{Question: hex.EncodeToString(p.digest[:]), Answer: answer})
	if err != nil {
		return err
	}
	if err := writeOnce(filepath.Join(dir, p.ID+".answer"), data); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrPromptGone
		}
		return err
	}
	return nil
}

// PromptTaken reports whether the run took p's answer within wait: its proxy removes the question
// once it stops waiting.
func PromptTaken(dir string, p Prompt, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if _, err := os.Lstat(filepath.Join(dir, p.ID+".json")); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(promptPoll / 5)
	}
}

// writeOnce creates path with data, owner-only. The file appears whole or not at all, and an
// existing one is never replaced.
func writeOnce(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}

// readOwnFile reads a small regular owner-only file, never through a link.
func readOwnFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxPromptFile {
		return nil, fmt.Errorf("sshagent: %s is not an owner-only file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxPromptFile))
}

func strictJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("sshagent: trailing data")
	}
	return nil
}

// ownerOnlyDir makes dir when missing and checks it is a folder only its owner can use.
func ownerOnlyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("sshagent: %s is not an owner-only folder", dir)
	}
	return nil
}

func validRunID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// PromptWhere names a question's host the way `coop approve` asks it: host:port, or the hosts
// alone when they differ in port.
func PromptWhere(r PromptRecord) string {
	if r.Port == 0 {
		return r.Host
	}
	return r.Host + ":" + strconv.Itoa(r.Port)
}
