package hostsurface

import (
	"bytes"
	"encoding/json"
	"path"
	"strings"

	"github.com/AndrewDryga/coop/internal/gitdiff"
)

// RunsHeading is the title over a list of Finding rows.
const RunsHeading = "Runs on this computer"

// Row is the finding as one line of such a list: the path, made safe to print by safe, and what
// runs it.
func (f Finding) Row(safe func(string) string) string {
	return safe(f.Path) + " — " + f.When
}

// Content reads one changed file before and after the change. ok is false when either side could
// not be read; old is empty for a file the change adds.
type Content func(change gitdiff.Change) (old, new []byte, ok bool)

// Runs lists the changed files that run on this computer, for every place that tells a person
// what a change brings: each with the sentence saying when it runs and the name of what runs it.
// It is the Classify table and the configured paths, plus the files below that a person is told
// about and no merge waits for: agents edit them in ordinary work.
//
// package.json counts only when its "scripts" differ, which needs read: with a nil read it is
// never listed, and one whose contents could not be read is listed. A rename's new path counts;
// results are sorted by path and deduplicated. Display escaping belongs to the caller.
func (c Configured) Runs(changes []gitdiff.Change, read Content) []Finding {
	return c.list(changes, func(change gitdiff.Change) surface {
		if s := c.classify(change.Status, change.Path); s.reason != "" {
			return s
		}
		return c.told(change, read)
	})
}

// told is the rows Runs adds to Classify. None is automatic in Classify's sense: the tier decides
// what a merge refuses, and these never do.
func (c Configured) told(change gitdiff.Change, read Content) surface {
	if change.Status != "" && change.Status[0] == 'D' {
		return surface{}
	}
	p := Key(strings.ReplaceAll(change.Path, "\\", "/"))
	base := path.Base(p)
	if folder := Key(path.Clean(strings.ReplaceAll(c.HooksFolder, "\\", "/"))); c.HooksFolder != "" && folder != "." && strings.HasPrefix(p, folder+"/") {
		return surface{reason: hookReason, when: whenGitHook}
	}
	switch base {
	case "lefthook.yml", "lefthook.yaml", ".lefthook.yml", ".lefthook.yaml":
		return surface{reason: "Runs on Git commits through Lefthook.", when: whenGitHook}
	case "package.json":
		if read == nil {
			return surface{}
		}
		if old, updated, ok := read(change); ok && !ScriptsDiffer(old, updated) {
			return surface{}
		}
		return surface{reason: "Runs when you use npm scripts or install packages.", when: "npm scripts"}
	case "build.rs":
		return surface{reason: "Runs when you build with cargo.", when: "cargo build"}
	case "setup.py":
		return surface{reason: "Runs when you install the package with pip.", when: "pip install"}
	case "opencode.json", "opencode.jsonc":
		return surface{reason: agentConfigReason, when: whenAgent}
	case "compose.yml", "compose.yaml", "docker-compose.yml", "docker-compose.yaml":
		return surface{reason: "Starts containers when you use docker compose.", when: whenCompose}
	}
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || strings.HasSuffix(base, ".dockerfile") {
		return surface{reason: "Runs build steps when you build the image.", when: whenImage}
	}
	return surface{}
}

// ScriptsDiffer reports whether two copies of a package.json hold different "scripts": the commands
// npm, yarn and pnpm run by name and around an install. A changed dependency, version or key order
// is no difference. old is empty for a new file. A new copy that is not a JSON object counts as
// different from any other bytes, because nothing can say what it holds.
func ScriptsDiffer(old, updated []byte) bool {
	after, ok := packageScripts(updated)
	if !ok {
		return !bytes.Equal(old, updated)
	}
	before, _ := packageScripts(old)
	return before != after
}

// packageScripts is the "scripts" object of a package.json with its keys sorted and its values
// compact, "" when it has none or an empty one. The key is matched exactly and its last copy
// wins, as npm reads it. ok is false when data is not a JSON object.
func packageScripts(data []byte) (scripts string, ok bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || top == nil {
		return "", false
	}
	raw, has := top["scripts"]
	if !has {
		return "", true
	}
	var named map[string]json.RawMessage
	if json.Unmarshal(raw, &named) != nil { // not an object: compared as it is written
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil {
			return "", false
		}
		return compact.String(), true
	}
	if len(named) == 0 {
		return "", true
	}
	sorted, err := json.Marshal(named)
	if err != nil {
		return "", false
	}
	return string(sorted), true
}

// Between is the Content of a change between two revisions, given at, which reads one file as one
// revision holds it. A file the change adds has no old copy to read.
func Between(oldRev, newRev string, at func(rev, path string) ([]byte, bool)) Content {
	return func(change gitdiff.Change) (old, updated []byte, ok bool) {
		if updated, ok = at(newRev, change.Path); !ok {
			return nil, nil, false
		}
		if change.Status != "" && change.Status[0] == 'A' {
			return nil, updated, true
		}
		from := change.OldPath
		if from == "" {
			from = change.Path
		}
		old, ok = at(oldRev, from)
		return old, updated, ok
	}
}
