package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The desktop app's secrets commands. They exist for a program that draws its own trusted form:
// the app shows the review, the person types the value into the app's field, and the app writes it
// to this command's standard input and nowhere else. `coop secrets add` keeps asking at a terminal
// prompt and keeps refusing a pipe.

// desktopSecretValueLimit bounds the read: the largest value the store takes, plus one byte so a
// longer one is seen as too long, never cut to fit.
const desktopSecretValueLimit = 32<<10 + 1

// secretSaveHasTerminal is whether a person could have typed the save command: any standard
// stream on a terminal, or a controlling terminal. A value piped in a shell line stays in the
// shell's history, so the command only runs for a program with no terminal at all.
var secretSaveHasTerminal = func() bool {
	if ui.IsTerminal(os.Stdin) || ui.IsTerminal(os.Stdout) || ui.IsTerminal(os.Stderr) {
		return true
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	_ = tty.Close()
	return true
}

type desktopSecretResult struct {
	Saved    bool   `json:"saved,omitempty"`
	Replaced bool   `json:"replaced,omitempty"`
	Declined bool   `json:"declined,omitempty"`
	Listed   bool   `json:"listed,omitempty"`
	Unlisted bool   `json:"unlisted,omitempty"`
	Changed  bool   `json:"changed,omitempty"` // the review the form showed is out of date
	Error    string `json:"error,omitempty"`
}

func (a *app) cmdDesktopSecrets(args []string, stdin io.Reader) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("expected review, list, unlist, save or decline")
	}
	switch args[0] {
	case "review":
		if len(args) != 1 {
			return 1, errors.New("review takes no argument")
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		review, err := box.ReviewSecrets(a.cfg, repo)
		if err != nil {
			return 1, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(review)
	case "save":
		return a.desktopSecretSave(args[1:], stdin)
	case "list":
		// list <NAME> <request>... names a new secret in the project file. It carries no value
		// and grants nothing: the person still approves the project's access and saves the value.
		if len(args) < 3 {
			return 1, errors.New("expected a name and at least one request")
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		result := desktopSecretResult{Listed: true}
		if err := scaffold.AddProjectSecret(repo, args[1], args[2:]); err != nil {
			result = desktopSecretResult{Error: sentence(err.Error())}
		}
		if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return 1, err
		}
		if !result.Listed {
			return 1, nil
		}
		return 0, nil
	case "unlist":
		// unlist <NAME> takes a secret out of the project file. A saved value stays in the store.
		if len(args) != 2 {
			return 1, errors.New("expected a name")
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		result := desktopSecretResult{Unlisted: true}
		if err := scaffold.RemoveProjectSecret(repo, args[1]); err != nil {
			result = desktopSecretResult{Error: sentence(err.Error())}
		}
		if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return 1, err
		}
		if !result.Unlisted {
			return 1, nil
		}
		return 0, nil
	case "decline":
		if len(args) != 2 {
			return 1, errors.New("expected a request id")
		}
		found, err := box.DeclineSecretRequest(args[1])
		if err != nil {
			return 1, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(desktopSecretResult{Declined: found})
	}
	return 1, errors.New("expected review, list, unlist, save or decline")
}

// desktopSecretSave saves the value on standard input for <NAME> <digest> <host>.... The value is
// read to the end and the stream dropped before anything else runs, so no child this command
// starts can inherit it.
func (a *app) desktopSecretSave(args []string, stdin io.Reader) (int, error) {
	if secretSaveHasTerminal() {
		return 2, &ui.UsageError{
			Headline: "This command is not for a terminal",
			Cause:    "Save a secret with coop secrets add, which asks for the value at a prompt.",
			Rows:     [][2]string{{"Help:", "coop help secrets add"}},
		}
	}
	value, readErr := io.ReadAll(io.LimitReader(stdin, desktopSecretValueLimit))
	defer clear(value)
	if file, ok := stdin.(*os.File); ok {
		_ = file.Close()
	}
	if readErr != nil {
		return 1, errors.New("the value could not be read")
	}
	if len(args) < 3 {
		return 1, errors.New("expected a name, a review digest and at least one host")
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	result := desktopSecretResult{}
	result.Replaced, err = box.SaveReviewedSecret(a.cfg, repo, args[1], args[0], args[2:], value)
	switch {
	case errors.Is(err, box.ErrSecretReviewChanged):
		result.Changed, result.Error = true, sentence(err.Error())
	case err != nil:
		result.Error = sentence(err.Error())
	default:
		result.Saved = true
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil {
		return 1, encodeErr
	}
	if !result.Saved {
		return 1, nil
	}
	return 0, nil
}
