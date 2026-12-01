package sshagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testRun     = "1a2b3c4d5e6f708192a3b4c5d6e7f809"
	testProject = "/work/app"
)

var testQuestion = Question{Host: "deploy.example.com", Port: 2222, User: "deploy", Key: "SHA256:" + strings.Repeat("k", 43)}

// newPrompter is a run's prompter on a fresh owner-only folder; told waits for what it announced.
func newPrompter(t *testing.T, timeout time.Duration) (*FilePrompter, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var said []string
	p := &FilePrompter{Dir: filepath.Join(t.TempDir(), "ssh-prompts"), Run: testRun, Project: testProject, Timeout: timeout,
		Origin:  "claude, editor session",
		Comment: func(string) string { return "andrew@mac" },
		Announce: func(text string) {
			mu.Lock()
			defer mu.Unlock()
			said = append(said, text)
		}}
	told := func() []string {
		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			got := slices.Clone(said)
			mu.Unlock()
			if len(got) != 0 || time.Now().After(deadline) {
				return got
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return p, told
}

// asking runs Ask in the background and returns its answer's channel.
func asking(p *FilePrompter, q Question) <-chan Answer {
	answered := make(chan Answer, 1)
	go func() { answered <- p.Ask(context.Background(), q) }()
	return answered
}

// waitingPrompt waits until exactly one question waits in dir for project.
func waitingPrompt(t *testing.T, dir string) Prompt {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		prompts, err := PendingPrompts(dir, testProject, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(prompts) == 1 {
			return prompts[0]
		}
		if len(prompts) > 1 || time.Now().After(deadline) {
			t.Fatalf("%d questions wait", len(prompts))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func answerOf(t *testing.T, answered <-chan Answer) Answer {
	t.Helper()
	select {
	case a := <-answered:
		return a
	case <-time.After(10 * time.Second):
		t.Fatal("Ask did not return")
		return Declined
	}
}

// folderEmpty fails unless the run left nothing behind: an answer covers one signature.
func folderEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the question folder still holds %v", entries)
	}
}

// A question is the run's own record of what it will sign, owner-only, announced once; a yes
// allows that one signature and removes the question.
func TestFilePrompterYesAllowsOnce(t *testing.T) {
	p, told := newPrompter(t, time.Minute)
	answered := asking(p, testQuestion)
	q := waitingPrompt(t, p.Dir)
	if q.Run != testRun || q.Project != testProject || q.Host != "deploy.example.com" || q.Port != 2222 ||
		q.User != "deploy" || q.Key != testQuestion.Key || q.KeyComment != "andrew@mac" || q.Origin != "claude, editor session" ||
		q.Expires.Sub(q.Created) != time.Minute || !validRunID(q.ID) || q.ID == testRun {
		t.Fatalf("question = %+v", q.PromptRecord)
	}
	info, err := os.Stat(filepath.Join(p.Dir, q.ID+".json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("question file mode = %v, %v", info, err)
	}
	if dir, _ := os.Stat(p.Dir); dir.Mode().Perm() != 0o700 {
		t.Fatalf("question folder mode = %v", dir.Mode())
	}
	if err := AnswerPrompt(p.Dir, q, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := answerOf(t, answered); got != Allowed {
		t.Fatalf("answer = %v", got)
	}
	// The line names the run as coop approve does, and quotes the user the box chose.
	want := `coop: run 1a2b3c4d: deploy.example.com asks to sign in as "deploy" with your key ` + testQuestion.Key + ". Answer on the host with: coop approve"
	if said := told(); len(said) != 1 || said[0] != want {
		t.Fatalf("announced %q", said)
	}
	folderEmpty(t, p.Dir)
	if !PromptTaken(p.Dir, q, 0) {
		t.Fatal("the question was not taken")
	}
	if err := AnswerPrompt(p.Dir, q, true, time.Now()); !errors.Is(err, ErrPromptGone) {
		t.Fatalf("a second answer = %v", err)
	}
}

func TestFilePrompterNoRefuses(t *testing.T) {
	p, _ := newPrompter(t, time.Minute)
	answered := asking(p, testQuestion)
	if err := AnswerPrompt(p.Dir, waitingPrompt(t, p.Dir), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := answerOf(t, answered); got != Declined {
		t.Fatalf("answer = %v", got)
	}
	folderEmpty(t, p.Dir)
}

// Nobody answers: the run stops waiting, says so, and leaves nothing to answer later.
func TestFilePrompterTimesOut(t *testing.T) {
	p, _ := newPrompter(t, 300*time.Millisecond)
	answered := asking(p, testQuestion)
	q := waitingPrompt(t, p.Dir)
	if got := answerOf(t, answered); got != TimedOut {
		t.Fatalf("answer = %v", got)
	}
	folderEmpty(t, p.Dir)
	if err := AnswerPrompt(p.Dir, q, true, time.Now()); !errors.Is(err, ErrPromptGone) {
		t.Fatalf("an answer after the timeout = %v", err)
	}
}

// The run ending (its connection closing) ends the question too.
func TestFilePrompterEndsWithItsConnection(t *testing.T) {
	p, _ := newPrompter(t, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	answered := make(chan Answer, 1)
	go func() { answered <- p.Ask(ctx, testQuestion) }()
	waitingPrompt(t, p.Dir)
	cancel()
	if got := answerOf(t, answered); got != Declined {
		t.Fatalf("answer = %v", got)
	}
	folderEmpty(t, p.Dir)
}

// An expired question is not shown and cannot be answered, even while its file is still there.
func TestExpiredQuestionCannotBeAnswered(t *testing.T) {
	p, _ := newPrompter(t, time.Minute)
	answered := asking(p, testQuestion)
	q := waitingPrompt(t, p.Dir)
	later := q.Expires.Add(time.Second)
	if prompts, err := PendingPrompts(p.Dir, testProject, later); err != nil || len(prompts) != 0 {
		t.Fatalf("expired questions shown: %v, %v", prompts, err)
	}
	if err := AnswerPrompt(p.Dir, q, true, later); !errors.Is(err, ErrPromptGone) {
		t.Fatalf("answering an expired question = %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.Dir, q.ID+".answer")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an answer was written: %v", err)
	}
	_ = AnswerPrompt(p.Dir, q, false, time.Now())
	answerOf(t, answered)
}

// coop approve in another project sees nothing of this run's questions.
func TestQuestionsBelongToTheirProject(t *testing.T) {
	p, _ := newPrompter(t, time.Minute)
	answered := asking(p, testQuestion)
	waitingPrompt(t, p.Dir)
	if prompts, err := PendingPrompts(p.Dir, "/work/other", time.Now()); err != nil || len(prompts) != 0 {
		t.Fatalf("another project sees %v, %v", prompts, err)
	}
	_ = AnswerPrompt(p.Dir, waitingPrompt(t, p.Dir), false, time.Now())
	answerOf(t, answered)
}

// An answer names the question it answers. One copied from another run's question, or written
// for a question changed after the run asked it, refuses: the person never saw what is signed.
func TestAnswerMustNameTheExactQuestion(t *testing.T) {
	t.Run("another run's answer", func(t *testing.T) {
		p, _ := newPrompter(t, time.Minute)
		answered := asking(p, testQuestion)
		q := waitingPrompt(t, p.Dir)
		other := sha256.Sum256([]byte(`{"v":1,"run":"another run"}`))
		data, _ := json.Marshal(promptAnswer{Question: hex.EncodeToString(other[:]), Answer: "yes"})
		if err := writeOnce(filepath.Join(p.Dir, q.ID+".answer"), data); err != nil {
			t.Fatal(err)
		}
		if got := answerOf(t, answered); got != Declined {
			t.Fatalf("answer = %v", got)
		}
	})
	t.Run("question changed after it was asked", func(t *testing.T) {
		p, _ := newPrompter(t, time.Minute)
		answered := asking(p, testQuestion)
		q := waitingPrompt(t, p.Dir)
		path := filepath.Join(p.Dir, q.ID+".json")
		data, _ := os.ReadFile(path)
		if err := os.WriteFile(path, []byte(strings.Replace(string(data), `"user":"deploy"`, `"user":"nobody"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		changed := waitingPrompt(t, p.Dir)
		if changed.User != "nobody" {
			t.Fatalf("the fixture did not change the question: %+v", changed.PromptRecord)
		}
		if err := AnswerPrompt(p.Dir, changed, true, time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := answerOf(t, answered); got != Declined {
			t.Fatalf("answer = %v", got)
		}
	})
	t.Run("question changed while it was shown", func(t *testing.T) {
		p, _ := newPrompter(t, time.Minute)
		answered := asking(p, testQuestion)
		q := waitingPrompt(t, p.Dir)
		path := filepath.Join(p.Dir, q.ID+".json")
		data, _ := os.ReadFile(path)
		if err := os.WriteFile(path, []byte(strings.Replace(string(data), `"port":2222`, `"port":22`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := AnswerPrompt(p.Dir, q, true, time.Now()); !errors.Is(err, ErrPromptGone) {
			t.Fatalf("answering what was shown before the change = %v", err)
		}
		p2 := waitingPrompt(t, p.Dir)
		_ = AnswerPrompt(p.Dir, p2, false, time.Now())
		answerOf(t, answered)
	})
	t.Run("an answer is never replaced", func(t *testing.T) {
		p, _ := newPrompter(t, time.Minute)
		answered := asking(p, testQuestion)
		q := waitingPrompt(t, p.Dir)
		data, _ := json.Marshal(promptAnswer{Question: "nothing", Answer: "no"})
		if err := writeOnce(filepath.Join(p.Dir, q.ID+".answer"), data); err != nil {
			t.Fatal(err)
		}
		if err := AnswerPrompt(p.Dir, q, true, time.Now()); err != nil && !errors.Is(err, ErrPromptGone) {
			t.Fatal(err)
		}
		if got := answerOf(t, answered); got != Declined {
			t.Fatalf("answer = %v", got)
		}
	})
}

// A question that would not show as it is stored, or that anyone else could have written, is
// never shown, so it cannot be answered.
func TestMalformedQuestionsAreNotShown(t *testing.T) {
	now := time.Now().UTC()
	good := PromptRecord{V: 1, ID: strings.Repeat("ab", 16), Run: testRun, Project: testProject, Host: "github.com", Port: 22,
		User: "git", Key: testQuestion.Key, Created: now, Expires: now.Add(PromptTimeout)}
	for name, tc := range map[string]struct {
		edit func(r *PromptRecord)
		raw  func(data []byte) []byte
		mode os.FileMode
		link bool
	}{
		"as written":            {},
		"hidden user":           {edit: func(r *PromptRecord) { r.User = "git\x1b[2K" }},
		"bidi host":             {edit: func(r *PromptRecord) { r.Host = "github.com\u202e" }},
		"hidden key comment":    {edit: func(r *PromptRecord) { r.KeyComment = "me\rroot" }},
		"hidden origin":         {edit: func(r *PromptRecord) { r.Origin = "claude\x1b[2K" }},
		"another file's ID":     {edit: func(r *PromptRecord) { r.ID = strings.Repeat("cd", 16) }},
		"not a run ID":          {edit: func(r *PromptRecord) { r.Run = "run" }},
		"no key":                {edit: func(r *PromptRecord) { r.Key = "" }},
		"waits too long":        {edit: func(r *PromptRecord) { r.Expires = r.Created.Add(time.Hour) }},
		"unknown field":         {raw: func(d []byte) []byte { return append(d[:len(d)-1], []byte(`,"allow":true}`)...) }},
		"trailing data":         {raw: func(d []byte) []byte { return append(d, []byte(`{}`)...) }},
		"group readable":        {mode: 0o640},
		"a link to a question":  {link: true},
		"another version":       {edit: func(r *PromptRecord) { r.V = 2 }},
		"port out of range":     {edit: func(r *PromptRecord) { r.Port = 70000 }},
		"no host":               {edit: func(r *PromptRecord) { r.Host = "" }},
		"expires before create": {edit: func(r *PromptRecord) { r.Expires = r.Created.Add(-time.Second) }},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			rec := good
			if tc.edit != nil {
				tc.edit(&rec)
			}
			data, _ := json.Marshal(rec)
			if tc.raw != nil {
				data = tc.raw(data)
			}
			mode := tc.mode
			if mode == 0 {
				mode = 0o600
			}
			path := filepath.Join(dir, good.ID+".json")
			if tc.link {
				target := filepath.Join(dir, "elsewhere")
				if err := os.WriteFile(target, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, data, mode); err != nil {
				t.Fatal(err)
			} else if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			prompts, err := PendingPrompts(dir, testProject, now)
			if err != nil {
				t.Fatal(err)
			}
			if shown := len(prompts) == 1; shown != (name == "as written") {
				t.Fatalf("shown = %v", shown)
			}
		})
	}
}

// Questions are shown oldest first.
func TestPendingPromptsOldestFirst(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	for i, id := range []string{strings.Repeat("ff", 16), strings.Repeat("00", 16), strings.Repeat("77", 16)} {
		created := now.Add(-time.Duration(i) * time.Second)
		data, _ := json.Marshal(PromptRecord{V: 1, ID: id, Run: testRun, Project: testProject, Host: "github.com", Port: 22,
			User: "git", Key: testQuestion.Key, Created: created, Expires: created.Add(PromptTimeout)})
		if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prompts, err := PendingPrompts(dir, testProject, now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range prompts {
		ids = append(ids, p.ID[:2])
	}
	if !slices.Equal(ids, []string{"77", "00", "ff"}) {
		t.Fatalf("order = %v", ids)
	}
}

// A run asks nothing in a folder others could reach, and with no run ID of its own.
func TestFilePrompterRefusesWithoutSafeState(t *testing.T) {
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := (&FilePrompter{Dir: open, Run: testRun}).Ask(context.Background(), testQuestion); got != Declined {
		t.Fatalf("a shared folder answered %v", got)
	}
	if got := (&FilePrompter{Dir: filepath.Join(t.TempDir(), "p"), Run: "run"}).Ask(context.Background(), testQuestion); got != Declined {
		t.Fatalf("no run ID answered %v", got)
	}
}

// A question its run left behind expired is cleared by the next run that asks.
func TestExpiredQuestionsAreSwept(t *testing.T) {
	p, _ := newPrompter(t, 300*time.Millisecond)
	if err := ownerOnlyDir(p.Dir); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * PromptTimeout).UTC()
	id := strings.Repeat("ee", 16)
	data, _ := json.Marshal(PromptRecord{V: 1, ID: id, Run: testRun, Project: testProject, Host: "github.com", Port: 22,
		User: "git", Key: testQuestion.Key, Created: old, Expires: old.Add(PromptTimeout)})
	stale := filepath.Join(p.Dir, id+".json")
	if err := os.WriteFile(stale, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if got := p.Ask(context.Background(), testQuestion); got != TimedOut {
		t.Fatalf("answer = %v", got)
	}
	folderEmpty(t, p.Dir)
}

// An answer whose question is gone, written as its run stopped waiting, is cleared once it is as
// old as a question can wait; a newer one, and one whose question still waits, are left alone.
func TestLoneAnswersAreSwept(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-2 * PromptTimeout)
	write := func(name string, at time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	lone := write(strings.Repeat("aa", 16)+".answer", old)
	fresh := write(strings.Repeat("bb", 16)+".answer", now)
	created := now.UTC()
	waiting := strings.Repeat("cc", 16)
	data, _ := json.Marshal(PromptRecord{V: 1, ID: waiting, Run: testRun, Project: testProject, Host: "github.com", Port: 22,
		User: "git", Key: testQuestion.Key, Created: created, Expires: created.Add(PromptTimeout)})
	if err := os.WriteFile(filepath.Join(dir, waiting+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	answered := write(waiting+".answer", old)
	sweepExpired(dir, now)
	if _, err := os.Lstat(lone); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a lone old answer stayed: %v", err)
	}
	for _, kept := range []string{fresh, answered} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("%s was swept: %v", filepath.Base(kept), err)
		}
	}
}

// Through the real proxy: a sign-in to an approve: always host waits for the question's answer,
// which coop approve gives with AnswerPrompt. Yes signs that one sign-in; no and no answer refuse
// before the person's agent is asked; a second sign-in while one waits is refused at once.
func TestAlwaysSignInWaitsForTheAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  *bool
		timeout time.Duration
		reason  string
		prompt  string
	}{
		"yes":       {answer: new(true), timeout: time.Minute, prompt: "yes"},
		"no":        {answer: new(false), timeout: time.Minute, reason: ReasonPromptDeclined, prompt: "no"},
		"no answer": {timeout: time.Second, reason: ReasonPromptTimeout, prompt: "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			p, told := newPrompter(t, tc.timeout)
			f := newFixture(t, alwaysGitHub(p))
			reply := make(chan []byte, 1)
			go func() { reply <- signGitHub(t, f) }()
			q := waitingPrompt(t, p.Dir)
			if q.Host != "github.com" || q.Port != 22 || q.User != "git" || q.Key != fp(f.keyA.PublicKey()) {
				t.Fatalf("question = %+v", q.PromptRecord)
			}
			if said := told(); len(said) != 1 {
				t.Fatalf("announced %q", said)
			}
			wantRefused(t, f, signGitHub(t, f), ReasonPromptBusy)
			if tc.answer != nil {
				if err := AnswerPrompt(p.Dir, q, *tc.answer, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			got := <-reply
			if tc.reason == "" {
				signed(t, got)
			} else {
				wantRefused(t, f, got, tc.reason)
				if slices.Contains(f.up.seen(), "sign") {
					t.Fatal("a refused sign-in reached the person's agent")
				}
			}
			if ev := f.rec.last(t); ev.Prompt != tc.prompt {
				t.Fatalf("recorded prompt %q, want %q", ev.Prompt, tc.prompt)
			}
			folderEmpty(t, p.Dir)
		})
	}
}
