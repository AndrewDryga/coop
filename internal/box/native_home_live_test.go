//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
	for _, acp := range []bool{false, true} {
		t.Run(fmt.Sprintf("acp=%t", acp), func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "--allow-empty", "-qm", "snapshot fixture")
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: !acp || os.Getenv("COOP_RUNTIME") == "container", Memory: "512m", Pids: "128", CPUs: "1"}
			home, err := PrepareNativeHome(t.Context(), cfg, "codex", cfg.ActiveProfile("codex"), repo, acp)
			if err != nil {
				t.Fatal(err)
			}
			snapshots := filepath.Join(home, "shell_snapshots")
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
				if data, err := os.ReadFile(filepath.Join(snapshots, "old")); acp && (err != nil || string(data) != "preserve") {
					t.Fatalf("old snapshot changed: %v", err)
				}
				if _, err := os.Stat(filepath.Join(snapshots, "current")); !os.IsNotExist(err) {
					t.Fatalf("launch snapshot persisted in provider home: %v", err)
				}
			}
			run(`echo saved > session-marker
mkdir -p skills/verify skills/.system
echo bundled > skills/.system/install
echo sample > skills/verify/SKILL.md
echo check > skills/verify/check.sh
chmod +x skills/verify/check.sh
echo helper > agents/new
mv agents/new agents/personal.toml
exit 17`, 17)
			run(`test "$(cat session-marker)" = saved
test ! -e skills/.system/install
test ! -e skills/verify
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
			run(`test "$(cat session-marker)" = saved
test ! -e skills/.system/install
test "$(cat skills/verify/SKILL.md)" = sample
test -x skills/verify/check.sh
test "$(cat agents/personal.toml)" = helper`, 0)
			if r, err := ReviewApprovalFiles(cfg, repo); err != nil || r.Pending() {
				t.Fatalf("unchanged personal inputs surfaced again: %+v, %v", r, err)
			}
		})
	}
}
