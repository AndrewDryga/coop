package box

import (
	"context"
	"errors"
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
	withheld, err := forkspace.OpenWithheldLFS(host)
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
