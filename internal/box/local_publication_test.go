package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func localFixtureGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Worker", "-c", "user.email=worker@example.org", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = gitrepo.Environ()
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s %v", args, data, err)
	}
	return strings.TrimSpace(string(data))
}

func TestLocalWorkerPublication(t *testing.T) {
	for _, scenario := range []string{"commit", "staged", "owner", "helper", "switch", "local-file", "busy", "local-index", "local-installed", "local-branch", "moved", "already-live", "private-mode", "new-stage"} {
		t.Run(scenario, func(t *testing.T) {
			spec, head, server := localCheckoutFixture(t)
			host := spec.Repo
			if scenario == "private-mode" {
				if err := os.Chmod(filepath.Join(host, "source"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{ConfigDir: t.TempDir()}
			open := func() *GateCheckout {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			g := open()
			defer func() {
				if g != nil {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			ctx := t.Context()
			name := "source"
			switch scenario {
			case "staged":
				name = "src/draft"
			case "helper":
				name = "src/check.sh"
			}
			putHostFile(t, g.dir, name, "candidate\n", 0644)
			if scenario == "already-live" {
				if _, err := g.draft.edits.reconcile(ctx, []string{name}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "local-file" {
				putHostFile(t, g.dir, "z-extra", "extra", 0644)
				localFixtureGit(t, g.dir, "add", "z-extra")
			}
			localFixtureGit(t, g.dir, "add", "--", name)
			paths := []string{name}
			if scenario == "local-file" {
				paths = append(paths, "z-extra")
			}
			localFixtureGit(t, g.dir, append([]string{"commit", "--only", "-qm", "change\n\nCoop-Task: mine", "--"}, paths...)...)
			tip := localFixtureGit(t, g.dir, "rev-parse", "HEAD")
			switch scenario {
			case "owner":
				putHostFile(t, host, name, "editor", 0644)
			case "moved":
				localFixtureGit(t, host, "switch", "-qc", "another")
			}
			stop := errors.New("interrupted")
			hostFilePublishStep = func(step string, _ *os.File, _ string) error {
				if step == "local-branch" && scenario == "new-stage" {
					localFixtureGit(t, host, "add", "source")
				}
				if step == "local-branch" && scenario == "switch" {
					localFixtureGit(t, host, "switch", "-qc", "after-preview")
				}
				if step == scenario || step == "local-installed" && scenario == "busy" {
					return stop
				}
				return nil
			}
			defer func() { hostFilePublishStep = nil }()
			err := g.PublishLocalWorker(ctx, tip)
			hostFilePublishStep = nil
			switch scenario {
			case "busy":
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
				putHostFile(t, host, ".git/MERGE_HEAD", head+"\n", 0644)
				if err := g.PublishLocalWorker(ctx, tip); err == nil {
					t.Fatal("accepted another operation")
				}
				return
			case "local-file":
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
				putHostFile(t, host, "source", "start", 0644)
				if err := g.PublishLocalWorker(ctx, tip); err == nil {
					t.Fatal("overwrote editor restore")
				}
				assertSource(t, host, "source", "start")
				assertSource(t, host, "z-extra", "")
				return
			case "owner", "staged", "helper", "moved", "switch", "new-stage":
				if scenario == "switch" && localFixtureGit(t, host, "rev-parse", "main") != head {
					t.Fatal("moved a branch the user left")
				}
				if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
					t.Fatal("unexpected publication")
				}
				if scenario == "owner" {
					assertSource(t, host, name, "editor")
				}
				if scenario == "helper" {
					assertSource(t, host, name, "old helper")
				}
			default:
				if strings.HasPrefix(scenario, "local-") {
					if !errors.Is(err, stop) {
						t.Fatal(err)
					}
					if err := g.ParkWorker(); err != nil {
						t.Fatal(err)
					}
					g = open()
					err = g.PublishLocalWorker(ctx, tip)
				}
				if scenario == "local-branch" {
					if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
						t.Fatal("ambiguous move replayed")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != tip {
					t.Fatalf("tip %q want %q", got, tip)
				}
				assertSource(t, host, name, "candidate\n")
				if err := g.PublishLocalWorker(ctx, tip); err != nil {
					t.Fatal(err)
				}
				if scenario == "private-mode" {
					if info, err := os.Stat(filepath.Join(host, "source")); err != nil || info.Mode().Perm() != 0600 {
						t.Fatal("permissions changed")
					}
				}
				if got := localFixtureGit(t, host, "diff", "--cached", "--name-only"); got != "src/draft" {
					t.Fatalf("staging %q", got)
				}
			}
			if got := localFixtureGit(t, host, "show", ":src/draft"); got != "staged" {
				t.Fatalf("lost stage %q", got)
			}
			assertSource(t, host, "src/draft", "unstaged")
			if _, err := os.Lstat(filepath.Join(host, ".git/index.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("left index locked")
			}
			if err := forkspace.CheckGitPublication(host); err != nil {
				t.Fatal(err)
			}
		})
	}
}
