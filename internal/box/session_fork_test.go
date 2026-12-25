package box

import (
	"errors"
	"os"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func forkSessionFixture(t *testing.T) (RunSpec, forkspace.Identity) {
	t.Helper()
	host, _, _, _ := sourcePair(t)
	_, err := forkspace.Setup(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	ws, id := newForkWorkspace(t, host, "beta")
	return RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: host, ActivityKind: forkspace.ExecutionForkInteractive, ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "beta-owner"}, id
}

func TestForkSessionPublication(t *testing.T) {
	for _, scenario := range []string{"accept", "replaced", "overlap", "busy", "resume"} {
		t.Run(scenario, func(t *testing.T) {
			spec, id := forkSessionFixture(t)
			host, ws := spec.ActivityRepo, spec.Repo
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			g, run, key, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if run.Repo == ws || run.PolicyRepo != ws || g.parent != ws || run.ActivityRepo != host || !g.accepts(run) {
				t.Fatal("wrong workspace authority")
			}
			forged := run
			forged.ForkGeneration = "replacement"
			if g.accepts(forged) {
				t.Fatal("accepted a different generation")
			}
			base := localFixtureGit(t, host, "rev-parse", "HEAD")
			putHostFile(t, run.Repo, "source", "fork result", 0644)
			putHostFile(t, run.Repo, ".claude/settings.json", "{}", 0644)
			localFixtureGit(t, run.Repo, "commit", "--only", "-qm", "fork change", "--", "source", ".claude/settings.json")
			if err := g.PublishSession(t.Context()); !errors.Is(err, ErrSessionApproval) {
				t.Fatalf("approval: %v", err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			groups, err := ReviewApprovalGroups(cfg, ws)
			if err != nil || len(groups) != 1 || !groups[0].SessionUpdate() {
				t.Fatalf("fork groups %d %v", len(groups), err)
			}
			if groups, err := ReviewApprovalGroups(cfg, host); err != nil || len(groups) != 0 {
				t.Fatalf("parent groups %d %v", len(groups), err)
			}
			assertSource(t, ws, "source", "start")
			switch scenario {
			case "busy":
				unlock, err := forkspace.LockState(host, id.Name)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			case "overlap":
				putHostFile(t, ws, "source", "other save", 0644)
			case "replaced":
				unlock, err := forkspace.LockState(host, id.Name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(ws, ws+".old"); err != nil {
					t.Fatal(err)
				}
				if err := forkspace.RemoveGenerationIfMatchesLocked(host, id); err != nil {
					t.Fatal(err)
				}
				unlock()
				if _, err := forkspace.Setup(host, id.Name); err != nil {
					t.Fatal(err)
				}
				_, next := newForkWorkspace(t, host, id.Name)
				if next == id {
					t.Fatal("reused generation")
				}
				if _, err := SavedSessionCheckpoint(ws, key.Key); err == nil {
					t.Fatal("opened a replaced checkout")
				}
			}
			ctx := WithSessionSigning(t.Context(), func(string, SessionCommits) { t.Fatal("signed before merge") })
			_, err = groups[0].Publish(ctx)
			switch scenario {
			case "accept", "resume":
				if err != nil {
					t.Fatal(err)
				}
				assertSource(t, ws, "source", "fork result")
				if scenario == "resume" {
					resumed, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, key)
					if err != nil {
						t.Fatal(err)
					}
					defer resumed.Close()
					if err := resumed.ContinueSession(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			default:
				if err == nil {
					t.Fatal("published despite conflict")
				}
				want := "start"
				if scenario == "overlap" {
					want = "other save"
				}
				assertSource(t, ws, "source", want)
			}
			assertSource(t, host, "source", "start")
			if localFixtureGit(t, host, "rev-parse", "HEAD") != base {
				t.Fatal("moved the parent")
			}
		})
	}
}
