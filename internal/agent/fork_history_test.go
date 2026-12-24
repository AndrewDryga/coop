package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestImportForkHistory(t *testing.T) {
	const cwd = "/sample/project-one"
	const sibling = "/sample/project.one"
	const id = "10a368ca-84d5-45fe-b9e0-01d1b7be4cbb"
	const foreign = "bbb368ca-84d5-45fe-b9e0-01d1b7be4cbb"
	const prior = "ccc368ca-84d5-45fe-b9e0-01d1b7be4cbb"
	const mixed = "ddd368ca-84d5-45fe-b9e0-01d1b7be4cbb"
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			from, to := t.TempDir(), t.TempDir()
			put := func(rel, data string) { t.Helper(); mustWriteSessionHistory(t, filepath.Join(from, rel), data) }
			put("settings.json", "old preferences")
			put("auth.json", "account")
			put("shell_snapshots/snapshot", "unused")
			put("agents/template.md", "draft")
			before := time.Now().Add(-time.Hour)
			var kept, excluded []string
			for _, pair := range [][2]string{{cwd, id}, {sibling, foreign}, {cwd, prior}} {
				ws, sid := pair[0], pair[1]
				var main string
				switch name {
				case "claude":
					base := "projects/" + ClaudeProjectKey(ws) + "/"
					main = base + sid + ".jsonl"
					put(main, fmt.Sprintf("{\"type\":\"snapshot\"}\n{\"cwd\":%q,\"sessionId\":%q}\n", ws, sid))
					put(base+sid+"/subagents/a.jsonl", "history")
					if sid == id {
						kept = append(kept, base+id+"/subagents/a.jsonl")
					}
				case "codex":
					main = "archived_sessions/rollout-" + sid + ".jsonl"
					put(main, fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q,\"source\":\"acp\"}}\n", sid, ws))
				case "grok":
					prefix := "sessions/bucket-" + sid + "/"
					put(prefix+".cwd", ws)
					main = prefix + sid + "/summary.json"
					put(main, "{}")
					put(prefix+sid+"/events.jsonl", "history")
					if sid == id {
						kept = append(kept, prefix+".cwd", prefix+id+"/events.jsonl")
					}
				case "antigravity":
					main = antigravityState + "/conversations/" + sid + ".db"
					put(main, "conversation")
					put(antigravityState+"/brain/"+sid+"/transcript.jsonl", "history")
					if sid == id {
						kept = append(kept, antigravityState+"/brain/"+id+"/transcript.jsonl")
					}
				default:
					t.Fatal("missing provider fixture")
				}
				if sid == id {
					kept = append(kept, main)
				} else {
					excluded = append(excluded, main)
				}
				if sid == prior {
					then := before.Add(-time.Hour)
					if err := os.Chtimes(filepath.Join(from, main), then, then); err != nil {
						t.Fatal(err)
					}
				}
			}
			if name == "antigravity" {
				writeAntigravityIndex(t, from, map[string][]string{id: {cwd}, foreign: {sibling}, mixed: {cwd, sibling}, prior: {cwd}}, map[string]string{cwd: id, sibling: foreign})
				put(antigravityState+"/conversations/"+mixed+".db", "mixed")
				excluded = append(excluded, antigravityState+"/conversations/"+mixed+".db")
			}
			a, _ := Get(name)
			ids, err := ImportForkHistory(t.Context(), a, from, to, cwd, before)
			if err != nil || len(ids) != 1 || !ids[id] {
				t.Fatalf("imported %v, %v", ids, err)
			}
			if _, ok := a.Resume(&config.Config{}, to, cwd, id); !ok {
				t.Fatal("lost exact resume")
			}
			if _, ok := a.Resume(&config.Config{}, to, sibling, foreign); ok {
				t.Fatal("foreign resume")
			}
			for _, rel := range kept {
				want, err := os.ReadFile(filepath.Join(from, rel))
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(to, rel))
				if err != nil || string(got) != string(want) {
					t.Fatalf("%s: %q want %q, %v", rel, got, want, err)
				}
			}
			for _, rel := range append(excluded, "settings.json", "auth.json", "shell_snapshots", "agents") {
				if _, err := os.Lstat(filepath.Join(to, rel)); !os.IsNotExist(err) {
					t.Fatalf("copied %s: %v", rel, err)
				}
			}
		})
	}
}
