package box

import (
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// A name beside a protected folder that sorts between the folder and its files (hooks.json or
// hooks-old beside hooks, .claude-old beside .claude) must not hide the folder's files from the
// rules: a census lists a folder's files right after it, which is not the order of the names as
// text.
func TestFilesystemSnapshotFindsProtectedFilesBesideSimilarNames(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./tools/check.sh"}]}`, 0644)
	putHostFile(t, repo, ".claude/hooks/gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".claude/hooks-old/gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".claude/hooks.bak", "\n", 0644)
	putHostFile(t, repo, ".claude-old/settings.json", "{}\n", 0644)
	putHostFile(t, repo, ".claude.md", "\n", 0644)
	putHostFile(t, repo, ".codex/hooks/gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".codex/hooks.json", "{}\n", 0644)
	putHostFile(t, repo, ".codex-old/config.toml", "\n", 0644)
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	putHostFile(t, repo, "tools-old/check.sh", "true\n", 0755)
	putHostFile(t, repo, "tools.md", "\n", 0644)
	_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".claude/settings.json": fsfilter.ReadOnly, ".claude/hooks": fsfilter.Frozen, ".claude/hooks/gate.sh": fsfilter.Frozen,
		".codex/hooks": fsfilter.Frozen, ".codex/hooks/gate.sh": fsfilter.Frozen, ".codex/hooks.json": fsfilter.ReadOnly,
		"tools/check.sh":            fsfilter.ReadOnly,
		".claude/hooks-old/gate.sh": 0, ".claude/hooks.bak": 0, ".claude-old/settings.json": 0, ".codex-old/config.toml": 0, "tools-old/check.sh": 0,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	for _, name := range []string{".claude/settings.json", ".claude/hooks", ".codex/hooks.json", "tools/check.sh", ".claude", ".codex"} {
		if flag, absent := reserved[name]; absent {
			t.Errorf("%s exists and is reserved as absent (%d)", name, flag)
		}
	}
}
