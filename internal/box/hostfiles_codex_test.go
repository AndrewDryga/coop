package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
)

const codexSettings = `model = "gpt-5"

[[hooks.PreToolUse]]
matcher = "Bash"

[[hooks.PreToolUse.hooks]]
type = "command"
command = "bash tools/codex-gate.sh --fast"

[mcp_servers.docs]
command = "node"
args = ["tools/mcp.js"]

[mcp_servers.remote]
url = "https://example.com/mcp"
`

// Codex on the host runs what a trusted project's .codex/config.toml and hooks.json name and
// reads its rules folder, so the box reads those, the hooks folder and each script a command
// names, and never changes them. The rest of .codex stays the box's to write: skills, which is
// often a link into .agent, and agents.
func TestFilesystemSnapshotProtectsCodexHostFiles(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".codex/config.toml", codexSettings, 0644)
	putHostFile(t, repo, ".codex/hooks.json", `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "./tools/start.sh"}]}]}}`, 0644)
	putHostFile(t, repo, ".codex/hooks/gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".codex/rules/default.rules", "\n", 0644)
	putHostFile(t, repo, ".codex/agents/reviewer.toml", "\n", 0644)
	putHostFile(t, repo, ".codex/notes.md", "\n", 0644)
	putHostFile(t, repo, ".agent/skills/review/SKILL.md", "x\n", 0644)
	putHostFile(t, repo, "tools/codex-gate.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/mcp.js", "\n", 0644)
	putHostFile(t, repo, "sub/.codex/config.toml", "\n", 0644)
	if err := os.Symlink("../.agent/skills", filepath.Join(repo, ".codex/skills")); err != nil {
		t.Fatal(err)
	}
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".codex/config.toml": fsfilter.ReadOnly, ".codex/hooks.json": fsfilter.ReadOnly,
		".codex/hooks": fsfilter.Frozen, ".codex/hooks/gate.sh": fsfilter.Frozen,
		".codex/rules": fsfilter.Frozen, ".codex/rules/default.rules": fsfilter.Frozen,
		"tools/codex-gate.sh": fsfilter.ReadOnly, "tools/mcp.js": fsfilter.ReadOnly,
		".codex": 0, ".codex/skills": 0, ".codex/agents": 0, ".codex/agents/reviewer.toml": 0, ".codex/notes.md": 0,
		".agent/skills/review/SKILL.md": 0, "sub/.codex/config.toml": 0, "tools": 0,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	if reserved["tools/start.sh"] != fsfilter.ReadOnly {
		t.Errorf("the absent script hooks.json names is not reserved: %v", reserved)
	}
	for name := range reserved {
		if strings.HasPrefix(name, ".codex") {
			t.Errorf("reserved %s in a project that has every Codex path", name)
		}
	}
	if len(s.claudeUnread)+len(s.codexUnread) != 0 {
		t.Errorf("unread commands: %q, %q", s.claudeUnread, s.codexUnread)
	}
	for _, rel := range []string{".codex/config.toml", ".codex/hooks/gate.sh", ".codex/rules/default.rules", "tools/mcp.js"} {
		if !slices.Contains(s.claudePaths, rel) {
			t.Errorf("%s is not among the files a box gets a copy of: %v", rel, s.claudePaths)
		}
	}
}

// A project with no .codex yet: the box may make the folder, for skills and agents, and nothing
// else under that name, and the protected names inside are reserved.
func TestFilesystemSnapshotReservesAbsentCodexPaths(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	want := map[string]uint32{
		".codex": fsfilter.Folder, ".codex/config.toml": fsfilter.ReadOnly, ".codex/hooks.json": fsfilter.ReadOnly,
		".codex/hooks": fsfilter.Frozen, ".codex/rules": fsfilter.Frozen,
	}
	for name, flag := range want {
		if reserved[name] != flag {
			t.Errorf("reserved %s = %d, want %d", name, reserved[name], flag)
		}
	}
	for name := range reserved {
		if _, known := want[name]; strings.HasPrefix(name, ".codex") && !known {
			t.Errorf("reserved %s, which must stay free", name)
		}
	}
	for name := range entries {
		if strings.HasPrefix(name, ".codex") {
			t.Errorf("entry %s for a path that does not exist", name)
		}
	}
	// With the folder there, as after the box made .codex/skills, the names inside stay reserved.
	putHostFile(t, repo, ".codex/skills/x/SKILL.md", "x\n", 0644)
	_, entries, reserved = snapshotFlags(t, repo, fsfilter.Profile{})
	if _, folder := reserved[".codex"]; folder || reserved[".codex/config.toml"] != fsfilter.ReadOnly || reserved[".codex/rules"] != fsfilter.Frozen || entries[".codex/skills/x/SKILL.md"] != 0 {
		t.Errorf("entries %v, reserved %v", entries, reserved)
	}
}

