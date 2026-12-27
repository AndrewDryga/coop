package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/preset"
)

// presetsJSON is coop presets --json: every preset the listing shows, project and global.
type presetsJSON struct {
	Version int              `json:"version"`
	Presets []presetsEntryJS `json:"presets"`
}

type presetsEntryJS struct {
	Name   string `json:"name"`
	Source string `json:"source"` // project or global
	Path   string `json:"path"`   // its preset.yaml
	// Lead is the lead's target ladder, first target first.
	Lead  []string        `json:"lead,omitempty"`
	Roles []presetsRoleJS `json:"roles,omitempty"`
	// Error is why the preset cannot run: it does not load, or its name runs something else.
	Error string `json:"error,omitempty"`
}

type presetsRoleJS struct {
	Name    string   `json:"name"`
	Mode    string   `json:"mode"` // native, consult or delegate
	Targets []string `json:"targets"`
	When    []string `json:"when,omitempty"`
}

func (a *app) printPresetsJSON(repo string) error {
	globalDir := a.cfg.GlobalPresetsDir()
	doc := presetsJSON{Version: 1, Presets: []presetsEntryJS{}}
	for _, name := range preset.List(repo, globalDir) {
		entry := presetsEntryJS{Name: name, Source: "project", Path: preset.Path(repo, globalDir, name)}
		if preset.Origin(repo, globalDir, name) {
			entry.Source = "global"
		}
		p, err := preset.Load(repo, globalDir, name)
		var le *preset.LoadError
		switch {
		case errors.As(err, &le):
			entry.Error = strings.Join(le.Detail, " ")
		case err != nil:
			return err
		default:
			entry.Lead = targetStrings(p.LeadTargets)
			for _, r := range p.Roles {
				entry.Roles = append(entry.Roles, presetsRoleJS{Name: r.Name, Mode: r.Mode, Targets: targetStrings(r.Targets), When: r.When})
			}
			entry.Error = presetNameTaken(name)
		}
		doc.Presets = append(doc.Presets, entry)
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

func targetStrings(ladder []agents.Target) []string {
	out := make([]string, len(ladder))
	for i, t := range ladder {
		out[i] = t.String()
	}
	return out
}
