package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
)

func putHostFile(t *testing.T, repo, rel, body string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func snapshotFlags(t *testing.T, repo string, profile fsfilter.Profile) (*filesystemSnapshot, map[string]uint32, map[string]uint32) {
	t.Helper()
	s, err := captureFilesystemSnapshot(repo, profile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, reserved := map[string]uint32{}, map[string]uint32{}
	for _, e := range s.policy.Entries {
		entries[e.Path] = e.Flags
	}
	for _, e := range s.policy.Reserved {
		if _, exists := s.objects[e.Path]; exists {
			t.Errorf("reserved path %s exists", e.Path)
		}
		reserved[e.Path] = e.Flags
	}
	return s, entries, reserved
}

const hookSettings = `{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [
	{"type": "command", "command": "\"$CLAUDE_PROJECT_DIR\"/.claude/hooks/commit-gate.sh"},
	{"type": "command", "command": "bash tools/check.sh --fast"},
	{"type": "command", "command": "./tools/link.sh"},
	{"type": "command", "command": "tools/behind-link/x.sh"},
	{"type": "command", "command": "/usr/local/bin/outside"},
	{"type": "command", "command": "tools/missing.sh"},
	{"type": "command", "command": "make check"}
]}]}}`

// Claude Code on the host runs what the project's settings name, so the box reads the settings, the
// hooks folder and each script a command names, and never changes them. The rest of .claude stays
// the box's to write: worktrees are whole checkouts and skills are ordinary files.
func TestFilesystemSnapshotProtectsClaudeHostFiles(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".claude/settings.json", hookSettings, 0644)
	putHostFile(t, repo, ".claude/hooks/commit-gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".claude/hooks/lib/common.sh", "true\n", 0644)
	putHostFile(t, repo, ".claude/skills/review/SKILL.md", "x\n", 0644)
	putHostFile(t, repo, ".claude/worktrees/a/.claude/settings.json", "{}\n", 0644)
	putHostFile(t, repo, ".mcp.json", "{}\n", 0644)
	putHostFile(t, repo, "sub/.mcp.json", "{}\n", 0644)
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/real/x.sh", "true\n", 0755)
	putHostFile(t, repo, "sub/.claude/settings.json", "{}\n", 0644)
	// A named script that is a link, and one behind a link: the link cannot be pointed elsewhere
	// and the file it leads to is read-only.
	if err := os.Symlink("check.sh", filepath.Join(repo, "tools/link.sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(repo, "tools/behind-link")); err != nil {
		t.Fatal(err)
	}
	// A script that already has a second name in the project is labelled through that name too.
	if err := os.Link(filepath.Join(repo, "tools/check.sh"), filepath.Join(repo, "src/check-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(repo, ".claude/hooks/commit-gate.sh"), filepath.Join(repo, "src/gate-alias")); err != nil {
		t.Fatal(err)
	}
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".claude/settings.json": fsfilter.ReadOnly, ".mcp.json": fsfilter.ReadOnly,
		// The gate is in the frozen folder and a command names it, so it carries both rules.
		".claude/hooks": fsfilter.Frozen, ".claude/hooks/commit-gate.sh": fsfilter.Frozen | fsfilter.ReadOnly,
		".claude/hooks/lib": fsfilter.Frozen, ".claude/hooks/lib/common.sh": fsfilter.Frozen,
		"tools/check.sh": fsfilter.ReadOnly, "src/check-alias": fsfilter.ReadOnly, "src/gate-alias": fsfilter.Frozen | fsfilter.ReadOnly,
		"tools/link.sh": fsfilter.ReadOnly, "tools/behind-link": fsfilter.ReadOnly, "tools/real/x.sh": fsfilter.ReadOnly,
		".claude": fsfilter.Folder, ".claude/skills": 0, ".claude/skills/review/SKILL.md": 0, ".claude/worktrees": 0,
		".claude/worktrees/a/.claude/settings.json": 0, "sub/.claude/settings.json": 0, "sub/.mcp.json": 0,
		"tools/real": fsfilter.Folder, "tools": fsfilter.Folder,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	want := map[string]uint32{".claude/settings.local.json": fsfilter.ReadOnly, ".claude/.coop-publish": fsfilter.Frozen, "tools/missing.sh": fsfilter.ReadOnly}
	for _, dir := range []string{".agent", ".agent/tmp"} {
		if _, err := os.Stat(filepath.Join(repo, dir)); os.IsNotExist(err) {
			want[dir] = fsfilter.Folder
		}
	}
	want[desktopBrief] = fsfilter.Frozen
	for name, flag := range reserved {
		if !strings.HasPrefix(name, ".git/") && !strings.HasPrefix(name, ".codex") && want[name] != flag {
			t.Errorf("reserved %s = %d", name, flag)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("not reserved: %v", want)
	}
	if len(s.claudeUnread) != 0 {
		t.Errorf("unread commands: %q", s.claudeUnread)
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	// The running admission pinned these files, so a replaced one is asked about again.
	putHostFile(t, repo, ".claude/settings.json.next", "{}\n", 0644)
	if err := os.Rename(filepath.Join(repo, ".claude/settings.json.next"), filepath.Join(repo, ".claude/settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := s.revalidate(); err == nil {
		t.Fatal("replaced settings did not require admission")
	}
}

// A kept service is reused only while its rules are this launch's. The host's files count by name
// and rule, not by which file is behind the name: an editor replaces settings.json on every save
// and Git replaces .git/config, and neither restarts a database. A name the rules did not have,
// such as a script the settings name for the first time, does.
func TestClaudeHostFilesCountInTheServiceDigestByName(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./tools/check.sh"}]}`, 0644)
	putHostFile(t, repo, ".claude/hooks/commit-gate.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/other.sh", "true\n", 0755)
	putHostFile(t, repo, ".git/config", "[core]\n", 0644)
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
	save(".claude/settings.json", `{"hooks":[{"command":"./tools/check.sh --fast"}]}`)
	save(".claude/hooks/commit-gate.sh", "true # edited\n")
	save("tools/check.sh", "true # edited\n")
	save(".git/config", "[core]\n\tbare = false\n")
	// A file made under a reserved name has the rule the name had, and a new file in the frozen
	// hooks folder is under the folder's rule.
	putHostFile(t, repo, ".claude/settings.local.json", "{}\n", 0644)
	putHostFile(t, repo, ".claude/hooks/new.sh", "true\n", 0755)
	if digest() != before {
		t.Error("a host save of Claude settings, hooks or Git settings changed the service protection digest")
	}
	save(".claude/settings.json", `{"hooks":[{"command":"./tools/check.sh"},{"command":"./tools/other.sh"}]}`)
	named := digest()
	if named == before {
		t.Error("a script the settings name for the first time kept the service protection digest")
	}
	putHostFile(t, repo, ".git/hooks/pre-commit", "true\n", 0755)
	if digest() != named {
		t.Error("a new file in Git's frozen hooks folder changed the digest")
	}
	putHostFile(t, repo, "late.pem", "secret", 0600)
	if digest() == named {
		t.Error("a new secret kept the service protection digest")
	}
}

// A project with no .claude yet: the box may make the folder, for worktrees and skills, and nothing
// else under that name, and the protected names inside are reserved. With the folder there and no
// hooks, the hooks folder is reserved whole.
func TestFilesystemSnapshotReservesAbsentClaudePaths(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".claude": fsfilter.Folder, ".claude/hooks": fsfilter.Frozen, ".claude/.coop-publish": fsfilter.Frozen,
		".claude/settings.json": fsfilter.ReadOnly, ".claude/settings.local.json": fsfilter.ReadOnly, ".mcp.json": fsfilter.ReadOnly,
	} {
		if reserved[name] != want {
			t.Errorf("reserved %s = %d, want %d", name, reserved[name], want)
		}
	}
	for name := range entries {
		if strings.HasPrefix(name, ".claude") {
			t.Errorf("entry %s for a path that does not exist", name)
		}
	}
	if !s.claude {
		t.Error("the protection does not apply to a project with no .claude")
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	// The folder appearing before the box starts changes what is reserved, so admission runs again.
	if err := os.MkdirAll(filepath.Join(repo, ".claude/worktrees"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.revalidate(); err == nil {
		t.Fatal("a new .claude folder did not require admission")
	}
	_, entries, reserved = snapshotFlags(t, repo, fsfilter.Profile{})
	if _, folder := reserved[".claude"]; folder || reserved[".claude/hooks"] != fsfilter.Frozen || reserved[".claude/settings.json"] != fsfilter.ReadOnly || entries[".claude/worktrees"] != 0 {
		t.Errorf("entries %v, reserved %v", entries, reserved)
	}
}

// A script the settings name that is not there yet cannot be made by the box. When its folder is
// missing too, the box may make the folders, as folders only, and still not the script.
func TestFilesystemSnapshotReservesAbsentNamedScripts(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./src/missing.sh"},{"command":"bash new/deep/gate.sh"},{"command":"../outside.sh"}]}`, 0644)
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{"src/missing.sh": fsfilter.ReadOnly, "new": fsfilter.Folder, "new/deep": fsfilter.Folder, "new/deep/gate.sh": fsfilter.ReadOnly} {
		if reserved[name] != want || entries[name] != 0 {
			t.Errorf("reserved %s = %d, want %d", name, reserved[name], want)
		}
	}
	if len(s.claudeUnread) != 1 || !strings.Contains(s.claudeUnread[0], "outside.sh") {
		t.Errorf("unread = %q", s.claudeUnread)
	}
}

// A Mac opens .Claude/Settings.json as .claude/settings.json, so the disk's own spelling is what
// gets protected, and nothing is reserved beside it under the usual spelling. The same holds for a
// script a command spells in another case than the disk.
func TestFilesystemSnapshotProtectsClaudeFilesUnderTheDisksSpelling(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".Claude/Settings.json", `{"hooks":[{"command":"./tools/check.sh"},{"command":"TOOLS/absent.sh"}]}`, 0644)
	putHostFile(t, repo, ".Claude/Hooks/gate.sh", "true\n", 0755)
	putHostFile(t, repo, "Tools/Check.SH", "true\n", 0755)
	putHostFile(t, repo, ".MCP.json", "{}\n", 0644)
	snapshot, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{Fold: true, Normalize: true})
	if entries[".Claude/Settings.json"] != fsfilter.ReadOnly || entries[".Claude/Hooks"] != fsfilter.Frozen || entries[".Claude/Hooks/gate.sh"] != fsfilter.Frozen ||
		entries["Tools/Check.SH"] != fsfilter.ReadOnly || entries[".MCP.json"] != fsfilter.ReadOnly {
		t.Errorf("entries = %v", entries)
	}
	if reserved[".Claude/settings.local.json"] != fsfilter.ReadOnly || reserved["Tools/absent.sh"] != fsfilter.ReadOnly ||
		reserved[".claude"] != 0 || reserved[".claude/settings.json"] != 0 || reserved["tools/check.sh"] != 0 || reserved[".mcp.json"] != 0 {
		t.Errorf("reserved = %v", reserved)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	box.close()
}

// A protected name that is a link: the box cannot point the link elsewhere, and what it leads to
// inside the project is protected like the name itself. A link that leaves the project, or leads
// nowhere, protects only itself and never fails the launch.
func TestFilesystemSnapshotFollowsClaudeLinksInsideTheProject(t *testing.T) {
	pinHome(t)
	settings := `{"hooks":[{"command":"./tools/check.sh"}]}`
	t.Run(".claude", func(t *testing.T) {
		repo := fixture(t)
		putHostFile(t, repo, ".agent/claude/settings.json", settings, 0644)
		putHostFile(t, repo, ".agent/claude/hooks/gate.sh", "true\n", 0755)
		putHostFile(t, repo, ".agent/claude/skills/x/SKILL.md", "x\n", 0644)
		putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
		if err := os.Symlink(".agent/claude", filepath.Join(repo, ".claude")); err != nil {
			t.Fatal(err)
		}
		_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
		for name, want := range map[string]uint32{
			".claude": fsfilter.ReadOnly, ".agent/claude/settings.json": fsfilter.ReadOnly, ".agent/claude/hooks": fsfilter.Frozen,
			".agent/claude/hooks/gate.sh": fsfilter.Frozen, "tools/check.sh": fsfilter.ReadOnly, ".agent/claude/skills/x/SKILL.md": 0, ".agent/claude": fsfilter.Folder,
		} {
			if entries[name] != want {
				t.Errorf("%s = %d, want %d", name, entries[name], want)
			}
		}
		if reserved[".agent/claude/settings.local.json"] != fsfilter.ReadOnly {
			t.Errorf("reserved = %v", reserved)
		}
		for name := range reserved {
			if strings.HasPrefix(name, ".claude") {
				t.Errorf("reserved %s under a link", name)
			}
		}
	})
	t.Run("hooks", func(t *testing.T) {
		repo := fixture(t)
		putHostFile(t, repo, ".agent/hooks/gate.sh", "true\n", 0755)
		putHostFile(t, repo, "scripts/real.sh", "true\n", 0755)
		putHostFile(t, repo, ".claude/keep", "", 0644)
		if err := os.Symlink("../.agent/hooks", filepath.Join(repo, ".claude/hooks")); err != nil {
			t.Fatal(err)
		}
		// A hook that is itself a link to a script elsewhere in the project.
		if err := os.Symlink("../../scripts/real.sh", filepath.Join(repo, ".agent/hooks/linked.sh")); err != nil {
			t.Fatal(err)
		}
		_, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		for name, want := range map[string]uint32{
			".claude/hooks": fsfilter.ReadOnly, ".agent/hooks": fsfilter.Frozen, ".agent/hooks/gate.sh": fsfilter.Frozen,
			".agent/hooks/linked.sh": fsfilter.Frozen | fsfilter.ReadOnly, "scripts/real.sh": fsfilter.ReadOnly,
		} {
			if entries[name] != want {
				t.Errorf("%s = %d, want %d", name, entries[name], want)
			}
		}
	})
	t.Run("settings", func(t *testing.T) {
		repo := fixture(t)
		putHostFile(t, repo, "elsewhere.json", settings, 0644)
		putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
		putHostFile(t, repo, ".claude/keep", "", 0644)
		if err := os.Symlink("../elsewhere.json", filepath.Join(repo, ".claude/settings.json")); err != nil {
			t.Fatal(err)
		}
		_, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		if entries[".claude/settings.json"] != fsfilter.ReadOnly || entries["elsewhere.json"] != fsfilter.ReadOnly || entries["tools/check.sh"] != fsfilter.ReadOnly {
			t.Errorf("entries = %v", entries)
		}
	})
	t.Run("out of the project, nowhere and in a circle", func(t *testing.T) {
		repo := fixture(t)
		outside := t.TempDir()
		putHostFile(t, outside, "settings.json", settings, 0644)
		putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
		for link, target := range map[string]string{".claude": outside, ".mcp.json": "nowhere.json", "a": "b", "b": "a"} {
			if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
				t.Fatal(err)
			}
		}
		_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
		if entries[".claude"] != fsfilter.ReadOnly || entries[".mcp.json"] != fsfilter.ReadOnly || entries["tools/check.sh"] != 0 {
			t.Errorf("entries = %v", entries)
		}
		if reserved["nowhere.json"] != fsfilter.ReadOnly {
			t.Errorf("the name a link leads to is not reserved: %v", reserved)
		}
		for name := range reserved {
			if strings.HasPrefix(name, ".claude") {
				t.Errorf("reserved %s under a link", name)
			}
		}
	})
	t.Run("a circle a command names", func(t *testing.T) {
		repo := fixture(t)
		putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./a"}]}`, 0644)
		for link, target := range map[string]string{"a": "b", "b": "a"} {
			if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
				t.Fatal(err)
			}
		}
		_, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		if entries["a"] != fsfilter.ReadOnly || entries["b"] != fsfilter.ReadOnly {
			t.Errorf("entries = %v", entries)
		}
	})
}

// Settings that are too large or not JSON protect themselves and name nothing; neither fails the
// launch. A file too large to read for its commands is said to be unread.
func TestFilesystemSnapshotClaudeSettingsThatCannotBeRead(t *testing.T) {
	pinHome(t)
	for name, body := range map[string]string{
		"garbage":   "{not json",
		"oversized": `{"hooks":[{"command":"./tools/check.sh"}],"pad":"` + strings.Repeat("x", maxHostFileBytes) + `"}`,
		"module":    `{"hooks":[{"command":"python3 -m tool"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			repo := fixture(t)
			putHostFile(t, repo, ".claude/settings.json", body, 0644)
			putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
			s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
			if entries[".claude/settings.json"] != fsfilter.ReadOnly || entries["tools/check.sh"] != 0 {
				t.Errorf("entries = %v", entries)
			}
			if (len(s.claudeUnread) == 1) != (name != "garbage") {
				t.Errorf("unread = %q", s.claudeUnread)
			}
		})
	}
}

// A fork's checkout is not where the person's Claude Code session runs, and its changes reach the
// project through the merge review, so its .claude stays the fork's to edit.
func TestFilesystemSnapshotLeavesAForksClaudeFilesAlone(t *testing.T) {
	pinHome(t)
	parent := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(filepath.Join(parent, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(parent, "side")
	if err != nil {
		t.Fatal(err)
	}
	workspace := forkspace.Workspace(parent, "side")
	if err := os.MkdirAll(filepath.Join(workspace, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := forkspace.EnsureGenerationLocked(parent, "side"); err != nil {
		t.Fatal(err)
	}
	unlock()
	putHostFile(t, workspace, ".claude/settings.json", "{}\n", 0644)
	_, entries, reserved := snapshotFlags(t, workspace, fsfilter.Profile{})
	if len(entries) != 0 || len(reserved) != 3 || reserved[desktopBrief] != fsfilter.Frozen || reserved[".agent"] != fsfilter.Folder || reserved[".agent/tmp"] != fsfilter.Folder {
		t.Errorf("entries %v, reserved %v", entries, reserved)
	}
}

// Claude Code starts the servers .mcp.json lists, so the program and script of each one is
// read-only in the box like a hook's script, and one that does not exist cannot be made.
func TestFilesystemSnapshotProtectsWhatTheMCPListRuns(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".mcp.json", `{"mcpServers": {
		"docs": {"command": "node", "args": ["tools/mcp/server.js"]},
		"own": {"command": "./bin/serve"},
		"late": {"command": "python3", "args": ["tools/mcp/late.py"]},
		"linked": {"command": "bash", "args": ["tools/mcp/link.sh"]},
		"package": {"command": "npx", "args": ["-y", "some-mcp"]},
		"remote": {"url": "https://example.com/mcp"}
	}}`, 0644)
	putHostFile(t, repo, "tools/mcp/server.js", "\n", 0644)
	putHostFile(t, repo, "tools/mcp/other.js", "\n", 0644)
	putHostFile(t, repo, "tools/mcp/real.sh", "true\n", 0755)
	putHostFile(t, repo, "bin/serve", "true\n", 0755)
	if err := os.Symlink("real.sh", filepath.Join(repo, "tools/mcp/link.sh")); err != nil {
		t.Fatal(err)
	}
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for _, rel := range []string{".mcp.json", "tools/mcp/server.js", "bin/serve", "tools/mcp/link.sh", "tools/mcp/real.sh"} {
		if entries[rel]&fsfilter.ReadOnly == 0 {
			t.Errorf("%s flags = %d, want read-only", rel, entries[rel])
		}
	}
	if reserved["tools/mcp/late.py"] != fsfilter.ReadOnly {
		t.Errorf("a server script that does not exist yet is reserved as %d", reserved["tools/mcp/late.py"])
	}
	if flags, labelled := entries["tools/mcp/other.js"]; labelled && flags&(fsfilter.ReadOnly|fsfilter.Frozen) != 0 {
		t.Errorf("a file beside a server's script is protected: %d", flags)
	}
	// What npx runs is a package it fetches or finds, no file of the project to protect or to
	// name: the launch says nothing about it.
	if len(s.claudeUnread) != 0 {
		t.Errorf("unread = %q", s.claudeUnread)
	}
}

// A command may spell the project's folder through a link, as $PWD does under /tmp on a Mac. The
// script it names is in the project all the same.
func TestProjectRelativeFollowsTheProjectsOwnSpelling(t *testing.T) {
	base := t.TempDir()
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(real, "app")
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	putHostFile(t, real, "elsewhere/x.sh", "true\n", 0755)
	spelled := filepath.Join(real, "spelled")
	if err := os.Symlink("app", spelled); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("check.sh", filepath.Join(repo, "tools/link.sh")); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		filepath.Join(repo, "tools/check.sh"):       "tools/check.sh",
		filepath.Join(spelled, "tools/check.sh"):    "tools/check.sh",
		filepath.Join(spelled, "tools/link.sh"):     "tools/link.sh", // the link inside is the caller's to follow
		filepath.Join(spelled, "tools/missing.sh"):  "tools/missing.sh",
		filepath.Join(spelled, "../elsewhere/x.sh"): "",
		filepath.Join(real, "elsewhere/x.sh"):       "",
		filepath.Join(real, "gone/app/x.sh"):        "",
		spelled:                                     "",
		"tools/check.sh":                            "tools/check.sh",
		"../x.sh":                                   "",
	} {
		if got, ok := projectRelative(repo, target); got != want || ok != (want != "") {
			t.Errorf("projectRelative(%q) = %q, %v, want %q", target, got, ok, want)
		}
	}
	// The launch protects a hook spelled that way.
	pinHome(t)
	project := fixture(t)
	link := filepath.Join(real, "project-link")
	if err := os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, project, "tools/gate.sh", "true\n", 0755)
	putHostFile(t, project, ".claude/settings.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "`+filepath.Join(link, "tools/gate.sh")+`"}]}]}}`, 0644)
	_, entries, _ := snapshotFlags(t, project, fsfilter.Profile{})
	if entries["tools/gate.sh"]&fsfilter.ReadOnly == 0 {
		t.Errorf("a hook spelled through a link to the project is not read-only: %d", entries["tools/gate.sh"])
	}
}

func TestDesktopBriefIsReadOnlyAcrossHostRefreshes(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	_, _, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if reserved[desktopBrief] != fsfilter.Frozen {
		t.Fatal("missing app brief is not reserved")
	}
	putHostFile(t, repo, ".agent/tmp/job.log", "user\n", 0600)
	putHostFile(t, repo, desktopBrief+"/status.md", "one\n", 0600)
	putHostFile(t, repo, desktopBrief+"/conversations/1.md", "message\n", 0600)
	s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	for _, name := range []string{desktopBrief, desktopBrief + "/status.md", desktopBrief + "/conversations/1.md"} {
		if entries[name] != fsfilter.Frozen || slices.Contains(s.claudePaths, name) {
			t.Errorf("bad brief policy for %s", name)
		}
	}
	if entries[".agent/tmp/job.log"] != 0 {
		t.Fatal("froze unrelated scratch")
	}
	before, err := s.digest()
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, desktopBrief+"/next", "two\n", 0600)
	if err := os.Rename(filepath.Join(repo, desktopBrief, "next"), filepath.Join(repo, desktopBrief, "status.md")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, desktopBrief+"/conversations/2.md", "another message\n", 0600)
	next, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if got, err := next.digest(); err != nil || got != before || entries[desktopBrief+"/conversations/2.md"] != fsfilter.Frozen {
		t.Fatalf("refresh changed service policy or lost protection: %v", err)
	}
}

func TestDesktopBriefPreservesReservedParents(t *testing.T) {
	for _, flag := range []uint32{fsfilter.Frozen, fsfilter.ReadOnly} {
		r := claudeRules{reserved: map[string]uint32{".agent/tmp": flag}}
		r.protectBrief(&hostFileTree{root: t.TempDir()})
		if r.reserved[".agent/tmp"] != flag || r.reserved[desktopBrief] != fsfilter.Frozen {
			t.Fatalf("reservation changed: %v", r.reserved)
		}
	}
}

func TestHostFilesKeepStrongerAncestorRules(t *testing.T) {
	for _, stronger := range []uint32{fsfilter.ReadOnly, fsfilter.Frozen} {
		for _, pair := range [][2]uint32{{fsfilter.Folder, stronger}, {stronger, fsfilter.Folder}} {
			r := claudeRules{reserved: map[string]uint32{}}
			for _, flag := range pair {
				r.reserveName("scripts", flag)
			}
			if r.reserved["scripts"] != stronger {
				t.Fatalf("reservation %v became %d", pair, r.reserved["scripts"])
			}
		}
	}
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./.claude/hooks/run.sh"},{"command":"./tools/deep/check.sh"}]}`, 0644)
	putHostFile(t, repo, ".claude/hooks/run.sh", "true\n", 0755)
	var digest string
	for _, rel := range []string{"", "tools/other", "tools/deep/other", "tools/deep/check.sh"} {
		if rel != "" {
			putHostFile(t, repo, rel, "true\n", 0755)
		}
		s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		if entries[".claude/hooks"] != fsfilter.Frozen || entries["tools/other"] != 0 || entries["tools/deep/other"] != 0 {
			t.Fatalf("rules: %v", entries)
		}
		if err := s.revalidate(); err != nil {
			t.Fatal(err)
		}
		got, err := s.digest()
		if err != nil || digest != "" && got != digest {
			t.Fatalf("after %q: %s, want %s (%v)", rel, got, digest, err)
		}
		digest = got
	}
}