// A Mac opens .Codex/Config.toml as .codex/config.toml, and a .codex that is a link leads to the
// folder Codex reads: the disk's own names are protected either way.
func TestFilesystemSnapshotProtectsCodexFilesUnderOtherNames(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".Codex/Config.toml", "", 0644)
	putHostFile(t, repo, ".Codex/Rules/a.rules", "\n", 0644)
	_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{Fold: true, Normalize: true})
	if entries[".Codex/Config.toml"] != fsfilter.ReadOnly || entries[".Codex/Rules"] != fsfilter.Frozen || entries[".Codex/Rules/a.rules"] != fsfilter.Frozen ||
		reserved[".Codex/hooks.json"] != fsfilter.ReadOnly || reserved[".codex"] != 0 || reserved[".codex/config.toml"] != 0 {
		t.Errorf("entries %v, reserved %v", entries, reserved)
	}

	linked := fixture(t)
	putHostFile(t, linked, "agents/codex/config.toml", "", 0644)
	putHostFile(t, linked, "agents/codex/skills/x/SKILL.md", "x\n", 0644)
	if err := os.Symlink("agents/codex", filepath.Join(linked, ".codex")); err != nil {
		t.Fatal(err)
	}
	_, entries, reserved = snapshotFlags(t, linked, fsfilter.Profile{})
	if entries[".codex"] != fsfilter.ReadOnly || entries["agents/codex/config.toml"] != fsfilter.ReadOnly || entries["agents/codex/skills/x/SKILL.md"] != 0 ||
		reserved["agents/codex/hooks"] != fsfilter.Frozen || reserved["agents/codex/rules"] != fsfilter.Frozen {
		t.Errorf("behind a link: entries %v, reserved %v", entries, reserved)
	}
}

// Settings co:op cannot parse or read to the end protect what was read, and the launch says so.
func TestFilesystemSnapshotCodexSettingsThatCannotBeRead(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".codex/config.toml", "[mcp_servers.a]\ncommand = \"npx\"\nargs = [\"some-mcp\"]\n", 0644)
	s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if entries[".codex/config.toml"] != fsfilter.ReadOnly || len(s.codexUnread) != 1 || !strings.Contains(s.codexUnread[0], "npx some-mcp") || len(s.claudeUnread) != 0 {
		t.Errorf("entries %v, unread %q", entries, s.codexUnread)
	}
	putHostFile(t, repo, ".codex/config.toml", "this is = not [toml\n", 0644)
	if s, entries, _ = snapshotFlags(t, repo, fsfilter.Profile{}); entries[".codex/config.toml"] != fsfilter.ReadOnly || len(s.codexUnread) != 0 {
		t.Errorf("unparsable settings: entries %v, unread %q", entries, s.codexUnread)
	}
}

