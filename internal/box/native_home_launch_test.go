package box

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/preset"
)

// Open the same home twice through Run. Check what the runtime actually
// mounts, including the provider's role directory after assembly. No live
// client or credential is needed for these launch inputs.
func TestGeneratedInputsFollowTheCurrentLaunchInAReusedHome(t *testing.T) {
	for _, name := range agents.Names() {
		for _, acp := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/acp=%t", name, acp), func(t *testing.T) {
				checkHomeLaunches(t, name, acp)
			})
		}
	}
}

func checkHomeLaunches(t *testing.T, name string, acp bool) {
	t.Helper()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", MCPInBox: "/home/node/.mcp.json"}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	repo := t.TempDir()
	ag, _ := agents.Get(name)
	support := ag.NativeSubagents()
	if support.Render == nil || support.HomeDir == "" {
		t.Fatal("provider does not declare native role support")
	}
	generated, _ := support.Render(agents.NativeSubagent{Name: "coop-thinker"})
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	home, err := NativeHomePath(cfg, name, cfg.ActiveProfile(name), repo, acp)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NativeHomePath(cfg, name, cfg.ActiveProfile(name), repo, !acp)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(cfg.HomeInBox, agents.HomeDir(name))
	roles := filepath.Join(home, strings.TrimPrefix(support.HomeDir, agents.HomeDir(name)+"/"))
	var lastSnapshots string
	for _, marker := range []string{"firstlaunch", "nextlaunch"} {
		write(cfg.Instructions(), "Instruction "+marker)
		write(cfg.MCPFile, fmt.Sprintf(`{"mcpServers":{"%s":{"command":"true"}}}`, marker))
		lead := agents.Target{Provider: name}
		p := &preset.Preset{Name: "team", LeadTargets: []agents.Target{lead}, Roles: []preset.Role{
			{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{lead}, PromptText: "Role " + marker},
		}}
		spec := RunSpec{Image: "i", Repo: repo, Cmd: ag.Interactive(cfg), Agent: name, AgentCommand: true,
			ConsultLead: name, Preset: p, Homes: true, ShareACPSessions: acp, Batch: true, Quiet: true}
		ops := defaultCompositionArtifactOps()
		files := map[string]string{}
		file, dir := ops.writeFile, ops.assembleAgentsDir
		ops.writeFile = func(parent, content string) (string, error) {
			path, err := file(parent, content)
			if err == nil {
				files[path] = content
			}
			return path, err
		}
		var roleDir string
		ops.assembleAgentsDir = func(parent string, roles []genFile) (string, error) {
			path, err := dir(parent, roles)
			if err != nil {
				return "", err
			}
			roleDir = path
			got, err := os.ReadFile(filepath.Join(path, generated))
			if err != nil || !strings.Contains(string(got), "Role "+marker) ||
				(marker == "nextlaunch" && strings.Contains(string(got), "firstlaunch")) {
				t.Errorf("invalid role for %s: %v", marker, err)
			}
			if marker == "nextlaunch" {
				if _, err := os.Stat(filepath.Join(path, "pending.md")); !os.IsNotExist(err) {
					t.Errorf("pending helper became active: %v", err)
				}
				if own, err := os.ReadFile(filepath.Join(path, "helper.md")); err != nil || string(own) != "personal helper" {
					t.Errorf("reviewed personal helper missing: %v", err)
				}
			}
			return path, nil
		}
		record := filepath.Join(t.TempDir(), "runtime")
		if code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, record), spec, ops); err != nil || code != 0 {
			t.Fatalf("%s: exit %d, %v", marker, code, err)
		}
		args, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		leaf := ""
		if editable, ok := ag.(agents.EditableSettings); ok {
			leaf = editable.SettingsHistoryDir()
			if strings.Contains(string(args), networkMount("bind", home, target, false)) {
				t.Fatal("persistent settings root mounted")
			}
		}
		dst := filepath.Join(target, leaf)
		if state, ok := ag.(agents.ConversationSettings); ok {
			leaf, _, _ = state.ConversationStorage()
			dst = filepath.Join(target, conversationStore)
			if strings.Contains(string(args), networkMount("bind", home, target, false)) {
				t.Fatal("persistent settings root mounted")
			}
		}
		if !strings.Contains(string(args), networkMount("bind", filepath.Join(home, leaf), dst, false)) ||
			strings.Contains(string(args), networkMount("bind", filepath.Join(other, leaf), dst, false)) ||
			roleDir == "" || !strings.Contains(string(args), roleDir+":"+cfg.HomeInBox+"/"+support.HomeDir+":ro") {
			t.Fatalf("%s: expected selected home and read-only role folder", marker)
		}
		if inputs, ok := ag.(agents.PersonalInputs); ok {
			for _, dir := range inputs.PersonalInputDirs() {
				count := 0
				for _, arg := range strings.Fields(string(args)) {
					if source, found := strings.CutSuffix(arg, ":"+target+"/"+dir); found {
						count++
						if !strings.HasPrefix(filepath.Base(source), "coop-"+dir+"-"+name+"-draft-") {
							t.Errorf("wrong %s source %s", dir, source)
						}
					}
				}
				if count != 1 {
					t.Errorf("%s: got %d copies of %s, want one", marker, count, dir)
				}
			}
		}
		var snapshots string
		for _, arg := range strings.Fields(string(args)) {
			if dir, found := strings.CutSuffix(arg, ":"+target+"/shell_snapshots"); found {
				if snapshots != "" || !strings.HasPrefix(filepath.Base(dir), "coop-shell-codex-") {
					t.Fatalf("unexpected snapshot mount %q", arg)
				}
				snapshots = dir
			}
		}
		if (snapshots != "") != (name == "codex") {
			t.Fatalf("incorrect snapshot selection for %s: %q", name, snapshots)
		}
		if snapshots != "" {
			if snapshots == lastSnapshots {
				t.Fatal("reused previous launch's shell snapshots")
			}
			if _, err := os.Lstat(snapshots); !os.IsNotExist(err) {
				t.Fatalf("snapshot folder remains after launch: %v", err)
			}
			lastSnapshots = snapshots
		}
		mcpTarget := cfg.MCPInBox
		if native, ok := ag.(agents.NativeMCPFiler); ok {
			mcpTarget = filepath.Join(target, native.NativeMCPFile())
		}
		for target, want := range map[string]string{filepath.Join(target, ag.InstructionFile()): "Instruction " + marker, mcpTarget: marker} {
			found := false
			for source, body := range files {
				if strings.Contains(string(args), source+":"+target+":ro") && strings.Contains(body, want) {
					found = true
					if marker == "nextlaunch" && strings.Contains(body, "firstlaunch") {
						t.Errorf("stale marker in %s", target)
					}
				}
			}
			if !found {
				t.Errorf("%s: missing current read-only %s", marker, target)
			}
		}
		for source := range files {
			if _, err := os.Lstat(source); !os.IsNotExist(err) {
				t.Errorf("generated file still present: %s", source)
			}
		}
		if _, err := os.Lstat(roleDir); !os.IsNotExist(err) {
			t.Errorf("role directory left behind")
		}
		if marker == "firstlaunch" {
			write(filepath.Join(roles, "helper.md"), "personal helper")
			write(filepath.Join(roles, "team", "nested.md"), "nested")
			write(filepath.Join(roles, generated), "firstlaunch")
			review, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || review.PersonalKind() != "roles" || len(review.Applicable()) != 3 {
				t.Fatalf("review personal helpers: %+v, %v", review, err)
			}
			if _, err := review.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(roles, "helper.md"), "unreviewed edit")
			write(filepath.Join(roles, "pending.md"), "new draft")
			write(filepath.Join(home, "session-fixture"), "keep history")
		}
	}
	if session, err := os.ReadFile(filepath.Join(home, "session-fixture")); err != nil || string(session) != "keep history" {
		t.Errorf("existing session data lost: %v", err)
	}
}

