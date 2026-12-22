package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
)

// modelsJSON is coop models --json: the menu's blocks, by agent.
type modelsJSON struct {
	Version int             `json:"version"`
	Agents  []modelsAgentJS `json:"agents"`
	// Servers are the signed-in inference servers, each with its own models.
	Servers []modelsServerJS `json:"servers,omitempty"`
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

// modelsServerJS is OpenRouter, the server on this computer or one the person runs. Name is what a
// target calls it; Agent and Account are the run it stands for. Models are the aliases a target
// spells; IDs gives the server's own ID of each alias that differs from it.
type modelsServerJS struct {
	Name    string            `json:"name"`
	Agent   string            `json:"agent"`
	Account string            `json:"account"`
	Kind    string            `json:"kind"`
	Models  []string          `json:"models"`
	IDs     map[string]string `json:"ids,omitempty"`
}

func (a *app) printModelsJSON(names []string, causes map[string]string, servers []modelsServerJS) error {
	doc := modelsJSON{Version: 1, Agents: []modelsAgentJS{}, Servers: servers}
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

// modelServers reads the signed-in inference servers. It holds no key: only each one's name, kind
// and the models its account names.
func (a *app) modelServers() []modelsServerJS {
	agent := agents.ServerProvider
	names, _ := box.EffectiveProfiles(a.cfg, agent)
	slices.Sort(names)
	var out []modelsServerJS
	for _, account := range names {
		backend := box.AccountBackend(a.cfg, agent, account)
		name := agents.ServerName(account)
		if backend == nil || name == "" {
			continue
		}
		server := modelsServerJS{Name: name, Agent: agent, Account: account, Kind: backend.Kind,
			Models: make([]string, 0, len(backend.Models)), IDs: map[string]string{}}
		for alias, id := range backend.Models {
			server.Models = append(server.Models, alias)
			if id != alias {
				server.IDs[alias] = id
			}
		}
		slices.Sort(server.Models)
		out = append(out, server)
	}
	return out
}