// A kept service is not restarted because the owner saved a Codex file: the files count by name
// and rule. A script the settings name for the first time is a new name.
func TestCodexHostFilesCountInTheServiceDigestByName(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".codex/config.toml", codexSettings, 0644)
	putHostFile(t, repo, ".codex/rules/default.rules", "\n", 0644)
	putHostFile(t, repo, "tools/codex-gate.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/mcp.js", "\n", 0644)
	putHostFile(t, repo, "tools/other.sh", "true\n", 0755)
	digest := func() string {
		t.Helper()
		next, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sum, err := next.digest()
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	save := func(name, body string) {
		t.Helper()
		putHostFile(t, repo, name+".next", body, 0644)
		if err := os.Rename(filepath.Join(repo, name+".next"), filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	before := digest()
	save(".codex/config.toml", codexSettings+"\n# edited\n")
	save(".codex/rules/default.rules", "# edited\n")
	putHostFile(t, repo, ".codex/rules/new.rules", "\n", 0644)
	putHostFile(t, repo, ".codex/hooks.json", "{}\n", 0644)
	putHostFile(t, repo, ".codex/hooks/new.sh", "true\n", 0755)
	if digest() != before {
		t.Error("a host save of Codex settings, hooks or rules changed the service protection digest")
	}
	save(".codex/config.toml", codexSettings+"\n[mcp_servers.other]\ncommand = \"./tools/other.sh\"\n")
	if digest() == before {
		t.Error("a script the settings name for the first time kept the service protection digest")
	}
}

// A box changes a Codex file as it changes a Claude Code one: through its proposal folder and a
// person's yes. A proposed settings file names the project scripts it would run.
func TestHostFilesProposeAndPublishCodexFiles(t *testing.T) {
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".codex/config.toml", codexSettings, 0644)
	putHostFile(t, repo, ".codex/hooks/gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".codex/skills/x/SKILL.md", "x\n", 0644)
	putHostFile(t, repo, "tools/codex-gate.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/mcp.js", "\n", 0644)
	putHostFile(t, repo, "tools/new.sh", "true\n", 0755)
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "codex", "")
	if err != nil || box == nil {
		t.Fatal(box, err)
	}
	t.Cleanup(box.close)
	files := box.Source()
	for _, rel := range []string{".codex/config.toml", ".codex/hooks/gate.sh", "tools/codex-gate.sh", "tools/mcp.js"} {
		if hostFileBody(t, filepath.Join(files, rel)) != hostFileBody(t, filepath.Join(repo, rel)) {
			t.Errorf("%s was not seeded", rel)
		}
	}
	if _, err := os.Lstat(filepath.Join(files, ".codex/skills")); err == nil {
		t.Error(".codex/skills was seeded: the box writes it in the project")
	}
	manifest, err := readHostFilesManifest(repo, box.home, box.id)
	if err != nil || !slices.Equal(manifest.Protected, []string{"tools/codex-gate.sh", "tools/mcp.js"}) {
		t.Fatalf("protected = %q, %v", manifest.Protected, err)
	}

	putHostFile(t, files, ".codex/config.toml", codexSettings+"\n[mcp_servers.new]\ncommand = \"./tools/new.sh\"\n", 0644)
	putHostFile(t, files, ".codex/hooks.json", "{}\n", 0644)
	putHostFile(t, files, ".codex/rules/allow.rules", "\n", 0644)
	putHostFile(t, files, ".codex/hooks/gate.sh", "true # changed\n", 0755)
	putHostFile(t, files, ".codex/skills/y/SKILL.md", "ordinary\n", 0644)
	putHostFile(t, files, ".codex/agents/a.toml", "ordinary\n", 0644)
	review := hostFileReview(t, repo)
	want := []string{"modify .codex/config.toml", "create .codex/hooks.json", "modify .codex/hooks/gate.sh", "create .codex/rules/allow.rules"}
	if got := hostFileOperations(review); !slices.Equal(got, want) {
		t.Fatalf("changes = %q", got)
	}
	for _, c := range review.Changes {
		if !strings.HasPrefix(c.Trigger, "Codex ") {
			t.Errorf("%s trigger = %q", c.Path, c.Trigger)
		}
	}
	// The proposed settings run a script this box does not protect yet.
	if c := review.Changes[0]; !slices.Equal(c.Names, []string{"tools/new.sh"}) || len(c.Unread) != 0 {
		t.Fatalf("names %q, unread %q", c.Names, c.Unread)
	}
	result, err := review.Publish(t.Context())
	if err != nil || len(result.Published) != 4 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	for rel, body := range map[string]string{".codex/hooks.json": "{}\n", ".codex/rules/allow.rules": "\n", ".codex/hooks/gate.sh": "true # changed\n",
		".codex/skills/y/SKILL.md": "absent", ".codex/agents/a.toml": "absent", ".claude": "absent"} {
		if got := hostFileBody(t, filepath.Join(repo, rel)); got != body {
			t.Errorf("%s = %q, want %q", rel, got, body)
		}
	}
	if !strings.Contains(hostFileBody(t, filepath.Join(repo, ".codex/config.toml")), "tools/new.sh") {
		t.Error("the settings were not published")
	}
	// The script the applied settings name can be proposed by the running box from now on.
	putHostFile(t, files, "tools/new.sh", "true # changed\n", 0755)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"create tools/new.sh conflict"}) {
		t.Fatalf("a script the settings name is not a proposal: %q", got)
	}
}

// The note a box's agents read names the Codex files next to the Claude Code ones.
func TestHostFilesNoteNamesTheCodexFiles(t *testing.T) {
	for _, name := range []string{".codex/config.toml", ".codex/hooks.json", ".codex/hooks/", ".codex/rules/"} {
		if !strings.Contains(hostFilesNote, name) {
			t.Errorf("the note does not name %s", name)
		}
	}
}
