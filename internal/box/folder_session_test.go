package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestFolderSession(t *testing.T) {
	for _, scenario := range []string{"save", "review", "init", "outside", "nested", "clone"} {
		t.Run(scenario, func(t *testing.T) {
			pinHome(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			host := hostFilesProject(t.TempDir())
			const file = ".claude/settings.json"
			putHostFile(t, host, file, "{}", 0644)
			putHostFile(t, host, "source", "original", 0644)
			if scenario == "nested" {
				nested := filepath.Join(host, "repo")
				putHostFile(t, nested, "original", "data", 0644)
				localFixtureGit(t, nested, "init", "-q")
				localFixtureGit(t, nested, "add", "original")
				localFixtureGit(t, nested, "-c", "user.name=Test", "-c", "user.email=test@test", "commit", "-qm", "initial")
			}
			ctx := t.Context()
			spec := RunSpec{Ctx: ctx, Repo: host, Workdir: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			g, run, saved, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			work := run.Repo
			if work == host || run.Workdir != host || !g.accepts(run) || g.HasSessionGitWork(nil) {
				t.Fatal("lost folder binding or invented Git metadata")
			}
			run.gateCheckout = g
			if parents, err := isolatedMountParents(run); err != nil || len(parents) != 1 || !sameDirectory(parents[0], host) {
				t.Fatalf("folder parent %v: %v", parents, err)
			}
			service := context.WithValue(ctx, isolatedServiceParentKey{}, run.gateMounts())
			validate := func(src string) error {
				return validateIsolatedServiceVolumes(service, runtime.Runtime{}, work, filepath.Join(work, ".agent", "compose.yml"), "", []byte("services: {db: {volumes: ['"+src+":/app:ro']}}"))
			}
			if err := validate("../source"); err != nil {
				t.Fatal(err)
			}
			if err := validate(filepath.Join(host, "source")); err == nil {
				t.Fatal("service can read the original folder")
			}
			stop, err := g.draft.edits.watch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			putHostFile(t, work, "source", "agent", 0644)
			putHostFile(t, host, "outside", "host", 0644)
			if scenario == "review" {
				putHostFile(t, work, file, `{"env":{"VERSION":"2"}}`, 0644)
			}
			if scenario == "clone" {
				nested := filepath.Join(work, "repo")
				putHostFile(t, nested, "new", "data", 0644)
				localFixtureGit(t, nested, "init", "-q")
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "source", "agent")
			assertSource(t, work, "outside", "host")
			assertSource(t, host, file, "{}")
			switch scenario {
			case "nested", "clone":
				if !g.HasSessionGitWork(nil) {
					t.Fatal("no recovery key for nested work")
				}
				if scenario == "nested" {
					sub := filepath.Join(work, "repo")
					if localFixtureGit(t, sub, "show", "HEAD:original") != "data" {
						t.Fatal("lost child history")
					}
					localFixtureGit(t, sub, "config", "user.name", "Private")
					if forkspace.GitOut(filepath.Join(host, "repo"), "config", "user.name") == "Private" {
						t.Fatal("shared child metadata")
					}
				}
			case "init":
				localFixtureGit(t, work, "init", "-q")
				if !g.HasSessionGitWork(nil) {
					t.Fatal("lost private repository")
				}
			case "outside":
				localFixtureGit(t, host, "init", "-q")
				if _, err := isolatedMountParents(run); err == nil || validate("../source") == nil {
					t.Fatal("mount authority survived changed host Git binding")
				}
				if err := g.PublishSession(ctx); err == nil {
					t.Fatal("published over a new repository")
				}
				return
			}
			err = g.PublishSession(ctx)
			if scenario == "review" {
				if !errors.Is(err, ErrSessionApproval) {
					t.Fatal(err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				groups, err := ReviewApprovalGroups(cfg, host)
				if err != nil || len(groups) != 1 {
					t.Fatalf("review: %v %d", err, len(groups))
				}
				if _, err := groups[0].Publish(ctx); err != nil {
					t.Fatal(err)
				}
				assertSource(t, host, file, `{"env":{"VERSION":"2"}}`)
				g, _, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, saved)
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
			} else if err != nil {
				t.Fatal(err)
			}
			if err := g.ContinueSession(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(host, ".git")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published private Git state")
			}
		})
	}
}
