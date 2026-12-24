package agent

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The approved registry and downloaded marketplace must travel together.
// A marker from the client alone cannot stand in for the catalog.
func (claudeAgent) RestoreMarketplace(dir string) error {
	const official = "claude-plugins-official"
	plugins := filepath.Join(dir, "plugins")
	registry, _, err := readJSONDefaults(filepath.Join(plugins, "known_marketplaces.json"))
	if err != nil {
		return nil
	}
	if _, ok := registry[official].(map[string]any); !ok {
		return nil
	}
	source := filepath.Join(plugins, "marketplaces", official)
	rev, err := os.ReadFile(filepath.Join(source, ".gcs-sha"))
	if err != nil {
		return nil
	}
	if id, err := hex.DecodeString(strings.TrimSpace(string(rev))); err != nil || len(id) != 20 {
		return nil
	}
	catalog, _, err := readJSONDefaults(filepath.Join(source, ".claude-plugin", "marketplace.json"))
	if err != nil || catalog["name"] != official {
		return nil
	}
	if _, ok := catalog["plugins"].([]any); !ok {
		return nil
	}
	path := filepath.Join(dir, ".claude.json")
	doc, _, err := readJSONDefaults(path)
	if err != nil {
		return err
	}
	doc["officialMarketplaceAutoInstalled"] = true
	return writeJSONFile(path, doc, 0600)
}

// The account document mixes display preferences and startup counters with
// credentials, server commands and trust decisions. Decode exact names and
// types only. Even a known key must never carry an object from an old box.
func (claudeAgent) HistoryFiles() (prompts, preferences string) {
	return "history.jsonl", ".claude.json"
}

func (claudeAgent) Preferences(data []byte) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if len(data) == 0 {
		return out, nil
	}
	values, err := nativePublicObject(data)
	if err != nil {
		return nil, err
	}
	for key, value := range values {
		if string(value) == "null" {
			continue
		}
		switch key {
		case "numStartups", "migrationVersion":
			var n uint32
			if json.Unmarshal(value, &n) != nil {
				continue
			}
		case "verbose", "showTurnDuration", "autoCompactEnabled", "showTodos", "terminalProgressBarEnabled":
			var enabled bool
			if json.Unmarshal(value, &enabled) != nil {
				continue
			}
		case "theme", "editorMode":
			var v string
			if json.Unmarshal(value, &v) != nil {
				continue
			}
			permitted := []string{"dark", "light", "dark-daltonized", "light-daltonized", "dark-ansi", "light-ansi"}
			if key == "editorMode" {
				permitted = []string{"normal", "vim"}
			}
			if !slices.Contains(permitted, v) {
				continue
			}
		default:
			continue
		}
		out[key] = value
	}
	return out, nil
}
