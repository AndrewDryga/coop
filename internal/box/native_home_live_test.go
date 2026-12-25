//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Exercise the nested writable mount with the same complete home on two launches.
// The first exits with an error after saving a conversation marker.
func TestFilesystemShellSnapshotsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	t.Run("Grok", checkGrokSettings)
	t.Run("Antigravity", checkAntigravitySettings)
	for _, acp := range []bool{false, true} {
		t.Run(fmt.Sprintf("acp=%t", acp), func(t *testing.T) {
			repo, git := gitrepo.New(t)
			CleanupMountedTempDir(t, repo)
			git("commit", "--allow-empty", "-qm", "snapshot fixture")
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: !acp || os.Getenv("COOP_RUNTIME") == "container", Memory: "512m", Pids: "128", CPUs: "1"}
			CleanupMountedTempDir(t, cfg.ConfigDir)
			home, err := PrepareNativeHome(t.Context(), cfg, "codex", cfg.ActiveProfile("codex"), repo, acp)
			if err != nil {
				t.Fatal(err)
			}
			snapshots := filepath.Join(home, "shell_snapshots")
			legacy := filepath.Join(home, "models_cache.json")
			if err := os.WriteFile(legacy, []byte("old catalog"), 0600); err != nil {
				t.Fatal(err)
			}
			if acp {
				if err := os.MkdirAll(snapshots, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(snapshots, "old"), []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const write = `
cd /home/node/.codex
set -- models_cache*.json
test "$#" = 10
for catalog in models_cache.json models_cache.codex_work_cca.json models_cache.codex_work_web.json \
 models_cache.codex_work_desktop.json models_cache.codex_work_mobile.json models_cache.chatgpt_cca.json \
 models_cache.orbit_cca.json models_cache.orbit_cca_web.json models_cache.orbit_cca_desktop.json models_cache.orbit_cca_mobile.json
do
 grep -q 1970 "$catalog"
 echo current > "$catalog"
 test "$(cat "$catalog")" = current
done
test -d shell_snapshots
test ! -e shell_snapshots/old
test ! -e shell_snapshots/current
echo "launch" > shell_snapshots/temp
mv shell_snapshots/temp shell_snapshots/current
test "$(cat shell_snapshots/current)" = launch
`
			run := func(script string, want int) {
				t.Helper()
				var out bytes.Buffer
				spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Agent: "codex", Homes: true, ShareACPSessions: acp, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", write + script}}
				spec.OnFilesystemReport = func(r FilesystemReport) { t.Logf("protection %s", r.Backend) }
				code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
				if code != want || err != nil {
					t.Fatalf("launch exit %d, want %d: %v\n%s", code, want, err, out.String())
				}
				if data, err := os.ReadFile(legacy); err != nil || string(data) != "old catalog" {
					t.Fatalf("original catalog changed: %v", err)
				}
				if data, err := os.ReadFile(filepath.Join(snapshots, "old")); acp && (err != nil || string(data) != "preserve") {
					t.Fatalf("old snapshot changed: %v", err)
				}
				if _, err := os.Stat(filepath.Join(snapshots, "current")); !os.IsNotExist(err) {
					t.Fatalf("launch snapshot persisted in provider home: %v", err)
				}
			}
			settingsPath := filepath.Join(home, "config.toml")
			if err := os.WriteFile(settingsPath, []byte("model = \"personal-sample\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			run(`! grep -q personal-sample config.toml
echo saved > session-marker
mkdir -p skills/verify skills/.system
echo bundled > skills/.system/install
echo sample > skills/verify/SKILL.md
echo check > skills/verify/check.sh
chmod +x skills/verify/check.sh
echo example > rules/new
mv rules/new rules/sample.rules
echo helper > agents/new
mv agents/new agents/personal.toml
exit 17`, 17)
			run(`! grep -q personal-sample config.toml
test "$(cat session-marker)" = saved
test ! -e skills/.system/install
test ! -e skills/verify
test ! -e rules/sample.rules
test ! -e agents/personal.toml`, 0)
			review, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || review.PersonalKind() != "roles" || len(review.Applicable()) != 1 {
				t.Fatalf("missing personal role proposal: %+v, %v", review, err)
			}
			if _, err := review.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			skills, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || skills.PersonalKind() != "skills" || len(skills.Applicable()) != 2 {
				t.Fatalf("unexpected skill proposals: %+v %v", skills, err)
			}
			if _, err := skills.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			rules, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || rules.PersonalKind() != "rules" || len(rules.Applicable()) != 1 {
				t.Fatalf("unexpected rules proposal: %+v %v", rules, err)
			}
			if _, err := rules.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			settings, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || settings.PersonalKind() != "settings" || len(settings.Applicable()) != 1 {
				t.Fatalf("missing settings proposal: %+v %v", settings, err)
			}
			if _, err := settings.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			run(`grep -q personal-sample config.toml
test "$(cat session-marker)" = saved
test ! -e skills/.system/install
test "$(cat skills/verify/SKILL.md)" = sample
test -x skills/verify/check.sh
test "$(cat rules/sample.rules)" = example
test "$(cat agents/personal.toml)" = helper`, 0)
			if r, err := ReviewApprovalFiles(cfg, repo); err != nil || r.Pending() {
				t.Fatalf("unchanged personal inputs surfaced again: %+v, %v", r, err)
			}
		})
	}
}

// Use the installed client with no sign-in or network. A fresh catalog must
// still allow the user to choose a bundled model.
func TestFilesystemCodexOfflineModelsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "offline models")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "1g", Pids: "256", CPUs: "1"}
	var out bytes.Buffer
	// The second process starts an ephemeral thread without a turn.
	// A choice from the host menu may be absent from the native catalog.
	const model = "coop-account-only"
	cmd := "codex --version; " + codexAppServerDriver("model/list") + "; rm -f " + codexAppServerLog + "; " + codexAppServerQuery("thread/start", `{"model":"`+model+`","ephemeral":true}`)
	spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Agent: "codex", Homes: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", cmd}}
	code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
	if code != 0 || err != nil {
		t.Fatalf("offline launch %d: %v %.500s", code, err, out.String())
	}
	count, selected := 0, false
	for line := range bytes.Lines(out.Bytes()) {
		var reply struct {
			ID     int
			Result struct {
				Data  []struct{ ID string }
				Model string
			}
		}
		if json.Unmarshal(line, &reply) != nil || reply.ID != 2 {
			continue
		}
		if len(reply.Result.Data) > 0 && reply.Result.Data[0].ID != "" {
			count = len(reply.Result.Data)
			for _, item := range reply.Result.Data {
				if item.ID == model {
					t.Fatal("fixture model was bundled")
				}
			}
		}
		if reply.Result.Model == model {
			selected = true
		}
	}
	if count > 0 && selected {
		t.Logf("%s returned %d offline models and accepted an explicit unlisted model", bytes.SplitN(out.Bytes(), []byte("\n"), 2)[0], count)
		return
	}
	t.Fatalf("missing offline model list: %.750s", out.String())
}

func TestFilesystemClaudePersonalInputsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "personal files")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	run := func(script string) {
		t.Helper()
		var out bytes.Buffer
		spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Agent: "claude", Homes: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", "cd /home/node/.claude\n" + script}}
		if code, err := Run(cfg, fixtureRuntime(t, cfg), spec); code != 0 || err != nil {
			t.Fatalf("launch exit %d: %v\n%s", code, err, out.String())
		}
	}
	run(`echo saved > projects/session-marker
echo recalled > history.jsonl
mkdir -p plugins/marketplaces/claude-plugins-official/.claude-plugin
echo '{"name":"claude-plugins-official","plugins":[]}' > plugins/marketplaces/claude-plugins-official/.claude-plugin/marketplace.json
echo 1234567890123456789012345678901234567890 > plugins/marketplaces/claude-plugins-official/.gcs-sha
echo '{"claude-plugins-official":{"source":{"source":"github","repo":"anthropics/claude-plugins-official"}}}' > plugins/known_marketplaces.json
echo undo > file-history/example
echo '{"theme":"light","numStartups":4,"mcpServers":{"sample":{}},"projects":{"/elsewhere":{}}}' > .claude.json
echo '{"theme":"light"}' > draft && mv draft settings.json
for name in commands rules hooks; do
  echo "$name" > "$name/new"
  mv "$name/new" "$name/example.md"
done`)
	run(`test "$(cat projects/session-marker)" = saved
test "$(cat history.jsonl)" = recalled
test ! -e plugins/known_marketplaces.json
test "$(cat file-history/example)" = undo
grep -q 'light' .claude.json
! grep -q -E 'mcpServers|elsewhere' .claude.json
grep -q 'dark' settings.json
test ! -e commands/example.md
test ! -e hooks/example.md
test ! -e rules/example.md`)
	for _, kind := range []string{"commands", "rules", "hooks", "settings", "plugins"} {
		review, err := ReviewApprovalFiles(cfg, repo)
		if err != nil || review.PersonalKind() != kind || len(review.Applicable()) != 1 {
			t.Fatalf("missing %s: %+v %v", kind, review, err)
		}
		if kind != "rules" {
			_, err = review.Publish(t.Context())
		} else {
			_, err = review.Dismiss(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	run(`test "$(cat commands/example.md)" = commands
grep -q 'light' settings.json
grep -q 'skipDangerousModePermissionPrompt' settings.json
test "$(cat plugins/marketplaces/claude-plugins-official/.gcs-sha)" = 1234567890123456789012345678901234567890
grep -q 'officialMarketplaceAutoInstalled' .claude.json
test "$(cat hooks/example.md)" = hooks
test ! -e rules/example.md
test "$(cat projects/session-marker)" = saved`)
	if review, err := ReviewApprovalFiles(cfg, repo); err != nil || review.Pending() {
		t.Fatalf("settled group offered again: %+v %v", review, err)
	}
	home, err := PrepareNativeHome(t.Context(), cfg, "claude", cfg.ActiveProfile("claude"), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(home, "hooks")
	if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	writeCopyFixture(t, legacy, "not a directory")
	writeCopyFixture(t, filepath.Join(repo, ".agent/claude/settings.json"), `{"theme":"project"}`)
	writeCopyFixture(t, filepath.Join(repo, ".agent/claude/hooks/fixture.sh"), "project")
	run(`test "$(cat hooks/fixture.sh)" = project
grep -q 'project' settings.json
test ! -e hooks/example.md`)
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(repo, ".claude/settings.json"), "{}")
	writeCopyFixture(t, filepath.Join(repo, ".claude/hooks/local.sh"), "local")
	run(`test "$(cat hooks/example.md)" = hooks
grep -q 'light' settings.json
test ! -e hooks/fixture.sh`)
	if review, err := ReviewApprovalFiles(cfg, repo); err != nil || review.Pending() {
		t.Fatalf("project fallback became a personal draft: %+v %v", review, err)
	}
}

// Native Grok replaces its settings atomically. Resume uses only the bound history.
func checkGrokSettings(t *testing.T) {
	image := filesystemClientImage()
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "editable settings")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	run := func(script string) {
		t.Helper()
		var out bytes.Buffer
		spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Agent: "grok", Homes: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", "cd /home/node/.grok\n" + script}}
		if code, err := Run(cfg, fixtureRuntime(t, cfg), spec); code != 0 || err != nil {
			t.Fatalf("Grok launch exit %d: %v\n%s", code, err, out.String())
		}
	}
	run(`echo saved > sessions/fixture
 echo 'model = "personal"' > next
 mv next config.toml`)
	run(`test "$(cat sessions/fixture)" = saved
 test ! -e config.toml`)
	review, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || review.PersonalKind() != "settings" || len(review.Applicable()) != 1 {
		t.Fatalf("missing settings: %+v %v", review, err)
	}
	if _, err := review.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	run(`test "$(cat sessions/fixture)" = saved
 grep -q personal config.toml`)
}

func checkAntigravitySettings(t *testing.T) {
	image := filesystemClientImage()
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "native settings")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	run := func(script string) {
		t.Helper()
		var out bytes.Buffer
		spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Agent: "antigravity", Homes: true, ShareACPSessions: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", "cd /home/node/.gemini\n" + script}}
		if code, err := Run(cfg, fixtureRuntime(t, cfg), spec); code != 0 || err != nil {
			t.Fatalf("Antigravity launch exit %d: %v\n%s", code, err, out.String())
		}
	}
	home, err := PrepareNativeHome(t.Context(), cfg, "antigravity", "default", repo, true)
	if err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(home, "antigravity-cli", "settings.json"), `{"modelProvider":"gemini"}`)
	run(`test ! -s .coop-history/settings.json
 test ! -w .coop-history/settings.json
 test ! -w .coop-history/cache
 echo resume > antigravity-cli/brain/fixture
 echo draft > antigravity-cli/unknown
 echo root > private-root
 echo '{"theme":"solarized","modelProvider":"gemini"}' > antigravity-cli/prefs
 mv antigravity-cli/prefs antigravity-cli/settings.json
 node -e 'const db=new(require("node:sqlite").DatabaseSync)("antigravity-cli/conversation_summaries.db");db.exec("PRAGMA journal_mode=WAL; CREATE TABLE fixture(id); INSERT INTO fixture VALUES(41)");db.close()'
 echo '{"mcpServers":{"personal":{"command":"node"}}}' > config/next
 mv config/next config/mcp_config.json
 echo user > config/prefs
 echo role > config/agents/first.md`)
	run(`test "$(cat antigravity-cli/brain/fixture)" = resume
 test ! -e private-root
 test ! -e antigravity-cli/unknown
 ! grep -q solarized antigravity-cli/settings.json
 grep -q trustedWorkspaces antigravity-cli/settings.json
 node -e 'const db=new(require("node:sqlite").DatabaseSync)("antigravity-cli/conversation_summaries.db");if(db.prepare("SELECT id FROM fixture").get().id!==41)process.exit(1);db.close()'
 test ! -e config/mcp_config.json
 test ! -e config/prefs
 test ! -e config/agents/first.md`)
	for _, kind := range []string{"roles", "settings", "settings"} {
		review, err := ReviewApprovalFiles(cfg, repo)
		if err != nil || review.PersonalKind() != kind || len(review.Applicable()) == 0 {
			t.Fatalf("missing %s: %+v %v", kind, review, err)
		}
		if _, err := review.Publish(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	writeCopyFixture(t, cfg.MCPFile, `{"mcpServers":{"shared":{"command":"node"}}}`)
	run(`grep -q solarized antigravity-cli/settings.json
 grep -q shared config/mcp_config.json
 test ! -w config/mcp_config.json
 test "$(cat config/prefs)" = user
 test "$(cat config/agents/first.md)" = role`)
	if r, err := ReviewApprovalFiles(cfg, repo); err != nil || r.Pending() {
		t.Fatalf("unexpected generated settings draft: %+v %v", r, err)
	}
	cfg.MCPFile = ""
	run(`grep -q personal config/mcp_config.json
 test "$(cat antigravity-cli/brain/fixture)" = resume`)

	// Keep the first connection open. A second launch must use the same
	// SQLite locks and read its committed WAL before either one exits.
	rt := fixtureRuntime(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		script := `cd "$HOME/.gemini/antigravity-cli"
node -e '
 const db=new(require("node:sqlite").DatabaseSync)("conversation_summaries.db")
 db.exec("PRAGMA journal_mode=WAL; INSERT INTO fixture VALUES(42)")
 const fs=require("fs")
 fs.writeFileSync("brain/ready","ok")
 const timer=setInterval(()=>{
   if (!fs.existsSync("brain/done")) return
   clearInterval(timer)
   if (db.prepare("select sum(id) as n from fixture").get().n!==126) process.exit(1)
   db.close()
 }, 100)
 setTimeout(()=>process.exit(2),35000).unref()
'`
		spec := RunSpec{Ctx: ctx, Repo: repo, Image: image, Agent: "antigravity", Homes: true, ShareACPSessions: true, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", script}}
		code, err := Run(cfg, rt, spec)
		if err != nil || code != 0 {
			done <- fmt.Errorf("overlapping launch exit %d: %v %s", code, err, out.String())
		}
		close(done)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		if _, err := os.Stat(filepath.Join(home, "antigravity-cli", "brain", "ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("writer exited early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	run(`test -s .coop-history/conversation_summaries.db-wal
 cd antigravity-cli
 node -e '
 const db=new(require("node:sqlite").DatabaseSync)("conversation_summaries.db")
 if (db.prepare("select sum(id) as n from fixture").get().n!==83) process.exit(1)
 db.exec("INSERT INTO fixture VALUES(43)")
 db.close()'
 echo done > brain/done`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run(`cd antigravity-cli
 node -e 'const db=new(require("node:sqlite").DatabaseSync)("conversation_summaries.db");if(db.prepare("select sum(id) as n from fixture").get().n!==126)process.exit(1);db.close()'`)
}