func TestSnapshotFolderRequiresADirectory(t *testing.T) {
	for _, link := range []bool{true, false} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			home := t.TempDir()
			cfg := (&config.Config{}).WithNativeHomes(map[string]string{"codex": home})
			dir := filepath.Join(home, "shell_snapshots")
			file := dir
			if link {
				file = filepath.Join(t.TempDir(), "other")
				if err := os.Symlink(file, dir); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(file, []byte("saved"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := checkSnapshotFolder(cfg, "codex", "shell_snapshots"); err == nil || !strings.Contains(err.Error(), dir) {
				t.Fatalf("expected recovery instructions, got %v", err)
			}
			if data, err := os.ReadFile(dir); err != nil || string(data) != "saved" {
				t.Fatalf("original data changed: %v", err)
			}
		})
	}
}

func TestModelCacheTargetsPreserveOldHome(t *testing.T) {
	home := t.TempDir()
	cfg := (&config.Config{}).WithNativeHomes(map[string]string{"codex": home})
	target := filepath.Join(home, "models_cache.json")
	if err := os.WriteFile(target, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, leaf := range []string{"models_cache.json", "absent"} {
		if err := checkModelCacheTarget(cfg, "codex", leaf); err != nil {
			t.Fatal(err)
		}
	}
	for _, leaf := range []string{".", "../other", "nested/catalog", "linked", "directory"} {
		if err := checkModelCacheTarget(cfg, "codex", leaf); err == nil {
			t.Fatalf("accepted %q", leaf)
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "previous" {
		t.Fatalf("legacy cache changed: %v", err)
	}
}

func TestPersonalCopiesSurviveUnconfirmedCancellation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	base, err := config.PrivateRunfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var copyPath string
	spec := RunSpec{Ctx: ctx, Image: "i", Repo: t.TempDir(), Cmd: []string{"true"}, Agent: "codex", Homes: true, Batch: true, Quiet: true,
		OnRuntimeLaunch: func() {
			defer cancel()
			paths, err := filepath.Glob(filepath.Join(base, "coop-run-*", "coop-roles-codex-draft-*"))
			if err != nil || len(paths) != 1 {
				t.Errorf("missing launch copy: %q %v", paths, err)
				return
			}
			copyPath = filepath.Join(paths[0], "pending.toml")
			if err := os.WriteFile(copyPath, []byte("unfinished"), 0600); err != nil {
				t.Error(err)
			}
		}}
	_, err = Run(cfg, recorderRuntime(t, filepath.Join(t.TempDir(), "runtime")), spec)
	if err == nil || copyPath == "" {
		t.Fatalf("launch cancellation: %v", err)
	}
	if body, err := os.ReadFile(copyPath); err != nil || string(body) != "unfinished" {
		t.Fatalf("lost unfinished edit: %q %v", body, err)
	}
	if review, err := ReviewApprovalFiles(cfg, spec.Repo); err != nil || review.Pending() {
		t.Fatalf("saved before confirmed retirement: %v", err)
	}
}
