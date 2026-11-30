package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/sshagent"
)

const sshPromptRun = "1a2b3c4d5e6f708192a3b4c5d6e7f809"

// sshAsking is a run of repo asking an approve: always question, as its proxy does, in the folder
// coop approve reads.
func sshAsking(t *testing.T, repo string, timeout time.Duration) <-chan sshagent.Answer {
	t.Helper()
	return sshRunAsking(t, repo, sshPromptRun, timeout, 1)
}

// sshRunAsking is run asking, once waiting makes questions wait in all.
func sshRunAsking(t *testing.T, repo, run string, timeout time.Duration, waiting int) <-chan sshagent.Answer {
	t.Helper()
	dir, err := box.SSHPromptDir()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	p := &sshagent.FilePrompter{Dir: dir, Run: run, Project: canonical, Timeout: timeout, Origin: "claude, terminal",
		Comment: func(string) string { return "andrew@mac" }}
	answered := make(chan sshagent.Answer, 1)
	go func() {
		answered <- p.Ask(context.Background(), sshagent.Question{Host: "deploy.example.com", Port: 22, User: "deploy", Key: testSSHKeyA.Fingerprint})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, prompts, err := box.PendingSSHPrompts(repo)
		if err != nil {
			t.Fatal(err)
		}
		if len(prompts) == waiting {
			return answered
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d questions wait", len(prompts))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func sshAnswer(t *testing.T, answered <-chan sshagent.Answer) sshagent.Answer {
	t.Helper()
	select {
	case a := <-answered:
		return a
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not stop waiting")
		return sshagent.Declined
	}
}

var sshPromptAsked = `Allow deploy.example.com:22 to sign in as "deploy" with ` + testSSHKeyA.Fingerprint + ` (andrew@mac), run 1a2b3c4d (claude, terminal)?`

// coop approve asks a waiting SSH question first, exactly as the run recorded it, and its answer
// reaches the run: yes signs that one sign-in, no refuses it. The normal review follows.
func TestApproveAnswersWaitingSSHQuestions(t *testing.T) {
	for name, tc := range map[string]struct {
		yes  bool
		want sshagent.Answer
		says string
	}{
		"yes": {true, sshagent.Allowed, "Allowed this one sign-in to deploy.example.com:22."},
		"no":  {false, sshagent.Declined, "Refused the sign-in to deploy.example.com:22."},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
			answered := sshAsking(t, repo, time.Minute)
			var asked []string
			var code int
			var err error
			out := captureStderr(t, func() {
				code, err = a.approveProject(t.Context(), repo, false, func(prompt string) bool {
					asked = append(asked, prompt)
					return tc.yes
				})
			})
			if code != 0 || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if len(asked) != 1 || asked[0] != sshPromptAsked {
				t.Fatalf("asked %q, want %q", asked, sshPromptAsked)
			}
			if got := sshAnswer(t, answered); got != tc.want {
				t.Fatalf("the run got %v", got)
			}
			if !strings.Contains(out, tc.says+"\n") || !strings.Contains(out, netApproveUnchanged) {
				t.Fatalf("printed:\n%s", out)
			}
		})
	}
}

// Two runs of one project can ask the very same question. coop approve says how many runs ask, and
// each question names its run, so a yes meant for one cannot pass for the other's.
func TestApproveTellsRunsAskingTheSameQuestionApart(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	first := sshRunAsking(t, repo, sshPromptRun, time.Minute, 1)
	other := "ffeeddcc" + sshPromptRun[8:]
	second := sshRunAsking(t, repo, other, time.Minute, 2)
	var asked []string
	out := captureStderr(t, func() {
		code, err := a.approveProject(t.Context(), repo, false, func(prompt string) bool {
			asked = append(asked, prompt)
			return strings.Contains(prompt, "run ffeeddcc ")
		})
		if code != 0 || err != nil {
			t.Errorf("code=%d err=%v", code, err)
		}
	})
	if !strings.HasPrefix(out, "2 SSH sign-ins wait for an answer, from 2 runs. Match each run to the line it printed.\n") {
		t.Fatalf("printed:\n%s", out)
	}
	if len(asked) != 2 || asked[0] != sshPromptAsked || asked[1] != strings.Replace(sshPromptAsked, "run 1a2b3c4d", "run ffeeddcc", 1) {
		t.Fatalf("asked %q", asked)
	}
	if got := sshAnswer(t, first); got != sshagent.Declined {
		t.Fatalf("the first run got %v", got)
	}
	if got := sshAnswer(t, second); got != sshagent.Allowed {
		t.Fatalf("the second run got %v", got)
	}
}

// A question that expires while the person reads it is not answered, and they are told nothing
// was signed.
func TestApproveDoesNotAnswerAnExpiredSSHQuestion(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	answered := sshAsking(t, repo, 500*time.Millisecond)
	var got sshagent.Answer
	out := captureStderr(t, func() {
		code, err := a.approveProject(t.Context(), repo, false, func(string) bool {
			got = sshAnswer(t, answered) // the person answers only after the run stopped waiting
			return true
		})
		if code != 0 || err != nil {
			t.Errorf("code=%d err=%v", code, err)
		}
	})
	if got != sshagent.TimedOut {
		t.Fatalf("the run got %v", got)
	}
	if !strings.Contains(out, "That question for deploy.example.com:22 expired or its run ended, so nothing was signed.") {
		t.Fatalf("printed:\n%s", out)
	}
}

// An interrupt while the question is shown answers nothing.
func TestApproveInterruptedAnswersNoSSHQuestion(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	answered := sshAsking(t, repo, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	code, err := a.approveProject(ctx, repo, false, func(string) bool { cancel(); return true })
	if code != 1 || err == nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if got := sshAnswer(t, answered); got != sshagent.TimedOut {
		t.Fatalf("the run got %v", got)
	}
}

// With no terminal, coop approve shows the waiting question so the person knows to answer it in
// one, answers nothing, and fails, since nothing got settled.
func TestApproveWithoutATerminalShowsSSHQuestions(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	answered := sshAsking(t, repo, time.Second)
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdApprove(nil) })
	if code != 1 || err == nil || !strings.Contains(usageBlock(t, err), "needs your confirmation in a terminal") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if out != "Waiting for an answer: "+sshPromptAsked+"\n" {
		t.Fatalf("printed %q", out)
	}
	if got := sshAnswer(t, answered); got != sshagent.TimedOut {
		t.Fatalf("the run got %v", got)
	}
}
