package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/sshagent"
)

// sshPromptTakenWait is how long `coop approve` waits for the run to take an answer: its proxy
// looks every 250 ms, so a run that has not taken it by then has stopped waiting.
var sshPromptTakenWait = 2 * time.Second

// sshPromptQuestion is an approve: always question as `coop approve` asks it. Everything in it
// comes from the run's own record of what it will sign; the user is quoted because the box chose it.
func sshPromptQuestion(p sshagent.Prompt) string {
	key := p.Key
	if p.KeyComment != "" {
		key += " (" + p.KeyComment + ")"
	}
	return fmt.Sprintf("Allow %s to sign in as %s with %s, run %s?",
		sshagent.PromptWhere(p.PromptRecord), strconv.Quote(p.User), key, p.Run[:8])
}

// answerSSHPrompts asks each approve: always question waiting in repo's runs, oldest first, and
// answers it with what the person says: yes allows that one sign-in, anything else refuses it.
func answerSSHPrompts(ctx context.Context, repo string, confirm func(string) bool, out io.Writer) error {
	dir, prompts, err := box.PendingSSHPrompts(repo)
	if err != nil || len(prompts) == 0 {
		return err
	}
	for _, p := range prompts {
		allow := confirm(sshPromptQuestion(p))
		if err := ctx.Err(); err != nil {
			return err // an interrupt answers nothing; the run refuses when the question expires
		}
		where := sshagent.PromptWhere(p.PromptRecord)
		err := sshagent.AnswerPrompt(dir, p, allow, time.Now())
		switch {
		case errors.Is(err, sshagent.ErrPromptGone):
			fmt.Fprintf(out, "That question for %s expired or its run ended, so nothing was signed.\n", where)
			continue
		case err != nil:
			return fmt.Errorf("could not answer the SSH question for %s: %w", where, err)
		}
		switch {
		case !sshagent.PromptTaken(dir, p, sshPromptTakenWait):
			fmt.Fprintf(out, "The run stopped waiting before it took your answer, so its sign-in to %s was refused.\n", where)
		case allow:
			fmt.Fprintf(out, "Allowed this one sign-in to %s.\n", where)
		default:
			fmt.Fprintf(out, "Refused the sign-in to %s.\n", where)
		}
	}
	_, err = fmt.Fprintln(out)
	return err
}

// showSSHPrompts lists the questions waiting in repo's runs without answering any: there is no
// terminal to answer in. It reports whether there were any.
func showSSHPrompts(repo string, out io.Writer) (bool, error) {
	_, prompts, err := box.PendingSSHPrompts(repo)
	if err != nil || len(prompts) == 0 {
		return false, err
	}
	for _, p := range prompts {
		fmt.Fprintf(out, "Waiting for an answer: %s\n", sshPromptQuestion(p))
	}
	return true, nil
}
