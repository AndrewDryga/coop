//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestFilesystemSessionOperationResumeRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		for _, op := range []string{"merge", "rebase"} {
			for _, action := range []string{"--abort", "--continue"} {
				t.Run(backend+"/"+op+action, func(t *testing.T) {
					host, _, _, _ := sourcePair(t)
					localFixtureGit(t, host, "commit", "-qam", "baseline")
					const settings = ".claude/settings.json"
					if err := os.Chmod(filepath.Join(host, settings), 0600); err != nil {
						t.Fatal(err)
					}
					cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
					rt := fixtureRuntime(t, cfg)
					var output bytes.Buffer
					ctx := t.Context()
					spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Image: image, Batch: true, Quiet: true, Ctx: ctx, Stdout: &output, Stderr: &output}
					open := func(saved SessionCheckpoint, script string) (*GateCheckout, SessionCheckpoint) {
						t.Helper()
						g, run, record, err := OpenSessionCheckout(cfg, rt, spec, saved)
						if err != nil {
							t.Fatal(err)
						}
						var actual string
						run.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
						run.Cmd = []string{"sh", "-ec", script, "session", op, action}
						if code, err := g.Run(cfg, rt, run); err != nil || code != 0 || actual != backend {
							_ = g.Close()
							t.Fatalf("backend %s code %d: %v\n%s", actual, code, err, output.String())
						}
						return g, record
					}
					first, record := open(SessionCheckpoint{}, `git config user.name Test
git config user.email test@example.org
git config core.hooksPath /dev/null
base=$(git branch --show-current)
git switch -qc topic
printf topic >source
git commit -qm topic --only -- source
git switch -q "$base"
printf ours >source
git commit -qm ours --only -- source
if GIT_EDITOR=true git "$1" topic; then exit 1; fi
test -n "$(git ls-files -u -- source)"`)
					work := first.Dir()
					putHostFile(t, host, "outside", "owner", 0644)
					localFixtureGit(t, host, "add", "outside")
					var paused *forkspace.GitOperationError
					err := first.PublishSession(ctx)
					if closeErr := first.Close(); closeErr != nil || !errors.As(err, &paused) {
						t.Fatalf("pause %v, close %v", err, closeErr)
					}
					if err := forkspace.CheckGitPublication(work); !errors.As(err, &paused) {
						t.Fatalf("lost operation %v", err)
					}
					if err := forkspace.CheckGitPublication(host); err != nil {
						t.Fatal(err)
					}
					if localFixtureGit(t, host, "rev-parse", "HEAD") != record.Base {
						t.Fatal("changed host branch")
					}
					assertSource(t, host, "source", "start")
					saved, err := SavedSessionCheckpoint(host, record.Key)
					if err != nil || saved != record {
						t.Fatalf("wrong checkpoint: %+v %v", saved, err)
					}
					again, _ := open(saved, `test -n "$(git ls-files -u -- source)"
if test "$2" = --continue; then
  printf resolved >source
  git add source
fi
GIT_EDITOR=true git "$1" "$2"
test -z "$(git ls-files -u -- source)"`)
					defer again.Close()
					if again.Dir() != work {
						t.Fatal("replaced private worktree")
					}
					if err := again.PublishSession(ctx); err != nil {
						t.Fatal(err)
					}
					for _, root := range []string{work, host} {
						// A reset of a stale index can rewrite even unchanged
						// settings using the guest's broader default mode.
						if info, err := os.Stat(filepath.Join(root, settings)); err != nil || info.Mode().Perm() != 0600 {
							t.Fatalf("settings permissions changed in %s: %v %v", root, info, err)
						}
						if err := forkspace.CheckGitPublication(root); err != nil {
							t.Fatal(err)
						}
					}
					want := "ours"
					if action == "--continue" {
						want = "resolved"
					}
					assertSource(t, host, "source", want)
					if localFixtureGit(t, host, "show", ":outside") != "owner" {
						t.Fatal("lost unrelated host staging")
					}
				})
			}
		}
	}
}
