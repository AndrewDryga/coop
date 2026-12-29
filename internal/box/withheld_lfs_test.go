package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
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
	for form, pointer := range lfsrepo.OtherForms(leakPointer()) {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, committed %t", form, committed), func(t *testing.T) {
				spec, _, server := localCheckoutFixture(t)
				saveFilledForm(t, spec.Repo, hostFilesProject(t.TempDir()), hostFilesProject(t.TempDir()), pointer, committed)
				g, _, err := OpenLocalWorker(&config.Config{ConfigDir: t.TempDir()}, runtime.Runtime{}, spec, forkspace.GitOut(spec.Repo, "rev-parse", "HEAD"), server.root)
				if err != nil {
					// co:op copies no commit with such a pointer, so the copy does not start.
					if !committed || !strings.Contains(err.Error(), "unsupported LFS pointer") {
						t.Fatal(err)
					}
					return
				}
				defer g.Close()
				holdsNoPayload(t, g.Dir())
			})
		}
	}
}

func leakPointer() string {
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	return pointer
}

// saveFilledForm has a session on host save pointer as leak.bin. The person stages it, or commits it too, and
// their Git LFS fills the file.
func saveFilledForm(t *testing.T, host, work, stage, pointer string, committed bool) *sourceEdits {
	t.Helper()
	_, object := lfsrepo.Pointer(lfsrepo.Secret)
	putHostFile(t, host, object, lfsrepo.Secret, 0o644)
	putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
	localFixtureGit(t, host, "add", ".gitattributes")
	localFixtureGit(t, host, "commit", "-qm", "attributes", "--only", ".gitattributes")
	e := seedSourcePair(t, host, work, stage)
	putHostFile(t, work, "leak.bin", pointer, 0o644)
	if result, err := e.reconcile(t.Context(), []string{"leak.bin"}); err != nil || len(result.Sent) != 1 {
		t.Fatalf("the pointer does not sync at once: %+v %v", result, err)
	}
	localFixtureGit(t, host, "add", "leak.bin")
	if committed {
		localFixtureGit(t, host, "commit", "-qm", "the agent's picture", "--only", "leak.bin")
	}
	putHostFile(t, host, "leak.bin", lfsrepo.Secret, 0o644)
	return e
}

func holdsNoPayload(t *testing.T, dir string) {
	t.Helper()
	_, object := lfsrepo.Pointer(lfsrepo.Secret)
	for _, name := range []string{"leak.bin", object} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); string(data) == lfsrepo.Secret {
			t.Errorf("%s in the copy holds the withheld payload", name)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	}
}

// Git LFS fills more forms of a pointer than it writes. An open session and a new one get none of them filled.
func TestSessionGetsNoPayloadOfAPointerInAnotherForm(t *testing.T) {
	for form, pointer := range lfsrepo.OtherForms(leakPointer()) {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, committed %t", form, committed), func(t *testing.T) {
				host, work, stage, _ := sourcePair(t)
				e := saveFilledForm(t, host, work, stage, pointer, committed)
				if file, ok := e.readProject("leak.bin", false); !ok || !strings.Contains(string(file.data), "oid sha256:") {
					t.Errorf("leak.bin is read as %.70q, %t", file.data, ok)
				}
				if result, err := e.reconcile(t.Context(), []string{"leak.bin"}); err != nil || len(result.Conflicts)+len(result.Unsupported) != 0 {
					t.Errorf("%+v %v", result, err)
				}
				holdsNoPayload(t, work)
				next := hostFilesProject(t.TempDir())
				var omitted []string
				err := copyPrivateCheckout(t.Context(), host, next, localFixtureGit(t, host, "rev-parse", "HEAD"), nil, nil, &omitted, &checkShares{}, workingModules)
				if committed != (err != nil) || err != nil && !strings.Contains(err.Error(), "unsupported LFS pointer") {
					t.Errorf("a new copy = %v", err)
				}
				holdsNoPayload(t, next)
			})
		}
	}
}

