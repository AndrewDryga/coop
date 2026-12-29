package box

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// A conflict resolver gets the project's commit with its files, except a payload that a fork named and did
// not have. It gets that pointer instead of an error: the project's branch names it until someone brings it.
func TestRebaseAttemptGetsNoWithheldPayload(t *testing.T) {
	pinHome(t)
	spec, head, _ := conflictAttemptFixture(t)
	lfsrepo.CommitWithheld(t, spec.ActivityRepo)
	onto := forkspace.GitOut(spec.ActivityRepo, "rev-parse", "HEAD")
	if err := forkspace.GitFetchPinnedContext(t.Context(), spec.ActivityRepo, spec.Repo, onto); err != nil {
		t.Fatal(err)
	}
	g, _, err := NewRebaseAttemptCheckout(&config.Config{ConfigDir: t.TempDir()}, spec, head, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	lfsrepo.CheckWithheld(t, g.Dir(), false)
}

// A task's private copy starts on the project's commit, and a parked one follows it. Neither way gives it
// a withheld payload.
func TestLocalWorkerGetsNoWithheldPayload(t *testing.T) {
	for _, parked := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "parked"}[parked], func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			putHostFile(t, spec.Repo, ".gitattributes", lfsrepo.Attributes, 0o644)
			localFixtureGit(t, spec.Repo, "add", ".gitattributes")
			localFixtureGit(t, spec.Repo, "commit", "-qm", "attributes", "--only", ".gitattributes")
			base := localFixtureGit(t, spec.Repo, "rev-parse", "HEAD")
			cfg := &config.Config{ConfigDir: t.TempDir()}
			open := func(head string) *GateCheckout {
				t.Helper()
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			if parked {
				g := open(base)
				putHostFile(t, g.Dir(), "mine", "task", 0o644)
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
			}
			lfsrepo.CommitWithheld(t, spec.Repo)
			g := open(forkspace.GitOut(spec.Repo, "rev-parse", "HEAD"))
			defer g.Close()
			lfsrepo.CheckWithheld(t, g.Dir(), false)
		})
	}
}

// A task's or a session's commit goes to the project's branch without a merge, and can name a payload it does
// not have.
func TestPublishedPointerGivesNoPayloadItOnlyNames(t *testing.T) {
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	for _, kind := range []string{"task", "session"} {
		t.Run(kind, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
			putHostFile(t, host, object, lfsrepo.Secret, 0o644)
			localFixtureGit(t, host, "add", ".gitattributes")
			localFixtureGit(t, host, "commit", "-qm", "attributes", "--only", ".gitattributes")
			var g *GateCheckout
			var err error
			if kind == "task" {
				g, _, err = OpenLocalWorker(cfg, runtime.Runtime{}, spec, localFixtureGit(t, host, "rev-parse", "HEAD"), server.root)
			} else {
				spec = RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
				g, _, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			}
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			work := g.Dir()
			putHostFile(t, work, "leak.bin", pointer, 0o644)
			localFixtureGit(t, work, "add", "leak.bin")
			localFixtureGit(t, work, "commit", "-qm", kind, "--only", "leak.bin")
			if kind == "task" {
				err = g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD"))
			} else {
				err = g.PublishSession(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			if localFixtureGit(t, host, "show", "HEAD:leak.bin")+"\n" != pointer {
				t.Fatal("the pointer did not land")
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			spec = RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			next, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			assertSource(t, next.Dir(), "leak.bin", pointer)
			if _, err := os.Lstat(filepath.Join(next.Dir(), object)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the next private copy holds the payload: %v", err)
			}
		})
	}
}
