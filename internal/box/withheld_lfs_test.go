package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
			lfsrepo.FillFiles(t, spec.Repo)
			g := open(forkspace.GitOut(spec.Repo, "rev-parse", "HEAD"))
			defer g.Close()
			lfsrepo.CheckWithheld(t, g.Dir(), !parked) // a parked copy gets kept.bin as its pointer
		})
	}
}

// The person's own git lfs checkout or pull fills leak.bin in the project, before a session opens or while
// one runs. The session keeps the pointer, and the file still syncs like every other one.
func TestSessionGetsNoWithheldPayloadFromAFilledFile(t *testing.T) {
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	open := func(t *testing.T, filled bool) (string, string, *sourceEdits, func(...string)) {
		t.Helper()
		host, work, stage, git := sourcePair(t)
		lfsrepo.CommitWithheld(t, host)
		if filled {
			lfsrepo.FillFiles(t, host)
		}
		return host, work, seedSourcePair(t, host, work, stage), git
	}
	sync := func(t *testing.T, e *sourceEdits, name string) sourceChanges {
		t.Helper()
		result, err := e.reconcile(t.Context(), []string{name})
		if err != nil || len(result.Conflicts)+len(result.Unsupported) != 0 {
			t.Fatalf("%+v %v", result, err)
		}
		return result
	}
	for _, filled := range []bool{true, false} {
		t.Run(map[bool]string{true: "before", false: "during"}[filled], func(t *testing.T) {
			host, work, e, _ := open(t, filled)
			if filled {
				lfsrepo.CheckWithheld(t, work, true)
			}
			lfsrepo.FillFiles(t, host)
			if result := sync(t, e, "leak.bin"); len(result.Sent)+len(result.Received) != 0 {
				t.Fatalf("filling the file counts as an edit: %+v", result)
			}
			assertSource(t, work, "leak.bin", pointer)
			assertSource(t, host, "leak.bin", lfsrepo.Secret)
			// Edits on either side travel, and going back to the payload does not.
			putHostFile(t, work, "leak.bin", "the session's picture", 0o644)
			sync(t, e, "leak.bin")
			assertSource(t, host, "leak.bin", "the session's picture")
			putHostFile(t, host, "leak.bin", "the person's picture", 0o644)
			sync(t, e, "leak.bin")
			assertSource(t, work, "leak.bin", "the person's picture")
			putHostFile(t, host, "leak.bin", lfsrepo.Secret, 0o644)
			sync(t, e, "leak.bin")
			assertSource(t, work, "leak.bin", pointer)
			if err := os.Remove(filepath.Join(work, "leak.bin")); err != nil {
				t.Fatal(err)
			}
			sync(t, e, "leak.bin")
			assertSource(t, host, "leak.bin", "")
		})
	}
	t.Run("only staged under its name", func(t *testing.T) {
		host, _, e, git := open(t, false)
		git("mv", "leak.bin", "moved.bin")
		putHostFile(t, host, "moved.bin", lfsrepo.Secret, 0o644)
		if file, ok := e.readProject("moved.bin", false); !ok || string(file.data) != pointer {
			t.Fatalf("moved.bin is read as %q, %t", file.data, ok)
		}
	})
	t.Run("landed while the session runs", func(t *testing.T) {
		host, work, stage, _ := sourcePair(t)
		e := seedSourcePair(t, host, work, stage)
		lfsrepo.CommitWithheld(t, host)
		lfsrepo.FillFiles(t, host)
		if file, ok := e.readProject("leak.bin", false); !ok || string(file.data) != pointer {
			t.Fatalf("leak.bin is read as %q, %t", file.data, ok)
		}
	})
	// A box can name the hash of any file it read. That must not take the file from later sessions.
	t.Run("a hash of another file", func(t *testing.T) {
		host, _, e, _ := open(t, false)
		putHostFile(t, host, "notes", lfsrepo.Secret, 0o644)
		sync(t, e, "notes")
		assertSource(t, e.roots[1].Name(), "notes", lfsrepo.Secret)
	})
}

// The same for a payload that is too large to be kept in memory, which the sync streams between files, and
// for a file that a service of the box has mounted.
func TestLargeWithheldFileTravelsAsItsPointer(t *testing.T) {
	payload := strings.Repeat("large", maxHostFileBytes)
	pointer, object := lfsrepo.Pointer(payload)
	for _, service := range []bool{false, true} {
		t.Run(map[bool]string{false: "session", true: "service"}[service], func(t *testing.T) {
			host, work, stage, git := sourcePair(t)
			putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
			putHostFile(t, host, "leak.bin", "first", 0o644)
			git("add", ".gitattributes", "leak.bin")
			git("commit", "-qm", "attributes", "--only", ".gitattributes", "leak.bin")
			e := seedSourcePair(t, host, work, stage)
			if service {
				e.service = &serviceSources{Files: []string{"leak.bin"}}
			}
			before := localFixtureGit(t, host, "rev-parse", "HEAD")
			putHostFile(t, host, "leak.bin", pointer, 0o644)
			git("commit", "-qm", "leak", "--only", "leak.bin")
			if err := forkspace.WithholdAbsentLFS(t.Context(), work, host, before, localFixtureGit(t, host, "rev-parse", "HEAD")); err == nil {
				t.Fatal("the fixture's copy knows the project's commit")
			}
			bare := filepath.Join(t.TempDir(), "fork")
			git("clone", "-q", "--no-checkout", host, bare)
			if err := forkspace.WithholdAbsentLFS(t.Context(), bare, host, before, localFixtureGit(t, host, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, host, object, payload, 0o644)
			putHostFile(t, host, "leak.bin", payload, 0o644)
			from, ok := e.readEdit(e.roots[0], "leak.bin")
			to, found := e.readEdit(e.roots[1], "leak.bin")
			if !ok || !found {
				t.Fatal("cannot read the files")
			}
			if err := e.transfer(t.Context(), 1, "leak.bin", from, to, nil, func(context.Context) bool { return true }); err != nil {
				t.Fatal(err)
			}
			assertSource(t, work, "leak.bin", pointer)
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