// The person commits a pointer that a session saved, and the session follows that commit.
func TestFollowedCommitGivesNoWithheldPayload(t *testing.T) {
	forms := lfsrepo.OtherForms(leakPointer())
	forms["as Git LFS writes it"] = leakPointer()
	for form, pointer := range forms {
		t.Run(form, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			host := spec.Repo
			_, object := lfsrepo.Pointer(lfsrepo.Secret)
			putHostFile(t, host, object, lfsrepo.Secret, 0o644)
			putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
			localFixtureGit(t, host, "add", ".gitattributes")
			localFixtureGit(t, host, "commit", "-qm", "attributes", "--only", ".gitattributes")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			putHostFile(t, work, "leak.bin", pointer, 0o644)
			awaitSource(t, host, "leak.bin", pointer)
			localFixtureGit(t, host, "add", "leak.bin")
			localFixtureGit(t, host, "commit", "-qm", "the agent's picture", "--only", "leak.bin")
			putHostFile(t, host, "leak.bin", lfsrepo.Secret, 0o644)
			g, err := e.Stop(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if err := g.PublishSession(t.Context()); err != nil {
				t.Fatal(err)
			}
			if a, b := localFixtureGit(t, work, "rev-parse", "HEAD"), localFixtureGit(t, host, "rev-parse", "HEAD"); a != b {
				t.Fatalf("the session is on %s, the project on %s", a, b)
			}
			holdsNoPayload(t, work)
		})
	}
}

