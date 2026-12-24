package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/preset"
)

// The desktop app's preset editor. Its texts are prompts for agents: nothing here runs them.

// desktopPresetLimit holds a preset whose prompts are all as long as a run accepts.
const desktopPresetLimit = 16 << 20

type desktopTarget struct {
	Agent    string   `json:"agent"`
	Model    string   `json:"model,omitempty"`
	Effort   string   `json:"effort,omitempty"`
	Fast     bool     `json:"fast,omitempty"`
	Accounts []string `json:"accounts,omitempty"`
}

type desktopPresetRole struct {
	Name     string          `json:"name,omitempty"`
	Mode     string          `json:"mode,omitempty"`
	Targets  []desktopTarget `json:"targets"`
	When     []string        `json:"when,omitempty"`
	Prompt   string          `json:"prompt"`
	Subagent string          `json:"subagent,omitempty"` // shown, never edited here
}

type desktopPreset struct {
	Name   string              `json:"name"`
	Folder string              `json:"folder"` // its project, or empty for the person's own
	Path   string              `json:"path"`
	Digest string              `json:"digest,omitempty"`
	Lead   desktopPresetRole   `json:"lead"`
	Roles  []desktopPresetRole `json:"roles"`
	Error  string              `json:"error,omitempty"`
}

type desktopPresetForm struct {
	Projects []string            `json:"projects"`
	Folder   string              `json:"folder"`
	Name     string              `json:"name"`
	Digest   string              `json:"digest"`
	Lead     desktopPresetRole   `json:"lead"`
	Roles    []desktopPresetRole `json:"roles"`
	To       string              `json:"to"`        // the new name
	ToFolder string              `json:"to_folder"` // where a copy goes
}

func (a *app) presetHome(folder string) preset.Home {
	if folder == "" {
		return preset.Home{Global: a.cfg.GlobalPresetsDir()}
	}
	return preset.Home{Repo: folder}
}

func (a *app) desktopPresets(projects []string) []desktopPreset {
	out := []desktopPreset{}
	for _, folder := range append([]string{""}, projects...) {
		home := a.presetHome(folder)
		names := preset.List(folder, "")
		if folder == "" {
			names = preset.ListGlobal(home.Global)
		}
		for _, name := range names {
			row := desktopPreset{Name: name, Folder: folder, Path: preset.Path(folder, "", name), Roles: []desktopPresetRole{}}
			if folder == "" {
				row.Path = home.Global + "/" + name + "/preset.yaml"
			}
			p, digest, err := home.Read(name)
			if err != nil {
				row.Error = desktopPresetFault(err)
				out = append(out, row)
				continue
			}
			if at := notText(p); at != "" {
				// Its bytes would not come back from the app as they are.
				row.Error = "The instructions for " + at + " are not UTF-8 text. Save that file as UTF-8 to edit the preset here."
				out = append(out, row)
				continue
			}
			row.Digest, row.Error = digest, presetNameTaken(name)
			row.Lead = desktopPresetRole{Targets: desktopTargets(p.LeadTargets), Prompt: p.LeadPromptText}
			for _, r := range p.Roles {
				row.Roles = append(row.Roles, desktopPresetRole{Name: r.Name, Mode: r.Mode, Targets: desktopTargets(r.Targets), When: r.When, Prompt: r.PromptText, Subagent: r.Subagent})
			}
			out = append(out, row)
		}
	}
	return out
}

// notText names the first role whose instructions are not UTF-8.
func notText(p *preset.Preset) string {
	if !utf8.ValidString(p.LeadPromptText) {
		return "the lead"
	}
	for _, r := range p.Roles {
		if !utf8.ValidString(r.PromptText) {
			return r.Name
		}
	}
	return ""
}

func desktopPresetFault(err error) string {
	var problem *preset.LoadError
	if errors.As(err, &problem) {
		return strings.Join(problem.Detail, " ")
	}
	return sentence(err.Error())
}

func desktopTargets(targets []agents.Target) []desktopTarget {
	out := []desktopTarget{}
	for _, t := range targets {
		out = append(out, desktopTarget{Agent: t.Provider, Model: t.Model, Effort: t.Effort, Fast: t.Fast, Accounts: t.Accounts})
	}
	return out
}

func presetTargets(targets []desktopTarget) ([]agents.Target, error) {
	var out []agents.Target
	for _, t := range targets {
		read, err := agents.ParseTarget(agents.Target{Provider: t.Agent, Model: t.Model, Effort: t.Effort, Fast: t.Fast, Accounts: t.Accounts}.String())
		if err != nil {
			return nil, err
		}
		out = append(out, read)
	}
	if len(out) == 0 {
		return nil, errors.New("choose an agent")
	}
	return out, nil
}

func (r desktopPresetRole) edit() (preset.RoleEdit, error) {
	targets, err := presetTargets(r.Targets)
	return preset.RoleEdit{Name: r.Name, Mode: r.Mode, Targets: targets, When: r.When, Prompt: r.Prompt}, err
}

func (a *app) cmdDesktopPresets(args []string, stdin io.Reader) (int, error) {
	if len(args) != 1 {
		return 1, errors.New("expected one operation")
	}
	var form desktopPresetForm
	if err := loadoutForm("presets", stdin, desktopPresetLimit, &form); err != nil {
		return 2, err
	}
	home := a.presetHome(form.Folder)
	saved := func(err error) (int, error) {
		var problem *preset.LoadError
		if errors.As(err, &problem) {
			err = errors.New(strings.Join(problem.Detail, " "))
		}
		return loadoutSaved(err, preset.ErrChanged)
	}
	if args[0] == "new" || args[0] == "copy" || args[0] == "rename" {
		if why := presetNameTaken(form.To); why != "" {
			return saved(errors.New(why))
		}
	}
	switch args[0] {
	case "read":
		return 0, json.NewEncoder(os.Stdout).Encode(struct {
			Presets []desktopPreset `json:"presets"`
		}{a.desktopPresets(form.Projects)})
	case "save":
		lead, err := form.Lead.edit()
		if err != nil {
			return saved(err)
		}
		roles := []preset.RoleEdit{}
		for _, r := range form.Roles {
			role, err := r.edit()
			if err != nil {
				return saved(err)
			}
			roles = append(roles, role)
		}
		return saved(home.Save(form.Name, form.Digest, lead, roles))
	case "new":
		targets, err := presetTargets(form.Lead.Targets)
		if err != nil {
			return saved(err)
		}
		return saved(home.Create(form.To, targets[0]))
	case "copy":
		return saved(a.presetHome(form.ToFolder).Copy(form.To, home, form.Name, form.Digest))
	case "rename":
		return saved(home.Rename(form.Name, form.Digest, form.To))
	case "delete":
		return saved(home.Delete(form.Name, form.Digest))
	}
	return 1, errors.New("unknown operation")
}
