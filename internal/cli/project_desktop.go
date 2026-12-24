package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The desktop app's project settings commands: the app draws the form, and co:op writes the file.
// A change arrives on standard input, because a variable's value has no place in an argument.

const desktopProjectLimit = 256 << 10

type desktopCheck struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

type desktopProjectSettings struct {
	Digest string               `json:"digest"`
	Checks []desktopCheck       `json:"checks"`
	Box    scaffold.BoxSettings `json:"box"`
	// GateSet is that COOP_GATE replaces the project's checks on this computer, and Own the box
	// values the person's own settings put in place of the project's.
	GateSet bool     `json:"gate_set,omitempty"`
	Own     []string `json:"own,omitempty"`
	// Secrets are the variables box.secrets sets, with the stand-in value agents see. Never the value.
	Secrets []box.SecretStandIn `json:"secrets,omitempty"`
}

type desktopProjectResult struct {
	Saved   bool   `json:"saved,omitempty"`
	Changed bool   `json:"changed,omitempty"` // the file is not the one the form was drawn from
	Error   string `json:"error,omitempty"`
}

func (a *app) cmdDesktopProject(args []string, stdin io.Reader) (int, error) {
	if len(args) != 1 {
		return 1, errors.New("expected show, checks or box")
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	if args[0] == "show" {
		now, err := scaffold.ReadProjectSettings(repo)
		if err != nil {
			return 1, err
		}
		out := desktopProjectSettings{Digest: now.Digest, Checks: []desktopCheck{}, Box: now.Box, GateSet: a.cfg.Explicit("COOP_GATE")}
		for _, check := range now.Checks {
			out.Checks = append(out.Checks, desktopCheck(check))
		}
		for _, own := range [][2]string{{"COOP_MEMORY", "memory"}, {"COOP_CPUS", "cpus"}, {"COOP_PIDS", "pids"}, {"COOP_EGRESS", "egress"}} {
			if a.cfg.Explicit(own[0]) {
				out.Own = append(out.Own, own[1])
			}
		}
		// The form works without them: what is wrong with a secret shows on its own page.
		out.Secrets, _ = box.SecretStandIns(a.cfg, repo)
		return 0, json.NewEncoder(os.Stdout).Encode(out)
	}
	if args[0] != "checks" && args[0] != "box" {
		return 1, errors.New("expected show, checks or box")
	}
	if secretSaveHasTerminal() {
		return 2, &ui.UsageError{
			Headline: "This command is not for a terminal",
			Cause:    "Change the setting in .agent/project.yaml.",
			Rows:     [][2]string{{"Help:", "coop help config"}},
		}
	}
	var in desktopProjectSettings
	decoder := json.NewDecoder(io.LimitReader(stdin, desktopProjectLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return 1, errors.New("the settings could not be read")
	}
	if args[0] == "checks" {
		checks := make([]project.Check, 0, len(in.Checks))
		for _, check := range in.Checks {
			checks = append(checks, project.Check(check))
		}
		err = scaffold.SetProjectChecks(repo, in.Digest, checks)
	} else {
		err = scaffold.SetProjectBox(repo, in.Digest, in.Box)
	}
	result := desktopProjectResult{Saved: err == nil, Changed: errors.Is(err, scaffold.ErrSettingsChanged)}
	if err != nil {
		result.Error = sentence(err.Error())
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil {
		return 1, encodeErr
	}
	if err != nil {
		return 1, nil
	}
	return 0, nil
}