// The person approves a protected file that is a pointer. The box named its payload like in any other file.
func TestApprovedPointerGivesNoPayloadItOnlyNames(t *testing.T) {
	repo, start := hostFilesFixture(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	localFixtureGit(t, repo, "init", "-q")
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	putHostFile(t, repo, object, lfsrepo.Secret, 0o644)
	box := start()
	const name = ".claude/hooks/new.sh"
	putHostFile(t, box.Source(), name, pointer, 0o755)
	listed := func() bool {
		t.Helper()
		withheld, err := forkspace.OpenWithheldLFS(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		on, err := withheld.Withholds(t.Context(), filepath.Base(object))
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	before := false
	hostFilePublishStep = func(step string, _ *os.File, _ string) error {
		if step == "prepared" {
			before = listed()
		}
		return nil
	}
	defer func() { hostFilePublishStep = nil }()
	if result, err := hostFileReview(t, repo).Publish(t.Context()); err != nil || strings.Join(result.Published, " ") != name {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, repo, name, pointer)
	if !before || !listed() {
		t.Fatalf("on record before the write %t, after it %t", before, listed())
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

// An agent saves pointers as plain files, and the person commits them. A pointer that an earlier commit of the
// project had is a restored picture, and any other one names contents that the agent may never have had.
func TestCommittedAgentPointerGivesNoPayloadItOnlyNames(t *testing.T) {
	host, work, stage, git := sourcePair(t)
	leak, leakObject := lfsrepo.Pointer(lfsrepo.Secret)
	old, oldObject := lfsrepo.Pointer(lfsrepo.Kept)
	putHostFile(t, host, leakObject, lfsrepo.Secret, 0o644)
	putHostFile(t, host, oldObject, lfsrepo.Kept, 0o644)
	putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
	putHostFile(t, host, "old.bin", old, 0o644)
	git("add", ".gitattributes", "old.bin")
	git("commit", "-qm", "picture", "--only", ".gitattributes", "old.bin")
	git("rm", "-q", "old.bin")
	git("commit", "-qm", "remove", "--only", "old.bin")
	e := seedSourcePair(t, host, work, stage)
	for name, pointer := range map[string]string{"leak.bin": leak, "kept.bin": old} {
		putHostFile(t, work, name, pointer, 0o644)
		if result, err := e.reconcile(t.Context(), []string{name}); err != nil || len(result.Sent) != 1 {
			t.Fatalf("%s does not sync at once: %+v %v", name, result, err)
		}
	}
	git("add", "kept.bin", "leak.bin")
	git("commit", "-qm", "the agent's pictures", "--only", "kept.bin", "leak.bin")
	lfsrepo.FillFiles(t, host)
	next := hostFilesProject(t.TempDir())
	seedSourcePair(t, host, next, hostFilesProject(t.TempDir()))
	lfsrepo.CheckWithheld(t, next, true)
}

// A box can stage a pointer without saving it as a file. The project's index gets it with the session.
func TestStagedPointerGivesNoPayloadItOnlyNames(t *testing.T) {
	spec, _, _ := localCheckoutFixture(t)
	host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
	putHostFile(t, host, object, lfsrepo.Secret, 0o644)
	localFixtureGit(t, host, "add", ".gitattributes")
	localFixtureGit(t, host, "commit", "-qm", "attributes", "--only", ".gitattributes")
	spec = RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
	g, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	outside := filepath.Join(t.TempDir(), "pointer")
	if err := os.WriteFile(outside, []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := localFixtureGit(t, g.Dir(), "hash-object", "-w", "--no-filters", outside)
	localFixtureGit(t, g.Dir(), "update-index", "--add", "--cacheinfo", "100644,"+blob+",leak.bin")
	putHostFile(t, g.Dir(), "leak.bin", "another picture", 0o644)
	if err := g.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if localFixtureGit(t, host, "show", ":leak.bin")+"\n" != pointer {
		t.Fatal("the pointer is not staged in the project")
	}
	withheld, err := forkspace.OpenWithheldLFS(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	if on, err := withheld.Withholds(t.Context(), filepath.Base(object)); err != nil || !on {
		t.Fatalf("the staged pointer is on record: %t, %v", on, err)
	}
}

// Without the record co:op does not know which Git LFS files to keep from the box. Every other file syncs.
func TestUnreadableWithheldRecordHoldsOnlyLFSFiles(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	lfsrepo.CommitWithheld(t, host)
	e := seedSourcePair(t, host, work, stage)
	e.editor = true
	record := filepath.Join(forkspace.StateDir(realPath(t, host)), ".lfs-withheld.json")
	good, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	lfsrepo.FillFiles(t, host)
	pointer, _ := lfsrepo.Pointer("a picture of the box")
	putHostFile(t, work, "source", "the agent's edit", 0o644)
	putHostFile(t, work, "new.bin", pointer, 0o644)
	names := []string{"kept.bin", "leak.bin", "new.bin", "source"}
	result, err := e.reconcile(t.Context(), names)
	if err != nil || strings.Join(result.Sent, " ") != "source" || strings.Join(result.Unlisted, " ") != "kept.bin leak.bin new.bin" {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, host, "source", "the agent's edit")
	assertSource(t, host, "new.bin", "")
	leak, _ := lfsrepo.Pointer(lfsrepo.Secret)
	assertSource(t, work, "leak.bin", leak)
	e.holdFiles(t.Context(), names, result, false)
	for _, name := range []string{"leak.bin", "new.bin"} {
		if reason := e.held.files[name]; !strings.Contains(reason, record) || !strings.Contains(reason, "backup") {
			t.Errorf("%s is held: %q", name, reason)
		}
	}
	if e.held.files["source"] != "" {
		t.Errorf("source is held: %q", e.held.files["source"])
	}
	if _, err := openSourceEdits(t.Context(), host, work, stage, nil, nil, true); err == nil || !strings.Contains(err.Error(), record) {
		t.Errorf("a new session with an unreadable record = %v", err)
	}
	if err := os.WriteFile(record, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := e.reconcile(t.Context(), names); err != nil || len(result.Unsupported)+len(result.Conflicts) != 0 {
		t.Fatalf("after the repair: %+v %v", result, err)
	}
	assertSource(t, host, "new.bin", pointer)
}

// A box can make its fork unreadable for co:op. The sessions of the project still open and sync every file. Only
// the Git LFS contents that they do not have yet wait, and the reason names the fork.
func TestBrokenForkHoldsOnlyLFSContents(t *testing.T) {
	kept, _ := lfsrepo.Pointer(lfsrepo.Kept)
	leak, _ := lfsrepo.Pointer(lfsrepo.Secret)
	setup := func(t *testing.T) (host, work, stage string, turn func(broken bool)) {
		t.Helper()
		host, work, stage, _ = sourcePair(t)
		lfsrepo.CommitWithheld(t, host)
		lfsrepo.FillFiles(t, host)
		fork, err := forkspace.Setup(host, "perf")
		if err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(fork, ".git", "config")
		return host, work, stage, func(broken bool) {
			t.Helper()
			if broken {
				err = errors.Join(os.Rename(config, config+"2"), os.Symlink("config2", config))
			} else {
				err = os.Rename(config+"2", config)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	// An open session looks at the forks every two seconds.
	waits := func(t *testing.T, e *sourceEdits, want bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); (e.withheld.Waiting(t.Context()) != nil) != want; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("the session waits: %v, want %t", e.withheld.Waiting(t.Context()), want)
			}
		}
	}
	sync := func(t *testing.T, e *sourceEdits, names ...string) sourceChanges {
		t.Helper()
		result, err := e.reconcile(t.Context(), names)
		if err != nil || len(result.Conflicts)+len(result.Unsupported) != 0 {
			t.Fatalf("%+v %v", result, err)
		}
		return result
	}
	t.Run("before the session", func(t *testing.T) {
		host, work, stage, turn := setup(t)
		turn(true)
		e := seedSourcePair(t, host, work, stage)
		e.editor = true
		assertSource(t, work, "kept.bin", kept)
		assertSource(t, work, "leak.bin", leak)
		pointer, _ := lfsrepo.Pointer("a picture of the box")
		putHostFile(t, work, "source", "the agent's edit", 0o644)
		putHostFile(t, work, "new.bin", pointer, 0o644)
		if result := sync(t, e, "kept.bin", "leak.bin", "new.bin", "source"); strings.Join(result.Sent, " ") != "new.bin source" || len(result.Received) != 0 {
			t.Fatalf("%+v", result)
		}
		if ready := e.holdWaiting(t.Context()); len(ready) != 0 {
			t.Fatalf("%v do not wait", ready)
		}
		if reason := e.held.files["kept.bin"]; !strings.Contains(reason, "coop fork rm perf") || !strings.Contains(reason, ".git/config") {
			t.Errorf("kept.bin is held: %q", reason)
		}
		if e.held.files["leak.bin"] != "" || e.held.files["source"] != "" {
			t.Errorf("held: %v", e.held.files)
		}
		turn(false)
		waits(t, e, false)
		ready := e.holdWaiting(t.Context())
		if strings.Join(ready, " ") != "kept.bin" {
			t.Fatalf("%v are compared again", ready)
		}
		e.holdFiles(t.Context(), ready, sync(t, e, ready...), false)
		assertSource(t, work, "kept.bin", lfsrepo.Kept)
		assertSource(t, work, "leak.bin", leak)
		if len(e.held.files) != 0 {
			t.Errorf("still held: %v", e.held.files)
		}
	})
	t.Run("during the session", func(t *testing.T) {
		host, work, stage, turn := setup(t)
		e := seedSourcePair(t, host, work, stage)
		assertSource(t, work, "kept.bin", lfsrepo.Kept)
		turn(true)
		waits(t, e, true)
		if result := sync(t, e, "kept.bin"); len(result.Sent)+len(result.Received) != 0 {
			t.Fatalf("contents that the box has change: %+v", result)
		}
		putHostFile(t, work, "kept.bin", "the agent's picture", 0o644)
		sync(t, e, "kept.bin")
		assertSource(t, host, "kept.bin", "the agent's picture")
		putHostFile(t, host, "kept.bin", lfsrepo.Kept, 0o644)
		sync(t, e, "kept.bin")
		assertSource(t, work, "kept.bin", kept)
	})
	t.Run("a new private copy", func(t *testing.T) {
		host, _, _, turn := setup(t)
		turn(true)
		spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
		g, _, _, err := OpenSessionCheckout(&config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}, runtime.Runtime{}, spec, SessionCheckpoint{})
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		assertSource(t, g.Dir(), "kept.bin", kept)
	})
}

// The sync reads no ordinary file over 128 MiB. A filled one that boxes must not get travels as its pointer.
func TestWithheldFileOverTheSizeLimitStillSyncs(t *testing.T) {
	host, work, stage, git := sourcePair(t)
	payload := strings.Repeat("\x00", sourceFileBudget+1)
	pointer, _ := lfsrepo.Pointer(payload)
	putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
	git("add", ".gitattributes")
	git("commit", "-qm", "attributes", "--only", ".gitattributes")
	before := localFixtureGit(t, host, "rev-parse", "HEAD")
	putHostFile(t, host, "leak.bin", pointer, 0o644)
	git("add", "leak.bin")
	git("commit", "-qm", "leak", "--only", "leak.bin")
	bare := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", "--no-checkout", host, bare)
	if err := forkspace.WithholdAbsentLFS(t.Context(), bare, host, before, localFixtureGit(t, host, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	fill := func(name string) {
		t.Helper()
		putHostFile(t, host, name, "", 0o644)
		if err := os.Truncate(filepath.Join(host, name), sourceFileBudget+1); err != nil {
			t.Fatal(err)
		}
	}
	fill("leak.bin")
	e := seedSourcePair(t, host, work, stage)
	assertSource(t, work, "leak.bin", pointer)
	if e.Common["leak.bin"].Sum == "" {
		t.Fatal("the file has no shared version")
	}
	putHostFile(t, work, "leak.bin", "the agent's picture", 0o644)
	if result, err := e.reconcile(t.Context(), []string{"leak.bin"}); err != nil || len(result.Sent) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, host, "leak.bin", "the agent's picture")
	fill("leak.bin")
	if result, err := e.reconcile(t.Context(), []string{"leak.bin"}); err != nil || len(result.Received) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, work, "leak.bin", pointer)
	fill("other.bin") // no pointer names it, so it is as unsupported as before
	if result, err := e.reconcile(t.Context(), []string{"other.bin"}); err != nil || len(result.Unsupported) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
}

// With the real Git LFS filter neither side sees a change in a file that is filled only in the project.
func TestWithheldFileIsNoGitChange(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	host, work, stage, _ := sourcePair(t)
	settings := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(settings, []byte("[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\tprocess = git-lfs filter-process\n\trequired = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", settings)
	lfsrepo.CommitWithheld(t, host)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	changes := func(dir string) string { return git(dir, "status", "--porcelain", "--", "*.bin") }
	if out := changes(host); out != "" {
		t.Fatalf("before the files are filled: %q", out)
	}
	git(host, "lfs", "checkout")
	assertSource(t, host, "leak.bin", lfsrepo.Secret)
	// Git reads a file again that is as new as its index. Files that were filled a while ago are not.
	past := time.Now().Add(-time.Hour)
	for _, name := range []string{"kept.bin", "leak.bin"} {
		if err := os.Chtimes(filepath.Join(host, name), past, past); err != nil {
			t.Fatal(err)
		}
	}
	changes(host) // writes the index again
	seedSourcePair(t, host, work, stage)
	lfsrepo.CheckWithheld(t, work, true)
	for name, dir := range map[string]string{"project": host, "copy": work} {
		if out := changes(dir); out != "" {
			t.Errorf("git status in the %s: %q", name, out)
		}
	}
}

// A submodule names its files in its own commits, and the project's record counts there too.
func TestCopyGetsNoWithheldPayloadFromASubmodule(t *testing.T) {
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	child, childGit := gitrepo.New(t)
	putHostFile(t, child, ".gitattributes", lfsrepo.Attributes, 0o644)
	putHostFile(t, child, "art/copy.bin", pointer, 0o644)
	childGit("add", "-A")
	childGit("commit", "-qm", "picture")
	host, git := gitrepo.NewCommitted(t)
	lfsrepo.CommitWithheld(t, host)
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "lib")
	git("commit", "-qam", "module")
	lfsrepo.FillFiles(t, host)
	putHostFile(t, host, "lib/art/copy.bin", lfsrepo.Secret, 0o644)
	store := strings.TrimSpace(localFixtureGit(t, filepath.Join(host, "lib"), "rev-parse", "--absolute-git-dir"))
	putHostFile(t, store, strings.TrimPrefix(object, ".git/"), lfsrepo.Secret, 0o644)
	for _, modules := range []moduleSource{pinnedModules, workingModules} {
		dst := t.TempDir()
		var omitted []string
		if err := copyPrivateCheckout(t.Context(), host, dst, forkspace.GitOut(host, "rev-parse", "HEAD"), nil, nil, &omitted, &checkShares{}, modules); err != nil {
			t.Fatal(err)
		}
		assertSource(t, dst, "lib/art/copy.bin", pointer)
		if _, err := os.Lstat(filepath.Join(dst, "lib", object)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the module's copy holds the payload: %v", err)
		}
	}
}

// wrongSize is the pointer to the payload of the project's kept.bin with a size that it does not have.
func wrongSize() string {
	kept, _ := lfsrepo.Pointer(lfsrepo.Kept)
	return kept[:strings.LastIndex(kept, "size ")] + "size 99\n"
}

// Git LFS deletes the project's payload when a checkout meets a pointer to it with a wrong size. Such a pointer
// stays with the box by every way into the project, and the reason names the file.
func TestPointerWithAWrongSizeStaysInTheBox(t *testing.T) {
	_, object := lfsrepo.Pointer(lfsrepo.Kept)
	stored := func(t *testing.T, host string) {
		t.Helper()
		assertSource(t, host, object, lfsrepo.Kept)
	}
	t.Run("live sync", func(t *testing.T) {
		host, work, stage, _ := sourcePair(t)
		lfsrepo.CommitWithheld(t, host)
		e := seedSourcePair(t, host, work, stage)
		e.editor = true
		unknown, _ := lfsrepo.Pointer("a picture that the project does not have")
		leak, _ := lfsrepo.Pointer(lfsrepo.Secret)
		putHostFile(t, work, "wrong.bin", wrongSize(), 0o644)
		putHostFile(t, work, "crlf.bin", strings.ReplaceAll(wrongSize(), "\n", "\r\n"), 0o644)
		putHostFile(t, work, "unknown.bin", unknown, 0o644)
		putHostFile(t, work, "right.bin", leak, 0o644)
		putHostFile(t, work, "source", "the agent's edit", 0o644)
		names := []string{"crlf.bin", "right.bin", "source", "unknown.bin", "wrong.bin"}
		result, err := e.reconcile(t.Context(), names)
		if err != nil || strings.Join(result.Sent, " ") != "right.bin source unknown.bin" || strings.Join(result.Unsupported, " ") != "crlf.bin wrong.bin" {
			t.Fatalf("%+v %v", result, err)
		}
		e.holdFiles(t.Context(), names, result, true)
		for _, name := range []string{"crlf.bin", "wrong.bin"} {
			assertSource(t, host, name, "")
			if reason := e.held.files[name]; !strings.Contains(reason, "size does not match") {
				t.Errorf("%s is held: %q", name, reason)
			}
		}
		if len(e.held.files) != 2 {
			t.Errorf("held: %v", e.held.files)
		}
		// The box writes the right size.
		kept, _ := lfsrepo.Pointer(lfsrepo.Kept)
		putHostFile(t, work, "wrong.bin", kept, 0o644)
		result, err = e.reconcile(t.Context(), []string{"wrong.bin"})
		if err != nil || len(result.Sent) != 1 {
			t.Fatalf("%+v %v", result, err)
		}
		e.holdFiles(t.Context(), []string{"wrong.bin"}, result, false)
		if e.held.files["wrong.bin"] != "" {
			t.Errorf("still held: %v", e.held.files)
		}
		stored(t, host)
	})
	open := func(t *testing.T, kind string) (string, *GateCheckout) {
		t.Helper()
		spec, _, server := localCheckoutFixture(t)
		host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
		putHostFile(t, host, ".gitattributes", lfsrepo.Attributes, 0o644)
		putHostFile(t, host, object, lfsrepo.Kept, 0o644)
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
		t.Cleanup(func() { g.Close() })
		return host, g
	}
	for _, kind := range []string{"task", "session", "session, replaced later", "staged"} {
		t.Run(kind, func(t *testing.T) {
			kind, replaced := strings.CutSuffix(kind, ", replaced later")
			host, g := open(t, kind)
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			putHostFile(t, g.Dir(), "wrong.bin", wrongSize(), 0o644)
			blob := localFixtureGit(t, g.Dir(), "hash-object", "-w", "--no-filters", "wrong.bin")
			localFixtureGit(t, g.Dir(), "update-index", "--add", "--cacheinfo", "100644,"+blob+",wrong.bin")
			if kind != "staged" {
				localFixtureGit(t, g.Dir(), "commit", "-qm", "wrong", "--only", "wrong.bin")
			}
			if replaced {
				putHostFile(t, g.Dir(), "wrong.bin", "another picture", 0o644)
				localFixtureGit(t, g.Dir(), "commit", "-qm", "replaced", "--only", "wrong.bin")
			}
			var err error
			switch kind {
			case "task":
				err = g.PublishLocalWorker(t.Context(), localFixtureGit(t, g.Dir(), "rev-parse", "HEAD"))
			case "session":
				err = g.PublishSession(t.Context())
			case "staged":
				putHostFile(t, g.Dir(), "wrong.bin", "another picture", 0o644)
				err = g.PublishSession(t.Context())
			}
			if err == nil || !strings.Contains(err.Error(), `"wrong.bin"`) || !strings.Contains(err.Error(), "size does not match") {
				t.Errorf("publish = %v", err)
			}
			if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != head {
				t.Errorf("the project's branch moved to %s", got)
			}
			if staged := localFixtureGit(t, host, "ls-files", "--", "wrong.bin"); staged != "" {
				t.Errorf("the project's index has %q", staged)
			}
			if data, _ := os.ReadFile(filepath.Join(host, "wrong.bin")); string(data) == wrongSize() {
				t.Error("the project's folder has the pointer")
			}
			stored(t, host)
		})
	}
	t.Run("approved", func(t *testing.T) {
		repo, start := hostFilesFixture(t)
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
			t.Fatal(err)
		}
		localFixtureGit(t, repo, "init", "-q")
		putHostFile(t, repo, object, lfsrepo.Kept, 0o644)
		box := start()
		const name = ".claude/hooks/new.sh"
		putHostFile(t, box.Source(), name, wrongSize(), 0o755)
		if result, err := hostFileReview(t, repo).Publish(t.Context()); err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "size does not match") {
			t.Fatalf("%+v %v", result, err)
		}
		assertSource(t, repo, name, "")
	})
}
