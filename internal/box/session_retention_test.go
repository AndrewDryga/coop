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
	for _, mode := range []string{"expired", "under budget", "size", "young", "held", "task", "unpublished", "ignored", "branch", "late", "displaced"} {
		t.Run(mode, func(t *testing.T) {
			host, _, _, git := sourcePair(t)
			git("restore", "--staged", "--worktree", "--", "src/draft")
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
			g, run, cp, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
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
			pruneSaved(t.Context(), host, refs, now, budget)
			_, err = os.Stat(filepath.Dir(run.Repo))
			if os.IsNotExist(err) != (mode == "expired" || mode == "size") {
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
