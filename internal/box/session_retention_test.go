package box

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestSavedCheckoutRetention(t *testing.T) {
	for _, mode := range []string{"expired", "under budget", "size", "young", "held", "task", "unpublished", "ignored", "branch", "late", "displaced", "mounts", "deleted sibling", "deleted root file"} {
		t.Run(mode, func(t *testing.T) {
			host, _, _, git := sourcePair(t)
			git("restore", "--staged", "--worktree", "--", "src/draft")
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
			if mode == "mounts" || mode == "deleted sibling" || mode == "deleted root file" {
				spec.Cache = true
				putHostFile(t, host, ".agent/project.yaml", "box:\n  private: [src/node_modules]\n", 0600)
			}
			g, run, cp, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			start := forkspace.Created(g.draft.edits.stage.Name())
			canDate := !start.IsZero()
			if spec.Cache {
				// On coarse clocks the mount and stage can have the same
				// timestamp. Retain the checkout when their order is unknown.
				files := inventoryCommand(t.Context(), g.root)
				for _, dir := range []string{"src", "src/node_modules"} {
					entry, ok := files[dir]
					changed := time.Unix(entry.changed.Unix())
					if !ok || !start.IsZero() && changed.After(start) {
						t.Fatalf("%s was not prepared before the stage", dir)
					}
					canDate = canDate && changed.Before(start)
				}
				if _, err := privateFolderMounts(run, []string{"src/node_modules"}, "/workspace"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "ignored" {
				putHostFile(t, run.Repo, ".private/secret", "keep", 0600)
			}
			if mode == "branch" {
				localFixtureGit(t, run.Repo, "branch", "unsubmitted")
			}
			if mode != "unpublished" {
				if err := g.PublishSession(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "displaced" {
				putHostFile(t, g.draft.edits.stage.Name(), "displaced", "save", 0600)
			}
			if mode == "deleted sibling" || mode == "deleted root file" {
				name := "src/gone"
				if mode == "deleted root file" {
					name = "source"
				}
				if err := os.Remove(filepath.Join(run.Repo, name)); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "late" {
				putHostFile(t, run.Repo, ".git/info/late", "work", 0600)
			}
			if mode != "held" {
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
			}
			refs := map[string]bool{cp.Key: mode == "task"}
			now, budget := time.Now().Add(8*24*time.Hour), int64(savedBudget)
			switch mode {
			case "young":
				now, budget = time.Now(), 0
			case "size":
				now, budget = time.Now().Add(48*time.Hour), 1
			case "under budget":
				now = time.Now().Add(48 * time.Hour)
			}
			pruneSaved(t.Context(), host, func() (map[string]bool, error) {
				if mode == "young" || mode == "held" {
					t.Fatal("ineligible checkout read the task archive")
				}
				return refs, nil
			}, now, budget)
			_, err = os.Stat(filepath.Dir(run.Repo))
			discard := canDate && (mode == "expired" || mode == "size" || mode == "mounts")
			if os.IsNotExist(err) != discard || err != nil && !os.IsNotExist(err) {
				t.Fatalf("checkout retention: %v", err)
			}
		})
	}
}

func TestSessionStorageFinishesRetiredCheckouts(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	state, err := forkspace.OpenStateRoot(repo, "local-sessions", true)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	retired := retiredSessionPrefix + "1320123456789abc1320123456789abc"
	for _, name := range []string{retired, retired + "-notes"} {
		if err := state.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
		putHostFile(t, state.Name(), name+"/leftover", "data", 0600)
	}
	for _, reap := range []bool{false, true} {
		ScanSessionStorage(t.Context(), []string{repo}, reap)
		if _, err := state.Stat(retired); os.IsNotExist(err) != reap {
			t.Fatalf("retired directory after reap=%v: %v", reap, err)
		}
		if _, err := state.Stat(retired + "-notes"); err != nil {
			t.Fatal(err)
		}
	}
}
