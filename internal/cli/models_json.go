package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// modelsJSON is coop models --json: the menu's blocks, by agent.
type modelsJSON struct {
	Version int             `json:"version"`
	Agents  []modelsAgentJS `json:"agents"`
}

type modelsAgentJS struct {
	Agent  string   `json:"agent"`
	Models []string `json:"models"`
	// List is catalog (fetched and current), saved (an older fetched list) or examples (bundled).
	List      string     `json:"list"`
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
	// RefreshError is why the list could not be made current.
	RefreshError string `json:"refresh_error,omitempty"`
	// Versions are the full ids to pin under an alias in Models, newest first.
	Versions map[string][]string `json:"versions,omitempty"`
	// DefaultModel is the standing COOP_<AGENT>_MODEL.
	DefaultModel string `json:"default_model,omitempty"`
	Effort       bool   `json:"effort"` // the agent takes a /effort
	// Efforts are the levels Coop knows the agent takes; absent when its CLI judges the level.
	Efforts []string `json:"efforts,omitempty"`
}

func (a *app) printModelsJSON(names []string, causes map[string]string) error {
	doc := modelsJSON{Version: 1, Agents: []modelsAgentJS{}}
	for _, agent := range names {
		ag, _ := agents.Get(agent)
		cause, failed := causes[agent]
		menu := a.modelMenuEntry(agent, ag, cause, failed)
		entry := modelsAgentJS{
			Agent: agent, Models: append([]string{}, menu.ids...), List: menu.list,
			Versions:     ag.ModelCatalog().Versions,
			DefaultModel: a.cfg.AgentModelDefault(agent),
			Effort:       agents.SupportsEffort(ag), Efforts: ag.Effort().Levels,
			RefreshError: menu.why,
		}
		if !menu.fetchedAt.IsZero() {
			at := menu.fetchedAt.UTC()
			entry.FetchedAt = &at
		}
		doc.Agents = append(doc.Agents, entry)
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}
